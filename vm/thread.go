package vm

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"unsafe"

	"github.com/yuchanns/moelua/compiler"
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

// errContSentinel is returned internally by YieldK / CallK / CallProtectedK to hand a staged
// host continuation back to the active native frame without Go stack recursion.
var errContSentinel = errors.New("moelua: continuation")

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
	finishNone          finishKind = iota
	finishSetReg                   // store 1st return value into caller R[finishReg]
	finishCondJump                 // evaluate truthiness of 1st return value vs finishFlag (for __eq/__lt/__le)
	finishSetDrop                  // ignore return value (for __newindex)
	finishConcat                   // resume multi-operand OP_CONCAT loop
	finishTForCall                 // resume OP_TFORCALL -> OP_TFORLOOP
	finishClose                    // resume closing remaining TBC vars after __close returns
	finishPairs                    // complete pairs() __pairs continuation (normalize to 4 results)
	finishDoFile                   // complete dofile() chunk continuation (forward MULTRET results)
	finishTailReturn               // finish OP_TAILCALL native yield when next insn is not matching OP_RETURN
	finishCallDepth                // release call-depth slot held by flat lua_callk/luaD_call continuation
	finishPendingNative            // frameNative pushed by flat CallK/CallProtectedK awaiting runPendingNativeFrame
	finishHostYield                // suspended frameNative waiting to invoke a host YieldK continuation on resume
	finishHostCall                 // frameNative waiting on a host CallK child call before running continuation
	finishHostPCall                // frameNative waiting on a host CallProtectedK child frame before running continuation
	finishStagedYield              // frameNative holding a staged plain Yield(vals...) before callback returns
	finishStagedYieldK             // frameNative holding a staged YieldK(k, vals...) before callback returns
	finishStagedCallK              // frameNative holding a staged CallK(fn, k, args...) before callback returns
	finishStagedPCallK             // frameNative holding a staged CallProtectedK before callback returns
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
	closeStatus closeStatus // closeOK=normal close, >=closeErrRun=error unwind status (CIST_RECST)
	closeResume uint8       // 0=continue pc, 1=resume OP_RETURN, 2=resume error unwind
	// Debug metadata
	dirty       bool // true if any non-fast-path field was written (cleared lazily on next fast OP_CALL)
	isTailCall  bool
	isHooked    bool // true while a debug hook is inspecting this frame (CIST_HOOKED)
	isFinalizer bool // true when frame is currently running a __gc finalizer (CIST_FIN -> lgc.c:983)
	atCurrentPC bool // true during line/count hook before instruction executes (db.lua:696)
	hookYielded bool // CIST_HOOKYIELD: true after hook yield until resumed instruction clears it (uses 1B pad)
	closeRetSrc int
	closeRetN   int
	oldPC       int // per-frame last traced PC (-1 = fresh frame)
}

func (cf *callFrame) pcallBoolSlot() int {
	if cf.topProtected {
		return cf.funcIdx
	}
	if cf.kind == frameXPCall {
		return cf.base + 2
	}
	return cf.base
}

func (cf *callFrame) pcallCalleeStart() int {
	return cf.pcallBoolSlot() + 1
}

func (cf *callFrame) xpcallErrSlot() int {
	if cf.topProtected {
		return cf.funcIdx
	}
	return cf.base + 1
}

func (cf *callFrame) hasHostCont() bool {
	return cf.kind == frameNative && cf.finish >= finishHostYield && cf.finish <= finishStagedPCallK
}

func (cf *callFrame) isStagedHostCont() bool {
	return cf.kind == frameNative && cf.finish >= finishStagedYield && cf.finish <= finishStagedPCallK
}

// contSlot returns the 1-based index into State.conts (0 = none), reusing the
// concatStart field unused on frameNative without growing callFrame.
func (cf *callFrame) contSlot() int32 {
	return int32(cf.concatStart)
}

func (cf *callFrame) setContSlot(slot int32) {
	cf.concatStart = int(slot)
}

// contGen returns the per-frame continuation generation counter, reusing concatIdx
// (unused on frameNative) so nested CloseScopes independently detect continuation hops.
func (cf *callFrame) contGen() uint32 {
	return uint32(cf.concatIdx)
}

// Thread is a zero-pointer (noscan, ptrdata == 0) Lua 5.5 coroutine / execution thread
// stored in State.arena (ZERO Go goroutines, ZERO Go GC pointer scanning!).
type Thread struct {
	hdr            arena.WorkHeader // 12B: Kind=gcKindThread
	self           arena.ObjRef     // 4B: own ObjRef inside State.arena
	stackRef       arena.ObjRef     // 4B: raw Arena [stackLen]Value + [stackLen]uint16 TBC delta tail
	framesRef      arena.ObjRef     // 4B: raw Arena []callFrame
	openUpval      arena.ObjRef     // 4B: intrusive head of open upvalues (descending stackIdx, lstate.h:openupval)
	deferredStacks arena.ObjRef     // 4B: intrusive head of retired stackRefs awaiting nativeArgsDepth == 0

	stackLen    int
	top         int
	highStack   int // high-water mark of written stack slots since last top-level clear
	framesCap   int
	nframe      int
	highFrames  int          // high-water mark of written frame slots since last top-level clear
	twups       arena.ObjRef // next Thread in State.twups; th.twups == th.self when not in list (lfunc.h:isintwups)
	tbclist     int32        // highest active <close> stack slot index (tbcEmpty == -1 when empty; lfunc.c:tbclist)
	yieldStart  int32        // start stack slot of pending in-stack yield values (0 when none)
	yieldCount  int32        // count of pending in-stack yield values (0 when none)
	errFuncSlot uint32       // 1-based active frameXPCall index (0 = none; mirrors L->errfunc)
	stackGen    uint32       // window generation counter for -tags moeluaregcheck verification

	baseHookCount int
	hookCount     int
	callerRef     arena.ObjRef // 4B: resuming parent Thread ObjRef (NullRef if none)
	callDepthGen  uint32       // active call-depth epoch on this Thread (O(1) invalidation on yield/precover)

	// Number of non-yieldable C/Go calls active on this thread (matching Lua 5.5 L->nny).
	// mainThread starts with nny=1; new coroutines start with nny=0.
	// Grouped with hot native-call flags and CloseScope scalars on cache line 2.
	nny                uint16
	nativeArgsDepth    uint16 // >0 while Go native args slice borrows th.stackRef
	callDepthHeldCount uint16 // total live call-depth slots across frames with callDepthGen == th.callDepthGen
	status             ThreadStatus
	hookMask           HookMask // bit 0=call, 1=ret, 2=line, 3=count
	hookYielded        bool     // true while suspended via CIST_HOOKYIELD (cleared on resumed instruction)
	inHook             bool
	suppressHook       bool        // true inside __gc finalizers (matching L->allowhook = 0 without clobbering hookMask)
	inErrHandler       bool        // true while running xpcall message handler (allows extra frame headroom)
	closing            bool        // true while coroutine.close(co) is actively closing TBC vars on co
	baseFinalizer      bool        // CIST_FIN on bottom frame when nframe == 0 (lgc.c:983)
	errStatus          closeStatus // pending dead-coroutine error status (closeOK when none; mirrors L->status)
	errOnStack         bool        // true when the live dead-coroutine error sits at stack[top-1] (sole source of truth)

	topScopeID    uint64 // innermost active host CloseScope ID on this Thread (0 = none)
	topScopeFrame int32  // nframe of topScopeID
	tbcMetaHead   int32  // 1-based head of active CloseScope slot metadata in State.closeSlots (0 = none)

	errObj      Value          // last error object when dead due to error
	hook        Value          // active Lua debug hook function
	hostHookRef arena.GoHandle // GoRefs handle for Go-level HostHookFunc (NullGoHandle if none)
	// Active hook transfer range on this Thread (matching PUC-Rio lstate.h:L->transferinfo).
	ftransfer        int
	ntransfer        int
	deferredStackLen int32  // Value slot count of head deferredStacks entry (0 when empty)
	framesGen        uint32 // generation counter incremented whenever framesRef reallocates or frees
	closeSelfNCcalls int32  // live nCcalls captured when Thread.Close / coroutine.close targets this running thread
	closeSelfPending bool   // per-thread self-close flag (lstate.c:lua_closethread(L, L) applies only to L)
	compileTracking  bool   // true while LoadReader/CompileReader/customCompiler tracks outer CloseScope on this Thread
	compileScopeID   uint64 // live outer savedScope.id tracked across compile callbacks
	compileScopeFr   int32  // live outer savedScope.frame tracked across compile callbacks
	compileSavedTop  int32  // live outer savedTop clamped when inner CloseScope/CloseSlot shrinks th.top
	compileCloseLvl  int32  // live outer closeLevel clamped when inner CloseScope/CloseSlot shrinks th.top
}

const _ = uint(256 - unsafe.Sizeof(Thread{})) // Thread stays inside the 256 B Arena slab class

func (th *Thread) noteCompileScopeTop() {
	top := int32(th.top)
	if top < th.compileSavedTop {
		th.compileSavedTop = top
	}
	if top < th.compileCloseLvl {
		th.compileCloseLvl = top
	}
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

func (th *Thread) hasHostCont(a *arena.Arena) bool {
	if th.nframe <= 0 || th.framesRef == arena.NullRef {
		return false
	}
	frames := th.framesSlice(a)
	lim := min(th.nframe, len(frames))
	for i := range lim {
		if frames[i].hasHostCont() {
			return true
		}
	}
	return false
}

const (
	defaultFrameCap   = 32
	stackSlotBytes    = int(unsafe.Sizeof(Value{})) + int(unsafe.Sizeof(uint16(0))) // 16B Value + 2B in-stack TBC delta
	defaultStackSlots = 113                                                         // 113*18 = 2034 <= 2048B slab class (> 2.6x Lua BASIC_STACK_SIZE=40)
	tbcEmpty          = -1
	tbcMaxDelta       = math.MaxUint16                             // MAXDELTA (third_party/lua/lfunc.c:166)
	maxStackSlots     = 1_000_000                                  // LUAI_MAXSTACK (third_party/lua/ldo.c:192)
	stackErrSpace     = 200                                        // STACKERRSPACE (third_party/lua/ldo.c:182)
	normalStackLimit  = maxStackSlots + stackSlack                 // max backed stackLen in normal mode
	errorStackLimit   = maxStackSlots + stackErrSpace + stackSlack // backed stackLen at ERRORSTACKSIZE
)

func stackBytesForSlots(slots int) int {
	if slots <= 0 {
		return 0
	}
	return slots * stackSlotBytes
}

func stackSlotsForBytes(bytes, capLimit int) int {
	if bytes <= 0 {
		return 0
	}
	return min(bytes/stackSlotBytes, capLimit)
}

func (s *State) newThread(stackCap, frameCap int) (*Thread, error) {
	return s.newThreadWithRoot(stackCap, frameCap, NilValue())
}

func (s *State) newThreadWithRoot(stackCap, frameCap int, root Value) (*Thread, error) {
	if stackCap < defaultStackSlots {
		stackCap = defaultStackSlots
	}
	if frameCap < 16 {
		frameCap = defaultFrameCap
	}
	var sizes [3]int
	sizes[0] = int(unsafe.Sizeof(Thread{}))
	sizes[1] = stackBytesForSlots(stackCap)
	sizes[2] = frameCap * int(unsafe.Sizeof(callFrame{}))
	for attempt := 0; ; attempt++ {
		goRefsNeed := 0
		if parent := s.cur(); parent != nil && parent.hostHookRef != arena.NullGoHandle {
			goRefsNeed = 1
		}
		tx, err := s.beginReplaceTx(sizes[:], nil, 0, 0, goRefsNeed, root, NilValue(), NilValue(), nil)
		if err != nil {
			return nil, err
		}
		th, err := s.newThreadInTx(&tx, stackCap, frameCap)
		if err == nil {
			tx.Release(&s.mem)
			return th, nil
		}
		if s.retryMemResourceTx(attempt, &tx, root, NilValue(), NilValue(), nil) {
			continue
		}
		return nil, err
	}
}

func (s *State) newThreadInTx(tx *arena.ReserveTx, stackCap, frameCap int) (*Thread, error) {
	ref, err := s.collector.AllocInTx(tx, int(unsafe.Sizeof(Thread{})), gcKindThread)
	if err != nil {
		return nil, s.memError()
	}
	th := arena.AsSmall[Thread](s.arena, ref)
	th.self = ref
	th.twups = ref // not in State.twups (matches lstate.c:preinit_thread L->twups = L)
	th.tbclist = tbcEmpty
	th.status = ThreadOK
	th.errObj = NilValue()
	th.hook = NilValue()
	th.callDepthGen = 1

	sref, err := s.arena.AllocInTx(tx, stackBytesForSlots(stackCap), false)
	if err != nil {
		return nil, s.memError()
	}
	actualCap := stackSlotsForBytes(s.arena.SlotSize(sref), normalStackLimit)
	fillNil(arena.SliceFast[Value](s.arena, sref, 0, actualCap))
	clear(arena.SliceFast[uint16](s.arena, sref, actualCap*int(unsafe.Sizeof(Value{})), actualCap))
	th.stackRef = sref
	th.stackLen = actualCap

	fref, err := s.arena.AllocInTx(tx, frameCap*int(unsafe.Sizeof(callFrame{})), true)
	if err != nil {
		return nil, s.memError()
	}
	th.framesRef = fref
	th.framesCap = frameCap
	// Match PUC-Rio lstate.c:291-294 (lua_newthread): inherit parent thread's hook
	// state, allocating an independent GoRefs handle when parent holds a host hook
	// so parent and child replace/clear/GC hooks independently.
	if parent := s.cur(); parent != nil {
		if parent.hostHookRef != arena.NullGoHandle {
			if raw, ok := s.goRefs.Get(parent.hostHookRef); ok {
				h, herr := s.goRefs.AllocInTx(tx, raw)
				if herr != nil {
					return nil, s.memError()
				}
				th.hostHookRef = h
			}
		}
		th.hook = parent.hook
		th.hookMask = parent.hookMask
		th.baseHookCount = parent.baseHookCount
		th.hookCount = parent.baseHookCount
	}
	return th, nil
}

func (th *Thread) stackSlice(a *arena.Arena) []Value {
	if th.stackRef == arena.NullRef || th.stackLen == 0 {
		return nil
	}
	return arena.SliceFast[Value](a, th.stackRef, 0, th.stackLen)
}

// tbcDeltas returns the co-allocated [stackLen]uint16 in-stack TBC delta chain tail
// stored immediately after the [stackLen]Value array inside th.stackRef.
func (th *Thread) tbcDeltas(a *arena.Arena) []uint16 {
	if th.stackRef == arena.NullRef || th.stackLen == 0 {
		return nil
	}
	return arena.SliceFast[uint16](a, th.stackRef, th.stackLen*int(unsafe.Sizeof(Value{})), th.stackLen)
}

// linkTBC inserts stack slot idx into th's in-stack TBC delta chain, inserting
// zero-delta dummy nodes every tbcMaxDelta (65535) slots (matching lfunc.c:177-182).
func (th *Thread) linkTBC(a *arena.Arena, idx int) {
	deltas := th.tbcDeltas(a)
	head := int(th.tbclist)
	for idx-head > tbcMaxDelta {
		head += tbcMaxDelta
		deltas[head] = 0
	}
	deltas[idx] = uint16(idx - head)
	th.tbclist = int32(idx)
}

// compactFrameTBCAndPayload packs all active TBC slots on the current native frame
// (indices >= base) tightly down to base..base+nTBC-1 followed immediately by the
// staged payload st[slot:slot+count], relinking th.tbclist, syncing any CloseScope
// node slotIdx entries in the same pass, and clearing vacated tail slots.
// Runs strictly in-place with zero Go allocations and protects staged payloads even when a
// Go defer registered TBC resources above slot (lfunc.c:172-182, ldo.c:581-612).
func (th *Thread) compactFrameTBCAndPayload(s *State, base, slot, count int) int {
	a := s.arena
	st := th.stackSlice(a)
	oldTop := max(th.top, slot+count)
	if int(th.tbclist) < base {
		if slot > base {
			if count > 0 {
				copy(st[base:base+count], st[slot:slot+count])
			}
			newTop := base + count
			if end := min(oldTop, len(st)); newTop < end {
				fillNil(st[newTop:end])
			}
			th.top = newTop
			return base
		}
		return slot
	}
	deltas := th.tbcDeltas(a)
	highest := int(th.tbclist)
	lowest := highest
	nTBC := 0
	for idx := highest; idx >= base; idx = prevTBC(deltas, idx) {
		lowest = idx
		nTBC++
	}
	if lowest == base && highest == base+nTBC-1 && highest < slot {
		// All TBC slots are already packed at base..base+nTBC-1: no closeSlotNode slotIdx changed.
		dst := base + nTBC
		if slot > dst {
			if count > 0 {
				copy(st[dst:dst+count], st[slot:slot+count])
			}
			newTop := dst + count
			if end := min(oldTop, len(st)); newTop < end {
				fillNil(st[newTop:end])
			}
			th.top = newTop
			return dst
		}
		return slot
	}
	metaNodeID := int32(0)
	if th.tbcMetaHead != 0 {
		if head := s.closeSlotNodePtr(th.tbcMetaHead); head != nil && int(head.slotIdx) >= base {
			metaNodeID = th.tbcMetaHead
		}
	}
	newIdx := base + nTBC - 1
	syncMeta := func(oldIdx int) {
		if metaNodeID != 0 {
			if node := s.closeSlotNodePtr(metaNodeID); node != nil && int(node.slotIdx) == oldIdx {
				node.slotIdx = int32(newIdx)
				metaNodeID = node.prev
			}
		}
		newIdx--
	}
	payloadEnd := slot + count
	dstAbove := oldTop
	nAbove := 0
	for int(th.tbclist) >= payloadEnd {
		idx := th.popTBC(a)
		syncMeta(idx)
		dstAbove--
		st[dstAbove] = st[idx]
		nAbove++
	}
	dstBelow := slot
	nBelow := 0
	for int(th.tbclist) >= base {
		idx := th.popTBC(a)
		syncMeta(idx)
		dstBelow--
		st[dstBelow] = st[idx]
		nBelow++
	}
	if nAbove > 0 {
		if dstAbove > payloadEnd {
			copy(st[payloadEnd:payloadEnd+nAbove], st[dstAbove:oldTop])
		}
		if count > 0 {
			slices.Reverse(st[slot:payloadEnd])
			slices.Reverse(st[payloadEnd : payloadEnd+nAbove])
			slices.Reverse(st[slot : payloadEnd+nAbove])
		}
	}
	nTotal := nBelow + nAbove
	totalLen := nTotal + count
	srcStart := slot - nBelow
	if srcStart > base && totalLen > 0 {
		copy(st[base:base+totalLen], st[srcStart:srcStart+totalLen])
	}
	newTop := base + totalLen
	if end := min(oldTop, len(st)); newTop < end {
		fillNil(st[newTop:end])
	}
	th.top = newTop
	for i := range nTotal {
		th.linkTBC(a, base+i)
	}
	return base + nTotal
}

// popTBC removes and returns the highest active TBC slot index plus any intervening
// zero-delta dummy nodes (matching lfunc.c:216-223 poptbclist).
func (th *Thread) popTBC(a *arena.Arena) int {
	idx := int(th.tbclist)
	deltas := th.tbcDeltas(a)
	prev := prevTBC(deltas, idx)
	deltas[idx] = 0
	th.tbclist = int32(prev)
	return idx
}

// prevTBC walks from an active TBC slot idx to the previous active TBC slot (skipping
// zero-delta dummy nodes), returning tbcEmpty (-1) at the end of the chain.
func prevTBC(deltas []uint16, idx int) int {
	if idx < 0 || idx >= len(deltas) {
		return tbcEmpty
	}
	d := int(deltas[idx])
	if d <= 0 {
		return tbcEmpty
	}
	prev := idx - d
	for prev >= 0 && deltas[prev] == 0 {
		prev -= tbcMaxDelta
	}
	return prev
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

// pushDeferredStack links a retired stack buffer onto th's intrusive singly-linked
// deferred-free list using the dead TBC delta tail at byte offset oldLen*sizeof(Value),
// requiring zero allocations during both stack growth and GC stack shrinking.
func (th *Thread) pushDeferredStack(a *arena.Arena, oldRef arena.ObjRef, oldLen int) {
	meta := arena.SliceFast[uint32](a, oldRef, oldLen*int(unsafe.Sizeof(Value{})), 2)
	meta[0] = uint32(th.deferredStacks)
	meta[1] = uint32(th.deferredStackLen)
	th.deferredStacks = oldRef
	th.deferredStackLen = int32(oldLen)
}

func deferredStackNext(a *arena.Arena, ref arena.ObjRef, oldLen int) (arena.ObjRef, int) {
	meta := arena.SliceFast[uint32](a, ref, oldLen*int(unsafe.Sizeof(Value{})), 2)
	return arena.ObjRef(meta[0]), int(int32(meta[1]))
}

func (th *Thread) freeDeferredStacks(a *arena.Arena) {
	for ref, n := th.deferredStacks, int(th.deferredStackLen); ref != arena.NullRef; {
		next, nextLen := deferredStackNext(a, ref, n)
		a.Free(ref)
		ref, n = next, nextLen
	}
	th.deferredStacks = arena.NullRef
	th.deferredStackLen = 0
}

func (th *Thread) deferredStacksAuxBytes(a *arena.Arena) int64 {
	var total int64
	for ref, n := th.deferredStacks, int(th.deferredStackLen); ref != arena.NullRef; {
		next, nextLen := deferredStackNext(a, ref, n)
		total += int64(a.SlotSize(ref))
		ref, n = next, nextLen
	}
	return total
}

func (th *Thread) finishYieldPop(s *State, start, count int) {
	if count > 0 {
		th.scrubYieldArgs(s, start-1, count)
	} else if !th.hookYielded && start > 0 {
		th.top = start
	}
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
		ThreadValue(th), extra, NilValue(), args,
	)
	if err != nil {
		return err
	}
	th.framesRef = newRef
	th.framesCap = newCap
	th.framesGen++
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
	return th.ensureStackWithRoots2(s, need, extra, NilValue(), args)
}

func (th *Thread) ensureStackWithRoots2(s *State, need int, extra1, extra2 Value, args []Value) error {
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
		if err := th.growStackToWithRoots(s, errorStackLimit, extra1, extra2, args); err != nil {
			return err
		}
		return fmt.Errorf("stack overflow")
	}
	return th.growStackToWithRoots(s, th.nextStackLen(need), extra1, extra2, args)
}

func (th *Thread) growStackToWithRoots(s *State, newSize int, extra1, extra2 Value, args []Value) error {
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
			stackBytesForSlots(oldLen),
			stackBytesForSlots(newSize),
			false,
			ThreadValue(th), extra1, extra2, args,
		)
	} else {
		newRef, err = s.allocArenaWithRootSlice(
			stackBytesForSlots(newSize),
			false,
			ThreadValue(th), extra1, extra2, args,
		)
	}
	if err != nil {
		return err
	}
	// Adopt the full already-billed Arena slot capacity (capped at normalStackLimit /
	// errorStackLimit) so subsequent frame checks reuse paid-for slots without reallocating.
	actualSize := stackSlotsForBytes(s.arena.SlotSize(newRef), capLimit)
	ns := arena.SliceFast[Value](s.arena, newRef, 0, actualSize)
	newDeltas := arena.SliceFast[uint16](s.arena, newRef, actualSize*int(unsafe.Sizeof(Value{})), actualSize)
	if th.nativeArgsDepth == 0 {
		// Move old deltas from [oldLen*16..oldLen*18) to [actualSize*16..actualSize*16+oldLen*2)
		// BEFORE fillNil(ns[oldLen:]) overwrites bytes starting at oldLen*16 (Go copy is memmove-safe).
		if oldLen > 0 {
			oldDeltas := arena.SliceFast[uint16](s.arena, newRef, oldLen*int(unsafe.Sizeof(Value{})), oldLen)
			copy(newDeltas[:oldLen], oldDeltas)
		}
	} else if oldRef != arena.NullRef && oldLen > 0 {
		copy(ns, arena.SliceFast[Value](s.arena, oldRef, 0, oldLen))
		copy(newDeltas, arena.SliceFast[uint16](s.arena, oldRef, oldLen*int(unsafe.Sizeof(Value{})), oldLen))
	}
	clear(newDeltas[oldLen:])
	fillNil(ns[oldLen:])
	th.stackRef = newRef
	th.stackLen = actualSize
	th.stackGen++
	if th.nativeArgsDepth != 0 && oldRef != arena.NullRef {
		th.pushDeferredStack(s.arena, oldRef, oldLen)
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
	return s.checkGrowStackRooted(th, n, NilValue(), roots)
}

func (s *State) checkGrowStackRooted(th *Thread, n int, extra Value, roots []Value) bool {
	top := max(th.top, 0)
	if n >= 0 && th.stackLen-stackSlack-top > n {
		return true
	}
	if !th.checkStackAt(top, n) {
		return false
	}
	// Dead coroutines shrink stackLen to 1 slot to reclaim memory, and freshly created
	// coroutines start at defaultStackSlots (113 < stackSlack). Mirror PUC-Rio's BASIC_STACK_SIZE (40)
	// so small-arg resumes do not spuriously reallocate a dead or fresh coroutine stack.
	if top+n < 40 && (th.status == ThreadDead || (th.status == ThreadOK && th.nframe == 0 && top+n < th.stackLen)) {
		return true
	}
	return th.growStackToWithRoots(s, th.nextStackLen(top+n), extra, NilValue(), roots) == nil
}

func stackOverflowErr(msg string) error {
	if msg != "" {
		// Match lauxlib.c:390 + lobject.c:603-606: C-string message stops at first NUL.
		return fmt.Errorf("stack overflow (%s)", cStringPrefix(msg))
	}
	return fmt.Errorf("stack overflow")
}

// checkStackErr mirrors PUC-Rio lauxlib.c:luaL_checkstack.
func (th *Thread) checkStackErr(n int64, msg string) error {
	if n < 0 || n > math.MaxInt32 || !th.checkStack(int(n)) {
		return stackOverflowErr(msg)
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
	if int(th.tbclist)+1 > keep {
		keep = int(th.tbclist) + 1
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
		newLen := max(newSlots+stackSlack, defaultStackSlots)
		if newLen < th.stackLen {
			_, newSlot := arena.SizeClassFor(stackBytesForSlots(newLen))
			if newSlot < a.SlotSize(th.stackRef) {
				copyLen := min(keepEnd, th.stackLen)
				var (
					sref         arena.ObjRef
					ok           bool
					oldRef       arena.ObjRef
					oldLen       int
					stagedDeltas bool
				)
				if th.nativeArgsDepth == 0 {
					if th.tbclist < 0 {
						sref, ok = s.tryReallocArenaNoGC(th.stackRef, copyLen*int(unsafe.Sizeof(Value{})), stackBytesForSlots(newLen), false)
					} else if copyLen > 0 && stackBytesForSlots(copyLen) <= th.stackLen*int(unsafe.Sizeof(Value{})) {
						// Stage live TBC deltas immediately after copyLen Values in the dead
						// region [copyLen*16..copyLen*18) so tryReallocArenaNoGC copies both
						// Values and deltas with replace-budget credit (succeeds at full limit).
						oldDeltas := arena.SliceFast[uint16](a, th.stackRef, th.stackLen*int(unsafe.Sizeof(Value{})), copyLen)
						staged := arena.SliceFast[uint16](a, th.stackRef, copyLen*int(unsafe.Sizeof(Value{})), copyLen)
						copy(staged, oldDeltas)
						sref, ok = s.tryReallocArenaNoGC(th.stackRef, stackBytesForSlots(copyLen), stackBytesForSlots(newLen), false)
						if ok {
							stagedDeltas = true
						} else {
							// Restore touched dead Value slots on shrink failure.
							touchedVals := (copyLen*int(unsafe.Sizeof(uint16(0))) + int(unsafe.Sizeof(Value{})) - 1) / int(unsafe.Sizeof(Value{}))
							end := min(copyLen+touchedVals, th.stackLen)
							fillNil(arena.SliceFast[Value](a, th.stackRef, 0, th.stackLen)[copyLen:end])
						}
					}
				} else if sref, ok = s.tryAllocArenaNoGC(stackBytesForSlots(newLen), false); ok {
					oldRef, oldLen = th.stackRef, th.stackLen
					copy(arena.SliceFast[Value](a, sref, 0, copyLen), th.stackSlice(a)[:copyLen])
				}
				if ok {
					actualLen := stackSlotsForBytes(a.SlotSize(sref), normalStackLimit)
					newDeltas := arena.SliceFast[uint16](a, sref, actualLen*int(unsafe.Sizeof(Value{})), actualLen)
					if stagedDeltas {
						copy(newDeltas[:copyLen], arena.SliceFast[uint16](a, sref, copyLen*int(unsafe.Sizeof(Value{})), copyLen))
						clear(newDeltas[copyLen:])
					} else if oldRef != arena.NullRef && th.tbclist >= 0 && copyLen > 0 {
						copy(newDeltas[:copyLen], arena.SliceFast[uint16](a, oldRef, oldLen*int(unsafe.Sizeof(Value{})), copyLen))
						clear(newDeltas[copyLen:])
					} else {
						clear(newDeltas)
					}
					fillNil(arena.SliceFast[Value](a, sref, 0, actualLen)[copyLen:])
					th.stackRef = sref
					th.stackLen = actualLen
					if th.highStack > actualLen {
						th.highStack = actualLen
					}
					th.stackGen++
					if oldRef != arena.NullRef {
						th.pushDeferredStack(a, oldRef, oldLen)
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
				th.framesGen++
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
	if th.nativeArgsDepth == 0 && th.deferredStacks != arena.NullRef {
		return th.finishNativeArgsSlow(s, res)
	}
	return res
}

func cloneValues(src []Value) []Value {
	cp := make([]Value, len(src))
	copy(cp, src)
	return cp
}

// detachIfAliased copies res into an independent Go slice when it overlaps either th's
// live stack (when checkCurrent is true) or any deferred retired stack awaiting
// nativeArgsDepth == 0. Keeps the no-overlap and single-value paths allocation-free.
func (th *Thread) detachIfAliased(a *arena.Arena, res []Value, checkCurrent bool) []Value {
	if len(res) == 0 {
		return res
	}
	if checkCurrent && slicesOverlapValues(res, th.stackSlice(a)) {
		return cloneValues(res)
	}
	if th.deferredStacks != arena.NullRef {
		return th.detachFromDeferred(a, res)
	}
	return res
}

//go:noinline
func (th *Thread) detachFromDeferred(a *arena.Arena, res []Value) []Value {
	for ref, n := th.deferredStacks, int(th.deferredStackLen); ref != arena.NullRef; {
		next, nextLen := deferredStackNext(a, ref, n)
		if slicesOverlapValues(res, arena.SliceFast[Value](a, ref, 0, n)) {
			return cloneValues(res)
		}
		ref, n = next, nextLen
	}
	return res
}

//go:noinline
func (th *Thread) argsInDeferred(a *arena.Arena, minBase int, args []Value) (int, bool) {
	for ref, n := th.deferredStacks, int(th.deferredStackLen); ref != arena.NullRef; {
		next, nextLen := deferredStackNext(a, ref, n)
		if minBase >= 0 && minBase < n {
			if base, ok := sliceSlotBase(args, arena.SliceFast[Value](a, ref, 0, n), minBase); ok {
				return base, true
			}
		}
		ref, n = next, nextLen
	}
	return 0, false
}

// setLocalSlot writes val to live stack slot slotIdx and mirrors the update to any
// deferred retired stack buffers still borrowed by active Go callbacks/continuations.
func (th *Thread) setLocalSlot(a *arena.Arena, slotIdx int, val Value) {
	th.stackSlice(a)[slotIdx] = val
	if th.deferredStacks != arena.NullRef {
		th.mirrorDeferredSlot(a, slotIdx, val)
	}
}

//go:noinline
func (th *Thread) mirrorDeferredSlot(a *arena.Arena, slotIdx int, val Value) {
	for ref, n := th.deferredStacks, int(th.deferredStackLen); ref != arena.NullRef; {
		next, nextLen := deferredStackNext(a, ref, n)
		if slotIdx >= 0 && slotIdx < n {
			arena.SliceFast[Value](a, ref, 0, n)[slotIdx] = val
		}
		ref, n = next, nextLen
	}
}

//go:noinline
func (th *Thread) finishNativeArgsSlow(s *State, res []Value) []Value {
	a := s.arena
	if len(res) > 0 {
		res = th.detachFromDeferred(a, res)
	}
	th.freeDeferredStacks(a)
	return res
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
	if s.allocCanFail() {
		cycles = s.collector.MajorCycles() + s.collector.MinorCycles()
	}
	uvRef, err := s.allocGCWithRoots(int(unsafe.Sizeof(Upvalue{})), gcKindUpvalue, threadRefValue(th.self), pin, NilValue())
	if err != nil {
		s.memExceeded = true
		return nil
	}
	if s.allocCanFail() && s.collector.MajorCycles()+s.collector.MinorCycles() != cycles {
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

// errNonClosableValue is returned internally by markTBC when a non-falsy value lacks __close.
var errNonClosableValue = errors.New("non-closable value")

// checkClosable checks whether v is eligible to be linked into the TBC chain
// (matching lfunc.c:127-135, 174-176): returns (false, nil) for nil/false,
// (false, errNonClosableValue) when __close is missing, and (true, nil) when closable.
func (s *State) checkClosable(v Value) (bool, error) {
	if v.IsFalsy() {
		return false, nil
	}
	if s.getTMByObj(v, TMClose).IsNil() {
		return false, errNonClosableValue
	}
	return true, nil
}

// markTBC marks th.stack[idx] as a <close> to-be-closed variable (OP_TBC / OP_TFORPREP).
// Uses the in-stack TBC delta chain (zero allocation, cannot OOM).
func (th *Thread) markTBC(s *State, idx int) error {
	if idx <= int(th.tbclist) {
		return fmt.Errorf("to-be-closed variable index out of order")
	}
	ok, err := s.checkClosable(th.stackSlice(s.arena)[idx])
	if !ok || err != nil {
		return err
	}
	th.linkTBC(s.arena, idx)
	return nil
}

// hasTBCAtOrAbove reports whether any <close> variable sits at stack index >= level.
func (th *Thread) hasTBCAtOrAbove(level int) bool {
	return int(th.tbclist) >= level
}

// discardTBCAtOrAbove removes pending <close> entries >= level without executing user Lua
// __close callbacks.
func (th *Thread) discardTBCAtOrAbove(s *State, level int) {
	th.closeUpvals(s, level)
	if th.tbcMetaHead != 0 {
		s.freeThreadCloseSlotsAtOrAbove(th, level)
	}
	if int(th.tbclist) < level {
		return
	}
	a := s.arena
	stack := th.stackSlice(a)
	for int(th.tbclist) >= level {
		idx := th.popTBC(a)
		if idx >= 0 && idx < len(stack) {
			stack[idx] = NilValue()
		}
	}
}

// closeStatus mirrors PUC-Rio TStatus error states passed through closing (lfunc.c / ldo.c).
type closeStatus uint8

const (
	closeOK     closeStatus = iota // LUA_OK: normal close (no error)
	closeErrRun                    // LUA_ERRRUN: pass (obj, errVal)
	closeErrMem                    // LUA_ERRMEM: pass (obj, G(L)->memerrmsg), skips xpcall handlers
	closeErrErr                    // LUA_ERRERR: pass (obj, ERRERRMSG), skips xpcall handlers
)

// closeStackMode controls how closeAllSyncMode manages live stack slots around closed TBC vars.
type closeStackMode uint8

const (
	closeTruncate closeStackMode = iota // unwind / OP_CLOSE: place err at idx+1, rewind th.top to level
	closeKeepTop                        // CLOSEKTOP: keep th.top above level on normal close, unwind on error
	closePreserve                       // CloseSlot / partial CloseScope: preserve live non-TBC slots even on error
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
	errVal      Value
	status      closeStatus
	raised      bool
	cause       error
	isCallDepth bool
}

func (r closeSyncResult) hasErr() bool { return r.status >= closeErrRun }

// closeAllSync closes upvalues and all <close> variables >= level synchronously
// (matching PUC-Rio ldo.c:luaD_closeprotected and lfunc.c:prepcallclosemth).
func (th *Thread) closeAllSync(s *State, level int, status closeStatus, errVal Value) closeSyncResult {
	return th.closeAllSyncMode(s, level, status, errVal, closeTruncate)
}

func (th *Thread) closeAllSyncMode(s *State, level int, status closeStatus, errVal Value, mode closeStackMode) closeSyncResult {
	th.closeUpvals(s, level)
	res := closeSyncResult{errVal: errVal, status: status}
	if int(th.tbclist) < level {
		if mode == closeTruncate && th.top > level {
			st := th.stackSlice(s.arena)
			if end := min(th.top, len(st)); level < end {
				fillNil(st[level:end])
			}
			th.top = level
		}
		return res
	}
	prevCurRef := s.curRef
	var prevStatus ThreadStatus
	savedCallerRef := th.callerRef
	if prevCurRef != arena.NullRef && prevCurRef != th.self {
		prevCur := arena.AsSmall[Thread](s.arena, prevCurRef)
		prevStatus = prevCur.status
		prevCur.status = ThreadNormal
		// Anchor the suspended caller directly in th.callerRef (marked by gcTraverseThread)
		// so switching threads during cleanup never depends on growing tempRoots.
		th.callerRef = prevCurRef
	}
	s.curRef = th.self
	savedTop := th.top
	var errPin tempPin
	if mode == closePreserve && res.hasErr() && res.errVal.IsGCObject() {
		errPin = s.pinTempValues(res.errVal, NilValue(), NilValue())
	}
	defer func() {
		errPin.unpin(s)
		if s.collector == nil {
			return
		}
		if th.top > savedTop {
			th.top = savedTop
		}
		s.curRef = prevCurRef
		if prevCurRef != arena.NullRef && prevCurRef != th.self {
			th.callerRef = savedCallerRef
			arena.AsSmall[Thread](s.arena, prevCurRef).status = prevStatus
		}
	}()
	dirtyEnd := 0
	for int(th.tbclist) >= level {
		idx := th.popTBC(s.arena)
		if th.tbcMetaHead != 0 {
			s.freeThreadCloseSlotsAtOrAbove(th, idx)
		}
		stack := th.stackSlice(s.arena)
		obj := stack[idx]
		// Match PUC-Rio lfunc.c:145-162 (prepcallclosemth): in truncate/unwind mode keep
		// closing object in stack[idx] and place the error object at stack[idx+1] (top=idx+2).
		// In closePreserve mode (explicit host CloseSlot / partial CloseScope), never overwrite
		// live caller/continuation values sitting above idx: invoke __close above th.top instead.
		if mode == closePreserve {
			if th.top < idx+1 {
				th.top = idx + 1
			}
		} else if res.hasErr() {
			if res.status == closeErrMem {
				res.errVal = StringValue(s.intern.fixedErrorString("not enough memory"))
			}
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
		} else if mode != closeKeepTop {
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
			if res.status == closeErrMem {
				res.errVal = StringValue(s.intern.fixedErrorString("not enough memory"))
			}
			args = []Value{obj, res.errVal}
		} else {
			args = []Value{obj}
		}
		savedNFrame := th.nframe
		savedCallTop := th.top
		_, err := s.callOnThreadAt(th, th.top, tm, args, false)
		if s.collector == nil || s.closeDeferred {
			res.cause = ErrStateClosed
			return res
		}
		if err == nil && th.closeSelfPending {
			err = errCoroCloseSelf
		}
		if err != nil {
			if errors.Is(err, errYieldSentinel) {
				return res
			}
			unwindCloseCall := func() {
				s.unwindFramesTo(th, savedNFrame)
				if mode == closePreserve {
					th.closeUpvals(s, savedCallTop)
				} else {
					th.closeUpvals(s, level)
				}
				// Preserve any inner <close> variables registered inside __close above savedCallTop
				// so subsequent iterations of this loop still read and close them (lfunc.c:229-241).
				keepTop := savedCallTop
				if topIdx, ok := th.topTBCIndex(); ok && topIdx+1 > keepTop {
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
			if errors.Is(err, errCoroCloseSelf) || th.closeSelfPending {
				unwindCloseCall()
				if th.closing && th.nframe == 0 && th.closeSelfPending {
					// Match lstate.c:158,315-336 (lua_closethread -> luaE_resetthread -> resetCI):
					// re-closing a closing coroutine resets closing status to LUA_OK (nil error).
					s.clearCloseSelf(th)
					errPin.unpin(s)
					res = closeSyncResult{status: closeOK, errVal: NilValue()}
					continue
				}
				if s.cur() == th {
					s.markCloseSelf(th)
				}
				return res
			}
			// Materialize and root error BEFORE unwinding frames so VM errors in __close
			// retain their failing file:line prefix (ldebug.c:luaG_addinfo).
			var (
				closeCause       error
				closeIsCallDepth bool
				closeXPHandled   bool
			)
			if le, ok := err.(*LuaError); ok {
				closeXPHandled = le.xpHandled
				if !le.xpHandled {
					closeCause = le.cause
					closeIsCallDepth = le.isCallDepth
				}
			} else {
				closeCause = err
				closeIsCallDepth = errors.Is(err, compiler.ErrCStackOverflow)
			}
			conv := s.convertRuntimeError(th, err, true)
			if s.collector == nil || s.closeDeferred {
				res.cause = ErrStateClosed
				return res
			}
			if th.closeSelfPending || s.curCloseSelf() {
				unwindCloseCall()
				return res
			}
			res.errVal = conv.val
			res.status = conv.status
			if mode == closePreserve {
				errPin.unpin(s)
				if res.errVal.IsGCObject() {
					errPin = s.pinTempValues(res.errVal, NilValue(), NilValue())
				}
			}
			if conv.status == closeErrRun && !closeXPHandled {
				res.cause = closeCause
				res.isCallDepth = closeIsCallDepth
			} else {
				res.cause = nil
				res.isCallDepth = false
			}
			unwindCloseCall()
			res.raised = !closeXPHandled
			if mode == closePreserve {
				if st := th.stackSlice(s.arena); idx >= 0 && idx < len(st) {
					th.setLocalSlot(s.arena, idx, NilValue())
				}
				if th.top == idx+1 {
					th.top = idx
				}
			}
		} else if mode == closePreserve {
			if st := th.stackSlice(s.arena); idx >= 0 && idx < len(st) {
				th.setLocalSlot(s.arena, idx, NilValue())
			}
			if th.top == idx+1 {
				th.top = idx
			}
		} else if res.status == closeErrRun || res.status == closeErrErr {
			// Match PUC-Rio lfunc.c:156-162 / ldo.c:112-123,1084-1099: re-read live error
			// slot stack[idx+1] after __close returns except on LUA_ERRMEM (which always uses
			// G(L)->memerrmsg until a __close raises a new error).
			if st := th.stackSlice(s.arena); idx+1 < len(st) {
				if curErr := st[idx+1]; curErr != res.errVal {
					res.errVal = curErr
					res.cause = nil
					res.isCallDepth = false
				}
			}
		}
	}
	if mode == closeTruncate || (mode == closeKeepTop && res.hasErr()) {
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
	if fn == hostMsgHandlerVal {
		cf.prevErrFuncSlot = th.errFuncSlot
	}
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
	if cf.finish != finishNone {
		cf = th.popNativeFrameCleanSlow(s, idx)
	}
	th.nframe = idx
	if cf.kind == frameNative && cf.finish == finishNone && cf.callDepthSlots == 0 &&
		!cf.topProtected && !cf.isHooked && !cf.isFinalizer &&
		cf.closeStatus == closeOK && cf.closeResume == 0 &&
		!cf.isTailCall && cf.varargTabRef == arena.NullRef && cf.nextraargs == 0 {
		cf.kind = frameLua
		cf.nativeFn = Value{}
		cf.extraArgs = 0
		cf.concatIdx = 0
		cf.dirty = false
	}
}

//go:noinline
func (th *Thread) popNativeFrameCleanSlow(s *State, idx int) *callFrame {
	cf := &th.framesSlice(s.arena)[idx]
	if cf.isStagedHostCont() {
		s.discardFrameStagedCont(th, idx)
		cf = &th.framesSlice(s.arena)[idx]
	}
	return cf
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
	s.freeThreadContsFrom(th, 0)
	s.freeThreadCloseSlotsAtOrAbove(th, 0)
	th.inHook = false
	th.ftransfer = 0
	th.ntransfer = 0
	a := s.arena
	if th.self != s.mainThreadRef {
		if th.stackRef != arena.NullRef {
			if th.stackLen > 8 && th.nativeArgsDepth == 0 {
				if sref, ok := s.tryReallocArenaNoGC(th.stackRef, 0, stackBytesForSlots(1), false); ok {
					arena.SliceFast[Value](a, sref, 0, 1)[0] = NilValue()
					arena.SliceFast[uint16](a, sref, int(unsafe.Sizeof(Value{})), 1)[0] = 0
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
				clear(th.tbcDeltas(a))
			}
		}
		if th.framesRef != arena.NullRef {
			a.Free(th.framesRef)
			th.framesRef = arena.NullRef
			th.framesCap = 0
			th.framesGen++
		}
	} else {
		if stack := th.stackSlice(a); len(stack) > 0 {
			fillNil(stack)
			clear(th.tbcDeltas(a))
		}
		if frames := th.framesSlice(a); len(frames) > 0 {
			clear(frames)
		}
	}
	th.nframe = 0
	th.top = 0
	th.highStack = 0
	th.highFrames = 0
	th.tbclist = tbcEmpty
	th.yieldStart = 0
	th.yieldCount = 0
	th.clearCloseScope()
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
	if int(th.tbclist)+1 > liveTop {
		liveTop = int(th.tbclist) + 1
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
	th.yieldStart = 0
	th.yieldCount = 0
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

// StatusString returns the Lua 5.5 coroutine.status(co) string (matching lcorolib.c:128-147).
func (th *Thread) StatusString(s *State) string {
	if th.self == s.curRef {
		return "running"
	}
	switch th.status {
	case ThreadNormal:
		return "normal"
	case ThreadDead:
		return "dead"
	case ThreadSuspended:
		return "suspended"
	default: // ThreadOK
		if th.nframe > 0 {
			return "normal"
		}
		if th.self == s.mainThreadRef {
			return "dead"
		}
		if th.top > 0 {
			stack := th.stackSlice(s.arena)
			if len(stack) > 0 && !stack[0].IsNil() {
				return "suspended"
			}
		}
		return "dead"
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
