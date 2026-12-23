package vm

import (
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/internal/arena"
)

const (
	initialStackSize    = 512
	stackSlack          = 264 // >= 256 slots above frame base so *[256]Value window is always in-bounds
	maxCCalls           = compiler.DefaultMaxRecursion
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
// Static stdlib builtin descriptors live in the owning State native registry;
// dynamic host/C closures are bridged per-State via ArenaNative + GoRefs.
type NativeFunc struct {
	Name        string
	Fn          func(s *State, args []Value) ([]Value, error)
	FastFn      func(s *State, args []Value) (Value, error) // optional zero-alloc single-return fast path
	Intrinsic   uint8
	Collectable bool // true for dynamic C closures without upvalues (e.g. Go callbacks)
	internal    bool // true for VM-owned closures whose upvalues are inaccessible to host Upvalue APIs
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
// stored inside State.arena. Open iff ownerRef != arena.NullRef. While open, closed.bits
// and closed.tag store the doubly-linked openNext/openPrev ObjRefs on the owning Thread's
// descending stackIdx list (matching PUC-Rio lobject.h:UpVal.u union).
type Upvalue struct {
	hdr      arena.GCHeader // 8B: Kind=gcKindUpvalue
	self     arena.ObjRef   // 4B: own ObjRef in State.arena
	ownerRef arena.ObjRef   // 4B: owning Thread ObjRef (NullRef when closed)
	closed   Value          // 16B: closed value, or openNext/openPrev links while open
	id       uint64         // 8B: lazily assigned non-owning debug.upvalueid token
	stackIdx int32          // 4B: stack index on owner thread when open
	_        uint32         // 4B pad -> 48B exact
}

const (
	_ = uint(48 - unsafe.Sizeof(Upvalue{}))
	_ = uint(unsafe.Sizeof(Upvalue{}) - 48)
)

func (u *Upvalue) openNext() arena.ObjRef { return arena.ObjRef(u.closed.bits) }
func (u *Upvalue) openPrev() arena.ObjRef { return arena.ObjRef(u.closed.tag) }

func (u *Upvalue) setOpenNext(ref arena.ObjRef) { u.closed.bits = uint64(ref) }
func (u *Upvalue) setOpenPrev(ref arena.ObjRef) { u.closed.tag = uint64(ref) }

func (u *Upvalue) setOpenLinks(next, prev arena.ObjRef) {
	u.closed.bits = uint64(next)
	u.closed.tag = uint64(prev)
}

func (u *Upvalue) unlinkOpen(a *arena.Arena) {
	next := u.openNext()
	prev := u.openPrev()
	if next != arena.NullRef {
		arena.AsSmall[Upvalue](a, next).setOpenPrev(prev)
	}
	if prev != arena.NullRef {
		arena.AsSmall[Upvalue](a, prev).setOpenNext(next)
	} else {
		arena.AsSmall[Thread](a, u.ownerRef).openUpval = next
	}
}

func (s *State) newUpvalTokenID() uint64 {
	s.lastUpvalTokenID++
	return s.lastUpvalTokenID
}

func (u *Upvalue) tokenID(s *State) uint64 {
	if u.id == 0 {
		u.id = s.newUpvalTokenID()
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
	s.setClosedUpvalVal(u, v)
}

// ArenaProto is a 48-byte zero-pointer (noscan, ptrdata == 0) GC-managed prototype header
// stored inside State.arena. Its constants, inline caches, and child proto refs live in
// State.arena; the Go *boundProto descriptor lives in State.protos[protoIdx] and is cleared
// automatically when Collector sweeps this ArenaProto.
type ArenaProto struct {
	hdr       arena.WorkHeader // 12B: Kind=gcKindProto
	self      arena.ObjRef     // 4B: own ObjRef in State.arena
	constsRef arena.ObjRef     // 4B: raw Arena []Value constants
	icRef     arena.ObjRef     // 4B: raw Arena []ICEntry inline caches
	subRef    arena.ObjRef     // 4B: raw Arena []arena.ObjRef child ArenaProtos
	protoIdx  uint32           // 4B: 1-based index into State.protos
	nConsts   uint32           // 4B
	nIC       uint32           // 4B
	nSub      uint32           // 4B
	_         uint32
}

const (
	_ = uint(48 - unsafe.Sizeof(ArenaProto{}))
	_ = uint(unsafe.Sizeof(ArenaProto{}) - 48)
)

// protoSharedStr tracks a Go string backing array shared by two or more State-owned
// boundProtos within a compiled/undumped proto tree so its bytes are billed once on first
// attachment and freed only when the last referencing ArenaProto is swept.
type protoSharedStr struct {
	bytes int64
	refs  uint32
}

type protoSharedList struct {
	items []*protoSharedStr
}

// singleSharedList combines the sole shared string counter, 1-element slice backing, and
// protoSharedList header into one allocation for the common multi-proto case (shared Source).
type singleSharedList struct {
	sh    protoSharedStr
	items [1]*protoSharedStr
	list  protoSharedList
}

// boundProto binds an immutable *bytecode.Proto to one State's Arena constants and IC slice.
// Owned strictly by its ArenaProto in State.arena so GC reclaims unused load() chunks cleanly.
type boundProto struct {
	proto      *bytecode.Proto
	insns      codeWords
	consts     []Value // slice view directly into ArenaProto.constsRef (noscan!)
	icSlots    []int32
	ic         []ICEntry      // slice view directly into ArenaProto.icRef (noscan!)
	sub        []arena.ObjRef // slice view directly into ArenaProto.subRef (noscan!)
	arenaRef   arena.ObjRef   // owning ArenaProto ObjRef
	protoIdx   uint32
	goBytes    int64 // Go-side retained bytecode.Proto bytes accounted in State.extraMemBytes
	numParams  uint8
	maxStack   uint8
	isVararg   bool
	sharedStrs *protoSharedList // non-nil only for State-owned multi-proto trees sharing Go strings
}

// Closure is a 32-byte zero-pointer (noscan, ptrdata == 0) Lua function closure stored in State.arena.
type Closure struct {
	hdr       arena.WorkHeader // 12B: Kind=gcKindClosure
	self      arena.ObjRef     // 4B: own ObjRef in State.arena
	protoRef  arena.ObjRef     // 4B: ArenaProto ObjRef in State.arena
	upvalsRef arena.ObjRef     // 4B: raw Arena []arena.ObjRef (length == nUpvals)
	protoIdx  uint32           // 4B: cached ArenaProto.protoIdx for 1-load OP_CALL dispatch
	nUpvals   uint16           // 2B
	_         uint16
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

func (an *ArenaNative) upvalID(s *State, fn Value, idx int) (uint64, error) {
	total := int(an.nUpvals)
	if idx < 0 || idx >= total {
		return 0, nil
	}
	if an.upvalIDsRef == arena.NullRef {
		ref, err := s.allocArenaWithRoots(total*8, true, fn, NilValue(), NilValue())
		if err != nil {
			return 0, err
		}
		an.upvalIDsRef = ref
	}
	ids := arena.SliceFast[uint64](s.arena, an.upvalIDsRef, 0, total)
	if ids[idx] == 0 {
		ids[idx] = s.newUpvalTokenID()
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

// CompileFunc compiles Lua 5.5 source text into a verified *bytecode.Proto.
type CompileFunc func(name, src string) (*bytecode.Proto, error)

// Predefined Lua 5.5.1 registry indices (lua.h: LUA_RIDX_*).
const (
	ridxRef        = 1 // reserved for the reference mechanism
	ridxGlobals    = 2 // LUA_RIDX_GLOBALS
	ridxMainThread = 3 // LUA_RIDX_MAINTHREAD
)

// State is a single-goroutine Lua 5.5.1 execution state (multiple States share immutable Protos
// and frozen stdlib strings, while each State owns an independent noscan Arena & Lua 5.5 Collector).
type State struct {
	// Per-State noscan Arena, true PUC-Rio Lua 5.5.1 Collector, and generational GoRefs bridge.
	arena     *arena.Arena
	collector *arena.Collector
	goRefs    *arena.GoRefs

	intern stringInterner

	// Live boundProto table indexed by 1-based ArenaProto.protoIdx (cleared on ArenaProto sweep).
	protos       []*boundProto
	freeProtoIDs []uint32

	// Stack-chained transient roots for OOM GC steps.
	gcRoot *gcRootNode

	out    io.Writer
	errOut io.Writer

	compilerFn CompileFunc

	natives nativeRegistry

	// Cached stdlib builtin identities for TFORCALL / pairs / ipairs fast paths.
	builtinNext       *NativeFunc
	builtinIPairsIter *NativeFunc

	openFiles []*fileInner // open non-std file handles flushed on os.exit / closed LIFO on State.Close

	// Optional back-pointer to the owning high-level host wrapper (e.g. *moelua.State)
	// so callbacks registered inside a reusable Template resolve the active cloned State.
	host any

	// Per-State unified incremental memory accounting ledger.
	mem arena.Ledger

	intrFlag *atomic.Bool
	// Optional native JIT state (nil unless opted in via SetJITEnabled / WithJIT).
	jit *jitState

	// Transient replacement error escaping a protected call on uncaughtErrThread
	// (consumed synchronously by the unwinding caller without allocating a GoRefs slot).
	uncaughtErr error
	// Active topProtected call error cause (stored inline on State so error paths at
	// zero budget headroom never allocate protCallState).
	protErrCause error

	// Lazily allocated protected-call Go message handler stack (allocated only when a
	// caller installs a Go message handler) and depth>=2 staged CloseScope return overflow.
	prot *protCallState

	// Owning high-level wrapper (e.g. *moelua.State) and its *State slot, kept separate from
	// user-replaceable SetHost/Host[T] so Go callbacks reuse a single wrapper and Close /
	// BuildTemplate invalidate it automatically while keeping hot-path ready() pointer-only.
	owner     any
	ownerSlot **State

	// Inline depth-1 staged CloseScope return (ptr is at offset 0 so State's GC ptrdata ends here).
	staged stagedScopeReturn

	// --- Scalar / noscan tail (no Go pointers beyond this point) ---
	// Hot per-write/call/GC scalar fields kept adjacent in one 64-byte cache line.
	memLimit            int64
	nCcalls             int
	curRef              arena.ObjRef // currently executing Thread (mainThread or resumed coroutine)
	mainThreadRef       arena.ObjRef
	registryRef         arena.ObjRef
	twups               arena.ObjRef // intrusive head of threads with open upvalues (lstate.h:global_State.twups)
	uncaughtErrThread   arena.ObjRef
	openedLibs          LibMask
	memExceeded         bool
	hasMemResource      bool
	allocGuarded        bool // true iff memLimit > 0 || hasMemResource (1-byte fast-path check)
	closeSelfPending    bool // coroutine.close on the running thread can unwind through a callback
	gcCheckArmed        bool // set by official luaC_checkGC object-creation/push entry points
	preserveFramesInGC  bool
	lastResumeErrStatus closeStatus
	warnOn              bool
	pkgAllowOS          bool
	protErrKind         ErrorKind
	protErrCallDepth    bool
	protoShrinkArmed    bool
	customCompiler      bool
	applyEnvInSetup     bool
	hasContBorrow       bool
	extraMemBytes       int64

	pins             pinTable      // noscan Arena-backed persistent host pins (State.Ref / moelua.Pin)
	tempRoots        tempRootStack // inline 8-slot noscan temp roots with budgeted Arena overflow
	nextCloseScopeID uint64
	nextCloseSlotSeq uint64
	typeMetaRefs     [9]arena.ObjRef // per-type metatables (debug.setmetatable on primitives!)
	shapes           shapeRegistry
	stringMetaRef    arena.ObjRef
	fileMetaRef      arena.ObjRef
	pkgRef           arena.ObjRef
	stdinRef         arena.ObjRef
	stdoutRef        arena.ObjRef
	stderrRef        arena.ObjRef
	defaultInputRef  arena.ObjRef
	defaultOutputRef arena.ObjRef
	protoEpoch       uint64
	nextDictGen      uint64
	startMonoNs      int64
	lastUpvalTokenID uint64
	gcSavedTop       int
	fsSearchers      int
	rng              [4]uint64    // Lua 5.5 xoshiro256** PRNG state
	childExecDepth   atomic.Int32 // >0 while os.execute child process is running (ignores CLI SIGINT)
	closeSelfNCcalls int32        // live nCcalls captured when coroutine.close() targets running thread (uses trailing 4B pad)
}

// Fast per-State Arena dereference helpers.
func (s *State) asString(v Value) *LuaString {
	a := s.arena
	if v.tag == tagFrozenString {
		a = s.intern.frozenArena
	}
	return arena.AsFast[LuaString](a, v.Ref())
}

func (s *State) asTable(v Value) *Table {
	return arena.AsSmall[Table](s.arena, v.Ref())
}

func (s *State) asClosure(v Value) *Closure {
	return arena.AsSmall[Closure](s.arena, v.Ref())
}

func (s *State) asThread(v Value) *Thread {
	return arena.AsSmall[Thread](s.arena, v.Ref())
}

func (s *State) asUserdata(v Value) *Userdata {
	return arena.AsSmall[Userdata](s.arena, v.Ref())
}

func (s *State) asArenaNative(v Value) *ArenaNative {
	return arena.AsSmall[ArenaNative](s.arena, v.Ref())
}

func (s *State) asNative(v Value) *NativeFunc {
	if v.tag == tagStaticNative {
		if idx := v.staticNativeIdx(); idx != 0 {
			return s.natives.entries[idx]
		}
		return &hostMsgHandlerDesc
	}
	return s.asDynNative(v)
}

func (s *State) asDynNative(v Value) *NativeFunc {
	an := arena.AsSmall[ArenaNative](s.arena, v.Ref())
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
	if !v.IsClosure() {
		return nil
	}
	return s.asClosure(v)
}

func (s *State) AsNative(v Value) *NativeFunc {
	if !v.IsNative() {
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
func (s *State) SetHost(h any) {
	s.host = h
}

// BindOwner registers the single owning high-level wrapper (e.g. *moelua.State) and its
// *State slot once for the lifetime of s (until Close/BuildTemplate), independently of
// generic SetHost/Host[T]. Restricted to internal module packages via arena.RootOwnerToken;
// subsequent attempts on an already-owned State are no-ops returning false.
func (s *State) BindOwner(_ arena.RootOwnerToken, owner any, vmSlot **State) bool {
	if s.IsClosed() {
		*vmSlot = nil
		return false
	}
	if s.owner != nil {
		return false
	}
	s.owner = owner
	s.ownerSlot = vmSlot
	return true
}

// Owner returns the owning high-level wrapper bound via BindOwner.
func (s *State) Owner() any {
	if s == nil {
		return nil
	}
	return s.owner
}

func (s *State) detachHost() {
	if s.ownerSlot != nil {
		*s.ownerSlot = nil
		s.ownerSlot = nil
	}
	s.owner = nil
	s.host = nil
}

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
	s, err := cloneFromStdTemplate(LibAll, false, 0, nil)
	if err != nil {
		panic(err)
	}
	return s
}

// NewStateNoEnv creates a new Lua 5.5.1 State ignoring LUA_PATH/LUA_CPATH environment variables (CLI -E).
func NewStateNoEnv() *State {
	s, err := cloneFromStdTemplate(LibAll, true, 0, nil)
	if err != nil {
		panic(err)
	}
	return s
}

// NewStateWithLibs creates a new Lua 5.5.1 State with only the standard libraries selected by mask,
// optional per-State VM memory limit in bytes (<= 0 disables the cap), and optional MemoryResource
// (nil uses Go's default heap).
func NewStateWithLibs(mask LibMask, noEnv bool, memLimit int64, memRes MemoryResource) (*State, error) {
	return cloneFromStdTemplate(mask, noEnv, memLimit, memRes)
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
	if s.arena == nil || !v.IsGCObject() {
		return false
	}
	return s.arena.IsLive(v.Ref())
}

// newBootstrapStateWithLibs builds a fresh State from scratch with the selected stdlibs;
// used once to construct a reusable Template snapshot.
func newBootstrapStateWithLibs(mask LibMask, memLimit int64, memRes MemoryResource) (*State, error) {
	a := arena.NewWithResource(memRes)
	goRefs := arena.NewGoRefs()
	boot := arena.NewWithResource(memRes)
	initLive := a.AllocBytes() + boot.AllocBytes()
	initMeta := a.MetadataBytes() + goRefs.MetadataBytes() + boot.MetadataBytes()
	if memLimit > 0 && initLive+initMeta > memLimit {
		a.Close()
		boot.Close()
		goRefs.ClearAll()
		return nil, newOutOfMemoryError()
	}
	s := &State{
		arena:          a,
		goRefs:         goRefs,
		out:            os.Stdout,
		errOut:         os.Stderr,
		startMonoNs:    time.Since(processStartTime).Nanoseconds(),
		hasMemResource: memRes != nil,
		allocGuarded:   memRes != nil,
	}
	s.mem.Init(initLive, initMeta)
	if memLimit > 0 {
		s.setMemoryLimit(memLimit)
	}
	a.BindLedger(&s.mem)
	goRefs.BindLedger(&s.mem)
	boot.BindLedger(&s.mem)
	s.mem.BindEmergencyGC(s)
	if err := s.intern.initBootstrap(boot, &s.mem); err != nil {
		s.Close()
		if isMemError(err) {
			return nil, newOutOfMemoryError()
		}
		return nil, err
	}
	s.initCollector()
	s.seedRNG(makeRandomSeed(s), 0)
	if err := s.shapes.init(s); err != nil {
		s.Close()
		if isMemError(err) {
			return nil, newOutOfMemoryError()
		}
		return nil, err
	}

	th, err := s.newThread(initFastStackCap, initFastFrameCap)
	if err != nil {
		s.Close()
		if isMemError(err) {
			return nil, newOutOfMemoryError()
		}
		return nil, err
	}
	th.nny = 1 // main thread is never yieldable (L->nny = 1)
	s.mainThreadRef = th.self
	s.curRef = th.self

	env := s.NewDictTable(64)
	if env == nil {
		_ = s.ConsumeMemErr()
		s.Close()
		return nil, newOutOfMemoryError()
	}
	reg := s.NewDictTable(16)
	if reg == nil {
		_ = s.ConsumeMemErr()
		s.Close()
		return nil, newOutOfMemoryError()
	}
	s.registryRef = reg.self
	reg.RawSetInt(s, ridxRef, FalseValue())
	if err := s.ConsumeMemErr(); err != nil {
		s.Close()
		return nil, newOutOfMemoryError()
	}
	reg.RawSetInt(s, ridxGlobals, TableValue(env))
	if err := s.ConsumeMemErr(); err != nil {
		s.Close()
		return nil, newOutOfMemoryError()
	}
	reg.RawSetInt(s, ridxMainThread, ThreadValue(th))
	if err := s.ConsumeMemErr(); err != nil {
		s.Close()
		return nil, newOutOfMemoryError()
	}
	s.mem.SetReady(true)
	if err := s.OpenLibs(mask); err != nil {
		s.Close()
		if isMemError(err) {
			return nil, newOutOfMemoryError()
		}
		return nil, err
	}
	return s, nil
}

type protectedMsgHandler interface {
	handleMessage(s *State, err Value) (Value, error)
}

type rawMsgHandler MessageHandler

func (h rawMsgHandler) handleMessage(s *State, err Value) (Value, error) {
	return h(s, err)
}

type hostMsgHandler[H any] func(H, Value) (Value, error)

func (h hostMsgHandler[H]) handleMessage(s *State, err Value) (Value, error) {
	host, _ := s.Host[H]()
	return h(host, err)
}

type ownerMsgHandler[H any] func(H, Value) (Value, error)

func (h ownerMsgHandler[H]) handleMessage(s *State, err Value) (Value, error) {
	owner, _ := s.owner.(H)
	return h(owner, err)
}

type protHandlerSlot struct {
	thread   arena.ObjRef
	pcallIdx int
	handler  protectedMsgHandler
}

func (h protHandlerSlot) callNative(s *State, args []Value) (Value, error) {
	errVal := NilValue()
	if len(args) > 0 {
		errVal = args[0]
	}
	return h.handler.handleMessage(s, errVal)
}

// Reserved static native slot 0 dispatches host Go message handlers without
// registering an entry in State.natives (stdlib entries start at index 1).
var (
	hostMsgHandlerDesc = NativeFunc{FastFn: nativeHostMsgHandler}
	hostMsgHandlerVal  = staticNativeValue(0)
)

// processStartTime is an immutable monotonic reference captured at package init so
// each State stores only an 8-byte monotonic offset instead of a 24-byte time.Time.
var processStartTime = time.Now()

func (s *State) defaultInputVal() Value  { return userdataRefValue(s.defaultInputRef) }
func (s *State) defaultOutputVal() Value { return userdataRefValue(s.defaultOutputRef) }

type stagedScopeReturn struct {
	ptr      *Value // backing slice pointer (offset 0 so State's GC ptrdata stops here)
	scopeID  uint64
	thRef    arena.ObjRef
	nframe   int32
	base     int32
	n        int32
	promoted bool
}

func (e stagedScopeReturn) values() []Value {
	if e.ptr == nil || e.n <= 0 {
		return nil
	}
	return unsafe.Slice(e.ptr, e.n)
}

type protCallState struct {
	handlersBuf [4]protHandlerSlot
	handlers    []protHandlerSlot
	staged      []stagedScopeReturn
}

const (
	protCallStateBytes     = int64(unsafe.Sizeof(protCallState{}))
	protHandlerSlotBytes   = int64(unsafe.Sizeof(protHandlerSlot{}))
	stagedScopeReturnBytes = int64(unsafe.Sizeof(stagedScopeReturn{}))
)

func (s *State) protMetaBytes() int64 {
	if s.prot == nil {
		return 0
	}
	n := protCallStateBytes
	if cap(s.prot.handlers) > len(s.prot.handlersBuf) {
		n += int64(cap(s.prot.handlers)) * protHandlerSlotBytes
	}
	n += int64(cap(s.prot.staged)) * stagedScopeReturnBytes
	return n
}

func (s *State) ensureProtState(root Value, roots []Value) error {
	if s.prot != nil {
		return nil
	}
	if err := s.commitMetadataWithRoots(protCallStateBytes, root, NilValue(), roots); err != nil {
		return err
	}
	s.prot = &protCallState{}
	return nil
}

func (s *State) stageInlineReturn(th *Thread, base int, res []Value) {
	s.staged = stagedScopeReturn{
		ptr:     &res[0],
		scopeID: th.topScopeID,
		thRef:   th.self,
		nframe:  int32(th.nframe),
		base:    int32(base),
		n:       int32(len(res)),
	}
}

// stagedEntries visits the inline entry first, then any overflow entries, in insertion order.
func (s *State) stagedEntries(yield func(*stagedScopeReturn) bool) {
	if s.staged.scopeID == 0 || !yield(&s.staged) || s.prot == nil {
		return
	}
	for i := range s.prot.staged {
		if !yield(&s.prot.staged[i]) {
			return
		}
	}
}

func (s *State) shrinkStaged(p *protCallState, w int) {
	if w >= len(p.staged) {
		return
	}
	clear(p.staged[w:])
	if w == 0 {
		if oldCap := cap(p.staged); oldCap > 0 && !s.IsClosed() {
			s.mem.AdjustMetadata(-int64(oldCap) * stagedScopeReturnBytes)
		}
		p.staged = nil
		return
	}
	p.staged = p.staged[:w]
}

// filterStaged retains only entries where keep returns true in exact insertion order,
// maintaining the invariant that s.staged.scopeID == 0 implies len(s.prot.staged) == 0.
func (s *State) filterStaged(keep func(stagedScopeReturn) bool) {
	if s.staged.scopeID == 0 {
		return
	}
	hasInline := false
	if keep(s.staged) {
		hasInline = true
	} else {
		s.staged = stagedScopeReturn{}
	}
	p := s.prot
	if p == nil || len(p.staged) == 0 {
		return
	}
	w := 0
	for i := 0; i < len(p.staged); i++ {
		e := p.staged[i]
		if !keep(e) {
			continue
		}
		if !hasInline {
			s.staged = e
			hasInline = true
			continue
		}
		p.staged[w] = e
		w++
	}
	s.shrinkStaged(p, w)
}

func (s *State) setStagedReturn(entry stagedScopeReturn) error {
	for {
		if s.staged.scopeID == 0 {
			s.staged = entry
			return nil
		}
		// Replace any existing entry for the exact same (thread, frame, scope) and drop
		// any earlier promoted entry on the same scope now superseded by a direct call.
		replaced := false
		if s.staged.thRef == entry.thRef && s.staged.nframe == entry.nframe && s.staged.scopeID == entry.scopeID {
			s.staged = entry
			replaced = true
		}
		if p := s.prot; p != nil && len(p.staged) > 0 {
			w := 0
			for i := 0; i < len(p.staged); i++ {
				e := p.staged[i]
				if e.thRef == entry.thRef && e.nframe == entry.nframe && e.scopeID == entry.scopeID {
					if !replaced {
						p.staged[w] = entry
						w++
						replaced = true
					}
					continue
				}
				p.staged[w] = e
				w++
			}
			s.shrinkStaged(p, w)
		}
		if replaced {
			return nil
		}
		if s.prot == nil {
			if err := s.ensureProtState(NilValue(), entry.values()); err != nil {
				return err
			}
			// Emergency GC inside ensureProtState may have cleared s.staged.scopeID;
			// re-check from the top to preserve the inline-first invariant.
			continue
		}
		p := s.prot
		if len(p.staged) < cap(p.staged) {
			p.staged = append(p.staged, entry)
			return nil
		}
		if ok, err := s.growStagedReturnSlow(p, entry); err != nil {
			return err
		} else if ok {
			return nil
		}
	}
}

//go:noinline
func (s *State) growStagedReturnSlow(p *protCallState, entry stagedScopeReturn) (bool, error) {
	oldCap := cap(p.staged)
	newCap := max(oldCap*2, 2)
	delta := int64(newCap-oldCap) * stagedScopeReturnBytes
	if err := s.commitMetadataWithRoots(delta, NilValue(), NilValue(), entry.values()); err != nil {
		return false, err
	}
	// Emergency GC inside commitMetadataWithRoots may have swept dead threads, freeing
	// the inline slot or shrinking p.staged (already refunding oldCap). Refund our
	// provisional delta and re-evaluate against the true post-GC state.
	if s.staged.scopeID == 0 || cap(p.staged) != oldCap || len(p.staged) < cap(p.staged) {
		s.mem.AdjustMetadata(-delta)
		return false, nil
	}
	next := make([]stagedScopeReturn, len(p.staged)+1, newCap)
	copy(next, p.staged)
	next[len(p.staged)] = entry
	p.staged = next
	return true, nil
}

func (s *State) clearStagedSlotsBelow(th *Thread, nframe int, scopeID uint64, limit int) {
	if s.staged.scopeID == 0 {
		return
	}
	nf := int32(nframe)
	st := th.stackSlice(s.arena)
	lim := min(limit, len(st))
	for e := range s.stagedEntries {
		if e.thRef == th.self && e.nframe == nf && e.scopeID == scopeID {
			b := int(e.base)
			if end := min(b+int(e.n), lim); b >= 0 && b < end {
				fillNil(st[b:end])
			}
		}
	}
}

type stagedSyncMode uint8

const (
	stagedPullFrame stagedSyncMode = iota
	stagedPushFrame
	stagedPushScope
	stagedPushThread
)

func syncStagedEntry(st []Value, base int32, ret []Value, toStack bool) {
	b := int(base)
	n := len(ret)
	if b < 0 || b+n > len(st) {
		return
	}
	if toStack {
		copy(st[b:b+n], ret)
		return
	}
	for j := range ret {
		if v := st[b+j]; ret[j] != v {
			ret[j] = v
		}
	}
}

func (s *State) hasSingleStagedOnFrame(thRef arena.ObjRef, nframe int) bool {
	return s.prot == nil && s.staged.n == 1 && s.staged.thRef == thRef && s.staged.nframe == int32(nframe)
}

// syncOneStaged synchronizes a single staged value for the frame fast path.
func (e *stagedScopeReturn) syncOneStaged(st []Value, mode stagedSyncMode) {
	if b := int(e.base); b < len(st) {
		dst, src := &st[b], e.ptr
		if mode == stagedPullFrame {
			dst, src = src, dst
		}
		if *dst != *src {
			*dst = *src
		}
	}
}

// pushStagedFrameToStack writes Go-side edits across all staged returns on (th, nframe)
// into th's live stack before __close runs, so nested __close callbacks observe updated
// values via debug.getlocal and GC roots replacement objects placed by Go.
// Caller must verify s.staged.scopeID != 0. Returns true iff scopeID itself has at
// least one staged return on (th, nframe).
func (s *State) pushStagedFrameToStack(th *Thread, st []Value, nframe int, scopeID uint64) bool {
	if s.hasSingleStagedOnFrame(th.self, nframe) {
		s.staged.syncOneStaged(st, stagedPushFrame)
		return s.staged.scopeID == scopeID
	}
	return s.syncStagedSlow(th, st, nframe, scopeID, stagedPushFrame)
}

// pullStagedFrameFromStack copies any live stack mutations (e.g. debug.setlocal in
// __close) back into all staged returns on (th, nframe) after __close completes so outer
// scopes never overwrite inner __close updates with stale copies.
// Caller must verify s.staged.scopeID != 0.
func (s *State) pullStagedFrameFromStack(th *Thread, st []Value, nframe int) {
	if s.hasSingleStagedOnFrame(th.self, nframe) {
		s.staged.syncOneStaged(st, stagedPullFrame)
		return
	}
	s.syncStagedSlow(th, st, nframe, 0, stagedPullFrame)
}

//go:noinline
func (s *State) syncStagedSlow(th *Thread, st []Value, nframe int, scopeID uint64, mode stagedSyncMode) bool {
	hasScope := false
	nf := int32(nframe)
	for e := range s.stagedEntries {
		if e.thRef == th.self && (mode == stagedPushThread || e.nframe == nf) {
			match := e.scopeID == scopeID
			hasScope = hasScope || match
			if mode != stagedPushScope || match {
				syncStagedEntry(st, e.base, e.values(), mode != stagedPullFrame)
			}
		}
	}
	return hasScope
}

func (s *State) pushStagedScopeToStack(th *Thread, nframe int, scopeID uint64) bool {
	if s.staged.scopeID == 0 {
		return false
	}
	return s.syncStagedSlow(th, th.stackSlice(s.arena), nframe, scopeID, stagedPushScope)
}

func repackStagedEntry(st []Value, base int32, n, dstBase int) (int32, int) {
	src := int(base)
	if n > 0 && src >= 0 && src+n <= len(st) && dstBase+n <= len(st) {
		if dstBase < src {
			copy(st[dstBase:dstBase+n], st[src:src+n])
			return int32(dstBase), dstBase + n
		}
		return base, max(dstBase, src+n)
	}
	return base, dstBase
}

// repackStagedScope compacts sc's staged return entries down to dstBase, optionally
// reparenting them as promoted entries on newScopeID, and clears vacated stack slots.
func (s *State) repackStagedScope(th *Thread, nframe int, scopeID uint64, dstBase int, newScopeID uint64, markPromoted bool) {
	if s.staged.scopeID == 0 {
		return
	}
	nf := int32(nframe)
	st := th.stackSlice(s.arena)
	for e := range s.stagedEntries {
		if e.thRef == th.self && e.nframe == nf && e.scopeID == scopeID {
			e.base, dstBase = repackStagedEntry(st, e.base, int(e.n), dstBase)
			if markPromoted {
				e.scopeID = newScopeID
				e.promoted = true
			}
		}
	}
	if end := min(th.top, len(st)); dstBase < end {
		fillNil(st[dstBase:end])
	}
	th.top = dstBase
}

func (s *State) maxFrameStagedEnd(thRef arena.ObjRef, nframe int) int {
	maxEnd := 0
	nf := int32(nframe)
	for e := range s.stagedEntries {
		if e.thRef == thRef && e.nframe == nf {
			maxEnd = max(maxEnd, int(e.base)+int(e.n))
		}
	}
	return maxEnd
}

func (s *State) discardStagedScope(thRef arena.ObjRef, nframe int, scopeID uint64) {
	if s.staged.scopeID == 0 {
		return
	}
	nf := int32(nframe)
	s.filterStaged(func(e stagedScopeReturn) bool {
		return !(e.thRef == thRef && e.nframe == nf && e.scopeID == scopeID)
	})
}

func (s *State) discardStagedReturnsAbove(thRef arena.ObjRef, targetDepth int) {
	if s.staged.scopeID == 0 {
		return
	}
	td := int32(targetDepth)
	s.filterStaged(func(e stagedScopeReturn) bool {
		return !(e.thRef == thRef && e.nframe > td)
	})
}

func (s *State) discardStagedReturnsSince(thRef arena.ObjRef, nframe int, afterScopeID uint64) {
	if s.staged.scopeID == 0 {
		return
	}
	nf := int32(nframe)
	s.filterStaged(func(e stagedScopeReturn) bool {
		return !(e.thRef == thRef && (e.nframe > nf || (e.nframe == nf && e.scopeID > afterScopeID)))
	})
}

func (s *State) discardStagedAtOrAbove(thRef arena.ObjRef, nframe, minBase int) {
	if s.staged.scopeID == 0 {
		return
	}
	nf := int32(nframe)
	s.filterStaged(func(e stagedScopeReturn) bool {
		return !(e.thRef == thRef && e.nframe == nf && int(e.base)+int(e.n) > minBase)
	})
}

func (s *State) takeFrameStagedReturns(thRef arena.ObjRef, nframe int) (minBase int, found bool) {
	if s.staged.scopeID == 0 {
		return 0, false
	}
	nf := int32(nframe)
	s.filterStaged(func(e stagedScopeReturn) bool {
		if e.thRef == thRef && e.nframe == nf {
			if !found || int(e.base) < minBase {
				minBase = int(e.base)
				found = true
			}
			return false
		}
		return true
	})
	return minBase, found
}

// promoteStagedScope moves sc's staged return entries to sc.prev when an outer
// same-frame scope still has active TBC variables, dropping any earlier promoted
// entries on sc.prev while keeping sc.prev's own direct staged return untouched.
func (s *State) promoteStagedScope(th *Thread, sc *CloseScope, protectTop int) {
	thRef := th.self
	nf := int32(sc.nframe)
	outerID := sc.prev.id
	dstBase := max(int(sc.prev.base), protectTop, int(th.tbclist)+1)
	s.filterStaged(func(e stagedScopeReturn) bool {
		if e.thRef == thRef && e.nframe == nf && e.scopeID == outerID {
			if e.promoted {
				return false
			}
			if end := int(e.base) + int(e.n); end > dstBase {
				dstBase = end
			}
		}
		return true
	})
	s.repackStagedScope(th, sc.nframe, sc.id, dstBase, outerID, true)
}

func (s *State) pushProtHandler(slot protHandlerSlot, fn Value, args []Value) (int, error) {
	if err := s.ensureProtState(fn, args); err != nil {
		return -1, err
	}
	p := s.prot
	if p.handlers == nil {
		p.handlers = p.handlersBuf[:0]
	}
	idx := len(p.handlers)
	if idx < cap(p.handlers) {
		p.handlers = p.handlers[:idx+1]
		p.handlers[idx] = slot
		return idx, nil
	}
	return s.pushProtHandlerSlow(p, slot, fn, args)
}

//go:noinline
func (s *State) pushProtHandlerSlow(p *protCallState, slot protHandlerSlot, fn Value, args []Value) (int, error) {
	oldCap := cap(p.handlers)
	leavingInline := oldCap == len(p.handlersBuf)
	newCap := max(oldCap*2, len(p.handlersBuf)*2)
	delta := int64(newCap) * protHandlerSlotBytes
	if !leavingInline {
		delta = int64(newCap-oldCap) * protHandlerSlotBytes
	}
	if err := s.commitMetadataWithRoots(delta, fn, NilValue(), args); err != nil {
		return -1, err
	}
	next := make([]protHandlerSlot, len(p.handlers)+1, newCap)
	copy(next, p.handlers)
	idx := len(p.handlers)
	next[idx] = slot
	if leavingInline {
		clear(p.handlersBuf[:])
	}
	p.handlers = next
	return idx, nil
}

//go:noinline
func (s *State) popProtHandler(idx int) {
	p := s.prot
	if p == nil || idx < 0 || idx >= len(p.handlers) {
		return
	}
	p.handlers[idx] = protHandlerSlot{}
	if cap(p.handlers) > len(p.handlersBuf) && idx <= len(p.handlersBuf) {
		oldCap := cap(p.handlers)
		copy(p.handlersBuf[:idx], p.handlers[:idx])
		p.handlers = p.handlersBuf[:idx]
		if !s.IsClosed() {
			s.mem.AdjustMetadata(-int64(oldCap) * protHandlerSlotBytes)
		}
		return
	}
	p.handlers = p.handlers[:idx]
}

func (s *State) findProtHandler(th *Thread, cfIdx int) (protHandlerSlot, bool) {
	if s.prot == nil || th == nil {
		return protHandlerSlot{}, false
	}
	slots := s.prot.handlers
	for j := len(slots) - 1; j >= 0; j-- {
		if slots[j].thread == th.self && slots[j].pcallIdx < cfIdx {
			return slots[j], true
		}
	}
	return protHandlerSlot{}, false
}

// bindDebugHostMsgHandler lazily materializes a GC-managed NativeFunc bound to the
// exact protected-call handler owning cfIdx when debug.getinfo("f") inspects a static
// hostMsgHandler frame.
func (s *State) bindDebugHostMsgHandler(th *Thread, cfIdx int) error {
	slot, ok := s.findProtHandler(th, cfIdx)
	if !ok {
		return nil
	}
	frames := th.framesSlice(s.arena)
	errSlot := frames[slot.pcallIdx].xpcallErrSlot()
	visible := th.stackSlice(s.arena)[errSlot]
	if visible == hostMsgHandlerVal {
		bound, err := s.NewNative(&NativeFunc{
			FastFn:      slot.callNative,
			Collectable: true,
		})
		if err != nil {
			return err
		}
		visible = bound
		th.stackSlice(s.arena)[errSlot] = visible
	}
	cf := &th.framesSlice(s.arena)[cfIdx]
	cf.nativeFn = visible
	th.stackSlice(s.arena)[cf.funcIdx] = visible
	return nil
}

// MessageHandler transforms a Lua error value while the failing call stack is still live
// (analogous to PUC-Rio lua_pcall's C message handler). Return the replacement Lua Value
// (NilValue normalizes to "<no error object>"), or return a non-nil error to raise inside
// error handling (re-entering up to maxCCallsErrHandler -> ErrorHandler).
type MessageHandler func(s *State, err Value) (Value, error)

func nativeHostMsgHandler(s *State, args []Value) (Value, error) {
	th := s.cur()
	if th != nil && th.nframe > 0 {
		if slot, ok := s.findProtHandler(th, th.nframe-1); ok {
			return slot.callNative(s, args)
		}
	}
	if len(args) > 0 {
		return args[0], nil
	}
	return NilValue(), nil
}

func (s *State) isMemErrString(v Value) bool {
	if !v.IsString() {
		return false
	}
	memErr := s.intern.fixedErrorString("not enough memory")
	return memErr != nil && s.asString(v) == memErr
}

// Error wraps an arbitrary Lua Value v as a *LuaError to return from Go callbacks
// (matching PUC-Rio lapi.c:lua_error). Only the State's canonical interned short
// "not enough memory" string object (not an external string with the same bytes) is
// classified as ErrorMemory (LUA_ERRMEM) and bypasses enclosing message handlers per
// lapi.c:1264-1265.
func (s *State) Error(v Value) error {
	if s.isMemErrString(v) {
		return s.memError()
	}
	return &LuaError{
		Val:    v,
		msg:    s.FormatValue(v),
		hasMsg: true,
		kind:   ErrorRuntime,
	}
}

//go:noinline
func (s *State) memError() *LuaError {
	return s.intern.memError()
}

func isMemError(err error) bool {
	le, ok := err.(*LuaError)
	return ok && le.kind == ErrorMemory
}

func (s *State) errErrError() *LuaError {
	return &LuaError{
		Val:    StringValue(s.intern.fixedErrorString("error in error handling")),
		msg:    "error in error handling",
		hasMsg: true,
		kind:   ErrorHandler,
	}
}

type stateRecursion State

func (r *stateRecursion) RecursionDepth() *int          { return &(*State)(r).nCcalls }
func (r *stateRecursion) RecursionLimit() int           { return maxCCalls }
func (r *stateRecursion) CheckRecursionOverflow() error { return (*State)(r).checkCallDepth() }

func (s *State) activeXPCallFrame(th *Thread) int {
	if th == nil || th.errFuncSlot == 0 {
		return -1
	}
	idx := int(th.errFuncSlot - 1)
	if idx < 0 || idx >= th.nframe {
		return -1
	}
	if th.framesSlice(s.arena)[idx].kind != frameXPCall {
		return -1
	}
	return idx
}

// xpcallErrFunc reads the live message handler from an active frameXPCall
// (funcIdx for host CallProtectedWithHandler, base+1 for Lua xpcall per lbaselib.c:497).
func (s *State) xpcallErrFunc(th *Thread, idx int) Value {
	return th.stackSlice(s.arena)[th.framesSlice(s.arena)[idx].xpcallErrSlot()]
}

func (s *State) luaFrameLinePrefix(cf *callFrame) (string, bool) {
	if cf == nil || cf.kind != frameLua {
		return "", false
	}
	cl := s.frameClosure(cf)
	if cl == nil {
		return "", false
	}
	p := s.boundProtoOf(cl).proto
	pc := cf.pc
	if !cf.atCurrentPC && pc > 0 {
		pc--
	}
	if line := getFuncLine(p, pc); line > 0 {
		return fmt.Sprintf("%s:%d: ", shortSrc(p.Source), line), true
	}
	src := "?"
	if !p.NoSource && p.Source != "" {
		src = shortSrc(p.Source)
	}
	return fmt.Sprintf("%s:?: ", src), true
}

func (s *State) luaTopFramePrefix(th *Thread) string {
	if th == nil || th.nframe <= 0 {
		return ""
	}
	prefix, _ := s.luaFrameLinePrefix(&th.framesSlice(s.arena)[th.nframe-1])
	return prefix
}

// applyActiveErrHandler runs the active xpcall message handler on err (matching
// ldebug.c:luaG_errormsg inside luaD_protectedparser where L->errfunc is inherited).
// Skips LUA_ERRMEM, LUA_ERRERR, and errors already handled by an xpcall handler.
func (s *State) applyActiveErrHandler(err error) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	if errors.Is(err, errCoroCloseSelf) {
		return NilValue(), err
	}
	th := s.cur()
	conv := s.convertRuntimeError(th, err, false)
	if s.closeSelfPending {
		return NilValue(), errCoroCloseSelf
	}
	if conv.status == closeErrMem || conv.status == closeErrErr {
		return s.normalizeErrVal(conv.val), nil
	}
	if le, ok := err.(*LuaError); ok && le.xpHandled {
		return s.normalizeErrVal(conv.val), nil
	}
	if j := s.activeXPCallFrame(th); j >= 0 {
		errVal, _, uerr := s.callXPCallHandler(th, s.xpcallErrFunc(th, j), conv.val, errIsOnStack(err))
		if s.IsClosed() {
			return NilValue(), ErrStateClosed
		}
		if uerr != nil {
			s.closeSelfPending = true
			return NilValue(), uerr
		}
		return errVal, nil
	}
	return s.normalizeErrVal(conv.val), nil
}

// handleNativeCallError runs the active xpcall message handler while the native
// call's +1 nCcalls level is still live (matching lua_call -> luaG_errormsg).
func (s *State) handleNativeCallError(th *Thread, err error) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	if err == nil || errors.Is(err, errYieldSentinel) || errors.Is(err, errCoroCloseSelf) || isMemError(err) || isErrErr(err) {
		return err
	}
	if le, ok := err.(*LuaError); ok && le.xpHandled {
		return err
	}
	j := s.activeXPCallFrame(th)
	if j < 0 {
		return err
	}
	conv := s.convertRuntimeError(th, err, false)
	if s.closeSelfPending {
		return errCoroCloseSelf
	}
	if conv.status == closeErrMem {
		return s.memError()
	}
	errVal, errSt, uerr := s.callXPCallHandler(th, s.xpcallErrFunc(th, j), conv.val, errIsOnStack(err))
	if s.IsClosed() {
		return ErrStateClosed
	}
	if uerr != nil {
		s.closeSelfPending = true
		return uerr
	}
	return &LuaError{
		Val:       errVal,
		xpHandled: true,
		kind:      errorKindFromCloseStatus(errSt),
	}
}

// checkCallDepth implements PUC-Rio lstate.c:luaE_checkcstack when s.nCcalls >= maxCCalls.
// Caller must already have incremented s.nCcalls to the live level.
//   - s.nCcalls == maxCCalls: raises "C stack overflow" (with Lua file:line prefix iff
//     isLua(L->ci) per ldebug.c:863), running any active xpcall message handler while
//     s.nCcalls == maxCCalls (matching ldebug.c:luaG_errormsg so the handler runs at
//     maxCCalls+1 with headroom up to maxCCallsErrHandler-1).
//   - s.nCcalls >= maxCCallsErrHandler: raises LUA_ERRERR ("error in error handling"),
//     bypassing message handlers (matching ldo.c:luaD_errerr).
//   - maxCCalls < s.nCcalls < maxCCallsErrHandler: returns nil (overflow-handling headroom).
//
//go:noinline
func (s *State) checkCallDepth() error {
	if s.nCcalls >= maxCCallsErrHandler {
		return s.errErrError()
	}
	if s.nCcalls != maxCCalls {
		return nil
	}
	th := s.cur()
	msgStr := "C stack overflow"
	msgVal := StringValue(s.intern.fixedErrorString("C stack overflow"))
	if prefix := s.luaTopFramePrefix(th); prefix != "" {
		msgStr = prefix + "C stack overflow"
		if ls, ierr := s.InternKey(msgStr); ierr == nil {
			msgVal = StringValue(ls)
			if gerr := s.gcCheckWithVal(msgVal); gerr != nil {
				return gerr
			}
		} else {
			return s.memError()
		}
	}
	if j := s.activeXPCallFrame(th); j >= 0 {
		errVal, st, uerr := s.callXPCallHandler(th, s.xpcallErrFunc(th, j), msgVal, false)
		if s.IsClosed() {
			return ErrStateClosed
		}
		if uerr != nil {
			s.closeSelfPending = true
			return uerr
		}
		if st == closeErrErr {
			return s.errErrError()
		}
		if st == closeErrMem {
			return s.memError()
		}
		return &LuaError{Val: errVal, xpHandled: true}
	}
	return &LuaError{
		Val:         msgVal,
		msg:         msgStr,
		hasMsg:      true,
		isCallDepth: true,
	}
}

func (s *State) enterCallDepth() (int, error) {
	saved := s.nCcalls
	s.nCcalls++
	if s.nCcalls >= maxCCalls {
		if err := s.checkCallDepth(); err != nil {
			s.nCcalls = saved
			return saved, err
		}
	}
	return saved, nil
}

func (s *State) advanceThreadCallDepthGen(th *Thread) {
	th.callDepthGen++
	if th.callDepthGen == 0 {
		frames := th.framesSlice(s.arena)
		for i := range th.nframe {
			frames[i].callDepthSlots = 0
			frames[i].finishCallDepthSlots = 0
			frames[i].callDepthGen = 0
		}
		th.callDepthGen = 1
	}
}

// attachFrameCallDepth records 1 already-charged nCcalls slot on th.frames[frameIdx].
// When asFinish is true, the slot is also tracked in finishCallDepthSlots so completeFinishOp
// releases only continuation slots while preserving frame-owned root slots.
func (s *State) attachFrameCallDepth(th *Thread, frameIdx int, asFinish bool) {
	if th.callDepthGen == 0 {
		th.callDepthGen = 1
	}
	cf := &th.framesSlice(s.arena)[frameIdx]
	if cf.callDepthGen != th.callDepthGen {
		cf.callDepthGen = th.callDepthGen
		cf.callDepthSlots = 0
		cf.finishCallDepthSlots = 0
	}
	cf.callDepthSlots++
	if asFinish {
		cf.finishCallDepthSlots++
	}
	cf.dirty = true
	th.callDepthHeldCount++
}

// addFrameCallDepth charges +1 to State.nCcalls and attributes it to th.frames[frameIdx].
func (s *State) addFrameCallDepth(th *Thread, frameIdx int) {
	s.attachFrameCallDepth(th, frameIdx, false)
	s.nCcalls++
}

// acquireFrameCallDepth charges +1 slot on th.frames[frameIdx] and checks for call-depth overflow.
// On error, releases the slot before returning.
func (s *State) acquireFrameCallDepth(th *Thread, frameIdx int, asFinish bool) error {
	s.attachFrameCallDepth(th, frameIdx, asFinish)
	s.nCcalls++
	if s.nCcalls >= maxCCalls {
		if err := s.checkCallDepth(); err != nil {
			s.releaseFrameCallDepth(th, frameIdx, asFinish, false)
			return err
		}
	}
	return nil
}

// releaseFrameCallDepthSlot releases all active call-depth slots attributed to cf.
func (s *State) releaseFrameCallDepthSlot(th *Thread, cf *callFrame) {
	if cf.callDepthGen == th.callDepthGen && cf.callDepthSlots > 0 {
		n := int(cf.callDepthSlots)
		cf.callDepthSlots = 0
		cf.finishCallDepthSlots = 0
		cf.callDepthGen = 0
		th.callDepthHeldCount -= uint16(n)
		s.nCcalls -= n
	}
}

// releaseFrameCallDepth releases call-depth slots on th.frames[frameIdx]:
// finishOnly=true releases continuation slots (1 when !all, all finishCallDepthSlots when all);
// finishOnly=false releases frame slots (1 when !all, all callDepthSlots when all).
func (s *State) releaseFrameCallDepth(th *Thread, frameIdx int, finishOnly, all bool) {
	if s.IsClosed() || th.callDepthHeldCount == 0 || frameIdx < 0 || frameIdx >= th.nframe {
		return
	}
	cf := &th.framesSlice(s.arena)[frameIdx]
	if cf.callDepthGen != th.callDepthGen {
		return
	}
	if !finishOnly && all {
		s.releaseFrameCallDepthSlot(th, cf)
		return
	}
	var n int
	if finishOnly {
		if cf.finishCallDepthSlots == 0 {
			return
		}
		if all {
			n = int(cf.finishCallDepthSlots)
			cf.finishCallDepthSlots = 0
		} else {
			n = 1
			cf.finishCallDepthSlots--
		}
		cf.callDepthSlots -= uint8(n)
	} else {
		if cf.callDepthSlots == 0 {
			return
		}
		n = 1
		cf.callDepthSlots--
	}
	if cf.callDepthSlots == 0 {
		cf.finishCallDepthSlots = 0
		cf.callDepthGen = 0
	}
	th.callDepthHeldCount -= uint16(n)
	s.nCcalls -= n
}

// releaseAllThreadCallDepth releases every active call-depth slot held on th in O(1)
// (matching ldo.c:luaD_rawrunprotected / precover restoring L->nCcalls on yieldable error).
func (s *State) releaseAllThreadCallDepth(th *Thread) {
	if th.callDepthHeldCount == 0 {
		return
	}
	s.nCcalls -= int(th.callDepthHeldCount)
	th.callDepthHeldCount = 0
	s.advanceThreadCallDepthGen(th)
}

// discardAllThreadCallDepth invalidates every active call-depth slot on th in O(1) without
// modifying s.nCcalls (used when resumeThread's defer restores s.nCcalls on yield/error/close).
func (s *State) discardAllThreadCallDepth(th *Thread) {
	if th.callDepthHeldCount == 0 {
		return
	}
	th.callDepthHeldCount = 0
	s.advanceThreadCallDepthGen(th)
}

func (s *State) unwindFramesTo(th *Thread, target int) {
	if th.nframe <= target {
		return
	}
	frames := th.framesSlice(s.arena)
	for i := th.nframe - 1; i >= target; i-- {
		cf := &frames[i]
		if cf.contRef != arena.NullGoHandle && s.goRefs != nil {
			s.goRefs.Free(cf.contRef)
			cf.contRef = arena.NullGoHandle
		}
		if cf.kind == framePCall || cf.kind == frameXPCall {
			th.errFuncSlot = cf.prevErrFuncSlot
		}
		if th.callDepthHeldCount > 0 {
			s.releaseFrameCallDepthSlot(th, cf)
		}
	}
	th.nframe = target
	if th.topScopeID != 0 && int(th.topScopeFrame) > target {
		th.clearCloseScope()
	}
	s.discardStagedReturnsAbove(th.self, target)
	s.pullContBorrowFromStack(th)
}

// releaseFrameCallDepthFrom releases frame-owned call-depth slots on preserved
// frames [target..th.nframe-1] without unwinding frames or touching the stack,
// keeping s.nCcalls and th.callDepthHeldCount consistent before an unprotected
// call restores savedNCcalls.
func (s *State) releaseFrameCallDepthFrom(th *Thread, target int) {
	if th.callDepthHeldCount == 0 || th.nframe <= target {
		return
	}
	frames := th.framesSlice(s.arena)
	for i := th.nframe - 1; i >= target && th.callDepthHeldCount > 0; i-- {
		s.releaseFrameCallDepthSlot(th, &frames[i])
	}
}

func isErrErr(err error) bool {
	le, ok := err.(*LuaError)
	return ok && le.kind == ErrorHandler
}

// ConsumeMemErr reports a deferred allocation error or a pending coroutine close.
func (s *State) ConsumeMemErr() error {
	if !s.memExceeded && !s.closeSelfPending {
		return nil
	}
	return s.consumeMemErrSlow()
}

//go:noinline
func (s *State) consumeMemErrSlow() error {
	if s.closeSelfPending {
		if s.nCcalls == 0 {
			s.closeSelfPending = false
		}
		s.memExceeded = false
		return errCoroCloseSelf
	}
	if s.memExceeded {
		s.memExceeded = false
		return s.memError()
	}
	return nil
}

// CheckStack ensures the active thread's stack has at least n extra slots above top
// (matching PUC-Rio lauxlib.c:luaL_checkstack / lapi.c:lua_checkstack), growing the
// stack if needed and returning "stack overflow (<msg>)" (or "stack overflow" if msg == "")
// on overflow or memory exhaustion.
func (s *State) CheckStack(n int64, msg string) error {
	th := s.cur()
	if th == nil || n < 0 || n > math.MaxInt32 || !s.checkGrowStack(th, int(n), nil) {
		return stackOverflowErr(msg)
	}
	return nil
}

// ensureStackWithRoots grows th.stack to hold need slots while rooting extra and args
// across any emergency GC triggered when s.memLimit > 0. Zero overhead when stack fits.
func (s *State) ensureStackWithRoots(th *Thread, need int, extra Value, args []Value) error {
	return th.ensureStackWithRoots(s, need, extra, args)
}

// ensureFrameCapWithRoots grows th.frames to hold need entries while rooting extra and args
// across any emergency GC triggered when s.memLimit > 0. Zero overhead when frames fit.
func (s *State) ensureFrameCapWithRoots(th *Thread, need int, extra Value, args []Value) error {
	return th.ensureFrameCapWithRoots(s, need, extra, args)
}

// SetCompiler registers a source-to-bytecode compiler for load()/loadfile()/dofile()/require().
func (s *State) SetCompiler(fn CompileFunc) {
	s.compilerFn = fn
	s.customCompiler = true
}

// SetOutput redirects print() output (useful for differential testing and benchmarks).
func (s *State) SetOutput(w io.Writer) { s.out = w }

// SetErrOutput redirects warn() output.
func (s *State) SetErrOutput(w io.Writer) { s.errOut = w }

// SetWarnings enables or disables Lua warning emission (equivalent to warn("@on") / lua -W).
func (s *State) SetWarnings(on bool) { s.warnOn = on }

// EmitWarning emits a Lua warning if warnings are currently enabled (matching lua_warning).
func (s *State) EmitWarning(msg string) { s.emitWarning(msg) }

// ToStringValue converts v to an owned Go string honoring __tostring / __name metamethods
// (matching PUC-Rio luaL_tolstring without consulting global _G.tostring). Returned strings
// are cloned copies independent of Lua GC, external string release, or State.Close.
func (s *State) ToStringValue(v Value) (string, error) {
	b := s.enterHostBoundary()
	str, err := s.toStringValue(v)
	if err != nil {
		return "", b.fail(s, err)
	}
	b.restore()
	return str, nil
}

// SetInterruptFlag attaches the CLI SIGINT flag to interpreter and JIT execution.
func (s *State) SetInterruptFlag(flag *atomic.Bool) { s.intrFlag = flag }

// InChildExec reports whether this State is currently waiting on an os.execute child process.
func (s *State) InChildExec() bool { return s.childExecDepth.Load() > 0 }

// canFastAsyncInterrupt reports whether the active native execution path (JIT or Plan 9 asm)
// has periodic poll safepoints that can service intrFlag without falling back
// to the per-instruction runHooked loop.
func (s *State) canFastAsyncInterrupt() bool {
	return (s.jit != nil && s.jit.enabled) || asmDispatchEnabled
}

// needsHookedRun reports whether execution must use runHooked instead of runFast.
func (s *State) needsHookedRun(th *Thread) bool {
	if th.hookMask != 0 && !th.inHook && !th.suppressHook {
		return true
	}
	return s.intrFlag != nil && !s.canFastAsyncInterrupt()
}

// checkAsyncInterrupt records the current PC before raising SIGINT so tracebacks report the interrupted line.
//
//go:noinline
func (s *State) checkAsyncInterrupt(th *Thread, ev *frameEnv, pc, entryDepth int) (reload bool, err error) {
	if s.closeSelfPending {
		return false, errCoroCloseSelf
	}
	if s.intrFlag != nil && s.intrFlag.Load() {
		s.intrFlag.Store(false)
		th.framesSlice(s.arena)[ev.ci].pc = pc
		lerr := &LuaError{Val: StringValue(s.intern.fixedErrorString("interrupted!"))}
		if s.handleError(th, entryDepth, lerr) {
			return true, nil
		}
		return false, lerr
	}
	return false, nil
}

func isAnyType[T any]() bool {
	_, ok := any((*T)(nil)).(*any)
	return ok
}

// internalUserdataData returns the VM-owned Go payload of an internal userdata
// (such as *luaFile or *gmatchState), rejecting host-created userdata.
func (s *State) internalUserdataData[T any](u *Userdata) (T, bool) {
	var zero T
	if s.IsClosed() || u == nil || !u.isInternal() || u.dataRef == arena.NullGoHandle || s.goRefs == nil {
		return zero, false
	}
	return s.goRefs.GetAs[T](u.dataRef)
}

// UserdataData returns the Go host payload stored on userdata u via State.goRefs
// if u is a valid host userdata and its payload is assignable to T. When T is any,
// a valid host userdata whose Go payload is nil returns (nil, true), distinguishing
// nil payload from a nil userdata, VM-internal userdata, or closed State.
func (s *State) UserdataData[T any](u *Userdata) (T, bool) {
	var zero T
	if s.IsClosed() || u == nil || u.isInternal() || s.goRefs == nil {
		return zero, false
	}
	if u.dataRef == arena.NullGoHandle {
		return zero, isAnyType[T]()
	}
	return s.goRefs.GetAs[T](u.dataRef)
}

// SetUserdataData updates the Go host payload stored on host userdata u via State.goRefs.
// Returns an error if s is closed, u is a VM-internal userdata, or growing GoRefs exceeds limits.
func (s *State) SetUserdataData(u *Userdata, data any) error {
	if s.IsClosed() || s.goRefs == nil {
		return ErrStateClosed
	}
	if u == nil {
		return nil
	}
	if u.isInternal() {
		return fmt.Errorf("moelua: cannot modify internal userdata payload")
	}
	if data == nil {
		if u.dataRef != arena.NullGoHandle {
			s.goRefs.Free(u.dataRef)
			u.dataRef = arena.NullGoHandle
		}
		return nil
	}
	if u.dataRef != arena.NullGoHandle {
		if s.goRefs.Set(u.dataRef, data) {
			return nil
		}
	}
	h, err := s.allocGoRefWithRoot(data, UserdataValue(u))
	if err != nil {
		return err
	}
	u.dataRef = h
	return nil
}

// UserdataMeta returns the metatable Table of userdata u, or nil.
func (s *State) UserdataMeta(u *Userdata) *Table {
	if u == nil || u.metaRef == arena.NullRef {
		return nil
	}
	return arena.AsSmall[Table](s.arena, u.metaRef)
}

// UserdataUValue returns the 0-based user value at idx on userdata u and true,
// or (NilValue(), false) if s is closed, u is nil, or idx is out of range.
func (s *State) UserdataUValue(u *Userdata, idx int) (Value, bool) {
	if s.IsClosed() || u == nil || idx < 0 || idx >= int(u.nUValues) {
		return NilValue(), false
	}
	return u.uvalsSlice(s.arena)[idx], true
}

// SetUserdataUValue sets 0-based user value idx on userdata u with Lua 5.5.1's
// backward GC write barrier (lapi.c:1014-1015 luaC_barrierback), returning false
// if s is closed, u is nil, or idx is out of range.
func (s *State) SetUserdataUValue(u *Userdata, idx int, v Value) bool {
	if s.IsClosed() || u == nil || idx < 0 || idx >= int(u.nUValues) {
		return false
	}
	u.uvalsSlice(s.arena)[idx] = v
	if v.IsGCObject() && u.hdr.IsBlack() && s.collector.IsWhite(v.Ref()) {
		s.collector.BarrierBack(u.self)
	}
	return true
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
	ref, err := s.reallocArenaWithRootSlice(u.gcRefsRef, 0, len(refs)*int(unsafe.Sizeof(Value{})), false, UserdataValue(u), NilValue(), NilValue(), refs)
	if err != nil {
		return err
	}
	s.installUserdataGCRefs(u, ref, refs)
	return nil
}

func (s *State) setUserdataGCRefsInTx(tx *arena.ReserveTx, u *Userdata, refs []Value) error {
	if u == nil || len(refs) == 0 {
		return s.SetUserdataGCRefs(u, refs)
	}
	ref, err := s.arena.AllocInTx(tx, len(refs)*int(unsafe.Sizeof(Value{})), false)
	if err != nil {
		return s.memError()
	}
	if u.gcRefsRef != arena.NullRef {
		s.arena.Free(u.gcRefsRef)
	}
	s.installUserdataGCRefs(u, ref, refs)
	return nil
}

func (s *State) installUserdataGCRefs(u *Userdata, ref arena.ObjRef, refs []Value) {
	copy(arena.SliceFast[Value](s.arena, ref, 0, len(refs)), refs)
	u.gcRefsRef = ref
	u.nGCRefs = uint32(len(refs))
	for _, v := range refs {
		// An incremental sweep barrier can turn the parent white.
		if !u.hdr.IsBlack() {
			break
		}
		if v.IsGCObject() {
			s.collector.Barrier(&u.hdr.GCHeader, v.Ref())
		}
	}
}

// vmMetadataBytes returns the exact Go-side VM container metadata currently held by s
// outside Arena.MetadataBytes() and GoRefs.MetadataBytes().
func (s *State) vmMetadataBytes() int64 {
	return s.natives.metaBytes() +
		s.protoTableMetaBytes() +
		s.openFilesMetaBytes() +
		s.protMetaBytes() +
		s.jitMetaBytes()
}

// allocStaticNative registers a State-owned stdlib descriptor and returns its Value.
func (s *State) allocStaticNative(nf *NativeFunc) Value {
	plan := s.natives.planRegister(nf)
	if plan.exists {
		return staticNativeValue(plan.existingIdx)
	}
	if s.memLimit > 0 && plan.delta > 0 {
		if err := s.commitMetadataWithRoots(plan.delta, NilValue(), NilValue(), nil); err != nil {
			s.memExceeded = true
			return NilValue()
		}
		return staticNativeValue(s.natives.commitRegister(nf, plan))
	}
	idx := s.natives.commitRegister(nf, plan)
	if plan.delta != 0 {
		s.mem.AdjustMetadata(plan.delta)
	}
	return staticNativeValue(idx)
}

func (s *State) rollbackNatives(cp nativeRegistryCheckpoint) {
	if delta := s.natives.rollback(cp); delta != 0 {
		s.mem.AdjustMetadata(delta)
	}
}

func (s *State) currentNativeVal() Value {
	th := s.cur()
	if th == nil || th.nframe <= 0 {
		return NilValue()
	}
	frames := th.framesSlice(s.arena)
	cf := &frames[th.nframe-1]
	if cf.kind != frameNative || cf.isHooked {
		return NilValue()
	}
	return cf.nativeFn
}

func (s *State) currentHostArenaNative() *ArenaNative {
	if s.IsClosed() {
		return nil
	}
	fn := s.currentNativeVal()
	if !fn.IsDynNative() {
		return nil
	}
	an := s.asArenaNative(fn)
	if an.isInternal() {
		return nil
	}
	return an
}

// CurrentUpvalue returns the 0-based Lua upvalue at idx of the currently executing host
// Go callback and true, or (NilValue(), false) if s is closed, no host callback is active
// (including inside hooks or non-native frames), or idx is outside [0, nUpvals).
func (s *State) CurrentUpvalue(idx int) (Value, bool) {
	an := s.currentHostArenaNative()
	if an == nil {
		return NilValue(), false
	}
	return an.getUpval(s.arena, idx)
}

// SetCurrentUpvalue stores val in the 0-based Lua upvalue slot idx of the currently
// executing host Go callback with Lua 5.5.1's forward GC write barrier (lapi.c:261
// luaC_barrier), returning false if s is closed, no host callback is active, or idx is
// outside [0, nUpvals).
func (s *State) SetCurrentUpvalue(idx int, val Value) bool {
	an := s.currentHostArenaNative()
	if an == nil {
		return false
	}
	return an.setUpval(s, idx, val)
}

func (s *State) allocArenaNativeWithUpvals(nf *NativeFunc, upvals []Value) (Value, error) {
	if len(upvals) > MaxNativeUpvals {
		return NilValue(), fmt.Errorf("too many upvalues: %d (max %d)", len(upvals), MaxNativeUpvals)
	}
	var sizesBuf [2]int
	sizes := sizesBuf[:1]
	sizes[0] = int(unsafe.Sizeof(ArenaNative{}))
	if len(upvals) > 0 {
		sizes = append(sizes, len(upvals)*int(unsafe.Sizeof(Value{})))
	}
	for attempt := 0; ; attempt++ {
		tx, err := s.beginReplaceTx(sizes, nil, 0, 0, 1, NilValue(), NilValue(), NilValue(), upvals)
		if err != nil {
			return NilValue(), err
		}
		v, err := s.allocArenaNativeWithUpvalsInTx(&tx, nf, upvals)
		if err == nil {
			tx.Release(&s.mem)
			return v, nil
		}
		if s.retryMemResourceTx(attempt, &tx, NilValue(), NilValue(), NilValue(), upvals) {
			continue
		}
		return NilValue(), err
	}
}

func (s *State) allocArenaNativeWithUpvalsInTx(tx *arena.ReserveTx, nf *NativeFunc, upvals []Value) (Value, error) {
	// Allocate upvalues slice and unlinked zeroed ArenaNative header BEFORE touching
	// GoRefs so a header-page denial cannot leave grown GoRefs metadata behind, and link
	// onto allgc only after every allocation succeeds.
	var uref arena.ObjRef
	if len(upvals) > 0 {
		var uerr error
		uref, uerr = s.arena.AllocInTx(tx, len(upvals)*int(unsafe.Sizeof(Value{})), false)
		if uerr != nil {
			return NilValue(), s.memError()
		}
	}
	const natSize = int(unsafe.Sizeof(ArenaNative{}))
	ref, err := s.arena.AllocInTx(tx, natSize, true)
	if err != nil {
		if uref != arena.NullRef {
			s.arena.Free(uref)
		}
		return NilValue(), s.memError()
	}
	h, herr := s.goRefs.AllocInTx(tx, nf)
	if herr != nil {
		s.arena.Free(ref)
		if uref != arena.NullRef {
			s.arena.Free(uref)
		}
		return NilValue(), s.memError()
	}
	s.collector.LinkNewGCObject(ref, natSize, gcKindNative)
	an := arena.AsSmall[ArenaNative](s.arena, ref)
	an.goRef = h
	if nf.Collectable || len(upvals) > 0 {
		an.hdr.Flags |= natFlagCollectable
	}
	if nf.internal {
		an.hdr.Flags |= natFlagInternal
	}
	if len(upvals) > 0 {
		copy(arena.SliceFast[Value](s.arena, uref, 0, len(upvals)), upvals)
		an.upvalsRef = uref
		an.nUpvals = uint16(len(upvals))
	}
	s.armGCCheck()
	return Value{bits: uint64(ref), tag: tagNative}, nil
}

// materializeLuaError caches a cloned Go string message on an uncaught *LuaError when it
// escapes to the Go host so err.Error() and FormatError(err) remain valid across subsequent
// Lua GC cycles or State.Close().
func (s *State) materializeLuaError(err error) error {
	if err == nil {
		return nil
	}
	if le, ok := err.(*LuaError); ok {
		if le.kind == ErrorMemory {
			if fixed := s.intern.fixedErrorString("not enough memory"); fixed != nil && le.Val != StringValue(fixed) {
				return s.memError()
			}
		}
		if !le.hasMsg {
			le.msg = s.FormatValue(le.Val)
			le.hasMsg = true
		}
	}
	return err
}

// FormatError formats an error (calling __tostring on non-string error objects per lua.c:msghandler).
func (s *State) FormatError(err error) string {
	if err == nil {
		return ""
	}
	if le, ok := err.(*LuaError); ok {
		if le.kind == ErrorMemory {
			return "not enough memory"
		}
		v := le.Val
		if v.IsString() {
			if le.hasMsg {
				return le.msg
			}
			return strings.Clone(s.strVal(v))
		}
		if v.IsNumber() {
			return s.FormatValue(v)
		}
		if tm := s.getTMByObj(v, TMToString); !tm.IsNil() {
			th := s.cur()
			res, terr := s.callOnThreadMode(th, tm, []Value{v}, threadCallHost)
			if terr == nil && len(res) > 0 && res[0].IsString() {
				return strings.Clone(s.strVal(res[0]))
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
	key, err := s.InternKey("_PRELOAD")
	if err != nil {
		s.memExceeded = true
		return nil
	}
	if v := reg.RawGetStr(s, key); v.IsTable() {
		return s.asTable(v)
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(StringValue(key)); err != nil {
		s.memExceeded = true
		return nil
	}
	t, err := s.NewTable(0, 4)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	if err := s.PinTemp(TableValue(t)); err != nil {
		s.memExceeded = true
		return nil
	}
	reg.RawSetStr(s, key, TableValue(t))
	if s.memExceeded {
		return nil
	}
	return t
}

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
		if err := s.rawSetStrVal(env, name, v); err != nil {
			s.memExceeded = true
		}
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

const (
	boundProtoStructBytes    = int64(unsafe.Sizeof(boundProto{}))
	boundProtoPtrBytes       = int64(unsafe.Sizeof((*boundProto)(nil)))
	protoFreeIDBytes         = int64(unsafe.Sizeof(uint32(0)))
	bytecodeProtoStructBytes = int64(unsafe.Sizeof(bytecode.Proto{}))
	protoSharedStrBytes      = int64(unsafe.Sizeof(protoSharedStr{}))
	protoSharedListBytes     = int64(unsafe.Sizeof(protoSharedList{}))
	protoSharedStrPtrBytes   = int64(unsafe.Sizeof((*protoSharedStr)(nil)))
	singleSharedListBytes    = int64(unsafe.Sizeof(singleSharedList{}))
	initProtoCap             = 8
)

func arenaSlotSize(size int) int64 {
	_, sz := arena.SizeClassFor(size)
	return int64(sz)
}

func nextPow2Cap(n int) int {
	if n <= 1 {
		return 1
	}
	return 1 << bits.Len(uint(n-1))
}

func (s *State) protoTableMetaBytes() int64 {
	return int64(cap(s.protos))*boundProtoPtrBytes + int64(cap(s.freeProtoIDs))*protoFreeIDBytes
}

func (s *State) protoTableGrowPlan(addCount int) (targetCap int, delta int64) {
	if addCount <= 0 {
		return 0, 0
	}
	extra := addCount - len(s.freeProtoIDs)
	if extra <= 0 {
		return 0, 0
	}
	curLen := len(s.protos)
	needLen := curLen + extra
	if curLen == 0 {
		needLen = 1 + extra
	}
	if needLen <= cap(s.protos) && cap(s.freeProtoIDs) >= needLen-1 {
		return 0, 0
	}
	targetCap = cap(s.protos)
	if targetCap == 0 {
		targetCap = initProtoCap
	}
	for targetCap < needLen {
		targetCap *= 2
	}
	newMeta := int64(targetCap)*boundProtoPtrBytes + int64(targetCap-1)*protoFreeIDBytes
	return targetCap, newMeta - s.protoTableMetaBytes()
}

func (s *State) ensureProtoSlotsInTx(tx *arena.ReserveTx, addCount int) error {
	targetCap, delta := s.protoTableGrowPlan(addCount)
	if targetCap == 0 {
		return nil
	}
	if err := s.commitMetadataInTx(tx, delta); err != nil {
		return err
	}
	nextProtos := make([]*boundProto, len(s.protos), targetCap)
	if len(s.protos) == 0 {
		nextProtos = nextProtos[:1] // reserve slot 0 sentinel
	} else {
		copy(nextProtos, s.protos)
	}
	nextFree := make([]uint32, len(s.freeProtoIDs), targetCap-1)
	copy(nextFree, s.freeProtoIDs)
	s.protos = nextProtos
	s.freeProtoIDs = nextFree
	s.protoShrinkArmed = false
	return nil
}

// shrinkProtoTable reclaims high-water proto table capacity after two consecutive
// low-usage GC cycles (matching GoRefs.ShrinkSlow / Arena.ShrinkIndex hysteresis)
// so steady periodic load/GC loops avoid teardown/rebuild churn while idle or burst-end
// States return full high-water capacity.
func (s *State) shrinkProtoTable() {
	if len(s.protos) == 0 {
		return
	}
	high := len(s.protos) - 1
	for high > 0 && s.protos[high] == nil {
		high--
	}
	if high == 0 {
		// Trim active slice length back to the slot-0 sentinel immediately so subsequent
		// loads reuse sequential low indices without touching freeProtoIDs.
		s.protos = s.protos[:1]
		s.freeProtoIDs = s.freeProtoIDs[:0]
		if !s.protoShrinkArmed {
			s.protoShrinkArmed = true
			return
		}
		oldMeta := s.protoTableMetaBytes()
		s.protos = nil
		s.freeProtoIDs = nil
		s.protoShrinkArmed = false
		if oldMeta != 0 {
			s.mem.AdjustMetadata(-oldMeta)
		}
		if s.jit != nil {
			s.jit.shrinkTo(s, 0)
		}
		return
	}
	newLen := high + 1
	if cap(s.protos) < 32 || newLen > cap(s.protos)>>2 {
		s.protoShrinkArmed = false
		return
	}
	if !s.protoShrinkArmed {
		s.protoShrinkArmed = true
		return
	}
	targetCap := max(nextPow2Cap(newLen), 16)
	newMeta := int64(targetCap)*boundProtoPtrBytes + int64(targetCap-1)*protoFreeIDBytes
	if s.memLimit > 0 && !s.mem.CanFit(newMeta) {
		return
	}
	oldMeta := s.protoTableMetaBytes()
	nextProtos := make([]*boundProto, newLen, targetCap)
	copy(nextProtos, s.protos[:newLen])
	kept := s.freeProtoIDs[:0]
	for _, id := range s.freeProtoIDs {
		if int(id) < newLen {
			kept = append(kept, id)
		}
	}
	nextFree := make([]uint32, len(kept), targetCap-1)
	copy(nextFree, kept)
	s.protos = nextProtos
	s.freeProtoIDs = nextFree
	s.protoShrinkArmed = false
	if delta := newMeta - oldMeta; delta != 0 {
		s.mem.AdjustMetadata(delta)
	}
	if s.jit != nil {
		s.jit.shrinkTo(s, targetCap)
	}
}

func (s *State) allocProtoSlot(bp *boundProto) uint32 {
	if n := len(s.freeProtoIDs); n > 0 {
		idx := s.freeProtoIDs[n-1]
		s.freeProtoIDs = s.freeProtoIDs[:n-1]
		s.protos[idx] = bp
		if s.protoShrinkArmed && int(idx)+1 > cap(s.protos)>>2 {
			s.protoShrinkArmed = false
		}
		return idx
	}
	s.protos = append(s.protos, bp)
	if s.protoShrinkArmed && len(s.protos) > cap(s.protos)>>2 {
		s.protoShrinkArmed = false
	}
	return uint32(len(s.protos) - 1)
}

type protoStrKey struct {
	ptr *byte
	n   int
}

func protoStrKeyOf(s string) protoStrKey {
	return protoStrKey{ptr: unsafe.StringData(s), n: len(s)}
}

func visitProtoStrings(p *bytecode.Proto, fn func(string)) {
	if p.Source != "" {
		fn(p.Source)
	}
	for _, c := range p.Consts {
		if c.Kind == bytecode.ConstString && c.Str != "" {
			fn(c.Str)
		}
	}
	for _, uv := range p.Upvalues {
		if uv.Name != "" {
			fn(uv.Name)
		}
	}
	for _, lv := range p.LocVars {
		if lv.Name != "" {
			fn(lv.Name)
		}
	}
}

// protoFixedGoBytes returns the non-string Go-side retained storage of one *bytecode.Proto.
func protoFixedGoBytes(p *bytecode.Proto) int64 {
	if p == nil {
		return 0
	}
	return bytecodeProtoStructBytes +
		int64(cap(p.Code))*int64(unsafe.Sizeof(bytecode.Instruction(0))) +
		int64(cap(p.Consts))*int64(unsafe.Sizeof(bytecode.Constant{})) +
		int64(cap(p.Upvalues))*int64(unsafe.Sizeof(bytecode.UpvalDesc{})) +
		int64(cap(p.Protos))*int64(unsafe.Sizeof((*bytecode.Proto)(nil))) +
		int64(cap(p.LineInfo)) +
		int64(cap(p.AbsLineInfo))*int64(unsafe.Sizeof(bytecode.AbsLineInfo{})) +
		int64(cap(p.LocVars))*int64(unsafe.Sizeof(bytecode.LocVar{})) +
		int64(cap(p.ICSlot))*int64(unsafe.Sizeof(int32(0)))
}

var staticOneBytePtrs = func() [256]*byte {
	var ptrs [256]*byte
	for i := range 256 {
		s := string([]byte{byte(i)})
		ptrs[i] = unsafe.StringData(s)
	}
	return ptrs
}()

// isStaticOneByteStr reports whether str is backed by Go runtime's process-wide static
// 1-byte string table (retaining zero Go heap storage).
func isStaticOneByteStr(str string) bool {
	return len(str) == 1 && unsafe.StringData(str) == staticOneBytePtrs[str[0]]
}

// singleProtoUniqueStrBytes sums distinct Go string backing payloads referenced within one
// standalone proto, avoiding heap allocation for typical small protos (<= 16 unique strings).
func singleProtoUniqueStrBytes(p *bytecode.Proto) int64 {
	n, _ := singleProtoUniqueStrBytesBudgeted(nil, p, -1, 0)
	return n
}

func singleProtoUniqueStrBytesBudgeted(s *State, p *bytecode.Proto, budgetCap, baseNeed int64) (int64, bool) {
	const keyMapEntryBytes = int64(unsafe.Sizeof(protoStrKey{})) + 1
	var inline [16]protoStrKey
	nInline := 0
	var extra map[protoStrKey]struct{}
	var mapSlots int
	var temp tempMemTracker
	limited := s != nil && s.memLimit > 0
	if limited {
		defer temp.release(s)
	}
	var total int64
	addStr := func(str string) bool {
		if str == "" || isStaticOneByteStr(str) {
			return true
		}
		k := protoStrKeyOf(str)
		if extra == nil {
			for i := range nInline {
				if inline[i] == k {
					return true
				}
			}
			nextTotal := safeAddInt64(total, int64(len(str)))
			if budgetCap >= 0 && safeAddInt64(baseNeed, nextTotal) > budgetCap {
				return false
			}
			if nInline < len(inline) {
				inline[nInline] = k
				nInline++
				total = nextTotal
				return true
			}
			mapSlots = 64
			if limited && !temp.setNoGC(s, int64(mapSlots)*keyMapEntryBytes) {
				return false
			}
			extra = make(map[protoStrKey]struct{}, 64)
			for i := range nInline {
				extra[inline[i]] = struct{}{}
			}
			extra[k] = struct{}{}
			total = nextTotal
			return true
		}
		if _, dup := extra[k]; dup {
			return true
		}
		nextTotal := safeAddInt64(total, int64(len(str)))
		if budgetCap >= 0 && safeAddInt64(baseNeed, nextTotal) > budgetCap {
			return false
		}
		if limited && len(extra) >= mapSlots-mapSlots/8 {
			mapSlots *= 2
			if !temp.setNoGC(s, int64(mapSlots)*keyMapEntryBytes) {
				return false
			}
		}
		extra[k] = struct{}{}
		total = nextTotal
		return true
	}
	if !addStr(p.Source) {
		return 0, false
	}
	for _, c := range p.Consts {
		if c.Kind == bytecode.ConstString && !addStr(c.Str) {
			return 0, false
		}
	}
	for _, uv := range p.Upvalues {
		if !addStr(uv.Name) {
			return 0, false
		}
	}
	for _, lv := range p.LocVars {
		if !addStr(lv.Name) {
			return 0, false
		}
	}
	return total, true
}

type ownedProtoDesc struct {
	goBytes    int64
	sharedStrs *protoSharedList
}

type ownedProtoPlan struct {
	inline       [8]ownedProtoDesc
	overflow     []ownedProtoDesc // non-nil only when numProtos > len(inline)
	totalExtra   int64
	nextIdx      int
	numProtos    int
	longStrCount int
}

func (p *ownedProtoPlan) setDesc(idx int, d ownedProtoDesc) {
	if p.overflow != nil {
		p.overflow[idx] = d
	} else {
		p.inline[idx] = d
	}
}

func (p *ownedProtoPlan) nextDesc() ownedProtoDesc {
	idx := p.nextIdx
	p.nextIdx++
	if p.overflow != nil {
		return p.overflow[idx]
	}
	return p.inline[idx]
}

type protoStrUseEntry struct {
	protoIdx  int32 // pass1: first proto DFS index (>= 0); pass2: -(pIdx + 1) deduplication mark (< 0)
	sharedIdx int32 // -1 if private to one proto; >= 0 index into shared list
}

type protoStrUse struct {
	key   protoStrKey
	entry protoStrUseEntry
}

// buildOwnedProtoPlan deduplicates Go string backing arrays across a multi-proto State-owned
// tree by actual backing identity (unsafe.StringData + len) using a flat DFS-order plan:
//   - small trees (<= 8 protos, <= 16 distinct heap strings) use stack storage with zero Go map allocs;
//   - common trees with one shared string (e.g. inherited Source) share one singleSharedList alloc;
//   - larger trees spill to a single Go map budgeted in State.mem.Temporary (no pass-2 local map)
//     and abort early when budgetCap is exceeded.
func buildOwnedProtoPlan(plan *ownedProtoPlan, s *State, root *bytecode.Proto, budgetCap, baseNeedWithoutGo int64) bool {
	const ownedMapEntryBytes = int64(unsafe.Sizeof(protoStrKey{})) + int64(unsafe.Sizeof(protoStrUseEntry{})) + 1
	*plan = ownedProtoPlan{}
	var inline [16]protoStrUse
	nInline := 0
	var seen map[protoStrKey]protoStrUseEntry
	var mapSlots int
	var temp tempMemTracker
	limited := s != nil && s.memLimit > 0
	if limited {
		defer temp.release(s)
	}
	sharedCount := 0
	firstSharedLen := 0
	var sharedLens []int
	var fixedGo, uniqueStrBytes, sharedHdrBytes int64
	aborted := false

	checkBudget := func() bool {
		if budgetCap >= 0 && safeAddInt64(baseNeedWithoutGo, safeAddInt64(fixedGo, safeAddInt64(uniqueStrBytes, sharedHdrBytes))) > budgetCap {
			aborted = true
			return false
		}
		return true
	}
	markShared := func(slen int) int32 {
		idx := int32(sharedCount)
		sharedCount++
		if idx == 0 {
			firstSharedLen = slen
		} else {
			if sharedLens == nil {
				sharedLens = make([]int, 0, 8)
				sharedLens = append(sharedLens, firstSharedLen)
			}
			sharedLens = append(sharedLens, slen)
		}
		if budgetCap >= 0 {
			sharedHdrBytes = safeAddInt64(sharedHdrBytes, protoSharedStrBytes)
			checkBudget()
		}
		return idx
	}
	recordPass1 := func(pIdx int32, str string) {
		if str == "" || aborted || isStaticOneByteStr(str) {
			return
		}
		k := protoStrKeyOf(str)
		if seen == nil {
			for i := range nInline {
				if inline[i].key == k {
					if inline[i].entry.protoIdx != pIdx && inline[i].entry.sharedIdx < 0 {
						inline[i].entry.sharedIdx = markShared(len(str))
					}
					return
				}
			}
			if budgetCap >= 0 {
				uniqueStrBytes = safeAddInt64(uniqueStrBytes, int64(len(str)))
				if !checkBudget() {
					return
				}
			}
			if nInline < len(inline) {
				inline[nInline] = protoStrUse{
					key:   k,
					entry: protoStrUseEntry{protoIdx: pIdx, sharedIdx: -1},
				}
				nInline++
				return
			}
			mapSlots = 32
			if limited && !temp.setNoGC(s, int64(mapSlots)*ownedMapEntryBytes) {
				aborted = true
				return
			}
			seen = make(map[protoStrKey]protoStrUseEntry, 32)
			for i := range nInline {
				seen[inline[i].key] = inline[i].entry
			}
			seen[k] = protoStrUseEntry{protoIdx: pIdx, sharedIdx: -1}
			return
		}
		e, ok := seen[k]
		if !ok {
			if budgetCap >= 0 {
				uniqueStrBytes = safeAddInt64(uniqueStrBytes, int64(len(str)))
				if !checkBudget() {
					return
				}
			}
			if limited && len(seen) >= mapSlots-mapSlots/8 {
				mapSlots *= 2
				if !temp.setNoGC(s, int64(mapSlots)*ownedMapEntryBytes) {
					aborted = true
					return
				}
			}
			seen[k] = protoStrUseEntry{protoIdx: pIdx, sharedIdx: -1}
			return
		}
		if e.protoIdx != pIdx && e.sharedIdx < 0 {
			e.sharedIdx = markShared(len(str))
			seen[k] = e
		}
	}

	var pass1 func(cur *bytecode.Proto)
	pass1 = func(cur *bytecode.Proto) {
		if aborted {
			return
		}
		pIdx := int32(plan.numProtos)
		plan.numProtos++
		if budgetCap >= 0 {
			fixedGo = safeAddInt64(fixedGo, boundProtoStructBytes+protoFixedGoBytes(cur))
			if !checkBudget() {
				return
			}
		}
		recordPass1(pIdx, cur.Source)
		for _, c := range cur.Consts {
			if c.Kind == bytecode.ConstString {
				if len(c.Str) > maxShortStringLen {
					plan.longStrCount++
				}
				recordPass1(pIdx, c.Str)
				if aborted {
					return
				}
			}
		}
		for _, uv := range cur.Upvalues {
			recordPass1(pIdx, uv.Name)
			if aborted {
				return
			}
		}
		for _, lv := range cur.LocVars {
			recordPass1(pIdx, lv.Name)
			if aborted {
				return
			}
		}
		for _, sub := range cur.Protos {
			pass1(sub)
			if aborted {
				return
			}
		}
	}
	pass1(root)
	if aborted {
		return false
	}

	if plan.numProtos > len(plan.inline) {
		plan.overflow = make([]ownedProtoDesc, plan.numProtos)
	}

	var s1 *singleSharedList
	var shared []*protoSharedStr
	if sharedCount == 1 {
		s1 = &singleSharedList{
			sh: protoSharedStr{bytes: singleSharedListBytes + int64(firstSharedLen)},
		}
		s1.items[0] = &s1.sh
		s1.list.items = s1.items[:]
		plan.totalExtra = s1.sh.bytes
	} else if sharedCount >= 2 {
		shared = make([]*protoSharedStr, sharedCount)
		for i, slen := range sharedLens {
			sh := &protoSharedStr{bytes: protoSharedStrBytes + int64(slen)}
			shared[i] = sh
			plan.totalExtra += sh.bytes
		}
	}

	nextPIdx := int32(0)
	var pass2 func(cur *bytecode.Proto)
	pass2 = func(cur *bytecode.Proto) {
		pIdx := nextPIdx
		nextPIdx++
		mark := -(pIdx + 1)
		var privStrBytes int64
		hasSingleShared := false
		var sharedBuf [8]*protoSharedStr
		sharedItems := sharedBuf[:0]
		recordPass2 := func(str string) {
			if str == "" || isStaticOneByteStr(str) {
				return
			}
			k := protoStrKeyOf(str)
			var sharedIdx int32 = -1
			if seen == nil {
				for i := range nInline {
					if inline[i].key == k {
						if inline[i].entry.protoIdx == mark {
							return
						}
						inline[i].entry.protoIdx = mark
						sharedIdx = inline[i].entry.sharedIdx
						break
					}
				}
			} else {
				e := seen[k]
				if e.protoIdx == mark {
					return
				}
				e.protoIdx = mark
				seen[k] = e
				sharedIdx = e.sharedIdx
			}
			if sharedIdx >= 0 {
				if s1 != nil {
					hasSingleShared = true
				} else {
					sharedItems = append(sharedItems, shared[sharedIdx])
				}
			} else {
				privStrBytes += int64(len(str))
			}
		}
		recordPass2(cur.Source)
		for _, c := range cur.Consts {
			if c.Kind == bytecode.ConstString {
				recordPass2(c.Str)
			}
		}
		for _, uv := range cur.Upvalues {
			recordPass2(uv.Name)
		}
		for _, lv := range cur.LocVars {
			recordPass2(lv.Name)
		}
		var sharedList *protoSharedList
		var sharedMeta int64
		if hasSingleShared {
			sharedList = &s1.list
		} else if len(sharedItems) > 0 {
			items := make([]*protoSharedStr, len(sharedItems))
			copy(items, sharedItems)
			sharedList = &protoSharedList{items: items}
			sharedMeta = protoSharedListBytes + int64(len(items))*protoSharedStrPtrBytes
		}
		goBytes := boundProtoStructBytes + protoFixedGoBytes(cur) + privStrBytes + sharedMeta
		plan.totalExtra += goBytes
		plan.setDesc(int(pIdx), ownedProtoDesc{
			goBytes:    goBytes,
			sharedStrs: sharedList,
		})
		for _, sub := range cur.Protos {
			pass2(sub)
		}
	}
	pass2(root)
	return true
}

func (s *State) bindProtoWithCache(p *bytecode.Proto, owned bool, ownedPlan *ownedProtoPlan, longStrs map[string]*LuaString, tx *arena.ReserveTx) (*ArenaProto, *boundProto, error) {
	var (
		goBytes    int64
		sharedStrs *protoSharedList
	)
	switch {
	case !owned:
		goBytes = boundProtoStructBytes
	case ownedPlan != nil:
		desc := ownedPlan.nextDesc()
		goBytes = desc.goBytes
		sharedStrs = desc.sharedStrs
	default:
		goBytes = boundProtoStructBytes + protoFixedGoBytes(p) + singleProtoUniqueStrBytes(p)
	}

	ref, err := s.collector.AllocInTx(tx, int(unsafe.Sizeof(ArenaProto{})), gcKindProto)
	if err != nil {
		return nil, nil, s.memError()
	}
	ap := arena.AsSmall[ArenaProto](s.arena, ref)
	ap.self = ref

	var consts []Value
	if len(p.Consts) > 0 {
		cref, cerr := s.arena.AllocInTx(tx, len(p.Consts)*int(unsafe.Sizeof(Value{})), false)
		if cerr != nil {
			return nil, nil, s.memError()
		}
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
						str2, err := s.intern.internInTx(tx, c.Str)
						if err != nil {
							return nil, nil, err
						}
						ls = str2
						longStrs[c.Str] = ls
					}
				} else {
					str3, err := s.intern.internInTx(tx, c.Str)
					if err != nil {
						return nil, nil, err
					}
					ls = str3
				}
				consts[i] = StringValue(ls)
			}
		}
	}

	var ics []ICEntry
	if OptimizeEnabled && p.ICCount > 0 {
		icref, icerr := s.arena.AllocInTx(tx, int(p.ICCount)*int(unsafe.Sizeof(ICEntry{})), true)
		if icerr != nil {
			return nil, nil, s.memError()
		}
		ap.icRef = icref
		ap.nIC = uint32(p.ICCount)
		ics = arena.SliceFast[ICEntry](s.arena, icref, 0, int(p.ICCount))
	}

	var subs []arena.ObjRef
	if len(p.Protos) > 0 {
		sref, serr := s.arena.AllocInTx(tx, len(p.Protos)*int(unsafe.Sizeof(arena.ObjRef(0))), true)
		if serr != nil {
			return nil, nil, s.memError()
		}
		ap.subRef = sref
		ap.nSub = uint32(len(p.Protos))
		subs = arena.SliceFast[arena.ObjRef](s.arena, sref, 0, len(p.Protos))
		for i, sub := range p.Protos {
			subAP, _, berr := s.bindProtoWithCache(sub, owned, ownedPlan, longStrs, tx)
			if berr != nil {
				return nil, nil, berr
			}
			subs[i] = subAP.self
		}
	}

	delta := goBytes
	if sharedStrs != nil {
		for _, sh := range sharedStrs.items {
			if sh.refs == 0 {
				delta += sh.bytes
			}
		}
	}
	if err := s.addExtraMemInTx(tx, delta, true); err != nil {
		return nil, nil, err
	}
	if sharedStrs != nil {
		for _, sh := range sharedStrs.items {
			sh.refs++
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
		numParams:  p.NumParams,
		maxStack:   p.MaxStackSize,
		isVararg:   p.IsVararg(),
		sharedStrs: sharedStrs,
	}
	idx := s.allocProtoSlot(bp)
	bp.protoIdx = idx
	ap.protoIdx = idx
	return ap, bp, nil
}

func countProtoTree(p *bytecode.Proto) (numProtos, longStrCount int) {
	if p == nil {
		return 0, 0
	}
	numProtos = 1
	for _, c := range p.Consts {
		if c.Kind == bytecode.ConstString && len(c.Str) > maxShortStringLen {
			longStrCount++
		}
	}
	for _, sub := range p.Protos {
		sp, sl := countProtoTree(sub)
		numProtos += sp
		longStrCount += sl
	}
	return numProtos, longStrCount
}

// loadFixedLowerBound computes a zero-allocation monotonic lower bound for loading p
// (all protos, fixed const/IC/sub Arena slots, root closure/upvalues, and fixed Go storage)
// so hopeless requests fail before building preflight maps or slices.
func loadFixedLowerBound(p *bytecode.Proto, withIC, owned bool) (minFixed, fixedGo int64, numProtos int) {
	if p == nil {
		return 0, 0, 0
	}
	arenaProtoSlot := arenaSlotSize(int(unsafe.Sizeof(ArenaProto{})))
	var walk func(cur *bytecode.Proto)
	walk = func(cur *bytecode.Proto) {
		numProtos++
		goPart := boundProtoStructBytes
		if owned {
			goPart += protoFixedGoBytes(cur)
		}
		fixedGo += goPart
		minFixed += arenaProtoSlot + goPart
		if len(cur.Consts) > 0 {
			minFixed += arenaSlotSize(len(cur.Consts) * int(unsafe.Sizeof(Value{})))
		}
		if withIC && cur.ICCount > 0 {
			minFixed += arenaSlotSize(int(cur.ICCount) * int(unsafe.Sizeof(ICEntry{})))
		}
		if len(cur.Protos) > 0 {
			minFixed += arenaSlotSize(len(cur.Protos) * int(unsafe.Sizeof(arena.ObjRef(0))))
			for _, sub := range cur.Protos {
				walk(sub)
			}
		}
	}
	walk(p)
	minFixed += arenaSlotSize(int(unsafe.Sizeof(Closure{})))
	if len(p.Upvalues) > 0 {
		minFixed += arenaSlotSize(len(p.Upvalues)*int(unsafe.Sizeof(arena.ObjRef(0)))) +
			int64(len(p.Upvalues))*arenaSlotSize(int(unsafe.Sizeof(Upvalue{})))
	}
	return minFixed, fixedGo, numProtos
}

type loadPlan struct {
	sizes          []int
	strSizes       []int
	extraBytes     int64
	protoMetaDelta int64
	newShortCount  int
	numProtos      int
	longStrCount   int
}

func (s *State) loadPreflightPlan(p *bytecode.Proto, withIC, owned bool, ownedPlan *ownedProtoPlan, budgetCap int64) (loadPlan, bool) {
	if p == nil {
		return loadPlan{}, true
	}
	minFixed, fixedGo, numProtos := loadFixedLowerBound(p, withIC, owned)
	_, protoMetaDelta := s.protoTableGrowPlan(numProtos)
	extraBytes := fixedGo
	if owned && ownedPlan != nil {
		extraBytes = ownedPlan.totalExtra
	}
	minNeed := safeAddInt64(safeAddInt64(minFixed-fixedGo, extraBytes), protoMetaDelta)
	if budgetCap >= 0 && minNeed > budgetCap {
		return loadPlan{}, false
	}

	plan := loadPlan{
		extraBytes:     extraBytes,
		protoMetaDelta: protoMetaDelta,
		numProtos:      numProtos,
	}
	const strMapEntryBytes = int64(unsafe.Sizeof("")) + 1
	var inlineSeen [32]string
	nInlineSeen := 0
	var seen map[string]struct{}
	var mapSlots int
	var temp tempMemTracker
	limited := s.memLimit > 0
	if limited {
		defer temp.release(s)
	}
	aborted := false
	var walk func(cur *bytecode.Proto)
	walk = func(cur *bytecode.Proto) {
		if aborted {
			return
		}
		plan.sizes = append(plan.sizes, int(unsafe.Sizeof(ArenaProto{})))
		if len(cur.Consts) > 0 {
			plan.sizes = append(plan.sizes, len(cur.Consts)*int(unsafe.Sizeof(Value{})))
		}
		for _, c := range cur.Consts {
			if c.Kind != bytecode.ConstString {
				continue
			}
			if len(c.Str) <= maxShortStringLen {
				if _, ok := s.intern.lookupExistingShort(c.Str); ok {
					continue
				}
			}
			if seen == nil {
				dup := false
				for i := range nInlineSeen {
					if inlineSeen[i] == c.Str {
						dup = true
						break
					}
				}
				if dup {
					continue
				}
			} else if _, ok := seen[c.Str]; ok {
				continue
			}
			strBytes := int64(luaStringHeaderSize + len(c.Str))
			addMin := arenaSlotSize(int(strBytes))
			if len(c.Str) > maxShortStringLen {
				addMin = safeAddInt64(addMin, goMapEntryMetaBytes)
			}
			minNeed = safeAddInt64(minNeed, addMin)
			if budgetCap >= 0 && minNeed > budgetCap {
				aborted = true
				return
			}
			if seen == nil {
				if nInlineSeen < len(inlineSeen) {
					inlineSeen[nInlineSeen] = c.Str
					nInlineSeen++
				} else {
					mapSlots = 64
					if limited && !temp.setNoGC(s, int64(mapSlots)*strMapEntryBytes) {
						aborted = true
						return
					}
					seen = make(map[string]struct{}, 64)
					for i := range nInlineSeen {
						seen[inlineSeen[i]] = struct{}{}
					}
					seen[c.Str] = struct{}{}
				}
			} else {
				if limited && len(seen) >= mapSlots-mapSlots/8 {
					mapSlots *= 2
					if !temp.setNoGC(s, int64(mapSlots)*strMapEntryBytes) {
						aborted = true
						return
					}
				}
				seen[c.Str] = struct{}{}
			}
			if len(c.Str) <= maxShortStringLen {
				plan.newShortCount++
			} else {
				plan.longStrCount++
			}
			if s.intern.isBootstrapping() {
				plan.strSizes = append(plan.strSizes, int(strBytes))
			} else {
				plan.sizes = append(plan.sizes, int(strBytes))
			}
		}
		if withIC && cur.ICCount > 0 {
			plan.sizes = append(plan.sizes, int(cur.ICCount)*int(unsafe.Sizeof(ICEntry{})))
		}
		if len(cur.Protos) > 0 {
			plan.sizes = append(plan.sizes, len(cur.Protos)*int(unsafe.Sizeof(arena.ObjRef(0))))
			for _, sub := range cur.Protos {
				walk(sub)
				if aborted {
					return
				}
			}
		}
	}
	walk(p)
	if aborted {
		return loadPlan{}, false
	}
	plan.sizes = append(plan.sizes, int(unsafe.Sizeof(Closure{})))
	if len(p.Upvalues) > 0 {
		plan.sizes = append(plan.sizes, len(p.Upvalues)*int(unsafe.Sizeof(arena.ObjRef(0))))
		for range len(p.Upvalues) {
			plan.sizes = append(plan.sizes, int(unsafe.Sizeof(Upvalue{})))
		}
	}
	if plan.newShortCount > 0 && s.intern.bucketsRef == arena.NullRef {
		initBytes := minStrBuckets * int(unsafe.Sizeof(arena.ObjRef(0)))
		if budgetCap >= 0 && safeAddInt64(minNeed, arenaSlotSize(initBytes)) > budgetCap {
			return loadPlan{}, false
		}
		if s.intern.isBootstrapping() {
			plan.strSizes = append(plan.strSizes, initBytes)
		} else {
			plan.sizes = append(plan.sizes, initBytes)
		}
	}
	return plan, true
}

func (s *State) allocClosedUpvalInTx(tx *arena.ReserveTx, val Value) (*Upvalue, error) {
	ref, err := s.collector.AllocInTx(tx, int(unsafe.Sizeof(Upvalue{})), gcKindUpvalue)
	if err != nil {
		return nil, s.memError()
	}
	uv := arena.AsSmall[Upvalue](s.arena, ref)
	uv.self = ref
	uv.closed = val
	return uv, nil
}

func (s *State) allocClosure(ap *ArenaProto, bp *boundProto, nUpvals int) (*Closure, error) {
	if s.allocCanFail() {
		return s.allocClosureLimited(ap, bp, nUpvals)
	}
	return s.allocClosureInTx(nil, ap, bp, nUpvals)
}

//go:noinline
func (s *State) allocClosureLimited(ap *ArenaProto, bp *boundProto, nUpvals int) (*Closure, error) {
	var sizesBuf [2]int
	sizes := sizesBuf[:1]
	sizes[0] = int(unsafe.Sizeof(Closure{}))
	if nUpvals > 0 {
		sizes = append(sizes, nUpvals*int(unsafe.Sizeof(arena.ObjRef(0))))
	}
	for attempt := 0; ; attempt++ {
		tx, err := s.beginReplaceTxWithRoots(sizes, nil, 0, 0, NilValue(), NilValue(), NilValue())
		if err != nil {
			return nil, err
		}
		cl, err := s.allocClosureInTx(&tx, ap, bp, nUpvals)
		if err == nil {
			tx.Release(&s.mem)
			return cl, nil
		}
		if s.retryMemResourceTxRef(attempt, &tx, ap.self) {
			continue
		}
		return nil, err
	}
}

func (s *State) allocClosureInTx(tx *arena.ReserveTx, ap *ArenaProto, bp *boundProto, nUpvals int) (*Closure, error) {
	ref, err := s.collector.AllocInTx(tx, int(unsafe.Sizeof(Closure{})), gcKindClosure)
	if err != nil {
		return nil, s.memError()
	}
	cl := arena.AsSmall[Closure](s.arena, ref)
	cl.self = ref
	cl.protoRef = ap.self
	cl.protoIdx = bp.protoIdx
	if nUpvals > 0 {
		uref, uerr := s.arena.AllocInTx(tx, nUpvals*int(unsafe.Sizeof(arena.ObjRef(0))), true)
		if uerr != nil {
			return nil, s.memError()
		}
		cl.upvalsRef = uref
		cl.nUpvals = uint16(nUpvals)
	}
	return cl, nil
}

type loadTxResult struct {
	tx             arena.ReserveTx
	hasOwnedPlan   bool
	pregrowBuckets int
	numProtos      int
	longStrCount   int
	needPostGrow   bool
}

//go:noinline
func (s *State) beginLoadTx(p *bytecode.Proto, owned bool, env Value, hasEnv bool, ownedPlan *ownedProtoPlan) (loadTxResult, error) {
	availNow := func() int64 {
		used := s.mem.Stats().Budget()
		if used >= s.memLimit {
			return 0
		}
		return s.memLimit - used
	}
	minFixed, fixedGo, numProtos := loadFixedLowerBound(p, OptimizeEnabled, owned)
	if minFixed > s.memLimit {
		return loadTxResult{}, s.memError()
	}
	hasOwnedPlan := false
	batchNeed := func(plan *loadPlan) (live, need int64, ok bool) {
		aLive, aMeta, aok := s.arena.AllocBatchCost(plan.sizes...)
		if !aok {
			return 0, 0, false
		}
		live = aLive
		meta := aMeta
		if len(plan.strSizes) > 0 {
			sLive, sMeta, sok := s.intern.bootArena.AllocBatchCost(plan.strSizes...)
			if !sok {
				return 0, 0, false
			}
			live = safeAddInt64(live, sLive)
			meta = safeAddInt64(meta, sMeta)
		}
		totalExtra := safeAddInt64(plan.extraBytes, plan.protoMetaDelta)
		return live, safeAddInt64(safeAddInt64(live, meta), totalExtra), true
	}
	tryPlan := func() (plan loadPlan, baseLive, baseNeed, longStrTemp int64, fits bool) {
		avail := availNow()
		_, protoMetaDelta := s.protoTableGrowPlan(numProtos)
		if safeAddInt64(minFixed, protoMetaDelta) > avail {
			return loadPlan{}, 0, 0, 0, false
		}
		var optOwned *ownedProtoPlan
		if hasOwnedPlan {
			optOwned = ownedPlan
		}
		var ok bool
		plan, ok = s.loadPreflightPlan(p, OptimizeEnabled, owned, optOwned, avail)
		if !ok {
			return loadPlan{}, 0, 0, 0, false
		}
		longStrTemp = int64(plan.longStrCount) * goMapEntryMetaBytes
		baseLive, baseNeed, ok = batchNeed(&plan)
		if !ok || !s.mem.CanFit(safeAddInt64(baseNeed, longStrTemp)) {
			return loadPlan{}, 0, 0, 0, false
		}
		if owned && !hasOwnedPlan && p != nil {
			if len(p.Protos) == 0 {
				strBytes, sok := singleProtoUniqueStrBytesBudgeted(s, p, avail, safeAddInt64(baseNeed, longStrTemp))
				if !sok {
					return loadPlan{}, 0, 0, 0, false
				}
				goBytes := safeAddInt64(fixedGo, strBytes)
				*ownedPlan = ownedProtoPlan{
					totalExtra: goBytes,
					numProtos:  1,
				}
				ownedPlan.inline[0] = ownedProtoDesc{goBytes: goBytes}
				hasOwnedPlan = true
			} else {
				if !buildOwnedProtoPlan(ownedPlan, s, p, avail, safeAddInt64(baseNeed-fixedGo, longStrTemp)) {
					return loadPlan{}, 0, 0, 0, false
				}
				hasOwnedPlan = true
			}
			plan.extraBytes = ownedPlan.totalExtra
			baseNeed = safeAddInt64(baseNeed-fixedGo, ownedPlan.totalExtra)
			if !s.mem.CanFit(safeAddInt64(baseNeed, longStrTemp)) {
				return loadPlan{}, 0, 0, 0, false
			}
		}
		return plan, baseLive, baseNeed, longStrTemp, true
	}
	plan, baseLive, baseNeed, longStrTemp, fits := tryPlan()
	gcTried := false
	if !fits {
		availBefore := availNow()
		shortBefore := s.intern.nuse
		var ran bool
		if hasEnv && env.IsGCObject() {
			ran = s.tryEmergencyGCWithRoots(env, NilValue(), NilValue(), nil)
		} else {
			ran = s.mem.TryEmergencyGC()
		}
		gcTried = ran
		if !ran || (availNow() <= availBefore && s.intern.nuse >= shortBefore) {
			return loadTxResult{}, s.memError()
		}
		// Re-plan after emergency GC so dead weak short strings and freed proto slots
		// reclaimed during collection are reflected accurately in the post-GC reservation.
		plan, baseLive, baseNeed, longStrTemp, fits = tryPlan()
		if !fits {
			return loadTxResult{}, s.memError()
		}
	}
	// If headroom permits, reserve the target short-string bucket table upfront inside the
	// same ReserveTx (in bootArena during bootstrap or State.arena otherwise) so large
	// limited Loads avoid O(N^2) probe chains while preserving byte-exact limit monotonicity.
	needPostGrow := false
	if plan.newShortCount > 0 {
		curBuckets := len(s.intern.buckets)
		baseBuckets := max(curBuckets, minStrBuckets)
		finalNuse := int64(s.intern.nuse) + int64(plan.newShortCount)
		wantBuckets := baseBuckets
		for int64(wantBuckets) < finalNuse && wantBuckets <= maxStrBuckets/2 {
			wantBuckets *= 2
		}
		if wantBuckets > baseBuckets {
			elemSize := int(unsafe.Sizeof(arena.ObjRef(0)))
			bucketSizes := &plan.sizes
			if s.intern.isBootstrapping() {
				bucketSizes = &plan.strSizes
			}
			var slotIdx int
			if curBuckets == 0 {
				slotIdx = len(*bucketSizes) - 1
			} else {
				slotIdx = len(*bucketSizes)
				*bucketSizes = append(*bucketSizes, 0)
			}
			for target := wantBuckets; target > baseBuckets; target /= 2 {
				targetBytes := target * elemSize
				var minNeed int64
				if curBuckets == 0 {
					minNeed = safeAddInt64(safeAddInt64(baseLive, safeAddInt64(plan.extraBytes, plan.protoMetaDelta)), int64(targetBytes-minStrBuckets*elemSize))
				} else {
					minNeed = safeAddInt64(baseNeed, int64(targetBytes))
				}
				if !s.mem.CanFit(safeAddInt64(minNeed, longStrTemp)) {
					continue
				}
				(*bucketSizes)[slotIdx] = targetBytes
				if _, tryNeed, tok := batchNeed(&plan); tok && s.mem.CanFit(safeAddInt64(tryNeed, longStrTemp)) {
					if rtx, rok := s.mem.BeginReserveNoGC(tryNeed, 0); rok {
						if gcTried {
							rtx.MarkGCTried()
						}
						return loadTxResult{
							tx:             rtx,
							hasOwnedPlan:   hasOwnedPlan,
							pregrowBuckets: target,
							numProtos:      plan.numProtos,
							longStrCount:   plan.longStrCount,
							needPostGrow:   finalNuse > int64(target),
						}, nil
					}
				}
			}
		}
		needPostGrow = finalNuse > int64(baseBuckets)
	}
	rtx, rok := s.mem.BeginReserveNoGC(baseNeed, 0)
	if !rok {
		return loadTxResult{}, s.memError()
	}
	if gcTried {
		rtx.MarkGCTried()
	}
	return loadTxResult{
		tx:           rtx,
		hasOwnedPlan: hasOwnedPlan,
		numProtos:    plan.numProtos,
		longStrCount: plan.longStrCount,
		needPostGrow: needPostGrow,
	}, nil
}

// Load instantiates a host-borrowed immutable verified *bytecode.Proto as a top-level
// Closure with _ENV as upvalue 0 without double-counting the caller-owned *bytecode.Proto.
func (s *State) Load(p *bytecode.Proto) (*Closure, error) {
	return s.loadProto(p, false, NilValue(), false)
}

// LoadOwned instantiates a State-owned *bytecode.Proto (compiled or undumped for this State)
// as a top-level Closure with _ENV as upvalue 0, charging its Go-side bytecode storage to s
// until the ArenaProto is collected.
func (s *State) LoadOwned(p *bytecode.Proto) (*Closure, error) {
	return s.loadProto(p, true, NilValue(), false)
}

func (s *State) loadProto(p *bytecode.Proto, owned bool, env Value, hasEnv bool) (*Closure, error) {
	for attempt := 0; ; attempt++ {
		cl, gcTried, err := s.loadProtoOnce(p, owned, env, hasEnv)
		if err == nil {
			return cl, nil
		}
		if attempt == 0 && s.hasMemResource && !gcTried {
			var ran bool
			if hasEnv && env.IsGCObject() {
				ran = s.tryEmergencyGCWithRoots(env, NilValue(), NilValue(), nil)
			} else {
				ran = s.mem.TryEmergencyGC()
			}
			if ran {
				continue
			}
		}
		return nil, err
	}
}

func (s *State) loadProtoOnce(p *bytecode.Proto, owned bool, env Value, hasEnv bool) (*Closure, bool, error) {
	var (
		res       loadTxResult
		ownedPlan ownedProtoPlan
		txPtr     *arena.ReserveTx
		temp      tempMemTracker
	)
	if s.memLimit > 0 {
		var err error
		res, err = s.beginLoadTx(p, owned, env, hasEnv, &ownedPlan)
		if err != nil {
			return nil, true, err
		}
		txPtr = &res.tx
		defer res.tx.Release(&s.mem)
		if res.longStrCount > 0 {
			temp.addUnchecked(s, int64(res.longStrCount)*goMapEntryMetaBytes)
			defer temp.release(s)
		}
	} else {
		if s.hasMemResource {
			res.tx, _ = s.mem.BeginReserveNoGC(0, 0)
			txPtr = &res.tx
			defer res.tx.Release(&s.mem)
		}
		if len(p.Protos) == 0 {
			res.numProtos = 1
			for _, c := range p.Consts {
				if c.Kind == bytecode.ConstString && len(c.Str) > maxShortStringLen {
					res.longStrCount++
				}
			}
		} else if owned {
			buildOwnedProtoPlan(&ownedPlan, nil, p, -1, 0)
			res.hasOwnedPlan = true
			res.numProtos = ownedPlan.numProtos
			res.longStrCount = ownedPlan.longStrCount
		} else {
			res.numProtos, res.longStrCount = countProtoTree(p)
		}
		if res.longStrCount > 0 {
			temp.addUnchecked(s, int64(res.longStrCount)*goMapEntryMetaBytes)
			defer temp.release(s)
		}
	}
	gcTried := txPtr != nil && txPtr.GCTried()
	if len(s.freeProtoIDs) < res.numProtos && (len(s.protos) == 0 || len(s.protos)+res.numProtos-len(s.freeProtoIDs) > cap(s.protos)) {
		if err := s.ensureProtoSlotsInTx(txPtr, res.numProtos); err != nil {
			return nil, gcTried, err
		}
	}
	var oldBucketsRef arena.ObjRef
	if res.pregrowBuckets > 0 {
		var ok bool
		oldBucketsRef, ok = s.intern.pregrowBucketsInTx(txPtr, res.pregrowBuckets)
		if !ok {
			return nil, gcTried, s.memError()
		}
		if oldBucketsRef != arena.NullRef {
			defer func() {
				if oldBucketsRef != arena.NullRef {
					s.intern.arena.Free(oldBucketsRef)
				}
			}()
		}
	}
	var longStrs map[string]*LuaString
	if res.longStrCount > 0 {
		longStrs = make(map[string]*LuaString, res.longStrCount)
	}
	var ownedPlanPtr *ownedProtoPlan
	if res.hasOwnedPlan {
		ownedPlanPtr = &ownedPlan
	}
	ap, bp, err := s.bindProtoWithCache(p, owned, ownedPlanPtr, longStrs, txPtr)
	if err != nil {
		return nil, gcTried, s.memError()
	}
	cl, err := s.allocClosureInTx(txPtr, ap, bp, len(p.Upvalues))
	if err != nil {
		return nil, gcTried, s.memError()
	}
	if cl.nUpvals > 0 {
		ups := cl.upvalsSlice(s.arena)
		u0Val := s.globalEnvValue()
		if hasEnv {
			u0Val = env
		}
		u0, uerr := s.allocClosedUpvalInTx(txPtr, u0Val)
		if uerr != nil {
			return nil, gcTried, s.memError()
		}
		ups[0] = u0.self
		for i := 1; i < len(ups); i++ {
			ui, uerr := s.allocClosedUpvalInTx(txPtr, NilValue())
			if uerr != nil {
				return nil, gcTried, s.memError()
			}
			ups[i] = ui.self
		}
	}
	if oldBucketsRef != arena.NullRef {
		s.intern.arena.Free(oldBucketsRef)
		oldBucketsRef = arena.NullRef
	}
	if txPtr != nil {
		res.tx.Release(&s.mem)
	}
	temp.release(s)
	if res.needPostGrow {
		s.intern.growBucketsIfNeeded()
	}
	s.armGCCheck()
	return cl, gcTried, nil
}

// UndumpAndLoad decodes, verifies, and loads a Lua 5.5.1 binary chunk.
func (s *State) UndumpAndLoad(chunk []byte) (*Closure, error) {
	p, err := s.undumpBytes(chunk)
	if err != nil {
		return nil, err
	}
	return s.LoadOwned(p)
}

// Unprotected exposes metamethod-invoking host operations that propagate Lua errors
// directly to an enclosing CallProtected boundary without prematurely closing <close>
// variables (matching PUC-Rio lua_getglobal, lua_setglobal, lua_len, luaL_tolstring, and
// luaL_callmeta inside a protected C entry such as lua.c:pmain or msghandler). Callers must
// return any non-nil error directly to the enclosing protected call without continuing Lua execution.
type Unprotected struct {
	s *State
}

// Unprotected returns an unprotected operations view for callbacks running inside
// CallProtected that propagate errors directly to the enclosing protected boundary.
func (s *State) Unprotected() Unprotected { return Unprotected{s: s} }

// GetGlobalMM retrieves a global honoring `__index` without closing pending `<close>` on error.
func (u Unprotected) GetGlobalMM(name string) (Value, error) { return u.s.getGlobalMM(name) }

// SetGlobalMM assigns a global honoring `__newindex` without closing pending `<close>` on error.
func (u Unprotected) SetGlobalMM(name string, val Value) error { return u.s.setGlobalMM(name, val) }

// TableLen evaluates `#v` honoring `__len` without closing pending `<close>` on error.
func (u Unprotected) TableLen(v Value) (int64, error) { return u.s.tableLen(v) }

// ToStringValue formats v into an owned Go string honoring __tostring/__name without closing pending `<close>` on error.
func (u Unprotected) ToStringValue(v Value) (string, error) { return u.s.toStringValue(v) }

// CallToStringMeta invokes v's `__tostring` metamethod via a single-result unprotected call
// (matching lauxlib.c:luaL_callmeta(L, obj, "__tostring")); ok reports whether the metafield existed.
func (u Unprotected) CallToStringMeta(v Value) (Value, bool, error) {
	res, _, ok, err := u.s.callToStringMetaSlot(v, -1)
	return res, ok, err
}

type hostBoundary struct {
	th           *Thread
	savedNCcalls int
	closeLevel   int
	entryDepth   int
	savedErrFunc uint32
	savedInHook  bool
}

// enterHostBoundary opens a protected Go/host boundary (matching lapi.c:1087-1097,
// ldo.c:1083-1099 luaD_pcall(..., ef=0)): isolates any enclosing Lua xpcall errfunc
// so errors handled by the Go host do not prematurely invoke an outer Lua handler.
func (s *State) enterHostBoundary() hostBoundary {
	th := s.cur()
	b := hostBoundary{
		th:           th,
		savedNCcalls: s.nCcalls,
		closeLevel:   s.luaFrameTop(th),
		entryDepth:   th.nframe,
		savedErrFunc: th.errFuncSlot,
		savedInHook:  th.inHook,
	}
	th.errFuncSlot = 0
	return b
}

func (b hostBoundary) restore() {
	b.th.errFuncSlot = b.savedErrFunc
}

func (b hostBoundary) fail(s *State, err error) error {
	err = s.finishHostBoundaryErr(b.th, b.savedNCcalls, b.closeLevel, b.entryDepth, b.savedInHook, err)
	if !s.IsClosed() {
		b.restore()
	}
	return err
}

// finishHostBoundaryErr materializes an error while failing frames are still active,
// unwinds frames back to entryDepth, closes pending <close> variables and open upvalues
// above closeLevel, and restores stack top at a protected Go/host API boundary
// (GetGlobalMM, SetGlobalMM, TableLen, ToStringValue, and Call/Call1).
//
//go:noinline
func (s *State) finishHostBoundaryErr(th *Thread, savedNCcalls, closeLevel, entryDepth int, savedInHook bool, err error) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	if err == nil || errors.Is(err, errYieldSentinel) || errors.Is(err, errCoroCloseSelf) {
		return err
	}
	// Materialize and root the error value BEFORE unwinding frames so VM errors retain
	// their failing file:line prefix (ldebug.c:luaG_addinfo).
	p := s.prepareCloseError(th, err)
	if s.closeSelfPending {
		return errCoroCloseSelf
	}

	// Unwind frames back to entryDepth before closing (ldo.c:1092).
	s.unwindFramesTo(th, entryDepth)
	// Restore s.nCcalls and allowhook before closing <close> vars (ldo.c:168, 1093-1094).
	s.nCcalls = savedNCcalls
	th.inHook = savedInHook
	if th.hasTBCAtOrAbove(closeLevel) {
		closeRes := th.closeAllSync(s, closeLevel, p.status, p.ev)
		if s.IsClosed() {
			return ErrStateClosed
		}
		if s.closeSelfPending {
			// The reset owns remaining TBC slots above closeLevel.
			return errCoroCloseSelf
		}
		p.applyCloseResult(closeRes)
	} else if th.openUpval != arena.NullRef {
		th.closeUpvals(s, closeLevel)
	}
	s.unwindFramesTo(th, entryDepth)
	th.clearCallTop(s, closeLevel, entryDepth)
	if entryDepth == 0 && !th.inErrHandler {
		th.shrinkStack(s)
	}
	// Preserve unreplaced Go host errors (so wrapped Go error chains survive Call/Call1
	// and nested calls intact) and always cache human-readable text on LuaError returning to Go.
	return s.finalizeCloseError(&p, err, false)
}

type protCallMode uint8

const (
	protCallMulti protCallMode = iota
	protCallStaged
	protCallSingle
)

type threadCallMode uint8

const (
	threadCallInternal threadCallMode = iota
	threadCallHost
	threadCallHostStaged
)

// Call invokes a Lua closure or native function on the current Thread and returns its results.
func (s *State) Call(fn Value, args ...Value) ([]Value, error) {
	th := s.cur()
	if th == nil {
		return nil, ErrStateClosed
	}
	base := th.top
	if th.nframe > 0 {
		base = s.luaFrameTop(th)
	}
	res, staged, err := s.callOnThreadAt(th, base, fn, args, threadCallHostStaged)
	if !staged && err == nil && !s.IsClosed() && th.topScopeID != 0 && th.tbclist >= 0 && th.hasFrameCloseScopeTBC(s) {
		return s.stageFrameScopeReturn(th, -1, res, fn.IsClosure())
	}
	return res, err
}

// callUnprotected invokes fn(args...) as an internal unprotected lua_call: errors preserve
// frames, open upvalues, and <close> variables for the actual enclosing catching boundary
// (matching PUC-Rio ldo.c:161-168, 1083-1098, 1183).
func (s *State) callUnprotected(fn Value, args ...Value) ([]Value, error) {
	return s.callOnThreadMode(s.cur(), fn, args, threadCallInternal)
}

// Call1 invokes fn(args...) and returns its first result (or NilValue if none) with zero
// return-slice allocation on the hot Lua/FastFn paths.
func (s *State) Call1(fn Value, args ...Value) (Value, error) {
	return s.call1OnThreadMode(s.cur(), fn, args, true)
}

func (s *State) callProtectedMulti(fn Value, msgh Value, goMsgh protectedMsgHandler, args []Value) ([]Value, error) {
	res, _, staged, err := s.callProtected(fn, msgh, goMsgh, protCallStaged, args)
	if !staged && err == nil && !s.IsClosed() {
		if th := s.cur(); th != nil && th.hasFrameCloseScopeTBC(s) {
			return s.stageFrameScopeReturn(th, -1, res, true)
		}
	}
	return res, err
}

// CallProtected invokes fn(args...) in protected mode with optional Lua function message
// handler msgh (pass NilValue for no handler), analogous to PUC-Rio lua_pcall(L, nargs, LUA_MULTRET, ef).
func (s *State) CallProtected(fn Value, msgh Value, args ...Value) ([]Value, error) {
	return s.callProtectedMulti(fn, msgh, nil, args)
}

// CallProtected1 invokes fn(args...) in protected mode with optional Lua function message
// handler msgh and returns its first result with zero return-slice allocation (analogous to
// PUC-Rio lua_pcall(L, nargs, 1, ef)).
func (s *State) CallProtected1(fn Value, msgh Value, args ...Value) (Value, error) {
	_, first, _, err := s.callProtected(fn, msgh, nil, protCallSingle, args)
	return first, err
}

// CallProtectedWithHandler invokes fn(args...) in protected mode with an optional Go
// MessageHandler (pass nil for no handler). The Go handler runs on a real native frame
// with the failing call stack live and allocates zero Arena/GoRefs slots on entry.
func (s *State) CallProtectedWithHandler(fn Value, msgh MessageHandler, args ...Value) ([]Value, error) {
	var h protectedMsgHandler
	if msgh != nil {
		h = rawMsgHandler(msgh)
	}
	return s.callProtectedMulti(fn, NilValue(), h, args)
}

// CallProtected1WithHandler invokes fn(args...) in protected mode with an optional Go
// MessageHandler and returns its first result with zero return-slice allocation.
func (s *State) CallProtected1WithHandler(fn Value, msgh MessageHandler, args ...Value) (Value, error) {
	var h protectedMsgHandler
	if msgh != nil {
		h = rawMsgHandler(msgh)
	}
	_, first, _, err := s.callProtected(fn, NilValue(), h, protCallSingle, args)
	return first, err
}

// CallProtectedWithHostHandler invokes fn(args...) in protected mode with an optional
// typed host message handler whose receiver is obtained strictly from s.Host[H]() with zero
// hot-path allocations.
func (s *State) CallProtectedWithHostHandler[H any](fn Value, msgh func(H, Value) (Value, error), args ...Value) ([]Value, error) {
	var h protectedMsgHandler
	if msgh != nil {
		h = hostMsgHandler[H](msgh)
	}
	return s.callProtectedMulti(fn, NilValue(), h, args)
}

// CallProtected1WithHostHandler invokes fn(args...) in protected mode with an optional
// typed host message handler and returns its first result with zero hot-path allocations.
func (s *State) CallProtected1WithHostHandler[H any](fn Value, msgh func(H, Value) (Value, error), args ...Value) (Value, error) {
	var h protectedMsgHandler
	if msgh != nil {
		h = hostMsgHandler[H](msgh)
	}
	_, first, _, err := s.callProtected(fn, NilValue(), h, protCallSingle, args)
	return first, err
}

// CallProtectedWithOwnerHandler invokes fn(args...) in protected mode with an optional
// typed message handler whose receiver is obtained from s.Owner() with zero hot-path
// allocations (used by root wrappers such as *moelua.State independently of SetHost).
func (s *State) CallProtectedWithOwnerHandler[H any](fn Value, msgh func(H, Value) (Value, error), args ...Value) ([]Value, error) {
	var h protectedMsgHandler
	if msgh != nil {
		h = ownerMsgHandler[H](msgh)
	}
	return s.callProtectedMulti(fn, NilValue(), h, args)
}

// CallProtected1WithOwnerHandler invokes fn(args...) in protected mode with an optional
// typed owner message handler and returns its first result with zero hot-path allocations.
func (s *State) CallProtected1WithOwnerHandler[H any](fn Value, msgh func(H, Value) (Value, error), args ...Value) (Value, error) {
	var h protectedMsgHandler
	if msgh != nil {
		h = ownerMsgHandler[H](msgh)
	}
	_, first, _, err := s.callProtected(fn, NilValue(), h, protCallSingle, args)
	return first, err
}

func (s *State) wrapProtectedErr(err error) error {
	if err == nil || errors.Is(err, errCoroCloseSelf) {
		return err
	}
	if le, ok := err.(*LuaError); ok {
		var cause error
		if !le.xpHandled {
			cause = le.cause
		}
		val := s.normalizeErrVal(le.Val)
		if le.kind == ErrorMemory {
			val = StringValue(s.intern.fixedErrorString("not enough memory"))
		}
		out := &LuaError{
			Val:         val,
			cause:       cause,
			kind:        le.Kind(),
			isCallDepth: le.isCallDepth && !le.xpHandled,
		}
		return s.materializeLuaError(out)
	}
	conv := s.convertRuntimeError(s.cur(), err, true)
	if s.closeSelfPending {
		return errCoroCloseSelf
	}
	cause := err
	if conv.status == closeErrMem {
		cause = nil
	}
	out := &LuaError{
		Val:   conv.val,
		cause: cause,
		kind:  errorKindFromCloseStatus(conv.status),
	}
	return s.materializeLuaError(out)
}

type protCallSaved struct {
	protIdx      int
	savedNCcalls int
	savedErrFunc uint32
	prevKind     ErrorKind
	prevCause    error
	prevDepth    bool
}

func (s *State) restoreCallProtected(th *Thread, saved protCallSaved) {
	if !s.IsClosed() {
		th.nny--
		th.errFuncSlot = saved.savedErrFunc
		s.nCcalls = saved.savedNCcalls
		s.protErrKind = saved.prevKind
		s.protErrCause = saved.prevCause
		s.protErrCallDepth = saved.prevDepth
		if saved.savedNCcalls == 0 {
			s.closeSelfPending = false
		}
		s.pullContBorrowFromStack(th)
	}
	if saved.protIdx >= 0 {
		s.popProtHandler(saved.protIdx)
	}
}

func (th *Thread) clearProtectedCallTop(s *State, base, savedTop, setupEnd, entryDepth int) {
	if th.nframe > entryDepth {
		s.unwindFramesTo(th, entryDepth)
	}
	stack := th.stackSlice(s.arena)
	fslice := th.framesSlice(s.arena)
	if entryDepth == 0 && th.openUpval == arena.NullRef {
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
		if th.highStack > base {
			th.highStack = base
		}
		if hf := min(th.highFrames, len(fslice)); entryDepth < hf {
			clear(fslice[entryDepth:hf])
			th.highFrames = entryDepth
		}
	}
	th.top = savedTop
}

func (s *State) callProtected(fn Value, msgh Value, goMsgh protectedMsgHandler, mode protCallMode, args []Value) ([]Value, Value, bool, error) {
	if goMsgh == nil && !msgh.IsNil() && !msgh.IsFunction() {
		return nil, NilValue(), false, fmt.Errorf("error handler must be a function (got %s)", s.objTypeName(msgh))
	}
	th := s.cur()
	if s.nCcalls == 0 {
		s.closeSelfPending = false
	} else if s.closeSelfPending {
		return nil, NilValue(), false, errCoroCloseSelf
	}
	protIdx := -1
	if goMsgh != nil {
		idx, herr := s.pushProtHandler(protHandlerSlot{
			thread:   th.self,
			pcallIdx: th.nframe,
			handler:  goMsgh,
		}, fn, args)
		if herr != nil {
			return nil, NilValue(), false, s.wrapProtectedErr(herr)
		}
		protIdx = idx
		msgh = hostMsgHandlerVal
	}
	isXP := !msgh.IsNil()
	saved := protCallSaved{
		protIdx:      protIdx,
		savedNCcalls: s.nCcalls,
		savedErrFunc: th.errFuncSlot,
		prevKind:     s.protErrKind,
		prevCause:    s.protErrCause,
		prevDepth:    s.protErrCallDepth,
	}
	savedInHook := th.inHook
	s.protErrKind = ErrorRuntime
	s.protErrCause = nil
	s.protErrCallDepth = false
	s.pushContBorrowToStack(th)
	th.nny++
	savedTop := th.top
	base := savedTop
	if th.nframe > 0 {
		base = s.luaFrameTop(th)
	}
	need := base + 2 + len(args)
	nargs := 1 + len(args)
	if need < 0 || need > th.stackLen-stackSlack {
		if err := th.ensureStackWithRoots2(s, need, fn, msgh, args); err != nil {
			if !th.inErrHandler {
				th.shrinkStack(s)
			}
			werr := s.wrapProtectedErr(err)
			s.restoreCallProtected(th, saved)
			return nil, NilValue(), false, werr
		}
	}
	stack := th.stackSlice(s.arena)
	if isXP {
		stack[base] = msgh
	} else {
		stack[base] = TrueValue()
	}
	stack[base+1] = fn
	if len(args) > 0 {
		copy(stack[base+2:base+2+len(args)], args)
	}
	th.top = need
	setupEnd := need
	th.noteStack(setupEnd)
	entryDepth := th.nframe
	if entryDepth == 0 && s.gcCheckArmed {
		s.gcCheckArmed = false
	}
	wantResults := -1
	if mode == protCallSingle {
		wantResults = 2
	}
	pushed, err := s.pushProtectedCallMode(th, base, nargs, wantResults, isXP, entryDepth, true, 0)
	if s.IsClosed() {
		s.restoreCallProtected(th, saved)
		return nil, NilValue(), false, ErrStateClosed
	}
	if err != nil {
		if errors.Is(err, errCoroCloseSelf) {
			s.restoreCallProtected(th, saved)
			return nil, NilValue(), false, err
		}
		th.inHook = savedInHook
		th.discardTBCAtOrAbove(s, base)
		th.clearProtectedCallTop(s, base, savedTop, setupEnd, entryDepth)
		if !th.inErrHandler {
			th.shrinkStack(s)
		}
		werr := s.wrapProtectedErr(err)
		s.restoreCallProtected(th, saved)
		return nil, NilValue(), false, werr
	}
	if pushed {
		runErr := s.runThread(th, entryDepth)
		if s.IsClosed() {
			s.restoreCallProtected(th, saved)
			return nil, NilValue(), false, ErrStateClosed
		}
		if uerr := th.takeUncaughtErr(s); uerr != nil {
			runErr = uerr
		}
		if runErr == nil && s.closeSelfPending {
			runErr = errCoroCloseSelf
		}
		if runErr != nil {
			if errors.Is(runErr, errCoroCloseSelf) {
				s.restoreCallProtected(th, saved)
				return nil, NilValue(), false, runErr
			}
			th.inHook = savedInHook
			th.discardTBCAtOrAbove(s, base)
			th.clearProtectedCallTop(s, base, savedTop, setupEnd, entryDepth)
			if !th.inErrHandler {
				th.shrinkStack(s)
			}
			werr := s.wrapProtectedErr(runErr)
			s.restoreCallProtected(th, saved)
			return nil, NilValue(), false, werr
		}
	}
	nres := th.top - base
	if nres <= 0 {
		th.clearProtectedCallTop(s, base, savedTop, setupEnd, entryDepth)
		s.restoreCallProtected(th, saved)
		return nil, NilValue(), false, nil
	}
	stack = th.stackSlice(s.arena)
	if stack[base].IsFalsy() {
		ev := NilValue()
		if nres > 1 {
			ev = stack[base+1]
		}
		le := s.buildProtLuaError(ev, s.protErrKind, s.protErrCause, s.protErrCallDepth)
		th.clearProtectedCallTop(s, base, savedTop, setupEnd, entryDepth)
		if !th.inErrHandler {
			th.shrinkStack(s)
		}
		s.restoreCallProtected(th, saved)
		return nil, NilValue(), false, le
	}
	if mode == protCallSingle {
		first := NilValue()
		if nres > 1 {
			first = stack[base+1]
		}
		th.clearProtectedCallTop(s, base, savedTop, setupEnd, entryDepth)
		s.restoreCallProtected(th, saved)
		return nil, first, false, nil
	}
	var (
		res    []Value
		staged bool
	)
	if nres > 1 && mode == protCallStaged && th.topScopeID != 0 && th.tbclist >= 0 &&
		int(th.topScopeFrame) == entryDepth && s.staged.scopeID == 0 &&
		base == max(int(th.topScopeBase), int(th.contProtectTop), int(th.tbclist)+1) &&
		(entryDepth == 0 || int(th.tbclist) >= th.framesSlice(s.arena)[entryDepth-1].base) {
		if th.nframe > entryDepth {
			s.unwindFramesTo(th, entryDepth)
		}
		n := nres - 1
		if n == 1 {
			v := stack[base+1]
			res = []Value{v}
			stack[base] = v
		} else {
			res = make([]Value, n)
			copy(res, stack[base+1:base+nres])
			copy(stack[base:base+n], res)
		}
		keepEnd := base + n
		fslice := th.framesSlice(s.arena)
		if end := min(max(th.highStack, th.top, setupEnd), len(stack)); keepEnd < end {
			fillNil(stack[keepEnd:end])
		}
		if entryDepth == 0 && th.openUpval == arena.NullRef {
			if hf := min(th.highFrames, len(fslice)); hf > 0 {
				clear(fslice[:hf])
			}
			th.highStack = keepEnd
			th.highFrames = 0
		} else {
			if th.highStack > keepEnd {
				th.highStack = keepEnd
			} else {
				th.noteStack(keepEnd)
			}
			if hf := min(th.highFrames, len(fslice)); entryDepth < hf {
				clear(fslice[entryDepth:hf])
				th.highFrames = entryDepth
			}
		}
		th.top = keepEnd
		s.stageInlineReturn(th, base, res)
		staged = true
	} else {
		if nres > 1 {
			res = make([]Value, nres-1)
			copy(res, stack[base+1:th.top])
		}
		th.clearProtectedCallTop(s, base, savedTop, setupEnd, entryDepth)
	}
	s.restoreCallProtected(th, saved)
	return res, NilValue(), staged, nil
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

func stackSliceIndex(st, sub []Value) (int, bool) {
	if len(sub) == 0 || len(st) == 0 {
		return 0, false
	}
	stStart := uintptr(unsafe.Pointer(unsafe.SliceData(st)))
	stEnd := stStart + uintptr(len(st))*unsafe.Sizeof(Value{})
	subStart := uintptr(unsafe.Pointer(unsafe.SliceData(sub)))
	subEnd := subStart + uintptr(len(sub))*unsafe.Sizeof(Value{})
	if subStart < stStart || subEnd > stEnd {
		return 0, false
	}
	diff := subStart - stStart
	if diff%unsafe.Sizeof(Value{}) != 0 {
		return 0, false
	}
	return int(diff / unsafe.Sizeof(Value{})), true
}

func (s *State) callOnThreadMode(th *Thread, fn Value, args []Value, mode threadCallMode) ([]Value, error) {
	res, _, err := s.callOnThreadAt(th, s.luaFrameTop(th), fn, args, mode)
	return res, err
}

type threadCallCtx struct {
	base         int
	savedTop     int
	savedNCcalls int
	entryDepth   int
	nargs        int
	mode         threadCallMode
	extraDepth   uint8
	savedInHook  bool
	onStack      bool
}

func (c threadCallCtx) closeTBC() bool {
	return c.mode != threadCallInternal
}

func (s *State) restoreCallCounters(th *Thread, savedNCcalls int, savedErrFunc uint32, closeTBC bool) {
	th.nny--
	s.nCcalls = savedNCcalls
	if savedErrFunc != 0 && closeTBC {
		th.errFuncSlot = savedErrFunc
	}
	if savedNCcalls == 0 {
		s.closeSelfPending = false
	}
}

func (s *State) restoreCallOnThread(th *Thread, savedNCcalls int, savedErrFunc uint32, closeTBC bool) {
	if s.IsClosed() {
		return
	}
	s.restoreCallCounters(th, savedNCcalls, savedErrFunc, closeTBC)
	s.pullContBorrowFromStack(th)
}

//go:noinline
func (s *State) resolveNonCallableOnThreadAt(th *Thread, fn Value, args []Value, ctx threadCallCtx) (Value, int, uint8, error) {
	nargs := len(args)
	if err := s.ensureStackWithRoots(th, ctx.base+1+nargs+8, fn, args); err != nil {
		if th.nframe == 0 && !th.inErrHandler {
			th.shrinkStack(s)
		}
		return NilValue(), 0, 0, err
	}
	st := th.stackSlice(s.arena)
	st[ctx.base] = fn
	copy(st[ctx.base+1:ctx.base+1+nargs], args)
	th.top = ctx.base + 1 + nargs
	th.noteStack(th.top)
	resolvedFn, resolvedNArgs, extraDepth, rerr := s.resolveCallChainOnStack(th, ctx.base, nargs)
	if rerr != nil {
		rerr = s.handleNativeCallError(th, rerr)
		if s.IsClosed() {
			return NilValue(), 0, 0, ErrStateClosed
		}
		if !s.closeSelfPending && !errors.Is(rerr, errCoroCloseSelf) && (ctx.closeTBC() || (ctx.savedNCcalls == 0 && th.nframe == 0)) {
			th.inHook = ctx.savedInHook
			st = th.stackSlice(s.arena)
			if end := min(th.top, len(st)); ctx.base < end {
				fillNil(st[ctx.base:end])
			}
			th.top = ctx.savedTop
			if th.nframe == 0 && !th.inErrHandler {
				th.shrinkStack(s)
			}
			if ctx.savedNCcalls == 0 {
				rerr = s.materializeLuaError(rerr)
			}
		}
		return NilValue(), 0, 0, rerr
	}
	return resolvedFn, resolvedNArgs, extraDepth, nil
}

//go:noinline
func (s *State) callNativeOnThreadAt(th *Thread, fn Value, args []Value, ctx threadCallCtx) ([]Value, error) {
	base := ctx.base
	nargs := ctx.nargs
	closeTBC := ctx.closeTBC()
	if !ctx.onStack {
		if err := s.ensureStackWithRoots(th, base+1+nargs+8, fn, args); err != nil {
			if th.nframe == 0 && !th.inErrHandler {
				th.shrinkStack(s)
			}
			return nil, err
		}
		stack := th.stackSlice(s.arena)
		stack[base] = fn
		copy(stack[base+1:base+1+nargs], args)
		th.top = base + 1 + nargs
	}
	cleanupEnd := base + 1 + nargs
	entryDepth := th.nframe
	if entryDepth == 0 && s.gcCheckArmed {
		s.gcCheckArmed = false
	}
	var (
		res []Value
		err error
	)
	nf := s.asNative(fn)
	if s.hasFlatIntrinsicKind(nf.Intrinsic) {
		pushed, perr := s.dispatchFlatIntrinsic(th, nf.Intrinsic, base, nargs, -1, entryDepth, ctx.extraDepth)
		if perr == nil && pushed {
			perr = s.runThread(th, entryDepth)
			if s.IsClosed() {
				return nil, ErrStateClosed
			}
			if uerr := th.takeUncaughtErr(s); uerr != nil {
				perr = uerr
			}
			if perr == nil && s.closeSelfPending {
				perr = errCoroCloseSelf
			}
		}
		err = perr
		if err == nil {
			if end := th.top; end > cleanupEnd {
				cleanupEnd = end
			}
			if n := th.top - base; n > 0 {
				res = make([]Value, n)
				copy(res, th.stackSlice(s.arena)[base:th.top])
			}
		}
	} else {
		res, _, err = s.callNativeFrame(th, fn, base, nargs, -1, ctx.extraDepth, -1)
	}
	if err != nil {
		if s.IsClosed() {
			return nil, ErrStateClosed
		}
		err = s.handleNativeCallError(th, err)
		if s.IsClosed() {
			return nil, ErrStateClosed
		}
		if closeTBC || (ctx.savedNCcalls == 0 && entryDepth == 0) {
			err = s.finishHostBoundaryErr(th, ctx.savedNCcalls, base, entryDepth, ctx.savedInHook, err)
		}
	}
	if err == nil {
		res = th.detachIfAliased(s.arena, res)
	}
	if ctx.savedNCcalls == 0 {
		err = s.materializeLuaError(err)
	}
	if !s.IsClosed() {
		if err != nil && (s.closeSelfPending || errors.Is(err, errCoroCloseSelf) || (!closeTBC && (ctx.savedNCcalls > 0 || entryDepth > 0))) {
			// Self-close or unprotected internal native lua_call: keep frames & stack
			// intact for thread reset or enclosing catching boundary, releasing
			// frame-owned call-depth slots before the caller restores savedNCcalls.
			s.releaseFrameCallDepthFrom(th, entryDepth)
		} else {
			s.unwindFramesTo(th, entryDepth)
			st := th.stackSlice(s.arena)
			if end := min(max(cleanupEnd, th.top), len(st)); base < end {
				fillNil(st[base:end])
			}
			th.top = ctx.savedTop
			if err != nil && th.nframe == 0 && !th.inErrHandler {
				th.shrinkStack(s)
			}
		}
	}
	return res, err
}

//go:noinline
func (s *State) prepareAndRunLuaCallSlow(th *Thread, cl *Closure, bp *boundProto, fn Value, args []Value, ctx threadCallCtx) (bool, error) {
	funcIdx := ctx.base
	argBase := funcIdx + 1
	nargs := ctx.nargs
	entryDepth := ctx.entryDepth
	if !ctx.onStack {
		if err := s.ensureStackWithRoots(th, argBase+nargs+int(bp.maxStack), fn, args); err != nil {
			if th.nframe == 0 && !th.inErrHandler {
				th.shrinkStack(s)
			}
			return false, err
		}
		stack := th.stackSlice(s.arena)
		stack[funcIdx] = fn
		copy(stack[argBase:argBase+nargs], args)
		th.top = argBase + nargs
	} else if err := th.ensureStack(s, argBase+nargs+int(bp.maxStack)); err != nil {
		st := th.stackSlice(s.arena)
		if end := min(th.top, len(st)); funcIdx < end {
			fillNil(st[funcIdx:end])
		}
		th.top = ctx.savedTop
		if th.nframe == 0 && !th.inErrHandler {
			th.shrinkStack(s)
		}
		return false, err
	}
	th.noteStack(argBase + max(nargs, int(bp.maxStack)))
	if entryDepth == 0 && s.gcCheckArmed {
		s.gcCheckArmed = false
	}
	if err := th.pushLuaFrame(s, cl, funcIdx, nargs, -1); err != nil {
		th.clearCallTop(s, funcIdx, entryDepth)
		if entryDepth == 0 && !th.inErrHandler {
			th.shrinkStack(s)
		}
		return false, err
	}
	if ctx.extraDepth != 0 {
		f := &th.framesSlice(s.arena)[entryDepth]
		f.extraArgs = ctx.extraDepth
		f.dirty = true
	}
	if herr := s.fireLuaCallHook(th, cl); herr != nil {
		herr = s.handleNativeCallError(th, herr)
		return false, s.finishCallError(th, funcIdx, entryDepth, ctx.savedNCcalls, ctx.savedInHook, herr, ctx.closeTBC())
	}
	return true, s.runThread(th, entryDepth)
}

func putDirectArgs(stack []Value, idx int, fn Value, args []Value, params, size int) {
	base := idx + 1
	stack[idx] = fn
	if len(args) > 0 {
		copy(stack[base:base+len(args)], args)
	}
	// The missing fixed parameters and the remaining registers are contiguous.
	fillNil(stack[base+min(len(args), params) : base+size])
}

func (th *Thread) enterDirectFrame(nf *callFrame, ref arena.ObjRef, idx, results, depth int, s *State) {
	if nf.dirty {
		*nf = callFrame{}
	}
	nf.kind = frameLua
	nf.clRef = ref
	nf.base = idx + 1
	nf.funcIdx = idx
	nf.pc = 0
	nf.nresults = results
	nf.oldPC = -1
	th.nframe = depth + 1
	th.noteFrame(depth + 1)
	if depth == 0 && s.gcCheckArmed {
		s.gcCheckArmed = false
	}
}

func (s *State) callOnThreadAt(th *Thread, base int, fn Value, args []Value, mode threadCallMode) ([]Value, bool, error) {
	closeTBC := mode != threadCallInternal
	stageReturn := mode == threadCallHostStaged
	if s.nCcalls == 0 {
		s.closeSelfPending = false
	}
	if s.closeSelfPending {
		return nil, false, errCoroCloseSelf
	}
	// Match lapi.c:1087-1097 / ldo.c:1083-1099 (luaD_pcall with ef=0): protected Go/host
	// calls isolate any enclosing Lua xpcall handler so Go can inspect, swallow, or wrap
	// the returned error without triggering the outer handler twice.
	savedErrFunc := th.errFuncSlot
	savedInHook := th.inHook
	if savedErrFunc != 0 && closeTBC {
		th.errFuncSlot = 0
	}
	s.pushContBorrowToStack(th)
	savedNCcalls := s.nCcalls
	s.nCcalls++
	th.nny++
	if s.nCcalls >= maxCCalls {
		if err := s.checkCallDepth(); err != nil {
			if savedNCcalls == 0 {
				err = s.materializeLuaError(err)
			}
			s.restoreCallOnThread(th, savedNCcalls, savedErrFunc, closeTBC)
			return nil, false, err
		}
	}

	savedTop := th.top
	nargs := len(args)
	onStack := false
	var extraDepth uint8
	if !fn.IsClosure() {
		ctx := threadCallCtx{
			base:         base,
			savedTop:     savedTop,
			savedNCcalls: savedNCcalls,
			nargs:        nargs,
			mode:         mode,
			savedInHook:  savedInHook,
		}
		if !fn.IsNative() {
			var rerr error
			fn, ctx.nargs, ctx.extraDepth, rerr = s.resolveNonCallableOnThreadAt(th, fn, args, ctx)
			if rerr != nil {
				s.restoreCallOnThread(th, savedNCcalls, savedErrFunc, closeTBC)
				return nil, false, rerr
			}
			ctx.onStack = true
			nargs = ctx.nargs
			extraDepth = ctx.extraDepth
			onStack = true
		}
		if fn.IsNative() {
			res, err := s.callNativeOnThreadAt(th, fn, args, ctx)
			s.restoreCallOnThread(th, savedNCcalls, savedErrFunc, closeTBC)
			return res, false, err
		}
	}

	cl := s.asClosure(fn)
	bp := s.boundProtoOf(cl)
	funcIdx := base
	argBase := funcIdx + 1
	entryDepth := th.nframe
	maxStack := int(bp.maxStack)
	need := argBase + nargs + maxStack
	var err error
	if !onStack && !bp.isVararg && extraDepth == 0 &&
		th.hookMask == 0 && !th.inHook && !th.suppressHook && s.intrFlag == nil &&
		need <= maxStackSlots && need+stackSlack <= th.stackLen && entryDepth < th.framesCap {
		stack := th.stackSlice(s.arena)
		putDirectArgs(stack, funcIdx, fn, args, int(bp.numParams), maxStack)
		frameEnd := argBase + maxStack
		th.top = frameEnd
		th.noteStack(max(frameEnd, argBase+nargs))
		frames := th.framesSlice(s.arena)
		th.enterDirectFrame(&frames[entryDepth], cl.self, funcIdx, -1, entryDepth, s)
		err = s.runFast(th, entryDepth)
	} else {
		var ran bool
		ran, err = s.prepareAndRunLuaCallSlow(th, cl, bp, fn, args, threadCallCtx{
			base:         funcIdx,
			savedTop:     savedTop,
			savedNCcalls: savedNCcalls,
			entryDepth:   entryDepth,
			nargs:        nargs,
			mode:         mode,
			extraDepth:   extraDepth,
			savedInHook:  savedInHook,
			onStack:      onStack,
		})
		if !ran {
			s.restoreCallOnThread(th, savedNCcalls, savedErrFunc, closeTBC)
			return nil, false, err
		}
	}
	if s.IsClosed() {
		return nil, false, ErrStateClosed
	}
	if err != nil || s.closeSelfPending || (s.uncaughtErr != nil && s.uncaughtErrThread == th.self) {
		if uerr := th.takeUncaughtErr(s); uerr != nil {
			err = uerr
		}
		if err == nil && s.closeSelfPending {
			err = errCoroCloseSelf
		}
		if err != nil {
			err = s.finishCallError(th, funcIdx, entryDepth, savedNCcalls, savedInHook, err, closeTBC)
			s.restoreCallOnThread(th, savedNCcalls, savedErrFunc, closeTBC)
			return nil, false, err
		}
	}
	var (
		res    []Value
		staged bool
	)
	nres := th.top - funcIdx
	if nres <= 0 {
		th.clearCallTop(s, funcIdx, entryDepth)
	} else {
		st := th.stackSlice(s.arena)
		if stageReturn && th.topScopeID != 0 && th.tbclist >= 0 &&
			int(th.topScopeFrame) == entryDepth && s.staged.scopeID == 0 &&
			funcIdx == max(int(th.topScopeBase), int(th.contProtectTop), int(th.tbclist)+1) &&
			(entryDepth == 0 || int(th.tbclist) >= th.framesSlice(s.arena)[entryDepth-1].base) {
			if nres == 1 {
				res = []Value{st[funcIdx]}
			} else {
				res = make([]Value, nres)
				copy(res, st[funcIdx:funcIdx+nres])
			}
			keepEnd := funcIdx + nres
			if entryDepth == 0 && th.openUpval == arena.NullRef {
				if end := min(max(th.highStack, keepEnd), len(st)); keepEnd < end {
					fillNil(st[keepEnd:end])
				}
				if hf := th.highFrames; hf > 0 && (hf > 1 || th.framesSlice(s.arena)[0].dirty) {
					th.clearFramesSlow(s, hf)
				}
				th.highStack = keepEnd
				th.highFrames = 0
			} else {
				th.noteStack(keepEnd)
			}
			th.top = keepEnd
			s.stageInlineReturn(th, funcIdx, res)
			staged = true
		} else {
			res = make([]Value, nres)
			copy(res, st[funcIdx:th.top])
			th.clearCallTop(s, funcIdx, entryDepth)
		}
	}
	s.restoreCallOnThread(th, savedNCcalls, savedErrFunc, closeTBC)
	return res, staged, nil
}

//go:noinline
func (th *Thread) clearFramesSlow(s *State, hf int) {
	fs := th.framesSlice(s.arena)
	clear(fs[:min(hf, len(fs))])
}

func (th *Thread) clearCallTop(s *State, funcIdx, entryDepth int) {
	prevTop := th.top
	th.top = funcIdx
	if entryDepth == 0 && th.openUpval == arena.NullRef {
		st := th.stackSlice(s.arena)
		if end := min(max(th.highStack, prevTop), len(st)); funcIdx < end {
			fillNil(st[funcIdx:end])
		}
		if hf := th.highFrames; hf > 0 && (hf > 1 || th.framesSlice(s.arena)[0].dirty) {
			th.clearFramesSlow(s, hf)
		}
		th.highStack = funcIdx
		th.highFrames = 0
	} else if prevTop > funcIdx {
		st := th.stackSlice(s.arena)
		if end := min(prevTop, len(st)); funcIdx < end {
			fillNil(st[funcIdx:end])
		}
	}
}

func (s *State) finishCallError(th *Thread, funcIdx, entryDepth, savedNCcalls int, savedInHook bool, err error, closeTBC bool) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	if !closeTBC && (savedNCcalls > 0 || entryDepth > 0) {
		// Unprotected internal lua_call (sort comparator, metamethod, require, etc.):
		// preserve frames, open upvalues, TBC vars, and stack top for the actual enclosing
		// catching boundary, releasing frame-owned call-depth slots before the caller
		// restores savedNCcalls.
		s.releaseFrameCallDepthFrom(th, entryDepth)
		return err
	}
	return s.finishHostBoundaryErr(th, savedNCcalls, funcIdx, entryDepth, savedInHook, err)
}

func (s *State) call1OnThreadMode(th *Thread, fn Value, args []Value, closeTBC bool) (Value, error) {
	// Zero-allocation single-return fast path for direct Lua closure calls with no hooks/interrupts.
	if fn.IsClosure() && !s.closeSelfPending && s.intrFlag == nil &&
		s.nCcalls < maxCCalls-1 && th.hookMask == 0 && !th.inHook && !th.suppressHook {
		cl := s.asClosure(fn)
		bp := s.boundProtoOf(cl)
		if !bp.isVararg {
			entryDepth := th.nframe
			frames := th.framesSlice(s.arena)
			funcIdx := th.top
			if entryDepth > 0 {
				funcIdx = s.luaFrameTopIn(th, frames)
			}
			argBase := funcIdx + 1
			maxStack := int(bp.maxStack)
			need := argBase + len(args) + maxStack
			if need <= maxStackSlots && need+stackSlack <= th.stackLen && entryDepth < th.framesCap {
				s.pushContBorrowToStack(th)
				savedNCcalls := s.nCcalls
				savedErrFunc := th.errFuncSlot
				if savedErrFunc != 0 && closeTBC {
					th.errFuncSlot = 0
				}
				s.nCcalls++
				th.nny++

				stack := th.stackSlice(s.arena)
				putDirectArgs(stack, funcIdx, fn, args, int(bp.numParams), maxStack)
				frameEnd := argBase + maxStack
				th.top = frameEnd
				th.noteStack(max(frameEnd, argBase+len(args)))

				th.enterDirectFrame(&frames[entryDepth], cl.self, funcIdx, 1, entryDepth, s)

				err := s.runFast(th, entryDepth)
				if err != nil || s.closeSelfPending || (s.uncaughtErr != nil && s.uncaughtErrThread == th.self) {
					return s.finishCall1LuaErr(th, funcIdx, entryDepth, savedNCcalls, savedErrFunc, closeTBC, err)
				}
				var ret Value
				if th.top > funcIdx {
					ret = th.stackSlice(s.arena)[funcIdx]
				} else {
					ret = NilValue()
				}
				th.clearCallTop(s, funcIdx, entryDepth)

				s.restoreCallCounters(th, savedNCcalls, savedErrFunc, closeTBC)
				s.pullContBorrowFromStack(th)
				return ret, nil
			}
		}
	} else if fn.IsNative() && !s.closeSelfPending && s.intrFlag == nil &&
		s.nCcalls < maxCCalls-1 && th.hookMask == 0 && !th.inHook && !th.suppressHook {
		nf := s.asNative(fn)
		if nf.FastFn != nil && !s.hasFlatIntrinsicKind(nf.Intrinsic) {
			entryDepth := th.nframe
			savedTop := th.top
			base := savedTop
			if entryDepth > 0 {
				base = s.luaFrameTop(th)
			}
			nargs := len(args)
			need := base + 1 + nargs + 8
			if need <= maxStackSlots && need+stackSlack <= th.stackLen && entryDepth < th.framesCap {
				return s.call1FastNative(th, fn, args, base, savedTop, entryDepth, closeTBC)
			}
		}
	}
	mode := threadCallInternal
	if closeTBC {
		mode = threadCallHost
	}
	res, err := s.callOnThreadMode(th, fn, args, mode)
	if err != nil || len(res) == 0 {
		return NilValue(), err
	}
	return res[0], nil
}

//go:noinline
func (s *State) finishCall1LuaErr(th *Thread, funcIdx, entryDepth, savedNCcalls int, savedErrFunc uint32, closeTBC bool, err error) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	if uerr := th.takeUncaughtErr(s); uerr != nil {
		err = uerr
	}
	if err == nil && s.closeSelfPending {
		err = errCoroCloseSelf
	}
	retErr := s.finishCallError(th, funcIdx, entryDepth, savedNCcalls, false, err, closeTBC)
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	s.restoreCallOnThread(th, savedNCcalls, savedErrFunc, closeTBC)
	return NilValue(), retErr
}

//go:noinline
func (s *State) cleanFastNativeFramesSlow(th *Thread, entryDepth int) {
	if th.nframe > entryDepth {
		s.unwindFramesTo(th, entryDepth)
	}
	if hf := th.highFrames; hf > entryDepth {
		if hf > entryDepth+1 || th.framesSlice(s.arena)[entryDepth].dirty {
			fs := th.framesSlice(s.arena)
			clear(fs[entryDepth:min(hf, len(fs))])
		}
		th.highFrames = entryDepth
	}
}

func (s *State) cleanFastNativeFrames(th *Thread, entryDepth int) {
	if th.nframe > entryDepth || th.highFrames > entryDepth {
		s.cleanFastNativeFramesSlow(th, entryDepth)
	}
}

//go:noinline
func (th *Thread) stackSliceCold(a *arena.Arena) []Value {
	return th.stackSlice(a)
}

func (th *Thread) clearFastNativeStack(st []Value, base, savedTop, cleanupEnd int) {
	if end := min(max(cleanupEnd, th.top, th.highStack), len(st)); base < end {
		fillNil(st[base:end])
	}
	if th.highStack > base {
		th.highStack = base
	}
	th.top = savedTop
}

//go:noinline
func (s *State) finishCall1FastNativeErr(th *Thread, base, savedTop, cleanupEnd, entryDepth, savedNCcalls int, savedErrFunc uint32, closeTBC bool, err error) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	err = s.handleNativeCallError(th, err)
	if closeTBC || (savedNCcalls == 0 && entryDepth == 0) {
		err = s.finishHostBoundaryErr(th, savedNCcalls, base, entryDepth, false, err)
	}
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	if savedNCcalls == 0 {
		err = s.materializeLuaError(err)
	}
	if s.closeSelfPending || errors.Is(err, errCoroCloseSelf) || (!closeTBC && (savedNCcalls > 0 || entryDepth > 0)) {
		s.releaseFrameCallDepthFrom(th, entryDepth)
	} else {
		s.cleanFastNativeFrames(th, entryDepth)
		th.clearFastNativeStack(th.stackSlice(s.arena), base, savedTop, cleanupEnd)
		if th.nframe == 0 && !th.inErrHandler {
			th.shrinkStack(s)
		}
	}
	s.restoreCallOnThread(th, savedNCcalls, savedErrFunc, closeTBC)
	return NilValue(), err
}

func (s *State) call1FastNative(th *Thread, fn Value, args []Value, base, savedTop, entryDepth int, closeTBC bool) (Value, error) {
	s.pushContBorrowToStack(th)
	savedNCcalls := s.nCcalls
	savedErrFunc := th.errFuncSlot
	if savedErrFunc != 0 && closeTBC {
		th.errFuncSlot = 0
	}
	s.nCcalls++
	th.nny++

	nargs := len(args)
	savedStackGen := th.stackGen
	stack := th.stackSlice(s.arena)
	stack[base] = fn
	switch nargs {
	case 0:
	case 1:
		stack[base+1] = args[0]
	default:
		copy(stack[base+1:base+1+nargs], args)
	}
	cleanupEnd := base + 1 + nargs

	rv, _, err := s.callNativeFrameFast(th, fn, base, nargs, 1, 0, -1)
	if err != nil {
		return s.finishCall1FastNativeErr(th, base, savedTop, cleanupEnd, entryDepth, savedNCcalls, savedErrFunc, closeTBC, err)
	}
	s.cleanFastNativeFrames(th, entryDepth)
	if th.stackGen != savedStackGen {
		stack = th.stackSliceCold(s.arena)
	}
	th.clearFastNativeStack(stack, base, savedTop, cleanupEnd)
	s.restoreCallCounters(th, savedNCcalls, savedErrFunc, closeTBC)
	s.pullContBorrowFromStack(th)
	return rv, nil
}

// call2Unprotected invokes fn(a, b) as an internal unprotected lua_call and returns its first
// result with zero Go slice allocations on the hot non-vararg Lua closure path (table.sort).
func (s *State) call2Unprotected(th *Thread, fn, a, b Value) (Value, error) {
	if fn.IsClosure() && !s.closeSelfPending && s.intrFlag == nil &&
		s.nCcalls < maxCCalls-1 && th.hookMask == 0 && !th.inHook && !th.suppressHook {
		cl := s.asClosure(fn)
		bp := s.boundProtoOf(cl)
		if !bp.isVararg {
			savedNCcalls := s.nCcalls
			s.nCcalls++
			th.nny++

			frames := th.framesSlice(s.arena)
			funcIdx := s.luaFrameTopIn(th, frames)
			argBase := funcIdx + 1
			maxStack := int(bp.maxStack)
			need := argBase + 2 + maxStack
			if need <= maxStackSlots && need+stackSlack <= th.stackLen && th.nframe < th.framesCap {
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
				th.nframe = entryDepth + 1
				th.noteFrame(th.nframe)

				err := s.runFast(th, entryDepth)
				if err != nil || s.closeSelfPending || (s.uncaughtErr != nil && s.uncaughtErrThread == th.self) {
					return s.finishCall1LuaErr(th, funcIdx, entryDepth, savedNCcalls, 0, false, err)
				}
				var ret Value
				if th.top > funcIdx {
					ret = th.stackSlice(s.arena)[funcIdx]
				} else {
					ret = NilValue()
				}
				th.clearCallTop(s, funcIdx, entryDepth)

				th.nny--
				s.nCcalls = savedNCcalls
				if s.nCcalls == 0 {
					s.closeSelfPending = false
				}
				return ret, nil
			}
			th.nny--
			s.nCcalls = savedNCcalls
		}
	}
	var args [2]Value
	args[0] = a
	args[1] = b
	return s.call1OnThreadMode(th, fn, args[:], false)
}

// runThread selects the interpreter according to the active hooks and signal handling.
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
		ref := s.typeMetaRefs[v.TypeTag()]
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
			if u.hdr.IsBlack() {
				s.collector.Barrier(&u.hdr.GCHeader, mtRef)
			}
			s.registerFinalizable(u.self, mt)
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
		s.typeMetaRefs[v.TypeTag()] = mtRef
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
func (s *State) TableLen(v Value) (int64, error) {
	b := s.enterHostBoundary()
	n, err := s.tableLen(v)
	if err != nil {
		return 0, b.fail(s, err)
	}
	b.restore()
	return n, nil
}

func (s *State) getGlobalMM(name string) (Value, error) {
	env := s.globalEnvValue()
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(env); err != nil {
		return NilValue(), err
	}
	key, err := s.InternKey(name)
	if err != nil {
		return NilValue(), err
	}
	if err := s.PinTemp(StringValue(key)); err != nil {
		return NilValue(), err
	}
	return s.tableGetStrAny(env, key)
}

// GetGlobalMM retrieves a global from registry[LUA_RIDX_GLOBALS], honoring `__index`
// metamethods (matching PUC-Rio `lua_getglobal`).
func (s *State) GetGlobalMM(name string) (Value, error) {
	b := s.enterHostBoundary()
	v, err := s.getGlobalMM(name)
	if err != nil {
		return NilValue(), b.fail(s, err)
	}
	b.restore()
	return v, nil
}

// InternKey interns or wraps str as a *LuaString for internal key lookups (such as
// lua_getglobal / lua_setglobal / lua_getfield / lua_setfield, which use luaS_new without
// triggering luaC_checkGC).
func (s *State) InternKey(str string) (*LuaString, error) {
	return s.intern.internInTx(nil, str)
}

// Intern interns or wraps str as a *LuaString for Lua-visible string creation/pushing
// (matching lapi.c:lua_pushlstring / lua_pushstring), arming automatic GC pacing.
func (s *State) Intern(str string) (*LuaString, error) {
	s.armGCCheck()
	return s.intern.internInTx(nil, str)
}

// MaxNativeUpvals matches PUC-Rio lfunc.h:29 / lapi.c:619 (MAXUPVAL = 255).
const MaxNativeUpvals = 255

// NewNative returns an existing static builtin or allocates a native callback in this State.
// Dynamic allocation failures are returned to the caller.
func (s *State) NewNative(nf *NativeFunc) (Value, error) {
	return s.NewNativeWithUpvals(nf, nil)
}

// NewNativeWithUpvals allocates a dynamic ArenaNative closure carrying upvals (copied into
// State.arena and traced by Lua's GC), rejecting len(upvals) > MaxNativeUpvals (matching
// PUC-Rio lua_pushcclosure). When len(upvals) == 0, registered static natives are reused.
func (s *State) NewNativeWithUpvals(nf *NativeFunc, upvals []Value) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	if nf == nil {
		return NilValue(), nil
	}
	if len(upvals) == 0 {
		if idx, ok := s.natives.byFunc[nf]; ok {
			return staticNativeValue(idx), nil
		}
	}
	return s.allocArenaNativeWithUpvals(nf, upvals)
}

// ObjTypeName returns Lua 5.5's human-readable type name for v, honoring mt.__name
// and reporting "light userdata" for light userdata values (matching lauxlib.c:199-205).
func (s *State) ObjTypeName(v Value) string {
	if s.IsClosed() {
		return ""
	}
	return s.objTypeName(v)
}

// maxUserdataUValues matches PUC-Rio lapi.c:1362 (0 <= nuvalue && nuvalue < SHRT_MAX).
const maxUserdataUValues = math.MaxInt16 - 1

// NewUserdata allocates a full noscan Lua userdata in State.arena carrying data via
// State.goRefs with nUValues Lua user values after checking State memory limits.
func (s *State) NewUserdata(data any, nUValues int) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	if nUValues < 0 || nUValues > maxUserdataUValues {
		return NilValue(), fmt.Errorf("invalid user value count: %d (must be in [0, %d])", nUValues, maxUserdataUValues)
	}
	if s.allocCanFail() && (nUValues > 0 || (data != nil && !s.goRefs.CanAllocFast())) {
		return s.newUserdataLimited(data, nUValues)
	}
	return s.newUserdataInTx(nil, data, nUValues)
}

//go:noinline
func (s *State) newUserdataLimited(data any, nUValues int) (Value, error) {
	var sizesBuf [2]int
	sizes := sizesBuf[:1]
	sizes[0] = int(unsafe.Sizeof(Userdata{}))
	if nUValues > 0 {
		sizes = append(sizes, nUValues*int(unsafe.Sizeof(Value{})))
	}
	goRefsCount := 0
	if data != nil {
		goRefsCount = 1
	}
	for attempt := 0; ; attempt++ {
		tx, err := s.beginReplaceTx(sizes, nil, 0, 0, goRefsCount, NilValue(), NilValue(), NilValue(), nil)
		if err != nil {
			return NilValue(), err
		}
		v, err := s.newUserdataInTx(&tx, data, nUValues)
		if err == nil {
			tx.Release(&s.mem)
			return v, nil
		}
		if s.retryMemResourceTx(attempt, &tx, NilValue(), NilValue(), NilValue(), nil) {
			continue
		}
		return NilValue(), err
	}
}

func (s *State) newUserdataInTx(tx *arena.ReserveTx, data any, nUValues int) (Value, error) {
	// Allocate auxiliary buffers (user values and GoRefs slot) BEFORE publishing the
	// Userdata GC object onto allgc so any mid-allocation failure rolls back cleanly
	// with zero leaked arena bytes or GC debt.
	var (
		uref arena.ObjRef
		h    arena.GoHandle
		err  error
	)
	if nUValues > 0 {
		uvalBytes := nUValues * int(unsafe.Sizeof(Value{}))
		if tx != nil {
			uref, err = s.arena.AllocInTx(tx, uvalBytes, false)
		} else {
			uref, err = s.arena.Alloc(uvalBytes)
		}
		if err != nil {
			return NilValue(), s.memError()
		}
	}
	if data != nil {
		if tx != nil {
			h, err = s.goRefs.AllocInTx(tx, data)
		} else {
			h, err = s.goRefs.Alloc(data)
		}
		if err != nil {
			if uref != arena.NullRef {
				s.arena.Free(uref)
			}
			return NilValue(), s.memError()
		}
	}
	var ref arena.ObjRef
	if tx != nil {
		ref, err = s.collector.AllocInTx(tx, int(unsafe.Sizeof(Userdata{})), gcKindUserdata)
	} else {
		ref, err = s.collector.Alloc(int(unsafe.Sizeof(Userdata{})), gcKindUserdata)
	}
	if err != nil {
		if !h.IsNull() {
			s.goRefs.Free(h)
		}
		if uref != arena.NullRef {
			s.arena.Free(uref)
		}
		return NilValue(), s.memError()
	}
	u := arena.AsSmall[Userdata](s.arena, ref)
	u.self = ref
	u.dataRef = h
	if nUValues > 0 {
		fillNil(arena.SliceFast[Value](s.arena, uref, 0, nUValues))
		u.uvalsRef = uref
		u.nUValues = uint32(nUValues)
	}
	s.armGCCheck()
	return UserdataValue(u), nil
}

func (s *State) setGlobalMM(name string, val Value) error {
	env := s.globalEnvValue()
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	// The environment and caller-owned value must survive key allocation and callbacks.
	if err := s.PinTemp(env, val); err != nil {
		return err
	}
	key, err := s.InternKey(name)
	if err != nil {
		return err
	}
	if err := s.PinTemp(StringValue(key)); err != nil {
		return err
	}
	return s.tableSetStr(env, key, val)
}

// SetGlobalMM assigns a global in registry[LUA_RIDX_GLOBALS], honoring `__newindex`
// metamethods (matching PUC-Rio `lua_setglobal`).
func (s *State) SetGlobalMM(name string, val Value) error {
	b := s.enterHostBoundary()
	if err := s.setGlobalMM(name, val); err != nil {
		return b.fail(s, err)
	}
	b.restore()
	return nil
}

// tableSetStr assigns keyStr = val on a Lua table honoring `__newindex` metamethods
// (matching PUC-Rio `lua_setfield`).
func (s *State) tableSetStr(tblVal Value, keyStr *LuaString, val Value) error {
	if tblVal.IsTable() {
		t := s.asTable(tblVal)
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
			_, err := s.callUnprotected(tm, cur, key, val)
			return err
		}
		cur = tm
	}
	return fmt.Errorf("'__newindex' chain too long; possible loop")
}

func (s *State) getTMByObj(v Value, tm TM) Value {
	return s.getTM(s.getMetatableOf(v), tm)
}
