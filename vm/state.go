package vm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/internal/arena"
)

// ErrInstructionLimit is returned when a State exceeds its configured VM instruction budget.
// It cannot be caught or suppressed by Lua pcall/xpcall or coroutine.resume.
var ErrInstructionLimit = errors.New("moelua: instruction limit exceeded")

func isUncatchableErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrInstructionLimit) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

const (
	initialStackSize    = 512
	stackSlack          = 264 // >= 256 slots above frame base so *[256]Value window is always in-bounds
	maxFrames           = 1000000
	maxCCalls           = 200
	maxCCallsErrHandler = maxCCalls * 11 / 10 // extra headroom for xpcall error handlers (ldo.c)
)

// Intrinsic IDs for direct VM call-site inlining (zero slice/call overhead on hot stdlib).
const (
	intrNone uint8 = iota
	intrMathFloor
	intrMathCeil
	intrMathAbs
	intrMathSqrt
	intrMathSin
	intrMathCos
	intrMathMin
	intrMathMax
	intrType
	intrRawGet
	intrRawSet
	intrRawLen
	intrTableInsert
	intrTableRemove
	intrSelect
	intrNext
	intrIPairsIter
	intrStringByte
	intrStringLen
	intrPCall
	intrXPCall
	intrDoFile
	intrPairs
)

// NativeFunc represents a direct-Value Go builtin or host function descriptor.
// Static stdlib builtins live in the process-wide immutable staticNatives table;
// dynamic host/C closures are bridged per-State via ArenaNative + GoRefs.
type NativeFunc struct {
	Name        string
	Fn          func(s *State, args []Value) ([]Value, error)
	FastFn      func(s *State, args []Value) (Value, error) // optional zero-alloc single-return fast path
	HostFn      any                                         // original host GoFunc/GoFunc1 identity (for ToGoFunc)
	Intrinsic   uint8
	NumUpvals   uint8   // logical C closure upvalue count (e.g. string.gmatch = 3)
	Collectable bool    // true for dynamic C closures (coroutine.wrap, gmatch, io.lines, utf8.codes)
	upvals      []Value // initial captured C closure upvalues copied into ArenaNative on allocation
}

func (nf *NativeFunc) callMulti(s *State, args []Value) ([]Value, error) {
	if nf.FastFn != nil {
		v, err := nf.FastFn(s, args)
		if err != nil {
			return nil, err
		}
		return []Value{v}, nil
	}
	return nf.Fn(s, args)
}

// Upvalue is a 48-byte zero-pointer (noscan, ptrdata == 0) Lua 5.5 open or closed upvalue
// stored inside State.arena. Open iff ownerRef != arena.NullRef.
type Upvalue struct {
	hdr      arena.GCHeader // 8B: Kind=gcKindUpvalue
	self     arena.ObjRef   // 4B: own ObjRef in State.arena
	ownerRef arena.ObjRef   // 4B: owning Thread ObjRef (NullRef when closed)
	closed   Value          // 16B: value when closed
	id       uint64         // 8B: lazily assigned non-owning debug.upvalueid token
	stackIdx int32          // 4B: stack index on owner thread when open
	_        uint32         // 4B pad -> 48B exact
}

const (
	_ = uint(48 - unsafe.Sizeof(Upvalue{}))
	_ = uint(unsafe.Sizeof(Upvalue{}) - 48)
)

var globalUpvalTokenID atomic.Uint64

func (u *Upvalue) tokenID() uint64 {
	if u.id == 0 {
		u.id = globalUpvalTokenID.Add(1)
	}
	return u.id
}

func (u *Upvalue) Get(s *State) Value {
	if u.ownerRef != arena.NullRef {
		return arena.AsSmall[Thread](s.arena, u.ownerRef).stackSlice(s.arena)[u.stackIdx]
	}
	return u.closed
}

func (u *Upvalue) Set(s *State, v Value) {
	if u.ownerRef != arena.NullRef {
		arena.AsSmall[Thread](s.arena, u.ownerRef).stackSlice(s.arena)[u.stackIdx] = v
		return
	}
	u.closed = v
	if v.isGCObject() && u.hdr.IsBlack() {
		s.collector.Barrier(u.self, v.ref())
	}
}

// ArenaProto is a 48-byte zero-pointer (noscan, ptrdata == 0) GC-managed prototype header
// stored inside State.arena. Its constants, inline caches, and child proto refs live in
// State.arena; the Go *boundProto descriptor lives in State.protos[protoIdx] and is cleared
// automatically when Collector sweeps this ArenaProto.
type ArenaProto struct {
	hdr       arena.GCHeader // 8B: Kind=gcKindProto
	self      arena.ObjRef   // 4B: own ObjRef in State.arena
	constsRef arena.ObjRef   // 4B: raw Arena []Value constants
	icRef     arena.ObjRef   // 4B: raw Arena []ICEntry inline caches
	subRef    arena.ObjRef   // 4B: raw Arena []arena.ObjRef child ArenaProtos
	protoIdx  uint32         // 4B: 1-based index into State.protos
	nConsts   uint32         // 4B
	nIC       uint32         // 4B
	nSub      uint32         // 4B
	_         uint64         // 8B pad -> 48B exact
}

const (
	_ = uint(48 - unsafe.Sizeof(ArenaProto{}))
	_ = uint(unsafe.Sizeof(ArenaProto{}) - 48)
)

// boundProto binds an immutable *bytecode.Proto to one State's Arena constants and IC slice.
// Owned strictly by its ArenaProto in State.arena so GC reclaims unused load() chunks cleanly.
type boundProto struct {
	proto     *bytecode.Proto
	insns     codeWords
	consts    []Value // slice view directly into ArenaProto.constsRef (noscan!)
	icSlots   []int32
	ic        []ICEntry      // slice view directly into ArenaProto.icRef (noscan!)
	sub       []arena.ObjRef // slice view directly into ArenaProto.subRef (noscan!)
	arenaRef  arena.ObjRef   // owning ArenaProto ObjRef
	protoIdx  uint32
	goBytes   int64 // Go-side retained bytecode.Proto bytes accounted in State.extraMemBytes
	numParams uint8
	maxStack  uint8
	isVararg  bool
}

// Closure is a 32-byte zero-pointer (noscan, ptrdata == 0) Lua function closure stored in State.arena.
type Closure struct {
	hdr       arena.GCHeader // 8B: Kind=gcKindClosure
	self      arena.ObjRef   // 4B: own ObjRef in State.arena
	protoRef  arena.ObjRef   // 4B: ArenaProto ObjRef in State.arena
	upvalsRef arena.ObjRef   // 4B: raw Arena []arena.ObjRef (length == nUpvals)
	protoIdx  uint32         // 4B: cached ArenaProto.protoIdx for 1-load OP_CALL dispatch
	nUpvals   uint16         // 2B
	_         [6]byte        // 6B pad -> 32B exact
}

const (
	_ = uint(32 - unsafe.Sizeof(Closure{}))
	_ = uint(unsafe.Sizeof(Closure{}) - 32)
)

func (cl *Closure) upvalsSlice(a *arena.Arena) []arena.ObjRef {
	if cl.upvalsRef == arena.NullRef || cl.nUpvals == 0 {
		return nil
	}
	return arena.SliceFast[arena.ObjRef](a, cl.upvalsRef, 0, int(cl.nUpvals))
}

func (an *ArenaNative) upvalsSlice(a *arena.Arena) []Value {
	if an.upvalsRef == arena.NullRef || an.nUpvals == 0 {
		return nil
	}
	return arena.SliceFast[Value](a, an.upvalsRef, 0, int(an.nUpvals))
}

func (an *ArenaNative) upvalID(s *State, idx int) uint64 {
	total := max(int(an.nUpvals), int(an.numUpvals))
	if idx < 0 || idx >= total {
		return 0
	}
	if an.upvalIDsRef == arena.NullRef {
		ref, err := s.arena.AllocZeroed(total * 8)
		if err != nil {
			return 0
		}
		s.collector.AddDebt(int64(s.arena.SlotSize(ref)))
		an.upvalIDsRef = ref
	}
	ids := arena.SliceFast[uint64](s.arena, an.upvalIDsRef, 0, total)
	if ids[idx] == 0 {
		ids[idx] = globalUpvalTokenID.Add(1)
	}
	return ids[idx]
}

func (u *Userdata) uvalsSlice(a *arena.Arena) []Value {
	if u.uvalsRef == arena.NullRef || u.nUValues == 0 {
		return nil
	}
	return arena.SliceFast[Value](a, u.uvalsRef, 0, int(u.nUValues))
}

func (u *Userdata) gcRefsSlice(a *arena.Arena) []Value {
	if u.gcRefsRef == arena.NullRef || u.nGCRefs == 0 {
		return nil
	}
	return arena.SliceFast[Value](a, u.gcRefsRef, 0, int(u.nGCRefs))
}

// CompileFunc compiles Lua 5.5 source text into a verified *bytecode.Proto.
type CompileFunc func(name, src string) (*bytecode.Proto, error)

// Predefined Lua 5.5.1 registry indices (lua.h: LUA_RIDX_*).
const (
	ridxRef        = 1 // reserved for the reference mechanism
	ridxGlobals    = 2 // LUA_RIDX_GLOBALS
	ridxMainThread = 3 // LUA_RIDX_MAINTHREAD
)

type deferredStackFree struct {
	owner arena.ObjRef
	ref   arena.ObjRef
	len   int
}

// AllocHook intercepts VM memory allocations (matching lua_Alloc / memcontrol).
// Returning false rejects the allocation and triggers an emergency GC retry before
// raising a recoverable Lua memory error (LUA_ERRMEM).
type AllocHook func(oldBytes, newBytes int64) bool

// nativeTBCEntry records a frame-scoped <close> binding created by host ToClose(slot, val).
// Stored on State and traced per-Thread in gcTraverseThread so suspended coroutines
// keep their TBC values rooted without pinning dead coroutines.
type nativeTBCEntry struct {
	thRef    arena.ObjRef
	frameIdx int
	slot     int
	val      Value
}

// State is a single-goroutine Lua 5.5.1 execution state (multiple States share immutable Protos
// and frozen stdlib strings, while each State owns an independent noscan Arena & Lua 5.5 Collector).
type State struct {
	// Per-State noscan Arena, true PUC-Rio Lua 5.5.1 Collector, and generational GoRefs bridge.
	arena     *arena.Arena
	collector *arena.Collector
	goRefs    *arena.GoRefs

	mainThreadRef arena.ObjRef
	curRef        arena.ObjRef // currently executing Thread (mainThread or resumed coroutine)
	registryRef   arena.ObjRef

	intern     stringInterner
	shapes     shapeRegistry
	protoEpoch uint64

	// Live boundProto table indexed by 1-based ArenaProto.protoIdx (cleared on ArenaProto sweep).
	protos       []*boundProto
	freeProtoIDs []uint32

	// Weak/auxiliary GC tracking lists (noscan []ObjRef; maintained in PreSweep).
	hashedTables       []arena.ObjRef
	twups              []arena.ObjRef
	deferredStackFrees []deferredStackFree
	hasDeadHashKeys    bool
	preserveFramesInGC bool
	lastResumeErrIsMem bool
	gcSavedTop         int

	// Host-pinned references (analog of luaL_ref) & transient GC roots.
	pinnedRefs     map[int]Value
	nextRefID      int
	pinnedShapeRef arena.ObjRef
	tempRoots      []arena.ObjRef
	tempRootsBuf   [8]arena.ObjRef

	out               io.Writer
	errOut            io.Writer
	warnOn            bool
	warnHook          func(msg string, toCont bool)
	warnBuf           string
	lastProtErrStatus uint8
	startTime         time.Time
	nCcalls           int
	nativeTBC         []nativeTBCEntry
	extStrRefs        []arena.ObjRef
	closeHooks        []func()

	compilerFn       CompileFunc
	compilerReaderFn func(name string, r io.Reader, opts ...compiler.Option) (*bytecode.Proto, error)

	// Cached immutable stdlib builtin identities for TFORCALL / pcall / debug fast paths.
	builtinNext           *NativeFunc
	builtinIPairsIter     *NativeFunc
	builtinDebugGetInfo   *NativeFunc
	builtinDebugTraceback *NativeFunc
	builtinDebugGetLocal  *NativeFunc
	builtinDebugSetLocal  *NativeFunc
	builtinDebugSetHook   *NativeFunc
	builtinCoroYield      *NativeFunc

	stringMetaRef  arena.ObjRef
	fileMetaRef    arena.ObjRef
	pkgRef         arena.ObjRef
	stdinRef       arena.ObjRef
	stdoutRef      arena.ObjRef
	stderrRef      arena.ObjRef
	openedLibs     LibMask
	pkgAllowOS     bool
	typeMetaRefs   [9]arena.ObjRef // per-type metatables (debug.setmetatable on primitives!)
	stdinInput     Value
	defaultInput   Value
	defaultOutput  Value
	openFiles      []*fileInner        // open non-std file handles flushed on os.exit / closed LIFO on State.Close
	immUpvalTokens map[uint32][]uint64 // lazy debug.upvalueid tokens for shared static builtins

	// Optional back-pointer to the owning high-level host wrapper (e.g. *moelua.State)
	// so callbacks registered inside a reusable Template resolve the active cloned State,
	// plus optional user-attached state extra data (LUA_EXTRASPACE).
	host  any
	extra any

	// Non-Arena Go-side memory accounting, optional AllocHook, & per-State memory limit (0 = unlimited).
	extraMemBytes int64
	tempBytes     int64
	memLimit      int64
	allocHook     AllocHook
	inAllocHook   bool
	memExceeded   bool

	// Optional async interrupt flag, context cancellation, and VM instruction step budget;
	// zero overhead in fast (*State).run when all are unset!
	intrFlag        *atomic.Bool
	intrTicks       uint32
	ctx             context.Context
	insnLimit       int64
	insnCount       int64
	abortErr        error // pending uncatchable abort error (ctx / instruction limit)
	fsSearchers     int
	applyEnvInSetup bool
	childExecDepth  atomic.Int32 // >0 while os.execute child process is running (ignores CLI SIGINT)

	// Lua 5.5 xoshiro256** PRNG state.
	rng [4]uint64

	// Optional native JIT state (nil unless opted in via SetJITEnabled / WithJIT).
	jit *jitState
}

func defaultCompileFunc(name, src string) (*bytecode.Proto, error) {
	return compiler.Compile(name, src)
}

func defaultCompileReaderFunc(name string, r io.Reader, opts ...compiler.Option) (*bytecode.Proto, error) {
	return compiler.CompileReader(name, r, opts...)
}

// Fast per-State Arena dereference helpers.
func (s *State) asString(v Value) *LuaString {
	a := s.arena
	if v.tag == tagFrozenString {
		a = s.intern.frozenArena
	}
	return arena.AsFast[LuaString](a, v.ref())
}

func (s *State) asTable(v Value) *Table {
	return arena.AsSmall[Table](s.arena, v.ref())
}

func (s *State) asClosure(v Value) *Closure {
	return arena.AsSmall[Closure](s.arena, v.ref())
}

func (s *State) asThread(v Value) *Thread {
	return arena.AsSmall[Thread](s.arena, v.ref())
}

func (s *State) asUserdata(v Value) *Userdata {
	return arena.AsSmall[Userdata](s.arena, v.ref())
}

func (s *State) asArenaNative(v Value) *ArenaNative {
	return arena.AsSmall[ArenaNative](s.arena, v.ref())
}

func (s *State) asNative(v Value) *NativeFunc {
	if v.tag == tagStaticNative {
		return lookupStaticNative(v.staticNativeIdx())
	}
	return s.asDynNative(v)
}

func (s *State) asDynNative(v Value) *NativeFunc {
	an := arena.AsSmall[ArenaNative](s.arena, v.ref())
	nf, _ := s.goRefs.GetAs[*NativeFunc](an.goRef)
	return nf
}

//go:noinline
func (s *State) barrierBackRef(ref arena.ObjRef) {
	s.collector.BarrierBack(ref)
}

func (s *State) asShape(ref arena.ObjRef) *Shape {
	if ref == arena.NullRef {
		return nil
	}
	return arena.AsSmall[Shape](s.arena, ref)
}

func (s *State) asUpvalue(ref arena.ObjRef) *Upvalue {
	if ref == arena.NullRef {
		return nil
	}
	return arena.AsSmall[Upvalue](s.arena, ref)
}

func (s *State) asProto(ref arena.ObjRef) *ArenaProto {
	if ref == arena.NullRef {
		return nil
	}
	return arena.AsSmall[ArenaProto](s.arena, ref)
}

func (s *State) boundProtoOf(cl *Closure) *boundProto {
	return s.protos[cl.protoIdx]
}

func (s *State) mainThread() *Thread {
	if s.mainThreadRef == arena.NullRef {
		return nil
	}
	return arena.AsSmall[Thread](s.arena, s.mainThreadRef)
}

func (s *State) cur() *Thread {
	if s.curRef == arena.NullRef {
		return nil
	}
	return arena.AsSmall[Thread](s.arena, s.curRef)
}

func (s *State) registry() *Table {
	if s.registryRef == arena.NullRef {
		return nil
	}
	return arena.AsSmall[Table](s.arena, s.registryRef)
}

func (s *State) fileMeta() *Table {
	if s.fileMetaRef == arena.NullRef {
		return nil
	}
	return arena.AsSmall[Table](s.arena, s.fileMetaRef)
}

func (s *State) pkgTbl() *Table {
	if s.pkgRef == arena.NullRef {
		return nil
	}
	return arena.AsSmall[Table](s.arena, s.pkgRef)
}

func (s *State) trackHashedTable(ref arena.ObjRef) {
	t := arena.AsSmall[Table](s.arena, ref)
	if t.hdr.Flags&tblFlagTrackedHash == 0 {
		t.hdr.Flags |= tblFlagTrackedHash
		s.hashedTables = append(s.hashedTables, ref)
	}
}

// Exported State-scoped value dereference helpers for embedding callers.
func (s *State) AsString(v Value) *LuaString {
	if !v.IsString() {
		return nil
	}
	return s.asString(v)
}

func (s *State) AsTable(v Value) *Table {
	if !v.IsTable() {
		return nil
	}
	return s.asTable(v)
}

func (s *State) AsClosure(v Value) *Closure {
	if !v.isClosure() {
		return nil
	}
	return s.asClosure(v)
}

func (s *State) AsNative(v Value) *NativeFunc {
	if !v.isNative() {
		return nil
	}
	return s.asNative(v)
}

func (s *State) AsThread(v Value) *Thread {
	if !v.IsThread() {
		return nil
	}
	return s.asThread(v)
}

func (s *State) AsUserdata(v Value) *Userdata {
	if !v.IsUserdata() {
		return nil
	}
	return s.asUserdata(v)
}

// NewState creates a new Lua 5.5.1 State with the complete standard library installed,
// cloned rapidly via Arena.CloneSnapshot() from the process-wide frozen stdlib template.
// SetHost attaches an opaque host wrapper (such as *moelua.State) to this VM State.
func (s *State) SetHost(h any) { s.host = h }

// Host returns the opaque host wrapper attached via SetHost if present and assignable to T.
func (s *State) Host[T any]() (T, bool) {
	var zero T
	if s == nil {
		return zero, false
	}
	v, ok := s.host.(T)
	return v, ok
}

// NewState creates a new Lua 5.5.1 State cloned rapidly from the frozen full-stdlib template.
func NewState() *State {
	return cloneFromStdTemplate(LibAll, false)
}

// NewStateNoEnv creates a new Lua 5.5.1 State ignoring LUA_PATH/LUA_CPATH environment variables (CLI -E).
func NewStateNoEnv() *State {
	return cloneFromStdTemplate(LibAll, true)
}

// NewStateWithLibs creates a new Lua 5.5.1 State with only the standard libraries selected by mask.
func NewStateWithLibs(mask LibMask, noEnv bool) *State {
	return cloneFromStdTemplate(mask, noEnv)
}

// ArenaStats reports live memory and handle-table diagnostics for a State's noscan Arena.
type ArenaStats struct {
	AllocBytes       int64
	LiveObjects      int64
	ActivePages      int
	ActiveLargeSpans int
	BackingBytes     int64
	DynamicShortStrs int
	GoRefsLive       int
}

// ArenaStats returns a snapshot of this State's per-State noscan Arena and GoRefs usage.
func (s *State) ArenaStats() ArenaStats {
	var st ArenaStats
	if s.arena != nil {
		st.AllocBytes = s.arena.AllocBytes()
		st.LiveObjects = s.arena.LiveObjects()
		st.ActivePages = s.arena.ActivePages()
		st.ActiveLargeSpans = s.arena.ActiveLargeSpans()
		st.BackingBytes = s.arena.BackingBytes()
	}
	st.DynamicShortStrs = s.intern.LiveDynamicShort()
	if s.goRefs != nil {
		st.GoRefsLive = s.goRefs.LiveCount()
	}
	return st
}

// IsLive reports whether v refers to a currently live Arena-managed GC object in this State.
func (s *State) IsLive(v Value) bool {
	if s.arena == nil || !v.isGCObject() {
		return false
	}
	return s.arena.IsLive(v.ref())
}

// newBootstrapStateWithLibs builds a fresh State from scratch with the selected stdlibs;
// used once to construct a reusable Template snapshot.
func newBootstrapStateWithLibs(mask LibMask) *State {
	a := arena.New()
	s := &State{
		arena:            a,
		goRefs:           arena.NewGoRefs(),
		intern:           newBootstrapStringInterner(),
		protos:           []*boundProto{nil},
		nextRefID:        1,
		out:              os.Stdout,
		errOut:           os.Stderr,
		startTime:        time.Now(),
		compilerFn:       defaultCompileFunc,
		compilerReaderFn: defaultCompileReaderFunc,
	}
	s.initCollector()
	s.seedRNG(makeRandomSeed(s), 0)
	s.shapes.init(s)

	th, err := s.newThread(initFastStackCap, initFastFrameCap)
	if err != nil {
		panic(err)
	}
	th.nny = 1 // main thread is never yieldable (L->nny = 1)
	s.mainThreadRef = th.self
	s.curRef = th.self

	env := s.NewDictTable(64)
	reg := s.NewDictTable(16)
	s.registryRef = reg.self
	reg.RawSetInt(s, ridxRef, FalseValue())
	reg.RawSetInt(s, ridxGlobals, TableValue(env))
	reg.RawSetInt(s, ridxMainThread, ThreadValue(th))
	s.OpenLibs(mask)
	return s
}

// newBootstrapState builds a fresh State with the full Lua 5.5.1 stdlib.
func newBootstrapState() *State {
	return newBootstrapStateWithLibs(LibAll)
}

// SetMemoryLimit sets a per-State VM memory limit in bytes (<= 0 disables the limit).
// Allocations exceeding the limit trigger one emergency GC cycle before raising a recoverable
// Lua "not enough memory" error.
func (s *State) SetMemoryLimit(limit int64) {
	if limit < 0 {
		limit = 0
	}
	s.memLimit = limit
	s.memExceeded = false
}

// MemoryLimit returns the configured per-State VM memory limit in bytes (0 = unlimited).
func (s *State) MemoryLimit() int64 {
	return s.memLimit
}

// SetAllocHook installs or clears an allocation interceptor on this State.
func (s *State) SetAllocHook(fn AllocHook) {
	s.allocHook = fn
	s.memExceeded = false
}

// AllocHook returns the currently installed allocation interceptor, or nil.
func (s *State) AllocHook() AllocHook {
	return s.allocHook
}

func (s *State) hasMemControl() bool {
	return s.memLimit > 0 || s.allocHook != nil
}

// allowOptionalAlloc checks whether an optional internal cache allocation (e.g. shape index,
// transition table, or polymorphic IC) fits within active memory controls without raising.
func (s *State) allowOptionalAlloc(delta int64) bool {
	if delta <= 0 || !s.hasMemControl() {
		return true
	}
	cur := s.MemoryUsage()
	if s.memLimit > 0 && cur+delta > s.memLimit {
		return false
	}
	if s.allocHook != nil && !s.inAllocHook && (s.collector == nil || !s.collector.IsClosing()) {
		s.inAllocHook = true
		ok := s.allocHook(cur, cur+delta)
		s.inAllocHook = false
		if !ok {
			return false
		}
	}
	return true
}

// SetExtra attaches arbitrary host-owned data to this State (analogous to LUA_EXTRASPACE).
func (s *State) SetExtra(v any) {
	s.extra = v
}

// Extra returns the host-owned data attached via SetExtra if present and assignable to T.
func (s *State) Extra[T any]() (T, bool) {
	v, ok := s.extra.(T)
	return v, ok
}

// MemoryUsage returns the current VM-accounted memory usage in bytes.
func (s *State) MemoryUsage() int64 {
	var arenaBytes int64
	if s.arena != nil {
		arenaBytes = s.arena.AllocBytes()
	}
	if s.intern.bootstrapping && s.intern.bootArena != nil {
		arenaBytes += s.intern.bootArena.AllocBytes()
	}
	n := arenaBytes + s.extraMemBytes + s.tempBytes
	if n < 0 {
		return 0
	}
	return n
}

func (s *State) memError() *LuaError {
	return &LuaError{
		Val:      StringValue(s.intern.Intern("not enough memory")),
		msg:      "not enough memory",
		hasMsg:   true,
		isMemErr: true,
	}
}

func isMemError(err error) bool {
	if le, ok := err.(*LuaError); ok && le.isMemErr {
		return true
	}
	var le2 *LuaError
	return errors.As(err, &le2) && le2.isMemErr
}

// ConsumeMemErr returns and clears a pending deferred memory-limit error (or uncatchable abort error)
// from table mutation.
func (s *State) ConsumeMemErr() error {
	if s.abortErr != nil {
		err := s.abortErr
		if s.nCcalls == 0 {
			s.abortErr = nil
		}
		s.memExceeded = false
		return err
	}
	if s.memExceeded {
		s.memExceeded = false
		return s.memError()
	}
	return nil
}

// checkMem verifies that allocating delta bytes stays within hard safety bounds, s.memLimit,
// and s.allocHook. On limit pressure or hook refusal it runs an emergency GC cycle (without
// invoking __gc finalizers, matching PUC-Rio Lua's emergency collector) and retries once.
func (s *State) checkMem(delta int64) error {
	const hardSingleAllocLimit = 1 << 30 // 1 GiB single allocation guard against Go OOM fatal
	if delta < 0 || delta > hardSingleAllocLimit {
		return s.memError()
	}
	if delta == 0 {
		return nil
	}
	cur := s.MemoryUsage()
	overLimit := s.memLimit > 0 && cur+delta > s.memLimit
	if overLimit && delta > s.memLimit {
		return s.memError()
	}
	hookDenied := false
	if !overLimit && s.allocHook != nil && !s.inAllocHook && (s.collector == nil || !s.collector.IsClosing()) {
		s.inAllocHook = true
		ok := s.allocHook(cur, cur+delta)
		s.inAllocHook = false
		if !ok {
			hookDenied = true
		}
	}
	if overLimit || hookDenied {
		prevInHook := s.inAllocHook
		s.inAllocHook = true
		s.collectEmergency()
		s.inAllocHook = prevInHook
		if s.abortErr != nil {
			return s.abortErr
		}
		cur = s.MemoryUsage()
		if s.memLimit > 0 && cur+delta > s.memLimit {
			return s.memError()
		}
		if s.allocHook != nil && !s.inAllocHook && (s.collector == nil || !s.collector.IsClosing()) {
			s.inAllocHook = true
			ok := s.allocHook(cur, cur+delta)
			s.inAllocHook = false
			if !ok {
				return s.memError()
			}
		}
	}
	return nil
}

// checkMemWithRoots behaves like checkMem, temporarily rooting up to three live Values
// across emergency GC when allocation pressure or AllocHook triggers a collection.
func (s *State) checkMemWithRoots(delta int64, r1, r2, r3 Value) error {
	if s.allocHook != nil || (s.memLimit > 0 && s.MemoryUsage()+delta > s.memLimit) {
		if s.memLimit > 0 && delta > s.memLimit {
			return s.memError()
		}
		mark := s.PinTempMark()
		s.PinTemp(r1)
		s.PinTemp(r2)
		s.PinTemp(r3)
		err := s.checkMem(delta)
		s.UnpinTemp(mark)
		return err
	}
	return s.checkMem(delta)
}

func isGCRootable(v Value) bool {
	return v.isGCObject()
}

// ensureStackWithRoots grows th.stack to hold need slots while rooting extra and args
// across any emergency GC triggered when memory control is active. Zero overhead when stack fits.
func (s *State) ensureStackWithRoots(th *Thread, need int, extra Value, args []Value) error {
	if need+stackSlack <= th.stackLen {
		return nil
	}
	if s.hasMemControl() {
		mark := s.PinTempMark()
		s.PinTemp(extra)
		for _, a := range args {
			s.PinTemp(a)
		}
		err := th.ensureStack(s, need)
		s.UnpinTemp(mark)
		return err
	}
	return th.ensureStack(s, need)
}

// ensureFrameCapWithRoots grows th.frames to hold need entries while rooting extra and args
// across any emergency GC triggered when memory control is active. Zero overhead when frames fit.
func (s *State) ensureFrameCapWithRoots(th *Thread, need, limit int, extra Value, args []Value) error {
	if need <= th.framesCap {
		return nil
	}
	if s.hasMemControl() {
		mark := s.PinTempMark()
		s.PinTemp(extra)
		for _, a := range args {
			s.PinTemp(a)
		}
		err := th.ensureFrameCap(s, need, limit)
		s.UnpinTemp(mark)
		return err
	}
	return th.ensureFrameCap(s, need, limit)
}

// SetCompiler registers a source-to-bytecode compiler for load()/loadfile()/dofile()/require().
func (s *State) SetCompiler(fn CompileFunc) {
	s.compilerFn = fn
	s.compilerReaderFn = nil
}

// SetOutput redirects print() output (useful for differential testing and benchmarks).
func (s *State) SetOutput(w io.Writer) { s.out = w }

// SetErrOutput redirects warn() output.
func (s *State) SetErrOutput(w io.Writer) { s.errOut = w }

// SetWarnHook installs an optional warning handler (matching lua_setwarnf) that
// receives all Lua warn() calls, __gc warnings, and host Warning() emissions.
// Passing nil restores default stderr warning behavior.
func (s *State) SetWarnHook(fn func(msg string, toCont bool)) {
	s.warnHook = fn
	s.warnBuf = ""
}

// SetWarnings enables or disables Lua warning emission (equivalent to warn("@on") / lua -W).
func (s *State) SetWarnings(on bool) { s.warnOn = on }

// EmitWarning emits a Lua warning if warnings are currently enabled (matching lua_warning).
func (s *State) EmitWarning(msg string) { s.emitWarning(msg) }

// SetGCGenerational switches this State's GC mode to generational (matching lua.c startup).
func (s *State) SetGCGenerational() {
	if s.collector != nil {
		s.collector.SetMode(arena.ModeGenMinor)
	}
}

// ToStringValue converts v to a Go string honoring __tostring / __name metamethods
// (matching PUC-Rio luaL_tolstring without consulting global _G.tostring).
func (s *State) ToStringValue(v Value) (string, error) { return s.toStringValue(v) }

// TracebackFromNative formats a Lua 5.5 stack traceback starting just below the given
// native function (skipping self if a frameNative was pushed by debug hooks).
func (s *State) TracebackFromNative(msg string, self *NativeFunc) string {
	th := s.cur()
	level := 0
	if s.topFrameIsNative(th, self) {
		level = 1
	}
	return s.formatTraceback(th, msg, true, level)
}

// SetInterruptFlag attaches an atomic interrupt flag polled periodically in runHooked
// (used by CLI SIGINT handling; leaves fast run() completely untouched when nil).
func (s *State) SetInterruptFlag(flag *atomic.Bool) { s.intrFlag = flag }

// InChildExec reports whether this State is currently waiting on an os.execute child process.
func (s *State) InChildExec() bool { return s.childExecDepth.Load() > 0 }

// SetContext attaches a context for cooperative VM cancellation / timeout.
func (s *State) SetContext(ctx context.Context) {
	if ctx != nil && ctx.Done() == nil {
		ctx = nil
	}
	s.ctx = ctx
	s.abortErr = nil
}

// SetInstructionLimit sets the maximum number of Lua VM instructions this State may execute
// before aborting with ErrInstructionLimit, and resets the instruction counter to 0.
func (s *State) SetInstructionLimit(limit int64) {
	if limit < 0 {
		limit = 0
	}
	s.insnLimit = limit
	s.insnCount = 0
	s.abortErr = nil
}

// ResetInstructionCount resets the executed instruction counter to 0.
func (s *State) ResetInstructionCount() {
	s.insnCount = 0
	s.abortErr = nil
}

// InstructionsExecuted returns the number of VM instructions counted while an instruction limit is active.
func (s *State) InstructionsExecuted() int64 { return s.insnCount }

func (s *State) hasInterruptControl() bool {
	return s.intrFlag != nil || s.ctx != nil || s.insnLimit > 0
}

// canFastAsyncInterrupt reports whether the active native execution path (JIT or Plan 9 asm)
// has periodic poll safepoints that can service intrFlag and ctx.Done() without falling back
// to the per-instruction runHooked loop.
func (s *State) canFastAsyncInterrupt() bool {
	return (s.jit != nil && s.jit.enabled) || asmDispatchEnabled
}

// needsHookedRun reports whether execution must use runHooked instead of runFast.
// Debug hooks and exact instruction limits always require runHooked; async SIGINT / context
// cancellation only requires runHooked when neither JIT nor Plan 9 asm polling is active.
func (s *State) needsHookedRun(th *Thread) bool {
	if (th.hookMask != 0 && !th.inHook && !th.suppressHook) || s.insnLimit > 0 {
		return true
	}
	if (s.intrFlag != nil || s.ctx != nil) && !s.canFastAsyncInterrupt() {
		return true
	}
	return false
}

// checkAsyncInterrupt services asynchronous cancellation (SIGINT flag or context.Context)
// at native poll and frame boundaries. When syncPC is true, ev.frames[ev.ci].pc is synced
// to pc before raising a catchable SIGINT error so tracebacks report the exact line.
//
//go:noinline
func (s *State) checkAsyncInterrupt(th *Thread, ev *frameEnv, pc int, syncPC bool, entryDepth int) (reload bool, err error) {
	if s.abortErr != nil {
		return false, s.abortErr
	}
	if s.intrFlag != nil && s.intrFlag.Load() {
		s.intrFlag.Store(false)
		if syncPC {
			frames := th.framesSlice(s.arena)
			if ev.ci >= 0 && ev.ci < len(frames) {
				frames[ev.ci].pc = pc
			}
		}
		lerr := &LuaError{Val: StringValue(s.intern.Intern("interrupted!"))}
		if s.handleError(th, entryDepth, lerr) {
			return true, nil
		}
		return false, lerr
	}
	if s.ctx != nil {
		if cerr := s.ctx.Err(); cerr != nil {
			s.abortErr = cerr
			return false, cerr
		}
	}
	return false, nil
}

func (s *State) checkNativeCancelStep() error {
	if s.abortErr != nil {
		return s.abortErr
	}
	if s.insnLimit > 0 {
		s.insnCount += 1024
		if s.insnCount > s.insnLimit {
			s.abortErr = ErrInstructionLimit
			return ErrInstructionLimit
		}
	}
	if s.ctx != nil {
		if err := s.ctx.Err(); err != nil {
			s.abortErr = err
			return err
		}
	}
	return nil
}

func (s *State) nativeCancelFunc() func() error {
	if s.ctx == nil && s.insnLimit <= 0 {
		return nil
	}
	return s.checkNativeCancelStep
}

func (s *State) dynamicNativeCancelFunc() func() error {
	return func() error {
		if s.ctx == nil && s.insnLimit <= 0 && s.abortErr == nil {
			return nil
		}
		return s.checkNativeCancelStep()
	}
}

// UserdataData returns the Go host payload stored on userdata u via State.goRefs
// (or the Arena []byte backing slice for byte-block userdata) if assignable to T.
func (s *State) UserdataData[T any](u *Userdata) (T, bool) {
	var zero T
	if s == nil || u == nil {
		return zero, false
	}
	if u.hdr.Flags&udFlagBytes != 0 {
		b, ok := s.UserdataBytes(u)
		if !ok {
			return zero, false
		}
		v, ok := any(b).(T)
		return v, ok
	}
	if u.dataRef == arena.NullGoHandle || s.goRefs == nil {
		return zero, false
	}
	return s.goRefs.GetAs[T](u.dataRef)
}

// SetUserdataData updates the Go host payload stored on userdata u via State.goRefs.
func (s *State) SetUserdataData(u *Userdata, data any) {
	if u == nil || s.goRefs == nil {
		return
	}
	if u.dataRef != arena.NullGoHandle {
		s.goRefs.Free(u.dataRef)
		u.dataRef = arena.NullGoHandle
	}
	if data != nil {
		u.dataRef = s.goRefs.Alloc(data)
	}
}

// UserdataMeta returns the metatable Table of userdata u, or nil.
func (s *State) UserdataMeta(u *Userdata) *Table {
	if u == nil || u.metaRef == arena.NullRef {
		return nil
	}
	return arena.AsSmall[Table](s.arena, u.metaRef)
}

// UserdataUValues returns the Lua user-value slice of userdata u.
func (s *State) UserdataUValues(u *Userdata) []Value {
	if u == nil {
		return nil
	}
	return u.uvalsSlice(s.arena)
}

// SetUserdataUValue sets user value idx on userdata u with a GC write barrier.
func (s *State) SetUserdataUValue(u *Userdata, idx int, v Value) {
	if u == nil || idx < 0 || idx >= int(u.nUValues) {
		return
	}
	u.uvalsSlice(s.arena)[idx] = v
	if v.isGCObject() && u.hdr.IsBlack() {
		s.collector.Barrier(u.self, v.ref())
	}
}

// SetUserdataGCRefs stores internal GC-traced Lua values on userdata u (e.g. io.lines file ref).
func (s *State) SetUserdataGCRefs(u *Userdata, refs []Value) error {
	if u == nil {
		return nil
	}
	if u.gcRefsRef != arena.NullRef {
		s.arena.Free(u.gcRefsRef)
		u.gcRefsRef = arena.NullRef
		u.nGCRefs = 0
	}
	if len(refs) == 0 {
		return nil
	}
	ref, err := s.arena.Alloc(len(refs) * int(unsafe.Sizeof(Value{})))
	if err != nil {
		return err
	}
	s.collector.AddDebt(int64(s.arena.SlotSize(ref)))
	copy(arena.SliceFast[Value](s.arena, ref, 0, len(refs)), refs)
	u.gcRefsRef = ref
	u.nGCRefs = uint32(len(refs))
	if u.hdr.IsBlack() {
		for _, v := range refs {
			if v.isGCObject() {
				s.collector.Barrier(u.self, v.ref())
			}
		}
	}
	return nil
}

// NativeValue wraps a Go *NativeFunc as a Lua Value owned by this State.
// Stdlib static builtins use the immutable process-wide static table; all other
// native callbacks allocate a per-State ArenaNative bridged via GoRefs.
func (s *State) NativeValue(nf *NativeFunc) Value {
	if nf == nil {
		return NilValue()
	}
	staticNativeMu.Lock()
	idx, ok := staticNativeBy[nf]
	staticNativeMu.Unlock()
	if ok {
		return staticNativeValue(idx)
	}
	v, err := s.allocArenaNative(nf)
	if err != nil {
		s.memExceeded = true
		return NilValue()
	}
	return v
}

// allocStaticNative registers a process-wide immutable stdlib builtin and returns its Value.
func (s *State) allocStaticNative(nf *NativeFunc) Value {
	return staticNativeValue(registerStaticNative(nf))
}

func (s *State) allocArenaNative(nf *NativeFunc) (Value, error) {
	ref, err := s.collector.Alloc(int(unsafe.Sizeof(ArenaNative{})), gcKindNative)
	if err != nil {
		return NilValue(), err
	}
	an := arena.AsSmall[ArenaNative](s.arena, ref)
	an.self = ref
	an.goRef = s.goRefs.Alloc(nf)
	an.numUpvals = nf.NumUpvals
	an.intrinsic = nf.Intrinsic
	if nf.Collectable {
		an.hdr.Flags |= natFlagCollectable
	}
	if len(nf.upvals) > 0 {
		uref, uerr := s.arena.Alloc(len(nf.upvals) * int(unsafe.Sizeof(Value{})))
		if uerr != nil {
			return NilValue(), uerr
		}
		s.collector.AddDebt(int64(s.arena.SlotSize(uref)))
		copy(arena.SliceFast[Value](s.arena, uref, 0, len(nf.upvals)), nf.upvals)
		an.upvalsRef = uref
		an.nUpvals = uint16(len(nf.upvals))
	}
	return ArenaNativeValue(an), nil
}

// materializeLuaError caches a cloned Go string message on an uncaught *LuaError when it
// escapes to the Go host so err.Error() and FormatError(err) remain valid across subsequent
// Lua GC cycles or State.Close().
func (s *State) materializeLuaError(err error) error {
	if err == nil {
		return nil
	}
	if le, ok := err.(*LuaError); ok && !le.hasMsg {
		le.msg = s.FormatValue(le.Val)
		le.hasMsg = true
	}
	return err
}

// FormatError formats an error (calling __tostring on non-string error objects per lua.c:msghandler).
func (s *State) FormatError(err error) string {
	if err == nil {
		return ""
	}
	var le *LuaError
	if errors.As(err, &le) {
		v := le.Val
		if v.IsString() {
			if le.hasMsg {
				return le.msg
			}
			return strings.Clone(s.asString(v).Str())
		}
		if v.IsNumber() {
			return s.FormatValue(v)
		}
		if tm := s.getTMByObj(v, TMToString); !tm.IsNil() {
			res, terr := s.Call(tm, v)
			if terr == nil && len(res) > 0 && res[0].IsString() {
				return strings.Clone(s.asString(res[0]).Str())
			}
		}
		return fmt.Sprintf("error object is a %s value", v.TypeName())
	}
	return err.Error()
}

func (s *State) globalEnvValue() Value {
	reg := s.registry()
	if reg == nil {
		return NilValue()
	}
	return reg.RawGetInt(s, ridxGlobals)
}

// GlobalEnv returns the current global environment table at registry[LUA_RIDX_GLOBALS],
// or nil if Lua replaced registry[2] with a non-table value.
func (s *State) GlobalEnv() *Table {
	if v := s.globalEnvValue(); v.IsTable() {
		return s.asTable(v)
	}
	return nil
}

// Registry returns the State's Lua registry table (LUA_REGISTRYINDEX).
func (s *State) Registry() *Table { return s.registry() }

// PreloadTable returns the State's active registry _PRELOAD table, recreating it
// on the registry if Lua replaced or cleared debug.getregistry()._PRELOAD.
func (s *State) PreloadTable() *Table {
	reg := s.registry()
	if reg == nil {
		return nil
	}
	key := s.intern.Intern("_PRELOAD")
	if v := reg.RawGetStr(s, key); v.IsTable() {
		return s.asTable(v)
	}
	t := s.newLibTable(0, 4)
	if t == nil {
		return nil
	}
	pin := s.pinRuntime(TableValue(t))
	defer s.unpinRuntime(pin)
	reg.RawSetStr(s, key, TableValue(t))
	if s.memExceeded {
		return nil
	}
	return t
}

// Intern interns a Go string into this State's string table.
func (s *State) Intern(str string) *LuaString { return s.intern.Intern(str) }

// LookupString looks up str without populating the short-string intern cache.
func (s *State) LookupString(str string) (*LuaString, bool) {
	if len(str) <= maxShortStringLen {
		return s.intern.lookupExistingShort(str)
	}
	return newTransientLongString(str), true
}

// SetGlobal installs a global variable in the current global environment table.
func (s *State) SetGlobal(name string, v Value) {
	if env := s.GlobalEnv(); env != nil {
		env.RawSetStr(s, s.intern.Intern(name), v)
	}
}

// GetGlobal retrieves a global variable from the current global environment table
// without interning unseen short names.
func (s *State) GetGlobal(name string) Value {
	env := s.GlobalEnv()
	if env == nil {
		return NilValue()
	}
	ls, ok := s.LookupString(name)
	if !ok {
		return NilValue()
	}
	return env.RawGetStr(s, ls)
}

func (s *State) allocProtoSlot(bp *boundProto) uint32 {
	if n := len(s.freeProtoIDs); n > 0 {
		idx := s.freeProtoIDs[n-1]
		s.freeProtoIDs = s.freeProtoIDs[:n-1]
		s.protos[idx] = bp
		return idx
	}
	if len(s.protos) == 0 {
		s.protos = []*boundProto{nil}
	}
	idx := uint32(len(s.protos))
	s.protos = append(s.protos, bp)
	return idx
}

func (s *State) bindProto(p *bytecode.Proto) (*ArenaProto, *boundProto, error) {
	return s.bindProtoWithCache(p, nil)
}

func (s *State) bindProtoWithCache(p *bytecode.Proto, longStrs map[string]*LuaString) (*ArenaProto, *boundProto, error) {
	ref, err := s.collector.Alloc(int(unsafe.Sizeof(ArenaProto{})), gcKindProto)
	if err != nil {
		return nil, nil, err
	}
	ap := arena.AsSmall[ArenaProto](s.arena, ref)
	ap.self = ref

	var consts []Value
	if len(p.Consts) > 0 {
		cref, cerr := s.arena.Alloc(len(p.Consts) * int(unsafe.Sizeof(Value{})))
		if cerr != nil {
			return nil, nil, cerr
		}
		s.collector.AddDebt(int64(s.arena.SlotSize(cref)))
		ap.constsRef = cref
		ap.nConsts = uint32(len(p.Consts))
		consts = arena.SliceFast[Value](s.arena, cref, 0, len(p.Consts))
		for i, c := range p.Consts {
			switch c.Kind {
			case bytecode.ConstNil:
				consts[i] = NilValue()
			case bytecode.ConstFalse:
				consts[i] = FalseValue()
			case bytecode.ConstTrue:
				consts[i] = TrueValue()
			case bytecode.ConstInt:
				consts[i] = IntValue(c.Int)
			case bytecode.ConstFloat:
				consts[i] = FloatValue(c.Float)
			case bytecode.ConstString:
				var ls *LuaString
				if len(c.Str) > maxShortStringLen && longStrs != nil {
					if cached, ok := longStrs[c.Str]; ok {
						ls = cached
					} else {
						ls = s.intern.Intern(c.Str)
						longStrs[c.Str] = ls
					}
				} else {
					ls = s.intern.Intern(c.Str)
				}
				consts[i] = StringValue(ls)
			}
		}
	}

	var ics []ICEntry
	if OptimizeEnabled && p.ICCount > 0 {
		icref, icerr := s.arena.AllocZeroed(int(p.ICCount) * int(unsafe.Sizeof(ICEntry{})))
		if icerr != nil {
			return nil, nil, icerr
		}
		s.collector.AddDebt(int64(s.arena.SlotSize(icref)))
		ap.icRef = icref
		ap.nIC = uint32(p.ICCount)
		ics = arena.SliceFast[ICEntry](s.arena, icref, 0, int(p.ICCount))
	}

	var subs []arena.ObjRef
	if len(p.Protos) > 0 {
		sref, serr := s.arena.AllocZeroed(len(p.Protos) * int(unsafe.Sizeof(arena.ObjRef(0))))
		if serr != nil {
			return nil, nil, serr
		}
		s.collector.AddDebt(int64(s.arena.SlotSize(sref)))
		ap.subRef = sref
		ap.nSub = uint32(len(p.Protos))
		subs = arena.SliceFast[arena.ObjRef](s.arena, sref, 0, len(p.Protos))
		for i, sub := range p.Protos {
			subAP, _, berr := s.bindProtoWithCache(sub, longStrs)
			if berr != nil {
				return nil, nil, berr
			}
			subs[i] = subAP.self
		}
	}

	goBytes := protoGoBytes(p)
	bp := &boundProto{
		proto:     p,
		insns:     codeOf(p.Code),
		consts:    consts,
		icSlots:   p.ICSlot,
		ic:        ics,
		sub:       subs,
		arenaRef:  ref,
		goBytes:   goBytes,
		numParams: p.NumParams,
		maxStack:  p.MaxStackSize,
		isVararg:  p.IsVararg(),
	}
	idx := s.allocProtoSlot(bp)
	bp.protoIdx = idx
	ap.protoIdx = idx
	s.extraMemBytes += goBytes
	s.collector.AddDebt(goBytes)
	return ap, bp, nil
}

// protoGoBytes returns the Go-side retained storage for one immutable *bytecode.Proto
// (excluding Arena-allocated consts/IC/sub buffers already counted in Arena.AllocBytes).
func protoGoBytes(p *bytecode.Proto) int64 {
	if p == nil {
		return 0
	}
	n := int64(192) // Proto + boundProto headers
	n += int64(len(p.Source))
	n += int64(len(p.Code)) * 4
	n += int64(len(p.Consts)) * 24
	n += int64(len(p.Upvalues)) * 24
	for _, uv := range p.Upvalues {
		n += int64(len(uv.Name))
	}
	n += int64(len(p.Protos)) * 8
	n += int64(len(p.LineInfo))
	n += int64(len(p.AbsLineInfo)) * 8
	n += int64(len(p.LocVars)) * 24
	for _, lv := range p.LocVars {
		n += int64(len(lv.Name))
	}
	n += int64(len(p.ICSlot)) * 4
	return n
}

func protoOwnBytes(p *bytecode.Proto, withIC bool) int64 {
	if p == nil {
		return 0
	}
	n := protoGoBytes(p) +
		arenaAllocSize(int64(unsafe.Sizeof(ArenaProto{}))) +
		arenaAllocSize(int64(len(p.Consts))*int64(unsafe.Sizeof(Value{}))) +
		arenaAllocSize(int64(len(p.Protos))*int64(unsafe.Sizeof(arena.ObjRef(0))))
	if withIC && p.ICCount > 0 {
		n += arenaAllocSize(int64(p.ICCount) * int64(unsafe.Sizeof(ICEntry{})))
	}
	return n
}

// protoTreeBytes estimates the total retained storage for a Proto tree,
// deduplicating string constant payloads within the tree.
func protoTreeBytes(p *bytecode.Proto, withIC bool) int64 {
	if p == nil {
		return 0
	}
	var seen map[string]struct{}
	var walk func(cur *bytecode.Proto) int64
	walk = func(cur *bytecode.Proto) int64 {
		total := protoOwnBytes(cur, withIC)
		for _, c := range cur.Consts {
			if c.Kind == bytecode.ConstString {
				if seen == nil {
					seen = make(map[string]struct{}, 16)
				}
				if _, ok := seen[c.Str]; !ok {
					seen[c.Str] = struct{}{}
					total += arenaAllocSize(int64(luaStringHeaderSize) + int64(len(c.Str)))
				}
			}
		}
		for _, sub := range cur.Protos {
			total += walk(sub)
		}
		return total
	}
	return walk(p)
}

func loadPreflightBytes(p *bytecode.Proto, withIC bool) int64 {
	if p == nil {
		return 0
	}
	return arenaAllocSize(int64(unsafe.Sizeof(Closure{}))) +
		arenaAllocSize(int64(len(p.Upvalues))*int64(unsafe.Sizeof(arena.ObjRef(0)))) +
		int64(len(p.Upvalues))*arenaAllocSize(int64(unsafe.Sizeof(Upvalue{}))) +
		protoTreeBytes(p, withIC)
}

func (s *State) allocClosedUpval(val Value) (*Upvalue, error) {
	ref, err := s.collector.Alloc(int(unsafe.Sizeof(Upvalue{})), gcKindUpvalue)
	if err != nil {
		return nil, err
	}
	uv := arena.AsSmall[Upvalue](s.arena, ref)
	uv.self = ref
	uv.closed = val
	return uv, nil
}

func (s *State) allocClosure(ap *ArenaProto, bp *boundProto, nUpvals int) (*Closure, error) {
	ref, err := s.collector.Alloc(int(unsafe.Sizeof(Closure{})), gcKindClosure)
	if err != nil {
		return nil, err
	}
	cl := arena.AsSmall[Closure](s.arena, ref)
	cl.self = ref
	cl.protoRef = ap.self
	cl.protoIdx = bp.protoIdx
	if nUpvals > 0 {
		uref, uerr := s.arena.AllocZeroed(nUpvals * int(unsafe.Sizeof(arena.ObjRef(0))))
		if uerr != nil {
			return nil, uerr
		}
		s.collector.AddDebt(int64(s.arena.SlotSize(uref)))
		cl.upvalsRef = uref
		cl.nUpvals = uint16(nUpvals)
	}
	return cl, nil
}

// Load instantiates an immutable verified *bytecode.Proto as a top-level Closure with _ENV as upvalue 0.
func (s *State) Load(p *bytecode.Proto) (*Closure, error) {
	if s.hasMemControl() {
		chunkBytes := loadPreflightBytes(p, OptimizeEnabled)
		if err := s.checkMem(chunkBytes); err != nil {
			return nil, err
		}
	}
	ap, bp, err := s.bindProtoWithCache(p, make(map[string]*LuaString))
	if err != nil {
		return nil, err
	}
	cl, err := s.allocClosure(ap, bp, len(p.Upvalues))
	if err != nil {
		return nil, err
	}
	if cl.nUpvals > 0 {
		ups := cl.upvalsSlice(s.arena)
		u0, uerr := s.allocClosedUpval(s.globalEnvValue())
		if uerr != nil {
			return nil, uerr
		}
		ups[0] = u0.self
		for i := 1; i < len(ups); i++ {
			ui, uerr := s.allocClosedUpval(NilValue())
			if uerr != nil {
				return nil, uerr
			}
			ups[i] = ui.self
		}
	}
	return cl, nil
}

// UndumpAndLoad decodes, verifies, and loads a Lua 5.5.1 binary chunk.
func (s *State) UndumpAndLoad(chunk []byte) (*Closure, error) {
	p, err := s.undumpBytes(chunk)
	if err != nil {
		return nil, err
	}
	return s.Load(p)
}

// Call invokes a Lua closure or native function on the current Thread and returns its results.
func (s *State) Call(fn Value, args ...Value) ([]Value, error) {
	return s.callOnThread(s.cur(), fn, args)
}

// Call1 invokes fn(args...) and returns its first result (or NilValue if none) with zero
// return-slice allocation on the hot Lua/FastFn paths.
func (s *State) Call1(fn Value, args ...Value) (Value, error) {
	return s.call1OnThread(s.cur(), fn, args)
}

// CallProtected invokes fn(args...) in protected mode with message handler msgh
// (analogous to lua_pcall with a C message handler, without pushing a Lua xpcall wrapper frame).
func (s *State) CallProtected(fn Value, msgh Value, args ...Value) ([]Value, Value, bool, error) {
	return s.callProtectedMode(fn, msgh, !msgh.IsNil(), args, true, NilValue())
}

func (s *State) callProtectedMode(fn Value, msgh Value, isXP bool, args []Value, topProtected bool, nativeFn Value) ([]Value, Value, bool, error) {
	res, errVal, status, abortErr := s.callProtectedModeStatus(fn, msgh, isXP, args, topProtected, nativeFn)
	return res, errVal, status == 0 && abortErr == nil, abortErr
}

func (s *State) callProtectedModeStatus(fn Value, msgh Value, isXP bool, args []Value, topProtected bool, nativeFn Value) ([]Value, Value, int, error) {
	th := s.cur()
	if s.nCcalls == 0 {
		s.abortErr = nil
	}
	if s.abortErr != nil {
		err := s.abortErr
		if s.nCcalls == 0 {
			s.abortErr = nil
		}
		return nil, NilValue(), 2, err
	}
	if s.ctx != nil {
		if err := s.ctx.Err(); err != nil {
			s.abortErr = err
			return nil, NilValue(), 2, err
		}
	}
	if s.insnLimit > 0 && s.insnCount > s.insnLimit {
		s.abortErr = ErrInstructionLimit
		return nil, NilValue(), 2, ErrInstructionLimit
	}
	cLimit := maxCCalls
	if th.inErrHandler {
		cLimit = maxCCallsErrHandler
	}
	if s.nCcalls >= cLimit {
		return nil, StringValue(s.intern.Intern("C stack overflow")), 2, nil
	}
	s.nCcalls++
	th.nny++
	defer func() {
		th.nny--
		s.nCcalls--
		if s.nCcalls == 0 {
			s.abortErr = nil
		}
	}()
	savedTop := th.top
	base := savedTop
	frames := th.framesSlice(s.arena)
	for fi := range th.nframe {
		cf := &frames[fi]
		if cf.kind == frameLua && cf.clRef != arena.NullRef {
			cl := arena.AsSmall[Closure](s.arena, cf.clRef)
			if end := cf.base + int(s.boundProtoOf(cl).maxStack); end > base {
				base = end
			}
		}
	}
	var nargs int
	if isXP {
		rootArgs := make([]Value, 2+len(args))
		rootArgs[0] = nativeFn
		rootArgs[1] = msgh
		copy(rootArgs[2:], args)
		if err := s.ensureStackWithRoots(th, base+3+len(args)+8, fn, rootArgs); err != nil {
			st := 2
			if isMemError(err) {
				st = 4
			}
			return nil, errorToLuaValue(s, err), st, nil
		}
		stack := th.stackSlice(s.arena)
		stack[base] = nativeFn
		stack[base+1] = fn
		stack[base+2] = msgh
		copy(stack[base+3:base+3+len(args)], args)
		th.top = base + 3 + len(args)
		nargs = 2 + len(args)
	} else {
		rootArgs := make([]Value, 1+len(args))
		rootArgs[0] = nativeFn
		copy(rootArgs[1:], args)
		if err := s.ensureStackWithRoots(th, base+2+len(args)+8, fn, rootArgs); err != nil {
			st := 2
			if isMemError(err) {
				st = 4
			}
			return nil, errorToLuaValue(s, err), st, nil
		}
		stack := th.stackSlice(s.arena)
		stack[base] = nativeFn
		stack[base+1] = fn
		copy(stack[base+2:base+2+len(args)], args)
		th.top = base + 2 + len(args)
		nargs = 1 + len(args)
	}
	setupEnd := base + 1 + nargs
	th.noteStack(setupEnd)
	entryDepth := th.nframe
	clearTop := func() {
		th.nframe = entryDepth
		stack := th.stackSlice(s.arena)
		fslice := th.framesSlice(s.arena)
		if entryDepth == 0 && th.openUpvalsLen == 0 {
			if end := min(max(th.highStack, th.top, setupEnd), len(stack)); base < end {
				fillNil(stack[base:end])
			}
			if hf := min(th.highFrames, len(fslice)); hf > 0 {
				clear(fslice[:hf])
			}
			th.highStack = base
			th.highFrames = 0
		} else {
			if base < len(stack) {
				end := min(max(th.highStack, th.top, setupEnd), len(stack))
				if base < end {
					fillNil(stack[base:end])
				}
			}
			if hf := min(th.highFrames, len(fslice)); entryDepth < hf {
				clear(fslice[entryDepth:hf])
				th.highFrames = entryDepth
			}
		}
		th.top = savedTop
	}
	abortCleanup := func(uerr error) {
		s.abortErr = uerr
		th.discardNativeTBCAtOrAbove(s, entryDepth)
		th.discardTBCAtOrAbove(s, base)
		th.closeUpvals(s, base)
		clearTop()
	}
	s.lastProtErrStatus = 0
	pushed, err := s.pushProtectedCallMode(th, base, nargs, -1, isXP, entryDepth, topProtected)
	if err != nil {
		if errors.Is(err, errCoroCloseSelf) {
			return nil, NilValue(), 2, err
		}
		if isUncatchableErr(err) {
			abortCleanup(err)
			return nil, NilValue(), 2, err
		}
		st := 2
		if isMemError(err) {
			st = 4
		} else if le, ok := err.(*LuaError); ok && le.isErrErr {
			st = 5
		}
		th.discardNativeTBCAtOrAbove(s, entryDepth)
		th.discardTBCAtOrAbove(s, base)
		th.closeUpvals(s, base)
		clearTop()
		return nil, errorToLuaValue(s, err), st, nil
	}
	if pushed {
		runErr := s.runThread(th, entryDepth)
		if uerr := th.uncaughtErr(s); uerr != nil {
			runErr = uerr
			th.setUncaughtErr(s, nil)
		}
		if runErr == nil && s.abortErr != nil {
			runErr = s.abortErr
		}
		if runErr != nil {
			if errors.Is(runErr, errCoroCloseSelf) {
				return nil, NilValue(), 2, runErr
			}
			if isUncatchableErr(runErr) {
				abortCleanup(runErr)
				return nil, NilValue(), 2, runErr
			}
			st := 2
			if isMemError(runErr) {
				st = 4
			} else if le, ok := runErr.(*LuaError); ok && le.isErrErr {
				st = 5
			}
			th.discardNativeTBCAtOrAbove(s, entryDepth)
			th.discardTBCAtOrAbove(s, base)
			th.closeUpvals(s, base)
			clearTop()
			return nil, errorToLuaValue(s, runErr), st, nil
		}
	}
	if s.gcNeedsCheck() {
		s.gcCheckStep(th.top)
		if s.abortErr != nil {
			uerr := s.abortErr
			abortCleanup(uerr)
			return nil, NilValue(), 2, uerr
		}
	}
	nres := th.top - base
	if nres <= 0 {
		clearTop()
		return nil, NilValue(), 0, nil
	}
	stack := th.stackSlice(s.arena)
	if stack[base].isFalsy() {
		ev := NilValue()
		if nres > 1 {
			ev = stack[base+1]
		}
		st := int(s.lastProtErrStatus)
		if st == 0 {
			st = 2
		}
		s.lastProtErrStatus = 0
		clearTop()
		return nil, ev, st, nil
	}
	var res []Value
	if nres > 1 {
		res = make([]Value, nres-1)
		copy(res, stack[base+1:th.top])
	}
	clearTop()
	return res, NilValue(), 0, nil
}

func slicesOverlapValues(a, b []Value) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	aStart := uintptr(unsafe.Pointer(unsafe.SliceData(a)))
	aEnd := aStart + uintptr(len(a))*unsafe.Sizeof(Value{})
	bStart := uintptr(unsafe.Pointer(unsafe.SliceData(b)))
	bEnd := bStart + uintptr(len(b))*unsafe.Sizeof(Value{})
	return aStart < bEnd && bStart < aEnd
}

func (s *State) callOnThread(th *Thread, fn Value, args []Value) ([]Value, error) {
	if s.nCcalls == 0 {
		s.abortErr = nil
	}
	if s.abortErr != nil {
		return nil, s.abortErr
	}
	if s.ctx != nil {
		if err := s.ctx.Err(); err != nil {
			s.abortErr = err
			return nil, err
		}
	}
	if s.insnLimit > 0 && s.insnCount > s.insnLimit {
		s.abortErr = ErrInstructionLimit
		return nil, ErrInstructionLimit
	}
	cLimit := maxCCalls
	if th.inErrHandler {
		cLimit = maxCCallsErrHandler
	}
	if s.nCcalls >= cLimit {
		return nil, s.materializeLuaError(&LuaError{Val: StringValue(s.intern.Intern("C stack overflow"))})
	}
	s.nCcalls++
	th.nny++
	defer func() {
		th.nny--
		s.nCcalls--
		if s.nCcalls == 0 {
			s.abortErr = nil
		}
	}()

	var extraDepth uint8
	if !fn.isClosure() && !fn.isNative() {
		for depth := 1; depth <= 16; depth++ {
			tm := s.getTMByObj(fn, TMCall)
			if tm.IsNil() {
				le := &LuaError{Val: StringValue(s.intern.Intern(fmt.Sprintf("attempt to call a %s value", fn.TypeName())))}
				if s.nCcalls == 1 {
					_ = s.materializeLuaError(le)
				}
				return nil, le
			}
			if depth > 15 {
				le := &LuaError{Val: StringValue(s.intern.Intern("'__call' chain too long"))}
				if s.nCcalls == 1 {
					_ = s.materializeLuaError(le)
				}
				return nil, le
			}
			all := make([]Value, len(args)+1)
			all[0] = fn
			copy(all[1:], args)
			fn = tm
			args = all
			extraDepth = uint8(depth)
			if fn.isClosure() || fn.isNative() {
				break
			}
		}
	}
	if fn.isNative() {
		savedTop := th.top
		base := savedTop
		frames := th.framesSlice(s.arena)
		for fi := range th.nframe {
			cf := &frames[fi]
			if cf.kind == frameLua && cf.clRef != arena.NullRef {
				cl := arena.AsSmall[Closure](s.arena, cf.clRef)
				if end := cf.base + int(s.boundProtoOf(cl).maxStack); end > base {
					base = end
				}
			}
		}
		if err := s.ensureStackWithRoots(th, base+1+len(args)+8, fn, args); err != nil {
			return nil, err
		}
		stack := th.stackSlice(s.arena)
		stack[base] = fn
		copy(stack[base+1:base+1+len(args)], args)
		th.top = base + 1 + len(args)
		cleanupEnd := base + 1 + len(args)
		defer func() {
			st := th.stackSlice(s.arena)
			if end := min(cleanupEnd, len(st)); base < end {
				fillNil(st[base:end])
			}
			th.top = savedTop
		}()
		var (
			res []Value
			err error
		)
		nf := s.asNative(fn)
		isDirectProtected := (nf.Intrinsic == intrPCall && len(args) >= 1) ||
			(nf.Intrinsic == intrXPCall && len(args) >= 2 && args[1].IsFunction())
		if isDirectProtected {
			if nf.Intrinsic == intrXPCall {
				pres, errVal, ok, abortErr := s.callProtectedMode(stack[base+1], stack[base+2], true, stack[base+3:base+1+len(args)], false, fn)
				if abortErr != nil {
					err = abortErr
				} else if !ok {
					res = []Value{FalseValue(), errVal}
				} else {
					res = make([]Value, 1+len(pres))
					res[0] = TrueValue()
					copy(res[1:], pres)
				}
			} else {
				pres, errVal, ok, abortErr := s.callProtectedMode(stack[base+1], NilValue(), false, stack[base+2:base+1+len(args)], false, fn)
				if abortErr != nil {
					err = abortErr
				} else if !ok {
					res = []Value{FalseValue(), errVal}
				} else {
					res = make([]Value, 1+len(pres))
					res[0] = TrueValue()
					copy(res[1:], pres)
				}
			}
		} else if th.hookMask == 0 || th.inHook || th.suppressHook {
			prevCB := th.inCCallback
			th.inCCallback = true
			pushedDyn := false
			dynFrameIdx := -1
			if fn.isDynNative() {
				if ferr := s.ensureFrameCapWithRoots(th, th.nframe+1, maxFrames+128, fn, args); ferr == nil {
					dynFrameIdx = th.nframe
					th.framesSlice(s.arena)[dynFrameIdx] = callFrame{
						kind:      frameNative,
						base:      base + 1,
						funcIdx:   base,
						nresults:  -1,
						nativeFn:  fn,
						ftransfer: 1,
						ntransfer: uint16(len(args)),
						extraArgs: extraDepth,
						dirty:     true,
					}
					th.nframe++
					th.noteFrame(th.nframe)
					pushedDyn = true
				}
			}
			th.nativeArgsDepth++
			res, err = nf.callMulti(s, th.stackSlice(s.arena)[base+1:base+1+len(args)])
			res = th.finishNativeArgs(s, res)
			if pushedDyn {
				if cerr := s.closeNativeTBCForFrame(th, dynFrameIdx, res, err); cerr != nil {
					err = cerr
				}
				if th.nframe > dynFrameIdx {
					th.nframe = dynFrameIdx
				}
			}
			th.inCCallback = prevCB
		} else {
			prevCB := th.inCCallback
			th.inCCallback = true
			res, _, err = s.callNativeHooked(th, fn, base, len(args), extraDepth, maxFrames+128)
			th.inCCallback = prevCB
		}
		if err == nil && len(res) > 0 && slicesOverlapValues(res, th.stackSlice(s.arena)) {
			cp := make([]Value, len(res))
			copy(cp, res)
			res = cp
		}
		if err == nil && s.gcNeedsCheck() {
			st := th.stackSlice(s.arena)
			fillNil(st[base:min(cleanupEnd, len(st))])
			th.top = base
			if len(res) > 0 {
				if serr := s.ensureStackWithRoots(th, base+len(res)+4, NilValue(), res); serr == nil {
					copy(th.stackSlice(s.arena)[base:base+len(res)], res)
					if end := base + len(res); end > cleanupEnd {
						cleanupEnd = end
					}
					th.top = base + len(res)
					s.gcCheckStep(th.top)
				} else if s.abortErr == nil {
					var refs []int
					for _, v := range res {
						if isGCRootable(v) {
							refs = append(refs, s.Ref(v))
						}
					}
					s.gcCheckStep(th.top)
					for _, id := range refs {
						s.Unref(id)
					}
				}
			} else {
				s.gcCheckStep(th.top)
			}
			if s.abortErr != nil {
				return nil, s.abortErr
			}
		}
		if s.nCcalls == 1 {
			err = s.materializeLuaError(err)
		}
		return res, err
	}

	prevCB := th.inCCallback
	th.inCCallback = false
	defer func() {
		th.inCCallback = prevCB
	}()

	cl := s.asClosure(fn)
	bp := s.boundProtoOf(cl)
	base := th.top
	if th.nframe > 0 {
		prev := &th.framesSlice(s.arena)[th.nframe-1]
		if prev.kind == frameLua && prev.clRef != arena.NullRef {
			prevCL := arena.AsSmall[Closure](s.arena, prev.clRef)
			if prevEnd := prev.base + int(s.boundProtoOf(prevCL).maxStack); prevEnd > base {
				base = prevEnd
			}
		}
	}
	funcIdx := base
	argBase := funcIdx + 1
	if err := s.ensureStackWithRoots(th, argBase+max(len(args), int(bp.maxStack))+8, fn, args); err != nil {
		return nil, err
	}
	stack := th.stackSlice(s.arena)
	stack[funcIdx] = fn
	copy(stack[argBase:argBase+len(args)], args)
	th.top = argBase + len(args)
	th.noteStack(argBase + max(len(args), int(bp.maxStack)))

	entryDepth := th.nframe
	if err := th.pushLuaFrame(s, cl, funcIdx, len(args), -1); err != nil {
		return nil, err
	}
	if herr := s.fireLuaCallHook(th, cl, len(args)); herr != nil {
		th.nframe = entryDepth
		th.top = funcIdx
		if s.nCcalls == 1 {
			herr = s.materializeLuaError(herr)
		}
		return nil, herr
	}
	clearTopStack := func() {
		th.top = funcIdx
		if entryDepth == 0 && th.openUpvalsLen == 0 {
			st := th.stackSlice(s.arena)
			if end := min(max(th.highStack, th.top), len(st)); funcIdx < end {
				fillNil(st[funcIdx:end])
			}
			fs := th.framesSlice(s.arena)
			if hf := min(th.highFrames, len(fs)); hf > 0 {
				clear(fs[:hf])
			}
			th.highStack = funcIdx
			th.highFrames = 0
		}
	}
	err := s.runThread(th, entryDepth)
	if uerr := th.uncaughtErr(s); uerr != nil {
		err = uerr
		th.setUncaughtErr(s, nil)
	}
	if err == nil && s.abortErr != nil {
		err = s.abortErr
	}
	if err != nil {
		if errors.Is(err, errYieldSentinel) || errors.Is(err, errCoroCloseSelf) {
			return nil, err
		}
		if isUncatchableErr(err) {
			s.abortErr = err
			th.discardTBCAtOrAbove(s, funcIdx)
			th.closeUpvals(s, funcIdx)
			th.nframe = entryDepth
			clearTopStack()
			return nil, err
		}
		var xpHandled bool
		isMem := isMemError(err)
		if le, ok := err.(*LuaError); ok && le.xpHandled {
			xpHandled = true
		}
		ev := s.runtimeErrorToValue(th, err)
		ev, _, raised := th.closeAllSync(s, funcIdx, ev, true)
		if raised {
			xpHandled = false
			isMem = false
		}
		if s.abortErr != nil {
			uerr := s.abortErr
			if !errors.Is(uerr, errCoroCloseSelf) {
				th.discardTBCAtOrAbove(s, funcIdx)
			}
			th.closeUpvals(s, funcIdx)
			th.nframe = entryDepth
			clearTopStack()
			return nil, uerr
		}
		th.nframe = entryDepth
		clearTopStack()
		le := &LuaError{Val: ev, xpHandled: xpHandled, isMemErr: isMem}
		if s.nCcalls == 1 {
			_ = s.materializeLuaError(le)
		}
		return nil, le
	}
	if s.gcNeedsCheck() {
		s.gcCheckStep(th.top)
		if s.abortErr != nil {
			clearTopStack()
			return nil, s.abortErr
		}
	}
	nres := th.top - funcIdx
	if nres <= 0 {
		clearTopStack()
		return nil, nil
	}
	res := make([]Value, nres)
	copy(res, th.stackSlice(s.arena)[funcIdx:th.top])
	clearTopStack()
	return res, nil
}

func (s *State) call1OnThread(th *Thread, fn Value, args []Value) (Value, error) {
	// Zero-allocation single-return fast path for direct Lua closure calls with no hooks/interrupts.
	if fn.isClosure() && s.abortErr == nil && !s.hasInterruptControl() &&
		s.nCcalls < maxCCalls && th.hookMask == 0 && !th.inHook && !th.suppressHook {
		cl := s.asClosure(fn)
		bp := s.boundProtoOf(cl)
		if !bp.isVararg {
			s.nCcalls++
			th.nny++
			prevCB := th.inCCallback
			th.inCCallback = false

			base := th.top
			if th.nframe > 0 {
				prev := &th.framesSlice(s.arena)[th.nframe-1]
				if prev.kind == frameLua && prev.clRef != arena.NullRef {
					prevCL := arena.AsSmall[Closure](s.arena, prev.clRef)
					if prevEnd := prev.base + int(s.boundProtoOf(prevCL).maxStack); prevEnd > base {
						base = prevEnd
					}
				}
			}
			funcIdx := base
			argBase := funcIdx + 1
			maxStack := int(bp.maxStack)
			need := argBase + max(len(args), maxStack) + 8
			if need+stackSlack <= th.stackLen && th.nframe < th.framesCap {
				stack := th.stackSlice(s.arena)
				stack[funcIdx] = fn
				copy(stack[argBase:argBase+len(args)], args)
				nparams := int(bp.numParams)
				if len(args) < nparams {
					fillNil(stack[argBase+len(args) : argBase+nparams])
				}
				if maxStack > nparams {
					fillNil(stack[argBase+nparams : argBase+maxStack])
				}
				frameEnd := argBase + maxStack
				th.top = frameEnd
				th.noteStack(max(frameEnd, argBase+len(args)))

				entryDepth := th.nframe
				frames := th.framesSlice(s.arena)
				nf := &frames[entryDepth]
				if nf.dirty {
					*nf = callFrame{}
				}
				nf.clRef = cl.self
				nf.base = argBase
				nf.funcIdx = funcIdx
				nf.pc = 0
				nf.nresults = 1
				nf.oldPC = -1
				nf.isFinalizer = th.nextFrameFinalizer
				th.nextFrameFinalizer = false
				th.nframe = entryDepth + 1
				th.noteFrame(th.nframe)

				err := s.runFast(th, entryDepth)
				if uerr := th.uncaughtErr(s); uerr != nil {
					err = uerr
					th.setUncaughtErr(s, nil)
				}
				if err == nil && s.abortErr != nil {
					err = s.abortErr
				}

				clearTop := func() {
					th.top = funcIdx
					if entryDepth == 0 && th.openUpvalsLen == 0 {
						st := th.stackSlice(s.arena)
						if end := min(max(th.highStack, th.top), len(st)); funcIdx < end {
							fillNil(st[funcIdx:end])
						}
						fs := th.framesSlice(s.arena)
						if hf := min(th.highFrames, len(fs)); hf > 0 {
							clear(fs[:hf])
						}
						th.highStack = funcIdx
						th.highFrames = 0
					}
				}

				var ret Value
				var retErr error
				if err != nil {
					if errors.Is(err, errYieldSentinel) || errors.Is(err, errCoroCloseSelf) {
						retErr = err
					} else if isUncatchableErr(err) {
						s.abortErr = err
						th.discardTBCAtOrAbove(s, funcIdx)
						th.closeUpvals(s, funcIdx)
						th.nframe = entryDepth
						clearTop()
						retErr = err
					} else {
						var xpHandled bool
						isMem := isMemError(err)
						if le, ok := err.(*LuaError); ok && le.xpHandled {
							xpHandled = true
						}
						ev := s.runtimeErrorToValue(th, err)
						ev, _, raised := th.closeAllSync(s, funcIdx, ev, true)
						if raised {
							xpHandled = false
							isMem = false
						}
						if s.abortErr != nil {
							uerr := s.abortErr
							if !errors.Is(uerr, errCoroCloseSelf) {
								th.discardTBCAtOrAbove(s, funcIdx)
							}
							th.closeUpvals(s, funcIdx)
							th.nframe = entryDepth
							clearTop()
							retErr = uerr
						} else {
							th.nframe = entryDepth
							clearTop()
							le := &LuaError{Val: ev, xpHandled: xpHandled, isMemErr: isMem}
							if s.nCcalls == 1 {
								_ = s.materializeLuaError(le)
							}
							retErr = le
						}
					}
				} else {
					if s.gcNeedsCheck() {
						s.gcCheckStep(th.top)
						if s.abortErr != nil {
							clearTop()
							retErr = s.abortErr
						}
					}
					if retErr == nil {
						if th.top > funcIdx {
							ret = th.stackSlice(s.arena)[funcIdx]
						} else {
							ret = NilValue()
						}
						clearTop()
					}
				}

				th.inCCallback = prevCB
				th.nny--
				s.nCcalls--
				if s.nCcalls == 0 {
					s.abortErr = nil
				}
				return ret, retErr
			}
			th.inCCallback = prevCB
			th.nny--
			s.nCcalls--
		}
	}
	res, err := s.callOnThread(th, fn, args)
	if err != nil || len(res) == 0 {
		return NilValue(), err
	}
	return res[0], nil
}

// call2OnThread invokes fn(a, b) and returns its first result with zero Go slice allocations
// on the hot non-vararg Lua closure path (used by table.sort comparators and 2-arg callbacks).
func (s *State) call2OnThread(th *Thread, fn, a, b Value) (Value, error) {
	if fn.isClosure() && s.abortErr == nil && !s.hasInterruptControl() &&
		s.nCcalls < maxCCalls && th.hookMask == 0 && !th.inHook && !th.suppressHook {
		cl := s.asClosure(fn)
		bp := s.boundProtoOf(cl)
		if !bp.isVararg {
			s.nCcalls++
			th.nny++
			prevCB := th.inCCallback
			th.inCCallback = false

			base := th.top
			if th.nframe > 0 {
				prev := &th.framesSlice(s.arena)[th.nframe-1]
				if prev.kind == frameLua && prev.clRef != arena.NullRef {
					prevCL := arena.AsSmall[Closure](s.arena, prev.clRef)
					if prevEnd := prev.base + int(s.boundProtoOf(prevCL).maxStack); prevEnd > base {
						base = prevEnd
					}
				}
			}
			funcIdx := base
			argBase := funcIdx + 1
			maxStack := int(bp.maxStack)
			need := argBase + max(2, maxStack) + 8
			if need+stackSlack <= th.stackLen && th.nframe < th.framesCap {
				stack := th.stackSlice(s.arena)
				stack[funcIdx] = fn
				nparams := int(bp.numParams)
				if nparams >= 2 {
					stack[argBase] = a
					stack[argBase+1] = b
					if maxStack > 2 {
						fillNil(stack[argBase+2 : argBase+maxStack])
					}
				} else {
					if nparams == 1 {
						stack[argBase] = a
					}
					if maxStack > nparams {
						fillNil(stack[argBase+nparams : argBase+maxStack])
					}
				}
				frameEnd := argBase + maxStack
				th.top = frameEnd
				th.noteStack(max(frameEnd, argBase+2))

				entryDepth := th.nframe
				frames := th.framesSlice(s.arena)
				nf := &frames[entryDepth]
				if nf.dirty {
					*nf = callFrame{}
				}
				nf.clRef = cl.self
				nf.base = argBase
				nf.funcIdx = funcIdx
				nf.pc = 0
				nf.nresults = 1
				nf.oldPC = -1
				nf.isFinalizer = th.nextFrameFinalizer
				th.nextFrameFinalizer = false
				th.nframe = entryDepth + 1
				th.noteFrame(th.nframe)

				err := s.runFast(th, entryDepth)
				if uerr := th.uncaughtErr(s); uerr != nil {
					err = uerr
					th.setUncaughtErr(s, nil)
				}
				if err == nil && s.abortErr != nil {
					err = s.abortErr
				}

				clearTop := func() {
					th.top = funcIdx
					if entryDepth == 0 && th.openUpvalsLen == 0 {
						st := th.stackSlice(s.arena)
						if end := min(max(th.highStack, th.top), len(st)); funcIdx < end {
							fillNil(st[funcIdx:end])
						}
						fs := th.framesSlice(s.arena)
						if hf := min(th.highFrames, len(fs)); hf > 0 {
							clear(fs[:hf])
						}
						th.highStack = funcIdx
						th.highFrames = 0
					}
				}

				var ret Value
				var retErr error
				if err != nil {
					if errors.Is(err, errYieldSentinel) || errors.Is(err, errCoroCloseSelf) {
						retErr = err
					} else if isUncatchableErr(err) {
						s.abortErr = err
						th.discardTBCAtOrAbove(s, funcIdx)
						th.closeUpvals(s, funcIdx)
						th.nframe = entryDepth
						clearTop()
						retErr = err
					} else {
						var xpHandled bool
						isMem := isMemError(err)
						if le, ok := err.(*LuaError); ok && le.xpHandled {
							xpHandled = true
						}
						ev := s.runtimeErrorToValue(th, err)
						ev, _, raised := th.closeAllSync(s, funcIdx, ev, true)
						if raised {
							xpHandled = false
							isMem = false
						}
						if s.abortErr != nil {
							uerr := s.abortErr
							if !errors.Is(uerr, errCoroCloseSelf) {
								th.discardTBCAtOrAbove(s, funcIdx)
							}
							th.closeUpvals(s, funcIdx)
							th.nframe = entryDepth
							clearTop()
							retErr = uerr
						} else {
							th.nframe = entryDepth
							clearTop()
							le := &LuaError{Val: ev, xpHandled: xpHandled, isMemErr: isMem}
							if s.nCcalls == 1 {
								_ = s.materializeLuaError(le)
							}
							retErr = le
						}
					}
				} else {
					if s.gcNeedsCheck() {
						s.gcCheckStep(th.top)
						if s.abortErr != nil {
							clearTop()
							retErr = s.abortErr
						}
					}
					if retErr == nil {
						if th.top > funcIdx {
							ret = th.stackSlice(s.arena)[funcIdx]
						} else {
							ret = NilValue()
						}
						clearTop()
					}
				}

				th.inCCallback = prevCB
				th.nny--
				s.nCcalls--
				if s.nCcalls == 0 {
					s.abortErr = nil
				}
				return ret, retErr
			}
			th.inCCallback = prevCB
			th.nny--
			s.nCcalls--
		}
	}
	var args [2]Value
	args[0] = a
	args[1] = b
	return s.call1OnThread(th, fn, args[:])
}

// runThread dispatches to the fast loop when no debug hooks or exact instruction limits
// require runHooked (async SIGINT / context cancellation is polled natively by JIT/asm).
func (s *State) runThread(th *Thread, entryDepth int) error {
	if s.needsHookedRun(th) {
		return s.runHooked(th, entryDepth)
	}
	return s.runFast(th, entryDepth)
}

// getTM checks a table's metatable for metamethod tm using the 6-bit negative cache.
func (s *State) getTM(mt *Table, tm TM) Value {
	if mt == nil {
		return NilValue()
	}
	if tm < 6 && (mt.tmFlags&(1<<tm)) != 0 {
		return NilValue()
	}
	v := mt.RawGetStr(s, s.intern.tms[tm])
	if v.IsNil() && tm < 6 {
		mt.tmFlags |= 1 << tm
	}
	return v
}

func (s *State) getMetatableOf(v Value) *Table {
	switch {
	case v.IsTable():
		return s.asTable(v).Metatable(s)
	case v.IsUserdata():
		return s.UserdataMeta(s.asUserdata(v))
	case v.IsString():
		if s.stringMetaRef == arena.NullRef {
			return nil
		}
		return arena.AsSmall[Table](s.arena, s.stringMetaRef)
	default:
		tp := v.typeTag()
		if tp < 0 || tp >= len(s.typeMetaRefs) {
			return nil
		}
		ref := s.typeMetaRefs[tp]
		if ref == arena.NullRef {
			return nil
		}
		return arena.AsSmall[Table](s.arena, ref)
	}
}

func (s *State) setMetatableOf(v Value, mt *Table) {
	var mtRef arena.ObjRef
	if mt != nil {
		mtRef = mt.self
	}
	switch {
	case v.IsTable():
		s.SetMetatable(s.asTable(v), mt)
	case v.IsUserdata():
		u := s.asUserdata(v)
		u.metaRef = mtRef
		if mt != nil {
			mt.markProto(s)
			s.registerFinalizable(u.self, mt)
			if u.hdr.IsBlack() {
				s.collector.Barrier(u.self, mtRef)
			}
		}
		s.protoEpoch++
	case v.IsString():
		s.stringMetaRef = mtRef
		s.typeMetaRefs[4] = mtRef
		if mt != nil {
			mt.markProto(s)
		}
		s.protoEpoch++
	default:
		tp := v.typeTag()
		if tp < 0 || tp >= len(s.typeMetaRefs) {
			return
		}
		s.typeMetaRefs[tp] = mtRef
		if mt != nil {
			mt.markProto(s)
		}
		s.protoEpoch++
	}
}

// GetMetatableOf returns the metatable of v (table, userdata, string, or type metatable), or nil.
func (s *State) GetMetatableOf(v Value) *Table { return s.getMetatableOf(v) }

// SetMetatableOf sets the metatable of v (table, userdata, string, or type metatable)
// and updates finalizer/prototype tracking. Passing nil clears the metatable.
func (s *State) SetMetatableOf(v Value, mt *Table) { s.setMetatableOf(v, mt) }

// TableLen evaluates the Lua length operation `#v` (honoring `__len` metamethods).
func (s *State) TableLen(v Value) (int64, error) { return s.tableLen(v) }

// TableGetInt evaluates `v[i]` (honoring `__index` metamethods).
func (s *State) TableGetInt(v Value, i int64) (Value, error) { return s.tableGetInt(v, i) }

// GetGlobalMM retrieves a global from registry[LUA_RIDX_GLOBALS], honoring `__index`
// metamethods (matching PUC-Rio `lua_getglobal`). When `_G` has no `__index` metamethod,
// unseen short names are not interned.
func (s *State) GetGlobalMM(name string) (Value, error) {
	envVal := s.globalEnvValue()
	if envVal.IsTable() {
		env := s.asTable(envVal)
		if !env.hasMeta() || s.getTM(env.Metatable(s), TMIndex).IsNil() {
			ls, ok := s.LookupString(name)
			if !ok {
				return NilValue(), nil
			}
			return env.RawGetStr(s, ls), nil
		}
	}
	ls, err := s.TryIntern(name)
	if err != nil {
		return NilValue(), err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(StringValue(ls))
	return s.tableGetStrAny(envVal, ls)
}

// TryIntern interns or wraps str as a *LuaString after checking newly allocated string
// storage against the State's memory limit and AllocHook.
func (s *State) TryIntern(str string) (*LuaString, error) {
	if ls, ok := s.intern.lookupExistingShort(str); ok {
		return ls, nil
	}
	if s.hasMemControl() {
		need := int64(len(str)) + int64(luaStringHeaderSize)
		if len(str) > 0 && (s.allocHook != nil || (s.memLimit > 0 && s.MemoryUsage()+need > s.memLimit)) {
			// Guard against str aliasing an unrooted Arena slot that emergency GC might sweep.
			str = strings.Clone(str)
		}
		if err := s.checkMem(need); err != nil {
			return nil, err
		}
	}
	return s.intern.Intern(str), nil
}

// TryAllocNative checks a dynamically allocated native closure against the State's memory
// controls, allocates it in State.arena, and returns it as a Value.
func (s *State) TryAllocNative(nf *NativeFunc) (Value, error) {
	if nf == nil {
		return NilValue(), nil
	}
	if s.hasMemControl() {
		if err := s.checkMem(int64(unsafe.Sizeof(ArenaNative{})) + int64(len(nf.upvals))*16); err != nil {
			return NilValue(), err
		}
	}
	return s.allocArenaNative(nf)
}

// TryNewUserdata allocates a full noscan Lua userdata in State.arena carrying data via
// State.goRefs with nUValues Lua user values after checking State memory controls.
func (s *State) TryNewUserdata(data any, nUValues int) (Value, error) {
	if nUValues < 0 {
		nUValues = 0
	}
	if s.hasMemControl() {
		if err := s.checkMem(int64(unsafe.Sizeof(Userdata{})) + int64(nUValues)*16); err != nil {
			return NilValue(), err
		}
	}
	ref, err := s.collector.Alloc(int(unsafe.Sizeof(Userdata{})), gcKindUserdata)
	if err != nil {
		return NilValue(), s.memError()
	}
	u := arena.AsSmall[Userdata](s.arena, ref)
	u.self = ref
	if data != nil {
		u.dataRef = s.goRefs.Alloc(data)
	}
	if nUValues > 0 {
		uref, uerr := s.arena.Alloc(nUValues * int(unsafe.Sizeof(Value{})))
		if uerr != nil {
			return NilValue(), s.memError()
		}
		s.collector.AddDebt(int64(s.arena.SlotSize(uref)))
		fillNil(arena.SliceFast[Value](s.arena, uref, 0, nUValues))
		u.uvalsRef = uref
		u.nUValues = uint32(nUValues)
	}
	return UserdataValue(u), nil
}

// TryNewUserdataBytes allocates a full noscan Lua userdata backed by a contiguous size-byte
// Arena block (zero GoRefs entries, ptrdata == 0) with nUValues Lua user values.
func (s *State) TryNewUserdataBytes(size, nUValues int) (Value, []byte, error) {
	if size < 0 {
		return NilValue(), nil, fmt.Errorf("userdata size must be non-negative")
	}
	if nUValues < 0 {
		nUValues = 0
	}
	if s.hasMemControl() {
		need := arenaRoundedBytes(int(unsafe.Sizeof(Userdata{}))) +
			arenaRoundedBytes(size) +
			arenaRoundedBytes(nUValues*int(unsafe.Sizeof(Value{})))
		if err := s.checkMem(need); err != nil {
			return NilValue(), nil, err
		}
	}
	ref, err := s.collector.Alloc(int(unsafe.Sizeof(Userdata{})), gcKindUserdata)
	if err != nil {
		return NilValue(), nil, s.memError()
	}
	u := arena.AsSmall[Userdata](s.arena, ref)
	u.self = ref
	u.hdr.Flags |= udFlagBytes
	u.bytesLen = uint32(size)
	var buf []byte
	if size > 0 {
		bref, berr := s.arena.AllocZeroed(size)
		if berr != nil {
			return NilValue(), nil, s.memError()
		}
		s.collector.AddDebt(int64(s.arena.SlotSize(bref)))
		u.bytesRef = bref
		buf = s.arena.Bytes(bref, size)
	} else {
		buf = []byte{}
	}
	if nUValues > 0 {
		uref, uerr := s.arena.Alloc(nUValues * int(unsafe.Sizeof(Value{})))
		if uerr != nil {
			return NilValue(), nil, s.memError()
		}
		s.collector.AddDebt(int64(s.arena.SlotSize(uref)))
		fillNil(arena.SliceFast[Value](s.arena, uref, 0, nUValues))
		u.uvalsRef = uref
		u.nUValues = uint32(nUValues)
	}
	return UserdataValue(u), buf, nil
}

// UserdataBytes returns the contiguous Arena byte slice of a byte-block userdata u,
// or (nil, false) if u was not created with TryNewUserdataBytes.
func (s *State) UserdataBytes(u *Userdata) ([]byte, bool) {
	if u.hdr.Flags&udFlagBytes == 0 {
		return nil, false
	}
	if u.bytesLen == 0 || u.bytesRef == arena.NullRef {
		return []byte{}, true
	}
	return s.arena.Bytes(u.bytesRef, int(u.bytesLen)), true
}

// RawLen returns the raw length of v without invoking __len metamethods (matching lua_rawlen):
// byte length for strings, border length for tables, byte size for byte-block userdata, and 0 otherwise.
func (s *State) RawLen(v Value) int {
	switch {
	case v.IsString():
		return int(s.asString(v).Len)
	case v.IsTable():
		return int(s.asTable(v).Len(s))
	case v.IsUserdata():
		u := s.asUserdata(v)
		if u.hdr.Flags&udFlagBytes != 0 {
			return int(u.bytesLen)
		}
		return 0
	default:
		return 0
	}
}

// SetGlobalMM assigns a global in registry[LUA_RIDX_GLOBALS], honoring `__newindex`
// metamethods (matching PUC-Rio `lua_setglobal`). When `_G` has no `__newindex`
// metamethod and val is nil, deleting an unseen name does not intern or allocate.
func (s *State) SetGlobalMM(name string, val Value) error {
	envVal := s.globalEnvValue()
	if val.IsNil() && envVal.IsTable() {
		env := s.asTable(envVal)
		if !env.hasMeta() || s.getTM(env.Metatable(s), TMNewIndex).IsNil() {
			ls, ok := s.LookupString(name)
			if !ok {
				return nil
			}
			env.RawSetStr(s, ls, val)
			return s.ConsumeMemErr()
		}
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(val)
	ls, err := s.TryIntern(name)
	if err != nil {
		return err
	}
	s.PinTemp(StringValue(ls))
	return s.tableSetStr(envVal, ls, val)
}

// tableSetStr assigns keyStr = val on a Lua table honoring `__newindex` metamethods
// (matching PUC-Rio `lua_setfield`).
func (s *State) tableSetStr(tblVal Value, keyStr *LuaString, val Value) error {
	if tblVal.IsTable() {
		t := s.asTable(tblVal)
		if err := s.ensureLookupStrKeyHash(t, keyStr); err != nil {
			return err
		}
		if !t.RawGetStr(s, keyStr).IsNil() || t.metaRef == arena.NullRef || s.getTM(t.Metatable(s), TMNewIndex).IsNil() {
			t.RawSetStr(s, keyStr, val)
			return s.ConsumeMemErr()
		}
	}
	cur := tblVal
	key := StringValue(keyStr)
	for loop := range 2000 {
		var tm Value
		if cur.IsTable() {
			t := s.asTable(cur)
			if loop > 0 {
				if err := s.ensureLookupKeyHash(t, key); err != nil {
					return err
				}
				if !t.RawGet(s, key).IsNil() {
					if err := t.RawSet(s, key, val); err != nil {
						return err
					}
					return s.ConsumeMemErr()
				}
			}
			tm = s.getTM(t.Metatable(s), TMNewIndex)
			if tm.IsNil() {
				if err := t.RawSet(s, key, val); err != nil {
					return err
				}
				return s.ConsumeMemErr()
			}
		} else {
			tm = s.getTMByObj(cur, TMNewIndex)
			if tm.IsNil() {
				return fmt.Errorf("attempt to index a %s value", cur.TypeName())
			}
		}
		if tm.IsFunction() {
			_, err := s.Call(tm, cur, key, val)
			return err
		}
		cur = tm
	}
	return fmt.Errorf("'__newindex' chain too long; possible loop")
}

func (s *State) getTMByObj(v Value, tm TM) Value {
	return s.getTM(s.getMetatableOf(v), tm)
}
