package vm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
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
	initialStackSize = 512
	stackSlack       = 264 // >= 256 slots above frame base so *[256]Value window is always in-bounds
	maxFrames        = 1000000
	maxNesting       = 200                  // LUAI_MAXCCALLS (llimits.h)
	maxNestingErr    = maxNesting * 11 / 10 // error-handling headroom ends here (lstate.c:luaE_checkcstack)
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
	HostFn      any                                         // optional root host callback retained for ToGoFunc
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

// protoSharedCharge tracks shared Go-heap Source bytes referenced by one or more
// sibling/nested boundProtos, releasing the charge from State.extraMemBytes only when
// the last referencing boundProto is swept.
type protoSharedCharge struct {
	bytes int64
	refs  int32
	ext   bool // true for fixed-buffer mode "B" (charged to extStrBytes instead of extraMemBytes)
}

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
	goBytes   int64 // per-proto Go-side retained bytecode.Proto bytes accounted in State.extraMemBytes
	numParams  uint8
	maxStack   uint8
	isVararg   bool
	srcCharge  *protoSharedCharge // optional shared Source charge across nested/sibling protos
	extGoBytes int64              // per-proto owned Go-side bytes for mode "B" accounted in State.extStrBytes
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

func (an *ArenaNative) upvalID(s *State, idx int) (uint64, error) {
	total := max(int(an.nUpvals), int(an.numUpvals))
	if idx < 0 || idx >= total {
		return 0, nil
	}
	if an.upvalIDsRef == arena.NullRef {
		if s.memCtrl {
			delta := arenaAllocSize(int64(total) * 8)
			if err := s.checkMemWithRoots(delta, Value{bits: uint64(an.self), tag: tagNative}, NilValue(), NilValue()); err != nil {
				return 0, err
			}
		}
		ref, err := s.arena.AllocZeroed(total * 8)
		if err != nil {
			return 0, s.memError()
		}
		s.collector.AddDebt(int64(s.arena.SlotSize(ref)))
		an.upvalIDsRef = ref
	}
	ids := arena.SliceFast[uint64](s.arena, an.upvalIDsRef, 0, total)
	if ids[idx] == 0 {
		s.nextUpvalToken++
		ids[idx] = s.nextUpvalToken
	}
	return ids[idx], nil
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

// fastCallState tracks the active unframed FastFn (GoFunc1) call using pure noscan scalars
// so Where/ArgError/TypeError work accurately inside GoFunc1 without allocating a frame.
type fastCallState struct {
	fn     Value
	nframe int
	thread arena.ObjRef
	active bool
}

// stateExt holds rarely-used per-State fields allocated lazily on first use so idle States
// stay compact with minimal Go GC scan area.
type stateExt struct {
	out            io.Writer
	errOut         io.Writer
	extra          any
	allocHook      AllocHook
	warnHook       WarnHook
	atPanic        PanicFunc
	openFiles      []*fileInner
	immUpvalTokens map[uint32][]uint64
	extStrs        []extStrEntry
	extStrFree     []uint32
	pinned         []pinnedSlot
	pinnedFree     uint32
	pinnedLive     int
	inAllocHook    bool
	inPanic        bool
	outSet         bool
	errOutSet      bool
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
	stdinInput Value
	fastCall   fastCallState

	// Lua 5.5 xoshiro256** PRNG state.
	rng [4]uint64

	// Inline transient GC root stack (zero self-pointer; overflows into tempRootsOverflow).
	tempRootsBuf [8]arena.ObjRef

	protoEpoch     uint64
	nextUpvalToken uint64

	// Non-Arena Go-side memory accounting & per-State soft/hard memory limit (0 = unlimited).
	extraMemBytes int64
	extStrBytes   int64
	tempBytes     int64
	memLimit      int64
	insnLimit     int64
	insnCount     int64

	nesting      int // nested native calls + parser levels (L->nCcalls C-stack part)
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
	tableOverflow      bool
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
// IsClosed reports whether s has been closed or is nil.
func (s *State) IsClosed() bool { return s == nil || s.arena == nil }

// TableByRef resolves a live Arena Table reference owned by s.
func (s *State) TableByRef(ref uint32) *Table {
	return arena.AsSmall[Table](s.arena, arena.ObjRef(ref))
}

// ThreadByRef resolves a live Arena Thread reference owned by s.
func (s *State) ThreadByRef(ref uint32) *Thread {
	return arena.AsSmall[Thread](s.arena, arena.ObjRef(ref))
}

// MainThread returns the State's main execution thread.
func (s *State) MainThread() *Thread { return s.mainThread() }

// CurrentThread returns the active execution thread and whether it is the main thread.
func (s *State) CurrentThread() (*Thread, bool) {
	cur := s.cur()
	return cur, cur == s.mainThread()
}

// Owns reports whether v is a valid Value usable in s (immediate scalar, frozen template
// string, or live Arena object with matching kind).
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

// ToPointer returns a unique opaque address for collectable objects, functions, and light
// userdata, or 0 for nil/boolean/number/none (matching lua_topointer).
func (s *State) ToPointer(v Value) uintptr { return s.valueAddr(v) }

// RawLen returns the raw length of a string (bytes), table (#t without __len), or byte-block
// userdata (allocated byte size), or 0 for other types (matching lua_rawlen).
func (s *State) RawLen(v Value) int {
	switch {
	case v.IsString():
		return s.strLen(s.asString(v))
	case v.IsTable():
		return int(s.asTable(v).Len(s))
	case v.IsUserdata():
		return s.UserdataBytesLen(s.asUserdata(v))
	default:
		return 0
	}
}

// StringView returns a zero-copy read-only Go string view into s's Arena if v is a Lua string.
func (s *State) StringView(v Value) (string, bool) {
	if !v.IsString() {
		return "", false
	}
	return s.strOf(v), true
}

// CoerceString converts a Lua string or number to a Lua string Value and cloned Go string
// (matching lua_tolstring). Returns (NilValue(), "", false, nil) for non-string/non-number values.
func (s *State) CoerceString(v Value) (Value, string, bool, error) {
	if v.IsString() {
		return v, strings.Clone(s.strOf(v)), true, nil
	}
	if v.IsNumber() {
		str := s.FormatValue(v)
		ls, err := s.TryIntern(str)
		if err != nil {
			return NilValue(), "", false, err
		}
		return StringValue(ls), str, true, nil
	}
	return NilValue(), "", false, nil
}

// UserValueCount returns the number of Lua user values attached to full userdata v (0 if not userdata).
func (s *State) UserValueCount(v Value) int {
	if !v.IsUserdata() {
		return 0
	}
	return int(s.asUserdata(v).nUValues)
}

// GetUserValue returns the 1-based n-th Lua user value of full userdata v (matching lua_getiuservalue).
func (s *State) GetUserValue(v Value, n int) (Value, bool) {
	if !v.IsUserdata() || n < 1 {
		return NilValue(), false
	}
	uvals := s.UserdataUValues(s.asUserdata(v))
	if n > len(uvals) {
		return NilValue(), false
	}
	return uvals[n-1], true
}

// SetUserValue assigns val to the 1-based n-th Lua user value of full userdata v with GC write
// barrier (matching lua_setiuservalue). Returns false if v is not userdata or n is out of range.
func (s *State) SetUserValue(v Value, n int, val Value) bool {
	if !v.IsUserdata() || n < 1 {
		return false
	}
	u := s.asUserdata(v)
	if n > int(u.nUValues) {
		return false
	}
	if val.IsNone() {
		val = NilValue()
	}
	s.SetUserdataUValue(u, n-1, val)
	return true
}

// NewNativeClosure allocates a dynamic native closure with optional captured upvalues (up to 255).
func (s *State) NewNativeClosure(name string, fn func(*State, []Value) ([]Value, error), fastFn func(*State, []Value) (Value, error), hostFn any, upvals ...Value) (Value, error) {
	if len(upvals) > 255 {
		return NilValue(), s.auxError("too many upvalues")
	}
	nf := &NativeFunc{
		Name:        name,
		Fn:          fn,
		FastFn:      fastFn,
		HostFn:      hostFn,
		NumUpvals:   uint8(len(upvals)),
		Collectable: true,
		upvals:      upvals,
	}
	v, err := s.TryAllocNative(nf)
	nf.upvals = nil
	return v, err
}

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
		arena:     a,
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

// SetMemoryLimit sets a per-State VM memory limit in bytes (<= 0 disables the limit).
// Allocations exceeding the limit trigger one emergency GC cycle before raising a recoverable
// Lua "not enough memory" error.
func (s *State) SetMemoryLimit(limit int64) {
	if limit < 0 {
		limit = 0
	}
	s.memLimit = limit
	s.memExceeded = false
	s.tableOverflow = false
	s.updateMemCtrl()
}

func (s *State) subExtStrBytes(n int64) {
	if n <= 0 {
		return
	}
	s.extStrBytes -= n
	if s.extStrBytes < 0 {
		s.extStrBytes = 0
	}
}

// gcTotalBytes returns the Lua GC-managed byte total (matching PUC-Rio gettotalbytes(g),
// backing GCCount() and collectgarbage("count")). External string payloads are excluded
// (only their 32B Arena LuaString headers are counted here), matching lstring.c:312.
func (s *State) gcTotalBytes() int64 {
	var arenaBytes int64
	if s.arena != nil {
		arenaBytes = s.arena.AllocBytes()
	}
	if s.intern.bootstrapping && s.intern.bootArena != nil {
		arenaBytes += s.intern.bootArena.AllocBytes()
	}
	n := arenaBytes + s.extraMemBytes + s.tempBytes + s.intern.bucketBytes() + s.goSideBytes()
	if n < 0 {
		return 0
	}
	return n
}

// MemoryUsage returns the total VM-accounted memory usage in bytes (including external
// string payloads and JIT code) enforced against SetMemoryLimit and AllocHook.
func (s *State) MemoryUsage() int64 {
	var jitBytes int64
	if s.jit != nil {
		jitBytes = s.jit.trackedBytes()
	}
	n := s.gcTotalBytes() + s.extStrBytes + jitBytes
	if n < 0 {
		return 0
	}
	return n
}

// goSideBytes accounts for live Go-heap per-State side-table metadata (GoRefs, shape maps,
// proto index, hashed-table/twup lists) in O(1) without charging host-only pinnedRefs or
// transient GC scratch worklists.
func (s *State) goSideBytes() int64 {
	var n int64
	if s.goRefs != nil {
		// Account excess GoRefs backing slots beyond the initial 16-slot baseline.
		if extra := s.goRefs.SlotCount() - 16; extra > 0 {
			n += int64(extra) * 32
		}
	}
	if extra := len(s.protos) - 16; extra > 0 {
		n += int64(extra) * 8
	}
	if extra := len(s.hashedTables) - 16; extra > 0 {
		n += int64(extra) * 4
	}
	if extra := len(s.twups) - 16; extra > 0 {
		n += int64(extra) * 4
	}
	n += s.shapes.memBytes()
	return n
}

// compactSideTables trims trailing empty slots and oversized Go-heap tracking slices
// after GC sweep so long-lived VMs do not retain O(peak) metadata or scan dead proto slots.
func (s *State) compactSideTables() {
	// Trim trailing nil slots in s.protos and prune matching indices from s.freeProtoIDs.
	if len(s.protos) > 1 {
		lastLive := 0
		for i := len(s.protos) - 1; i >= 1; i-- {
			if s.protos[i] != nil {
				lastLive = i
				break
			}
		}
		newLen := lastLive + 1
		if newLen < len(s.protos) {
			s.protos = s.protos[:newLen]
			if len(s.freeProtoIDs) > 0 {
				kept := s.freeProtoIDs[:0]
				for _, id := range s.freeProtoIDs {
					if int(id) < newLen {
						kept = append(kept, id)
					}
				}
				s.freeProtoIDs = kept
			}
		}
		s.protos = shrinkSlice(s.protos)
	}
	s.freeProtoIDs = shrinkSlice(s.freeProtoIDs)
	s.hashedTables = shrinkSlice(s.hashedTables)
	s.twups = shrinkSlice(s.twups)
}

func (s *State) memError() *LuaError {
	return &LuaError{
		Val:    StringValue(s.intern.Intern("not enough memory")),
		Kind:   ErrMem,
		msg:    "not enough memory",
		hasMsg: true,
	}
}

// Package-level sentinel errors matching official PUC-Rio Lua 5.5.1 static error messages.
var (
	errTableOverflow = errors.New("table overflow")
	errBlockTooBig   = errors.New("memory allocation error: block too big")
	errStackOverflow = errors.New("stack overflow")
)

// ConsumeMemErr returns and clears a pending deferred memory-limit error (or table overflow /
// uncatchable abort error) from table mutation.
func (s *State) ConsumeMemErr() error {
	if s.abortErr != nil {
		err := s.abortErr
		if s.nesting == 0 {
			s.abortErr = nil
		}
		s.memExceeded = false
		s.tableOverflow = false
		return err
	}
	if s.tableOverflow {
		s.tableOverflow = false
		return errTableOverflow
	}
	if s.memExceeded {
		s.memExceeded = false
		return s.memError()
	}
	return nil
}

// checkMem verifies that allocating delta bytes stays within s.memLimit and any installed
// AllocHook. On pressure or hook rejection it runs one emergency GC cycle (without invoking
// __gc finalizers, matching PUC-Rio Lua's emergency collector) and retries.
func (s *State) checkMem(delta int64) error {
	if delta < 0 {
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
// across emergency GC when allocation pressure or an AllocHook may trigger collection.
func (s *State) checkMemWithRoots(delta int64, r1, r2, r3 Value) error {
	if !s.memCtrl {
		return nil
	}
	if delta < 0 {
		return s.memError()
	}
	hasHook := s.ext != nil && s.ext.allocHook != nil && !s.ext.inAllocHook
	if !hasHook {
		if s.memLimit <= 0 || s.MemoryUsage()+delta <= s.memLimit {
			return nil
		}
		if delta > s.memLimit {
			return s.memError()
		}
	}
	mark := s.PinTempMark()
	s.PinTemp(r1)
	s.PinTemp(r2)
	s.PinTemp(r3)
	err := s.checkMem(delta)
	s.UnpinTemp(mark)
	return err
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

// EnterGoCall accounts for one outer Go/C call boundary against LUAI_MAXCCALLS
// (e.g. CLI pmain matching lua.c:main -> lua_pcall(pmain)). Pair with LeaveGoCall.
func (s *State) EnterGoCall() error { return s.enterGoCall(s.cur()) }

// LeaveGoCall undoes a successful EnterGoCall.
func (s *State) LeaveGoCall() { s.leaveGoCall() }

func (s *State) enterGoCall(th *Thread) error {
	cframes := 0
	if th != nil {
		cframes = int(th.cCallFrames)
	}
	if err := s.checkNesting(s.nesting + 1 + cframes); err != nil {
		return err
	}
	s.nesting++
	return nil
}

func (s *State) leaveGoCall() {
	if s.nesting > 0 {
		s.nesting--
	}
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
func (s *State) ToStringValue(v Value) (string, error) {
	sv, err := s.ToStringMeta(v)
	if err != nil {
		return "", err
	}
	return strings.Clone(s.strOf(sv)), nil
}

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
	if th.hookMask != 0 || s.insnLimit > 0 {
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
	if len(refs) == 0 {
		if u.gcRefsRef != arena.NullRef {
			s.arena.Free(u.gcRefsRef)
			u.gcRefsRef = arena.NullRef
			u.nGCRefs = 0
		}
		return nil
	}
	if s.memCtrl {
		newBytes := arenaAllocSize(int64(len(refs)) * int64(unsafe.Sizeof(Value{})))
		var oldBytes int64
		if u.gcRefsRef != arena.NullRef {
			oldBytes = int64(s.arena.SlotSize(u.gcRefsRef))
		}
		if delta := newBytes - oldBytes; delta > 0 {
			if len(refs) <= 2 {
				var r2, r3 Value
				r2 = refs[0]
				if len(refs) == 2 {
					r3 = refs[1]
				}
				if err := s.checkMemWithRoots(delta, UserdataValue(u), r2, r3); err != nil {
					return err
				}
			} else {
				pins := make([]int, 0, len(refs)+1)
				pins = append(pins, s.Ref(UserdataValue(u)))
				for _, rv := range refs {
					if rv.isGCObject() {
						pins = append(pins, s.Ref(rv))
					}
				}
				err := s.checkMem(delta)
				for _, id := range pins {
					s.Unref(id)
				}
				if err != nil {
					return err
				}
			}
		}
	}
	ref, err := s.arena.Alloc(len(refs) * int(unsafe.Sizeof(Value{})))
	if err != nil {
		return s.memError()
	}
	s.collector.AddDebt(int64(s.arena.SlotSize(ref)))
	copy(arena.SliceFast[Value](s.arena, ref, 0, len(refs)), refs)
	if u.gcRefsRef != arena.NullRef {
		s.arena.Free(u.gcRefsRef)
	}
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
	ref, err := s.collector.Alloc(int(unsafe.Sizeof(ArenaNative{})), gcKindNative)
	if err != nil {
		return NilValue(), err
	}
	an := arena.AsSmall[ArenaNative](s.arena, ref)
	an.self = ref
	an.goRef = s.goRefs.Alloc(nf)
	an.numUpvals = nf.NumUpvals
	an.intrinsic = nf.Intrinsic
	if nf.Collectable || len(nf.upvals) > 0 {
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
	return s.bindProtoWithCaches(p, nil, nil, false)
}

func (s *State) bindProtoWithCache(p *bytecode.Proto, longStrs map[string]*LuaString, fixed bool) (*ArenaProto, *boundProto, error) {
	return s.bindProtoWithCaches(p, longStrs, nil, fixed)
}

func (s *State) allocFixedExtString(str string) (*LuaString, error) {
	ref, err := s.collector.Alloc(luaStringHeaderSize, gcKindLongStr)
	if err != nil {
		return nil, s.memError()
	}
	ls := arena.AsSmall[LuaString](s.arena, ref)
	// Charge full owned Go string payload into extStrBytes (enforced by MemoryUsage /
	// SetMemoryLimit / AllocHook, excluded from GCCount matching PUC-Rio luaS_newextlstr).
	charged := int64(len(str))
	slot := s.allocExtStr(str, nil, charged)
	ls.ID = uint64(slot)
	setExtStrLen(ls, len(str))
	ls.self = ref
	ls.hdr.Flags |= strFlagExternal
	if charged > 0 {
		s.extStrBytes += charged
	}
	return ls, nil
}

func fixedProtoTreeBytes(p *bytecode.Proto, withIC bool) int64 {
	if p == nil {
		return 0
	}
	seen := make(map[string]struct{})
	seenSrc := make(map[string]struct{})
	var walk func(cur *bytecode.Proto) int64
	walk = func(cur *bytecode.Proto) int64 {
		total := arenaAllocSize(int64(unsafe.Sizeof(ArenaProto{}))) + protoOwnGoBytes(cur)
		if len(cur.Source) > 0 {
			if _, ok := seenSrc[cur.Source]; !ok {
				seenSrc[cur.Source] = struct{}{}
				total += int64(len(cur.Source))
			}
		}
		if len(cur.Consts) > 0 {
			total += arenaAllocSize(int64(len(cur.Consts)) * int64(unsafe.Sizeof(Value{})))
		}
		if len(cur.Protos) > 0 {
			total += arenaAllocSize(int64(len(cur.Protos)) * int64(unsafe.Sizeof(arena.ObjRef(0))))
		}
		if withIC && cur.ICCount > 0 {
			total += int64(cur.ICCount) * int64(unsafe.Sizeof(ICEntry{}))
		}
		for _, c := range cur.Consts {
			if c.Kind != bytecode.ConstString {
				continue
			}
			if _, ok := seen[c.Str]; !ok {
				seen[c.Str] = struct{}{}
				if len(c.Str) > maxShortStringLen {
					total += arenaAllocSize(int64(luaStringHeaderSize)) + int64(len(c.Str))
				} else {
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

func (s *State) bindProtoWithCaches(p *bytecode.Proto, longStrs map[string]*LuaString, srcCharges map[string]*protoSharedCharge, fixed bool) (*ArenaProto, *boundProto, error) {
	if srcCharges == nil && len(p.Protos) > 0 {
		srcCharges = make(map[string]*protoSharedCharge, 1)
	}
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
				if fixed && len(c.Str) > maxShortStringLen {
					// Match PUC-Rio Lua 5.5.1 lundump.c:loadStringN (fixed == 1):
					// long string constants in fixed-buffer binary chunks stay external
					// (32B header only in GCCount, zero payload copy into GC heap).
					if longStrs != nil {
						if cached, ok := longStrs[c.Str]; ok {
							ls = cached
						}
					}
					if ls == nil {
						var eerr error
						ls, eerr = s.allocFixedExtString(c.Str)
						if eerr != nil {
							return nil, nil, eerr
						}
						if longStrs != nil {
							longStrs[c.Str] = ls
						}
					}
				} else if len(c.Str) > maxShortStringLen && longStrs != nil {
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
		if fixed {
			// Fixed-buffer binary chunk ("B"): keep optional inline cache off Lua GC Arena
			// so collectgarbage("count") reflects only the minimal fixed-buffer load footprint.
			ics = make([]ICEntry, p.ICCount)
		} else {
			icref, icerr := s.arena.AllocZeroed(int(p.ICCount) * int(unsafe.Sizeof(ICEntry{})))
			if icerr != nil {
				return nil, nil, icerr
			}
			s.collector.AddDebt(int64(s.arena.SlotSize(icref)))
			ap.icRef = icref
			ap.nIC = uint32(p.ICCount)
			ics = arena.SliceFast[ICEntry](s.arena, icref, 0, int(p.ICCount))
		}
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
			subAP, _, berr := s.bindProtoWithCaches(sub, longStrs, srcCharges, fixed)
			if berr != nil {
				return nil, nil, berr
			}
			subs[i] = subAP.self
		}
	}

	var sc *protoSharedCharge
	var newSrcBytes int64
	if len(p.Source) > 0 {
		if srcCharges == nil {
			newSrcBytes = int64(len(p.Source))
		} else if existing, ok := srcCharges[p.Source]; ok {
			existing.refs++
			sc = existing
		} else {
			newSrcBytes = int64(len(p.Source))
			sc = &protoSharedCharge{bytes: newSrcBytes, refs: 1, ext: fixed}
			srcCharges[p.Source] = sc
		}
	}
	var goBytes, extGoBytes int64
	if fixed {
		// Fixed-buffer binary chunk ("B"): keep all owned decoded Go storage (Proto, Source,
		// and off-Arena ICs) persistently charged in extStrBytes so SetMemoryLimit/AllocHook
		// enforces cumulative retention while GCCount reflects only the minimal Arena footprint.
		extGoBytes = protoOwnGoBytes(p) + int64(len(ics))*int64(unsafe.Sizeof(ICEntry{}))
		if sc == nil {
			extGoBytes += newSrcBytes
		}
	} else {
		goBytes = protoOwnGoBytes(p)
		if sc == nil {
			goBytes += newSrcBytes
		}
	}
	bp := &boundProto{
		proto:      p,
		insns:      codeOf(p.Code),
		consts:     consts,
		icSlots:    p.ICSlot,
		ic:         ics,
		sub:        subs,
		arenaRef:   ref,
		goBytes:    goBytes,
		extGoBytes: extGoBytes,
		numParams:  p.NumParams,
		maxStack:   p.MaxStackSize,
		isVararg:   p.IsVararg(),
		srcCharge:  sc,
	}
	idx := s.allocProtoSlot(bp)
	bp.protoIdx = idx
	ap.protoIdx = idx
	if fixed {
		extTotal := extGoBytes
		if sc != nil {
			extTotal += newSrcBytes
		}
		if extTotal > 0 {
			s.extStrBytes += extTotal
		}
	} else {
		totalCharge := goBytes
		if sc != nil {
			totalCharge += newSrcBytes
		}
		s.extraMemBytes += totalCharge
		s.collector.AddDebt(totalCharge)
	}
	return ap, bp, nil
}

// protoOwnGoBytes computes per-proto Go-side retained storage excluding p.Source
// (which is shared across nested/sibling protos and tracked separately).
func protoOwnGoBytes(p *bytecode.Proto) int64 {
	if p == nil {
		return 0
	}
	n := int64(192) // Proto + boundProto headers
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

func protoOwnBytesSeen(p *bytecode.Proto, withIC bool, seenSrc map[string]struct{}) int64 {
	if p == nil {
		return 0
	}
	n := protoOwnGoBytes(p) +
		arenaAllocSize(int64(unsafe.Sizeof(ArenaProto{}))) +
		arenaAllocSize(int64(len(p.Consts))*int64(unsafe.Sizeof(Value{}))) +
		arenaAllocSize(int64(len(p.Protos))*int64(unsafe.Sizeof(arena.ObjRef(0))))
	if len(p.Source) > 0 {
		if seenSrc == nil {
			n += int64(len(p.Source))
		} else if _, ok := seenSrc[p.Source]; !ok {
			seenSrc[p.Source] = struct{}{}
			n += int64(len(p.Source))
		}
	}
	if withIC && p.ICCount > 0 {
		n += arenaAllocSize(int64(p.ICCount) * int64(unsafe.Sizeof(ICEntry{})))
	}
	return n
}

// protoTreeBytes estimates the total retained storage for a Proto tree,
// deduplicating string constant payloads and shared Source strings within the tree.
func protoTreeBytes(p *bytecode.Proto, withIC bool) int64 {
	if p == nil {
		return 0
	}
	var seen map[string]struct{}
	seenSrc := make(map[string]struct{}, 1)
	var walk func(cur *bytecode.Proto) int64
	walk = func(cur *bytecode.Proto) int64 {
		total := protoOwnBytesSeen(cur, withIC, seenSrc)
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
	return s.loadProto(p, false)
}

func (s *State) loadProto(p *bytecode.Proto, fixed bool) (*Closure, error) {
	if s.memCtrl {
		var chunkBytes int64
		if fixed {
			chunkBytes = arenaAllocSize(int64(unsafe.Sizeof(Closure{}))) +
				arenaAllocSize(int64(len(p.Upvalues))*int64(unsafe.Sizeof(arena.ObjRef(0)))) +
				int64(len(p.Upvalues))*arenaAllocSize(int64(unsafe.Sizeof(Upvalue{}))) +
				fixedProtoTreeBytes(p, OptimizeEnabled)
		} else {
			chunkBytes = loadPreflightBytes(p, OptimizeEnabled)
		}
		if err := s.checkMem(chunkBytes); err != nil {
			return nil, err
		}
	}
	ap, bp, err := s.bindProtoWithCache(p, make(map[string]*LuaString), fixed)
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
	p, err := s.undumpBytes(chunk, "\x1b")
	if err != nil {
		return nil, err
	}
	return s.Load(p)
}

// NotifyAtPanic implements PUC-Rio ldo.c:133-138 (luaD_throw) for unprotected top-level
// host API errors when an AtPanic handler is registered. Fast-path returns err immediately
// when err == nil or no AtPanic callback is installed.
func (s *State) NotifyAtPanic(err error) error {
	if err == nil || s.ext == nil || s.ext.atPanic == nil || s.ext.inPanic {
		return err
	}
	return s.notifyAtPanicOn(s.cur(), err)
}

func (s *State) notifyAtPanicOn(th *Thread, err error) error {
	if err == nil || s.ext == nil || s.ext.atPanic == nil || s.ext.inPanic {
		return err
	}
	if IsYieldError(err) || isUncatchableErr(err) {
		return err
	}
	if s.nesting > 0 {
		return err
	}
	if th != nil && (th.pcallDepth > 0 || th.nframe > 0 || th.callerRef != arena.NullRef) {
		return err
	}
	err = s.materializeLuaError(err)
	kind := errKindOf(err)
	if kind == ErrOK {
		kind = ErrRun
	}
	var errVal Value
	var le *LuaError
	hasLE := errors.As(err, &le)
	if hasLE {
		errVal = le.Val
	} else {
		errVal = errorToLuaValue(s, err)
	}
	ext := s.ext
	ext.inPanic = true
	defer func() { ext.inPanic = false }()
	if th != nil {
		// Match ldo.c:133-134 (luaE_resetthread): close top-level open upvalues and
		// <close>/nativeTBC variables BEFORE updating thread status and calling atPanic.
		mark := s.PinTempMark()
		s.PinTemp(errVal)
		th.nny++
		res := th.closeAllSync(s, 0, closeErr{val: errVal, kind: kind, set: true}, -1)
		th.nny--
		s.UnpinTemp(mark)
		if res.raised || !hasLE {
			errVal = res.val
			kind = res.kind
			if kind == ErrOK {
				kind = ErrRun
			}
			err = s.materializeLuaError(&LuaError{Val: errVal, Kind: kind})
		}
		th.errKind = kind
		th.errObj = errVal
	}
	ext.atPanic(s, err)
	return err
}

// Call invokes a Lua closure or native function on the current Thread and returns its results.
func (s *State) Call(fn Value, args ...Value) ([]Value, error) {
	th := s.cur()
	res, err := s.callOnThread(th, fn, args)
	if err != nil {
		err = s.materializeLuaError(err)
	}
	return res, err
}

// Call1 invokes fn(args...) and returns its first result (or NilValue if none) with zero
// return-slice allocation on the hot Lua/FastFn paths.
func (s *State) Call1(fn Value, args ...Value) (Value, error) {
	th := s.cur()
	res, err := s.call1OnThread(th, fn, args)
	if err != nil {
		err = s.materializeLuaError(err)
	}
	return res, err
}

// CallInThread invokes fn(args...) directly on thread th.
func (s *State) CallInThread(th *Thread, fn Value, args ...Value) ([]Value, error) {
	caller := s.cur()
	if th == nil {
		th = caller
	}
	if th != caller {
		if !s.ownsThread(th) {
			return nil, fmt.Errorf("cannot call on thread belonging to another State")
		}
		if th.status != ThreadOK || th.nframe != 0 {
			return nil, fmt.Errorf("cannot call on thread with status %s", th.StatusString(s))
		}
		if caller != nil {
			mark := s.PinTempMark()
			s.PinTemp(ThreadValue(caller))
			prevCur := s.curRef
			prevCallerStatus := caller.status
			caller.status = ThreadNormal
			s.curRef = th.self
			defer func() {
				s.curRef = prevCur
				caller.status = prevCallerStatus
				s.UnpinTemp(mark)
			}()
		}
	}
	res, err := s.callOnThread(th, fn, args)
	if err != nil {
		err = s.materializeLuaError(err)
		err = s.notifyAtPanicOn(th, err)
	}
	return res, err
}

// ProtectedCall invokes fn(args...) in protected mode with optional errHandler (matching lua_pcall),
// returning ErrYielded if fn suspends a coroutine or a materialized *LuaError on caught errors.
func (s *State) ProtectedCall(fn, errHandler Value, args ...Value) ([]Value, error) {
	res, kind, errVal, abortErr := s.callProtectedModeKind(fn, errHandler, !errHandler.IsNoneOrNil(), args, true, NilValue())
	if abortErr != nil {
		if IsYieldError(abortErr) {
			return nil, ErrYielded
		}
		return nil, abortErr
	}
	if kind == ErrOK {
		return res, nil
	}
	if kind == ErrYield {
		return nil, ErrYielded
	}
	return nil, s.materializeLuaError(&LuaError{Val: errVal, Kind: kind})
}

// resolveCallable resolves a possibly non-function value fn through its __call metamethod
// chain (up to 15 hops, matching ldo.c:tryfuncTM), returning the final callable closure/native,
// prepended argument slice, extraArgs chain depth, or a LuaError.
func (s *State) resolveCallable(fn Value, args []Value) (Value, []Value, uint8, error) {
	if fn.isClosure() || fn.isNative() {
		return fn, args, 0, nil
	}
	cur := fn
	callArgs := args
	var extraDepth uint8
	for depth := 1; depth <= 16; depth++ {
		tm := s.getTMByObj(cur, TMCall)
		if tm.IsNil() {
			return NilValue(), nil, 0, s.runErrorf("attempt to call a %s value", s.vmObjTypeName(cur))
		}
		if depth > 15 {
			return NilValue(), nil, 0, s.runError("'__call' chain too long")
		}
		all := make([]Value, len(callArgs)+1)
		all[0] = cur
		copy(all[1:], callArgs)
		cur = tm
		callArgs = all
		extraDepth = uint8(depth)
		if cur.isClosure() || cur.isNative() {
			return cur, callArgs, extraDepth, nil
		}
	}
	return NilValue(), nil, 0, s.runError("'__call' chain too long")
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
	isTopEntry := s.nesting == 0 && th.cCallFrames == 0
	if isTopEntry {
		s.abortErr = nil
	}
	if s.abortErr != nil {
		err := s.abortErr
		if isTopEntry {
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
	if s.nesting+int(th.cCallFrames) >= maxNestingErr {
		return nil, ErrErr, StringValue(s.intern.Intern("error in error handling")), nil
	}
	prevCB := th.inNativeCallback
	th.inNativeCallback = false
	th.nny++
	defer func() {
		th.nny--
		th.inNativeCallback = prevCB
		if isTopEntry {
			s.abortErr = nil
		}
	}()
	savedTop := th.top
	base := s.liveStackTop(th)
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
	prevErrKind := th.errKind
	th.errKind = ErrOK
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
	pushed, err := s.pushProtectedCall(th, base, nargs, -1, entryDepth, protectedCall{xp: isXP, topProtected: topProtected})
	if err != nil {
		if errors.Is(err, errCoroCloseSelf) {
			th.errKind = prevErrKind
			return nil, ErrRun, NilValue(), err
		}
		if isUncatchableErr(err) {
			th.errKind = prevErrKind
			abortCleanup(err)
			return nil, ErrRun, NilValue(), err
		}
		th.discardTBCAtFrame(s, base, entryDepth)
		th.closeUpvals(s, base)
		clearTop()
		th.errKind = prevErrKind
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
				th.errKind = prevErrKind
				return nil, ErrRun, NilValue(), runErr
			}
			if isUncatchableErr(runErr) {
				th.errKind = prevErrKind
				abortCleanup(runErr)
				return nil, ErrRun, NilValue(), runErr
			}
			th.discardTBCAtFrame(s, base, entryDepth)
			th.closeUpvals(s, base)
			clearTop()
			th.errKind = prevErrKind
			return nil, errKindOf(runErr), errorToLuaValue(s, runErr), nil
		}
	}
	if s.gcNeedsCheck() {
		s.gcCheckStep(th.top)
		if s.abortErr != nil {
			uerr := s.abortErr
			th.errKind = prevErrKind
			abortCleanup(uerr)
			return nil, ErrRun, NilValue(), uerr
		}
	}
	nres := th.top - base
	if nres <= 0 {
		th.errKind = prevErrKind
		clearTop()
		return nil, ErrOK, NilValue(), nil
	}
	stack := th.stackSlice(s.arena)
	if stack[base].isFalsy() {
		ev := NilValue()
		if nres > 1 {
			ev = stack[base+1]
		}
		kind := th.errKind
		if kind == ErrOK {
			kind = ErrRun
		}
		th.errKind = prevErrKind
		clearTop()
		return nil, kind, ev, nil
	}
	var res []Value
	if nres > 1 {
		res = make([]Value, nres-1)
		copy(res, stack[base+1:th.top])
	}
	th.errKind = prevErrKind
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
	return s.callOnThreadWithHookFlag(th, fn, args, false)
}

func (s *State) callOnThreadWithHookFlag(th *Thread, fn Value, args []Value, isHookCall bool) ([]Value, error) {
	if s.nesting == 0 && th.cCallFrames == 0 {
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
	s.nesting++
	th.nny++
	defer func() {
		th.nny--
		s.nesting--
		if s.nesting == 0 && th.cCallFrames == 0 {
			s.abortErr = nil
		}
	}()
	if cerr := s.checkNesting(s.nesting + int(th.cCallFrames)); cerr != nil {
		if isErrErr(cerr) {
			if s.nesting == 1 && th.cCallFrames == 0 {
				cerr = s.materializeLuaError(cerr)
			}
			return nil, cerr
		}
		if outerCatch := s.outerXPCatchIdx(th, th.nframe); outerCatch >= 0 {
			frames := th.framesSlice(s.arena)
			errVal, hk, uerr := s.callXPCallHandler(th, outerCatch, frames[outerCatch].errFunc, errorToLuaValue(s, cerr))
			if uerr != nil {
				s.abortErr = uerr
				return nil, uerr
			}
			le := &LuaError{Val: errVal, Kind: hk, xpHandled: true}
			if s.nesting == 1 && th.cCallFrames == 0 {
				_ = s.materializeLuaError(le)
			}
			return nil, le
		}
		if s.nesting == 1 && th.cCallFrames == 0 {
			cerr = s.materializeLuaError(cerr)
		}
		return nil, cerr
	}

	resolvedFn, callArgs, extraDepth, rerr := s.resolveCallable(fn, args)
	if rerr != nil {
		if s.nesting == 1 && th.cCallFrames == 0 {
			rerr = s.materializeLuaError(rerr)
		}
		return nil, rerr
	}
	fn, args = resolvedFn, callArgs

	if fn.isNative() {
		savedTop := th.top
		base := s.liveStackTop(th)
		if err := s.ensureStackWithRoots(th, base+1+len(args)+8, fn, args); err != nil {
			return nil, err
		}
		stack := th.stackSlice(s.arena)
		stack[base] = fn
		copy(stack[base+1:base+1+len(args)], args)
		th.top = base + 1 + len(args)
		cleanupEnd := base + 1 + len(args)
		keepCoroErrFrames := false
		defer func() {
			if !keepCoroErrFrames {
				st := th.stackSlice(s.arena)
				if end := min(cleanupEnd, len(st)); base < end {
					fillNil(st[base:end])
				}
				th.top = savedTop
			}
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
			// Always push real frameNative onto th.frames even when hookMask == 0 so
			// error(msg, level), debug.getinfo, debug.traceback, ToClose/CloseSlot, and
			// xpcall msgh observe exact C frames across nested Go->Lua->Go calls (ldo.c:596).
			frameLimit := maxFrames
			if th.inErrHandler {
				frameLimit = maxFrames + 128
			}
			if ferr := s.ensureFrameCapWithRoots(th, th.nframe+1, frameLimit, fn, args); ferr != nil {
				if s.nesting == 1 && th.cCallFrames == 0 {
					ferr = s.materializeLuaError(ferr)
				}
				return nil, ferr
			}
			savedNFrame := th.nframe
			th.framesSlice(s.arena)[savedNFrame] = callFrame{
				kind:      frameNative,
				base:      base + 1,
				funcIdx:   base,
				nresults:  -1,
				nativeFn:  fn,
				extraArgs: extraDepth,
				isHook:    isHookCall,
				dirty:     true,
			}
			th.nframe = savedNFrame + 1
			th.noteFrame(th.nframe)
			prevCB := th.inNativeCallback
			th.inNativeCallback = true
			th.nativeArgsDepth++
			res, err = nf.callMulti(s, stack[base+1:base+1+len(args)])
			res = th.finishNativeArgs(s, res)
			th.inNativeCallback = prevCB
			if err != nil && !IsYieldError(err) && !errors.Is(err, errCoroCloseSelf) && !isUncatchableErr(err) {
				if th.callerRef != arena.NullRef && th.pcallDepth == 0 {
					// Uncaught error escaping a coroutine: keep real frameNative and TBC intact!
					if _, ok := err.(*LuaError); !ok {
						err = &LuaError{Val: s.rawRuntimeErrorToValue(th, err), Kind: errKindOf(err)}
					}
					keepCoroErrFrames = true
				} else {
					var alreadyXP bool
					if le, ok := err.(*LuaError); ok && le.xpHandled {
						alreadyXP = true
					}
					if !alreadyXP && errKindOf(err) == ErrRun {
						if outerCatch := s.outerXPCatchIdx(th, savedNFrame); outerCatch >= 0 {
							frames := th.framesSlice(s.arena)
							rawVal := s.rawRuntimeErrorToValue(th, err)
							hv, hk, uerr := s.callXPCallHandler(th, outerCatch, frames[outerCatch].errFunc, rawVal)
							if uerr != nil {
								s.abortErr = uerr
								err = uerr
							} else {
								err = &LuaError{Val: hv, Kind: hk, xpHandled: true}
							}
						} else if _, ok := err.(*LuaError); !ok {
							err = &LuaError{Val: s.rawRuntimeErrorToValue(th, err), Kind: errKindOf(err)}
						}
					}
					if th.nativeTBCLen > 0 && !isUncatchableErr(err) && !errors.Is(err, errCoroCloseSelf) {
						xpIdx := s.outerXPCatchIdx(th, savedNFrame)
						cres := th.closeAllSyncAtFrame(s, base+1, savedNFrame, closeErr{val: errorToLuaValue(s, err), kind: errKindOf(err), set: true}, xpIdx)
						if s.abortErr != nil {
							err = s.abortErr
						} else if cres.raised {
							err = &LuaError{Val: cres.val, Kind: cres.kind, xpHandled: xpIdx >= 0 && cres.kind == ErrRun}
						}
					}
					th.abortNativeConts(s, savedNFrame)
				}
			} else {
				if err == nil && th.nativeTBCLen > 0 && th.hasNativeTBCAtFrame(s.arena, savedNFrame) {
					xpIdx := s.outerXPCatchIdx(th, savedNFrame)
					cres := th.closeNativeTBCWithRoots(s, base+1, savedNFrame, res, xpIdx)
					if s.abortErr != nil {
						err = s.abortErr
					} else if cres.raised {
						err = &LuaError{Val: cres.val, Kind: cres.kind, xpHandled: xpIdx >= 0 && cres.kind == ErrRun}
					}
				}
				if !IsYieldError(err) {
					th.abortNativeConts(s, savedNFrame)
				}
			}
		} else {
			savedNFrame := th.nframe
			prevCB := th.inNativeCallback
			th.inNativeCallback = true
			res, _, err = s.callNativeHooked(th, fn, nativeCallOpts{
				funcIdx:    base,
				nargs:      len(args),
				extraDepth: extraDepth,
				nresults:   -1,
				entryDepth: savedNFrame,
			})
			th.inNativeCallback = prevCB
			if err != nil && !IsYieldError(err) && !errors.Is(err, errCoroCloseSelf) && !isUncatchableErr(err) {
				if th.callerRef != arena.NullRef && th.pcallDepth == 0 {
					keepCoroErrFrames = true
				} else {
					var alreadyXP bool
					if le, ok := errors.AsType[*LuaError](err); ok && le.xpHandled {
						alreadyXP = true
					}
					if !alreadyXP && errKindOf(err) == ErrRun {
						if outerCatch := s.outerXPCatchIdx(th, savedNFrame); outerCatch >= 0 {
							rawVal := s.rawRuntimeErrorToValue(th, err)
							hv, hk, uerr := s.callXPCallHandler(th, outerCatch, th.framesSlice(s.arena)[outerCatch].errFunc, rawVal)
							if uerr != nil {
								s.abortErr = uerr
								err = uerr
							} else {
								err = &LuaError{Val: hv, Kind: hk, xpHandled: true}
							}
						} else if _, ok := err.(*LuaError); !ok {
							err = &LuaError{Val: s.rawRuntimeErrorToValue(th, err), Kind: errKindOf(err)}
						}
					}
					if th.nativeTBCLen > 0 && !isUncatchableErr(err) && !errors.Is(err, errCoroCloseSelf) {
						xpIdx := s.outerXPCatchIdx(th, savedNFrame)
						cres := th.closeAllSyncAtFrame(s, base+1, savedNFrame, closeErr{val: errorToLuaValue(s, err), kind: errKindOf(err), set: true}, xpIdx)
						if s.abortErr != nil {
							err = s.abortErr
						} else if cres.raised {
							err = &LuaError{Val: cres.val, Kind: cres.kind, xpHandled: xpIdx >= 0 && cres.kind == ErrRun}
						}
					}
					th.abortNativeConts(s, savedNFrame)
				}
			} else if err != nil && !IsYieldError(err) {
				th.abortNativeConts(s, savedNFrame)
			}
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
		if s.nesting == 1 && th.cCallFrames == 0 {
			err = s.materializeLuaError(err)
		}
		return res, err
	}

	prevCB := th.inNativeCallback
	th.inNativeCallback = false
	defer func() {
		th.inNativeCallback = prevCB
	}()

	cl := s.asClosure(fn)
	bp := s.boundProtoOf(cl)
	base := s.liveStackTop(th)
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
	th.framesSlice(s.arena)[entryDepth].extraArgs = extraDepth
	if isHookCall {
		th.framesSlice(s.arena)[entryDepth].isHook = true
	}
	if herr := s.fireLuaCallHook(th, cl, len(args)); herr != nil {
		if th.callerRef == arena.NullRef || th.pcallDepth > 0 {
			th.abortNativeConts(s, entryDepth)
			th.top = funcIdx
		}
		if s.nesting == 1 && th.cCallFrames == 0 {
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
		if IsYieldError(err) || errors.Is(err, errCoroCloseSelf) {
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
		if th.callerRef != arena.NullRef && th.pcallDepth == 0 {
			// Uncaught error escaping a coroutine: leave frames and TBC intact for debug.traceback(co) and coroutine.close(co)!
			ev := s.runtimeErrorToValue(th, err)
			return nil, &LuaError{Val: ev, Kind: errKindOf(err)}
		}
		var xpHandled bool
		if le, ok := err.(*LuaError); ok && le.xpHandled {
			xpHandled = true
		}
		xpIdx := s.outerXPCatchIdx(th, entryDepth)
		cres := th.closeAllSyncAtFrame(s, funcIdx, entryDepth, closeErr{val: s.runtimeErrorToValue(th, err), kind: errKindOf(err), set: true}, xpIdx)
		if cres.raised {
			xpHandled = xpIdx >= 0 && cres.kind == ErrRun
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
		le := &LuaError{Val: cres.val, Kind: cres.kind, xpHandled: xpHandled}
		if s.nesting == 1 && th.cCallFrames == 0 {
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
		s.nesting+1+int(th.cCallFrames) < maxNesting && th.hookMask == 0 && !th.inHook && !th.suppressHook {
		cl := s.asClosure(fn)
		bp := s.boundProtoOf(cl)
		if !bp.isVararg {
			s.nesting++
			th.nny++
			prevCB := th.inNativeCallback
			th.inNativeCallback = false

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
				return s.finishFastCall1(th, cl, funcIdx, argBase, prevCB)
			}
			th.inNativeCallback = prevCB
			th.nny--
			s.nesting--
		}
	}
	res, err := s.callOnThread(th, fn, args)
	if err != nil || len(res) == 0 {
		return NilValue(), err
	}
	return res[0], nil
}

// finishFastCall1 pushes the 1-result Lua callFrame, runs runFast, cleans up on error or
// completion, and restores C-call/nny/callback state (shared by call1OnThread and call2OnThread).
func (s *State) finishFastCall1(th *Thread, cl *Closure, funcIdx, argBase int, prevCB bool) (Value, error) {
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
		if IsYieldError(err) || errors.Is(err, errCoroCloseSelf) {
			retErr = err
		} else if isUncatchableErr(err) {
			s.abortErr = err
			th.discardTBCAtFrame(s, funcIdx, entryDepth)
			th.closeUpvals(s, funcIdx)
			th.abortNativeConts(s, entryDepth)
			clearTop()
			retErr = err
		} else if th.callerRef != arena.NullRef && th.pcallDepth == 0 {
			ev := s.runtimeErrorToValue(th, err)
			retErr = &LuaError{Val: ev, Kind: errKindOf(err)}
		} else {
			var xpHandled bool
			if le, ok := err.(*LuaError); ok && le.xpHandled {
				xpHandled = true
			}
			xpIdx := s.outerXPCatchIdx(th, entryDepth)
			cres := th.closeAllSyncAtFrame(s, funcIdx, entryDepth, closeErr{val: s.runtimeErrorToValue(th, err), kind: errKindOf(err), set: true}, xpIdx)
			if cres.raised {
				xpHandled = xpIdx >= 0 && cres.kind == ErrRun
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
				le := &LuaError{Val: cres.val, Kind: cres.kind, xpHandled: xpHandled}
				if s.nesting == 1 && th.cCallFrames == 0 {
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

	th.inNativeCallback = prevCB
	th.nny--
	s.nesting--
	if s.nesting == 0 && th.cCallFrames == 0 {
		s.abortErr = nil
	}
	return ret, retErr
}

// call2OnThread invokes fn(a, b) and returns its first result with zero Go slice allocations
// on the hot non-vararg Lua closure path (used by table.sort comparators and 2-arg callbacks).
func (s *State) call2OnThread(th *Thread, fn, a, b Value) (Value, error) {
	if fn.isClosure() && s.abortErr == nil && !s.hasInterruptControl() &&
		s.nesting+1+int(th.cCallFrames) < maxNesting && th.hookMask == 0 && !th.inHook && !th.suppressHook {
		cl := s.asClosure(fn)
		bp := s.boundProtoOf(cl)
		if !bp.isVararg {
			s.nesting++
			th.nny++
			prevCB := th.inNativeCallback
			th.inNativeCallback = false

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
				return s.finishFastCall1(th, cl, funcIdx, argBase, prevCB)
			}
			th.inNativeCallback = prevCB
			th.nny--
			s.nesting--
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

// GetGlobalMM retrieves a global from registry[LUA_RIDX_GLOBALS], honoring `__index`
// metamethods (matching PUC-Rio `lua_getglobal`).
func (s *State) GetGlobalMM(name string) (Value, error) {
	return s.Field(s.globalEnvValue(), name)
}

// TryAllocNative checks a dynamically allocated native closure against the State's memory
// limit, allocates it in State.arena, and returns it as a Value.
func (s *State) TryAllocNative(nf *NativeFunc) (Value, error) {
	if nf == nil {
		return NilValue(), nil
	}
	if s.memCtrl {
		mark := s.PinTempMark()
		for _, v := range nf.upvals {
			s.PinTemp(v)
		}
		err := s.checkMem(int64(unsafe.Sizeof(ArenaNative{})) + int64(len(nf.upvals))*16)
		s.UnpinTemp(mark)
		if err != nil {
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
	return s.SetField(s.globalEnvValue(), name, val)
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
	return s.finishSet(tblVal, StringValue(keyStr), val)
}

func (s *State) getTMByObj(v Value, tm TM) Value {
	return s.getTM(s.getMetatableOf(v), tm)
}

// shrinkSlice reallocates s to its length once its capacity exceeds 64 and is
// more than 4x the length, so pruned side tables release memory. An empty
// result is nil.
func shrinkSlice[T any](s []T) []T {
	if cap(s) <= 64 || len(s)*4 >= cap(s) {
		return s
	}
	if len(s) == 0 {
		return nil
	}
	return append(make([]T, 0, len(s)), s...)
}

// shrinkMap rebuilds m once its peak size (tracked by the caller, since Go maps
// never shrink) exceeds 64 and is more than 4x its current size, then resets
// *peak. An empty result is nil.
func shrinkMap[K comparable, V any](m map[K]V, peak *int) map[K]V {
	if *peak <= 64 || len(m)*4 >= *peak {
		return m
	}
	*peak = len(m)
	if len(m) == 0 {
		return nil
	}
	fresh := make(map[K]V, len(m))
	maps.Copy(fresh, m)
	return fresh
}
