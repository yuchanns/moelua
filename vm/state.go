package vm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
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
// Static stdlib builtins are registered once at package init (staticIdx != 0);
// dynamic host/C closures are bridged per-State via ArenaNative + GoRefs.
type NativeFunc struct {
	Name        string
	Fn          func(s *State, args []Value) ([]Value, error)
	FastFn      func(s *State, args []Value) (Value, error) // optional zero-alloc single-return fast path
	staticIdx   uint32                                      // non-zero exclusively for init-registered stdlib builtins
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

func (u *Upvalue) tokenID(s *State) uint64 {
	if u.id == 0 {
		s.nextUpvalToken++
		u.id = s.nextUpvalToken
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
		s.nextUpvalToken++
		ids[idx] = s.nextUpvalToken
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

// AllocHook intercepts managed VM allocations and returns false to reject them (ErrMem).
type AllocHook func(oldBytes, newBytes int64) bool

// WarnHook receives Lua warning messages emitted via warn() or Warning() (matching lua_WarnFunction).
type WarnHook func(msg string, toCont bool)

// PanicFunc is invoked when an unprotected runtime error occurs (matching lua_atpanic).
type PanicFunc func(s *State, err error)

type extStrEntry struct {
	str     string
	release func()
	charged int64
}

type pinnedSlot struct {
	val      Value
	gen      uint32
	nextFree uint32
	live     bool
}

// stateExt holds rarely-used per-State fields allocated lazily on first use so idle States
// stay compact with minimal Go GC scan area.
type stateExt struct {
	out              io.Writer
	errOut           io.Writer
	compilerFn       CompileFunc
	compilerReaderFn func(name string, r io.Reader, opts ...compiler.Option) (*bytecode.Proto, error)
	host             any
	extra            any
	allocHook        AllocHook
	warnHook         WarnHook
	atPanic          PanicFunc
	openFiles        []*fileInner
	immUpvalTokens   map[uint32][]uint64
	extStrs          []extStrEntry
	extStrFree       []uint32
	pinned           []pinnedSlot
	pinnedFree       uint32
	pinnedLive       int
	inAllocHook      bool
	outSet           bool
	errOutSet        bool
	compilerSet      bool
}

// State is a single-goroutine Lua 5.5.1 execution state (multiple States share immutable Protos
// and frozen stdlib strings, while each State owns an independent noscan Arena & Lua 5.5 Collector).
// Pointer-bearing fields are grouped at the start of the struct to minimize Go GC ptrdata.
type State struct {
	// --- Pointer-bearing fields ---
	arena     *arena.Arena
	collector *arena.Collector // points to &s.collectorVal while open; nil after Close
	goRefs    *arena.GoRefs    // points to &s.goRefsVal while open; nil after Close
	ext       *stateExt        // lazily allocated rare/host fields
	jit       *jitState        // nil unless opted in via SetJITEnabled
	ctx       context.Context
	abortErr  error // pending uncatchable abort error (ctx / instruction limit)
	intrFlag  *atomic.Bool
	startTime time.Time

	// Live boundProto table indexed by 1-based ArenaProto.protoIdx (lazy nil until first Load).
	protos       []*boundProto
	freeProtoIDs []uint32

	// Weak/auxiliary GC tracking lists (noscan []ObjRef; maintained in PreSweep).
	hashedTables       []arena.ObjRef
	twups              []arena.ObjRef
	deferredStackFrees []deferredStackFree
	tempRootsOverflow  []arena.ObjRef

	intern       stringInterner
	shapes       shapeRegistry
	goRefsVal    arena.GoRefs
	collectorVal arena.Collector // last pointer-bearing field: its noscan tail merges into State's noscan tail

	// --- Pure noscan scalars below (invisible to Go GC) ---
	stdinInput    Value
	defaultInput  Value
	defaultOutput Value

	// Lua 5.5 xoshiro256** PRNG state.
	rng [4]uint64

	// Inline transient GC root stack (zero self-pointer; overflows into tempRootsOverflow).
	tempRootsBuf [8]arena.ObjRef

	protoEpoch     uint64
	nextUpvalToken uint64

	// Non-Arena Go-side memory accounting & per-State soft/hard memory limit (0 = unlimited).
	extraMemBytes int64
	tempBytes     int64
	memLimit      int64
	insnLimit     int64
	insnCount     int64

	nCcalls      int
	gcSavedTop   int
	fsSearchers  int
	tempRootsLen int

	typeMetaRefs   [9]arena.ObjRef // per-type metatables (debug.setmetatable on primitives!)
	mainThreadRef  arena.ObjRef
	curRef         arena.ObjRef // currently executing Thread (mainThread or resumed coroutine)
	registryRef    arena.ObjRef
	pinnedShapeRef arena.ObjRef
	stringMetaRef  arena.ObjRef
	fileMetaRef    arena.ObjRef
	pkgRef         arena.ObjRef
	stdinRef       arena.ObjRef
	stdoutRef      arena.ObjRef
	stderrRef      arena.ObjRef

	openedLibs     LibMask
	intrTicks      uint32
	childExecDepth atomic.Int32 // >0 while os.execute child process is running (ignores CLI SIGINT)

	memCtrl            bool // single-byte hot flag: memLimit > 0 || allocHook != nil
	memExceeded        bool
	warnOn             bool
	warnCont           bool
	pkgAllowOS         bool
	hasDeadHashKeys    bool
	preserveFramesInGC bool
	applyEnvInSetup    bool
	noEnv              bool
}

func (s *State) ensureExt() *stateExt {
	if s.ext == nil {
		s.ext = &stateExt{}
	}
	return s.ext
}

func (s *State) output() io.Writer {
	if s.ext != nil && s.ext.outSet {
		return s.ext.out
	}
	return os.Stdout
}

func (s *State) errOutput() io.Writer {
	if s.ext != nil && s.ext.errOutSet {
		return s.ext.errOut
	}
	return os.Stderr
}

func (s *State) compileFunc() CompileFunc {
	if s.ext != nil && s.ext.compilerSet {
		return s.ext.compilerFn
	}
	return defaultCompileFunc
}

func (s *State) compileReaderFunc() func(name string, r io.Reader, opts ...compiler.Option) (*bytecode.Proto, error) {
	if s.ext != nil && s.ext.compilerSet {
		return s.ext.compilerReaderFn
	}
	return defaultCompileReaderFunc
}

func (s *State) updateMemCtrl() {
	s.memCtrl = s.memLimit > 0 || (s.ext != nil && s.ext.allocHook != nil)
}

func (s *State) canGrowCache(delta int64) bool {
	if s.memLimit > 0 && s.MemoryUsage()+delta > s.memLimit {
		return false
	}
	if s.ext != nil && s.ext.allocHook != nil && !s.ext.inAllocHook {
		ext := s.ext
		ext.inAllocHook = true
		ok := func() bool {
			defer func() { ext.inAllocHook = false }()
			old := s.MemoryUsage()
			return ext.allocHook(old, old+delta)
		}()
		return ok
	}
	return true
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
		a = s.intern.frozenArena()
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

// SetHost attaches an opaque host wrapper (such as *moelua.State) to this VM State.
func (s *State) SetHost(h any) {
	if h == nil && s.ext == nil {
		return
	}
	s.ensureExt().host = h
}

// Host returns the opaque host wrapper attached via SetHost if present and assignable to T.
func (s *State) Host[T any]() (T, bool) {
	var zero T
	if s == nil || s.ext == nil {
		return zero, false
	}
	v, ok := s.ext.host.(T)
	return v, ok
}

// SetExtra stores an arbitrary host-defined per-State extension value (matching lua_getextraspace).
func (s *State) SetExtra(v any) {
	if v == nil && s.ext == nil {
		return
	}
	s.ensureExt().extra = v
}

// Extra returns the per-State host extension value stored via SetExtra, or nil.
func (s *State) Extra() any {
	if s.ext == nil {
		return nil
	}
	return s.ext.extra
}

// SetAllocHook installs or clears an allocation hook (matching lua_setallocf).
func (s *State) SetAllocHook(fn AllocHook) {
	if fn == nil {
		if s.ext != nil {
			s.ext.allocHook = nil
		}
	} else {
		s.ensureExt().allocHook = fn
	}
	s.updateMemCtrl()
}

// AllocHook returns the currently installed allocation hook, or nil.
func (s *State) AllocHook() AllocHook {
	if s.ext == nil {
		return nil
	}
	return s.ext.allocHook
}

// MemoryLimit returns the configured per-State memory limit in bytes (0 = unlimited).
func (s *State) MemoryLimit() int64 {
	return s.memLimit
}

// SetWarnHook installs or clears a custom Lua warning hook (matching lua_setwarnf).
func (s *State) SetWarnHook(fn WarnHook) {
	s.warnCont = false
	if fn == nil {
		if s.ext != nil {
			s.ext.warnHook = nil
		}
		return
	}
	s.ensureExt().warnHook = fn
}

// WarnHook returns the currently installed custom warning hook, or nil.
func (s *State) WarnHook() WarnHook {
	if s.ext == nil {
		return nil
	}
	return s.ext.warnHook
}

// SetAtPanic installs a panic callback for unprotected errors and returns the previous callback.
func (s *State) SetAtPanic(fn PanicFunc) PanicFunc {
	var prev PanicFunc
	if s.ext != nil {
		prev = s.ext.atPanic
	}
	if fn != nil || s.ext != nil {
		s.ensureExt().atPanic = fn
	}
	return prev
}

// AtPanic returns the currently installed unprotected-error panic callback, or nil.
func (s *State) AtPanic() PanicFunc {
	if s.ext == nil {
		return nil
	}
	return s.ext.atPanic
}

// NewStateInto initializes dst in place from the cached standard library template for mask
// (zero extra State allocation when embedded inside a host wrapper).
func NewStateInto(dst *State, mask LibMask, noEnv bool) {
	getStdTemplate(mask).CloneInto(dst, noEnv)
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
	return initBootstrapStateInto(&State{}, mask)
}

func initBootstrapStateInto(s *State, mask LibMask) *State {
	*s = State{
		arena:     arena.New(),
		intern:    newBootstrapStringInterner(),
		startTime: time.Now(),
	}
	s.goRefs = &s.goRefsVal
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
	s.updateMemCtrl()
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
		Kind:     ErrMem,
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
// and any installed AllocHook. On pressure or hook rejection it runs one emergency GC cycle
// (without invoking __gc finalizers, matching PUC-Rio Lua's emergency collector) and retries.
func (s *State) checkMem(delta int64) error {
	const hardSingleAllocLimit = 1 << 30 // 1 GiB single allocation guard against Go OOM fatal
	if delta < 0 || delta > hardSingleAllocLimit {
		return s.memError()
	}
	emergencyRan := false
	if s.memLimit > 0 && s.MemoryUsage()+delta > s.memLimit {
		if delta > s.memLimit {
			return s.memError()
		}
		s.collectEmergency()
		emergencyRan = true
		if s.abortErr != nil {
			return s.abortErr
		}
		if s.MemoryUsage()+delta > s.memLimit {
			return s.memError()
		}
	}
	if s.ext != nil && s.ext.allocHook != nil && !s.ext.inAllocHook {
		ext := s.ext
		callHook := func() bool {
			ext.inAllocHook = true
			defer func() { ext.inAllocHook = false }()
			old := s.MemoryUsage()
			return ext.allocHook(old, old+delta)
		}
		if !callHook() {
			if !emergencyRan {
				s.collectEmergency()
				if s.abortErr != nil {
					return s.abortErr
				}
				if s.memLimit > 0 && s.MemoryUsage()+delta > s.memLimit {
					return s.memError()
				}
				if callHook() {
					return nil
				}
			}
			return s.memError()
		}
	}
	return nil
}

// checkMemWithRoots behaves like checkMem, temporarily rooting up to three live Values
// across emergency GC when allocation pressure triggers a collection.
func (s *State) checkMemWithRoots(delta int64, r1, r2, r3 Value) error {
	if s.memCtrl {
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
// across any emergency GC triggered when s.memCtrl is active. Zero overhead when stack fits.
func (s *State) ensureStackWithRoots(th *Thread, need int, extra Value, args []Value) error {
	return s.ensureStackWithRoots3(th, need, extra, NilValue(), NilValue(), args)
}

func (s *State) ensureStackWithRoots2(th *Thread, need int, extra1, extra2 Value, args []Value) error {
	return s.ensureStackWithRoots3(th, need, extra1, extra2, NilValue(), args)
}

func (s *State) ensureStackWithRoots3(th *Thread, need int, extra1, extra2, extra3 Value, args []Value) error {
	if need+stackSlack <= th.stackLen {
		return nil
	}
	if s.memCtrl {
		mark := s.PinTempMark()
		s.PinTemp(extra1)
		s.PinTemp(extra2)
		s.PinTemp(extra3)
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
// across any emergency GC triggered when s.memCtrl is active. Zero overhead when frames fit.
func (s *State) ensureFrameCapWithRoots(th *Thread, need, limit int, extra Value, args []Value) error {
	return s.ensureFrameCapWithRoots2(th, need, limit, extra, NilValue(), args)
}

func (s *State) ensureFrameCapWithRoots2(th *Thread, need, limit int, extra1, extra2 Value, args []Value) error {
	if need <= th.framesCap {
		return nil
	}
	if s.memCtrl {
		mark := s.PinTempMark()
		s.PinTemp(extra1)
		s.PinTemp(extra2)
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
	ext := s.ensureExt()
	ext.compilerFn = fn
	ext.compilerReaderFn = nil
	ext.compilerSet = true
}

// SetOutput redirects print() output (useful for differential testing and benchmarks).
func (s *State) SetOutput(w io.Writer) {
	ext := s.ensureExt()
	ext.out = w
	ext.outSet = true
}

// SetErrOutput redirects warn() output.
func (s *State) SetErrOutput(w io.Writer) {
	ext := s.ensureExt()
	ext.errOut = w
	ext.errOutSet = true
}

// SetWarnings enables or disables Lua warning emission (equivalent to warn("@on") / lua -W).
func (s *State) SetWarnings(on bool) {
	s.warnOn = on
	s.warnCont = false
}

// EmitWarning emits a Lua warning if warnings are currently enabled (matching lua_warning).
func (s *State) EmitWarning(msg string) { s.Warning(msg, false) }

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
// if present and assignable to T.
func (s *State) UserdataData[T any](u *Userdata) (T, bool) {
	var zero T
	if s == nil || u == nil || u.dataRef == arena.NullGoHandle || s.goRefs == nil {
		return zero, false
	}
	return s.goRefs.GetAs[T](u.dataRef)
}

// SetUserdataData updates the Go host payload stored on userdata u via State.goRefs.
func (s *State) SetUserdataData(u *Userdata, data any) {
	if u == nil || s.goRefs == nil {
		return
	}
	if u.hdr.Flags&udFlagBytes != 0 {
		if u.bytesRef != arena.NullRef {
			s.arena.Free(u.bytesRef)
			u.bytesRef = arena.NullRef
		}
		u.bytesLen = 0
		u.hdr.Flags &^= udFlagBytes
	}
	if u.dataRef != arena.NullGoHandle {
		s.goRefs.Free(u.dataRef)
		u.dataRef = arena.NullGoHandle
	}
	if data != nil {
		u.dataRef = s.goRefs.Alloc(data)
	}
}

// UserdataBytes returns the raw Arena byte-block slice stored on a byte-block userdata
// created by TryNewUserdataBytes, with zero heap allocation.
func (s *State) UserdataBytes(u *Userdata) ([]byte, bool) {
	if s == nil || u == nil || u.hdr.Flags&udFlagBytes == 0 {
		return nil, false
	}
	if u.bytesLen == 0 {
		return []byte{}, true
	}
	if u.bytesRef == arena.NullRef {
		return nil, false
	}
	return s.arena.Bytes(u.bytesRef, int(u.bytesLen)), true
}

// UserdataBytesLen returns the byte length of a byte-block userdata, or 0 for non-byte userdata.
func (s *State) UserdataBytesLen(u *Userdata) int {
	if u == nil || u.hdr.Flags&udFlagBytes == 0 {
		return 0
	}
	return int(u.bytesLen)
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
	if v.IsNone() {
		v = NilValue()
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
// Stdlib static builtins use the immutable init-populated static table (zero locks);
// all dynamic host callbacks allocate a per-State ArenaNative bridged via GoRefs.
func (s *State) NativeValue(nf *NativeFunc) Value {
	if nf == nil {
		return NilValue()
	}
	if nf.staticIdx != 0 {
		return staticNativeValue(nf.staticIdx)
	}
	v, err := s.allocArenaNative(nf)
	if err != nil {
		s.memExceeded = true
		return NilValue()
	}
	return v
}

func (s *State) allocArenaNative(nf *NativeFunc) (Value, error) {
	return s.allocArenaNativeWithUpvals(nf, nf.upvals)
}

func (s *State) allocArenaNativeWithUpvals(nf *NativeFunc, upvals []Value) (Value, error) {
	ref, err := s.collector.Alloc(int(unsafe.Sizeof(ArenaNative{})), gcKindNative)
	if err != nil {
		return NilValue(), err
	}
	an := arena.AsSmall[ArenaNative](s.arena, ref)
	an.self = ref
	an.goRef = s.goRefs.Alloc(nf)
	numUp := nf.NumUpvals
	if len(upvals) > int(numUp) {
		numUp = uint8(len(upvals))
	}
	an.numUpvals = numUp
	an.intrinsic = nf.Intrinsic
	if nf.Collectable {
		an.hdr.Flags |= natFlagCollectable
	}
	if len(upvals) > 0 {
		uref, uerr := s.arena.Alloc(len(upvals) * int(unsafe.Sizeof(Value{})))
		if uerr != nil {
			return NilValue(), uerr
		}
		s.collector.AddDebt(int64(s.arena.SlotSize(uref)))
		dst := arena.SliceFast[Value](s.arena, uref, 0, len(upvals))
		for i, v := range upvals {
			if v.IsNone() {
				v = NilValue()
			}
			dst[i] = v
		}
		an.upvalsRef = uref
		an.nUpvals = uint16(len(upvals))
	}
	return ArenaNativeValue(an), nil
}

func (s *State) fireAtPanic(err error) {
	if err != nil && s.nCcalls == 1 && s.ext != nil && s.ext.atPanic != nil && !IsYieldError(err) && !errors.Is(err, errCoroCloseSelf) {
		s.ext.atPanic(s, err)
	}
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
			return strings.Clone(s.strOf(v))
		}
		if v.IsNumber() {
			return s.FormatValue(v)
		}
		if tm := s.getTMByObj(v, TMToString); !tm.IsNil() {
			res, terr := s.Call(tm, v)
			if terr == nil && len(res) > 0 && res[0].IsString() {
				return strings.Clone(s.strOf(res[0]))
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

// LookupString looks up an existing short string without populating the short-string intern cache.
// For long strings (> 40 bytes), use Table.RawGetGoString / Table.RawDeleteGoString for zero-alloc lookups.
func (s *State) LookupString(str string) (*LuaString, bool) {
	if len(str) <= maxShortStringLen {
		return s.intern.lookupExistingShort(str)
	}
	return nil, false
}

// SetGlobal installs a global variable in the current global environment table.
func (s *State) SetGlobal(name string, v Value) {
	if env := s.GlobalEnv(); env != nil {
		env.RawSetStr(s, s.intern.Intern(name), v)
	}
}

// GetGlobal retrieves a global variable from the current global environment table
// without interning unseen short names or allocating long strings.
func (s *State) GetGlobal(name string) Value {
	env := s.GlobalEnv()
	if env == nil {
		return NilValue()
	}
	return env.RawGetGoString(s, name)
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
	if s.memCtrl {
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
	res, kind, errVal, abortErr := s.callProtectedModeKind(fn, msgh, !msgh.IsNil(), args, true, NilValue())
	if abortErr != nil {
		return nil, NilValue(), false, abortErr
	}
	return res, errVal, kind == ErrOK, nil
}

// NewLuaError constructs a materialized *LuaError whose message remains valid across GC and Close.
func (s *State) NewLuaError(kind ErrorKind, val Value) error {
	return s.materializeLuaError(&LuaError{Val: val, Kind: kind})
}

// CallProtectedKind invokes fn(args...) in protected mode and returns the structured ErrorKind
// (ErrOK, ErrRun, ErrMem, or ErrErr) alongside results or error object.
func (s *State) CallProtectedKind(fn Value, msgh Value, args ...Value) ([]Value, ErrorKind, Value, error) {
	return s.callProtectedModeKind(fn, msgh, !msgh.IsNil(), args, true, NilValue())
}

func (s *State) callProtectedMode(fn Value, msgh Value, isXP bool, args []Value, topProtected bool, nativeFn Value) ([]Value, Value, bool, error) {
	res, kind, errVal, abortErr := s.callProtectedModeKind(fn, msgh, isXP, args, topProtected, nativeFn)
	if abortErr != nil {
		return nil, NilValue(), false, abortErr
	}
	return res, errVal, kind == ErrOK, nil
}

func (s *State) callProtectedModeKind(fn Value, msgh Value, isXP bool, args []Value, topProtected bool, nativeFn Value) ([]Value, ErrorKind, Value, error) {
	th := s.cur()
	if s.nCcalls == 0 {
		s.abortErr = nil
	}
	if s.abortErr != nil {
		err := s.abortErr
		if s.nCcalls == 0 {
			s.abortErr = nil
		}
		return nil, ErrRun, NilValue(), err
	}
	if s.ctx != nil {
		if err := s.ctx.Err(); err != nil {
			s.abortErr = err
			return nil, ErrRun, NilValue(), err
		}
	}
	if s.insnLimit > 0 && s.insnCount > s.insnLimit {
		s.abortErr = ErrInstructionLimit
		return nil, ErrRun, NilValue(), ErrInstructionLimit
	}
	cLimit := maxCCalls
	if th.inErrHandler {
		cLimit = maxCCallsErrHandler
	}
	if s.nCcalls >= cLimit {
		return nil, ErrRun, StringValue(s.intern.Intern("C stack overflow")), nil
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
		if err := s.ensureStackWithRoots3(th, base+3+len(args)+8, fn, nativeFn, msgh, args); err != nil {
			return nil, errKindOf(err), errorToLuaValue(s, err), nil
		}
		stack := th.stackSlice(s.arena)
		stack[base] = nativeFn
		stack[base+1] = fn
		stack[base+2] = msgh
		copy(stack[base+3:base+3+len(args)], args)
		th.top = base + 3 + len(args)
		nargs = 2 + len(args)
	} else {
		if err := s.ensureStackWithRoots2(th, base+2+len(args)+8, fn, nativeFn, args); err != nil {
			return nil, errKindOf(err), errorToLuaValue(s, err), nil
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
	prevErrKind := th.lastErrKind
	th.lastErrKind = ErrOK
	clearTop := func() {
		th.abortNativeConts(s, entryDepth)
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
		th.discardTBCAtFrame(s, base, entryDepth)
		th.closeUpvals(s, base)
		clearTop()
	}
	pushed, err := s.pushProtectedCallMode(th, base, nargs, -1, isXP, entryDepth, topProtected)
	if err != nil {
		if errors.Is(err, errCoroCloseSelf) {
			th.lastErrKind = prevErrKind
			return nil, ErrRun, NilValue(), err
		}
		if isUncatchableErr(err) {
			th.lastErrKind = prevErrKind
			abortCleanup(err)
			return nil, ErrRun, NilValue(), err
		}
		th.discardTBCAtFrame(s, base, entryDepth)
		th.closeUpvals(s, base)
		clearTop()
		th.lastErrKind = prevErrKind
		return nil, errKindOf(err), errorToLuaValue(s, err), nil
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
				th.lastErrKind = prevErrKind
				return nil, ErrRun, NilValue(), runErr
			}
			if isUncatchableErr(runErr) {
				th.lastErrKind = prevErrKind
				abortCleanup(runErr)
				return nil, ErrRun, NilValue(), runErr
			}
			th.discardTBCAtFrame(s, base, entryDepth)
			th.closeUpvals(s, base)
			clearTop()
			th.lastErrKind = prevErrKind
			return nil, errKindOf(runErr), errorToLuaValue(s, runErr), nil
		}
	}
	if s.gcNeedsCheck() {
		s.gcCheckStep(th.top)
		if s.abortErr != nil {
			uerr := s.abortErr
			th.lastErrKind = prevErrKind
			abortCleanup(uerr)
			return nil, ErrRun, NilValue(), uerr
		}
	}
	nres := th.top - base
	if nres <= 0 {
		th.lastErrKind = prevErrKind
		clearTop()
		return nil, ErrOK, NilValue(), nil
	}
	stack := th.stackSlice(s.arena)
	if stack[base].isFalsy() {
		ev := NilValue()
		if nres > 1 {
			ev = stack[base+1]
		}
		kind := th.lastErrKind
		if kind == ErrOK {
			kind = ErrRun
		}
		th.lastErrKind = prevErrKind
		clearTop()
		return nil, kind, ev, nil
	}
	var res []Value
	if nres > 1 {
		res = make([]Value, nres-1)
		copy(res, stack[base+1:th.top])
	}
	th.lastErrKind = prevErrKind
	clearTop()
	return res, ErrOK, NilValue(), nil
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
			prevNative := th.curNativeFn
			th.inCCallback = true
			th.curNativeFn = fn
			th.nativeArgsDepth++
			res, err = nf.callMulti(s, stack[base+1:base+1+len(args)])
			th.curNativeFn = prevNative
			res = th.finishNativeArgs(s, res)
			th.inCCallback = prevCB
			if th.nativeTBCLen > 0 {
				var closeErrVal Value
				hasCloseErr := err != nil && !IsYieldError(err) && !errors.Is(err, errCoroCloseSelf) && !isUncatchableErr(err)
				if hasCloseErr {
					closeErrVal = s.runtimeErrorToValue(th, err)
				}
				if !isUncatchableErr(err) && !errors.Is(err, errCoroCloseSelf) {
					newEV, _, raised, newIsMem := th.closeAllSyncAtFrame(s, base, max(0, th.nframe-1), closeErrVal, hasCloseErr, isMemError(err))
					if s.abortErr != nil {
						err = s.abortErr
					} else if raised {
						kind := ErrRun
						if newIsMem {
							kind = ErrMem
						}
						err = &LuaError{Val: newEV, Kind: kind, isMemErr: newIsMem}
					}
				}
			}
		} else {
			prevCB := th.inCCallback
			th.inCCallback = true
			res, _, err = s.callNativeHooked(th, fn, base, len(args), extraDepth, maxFrames+128, -1)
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
			s.fireAtPanic(err)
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
			th.discardTBCAtFrame(s, funcIdx, entryDepth)
			th.closeUpvals(s, funcIdx)
			th.abortNativeConts(s, entryDepth)
			clearTopStack()
			return nil, err
		}
		var xpHandled bool
		isMem := isMemError(err)
		if le, ok := err.(*LuaError); ok && le.xpHandled {
			xpHandled = true
		}
		ev := s.runtimeErrorToValue(th, err)
		ev, _, raised, isMem := th.closeAllSyncAtFrame(s, funcIdx, entryDepth, ev, true, isMem)
		if raised {
			xpHandled = false
		}
		if s.abortErr != nil {
			uerr := s.abortErr
			if !errors.Is(uerr, errCoroCloseSelf) {
				th.discardTBCAtFrame(s, funcIdx, entryDepth)
			}
			th.closeUpvals(s, funcIdx)
			th.abortNativeConts(s, entryDepth)
			clearTopStack()
			return nil, uerr
		}
		th.abortNativeConts(s, entryDepth)
		clearTopStack()
		kind := ErrRun
		if isMem {
			kind = ErrMem
		}
		le := &LuaError{Val: ev, Kind: kind, xpHandled: xpHandled, isMemErr: isMem}
		if s.nCcalls == 1 {
			_ = s.materializeLuaError(le)
			s.fireAtPanic(le)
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
						th.discardTBCAtFrame(s, funcIdx, entryDepth)
						th.closeUpvals(s, funcIdx)
						th.abortNativeConts(s, entryDepth)
						clearTop()
						retErr = err
					} else {
						var xpHandled bool
						isMem := isMemError(err)
						if le, ok := err.(*LuaError); ok && le.xpHandled {
							xpHandled = true
						}
						ev := s.runtimeErrorToValue(th, err)
						ev, _, raised, isMem := th.closeAllSyncAtFrame(s, funcIdx, entryDepth, ev, true, isMem)
						if raised {
							xpHandled = false
						}
						if s.abortErr != nil {
							uerr := s.abortErr
							if !errors.Is(uerr, errCoroCloseSelf) {
								th.discardTBCAtFrame(s, funcIdx, entryDepth)
							}
							th.closeUpvals(s, funcIdx)
							th.abortNativeConts(s, entryDepth)
							clearTop()
							retErr = uerr
						} else {
							th.abortNativeConts(s, entryDepth)
							clearTop()
							kind := ErrRun
							if isMem {
								kind = ErrMem
							}
							le := &LuaError{Val: ev, Kind: kind, xpHandled: xpHandled, isMemErr: isMem}
							if s.nCcalls == 1 {
								_ = s.materializeLuaError(le)
								s.fireAtPanic(le)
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
						th.discardTBCAtFrame(s, funcIdx, entryDepth)
						th.closeUpvals(s, funcIdx)
						th.abortNativeConts(s, entryDepth)
						clearTop()
						retErr = err
					} else {
						var xpHandled bool
						isMem := isMemError(err)
						if le, ok := err.(*LuaError); ok && le.xpHandled {
							xpHandled = true
						}
						ev := s.runtimeErrorToValue(th, err)
						ev, _, raised, isMem := th.closeAllSyncAtFrame(s, funcIdx, entryDepth, ev, true, isMem)
						if raised {
							xpHandled = false
						}
						if s.abortErr != nil {
							uerr := s.abortErr
							if !errors.Is(uerr, errCoroCloseSelf) {
								th.discardTBCAtFrame(s, funcIdx, entryDepth)
							}
							th.closeUpvals(s, funcIdx)
							th.abortNativeConts(s, entryDepth)
							clearTop()
							retErr = uerr
						} else {
							th.abortNativeConts(s, entryDepth)
							clearTop()
							kind := ErrRun
							if isMem {
								kind = ErrMem
							}
							le := &LuaError{Val: ev, Kind: kind, xpHandled: xpHandled, isMemErr: isMem}
							if s.nCcalls == 1 {
								_ = s.materializeLuaError(le)
								s.fireAtPanic(le)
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
	v := mt.RawGetStr(s, s.intern.tm(tm))
	if v.IsNil() && tm < 6 {
		mt.tmFlags |= 1 << tm
	}
	return v
}

func (s *State) getMetatableOf(v Value) *Table {
	switch {
	case v.IsNone():
		return nil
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
		ref := s.typeMetaRefs[v.typeTag()]
		if ref == arena.NullRef {
			return nil
		}
		return arena.AsSmall[Table](s.arena, ref)
	}
}

func (s *State) setMetatableOf(v Value, mt *Table) {
	if v.IsNone() {
		return
	}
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
		s.typeMetaRefs[v.typeTag()] = mtRef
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
// metamethods (matching PUC-Rio `lua_getglobal`).
func (s *State) GetGlobalMM(name string) (Value, error) {
	return s.TableField(s.globalEnvValue(), name)
}

// TryAllocNative checks a dynamically allocated native closure against the State's memory
// limit, allocates it in State.arena, and returns it as a Value.
func (s *State) TryAllocNative(nf *NativeFunc) (Value, error) {
	if nf == nil {
		return NilValue(), nil
	}
	if s.memCtrl {
		if err := s.checkMem(int64(unsafe.Sizeof(ArenaNative{})) + int64(len(nf.upvals))*16); err != nil {
			return NilValue(), err
		}
	}
	return s.allocArenaNative(nf)
}

// TryNewUserdata allocates a full noscan Lua userdata in State.arena carrying data via
// State.goRefs with nUValues Lua user values after checking State memory limits.
func (s *State) TryNewUserdata(data any, nUValues int) (Value, error) {
	if nUValues < 0 {
		nUValues = 0
	}
	if s.memCtrl {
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

// TryNewUserdataBytes allocates a full noscan Lua userdata backed by a zeroed contiguous
// Arena byte block of length size without allocating a GoRefs entry.
func (s *State) TryNewUserdataBytes(size, nUValues int) (Value, []byte, error) {
	if size < 0 {
		size = 0
	}
	if nUValues < 0 {
		nUValues = 0
	}
	if s.memCtrl {
		need := int64(unsafe.Sizeof(Userdata{})) + int64(nUValues)*16
		if size > 0 {
			need += arenaAllocSize(int64(size))
		}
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
	var buf []byte
	if size > 0 {
		bref, berr := s.arena.AllocZeroed(size)
		if berr != nil {
			return NilValue(), nil, s.memError()
		}
		s.collector.AddDebt(int64(s.arena.SlotSize(bref)))
		u.bytesRef = bref
		u.bytesLen = uint32(size)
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

// SetGlobalMM assigns a global in registry[LUA_RIDX_GLOBALS], honoring `__newindex`
// metamethods (matching PUC-Rio `lua_setglobal`).
func (s *State) SetGlobalMM(name string, val Value) error {
	if val.IsNone() {
		val = NilValue()
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(val)
	ls, err := s.TryIntern(name)
	if err != nil {
		return err
	}
	s.PinTemp(StringValue(ls))
	return s.tableSetStr(s.globalEnvValue(), ls, val)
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
	return s.tableSetLoop(tblVal, StringValue(keyStr), val)
}

func (s *State) getTMByObj(v Value, tm TM) Value {
	return s.getTM(s.getMetatableOf(v), tm)
}

// ArithOp identifies a Lua 5.5 arithmetic or bitwise operation (matching lua.h LUA_OP*).
type ArithOp uint8

const (
	OpAdd ArithOp = iota
	OpSub
	OpMul
	OpMod
	OpPow
	OpDiv
	OpIDiv
	OpBAnd
	OpBOr
	OpBXor
	OpShl
	OpShr
	OpUnm
	OpBNot
)

var arithOpTM = [14]TM{
	OpAdd:  TMAdd,
	OpSub:  TMSub,
	OpMul:  TMMul,
	OpMod:  TMMod,
	OpPow:  TMPow,
	OpDiv:  TMDiv,
	OpIDiv: TMIDiv,
	OpBAnd: TMBand,
	OpBOr:  TMBor,
	OpBXor: TMBxor,
	OpShl:  TMShl,
	OpShr:  TMShr,
	OpUnm:  TMUnm,
	OpBNot: TMBnot,
}

// Arith performs a Lua 5.5 arithmetic or bitwise operation honoring metamethods
// (matching PUC-Rio lua_arith / luaO_arith). For unary OpUnm and OpBNot, b is ignored.
func (s *State) Arith(op ArithOp, a, b Value) (Value, error) {
	if int(op) >= len(arithOpTM) {
		return NilValue(), fmt.Errorf("invalid arithmetic operation")
	}
	if op == OpUnm || op == OpBNot {
		b = a
	}
	switch op {
	case OpBAnd, OpBOr, OpBXor, OpShl, OpShr, OpBNot:
		if i1, ok1 := a.ToInt(); ok1 {
			if i2, ok2 := b.ToInt(); ok2 {
				switch op {
				case OpBAnd:
					return IntValue(i1 & i2), nil
				case OpBOr:
					return IntValue(i1 | i2), nil
				case OpBXor:
					return IntValue(i1 ^ i2), nil
				case OpShl:
					return IntValue(ShiftLeft(i1, i2)), nil
				case OpShr:
					return IntValue(ShiftRight(i1, i2)), nil
				case OpBNot:
					return IntValue(^i1), nil
				}
			}
		}
	case OpDiv, OpPow:
		if f1, ok1 := a.ToFloat(); ok1 {
			if f2, ok2 := b.ToFloat(); ok2 {
				if op == OpDiv {
					return FloatValue(f1 / f2), nil
				}
				return FloatValue(math.Pow(f1, f2)), nil
			}
		}
	default:
		if BothInt(a, b) {
			i1, i2 := a.intVal(), b.intVal()
			switch op {
			case OpAdd:
				return IntValue(i1 + i2), nil
			case OpSub:
				return IntValue(i1 - i2), nil
			case OpMul:
				return IntValue(i1 * i2), nil
			case OpMod:
				r, err := IntMod(i1, i2)
				if err != nil {
					return NilValue(), err
				}
				return IntValue(r), nil
			case OpIDiv:
				r, err := IntDiv(i1, i2)
				if err != nil {
					return NilValue(), err
				}
				return IntValue(r), nil
			case OpUnm:
				return IntValue(-i1), nil
			}
		} else if f1, ok1 := a.ToFloat(); ok1 {
			if f2, ok2 := b.ToFloat(); ok2 {
				switch op {
				case OpAdd:
					return FloatValue(f1 + f2), nil
				case OpSub:
					return FloatValue(f1 - f2), nil
				case OpMul:
					return FloatValue(f1 * f2), nil
				case OpMod:
					return FloatValue(FloatMod(f1, f2)), nil
				case OpIDiv:
					return FloatValue(math.Floor(f1 / f2)), nil
				case OpUnm:
					return FloatValue(-f1), nil
				}
			}
		}
	}

	tmEvent := arithOpTM[op]
	tm := s.getTMByObj(a, tmEvent)
	if tm.IsNil() {
		tm = s.getTMByObj(b, tmEvent)
	}
	if !tm.IsNil() {
		return s.Call1(tm, a, b)
	}
	switch op {
	case OpBAnd, OpBOr, OpBXor, OpShl, OpShr, OpBNot:
		if !a.IsNumber() {
			return NilValue(), fmt.Errorf("attempt to perform bitwise operation on a %s value", s.objTypeName(a))
		}
		if op != OpBNot && !b.IsNumber() {
			return NilValue(), fmt.Errorf("attempt to perform bitwise operation on a %s value", s.objTypeName(b))
		}
		return NilValue(), fmt.Errorf("number has no integer representation")
	default:
		bad := a
		if a.IsNumber() {
			bad = b
		}
		return NilValue(), fmt.Errorf("attempt to perform arithmetic on a %s value", s.objTypeName(bad))
	}
}

// CompareOp identifies a Lua 5.5 comparison operation (matching lua.h LUA_OP*).
type CompareOp uint8

const (
	CmpEQ CompareOp = iota
	CmpLT
	CmpLE
)

// Compare compares two Lua values honoring metamethods (matching PUC-Rio lua_compare).
// If either operand is NoneValue(), Compare returns (false, nil).
func (s *State) Compare(op CompareOp, a, b Value) (bool, error) {
	if a.IsNone() || b.IsNone() {
		return false, nil
	}
	switch op {
	case CmpEQ:
		return s.equalValues(a, b)
	case CmpLT:
		return s.lessThan(a, b)
	case CmpLE:
		return s.lessOrEqual(a, b)
	default:
		return false, fmt.Errorf("invalid compare operation")
	}
}

// Concat concatenates vals right-to-left honoring __concat metamethods (matching lua_concat).
// Zero values return ""; a single value is returned untouched without string conversion.
func (s *State) Concat(vals ...Value) (Value, error) {
	n := len(vals)
	if n == 0 {
		ls, err := s.TryIntern("")
		if err != nil {
			return NilValue(), err
		}
		return StringValue(ls), nil
	}
	if n == 1 {
		return vals[0], nil
	}
	allSimple := true
	totalLen := 0
	var numStrs []string
	for _, v := range vals {
		if v.IsString() {
			totalLen += int(s.asString(v).Len)
		} else if v.IsNumber() {
			ns := s.FormatValue(v)
			totalLen += len(ns)
			numStrs = append(numStrs, ns)
		} else {
			allSimple = false
			break
		}
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	for _, v := range vals {
		s.PinTemp(v)
	}
	cancelFn := s.nativeCancelFunc()
	if allSimple {
		if totalLen > (1<<30) || s.memCtrl {
			if err := s.checkMem(int64(totalLen) + 48); err != nil {
				return NilValue(), err
			}
		}
		var sb strings.Builder
		if cancelFn == nil {
			sb.Grow(totalLen)
		} else {
			if totalLen > strCloneCancelChunk {
				if err := cancelFn(); err != nil {
					return NilValue(), err
				}
			}
			sb.Grow(min(totalLen, strCloneCancelChunk))
		}
		copyWork := 0
		ni := 0
		for _, v := range vals {
			var part string
			if v.IsString() {
				part = s.strOf(v)
			} else {
				part = numStrs[ni]
				ni++
			}
			if err := writeStringWithCancel(&sb, part, cancelFn, &copyWork); err != nil {
				return NilValue(), err
			}
		}
		ls, err := s.TryIntern(sb.String())
		if err != nil {
			return NilValue(), err
		}
		return StringValue(ls), nil
	}

	work := make([]Value, n)
	copy(work, vals)
	for i := n - 1; i > 0; i-- {
		lhs, rhs := work[i-1], work[i]
		if (lhs.IsString() || lhs.IsNumber()) && (rhs.IsString() || rhs.IsNumber()) {
			lstr, rstr := s.FormatValue(lhs), s.FormatValue(rhs)
			pairLen := len(lstr) + len(rstr)
			if s.memCtrl {
				if err := s.checkMem(int64(pairLen) + 48); err != nil {
					return NilValue(), err
				}
			}
			var joined string
			if cancelFn != nil && pairLen > strCloneCancelChunk {
				var sb strings.Builder
				w := 0
				if err := writeStringWithCancel(&sb, lstr, cancelFn, &w); err != nil {
					return NilValue(), err
				}
				if err := writeStringWithCancel(&sb, rstr, cancelFn, &w); err != nil {
					return NilValue(), err
				}
				joined = sb.String()
			} else {
				joined = lstr + rstr
			}
			ls, err := s.TryIntern(joined)
			if err != nil {
				return NilValue(), err
			}
			work[i-1] = StringValue(ls)
			s.PinTemp(work[i-1])
			continue
		}
		tm := s.getTMByObj(lhs, TMConcat)
		if tm.IsNil() {
			tm = s.getTMByObj(rhs, TMConcat)
		}
		if tm.IsNil() {
			bad := lhs
			if lhs.IsString() || lhs.IsNumber() {
				bad = rhs
			}
			return NilValue(), fmt.Errorf("attempt to concatenate a %s value", s.objTypeName(bad))
		}
		res, err := s.Call1(tm, lhs, rhs)
		if err != nil {
			return NilValue(), err
		}
		work[i-1] = res
		s.PinTemp(res)
	}
	return work[0], nil
}

// ValueLen evaluates the Lua length operator #v honoring __len metamethods (matching lua_len).
// Unlike TableLen (luaL_len), ValueLen returns any Value produced by __len.
func (s *State) ValueLen(v Value) (Value, error) {
	if v.IsString() {
		return IntValue(int64(s.asString(v).Len)), nil
	}
	if v.IsTable() {
		t := s.asTable(v)
		if t.hasMeta() {
			if tm := s.getTM(t.Metatable(s), TMLen); !tm.IsNil() {
				return s.Call1(tm, v, v)
			}
		}
		return IntValue(t.Len(s)), nil
	}
	if tm := s.getTMByObj(v, TMLen); !tm.IsNil() {
		return s.Call1(tm, v, v)
	}
	return NilValue(), fmt.Errorf("attempt to get length of a %s value", s.objTypeName(v))
}

// RawLen returns the raw length of v without metamethods (matching lua_rawlen):
// byte length for strings, border length for tables, byte length for byte-block userdata,
// and 0 for all other values.
func (s *State) RawLen(v Value) int64 {
	if v.IsString() {
		return int64(s.asString(v).Len)
	}
	if v.IsTable() {
		return s.asTable(v).Len(s)
	}
	if v.IsUserdata() {
		return int64(s.UserdataBytesLen(s.asUserdata(v)))
	}
	return 0
}

// StringToNumber parses str as a Lua 5.5 numeral (matching lua_stringtonumber).
func (s *State) StringToNumber(str string) (Value, bool, error) {
	iv, fv, isInt, ok, err := s.strToNum(str)
	if err != nil {
		return NilValue(), false, err
	}
	if !ok {
		return NilValue(), false, nil
	}
	if isInt {
		return IntValue(iv), true, nil
	}
	return FloatValue(fv), true, nil
}

// FormatNumber converts a numeric Value to its Lua 5.5 string form (matching lua_numbertocstring).
func (s *State) FormatNumber(v Value) (string, bool) {
	if v.IsInt() {
		return strconv.FormatInt(v.intVal(), 10), true
	}
	if v.IsFloat() {
		return FormatFloat(v.floatVal()), true
	}
	return "", false
}

// CoerceString returns the cloned Go string for a string or number Value (matching lua_tolstring
// without mutating stack slots).
func (s *State) CoerceString(v Value) (string, bool) {
	if v.IsString() {
		return strings.Clone(s.strOf(v)), true
	}
	return s.FormatNumber(v)
}

func appendLuaUTF8(dst []byte, x uint32) []byte {
	if x > 0x7FFFFFFF {
		x &= 0x7FFFFFFF
	}
	if x < 0x80 {
		return append(dst, byte(x))
	}
	var buf [8]byte
	n := 1
	mfb := uint32(0x3f)
	for {
		buf[len(buf)-n] = byte(0x80 | (x & 0x3f))
		n++
		x >>= 6
		mfb >>= 1
		if x <= mfb {
			break
		}
	}
	buf[len(buf)-n] = byte((^mfb << 1) | x)
	return append(dst, buf[len(buf)-n:]...)
}

func fstringAsInt64(arg any) int64 {
	switch v := arg.(type) {
	case int:
		return int64(v)
	case int8:
		return int64(v)
	case int16:
		return int64(v)
	case int32:
		return int64(v)
	case int64:
		return v
	case uint:
		return int64(v)
	case uint8:
		return int64(v)
	case uint16:
		return int64(v)
	case uint32:
		return int64(v)
	case uint64:
		return int64(v)
	case float64:
		return int64(v)
	case float32:
		return int64(v)
	case Value:
		if i, ok := v.ToInt(); ok {
			return i
		}
		return 0
	default:
		return 0
	}
}

func fstringAsFloat64(arg any) float64 {
	switch v := arg.(type) {
	case float64:
		return v
	case float32:
		return float64(v)
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case int32:
		return float64(v)
	case uint:
		return float64(v)
	case uint64:
		return float64(v)
	case uint32:
		return float64(v)
	case Value:
		if f, ok := v.ToFloat(); ok {
			return f
		}
		return 0
	default:
		return 0
	}
}

// PushFString formats a string following PUC-Rio Lua 5.5 lua_pushfstring specifiers
// (%%, %s, %f, %I, %p, %d, %c, %U) and returns it as a State-owned Lua string Value.
func (s *State) PushFString(format string, args ...any) (Value, error) {
	var sb strings.Builder
	argIdx := 0
	nextArg := func() (any, bool) {
		if argIdx >= len(args) {
			return nil, false
		}
		a := args[argIdx]
		argIdx++
		return a, true
	}
	var utf8Buf [8]byte
	for i := 0; i < len(format); {
		pct := strings.IndexByte(format[i:], '%')
		if pct < 0 {
			sb.WriteString(format[i:])
			break
		}
		sb.WriteString(format[i : i+pct])
		i += pct
		if i+1 >= len(format) {
			sb.WriteByte('%')
			break
		}
		spec := format[i+1]
		i += 2
		switch spec {
		case '%':
			sb.WriteByte('%')
		case 's':
			a, ok := nextArg()
			if !ok || a == nil {
				sb.WriteString("(null)")
				continue
			}
			switch v := a.(type) {
			case string:
				sb.WriteString(v)
			case []byte:
				if v == nil {
					sb.WriteString("(null)")
				} else {
					sb.Write(v)
				}
			case Value:
				if v.IsString() {
					sb.WriteString(s.strOf(v))
				} else if v.IsNumber() {
					sb.WriteString(s.FormatValue(v))
				} else {
					sb.WriteString(s.FormatValue(v))
				}
			case fmt.Stringer:
				sb.WriteString(v.String())
			default:
				sb.WriteString(fmt.Sprint(v))
			}
		case 'c':
			a, _ := nextArg()
			sb.WriteByte(byte(fstringAsInt64(a)))
		case 'd', 'I':
			a, _ := nextArg()
			sb.WriteString(strconv.FormatInt(fstringAsInt64(a), 10))
		case 'f':
			a, _ := nextArg()
			sb.WriteString(FormatFloat(fstringAsFloat64(a)))
		case 'p':
			a, ok := nextArg()
			if !ok || a == nil {
				sb.WriteString("0x0")
				continue
			}
			switch v := a.(type) {
			case uintptr:
				fmt.Fprintf(&sb, "0x%x", v)
			case unsafe.Pointer:
				fmt.Fprintf(&sb, "0x%x", uintptr(v))
			case Value:
				fmt.Fprintf(&sb, "0x%x", s.ToPointer(v))
			default:
				fmt.Fprintf(&sb, "%p", v)
			}
		case 'U':
			a, _ := nextArg()
			b := appendLuaUTF8(utf8Buf[:0], uint32(fstringAsInt64(a)))
			sb.Write(b)
		default:
			sb.WriteByte('%')
			sb.WriteByte(spec)
		}
		if s.memCtrl && sb.Len() > 1024 {
			if err := s.checkMem(int64(sb.Len()) + 48); err != nil {
				return NilValue(), err
			}
		}
	}
	ls, err := s.TryIntern(sb.String())
	if err != nil {
		return NilValue(), err
	}
	return StringValue(ls), nil
}

// TryNewClosure allocates a Go/C closure capturing upvals (up to 255, matching lua_pushcclosure).
func (s *State) TryNewClosure(nf *NativeFunc, upvals ...Value) (Value, error) {
	if nf == nil {
		return NilValue(), nil
	}
	if len(upvals) > 255 {
		return NilValue(), fmt.Errorf("too many upvalues")
	}
	if nf.staticIdx != 0 && len(upvals) == 0 {
		return staticNativeValue(nf.staticIdx), nil
	}
	if s.memCtrl {
		mark := s.PinTempMark()
		for _, uv := range upvals {
			s.PinTemp(uv)
		}
		err := s.checkMem(int64(unsafe.Sizeof(ArenaNative{})) + int64(len(upvals))*16)
		s.UnpinTemp(mark)
		if err != nil {
			return NilValue(), err
		}
	}
	return s.allocArenaNativeWithUpvals(nf, upvals)
}

// ClosureUpvalue returns the 1-based upvalue idx of a Lua or Go closure.
func (s *State) ClosureUpvalue(fn Value, idx int) (Value, bool) {
	if idx < 1 {
		return NilValue(), false
	}
	if fn.isDynNative() {
		return s.nativeUpvalGet(fn, idx-1)
	}
	if fn.isClosure() {
		cl := s.asClosure(fn)
		if idx > s.closureUpvalCount(cl) {
			return NilValue(), false
		}
		return s.closureUpval(cl, idx-1).Get(s), true
	}
	return NilValue(), false
}

// SetClosureUpvalue updates the 1-based upvalue idx of a Lua or Go closure with GC write barriers.
func (s *State) SetClosureUpvalue(fn Value, idx int, val Value) bool {
	if idx < 1 {
		return false
	}
	if val.IsNone() {
		val = NilValue()
	}
	if fn.isDynNative() {
		return s.nativeUpvalSet(fn, idx-1, val)
	}
	if fn.isClosure() {
		cl := s.asClosure(fn)
		if idx > s.closureUpvalCount(cl) {
			return false
		}
		s.closureUpval(cl, idx-1).Set(s, val)
		s.protoEpoch++
		return true
	}
	return false
}

// CurrentNativeFunc returns the currently executing Go/C native closure on the active thread,
// or NilValue() if no native closure is currently running.
func (s *State) CurrentNativeFunc() Value {
	if th := s.cur(); th != nil {
		return th.curNativeFn
	}
	return NilValue()
}

// CurrentUpvalue returns the 1-based upvalue idx of the currently executing Go/C closure
// (matching lua_upvalueindex).
func (s *State) CurrentUpvalue(idx int) (Value, bool) {
	return s.ClosureUpvalue(s.CurrentNativeFunc(), idx)
}

// SetCurrentUpvalue updates the 1-based upvalue idx of the currently executing Go/C closure.
func (s *State) SetCurrentUpvalue(idx int, val Value) bool {
	return s.SetClosureUpvalue(s.CurrentNativeFunc(), idx, val)
}

// MainThread returns this State's main execution thread (registry[LUA_RIDX_MAINTHREAD]).
func (s *State) MainThread() *Thread { return s.mainThread() }

// CurrentThread returns the currently active execution thread on this State.
func (s *State) CurrentThread() *Thread { return s.cur() }

// OwnsThread reports whether th is a live Thread belonging to this State.
func (s *State) OwnsThread(th *Thread) bool { return s.ownsThread(th) }

// OwnsTable reports whether t is a live Table belonging to this State.
func (s *State) OwnsTable(t *Table) bool {
	return t != nil && t.self != arena.NullRef && s.arena != nil &&
		s.arena.IsLive(t.self) && s.arena.Header(t.self).Kind == gcKindTable &&
		arena.AsSmall[Table](s.arena, t.self) == t
}

// Owns reports whether v is a valid Value usable in this State (scalar, frozen template string,
// or live Arena object with matching kind).
func (s *State) Owns(v Value) bool {
	if v.IsNone() || v.tag == tagDeadKey {
		return false
	}
	if !v.isGCObject() {
		if v.tag == tagFrozenString {
			fa := s.intern.frozenArena()
			return fa != nil && fa.IsLive(v.ref())
		}
		return true
	}
	if s.arena == nil || !s.arena.IsLive(v.ref()) {
		return false
	}
	kind := s.arena.Header(v.ref()).Kind
	switch v.tag {
	case tagString:
		return kind == gcKindShortStr || kind == gcKindLongStr
	case tagTable:
		return kind == gcKindTable
	case tagClosure:
		return kind == gcKindClosure
	case tagNative:
		return kind == gcKindNative
	case tagUserdata:
		return kind == gcKindUserdata
	case tagThread:
		return kind == gcKindThread
	default:
		return false
	}
}

// ToPointer returns a unique opaque pointer-like address for collectable objects,
// light userdata, and native functions, and 0 for nil/boolean/number/none (matching lua_topointer).
func (s *State) ToPointer(v Value) uintptr {
	return s.valueAddr(v)
}

// CheckStack ensures th (or the active thread when th is nil) can accommodate at least extra
// additional stack slots without exceeding VM stack limits (matching lua_checkstack).
func (s *State) CheckStack(th *Thread, extra int) bool {
	if th == nil {
		th = s.cur()
	}
	if th == nil || extra < 0 {
		return false
	}
	need := th.top + extra
	if need < th.top || need+stackSlack > maxStackSlots {
		return false
	}
	return th.ensureStack(s, need) == nil
}

// TableByRef dereferences a Table ObjRef in s.arena (returning nil if ref == 0 or s is closed).
func (s *State) TableByRef(ref uint32) *Table {
	if ref == 0 || s.arena == nil {
		return nil
	}
	return arena.AsSmall[Table](s.arena, arena.ObjRef(ref))
}

// ThreadByRef dereferences a Thread ObjRef in s.arena (returning nil if ref == 0 or s is closed).
func (s *State) ThreadByRef(ref uint32) *Thread {
	if ref == 0 || s.arena == nil {
		return nil
	}
	return arena.AsSmall[Thread](s.arena, arena.ObjRef(ref))
}

// AdjustExtraMem accounts for Go-side host buffer bytes against this State's memory limit
// (positive reserves and checks memLimit/AllocHook; negative releases).
func (s *State) AdjustExtraMem(delta int64) error {
	if delta > 0 && s.memCtrl {
		if err := s.checkMem(delta); err != nil {
			return err
		}
	}
	s.extraMemBytes += delta
	if s.extraMemBytes < 0 {
		s.extraMemBytes = 0
	}
	return nil
}

// CallInThread invokes fn(args...) on the specified thread th (which must belong to this State).
func (s *State) CallInThread(th *Thread, fn Value, args ...Value) ([]Value, error) {
	if th == nil {
		th = s.cur()
	}
	if !s.ownsThread(th) {
		return nil, fmt.Errorf("cannot call on thread belonging to another State")
	}
	if th == s.cur() {
		return s.callOnThread(th, fn, args)
	}
	prev := s.cur()
	s.setCur(th)
	defer s.setCur(prev)
	return s.callOnThread(th, fn, args)
}
