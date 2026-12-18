package vm

import (
	"errors"
	"fmt"
	"math"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

// ThreadStatus represents the lifecycle state of a Lua 5.5 coroutine / Thread.
type ThreadStatus uint8

const (
	ThreadOK        ThreadStatus = iota // running or ready to start (suspended before first resume)
	ThreadSuspended                     // yielded via coroutine.yield
	ThreadNormal                        // resumed another coroutine
	ThreadDead                          // finished normally, errored, or explicitly closed
)

// errYieldSentinel is returned internally by run() when coroutine.yield suspends a Thread.
// No Go panic/recover is involved; all frames remain intact on Thread's Arena frame stack.
var errYieldSentinel = errors.New("moelua: yield")

// errCoroCloseSelf is returned internally when a running coroutine calls coroutine.close() on itself.
var errCoroCloseSelf = errors.New("moelua: close self")

// ErrHookYield may be returned from a HostHookFunc during a HookLine or HookCount
// event on a yieldable coroutine to suspend execution with zero yielded values
// (matching PUC-Rio Lua 5.5.1 lua_yield(L, 0) / CIST_HOOKYIELD inside a C hook).
var ErrHookYield = errors.New("moelua: hook yield")

// HookMask selects which debug hook events are active on a Thread (matching Lua 5.5 lua.h).
type HookMask uint8

// HookEvent identifies the debug hook event delivered to a HostHookFunc.
type HookEvent uint8

const (
	HookCall     HookEvent = iota // function call ("call")
	HookReturn                    // function return ("return")
	HookLine                      // new source line ("line")
	HookCount                     // instruction count ("count")
	HookTailCall                  // tail call ("tail call")
)

// String returns the Lua 5.5 event name matching debug.sethook ("call", "return",
// "line", "count", or "tail call").
func (e HookEvent) String() string {
	switch e {
	case HookCall:
		return "call"
	case HookReturn:
		return "return"
	case HookLine:
		return "line"
	case HookCount:
		return "count"
	case HookTailCall:
		return "tail call"
	default:
		return ""
	}
}

// HostHookFunc is a Go-level debug hook installed via State.SetHostHook (analogous
// to PUC-Rio lua_Hook / lua_sethook). line is the 1-based source line for HookLine
// events and -1 for other events.
type HostHookFunc func(s *State, th *Thread, event HookEvent, line int) error

// frameKind identifies the kind of entry on Thread.frames.
type frameKind uint8

const (
	frameLua frameKind = iota
	framePCall
	frameXPCall
	frameNative
)

// finishKind records how an interrupted opcode in a caller Lua frame should
// complete once a pushed metamethod/continuation frame returns (enabling
// stackful coroutine.yield across ALL metamethods, __close, and pcall!).
type finishKind uint8

const (
	finishNone       finishKind = iota
	finishSetReg                // store 1st return value into caller R[finishReg]
	finishCondJump              // evaluate truthiness of 1st return value vs finishFlag (for __eq/__lt/__le)
	finishSetDrop               // ignore return value (for __newindex)
	finishConcat                // resume multi-operand OP_CONCAT loop
	finishTForCall              // resume OP_TFORCALL -> OP_TFORLOOP
	finishClose                 // resume closing remaining TBC vars after __close returns
	finishPairs                 // complete pairs() __pairs continuation (normalize to 4 results)
	finishDoFile                // complete dofile() chunk continuation (forward MULTRET results)
	finishTailReturn            // finish OP_TAILCALL native yield when next insn is not matching OP_RETURN
	finishCallDepth             // release call-depth slot held by flat lua_callk/luaD_call continuation
)

// callFrame is a zero-pointer (noscan, ptrdata == 0) entry on a Thread's flat Arena call stack.
type callFrame struct {
	kind                 frameKind    // offset 0
	callDepthSlots       uint8        // active call-depth slots held by this frame when callDepthGen == th.callDepthGen
	finishCallDepthSlots uint8        // subset of callDepthSlots owned by the active finish continuation
	extraArgs            uint8        // extra __call arguments (CIST_CCMT)
	clRef                arena.ObjRef // Closure ObjRef in State.arena (NullRef for non-Lua frames)
	varargTabRef         arena.ObjRef // Table ObjRef for vararg table (NullRef if none)
	callDepthGen         uint32       // Thread.callDepthGen epoch for callDepthSlots
	base                 int          // register R[0] index in Thread stack
	funcIdx              int          // callee slot index in Thread stack
	pc                   int          // saved PC
	nresults             int          // expected results (-1 = MULTRET)
	nextraargs           int          // hidden vararg count (Lua 5.5 PF_VAHID)

	// Native / protected call metadata (framePCall / frameXPCall / frameNative).
	nativeFn Value // native func value for frameNative / framePCall / frameXPCall
	oldTop   int

	// Continuation metadata for yieldable metamethods & TBC closing.
	finish          finishKind
	finishReg       uint8
	finishFlag      bool
	topProtected    bool   // true for host CallProtected frames (internal lua_pcall boundary, hidden from stack inspection)
	prevErrFuncSlot uint32 // saved Thread.errFuncSlot on framePCall/frameXPCall entry
	// Concat continuation state
	concatStart int
	concatIdx   int
	// Close continuation state
	closeLevel  int
	closeErr    Value
	closeHasErr bool
	closeResume uint8 // 0=continue pc, 1=resume OP_RETURN, 2=resume error unwind
	// Debug metadata
	dirty       bool // true if any non-fast-path field was written (cleared lazily on next fast OP_CALL)
	isTailCall  bool
	isHooked    bool // true while a debug hook is inspecting this frame (CIST_HOOKED)
	isFinalizer bool // true when frame is currently running a __gc finalizer (CIST_FIN -> lgc.c:983)
	atCurrentPC bool // true during line/count hook before instruction executes (db.lua:696)
	closeRetSrc int
	closeRetN   int
	oldPC       int // per-frame last traced PC (-1 = fresh frame)
}

// Thread is a zero-pointer (noscan, ptrdata == 0) Lua 5.5 coroutine / execution thread
// stored in State.arena (ZERO Go goroutines, ZERO Go GC pointer scanning!).
type Thread struct {
	hdr          arena.WorkHeader // 12B: Kind=gcKindThread
	self         arena.ObjRef     // 4B: own ObjRef inside State.arena
	stackRef     arena.ObjRef     // 4B: raw Arena []Value
	framesRef    arena.ObjRef     // 4B: raw Arena []callFrame
	openUpval    arena.ObjRef     // 4B: intrusive head of open upvalues (descending stackIdx, lstate.h:openupval)
	tbcRef       arena.ObjRef     // 4B: raw Arena []int32 (ascending stackIdx)
	yieldValsRef arena.ObjRef     // 4B: raw Arena []Value
	syncCloseRef arena.ObjRef     // 4B: raw Arena []Value

	stackLen     int
	top          int
	highStack    int // high-water mark of written stack slots since last top-level clear
	framesCap    int
	nframe       int
	highFrames   int          // high-water mark of written frame slots since last top-level clear
	twups        arena.ObjRef // next Thread in State.twups; th.twups == th.self when not in list (lfunc.h:isintwups)
	tbcLen       int32
	tbcCap       int32
	yieldValsLen int32
	yieldValsCap int32
	syncCloseLen int32
	syncCloseCap int32
	errFuncSlot  uint32 // 1-based active frameXPCall index (0 = none; mirrors L->errfunc)

	baseHookCount int
	hookCount     int
	stackGen      uint32       // window generation counter for -tags moeluaregcheck verification
	callerRef     arena.ObjRef // 4B: resuming parent Thread ObjRef (NullRef if none)

	errObj      Value          // last error object when dead due to error
	hook        Value          // active Lua debug hook function
	hostHookRef arena.GoHandle // GoRefs handle for Go-level HostHookFunc (NullGoHandle if none)

	// Number of non-yieldable C/Go calls active on this thread (matching Lua 5.5 L->nny).
	// mainThread starts with nny=1; new coroutines start with nny=0.
	nny                uint16
	nativeArgsDepth    uint16 // >0 while Go native args slice borrows th.stackRef
	status             ThreadStatus
	hookMask           HookMask // bit 0=call, 1=ret, 2=line, 3=count
	hookYielded        bool     // true while suspended via CIST_HOOKYIELD (cleared on resumed instruction)
	inHook             bool
	suppressHook       bool        // true inside __gc finalizers (matching L->allowhook = 0 without clobbering hookMask)
	inErrHandler       bool        // true while running xpcall message handler (allows extra frame headroom)
	closing            bool        // true while coroutine.close(co) is actively closing TBC vars on co
	baseFinalizer      bool        // CIST_FIN on bottom frame when nframe == 0 (lgc.c:983)
	callDepthGen       uint32      // active call-depth epoch on this Thread (O(1) invalidation on yield/precover)
	callDepthHeldCount uint16      // total live call-depth slots across frames with callDepthGen == th.callDepthGen
	errStatus          closeStatus // pending dead-coroutine error status (closeOK when none; mirrors L->status)
	errOnStack         bool        // true when the live dead-coroutine error sits at stack[top-1] (sole source of truth)
	// Active hook transfer range on this Thread (matching PUC-Rio lstate.h:L->transferinfo).
	ftransfer int
	ntransfer int
}

// Hook mask bits matching Lua 5.5 lua.h.
const (
	HookMaskCall  HookMask = 1 << 0
	HookMaskRet   HookMask = 1 << 1
	HookMaskLine  HookMask = 1 << 2
	HookMaskCount HookMask = 1 << 3
)

func (th *Thread) hasHook() bool {
	return !th.hook.IsNil() || th.hostHookRef != arena.NullGoHandle
}

const (
	defaultFrameCap  = 32
	maxStackSlots    = 1_000_000                                  // LUAI_MAXSTACK (third_party/lua/ldo.c:192)
	stackErrSpace    = 200                                        // STACKERRSPACE (third_party/lua/ldo.c:182)
	normalStackLimit = maxStackSlots + stackSlack                 // max backed stackLen in normal mode
	errorStackLimit  = maxStackSlots + stackErrSpace + stackSlack // backed stackLen at ERRORSTACKSIZE
)

func (s *State) newThread(stackCap, frameCap int) (*Thread, error) {
	return s.newThreadWithRoot(stackCap, frameCap, NilValue())
}

func (s *State) newThreadWithRoot(stackCap, frameCap int, root Value) (*Thread, error) {
	if stackCap < 128 {
		stackCap = 128
	}
	if frameCap < 16 {
		frameCap = defaultFrameCap
	}
	var sizes [3]int
	sizes[0] = int(unsafe.Sizeof(Thread{}))
	sizes[1] = stackCap * int(unsafe.Sizeof(Value{}))
	sizes[2] = frameCap * int(unsafe.Sizeof(callFrame{}))
	tx, err := s.beginReplaceTxWithRoots(sizes[:], nil, 0, 0, root, NilValue(), NilValue())
	if err != nil {
		return nil, err
	}
	defer tx.Release(&s.mem)
	return s.newThreadInTx(&tx, stackCap, frameCap)
}

func (s *State) newThreadInTx(tx *arena.ReserveTx, stackCap, frameCap int) (*Thread, error) {
	ref, err := s.collector.AllocInTx(tx, int(unsafe.Sizeof(Thread{})), gcKindThread)
	if err != nil {
		return nil, s.memError()
	}
	th := arena.AsSmall[Thread](s.arena, ref)
	th.self = ref
	th.twups = ref // not in State.twups (matches lstate.c:preinit_thread L->twups = L)
	th.status = ThreadOK
	th.errObj = NilValue()
	th.hook = NilValue()
	th.callDepthGen = 1

	sref, err := s.arena.AllocInTx(tx, stackCap*int(unsafe.Sizeof(Value{})), false)
	if err != nil {
		return nil, s.memError()
	}
	actualCap := min(s.arena.SlotSize(sref)/int(unsafe.Sizeof(Value{})), normalStackLimit)
	fillNil(arena.SliceFast[Value](s.arena, sref, 0, actualCap))
	th.stackRef = sref
	th.stackLen = actualCap

	fref, err := s.arena.AllocInTx(tx, frameCap*int(unsafe.Sizeof(callFrame{})), true)
	if err != nil {
		return nil, s.memError()
	}
	th.framesRef = fref
	th.framesCap = frameCap
	return th, nil
}

func (th *Thread) stackSlice(a *arena.Arena) []Value {
	if th.stackRef == arena.NullRef || th.stackLen == 0 {
		return nil
	}
	return arena.SliceFast[Value](a, th.stackRef, 0, th.stackLen)
}

func (th *Thread) framesSlice(a *arena.Arena) []callFrame {
	if th.framesRef == arena.NullRef || th.framesCap == 0 {
		return nil
	}
	return arena.SliceFast[callFrame](a, th.framesRef, 0, th.framesCap)
}

func (th *Thread) isInTwups() bool {
	return th.twups != th.self
}

func (th *Thread) linkTwups(s *State) {
	th.twups = s.twups
	s.twups = th.self
}

func (th *Thread) tbcSlice(a *arena.Arena) []int32 {
	if th.tbcRef == arena.NullRef || th.tbcLen == 0 {
		return nil
	}
	return arena.SliceFast[int32](a, th.tbcRef, 0, int(th.tbcLen))
}

func (th *Thread) yieldValsSlice(a *arena.Arena) []Value {
	if th.yieldValsRef == arena.NullRef || th.yieldValsLen == 0 {
		return nil
	}
	return arena.SliceFast[Value](a, th.yieldValsRef, 0, int(th.yieldValsLen))
}

func (th *Thread) syncCloseSlice(a *arena.Arena) []Value {
	if th.syncCloseRef == arena.NullRef || th.syncCloseLen == 0 {
		return nil
	}
	return arena.SliceFast[Value](a, th.syncCloseRef, 0, int(th.syncCloseLen))
}

func (th *Thread) setYieldVals(s *State, vals []Value) error {
	if len(vals) == 0 {
		th.yieldValsLen = 0
		return nil
	}
	if len(vals) > int(th.yieldValsCap) {
		newCap := max(int(th.yieldValsCap)*2, len(vals), 4)
		ref, err := s.reallocArenaWithRootSlice(th.yieldValsRef, 0, newCap*int(unsafe.Sizeof(Value{})), false, ThreadValue(th), NilValue(), vals)
		if err != nil {
			return err
		}
		th.yieldValsRef = ref
		th.yieldValsCap = int32(newCap)
	}
	dst := arena.SliceFast[Value](s.arena, th.yieldValsRef, 0, int(th.yieldValsCap))
	copy(dst[:len(vals)], vals)
	th.yieldValsLen = int32(len(vals))
	return nil
}

func (th *Thread) freeYieldVals(a *arena.Arena) {
	if th.yieldValsRef != arena.NullRef {
		a.Free(th.yieldValsRef)
		th.yieldValsRef = arena.NullRef
	}
	th.yieldValsLen = 0
	th.yieldValsCap = 0
}

// scrubYieldArgs pops a yielded native call's argument slots (th.top = funcIdx + 1) and
// clears only the prefix that can overlap any enclosing Lua frame's uint8 maxStack window
// (every enclosing Lua frame satisfies cf.base <= funcIdx, so cf.base + maxStack <= funcIdx + math.MaxUint8).
// Slots beyond that window remain above th.top for GCSAtomic or subsequent overwrites
// (matching third_party/lua/lgc.c:704-712).
func (th *Thread) scrubYieldArgs(s *State, funcIdx, nargs int) {
	top := funcIdx + 1
	th.top = top
	if nargs <= 0 {
		return
	}
	st := th.stackSlice(s.arena)
	if end := min(top+min(nargs, math.MaxUint8), len(st)); top < end {
		fillNil(st[top:end])
	}
}

func (th *Thread) pushSyncCloseErr(s *State, v Value) int {
	idx := int(th.syncCloseLen)
	if idx >= int(th.syncCloseCap) {
		newCap := max(int(th.syncCloseCap)*2, 4)
		ref, err := s.reallocArenaWithRoots(th.syncCloseRef, idx*int(unsafe.Sizeof(Value{})), newCap*int(unsafe.Sizeof(Value{})), false, threadRefValue(th.self), v, NilValue())
		if err != nil {
			s.memExceeded = true
			return -1
		}
		th.syncCloseRef = ref
		th.syncCloseCap = int32(newCap)
	}
	buf := arena.SliceFast[Value](s.arena, th.syncCloseRef, 0, int(th.syncCloseCap))
	buf[idx] = v
	th.syncCloseLen = int32(idx + 1)
	return idx
}

func (th *Thread) setSyncCloseErr(s *State, idx int, v Value) {
	if idx < 0 || th.syncCloseRef == arena.NullRef || idx >= int(th.syncCloseLen) {
		return
	}
	arena.SliceFast[Value](s.arena, th.syncCloseRef, 0, int(th.syncCloseCap))[idx] = v
}

func (th *Thread) popSyncCloseErr(s *State, idx int) {
	if idx < 0 || th.syncCloseRef == arena.NullRef || idx >= int(th.syncCloseLen) {
		return
	}
	arena.SliceFast[Value](s.arena, th.syncCloseRef, 0, int(th.syncCloseCap))[idx] = NilValue()
	th.syncCloseLen = int32(idx)
}

func (th *Thread) uncaughtErr(s *State) error {
	if s.uncaughtErrThread == th.self {
		return s.uncaughtErr
	}
	return nil
}

func (th *Thread) takeUncaughtErr(s *State) error {
	if s.uncaughtErrThread == th.self && s.uncaughtErr != nil {
		err := s.uncaughtErr
		s.uncaughtErr = nil
		s.uncaughtErrThread = arena.NullRef
		return err
	}
	return nil
}

func (th *Thread) setUncaughtErr(s *State, err error) {
	if err == nil {
		if s.uncaughtErrThread == th.self {
			s.uncaughtErr = nil
			s.uncaughtErrThread = arena.NullRef
		}
		return
	}
	s.uncaughtErr = err
	s.uncaughtErrThread = th.self
}

func (th *Thread) caller(s *State) *Thread {
	if th.callerRef == arena.NullRef {
		return nil
	}
	return arena.AsSmall[Thread](s.arena, th.callerRef)
}

func (th *Thread) noteStack(end int) {
	if end > th.highStack {
		th.highStack = end
	}
}

func (th *Thread) noteFrame(nf int) {
	if nf > th.highFrames {
		th.highFrames = nf
	}
}

func (th *Thread) ensureFrameCap(s *State, need int) error {
	if need <= th.framesCap {
		if need > th.highFrames {
			th.highFrames = need
		}
		return nil
	}
	return th.ensureFrameCapWithRoots(s, need, NilValue(), nil)
}

func (th *Thread) ensureFrameCapWithRoots(s *State, need int, extra Value, args []Value) error {
	if need <= th.framesCap {
		th.noteFrame(need)
		return nil
	}
	newCap := th.framesCap * 2
	if newCap < defaultFrameCap {
		newCap = defaultFrameCap
	}
	for newCap < need {
		newCap *= 2
	}
	newRef, err := s.reallocArenaWithRootSlice(
		th.framesRef,
		th.nframe*int(unsafe.Sizeof(callFrame{})),
		newCap*int(unsafe.Sizeof(callFrame{})),
		true,
		ThreadValue(th), extra, args,
	)
	if err != nil {
		return err
	}
	th.framesRef = newRef
	th.framesCap = newCap
	th.noteFrame(need)
	return nil
}

func (th *Thread) ensureStack(s *State, need int) error {
	if need >= 0 && need <= th.stackLen-stackSlack {
		return nil
	}
	return th.ensureStackWithRoots(s, need, NilValue(), nil)
}

// nextStackLen mirrors PUC-Rio ldo.c:373-380: grow usable capacity (excluding
// stackSlack) by 1.5x (at least need), then add stackSlack and cap at normalStackLimit.
func (th *Thread) nextStackLen(need int) int {
	usable := max(40, th.stackLen-stackSlack)
	grown := max(need, usable+usable>>1)
	return min(grown, maxStackSlots) + stackSlack
}

func (th *Thread) ensureStackWithRoots(s *State, need int, extra Value, args []Value) error {
	if need >= 0 && need <= th.stackLen-stackSlack {
		return nil
	}
	if th.stackLen > normalStackLimit {
		// Thread is already using ERRORSTACKSIZE (handling a stack overflow);
		// overflowing again raises LUA_ERRERR (third_party/lua/ldo.c:363-370).
		return s.errErrError()
	}
	if need < 0 || need > maxStackSlots {
		// Stack overflow (ldo.c:382-388): expand to ERRORSTACKSIZE so an xpcall
		// message handler has stackErrSpace headroom before unwinding.
		if err := th.growStackToWithRoots(s, errorStackLimit, extra, args); err != nil {
			return err
		}
		return fmt.Errorf("stack overflow")
	}
	return th.growStackToWithRoots(s, th.nextStackLen(need), extra, args)
}

func (th *Thread) growStackToWithRoots(s *State, newSize int, extra Value, args []Value) error {
	if newSize <= th.stackLen {
		return nil
	}
	oldRef := th.stackRef
	oldLen := th.stackLen
	capLimit := normalStackLimit
	if newSize > normalStackLimit {
		capLimit = errorStackLimit
	}
	var (
		newRef arena.ObjRef
		err    error
	)
	if th.nativeArgsDepth == 0 {
		newRef, err = s.reallocArenaWithRootSlice(
			oldRef,
			oldLen*int(unsafe.Sizeof(Value{})),
			newSize*int(unsafe.Sizeof(Value{})),
			false,
			ThreadValue(th), extra, args,
		)
	} else {
		newRef, err = s.allocArenaWithRootSlice(
			newSize*int(unsafe.Sizeof(Value{})),
			false,
			ThreadValue(th), extra, args,
		)
	}
	if err != nil {
		return err
	}
	// Adopt the full already-billed Arena slot capacity (capped at normalStackLimit /
	// errorStackLimit) so subsequent frame checks reuse paid-for slots without reallocating.
	actualSize := min(s.arena.SlotSize(newRef)/int(unsafe.Sizeof(Value{})), capLimit)
	ns := arena.SliceFast[Value](s.arena, newRef, 0, actualSize)
	if th.nativeArgsDepth != 0 && oldRef != arena.NullRef && oldLen > 0 {
		copy(ns, arena.SliceFast[Value](s.arena, oldRef, 0, oldLen))
	}
	fillNil(ns[oldLen:])
	th.stackRef = newRef
	th.stackLen = actualSize
	th.stackGen++
	if th.nativeArgsDepth != 0 && oldRef != arena.NullRef {
		s.deferredStackFrees = append(s.deferredStackFrees, deferredStackFree{owner: th.self, ref: oldRef, len: oldLen})
	}
	return nil
}

// checkStack reports whether n additional slots above th.top fit within LUAI_MAXSTACK
// (or within ERRORSTACKSIZE when already handling a stack overflow), mirroring
// PUC-Rio lapi.c:lua_checkstack and ldo.c:luaD_growstack(L, n, 0).
func (th *Thread) checkStack(n int) bool {
	return th.checkStackAt(th.top, n)
}

func (th *Thread) checkStackAt(top, n int) bool {
	if n < 0 {
		return false
	}
	if top < 0 {
		top = 0
	}
	if th.stackLen-stackSlack-top > n {
		return true
	}
	if th.stackLen > normalStackLimit || n >= maxStackSlots {
		return false
	}
	need := top + n
	return need >= 0 && need <= maxStackSlots
}

// checkGrowStack mirrors PUC-Rio lapi.c:lua_checkstack and ldo.c:luaD_growstack(th, n, 0):
// fast-paths when the current stack already has > n usable slots above th.top, otherwise
// checks maxStackSlots and grows the backing stack (preserving roots) without raising an
// error on overflow or OOM.
func (s *State) checkGrowStack(th *Thread, n int, roots []Value) bool {
	top := max(th.top, 0)
	if n >= 0 && th.stackLen-stackSlack-top > n {
		return true
	}
	if !th.checkStackAt(top, n) {
		return false
	}
	// Dead coroutines shrink stackLen to 1 slot to reclaim memory, and freshly created
	// coroutines start at 128 slots (< stackSlack). Mirror PUC-Rio's BASIC_STACK_SIZE (40)
	// so small-arg resumes do not spuriously reallocate a dead or fresh coroutine stack.
	if top+n < 40 && (th.status == ThreadDead || (th.status == ThreadOK && th.nframe == 0 && top+n < th.stackLen)) {
		return true
	}
	return th.growStackToWithRoots(s, th.nextStackLen(top+n), NilValue(), roots) == nil
}

// checkStackErr mirrors PUC-Rio lauxlib.c:luaL_checkstack.
func (th *Thread) checkStackErr(n int64, msg string) error {
	if n > math.MaxInt32 || !th.checkStack(int(n)) {
		return fmt.Errorf("stack overflow (%s)", msg)
	}
	return nil
}

// stackKeepEnd computes the highest stack slot currently in use on th (ldo.c:stackinuse).
func (th *Thread) stackKeepEnd(s *State) int {
	a := s.arena
	keep := th.top
	frames := th.framesSlice(a)
	for i := range th.nframe {
		cf := &frames[i]
		if cf.base > keep {
			keep = cf.base
		}
		if cf.kind == frameLua && cf.clRef != arena.NullRef {
			cl := arena.AsSmall[Closure](a, cf.clRef)
			if end := cf.base + int(s.boundProtoOf(cl).maxStack); end > keep {
				keep = end
			}
		}
	}
	if th.self == s.curRef && s.gcSavedTop > keep {
		keep = s.gcSavedTop
	}
	if th.openUpval != arena.NullRef {
		if end := int(arena.AsSmall[Upvalue](a, th.openUpval).stackIdx) + 1; end > keep {
			keep = end
		}
	}
	if tbc := th.tbcSlice(a); len(tbc) > 0 {
		if end := int(tbc[len(tbc)-1]) + 1; end > keep {
			keep = end
		}
	}
	return keep
}

// shrinkStack restores oversized thread stack and frame storage (including ERRORSTACKSIZE
// after stack-overflow recovery), matching PUC-Rio ldo.c:luaD_shrinkstack.
func (th *Thread) shrinkStack(s *State) {
	if th.stackLen <= 512 && th.framesCap <= defaultFrameCap*2 {
		return
	}
	th.shrinkStackWithKeep(s, th.stackKeepEnd(s))
}

func (th *Thread) shrinkStackWithKeep(s *State, keepEnd int) {
	a := s.arena
	inuse := keepEnd + 1
	if inuse < 20 { // LUA_MINSTACK
		inuse = 20
	}
	maxSlots := maxStackSlots
	if inuse <= maxStackSlots/3 {
		maxSlots = inuse * 3
	}
	usable := th.stackLen - stackSlack
	if inuse <= maxStackSlots && usable > maxSlots && th.stackLen > 512 {
		newSlots := maxStackSlots
		if inuse <= maxStackSlots/2 {
			newSlots = inuse * 2
		}
		newLen := max(newSlots+stackSlack, 128)
		if newLen < th.stackLen {
			_, newSlot := arena.SizeClassFor(newLen * int(unsafe.Sizeof(Value{})))
			if newSlot < a.SlotSize(th.stackRef) {
				copyLen := min(keepEnd, th.stackLen)
				var (
					sref   arena.ObjRef
					ok     bool
					oldRef arena.ObjRef
					oldLen int
				)
				if th.nativeArgsDepth == 0 {
					sref, ok = s.tryReallocArenaNoGC(th.stackRef, copyLen*int(unsafe.Sizeof(Value{})), newLen*int(unsafe.Sizeof(Value{})), false)
				} else if sref, ok = s.tryAllocArenaNoGC(newLen*int(unsafe.Sizeof(Value{})), false); ok {
					oldRef, oldLen = th.stackRef, th.stackLen
					copy(arena.SliceFast[Value](a, sref, 0, copyLen), th.stackSlice(a)[:copyLen])
				}
				if ok {
					actualLen := min(a.SlotSize(sref)/int(unsafe.Sizeof(Value{})), normalStackLimit)
					fillNil(arena.SliceFast[Value](a, sref, 0, actualLen)[copyLen:])
					th.stackRef = sref
					th.stackLen = actualLen
					if th.highStack > actualLen {
						th.highStack = actualLen
					}
					th.stackGen++
					if oldRef != arena.NullRef {
						s.deferredStackFrees = append(s.deferredStackFrees, deferredStackFree{owner: th.self, ref: oldRef, len: oldLen})
					}
				}
			}
		}
	}
	minFrames := max(defaultFrameCap, 16)
	inuseFrames := max(th.nframe, 1)
	if th.framesRef != arena.NullRef && th.framesCap > max(inuseFrames*3, minFrames*2) {
		newCap := max(inuseFrames*2, minFrames)
		if newCap < th.framesCap {
			if fref, ok := s.tryReallocArenaNoGC(th.framesRef, th.nframe*int(unsafe.Sizeof(callFrame{})), newCap*int(unsafe.Sizeof(callFrame{})), true); ok {
				th.framesRef = fref
				th.framesCap = newCap
				if th.highFrames > newCap {
					th.highFrames = newCap
				}
			}
		}
	}
}

// finishNativeArgs decrements nativeArgsDepth after a borrowed-stack native call.
// If the call grew th.stackRef while args were borrowed and the native returned a slice
// aliasing a deferred old stack buffer owned by th, res is copied before freeing th's
// deferred buffers. Deferred buffers belonging to other threads are preserved until
// those threads finish their own borrowed native calls.
func (th *Thread) finishNativeArgs(s *State, res []Value) []Value {
	th.nativeArgsDepth--
	if th.nativeArgsDepth == 0 && len(s.deferredStackFrees) > 0 {
		return th.finishNativeArgsSlow(s, res)
	}
	return res
}

//go:noinline
func (th *Thread) finishNativeArgsSlow(s *State, res []Value) []Value {
	if len(res) > 0 {
		for _, df := range s.deferredStackFrees {
			if df.owner == th.self && slicesOverlapValues(res, arena.SliceFast[Value](s.arena, df.ref, 0, df.len)) {
				cp := make([]Value, len(res))
				copy(cp, res)
				res = cp
				break
			}
		}
	}
	keep := s.deferredStackFrees[:0]
	for _, df := range s.deferredStackFrees {
		if df.owner == th.self {
			s.arena.Free(df.ref)
		} else {
			keep = append(keep, df)
		}
	}
	s.deferredStackFrees = keep
	return res
}

// window returns a *[256]Value view rooted at th.stack[base].
//
//go:nocheckptr
func (th *Thread) window(a *arena.Arena, base int) *[256]Value {
	return (*[256]Value)(unsafe.Add(a.PtrFast(th.stackRef), base*int(unsafe.Sizeof(Value{}))))
}

// windowIn returns a *[256]Value view rooted at stack[base] without dereferencing Arena.
//
//go:nocheckptr
func windowIn(stack []Value, base int) *[256]Value {
	return (*[256]Value)(unsafe.Add(unsafe.Pointer(unsafe.SliceData(stack)), base*int(unsafe.Sizeof(Value{}))))
}

func (th *Thread) findOpenUpval(a *arena.Arena, stackIdx int) (prevRef, curRef arena.ObjRef, found *Upvalue) {
	curRef = th.openUpval
	for curRef != arena.NullRef {
		uv := arena.AsSmall[Upvalue](a, curRef)
		if int(uv.stackIdx) < stackIdx {
			break
		}
		if int(uv.stackIdx) == stackIdx {
			return prevRef, curRef, uv
		}
		prevRef = curRef
		curRef = uv.openNext()
	}
	return prevRef, curRef, nil
}

func (th *Thread) findOrCreateUpval(s *State, stackIdx int) *Upvalue {
	return th.findOrCreateUpvalPinned(s, stackIdx, NilValue())
}

func (th *Thread) findOrCreateUpvalPinned(s *State, stackIdx int, pin Value) *Upvalue {
	a := s.arena
	prevRef, nextRef, uv := th.findOpenUpval(a, stackIdx)
	if uv != nil {
		return uv
	}
	var cycles uint64
	if s.memLimit > 0 {
		cycles = s.collector.MajorCycles() + s.collector.MinorCycles()
	}
	uvRef, err := s.allocGCWithRoots(int(unsafe.Sizeof(Upvalue{})), gcKindUpvalue, threadRefValue(th.self), pin, NilValue())
	if err != nil {
		s.memExceeded = true
		return nil
	}
	if s.memLimit > 0 && s.collector.MajorCycles()+s.collector.MinorCycles() != cycles {
		prevRef, nextRef, uv = th.findOpenUpval(a, stackIdx)
		if uv != nil {
			return uv
		}
	}
	uv = arena.AsSmall[Upvalue](a, uvRef)
	uv.self = uvRef
	uv.ownerRef = th.self
	uv.stackIdx = int32(stackIdx)
	uv.setOpenLinks(nextRef, prevRef)
	if nextRef != arena.NullRef {
		arena.AsSmall[Upvalue](a, nextRef).setOpenPrev(uvRef)
	}
	if prevRef != arena.NullRef {
		arena.AsSmall[Upvalue](a, prevRef).setOpenNext(uvRef)
	} else {
		th.openUpval = uvRef
	}
	if !th.isInTwups() {
		th.linkTwups(s)
	}
	return uv
}

// closeUpvalObj transitions an already-unlinked open upvalue uv into its closed state
// holding val, preserving both incremental and generational GC write-barrier invariants
// (matching lfunc.c:luaF_closeupval).
func closeUpvalObj(s *State, uv *Upvalue, val Value) {
	uv.closed = val
	uv.ownerRef = arena.NullRef
	// Upvalues have no work link. Mark the captured value directly, as in
	// luaF_closeupval, instead of requeuing the upvalue itself.
	if !uv.hdr.IsWhite() {
		uv.hdr.SetBlack()
		if val.IsGCObject() {
			s.collector.Barrier(&uv.hdr, val.Ref())
		}
	}
}

func (th *Thread) closeUpvals(s *State, level int) {
	a := s.arena
	if th.openUpval == arena.NullRef {
		return
	}
	stack := th.stackSlice(a)
	for th.openUpval != arena.NullRef {
		uv := arena.AsSmall[Upvalue](a, th.openUpval)
		if int(uv.stackIdx) < level {
			break
		}
		next := uv.openNext()
		th.openUpval = next
		if next != arena.NullRef {
			arena.AsSmall[Upvalue](a, next).setOpenPrev(arena.NullRef)
		}
		val := NilValue()
		if int(uv.stackIdx) < len(stack) {
			val = stack[uv.stackIdx]
		}
		closeUpvalObj(s, uv, val)
	}
}

func (th *Thread) localSlotValue(s *State, slot int) Value {
	return th.stackSlice(s.arena)[slot]
}

func (th *Thread) setLocalSlotValue(s *State, slot int, val Value) {
	th.stackSlice(s.arena)[slot] = val
}

// markTBC marks th.stack[idx] as a <close> to-be-closed variable (OP_TBC / OP_TFORPREP).
func (th *Thread) markTBC(s *State, idx int) error {
	v := th.stackSlice(s.arena)[idx]
	if v.IsFalsy() {
		return nil // nil and false are ignored for <close>
	}
	tm := s.getTMByObj(v, TMClose)
	if tm.IsNil() {
		return &LuaError{Val: StringValue(s.intern.fixedErrorString("variable '?' got a non-closable value"))}
	}
	n := int(th.tbcLen)
	if n >= int(th.tbcCap) {
		newCap := max(int(th.tbcCap)*2, 4)
		ref, err := s.reallocArenaWithRoots(th.tbcRef, n*4, newCap*4, false, threadRefValue(th.self), v, NilValue())
		if err != nil {
			return err
		}
		th.tbcRef = ref
		th.tbcCap = int32(newCap)
	}
	arena.SliceFast[int32](s.arena, th.tbcRef, 0, int(th.tbcCap))[n] = int32(idx)
	th.tbcLen = int32(n + 1)
	return nil
}

// hasTBCAtOrAbove reports whether any <close> variable sits at stack index >= level.
func (th *Thread) hasTBCAtOrAbove(a *arena.Arena, level int) bool {
	if th.tbcLen == 0 {
		return false
	}
	return int(th.tbcSlice(a)[th.tbcLen-1]) >= level
}

// discardTBCAtOrAbove removes pending <close> entries >= level without executing user Lua
// __close callbacks.
func (th *Thread) discardTBCAtOrAbove(s *State, level int) {
	th.closeUpvals(s, level)
	if th.tbcLen == 0 {
		return
	}
	tbc := th.tbcSlice(s.arena)
	stack := th.stackSlice(s.arena)
	for th.tbcLen > 0 && int(tbc[th.tbcLen-1]) >= level {
		idx := int(tbc[th.tbcLen-1])
		th.tbcLen--
		if idx < len(stack) {
			stack[idx] = NilValue()
		}
	}
}

// closeStatus mirrors PUC-Rio lfunc.c:prepcallclosemth status modes.
type closeStatus uint8

const (
	closeOK      closeStatus = iota // LUA_OK: rewind th.top to closed slot (lfunc.c:150)
	closeKeepTop                    // CLOSEKTOP: keep th.top to preserve return values above level (lfunc.c:153)
	closeErrRun                     // LUA_ERRRUN: pass (obj, errVal), rewind th.top (lfunc.c:156)
	closeErrMem                     // LUA_ERRMEM: same, skips xpcall message handlers
	closeErrErr                     // LUA_ERRERR: same, skips xpcall message handlers
)

func closeStatusFromErr(err error) closeStatus {
	if isErrErr(err) {
		return closeErrErr
	}
	if isMemError(err) {
		return closeErrMem
	}
	return closeErrRun
}

type closeSyncResult struct {
	errVal Value
	status closeStatus
	raised bool
}

func (r closeSyncResult) hasErr() bool { return r.status >= closeErrRun }

// closeAllSync closes upvalues and all <close> variables >= level synchronously
// (matching PUC-Rio ldo.c:luaD_closeprotected and lfunc.c:prepcallclosemth).
func (th *Thread) closeAllSync(s *State, level int, status closeStatus, errVal Value) closeSyncResult {
	th.closeUpvals(s, level)
	res := closeSyncResult{errVal: errVal, status: status}
	prevCurRef := s.curRef
	var prevStatus ThreadStatus
	pinMark := s.PinTempMark()
	if prevCurRef != arena.NullRef && prevCurRef != th.self {
		prevCur := arena.AsSmall[Thread](s.arena, prevCurRef)
		prevStatus = prevCur.status
		prevCur.status = ThreadNormal
		s.pinTempRef(prevCurRef)
	}
	s.curRef = th.self
	savedTop := th.top
	errSlot := th.pushSyncCloseErr(s, res.errVal)
	fallbackErrIdx := -1
	if errSlot < 0 {
		fallbackErrIdx = s.pushTempRootSlot(res.errVal)
	}
	setErrPin := func(v Value) {
		if errSlot >= 0 {
			th.setSyncCloseErr(s, errSlot, v)
			return
		}
		s.setTempRootSlot(fallbackErrIdx, v)
	}
	if errSlot < 0 && s.memExceeded {
		s.memExceeded = false
		if res.status != closeErrMem {
			res.errVal = StringValue(s.intern.fixedErrorString("not enough memory"))
			res.status = closeErrMem
			res.raised = true
		}
		setErrPin(res.errVal)
	}
	defer func() {
		th.popSyncCloseErr(s, errSlot)
		if th.top > savedTop {
			th.top = savedTop
		}
		s.curRef = prevCurRef
		if prevCurRef != arena.NullRef && prevCurRef != th.self {
			arena.AsSmall[Thread](s.arena, prevCurRef).status = prevStatus
		}
		s.UnpinTemp(pinMark)
	}()
	dirtyEnd := 0
	for th.tbcLen > 0 {
		tbc := th.tbcSlice(s.arena)
		if int(tbc[th.tbcLen-1]) < level {
			break
		}
		idx := int(tbc[th.tbcLen-1])
		th.tbcLen--
		stack := th.stackSlice(s.arena)
		obj := stack[idx]
		// Match PUC-Rio lfunc.c:145-162 (prepcallclosemth): keep the closing object in
		// stack[idx], place the error object at stack[idx+1] on error unwind (top=idx+2),
		// rewind top to idx+1 on normal LUA_OK close, and preserve top in CLOSEKTOP mode.
		if res.hasErr() {
			if idx+2 > len(stack) {
				if err := s.ensureStackWithRoots(th, idx+2, res.errVal, nil); err == nil {
					stack = th.stackSlice(s.arena)
				}
			}
			if idx+1 < len(stack) {
				stack[idx+1] = res.errVal
			}
			th.top = idx + 2
			if idx+2 > dirtyEnd {
				dirtyEnd = idx + 2
			}
		} else if res.status != closeKeepTop {
			th.top = idx + 1
			if idx+1 > dirtyEnd {
				dirtyEnd = idx + 1
			}
		} else if th.top < idx+1 {
			th.top = idx + 1
		}
		// Match PUC-Rio lfunc.c:107-120,145-162,230-240: never filter falsy values or
		// short-circuit nil __close here (markTBC already filters at registration);
		// always invoke the real call path so nil.__call chains and error frames match.
		tm := s.getTMByObj(obj, TMClose)
		var args []Value
		if res.hasErr() {
			args = []Value{obj, res.errVal}
		} else {
			args = []Value{obj}
		}
		savedNFrame := th.nframe
		savedCallTop := th.top
		if _, err := s.callOnThreadAt(th, th.top, tm, args, false); err != nil {
			if errors.Is(err, errYieldSentinel) {
				return res
			}
			unwindCloseCall := func() {
				s.unwindFramesTo(th, savedNFrame)
				th.closeUpvals(s, level)
				// Preserve any inner <close> variables registered inside __close above savedCallTop
				// so subsequent iterations of this loop still read and close them (lfunc.c:229-241).
				keepTop := savedCallTop
				if topIdx, ok := th.topTBCIndex(s.arena); ok && topIdx+1 > keepTop {
					keepTop = topIdx + 1
				}
				if th.top > keepTop {
					st := th.stackSlice(s.arena)
					if end := min(th.top, len(st)); keepTop < end {
						fillNil(st[keepTop:end])
					}
					th.top = keepTop
				}
			}
			if errors.Is(err, errCoroCloseSelf) {
				unwindCloseCall()
				if th.closing {
					s.closeSelfPending = false
					continue
				}
				s.closeSelfPending = true
				return res
			}
			// Materialize and root error BEFORE unwinding frames so VM errors in __close
			// retain their failing file:line prefix (ldebug.c:luaG_addinfo).
			conv := s.convertRuntimeError(th, err, true)
			res.errVal = conv.val
			setErrPin(res.errVal)
			res.status = conv.status
			unwindCloseCall()
			if le, ok := err.(*LuaError); ok && le.xpHandled {
				res.raised = false
			} else {
				res.raised = true
			}
		}
	}
	if res.status != closeKeepTop {
		if clearEnd := max(th.top, dirtyEnd); clearEnd > level {
			st := th.stackSlice(s.arena)
			if end := min(clearEnd, len(st)); level < end {
				fillNil(st[level:end])
			}
		}
		if th.top > level {
			th.top = level
		}
	}
	return res
}

// pushNativeFrame pushes a real C/Go native call frame onto th.frames in place.
// Callers pop th.nframe on normal return and leave the frame in place across
// coroutine yields and uncaught errors (matching PUC-Rio ldo.c:precallC / CallInfo).
func (th *Thread) pushNativeFrame(s *State, fn Value, funcIdx, nresults int, extraDepth uint8) error {
	if th.nframe >= th.framesCap {
		if err := th.ensureFrameCapWithRoots(s, th.nframe+1, fn, nil); err != nil {
			return err
		}
	}
	frames := th.framesSlice(s.arena)
	cf := &frames[th.nframe]
	if cf.dirty {
		*cf = callFrame{}
	}
	cf.kind = frameNative
	cf.clRef = arena.NullRef
	cf.base = funcIdx + 1
	cf.funcIdx = funcIdx
	cf.nresults = nresults
	cf.nativeFn = fn
	cf.extraArgs = extraDepth
	cf.dirty = true
	th.nframe++
	if th.nframe > th.highFrames {
		th.highFrames = th.nframe
	}
	return nil
}

// popNativeFrameClean pops a plain frameNative and resets its touched fields when no
// continuation/debug state was attached so subsequent fast OP_CALLs skip 160B clearing.
func (th *Thread) popNativeFrameClean(s *State) {
	idx := th.nframe - 1
	cf := &th.framesSlice(s.arena)[idx]
	th.nframe = idx
	if cf.kind == frameNative && cf.finish == finishNone && cf.callDepthSlots == 0 &&
		!cf.topProtected && !cf.isHooked && !cf.isFinalizer &&
		!cf.closeHasErr && cf.closeResume == 0 &&
		!cf.isTailCall && cf.varargTabRef == arena.NullRef && cf.nextraargs == 0 {
		cf.kind = frameLua
		cf.nativeFn = Value{}
		cf.extraArgs = 0
		cf.dirty = false
	}
}

// pushLuaFrame pushes a Lua closure frame onto th's flat call stack (zero Go recursion!).
func (th *Thread) pushLuaFrame(s *State, cl *Closure, funcIdx, nargs, nresults int) error {
	if err := th.ensureFrameCap(s, th.nframe+1); err != nil {
		return err
	}
	bp := s.boundProtoOf(cl)
	nparams := int(bp.numParams)
	maxStack := int(bp.maxStack)
	base := funcIdx + 1

	// Match PUC-Rio ldo.c:734 (luaD_precall): L->top is base+nargs when checking fsize (maxStack).
	if err := th.ensureStack(s, base+nargs+maxStack); err != nil {
		return err
	}
	if bp.isVararg {
		th.top = base + nargs
	} else {
		stack := th.stackSlice(s.arena)
		if nargs < nparams {
			fillNil(stack[base+nargs : base+nparams])
		}
		if maxStack > nparams {
			fillNil(stack[base+nparams : base+maxStack])
		}
		th.top = base + maxStack
	}

	frames := th.framesSlice(s.arena)
	nf := &frames[th.nframe]
	if nf.dirty {
		*nf = callFrame{}
	}
	nf.kind = frameLua
	nf.clRef = cl.self
	nf.base = base
	nf.funcIdx = funcIdx
	nf.pc = 0
	nf.nresults = nresults
	nf.oldPC = -1
	if bp.isVararg || th.hookMask != 0 {
		nf.dirty = true
	}
	th.nframe++
	th.noteFrame(th.nframe)
	th.noteStack(max(th.top, base+maxStack))
	return nil
}

func (th *Thread) placeResults(s *State, dst int, res []Value, nresults int) error {
	if nresults < 0 {
		if err := s.ensureStackWithRoots(th, dst+len(res), NilValue(), res); err != nil {
			return err
		}
		stack := th.stackSlice(s.arena)
		copy(stack[dst:dst+len(res)], res)
		th.top = dst + len(res)
		th.noteStack(th.top)
		return nil
	}
	n := min(len(res), nresults)
	if err := s.ensureStackWithRoots(th, dst+nresults+4, NilValue(), res[:n]); err != nil {
		return err
	}
	stack := th.stackSlice(s.arena)
	copy(stack[dst:dst+n], res[:n])
	if n < nresults {
		fillNil(stack[dst+n : dst+nresults])
	}
	th.top = dst + nresults
	th.noteStack(th.top)
	return nil
}

func (th *Thread) placeSingleResult(s *State, dst int, rv Value, nresults int) error {
	if nresults < 0 {
		if err := s.ensureStackWithRoots(th, dst+1, rv, nil); err != nil {
			return err
		}
		th.stackSlice(s.arena)[dst] = rv
		th.top = dst + 1
		th.noteStack(th.top)
		return nil
	}
	if err := s.ensureStackWithRoots(th, dst+nresults+4, rv, nil); err != nil {
		return err
	}
	stack := th.stackSlice(s.arena)
	if nresults > 0 {
		stack[dst] = rv
		if nresults > 1 {
			fillNil(stack[dst+1 : dst+nresults])
		}
	}
	th.top = dst + nresults
	th.noteStack(th.top)
	return nil
}

// IsYieldable reports whether th can currently yield (matching PUC-Rio lua_isyieldable: th.nny == 0).
func (th *Thread) IsYieldable() bool {
	return th.nny == 0
}

// clearDeadRefs clears all stack slots, frame entries, and transient references on a
// completed or closed coroutine while preserving th.hook (faithful to Lua 5.5.1),
// immediately shrinking the coroutine's backing stack and freeing framesRef so
// dead coroutine stacks are reclaimed immediately (including under emergency GC).
func (th *Thread) clearDeadRefs(s *State) {
	th.inHook = false
	th.ftransfer = 0
	th.ntransfer = 0
	a := s.arena
	if th.self != s.mainThreadRef {
		if th.stackRef != arena.NullRef {
			if th.stackLen > 8 {
				if sref, ok := s.tryReallocArenaNoGC(th.stackRef, 0, int(unsafe.Sizeof(Value{})), false); ok {
					arena.SliceFast[Value](a, sref, 0, 1)[0] = NilValue()
					th.stackRef = sref
					th.stackLen = 1
					th.stackGen++
				} else {
					a.Free(th.stackRef)
					th.stackRef = arena.NullRef
					th.stackLen = 0
					th.stackGen++
				}
			} else if th.stackLen > 0 {
				fillNil(th.stackSlice(a))
			}
		}
		if th.framesRef != arena.NullRef {
			a.Free(th.framesRef)
			th.framesRef = arena.NullRef
			th.framesCap = 0
		}
	} else {
		if stack := th.stackSlice(a); len(stack) > 0 {
			fillNil(stack)
		}
		if frames := th.framesSlice(a); len(frames) > 0 {
			clear(frames)
		}
	}
	th.nframe = 0
	th.top = 0
	th.highStack = 0
	th.highFrames = 0
	if th.tbcRef != arena.NullRef {
		a.Free(th.tbcRef)
		th.tbcRef = arena.NullRef
	}
	th.tbcLen = 0
	th.tbcCap = 0
	th.freeYieldVals(a)
	if th.syncCloseRef != arena.NullRef {
		a.Free(th.syncCloseRef)
		th.syncCloseRef = arena.NullRef
	}
	th.syncCloseLen = 0
	th.syncCloseCap = 0
	th.hookYielded = false
	th.setUncaughtErr(s, nil)
}

// clearUnusedRefs clears stack slots above the live frame/TBC/upvalue watermark and
// unused frame entries on an errored dead coroutine while keeping live frames, locals,
// and TBC variables intact for debug.traceback(co), debug.getlocal(co, ...), and
// deferred coroutine.close(co).
func (th *Thread) clearUnusedRefs(s *State) {
	a := s.arena
	frames := th.framesSlice(a)
	if th.nframe < len(frames) {
		clear(frames[th.nframe:])
	}
	liveTop := th.top
	for _, idx := range th.tbcSlice(a) {
		if int(idx)+1 > liveTop {
			liveTop = int(idx) + 1
		}
	}
	if th.openUpval != arena.NullRef {
		lastIdx := int(arena.AsSmall[Upvalue](a, th.openUpval).stackIdx)
		if lastIdx+1 > liveTop {
			liveTop = lastIdx + 1
		}
	}
	stack := th.stackSlice(a)
	if liveTop < len(stack) {
		fillNil(stack[liveTop:])
	}
	th.highStack = liveTop
	th.highFrames = th.nframe
	th.freeYieldVals(a)
	th.hookYielded = false
	th.setUncaughtErr(s, nil)
}

// Status returns the current ThreadStatus of th.
func (th *Thread) Status() ThreadStatus {
	if th == nil {
		return ThreadDead
	}
	return th.status
}

// StatusString returns the Lua 5.5 coroutine.status(co) string.
func (th *Thread) StatusString(s *State) string {
	if th.self == s.curRef {
		return "running"
	}
	switch th.status {
	case ThreadNormal:
		return "normal"
	case ThreadDead:
		return "dead"
	default:
		if th.nframe == 0 && th.status == ThreadOK {
			if th.self == s.mainThreadRef {
				return "dead"
			}
			stack := th.stackSlice(s.arena)
			if len(stack) > 0 && !stack[0].IsNil() {
				return "suspended"
			}
			return "dead"
		}
		return "suspended"
	}
}

// deadError returns the pending failure status and live error value for a dead coroutine
// (matching PUC-Rio ldo.c:112-122, lstate.c:315-326). When failing frames remain on the
// stack, the live stack top slot is the sole source of truth so debug.setlocal mutations
// and GC lifetimes stay exact without retaining a duplicate copy in th.errObj.
func (th *Thread) deadError(s *State) (closeStatus, Value) {
	if th.status != ThreadDead || th.errStatus == closeOK {
		return closeOK, NilValue()
	}
	if th.errStatus == closeErrMem {
		return closeErrMem, StringValue(s.intern.fixedErrorString("not enough memory"))
	}
	if th.errOnStack && th.nframe > 0 && th.top > 0 {
		st := th.stackSlice(s.arena)
		if th.top-1 < len(st) {
			return th.errStatus, st[th.top-1]
		}
	}
	return th.errStatus, th.errObj
}

func (th *Thread) FormatStatusError(s *State) error {
	_, ev := th.deadError(s)
	return fmt.Errorf("%s", s.FormatValue(ev))
}
