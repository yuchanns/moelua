package vm

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

// ContFunc is a VM-level continuation invoked after a yieldable YieldK or CallK
// completes on the same active native call frame.
type ContFunc func(s *State, results []Value) ([]Value, error)

// ProtectedContFunc is a VM-level continuation invoked after a yieldable CallProtectedK
// completes (with err == nil and results) or catches a Lua error (with err as *LuaError).
type ProtectedContFunc func(s *State, results []Value, err error) ([]Value, error)

type hostContRunner interface {
	runCont(s *State, results []Value, err error) ([]Value, error)
}

type rawContRunner func(*State, []Value) ([]Value, error)

func (fn rawContRunner) runCont(s *State, results []Value, _ error) ([]Value, error) {
	return fn(s, results)
}

type ownerContRunner[H any] func(H, []Value) ([]Value, error)

func (fn ownerContRunner[H]) runCont(s *State, results []Value, _ error) ([]Value, error) {
	owner, _ := s.owner.(H)
	return fn(owner, results)
}

type rawProtContRunner func(*State, []Value, error) ([]Value, error)

func (fn rawProtContRunner) runCont(s *State, results []Value, err error) ([]Value, error) {
	return fn(s, results, err)
}

type ownerProtContRunner[H any] func(H, []Value, error) ([]Value, error)

func (fn ownerProtContRunner[H]) runCont(s *State, results []Value, err error) ([]Value, error) {
	owner, _ := s.owner.(H)
	return fn(owner, results, err)
}

// contSlot stores per-frame continuation metadata inside State.conts (inline 4-slot
// pool with dynamic metadata-billed overflow reclaimed on idle GC).
type contSlot struct {
	runner       hostContRunner
	msgh         protectedMsgHandler // optional Go MessageHandler for CallProtectedKWithHandler
	errCause     error
	savedScope   savedCloseScope // unclosed CloseScope preserved across YieldK/CallK/CallProtectedK
	errKind      ErrorKind
	errCallDepth bool
	nextFree     int32 // -2 = live, -1 = end of free list, >= 0 = next free slot index
}

type contPool struct {
	slotsBuf    [4]contSlot
	slots       []contSlot
	freeCont    int32 // 0-based head of free contSlot list (-1 = empty)
	activeConts uint32
}

const (
	contSlotLive  int32 = -2
	contPoolBytes       = int64(unsafe.Sizeof(contPool{}))
	contSlotBytes       = int64(unsafe.Sizeof(contSlot{}))
)

// CurrentThread returns the currently executing Thread and whether it is the State's main
// thread (matching PUC-Rio lua_pushthread / coroutine.running). Returns (nil, false) if closed.
func (s *State) CurrentThread() (*Thread, bool) {
	if s == nil || s.IsClosed() {
		return nil, false
	}
	th := s.cur()
	if th == nil {
		return nil, false
	}
	return th, s.isMainThread(th)
}

// MainThread returns the State's main Thread (LUA_RIDX_MAINTHREAD), or nil if closed.
func (s *State) MainThread() *Thread {
	if s == nil || s.IsClosed() {
		return nil
	}
	return s.mainThread()
}

// IsYieldable reports whether the currently executing Thread can yield (matching lua_isyieldable).
func (s *State) IsYieldable() bool {
	if s == nil || s.IsClosed() {
		return false
	}
	th := s.cur()
	return th != nil && th.IsYieldable()
}

func (s *State) hasActiveConts() bool {
	return s.conts != nil && s.conts.activeConts > 0
}

func (s *State) contPoolMetaBytes() int64 {
	if s.conts == nil {
		return 0
	}
	n := contPoolBytes
	if cap(s.conts.slots) > len(s.conts.slotsBuf) {
		n += int64(cap(s.conts.slots)) * contSlotBytes
	}
	return n
}

func (s *State) ensureContPool(r1, r2 Value, extra []Value) (*contPool, error) {
	if s.conts != nil {
		return s.conts, nil
	}
	if err := s.commitMetadataWithRoots(contPoolBytes, r1, r2, extra); err != nil {
		return nil, err
	}
	p := &contPool{freeCont: -1}
	p.slots = p.slotsBuf[:0]
	s.conts = p
	return p, nil
}

func tryTakeFreeContSlot(p *contPool, slot contSlot) (int32, bool) {
	if p.freeCont >= 0 {
		idx := p.freeCont
		p.freeCont = p.slots[idx].nextFree
		p.slots[idx] = slot
		p.activeConts++
		return idx + 1, true
	}
	if len(p.slots) < cap(p.slots) {
		idx := int32(len(p.slots))
		p.slots = p.slots[:idx+1]
		p.slots[idx] = slot
		p.activeConts++
		return idx + 1, true
	}
	return 0, false
}

func (s *State) allocContSlot(slot contSlot, r1, r2 Value, extra []Value) (int32, error) {
	p, err := s.ensureContPool(r1, r2, extra)
	if err != nil {
		return 0, err
	}
	slot.nextFree = contSlotLive
	if id, ok := tryTakeFreeContSlot(p, slot); ok {
		return id, nil
	}
	return s.allocContSlotSlow(p, slot, r1, r2, extra)
}

//go:noinline
func (s *State) allocContSlotSlow(p *contPool, slot contSlot, r1, r2 Value, extra []Value) (int32, error) {
	oldCap := cap(p.slots)
	leavingInline := oldCap == len(p.slotsBuf)
	newCap := max(oldCap*2, len(p.slotsBuf)*2)
	delta := int64(newCap) * contSlotBytes
	if !leavingInline {
		delta = int64(newCap-oldCap) * contSlotBytes
	}
	if err := s.commitMetadataWithRoots(delta, r1, r2, extra); err != nil {
		return 0, err
	}
	if p.freeCont >= 0 || len(p.slots) < cap(p.slots) || cap(p.slots) != oldCap {
		// Emergency GC inside commitMetadataWithRoots freed dead coroutine continuations
		// (possibly shrinking p.slots back to slotsBuf); refund delta and reuse.
		s.mem.AdjustMetadata(-delta)
		if id, ok := tryTakeFreeContSlot(p, slot); ok {
			return id, nil
		}
		return s.allocContSlotSlow(p, slot, r1, r2, extra)
	}
	next := make([]contSlot, len(p.slots)+1, newCap)
	copy(next, p.slots)
	idx := int32(len(p.slots))
	next[idx] = slot
	if leavingInline {
		clear(p.slotsBuf[:])
	}
	p.slots = next
	p.activeConts++
	return idx + 1, nil
}

func (s *State) contSlotPtr(slot int32) *contSlot {
	if slot <= 0 || s.conts == nil {
		return nil
	}
	idx := int(slot - 1)
	if idx >= len(s.conts.slots) || s.conts.slots[idx].nextFree != contSlotLive {
		return nil
	}
	return &s.conts.slots[idx]
}

func (s *State) freeContSlot(slot int32) {
	if slot <= 0 || s.conts == nil {
		return
	}
	p := s.conts
	idx := int(slot - 1)
	if idx >= len(p.slots) || p.slots[idx].nextFree != contSlotLive {
		return
	}
	p.slots[idx] = contSlot{nextFree: p.freeCont}
	p.freeCont = int32(idx)
	if p.activeConts > 0 {
		p.activeConts--
	}
	if p.activeConts == 0 && cap(p.slots) == len(p.slotsBuf) {
		p.slots = p.slotsBuf[:0]
		p.freeCont = -1
	}
}

// shrinkContPool reclaims overflow continuation pool capacity back to the inline buffer
// during GC once no continuations are active, preserving 0-alloc reuse across steady-state
// deep CallK/CallProtectedK chains between GC cycles.
func (s *State) shrinkContPool() {
	p := s.conts
	if p == nil || p.activeConts != 0 {
		return
	}
	if cap(p.slots) > len(p.slotsBuf) {
		oldCap := cap(p.slots)
		p.slots = p.slotsBuf[:0]
		if !s.IsClosed() {
			s.mem.AdjustMetadata(-int64(oldCap) * contSlotBytes)
		}
	} else {
		p.slots = p.slotsBuf[:0]
	}
	p.freeCont = -1
}

func (s *State) takeContSlot(slot int32) (contSlot, bool) {
	ptr := s.contSlotPtr(slot)
	if ptr == nil {
		return contSlot{}, false
	}
	hc := *ptr
	s.freeContSlot(slot)
	return hc, true
}

func (s *State) freeFrameCont(cf *callFrame) {
	if !cf.hasHostCont() {
		return
	}
	if slot := cf.contSlot(); slot > 0 {
		s.freeContSlot(slot)
		cf.setContSlot(0)
	}
	cf.finish = finishNone
}

func (s *State) freeThreadContsFrom(th *Thread, target int) {
	if !s.hasActiveConts() || th == nil || th.framesRef == arena.NullRef {
		return
	}
	if target < 0 {
		target = 0
	}
	if th.nframe <= target {
		return
	}
	frames := th.framesSlice(s.arena)
	lim := min(th.nframe, len(frames))
	for i := lim - 1; i >= target; i-- {
		if cf := &frames[i]; cf.hasHostCont() {
			s.freeFrameCont(cf)
		}
	}
}

// discardFrameStagedCont cleans up an unconsumed staged Yield/YieldK/CallK/CallProtectedK
// owned directly by frames[nfIdx] (without disturbing outer frames during Go defer re-entry).
func (s *State) discardFrameStagedCont(th *Thread, nfIdx int) {
	if th == nil || nfIdx < 0 || nfIdx >= th.nframe || th.framesRef == arena.NullRef {
		return
	}
	cf := &th.framesSlice(s.arena)[nfIdx]
	if !cf.isStagedHostCont() {
		return
	}
	slot := cf.oldTop
	savedTop := cf.closeRetSrc
	if cs := cf.contSlot(); cs > 0 {
		s.freeContSlot(cs)
		cf.setContSlot(0)
	}
	cf.finish = finishNone
	cf.finishFlag = false
	cf.closeRetSrc = 0
	cf.closeRetN = 0
	if th.stackRef != arena.NullRef && savedTop >= 0 {
		clearStart := max(slot, int(th.tbclist)+1)
		if th.top > clearStart {
			stack := th.stackSlice(s.arena)
			if end := min(th.top, len(stack)); clearStart < end {
				fillNil(stack[clearStart:end])
			}
			th.top = max(savedTop, int(th.tbclist)+1)
		}
	}
}

func (s *State) consumeStagedYield(th *Thread, nfIdx int) bool {
	if th == nil || nfIdx < 0 || nfIdx >= th.nframe {
		return false
	}
	cf := &th.framesSlice(s.arena)[nfIdx]
	if cf.finish != finishStagedYield {
		return false
	}
	yStart := cf.oldTop
	yCount := cf.closeRetN
	cf.finish = finishNone
	cf.closeRetSrc = 0
	cf.closeRetN = 0
	if th.tbcMetaHead != 0 {
		s.freeThreadCloseSlotsAtOrAbove(th, cf.base)
	}
	yStart = th.compactFrameTBCAndPayload(s, cf.base, yStart, yCount)
	th.yieldStart = int32(yStart)
	th.yieldCount = int32(yCount)
	return true
}

func (s *State) notYieldableErr(th *Thread) error {
	msg := "attempt to yield across a C-call boundary"
	if s.isMainThread(th) {
		msg = "attempt to yield from outside a coroutine"
	}
	str, err := s.InternKey(msg)
	if err != nil {
		return err
	}
	sv := StringValue(str)
	if gerr := s.gcCheckWithVal(sv); gerr != nil {
		return gerr
	}
	return &LuaError{Val: sv}
}

func (s *State) yieldCheckFrame(hasCont bool, nvals int) (*Thread, int, error) {
	if s == nil || s.IsClosed() {
		return nil, -1, ErrStateClosed
	}
	th := s.cur()
	if th == nil {
		return nil, -1, ErrStateClosed
	}
	if th.inHook && th.nframe > 0 && th.framesSlice(s.arena)[th.nframe-1].isHooked {
		if hasCont {
			return nil, -1, fmt.Errorf("hooks cannot continue after yielding")
		}
		if nvals > 0 {
			return nil, -1, fmt.Errorf("hooks cannot yield values")
		}
		return nil, -1, ErrHookYield
	}
	if !th.IsYieldable() {
		return nil, -1, s.notYieldableErr(th)
	}
	if th.nframe == 0 || th.framesSlice(s.arena)[th.nframe-1].kind != frameNative {
		return nil, -1, fmt.Errorf("moelua: yield requires an active Go callback frame")
	}
	return th, th.nframe - 1, nil
}

func (s *State) contCheckFrame() (*Thread, int, error) {
	if s == nil || s.IsClosed() {
		return nil, -1, ErrStateClosed
	}
	th := s.cur()
	if th == nil {
		return nil, -1, ErrStateClosed
	}
	if th.inHook && th.nframe > 0 && th.framesSlice(s.arena)[th.nframe-1].isHooked {
		return nil, -1, fmt.Errorf("cannot use continuations inside hooks")
	}
	if th.nframe == 0 || th.framesSlice(s.arena)[th.nframe-1].kind != frameNative {
		return nil, -1, fmt.Errorf("moelua: continuations require an active Go callback frame")
	}
	return th, th.nframe - 1, nil
}

// Yield suspends the currently executing yieldable coroutine from an active Go callback,
// yielding vals to the resumer (analogous to PUC-Rio lua_yield). Return the error directly
// from the Go callback; when resumed, the resume arguments become the callback's return values.
func (s *State) Yield(vals ...Value) error {
	return s.stageYield(nil, vals)
}

// YieldK suspends the currently executing yieldable coroutine from an active Go callback,
// yielding vals to the resumer and scheduling k on the same native frame when resumed
// (analogous to PUC-Rio lua_yieldk). If k is nil, behaves like Yield.
func (s *State) YieldK(k ContFunc, vals ...Value) error {
	if k == nil {
		return s.stageYield(nil, vals)
	}
	return s.stageYield(rawContRunner(k), vals)
}

// YieldKOwner is the owner-typed variant of YieldK used by root wrappers such as *moelua.State.
func (s *State) YieldKOwner[H any](k func(H, []Value) ([]Value, error), vals ...Value) error {
	if k == nil {
		return s.stageYield(nil, vals)
	}
	return s.stageYield(ownerContRunner[H](k), vals)
}

func (s *State) stageYield(runner hostContRunner, vals []Value) error {
	hasCont := runner != nil
	th, nfIdx, err := s.yieldCheckFrame(hasCont, len(vals))
	if err != nil {
		return err
	}
	s.discardFrameStagedCont(th, nfIdx)
	var cs int32
	if hasCont {
		cs, err = s.allocContSlot(contSlot{runner: runner}, NilValue(), NilValue(), vals)
		if err != nil {
			return err
		}
	}
	cf := &th.framesSlice(s.arena)[nfIdx]
	savedTop := th.top
	yStart := max(th.top, cf.base, int(th.tbclist)+1)
	if len(vals) > 0 {
		if err := s.ensureStackWithRoots(th, yStart+len(vals), NilValue(), vals); err != nil {
			s.freeContSlot(cs)
			return err
		}
		copy(th.stackSlice(s.arena)[yStart:yStart+len(vals)], vals)
		th.top = yStart + len(vals)
		th.noteStack(th.top)
	}
	cf = &th.framesSlice(s.arena)[nfIdx]
	cf.dirty = true
	cf.oldTop = yStart
	cf.closeRetSrc = savedTop
	cf.closeRetN = len(vals)
	cf.setContSlot(cs)
	th.framesGen++
	if hasCont {
		cf.finish = finishStagedYieldK
		return errContSentinel
	}
	cf.finish = finishStagedYield
	return errYieldSentinel
}

// CallK schedules a yieldable unprotected call to fn(args...) from an active Go callback
// and invokes k with fn's results on the same native frame (analogous to PUC-Rio lua_callk).
// If k is nil, fn's results are forwarded directly as the callback's return values.
// Return the error directly from the Go callback.
func (s *State) CallK(fn Value, k ContFunc, args ...Value) error {
	var r hostContRunner
	if k != nil {
		r = rawContRunner(k)
	}
	return s.stageCallK(fn, r, args)
}

// CallKOwner is the owner-typed variant of CallK used by root wrappers such as *moelua.State.
func (s *State) CallKOwner[H any](fn Value, k func(H, []Value) ([]Value, error), args ...Value) error {
	var r hostContRunner
	if k != nil {
		r = ownerContRunner[H](k)
	}
	return s.stageCallK(fn, r, args)
}

func (s *State) stageCallK(fn Value, runner hostContRunner, args []Value) error {
	th, nfIdx, err := s.contCheckFrame()
	if err != nil {
		return err
	}
	s.discardFrameStagedCont(th, nfIdx)
	var cs int32
	if runner != nil {
		cs, err = s.allocContSlot(contSlot{runner: runner}, fn, NilValue(), args)
		if err != nil {
			return err
		}
	}
	cf := &th.framesSlice(s.arena)[nfIdx]
	savedTop := th.top
	childSlot := max(th.top, cf.base, int(th.tbclist)+1)
	if err := s.ensureStackWithRoots(th, childSlot+1+len(args)+8, fn, args); err != nil {
		s.freeContSlot(cs)
		return err
	}
	st := th.stackSlice(s.arena)
	st[childSlot] = fn
	if len(args) > 0 {
		copy(st[childSlot+1:childSlot+1+len(args)], args)
	}
	th.top = childSlot + 1 + len(args)
	th.noteStack(th.top)
	cf = &th.framesSlice(s.arena)[nfIdx]
	cf.dirty = true
	cf.finish = finishStagedCallK
	cf.oldTop = childSlot
	cf.closeRetSrc = savedTop
	cf.closeRetN = len(args)
	cf.setContSlot(cs)
	th.framesGen++
	return errContSentinel
}

// CallProtectedK schedules a yieldable protected call to fn(args...) with optional Lua
// message handler msgh (pass NilValue for none) from an active Go callback and invokes k
// with either (results, nil) or (nil, *LuaError) on the same native frame (analogous to
// PUC-Rio lua_pcallk). Return the error directly from the Go callback.
func (s *State) CallProtectedK(fn Value, msgh Value, k ProtectedContFunc, args ...Value) error {
	var r hostContRunner
	if k != nil {
		r = rawProtContRunner(k)
	}
	return s.stagePCallK(fn, msgh, nil, r, args)
}

// CallProtectedKOwner is the owner-typed variant of CallProtectedK.
func (s *State) CallProtectedKOwner[H any](fn Value, msgh Value, k func(H, []Value, error) ([]Value, error), args ...Value) error {
	var r hostContRunner
	if k != nil {
		r = ownerProtContRunner[H](k)
	}
	return s.stagePCallK(fn, msgh, nil, r, args)
}

// CallProtectedKWithHandler schedules a yieldable protected call with an optional Go
// MessageHandler and continuation k.
func (s *State) CallProtectedKWithHandler(fn Value, msgh MessageHandler, k ProtectedContFunc, args ...Value) error {
	var h protectedMsgHandler
	if msgh != nil {
		h = rawMsgHandler(msgh)
	}
	var r hostContRunner
	if k != nil {
		r = rawProtContRunner(k)
	}
	return s.stagePCallK(fn, NilValue(), h, r, args)
}

// CallProtectedKWithOwnerHandler is the owner-typed variant of CallProtectedKWithHandler.
func (s *State) CallProtectedKWithOwnerHandler[H any](fn Value, msgh func(H, Value) (Value, error), k func(H, []Value, error) ([]Value, error), args ...Value) error {
	var h protectedMsgHandler
	if msgh != nil {
		h = ownerMsgHandler[H](msgh)
	}
	var r hostContRunner
	if k != nil {
		r = ownerProtContRunner[H](k)
	}
	return s.stagePCallK(fn, NilValue(), h, r, args)
}

func (s *State) stagePCallK(fn Value, msgh Value, goMsgh protectedMsgHandler, runner hostContRunner, args []Value) error {
	if s == nil || s.IsClosed() {
		return ErrStateClosed
	}
	if runner == nil {
		return fmt.Errorf("moelua: CallProtectedK requires a non-nil continuation")
	}
	if goMsgh == nil && !msgh.IsNil() && !msgh.IsFunction() {
		return fmt.Errorf("error handler must be a function (got %s)", s.objTypeName(msgh))
	}
	th, nfIdx, err := s.contCheckFrame()
	if err != nil {
		return err
	}
	s.discardFrameStagedCont(th, nfIdx)
	if goMsgh != nil {
		msgh = hostMsgHandlerVal
	}
	cs, err := s.allocContSlot(contSlot{runner: runner, msgh: goMsgh}, fn, msgh, args)
	if err != nil {
		return err
	}
	isXP := !msgh.IsNil()
	cf := &th.framesSlice(s.arena)[nfIdx]
	savedTop := th.top
	childSlot := max(th.top, cf.base, int(th.tbclist)+1)
	if err := th.ensureStackWithRoots2(s, childSlot+2+len(args)+8, fn, msgh, args); err != nil {
		s.freeContSlot(cs)
		return err
	}
	st := th.stackSlice(s.arena)
	if isXP {
		st[childSlot] = msgh
	} else {
		st[childSlot] = BoolValue(true)
	}
	st[childSlot+1] = fn
	if len(args) > 0 {
		copy(st[childSlot+2:childSlot+2+len(args)], args)
	}
	th.top = childSlot + 2 + len(args)
	th.noteStack(th.top)
	cf = &th.framesSlice(s.arena)[nfIdx]
	cf.dirty = true
	cf.finish = finishStagedPCallK
	cf.finishFlag = isXP
	cf.oldTop = childSlot
	cf.closeRetSrc = savedTop
	cf.closeRetN = 1 + len(args)
	cf.setContSlot(cs)
	th.framesGen++
	return errContSentinel
}

// topProtectedContSlot locates the enclosing finishHostPCall contSlot for a topProtected
// frame at frames[catchIdx], returning nil for synchronous State.CallProtected frames.
func (s *State) topProtectedContSlot(th *Thread, frames []callFrame, catchIdx int) *contSlot {
	if catchIdx > 0 {
		parent := &frames[catchIdx-1]
		if parent.kind == frameNative && parent.finish == finishHostPCall {
			return s.contSlotPtr(parent.contSlot())
		}
	}
	return nil
}

// recordTopProtectedErr stores the error metadata for a caught topProtected frame,
// attaching it to an enclosing finishHostPCall contSlot (coroutine-isolated across yields)
// or to s.protErr* for synchronous State.CallProtected calls.
func (s *State) recordTopProtectedErr(th *Thread, catchIdx int, errStatus closeStatus, origCause error, origCallDepth, xpHandled bool) {
	frames := th.framesSlice(s.arena)
	if catchIdx < 0 || catchIdx >= len(frames) || !frames[catchIdx].topProtected {
		return
	}
	kind := errorKindFromCloseStatus(errStatus)
	var cause error
	var isCallDepth bool
	if !xpHandled && errStatus == closeErrRun {
		cause = origCause
		isCallDepth = origCallDepth
	}
	if hc := s.topProtectedContSlot(th, frames, catchIdx); hc != nil {
		hc.errKind = kind
		hc.errCause = cause
		hc.errCallDepth = isCallDepth
		return
	}
	s.protErrKind = kind
	s.protErrCause = cause
	s.protErrCallDepth = isCallDepth
}

// clearTopProtectedErrCause clears any recorded Go error cause/callDepth metadata for a
// topProtected catch frame when debug.setlocal mutates the live protected error slot.
func (s *State) clearTopProtectedErrCause(th *Thread, catchIdx int) {
	frames := th.framesSlice(s.arena)
	if catchIdx < 0 || catchIdx >= len(frames) || !frames[catchIdx].topProtected {
		return
	}
	if hc := s.topProtectedContSlot(th, frames, catchIdx); hc != nil {
		hc.errCause = nil
		hc.errCallDepth = false
		return
	}
	s.protErrCause = nil
	s.protErrCallDepth = false
}

func (s *State) restoreCallerLuaTop(th *Thread) {
	if th.nframe > 0 {
		if caller := &th.framesSlice(s.arena)[th.nframe-1]; caller.kind == frameLua && caller.clRef != arena.NullRef {
			if end := caller.base + int(s.boundProtoOf(s.frameClosure(caller)).maxStack); th.top < end {
				th.top = end
				th.noteStack(th.top)
			}
		}
	}
}

func (s *State) pushPendingNativeFrame(th *Thread, fn Value, funcIdx, nargs, nresults int, extraDepth uint8) error {
	th.top = funcIdx + 1 + nargs
	th.noteStack(th.top)
	if err := th.pushNativeFrame(s, fn, funcIdx, nresults, extraDepth); err != nil {
		return err
	}
	cf := &th.framesSlice(s.arena)[th.nframe-1]
	cf.finish = finishPendingNative
	cf.oldTop = nargs
	return nil
}

// startHostCont activates a staged YieldK, CallK, or CallProtectedK owned by frames[nfIdx].
// Returns (pushed=true, nil) when control should continue through runThread/prepareLuaFrame,
// or (false, errYieldSentinel / errCoroCloseSelf / err).
//
//go:noinline
func (s *State) startHostCont(th *Thread, nfIdx, entryDepth int, activeScope savedCloseScope) (bool, error) {
	if th == nil || nfIdx < 0 || nfIdx >= th.nframe {
		return false, fmt.Errorf("moelua: invalid continuation frame")
	}
	cf := &th.framesSlice(s.arena)[nfIdx]
	fk := cf.finish
	slot := cf.oldTop
	nargs := cf.closeRetN
	isXP := cf.finishFlag
	cs := cf.contSlot()
	cf.finish = finishNone
	cf.finishFlag = false
	cf.closeRetSrc = 0
	cf.closeRetN = 0
	cf.dirty = true
	cf.concatIdx++

	if activeScope.id != 0 {
		if hc := s.contSlotPtr(cs); hc != nil {
			hc.savedScope = activeScope
		}
	}

	switch fk {
	case finishStagedYieldK:
		slot = th.compactFrameTBCAndPayload(s, cf.base, slot, nargs)
		cf.finish = finishHostYield
		th.yieldStart = int32(slot)
		th.yieldCount = int32(nargs)
		return false, errYieldSentinel

	case finishStagedCallK:
		if cerr := s.acquireFrameCallDepth(th, nfIdx, false); cerr != nil {
			cf.setContSlot(0)
			s.freeContSlot(cs)
			return false, cerr
		}
		cf = &th.framesSlice(s.arena)[nfIdx]
		slot = th.compactFrameTBCAndPayload(s, cf.base, slot, 1+nargs)
		cf.finish = finishHostCall
		cf.oldTop = slot

		childSlot := slot
		fn := th.stackSlice(s.arena)[childSlot]
		var extraDepth uint8
		if !fn.IsClosure() && !fn.IsNative() {
			var rerr error
			fn, nargs, extraDepth, rerr = s.resolveCallChainOnStack(th, childSlot, nargs)
			if s.collector == nil {
				return false, ErrStateClosed
			}
			if rerr != nil {
				rerr = s.handleNativeCallError(th, rerr)
				s.releaseFrameCallDepth(th, nfIdx, false, true)
				s.freeFrameCont(&th.framesSlice(s.arena)[nfIdx])
				return false, rerr
			}
		}
		if fn.IsClosure() {
			cl := s.asClosure(fn)
			if err := th.pushLuaFrame(s, cl, childSlot, nargs, -1); err != nil {
				s.releaseFrameCallDepth(th, nfIdx, false, true)
				s.freeFrameCont(&th.framesSlice(s.arena)[nfIdx])
				return false, err
			}
			if extraDepth != 0 {
				f := &th.framesSlice(s.arena)[th.nframe-1]
				f.extraArgs = extraDepth
				f.dirty = true
			}
			if herr := s.fireLuaCallHook(th, cl); herr != nil {
				if s.collector == nil {
					return false, ErrStateClosed
				}
				return false, herr
			}
			return true, nil
		}
		if intr := s.flatIntrinsicKind(fn); intr != intrNone {
			_, perr := s.dispatchFlatIntrinsic(th, intr, childSlot, nargs, -1, entryDepth, extraDepth)
			if s.collector == nil {
				return false, ErrStateClosed
			}
			if perr != nil {
				if errors.Is(perr, errYieldSentinel) {
					return false, errYieldSentinel
				}
				if errors.Is(perr, errCoroCloseSelf) || th.closeSelfPending {
					return false, errCoroCloseSelf
				}
				perr = s.handleNativeCallError(th, perr)
				if th.nframe > nfIdx {
					s.releaseFrameCallDepth(th, nfIdx, false, true)
					s.freeFrameCont(&th.framesSlice(s.arena)[nfIdx])
				}
				return false, perr
			}
			return true, nil
		}
		// Push native child flat onto th.frames so nested Go->Go CallK runs in O(1) Go stack depth.
		if err := s.pushPendingNativeFrame(th, fn, childSlot, nargs, -1, extraDepth); err != nil {
			s.releaseFrameCallDepth(th, nfIdx, false, true)
			s.freeFrameCont(&th.framesSlice(s.arena)[nfIdx])
			return false, err
		}
		return true, nil

	case finishStagedPCallK:
		slot = th.compactFrameTBCAndPayload(s, cf.base, slot, 1+nargs)
		cf.finish = finishHostPCall
		cf.oldTop = slot
		_, perr := s.pushProtectedCallMode(th, slot, nargs, -1, isXP, entryDepth, true, 0)
		if s.collector == nil {
			return false, ErrStateClosed
		}
		if perr != nil {
			if errors.Is(perr, errYieldSentinel) {
				return false, errYieldSentinel
			}
			if errors.Is(perr, errCoroCloseSelf) || th.closeSelfPending {
				return false, errCoroCloseSelf
			}
			if th.nframe > nfIdx {
				s.freeFrameCont(&th.framesSlice(s.arena)[nfIdx])
			}
			return false, perr
		}
		return true, nil

	default:
		cf.setContSlot(0)
		s.freeContSlot(cs)
		return false, fmt.Errorf("moelua: invalid continuation state")
	}
}

// runPendingNativeFrame executes a flat-pushed native child frame (finishPendingNative)
// directly inside prepareLuaFrame's trampoline loop, avoiding Go recursion on Go->Go CallK/CallProtectedK.
//
//go:noinline
func (s *State) runPendingNativeFrame(th *Thread, entryDepth int) (bool, error) {
	nfIdx := th.nframe - 1
	cf := &th.framesSlice(s.arena)[nfIdx]
	cf.finish = finishNone
	fn := cf.nativeFn
	funcIdx := cf.funcIdx
	nargs := cf.oldTop
	nresults := cf.nresults
	cf.oldTop = 0

	fn, args, savedArgsDepth, err := s.beginNativeFrame(th, fn, funcIdx, nargs)
	if err != nil {
		return false, err
	}
	nf := s.asNative(fn)
	if nf.FastFn != nil {
		rv, pushed, ferr := s.runFastNativeFrame(th, nf, args, savedArgsDepth, funcIdx, entryDepth)
		if ferr != nil {
			return false, ferr
		}
		if pushed {
			return false, nil
		}
		if perr := th.placeSingleResult(s, funcIdx, rv, nresults); perr != nil {
			return false, perr
		}
	} else {
		res, pushed, ferr := s.runMultiNativeFrame(th, nf, args, savedArgsDepth, funcIdx, entryDepth)
		if ferr != nil {
			return false, ferr
		}
		if pushed {
			return false, nil
		}
		if perr := th.placeResults(s, funcIdx, res, nresults); perr != nil {
			return false, perr
		}
	}
	if nresults >= 0 {
		s.restoreCallerLuaTop(th)
	}
	return th.nframe <= entryDepth, nil
}

// finishNativeHostCont drives a staged continuation returned from a native callback inside
// callNativeFrame (returning pushed=true inside the flat loop or running to completion when
// entryDepth < 0 at a direct Go Call boundary).
//
//go:noinline
func (s *State) finishNativeHostCont(th *Thread, funcIdx, nfIdx, entryDepth int, activeScope savedCloseScope) ([]Value, bool, error) {
	runDepth := entryDepth
	if runDepth < 0 {
		runDepth = nfIdx
	}
	pushed, err := s.startHostCont(th, nfIdx, runDepth, activeScope)
	if err != nil {
		return nil, false, err
	}
	if entryDepth >= 0 {
		return nil, pushed, nil
	}
	return s.finishDirectNativeFrames(th, funcIdx, nfIdx, pushed)
}

// finishNativeHostContFast is the single-return FastFn counterpart of finishNativeHostCont.
//
//go:noinline
func (s *State) finishNativeHostContFast(th *Thread, funcIdx, nfIdx, entryDepth int, activeScope savedCloseScope) (Value, bool, error) {
	runDepth := entryDepth
	if runDepth < 0 {
		runDepth = nfIdx
	}
	pushed, err := s.startHostCont(th, nfIdx, runDepth, activeScope)
	if err != nil {
		return NilValue(), false, err
	}
	if entryDepth >= 0 {
		return NilValue(), pushed, nil
	}
	return s.finishDirectNativeFramesFast(th, funcIdx, nfIdx, pushed)
}

// finishHostContReturn completes a frameNative with finishHostCall or finishHostPCall once
// its child call has returned to prepareLuaFrame.
//
//go:noinline
func (s *State) finishHostContReturn(th *Thread, entryDepth int) (bool, error) {
	nfIdx := th.nframe - 1
	cf := &th.framesSlice(s.arena)[nfIdx]
	fk := cf.finish
	childSlot := cf.oldTop
	cs := cf.contSlot()
	cf.finish = finishNone
	cf.setContSlot(0)
	if fk == finishHostCall {
		s.releaseFrameCallDepthSlot(th, cf)
	}
	hc, hasHC := s.takeContSlot(cs)
	st := th.stackSlice(s.arena)

	if fk == finishHostCall && !hasHC {
		// Nil continuation on CallK forwards child results directly as this callback's return.
		got := max(0, th.top-childSlot)
		var out []Value
		if got > 0 {
			out = st[childSlot : childSlot+got : childSlot+got]
		}
		return s.completeHostContResult(th, nfIdx, th.top, out, entryDepth)
	}
	if !hasHC {
		return false, fmt.Errorf("moelua: missing continuation callback")
	}

	var (
		results []Value
		callErr error
	)
	if fk == finishHostPCall {
		nres := th.top - childSlot
		if nres > 0 && st[childSlot].IsFalsy() {
			ev := NilValue()
			if nres > 1 {
				ev = st[childSlot+1]
			}
			// Drop the internal pcall false sentinel so debug.getlocal in Lua called from k
			// sees only the rooted error object (matching lapi.c:1076-1114 lua_pcallk).
			st[childSlot] = ev
			if nres > 1 {
				st[childSlot+1] = NilValue()
			}
			th.top = childSlot + 1
			kind := ErrorRuntime
			if hc.errKind != 0 {
				kind = hc.errKind
			}
			le := &LuaError{
				Val:         ev,
				kind:        kind,
				cause:       hc.errCause,
				isCallDepth: hc.errCallDepth,
			}
			callErr = s.materializeLuaError(le)
		} else {
			// Shift child results down over the internal pcall true sentinel so k's active
			// stack slots match results exactly if k re-enters Lua and inspects debug.getlocal/setlocal.
			got := max(0, nres-1)
			if got > 0 {
				copy(st[childSlot:childSlot+got], st[childSlot+1:childSlot+1+got])
				results = st[childSlot : childSlot+got : childSlot+got]
			}
			if nres > 0 {
				st[childSlot+got] = NilValue()
				th.top = childSlot + got
			}
		}
	} else {
		if got := th.top - childSlot; got > 0 {
			results = st[childSlot : childSlot+got : childSlot+got]
		}
	}
	return s.runHostContCallback(th, nfIdx, &hc, results, callErr, entryDepth)
}

// resumeHostYieldCont resumes a coroutine suspended at a frameNative with finishHostYield
// (created by YieldK), invoking its continuation on the exact same native frame.
//
//go:noinline
func (s *State) resumeHostYieldCont(co, parent *Thread, args []Value, mode resumeMode) (bool, error) {
	nfIdx := co.nframe - 1
	cf := &co.framesSlice(s.arena)[nfIdx]
	argSlot := max(co.top, cf.base, int(co.tbclist)+1)
	if len(args) > 0 {
		if serr := s.ensureStackWithRoots(co, argSlot+len(args), NilValue(), args); serr != nil {
			s.popResumeCallerArgs(parent, mode)
			s.freeFrameCont(&co.framesSlice(s.arena)[nfIdx])
			return false, serr
		}
		copy(co.stackSlice(s.arena)[argSlot:argSlot+len(args)], args)
		co.top = argSlot + len(args)
		co.noteStack(co.top)
	}
	s.popResumeCallerArgs(parent, mode)

	cf = &co.framesSlice(s.arena)[nfIdx]
	cs := cf.contSlot()
	cf.finish = finishNone
	cf.setContSlot(0)
	hc, hasHC := s.takeContSlot(cs)
	if !hasHC {
		return false, fmt.Errorf("moelua: missing continuation callback")
	}

	var resumeSlice []Value
	if len(args) > 0 {
		resumeSlice = co.stackSlice(s.arena)[argSlot : argSlot+len(args) : argSlot+len(args)]
	}
	return s.runHostContCallback(co, nfIdx, &hc, resumeSlice, nil, 0)
}

// runHostContCallback invokes a Go continuation callback on frames[nfIdx] and completes
// its return, TBC closing, HookReturn, or chained Yield/CallK/CallProtectedK.
func (s *State) runHostContCallback(th *Thread, nfIdx int, hc *contSlot, results []Value, callErr error, entryDepth int) (bool, error) {
	if hc == nil || hc.runner == nil {
		return false, fmt.Errorf("moelua: missing continuation callback")
	}
	// Pin the *LuaError snapshot Value across the entire continuation so it stays GC-rooted
	// even if Lua re-entered from k overwrites the live stack slot via debug.setlocal.
	var errPin tempPin
	if le, ok := callErr.(*LuaError); ok && le.Val.IsGCObject() {
		errPin = s.pinTempValues(le.Val, NilValue(), NilValue())
	}
	savedScope := th.saveCloseScope()
	th.restoreCloseScope(hc.savedScope)
	savedArgsDepth := th.nativeArgsDepth
	if len(results) > 0 {
		th.nativeArgsDepth = savedArgsDepth + 1
	}
	res, err := hc.runner.runCont(s, results, callErr)
	if s.collector == nil || s.closeDeferred {
		return false, ErrStateClosed
	}
	errPin.unpin(s)
	if th.nativeArgsDepth > savedArgsDepth {
		res = th.finishNativeArgs(s, res)
	}
	var nextScope savedCloseScope
	if err != nil {
		nextScope = th.takeFrameCloseScope(nfIdx)
	}
	th.restoreCloseScope(savedScope)
	if th.closeSelfPending || errors.Is(err, errCoroCloseSelf) {
		s.discardFrameStagedCont(th, nfIdx)
		return false, errCoroCloseSelf
	}
	if err == errContSentinel || errors.Is(err, errContSentinel) {
		_, cerr := s.startHostCont(th, nfIdx, entryDepth, nextScope)
		if cerr != nil {
			return false, cerr
		}
		return false, nil
	}
	if err == errYieldSentinel || errors.Is(err, errYieldSentinel) {
		s.consumeStagedYield(th, nfIdx)
		return false, errYieldSentinel
	}
	s.discardFrameStagedCont(th, nfIdx)
	if err != nil {
		return false, err
	}
	if s.gcCheckArmed {
		var gerr error
		res, gerr = s.gcStepNativeSlice(th, res)
		if gerr != nil {
			return false, gerr
		}
	}
	return s.completeHostContResult(th, nfIdx, th.top, res, entryDepth)
}

// stageContReturnSlots compacts final continuation results directly to retStart (right
// above any live TBC slots) and clears stale consumed inputs/flags above retStart+len(res).
func (s *State) stageContReturnSlots(th *Thread, retStart, clearEnd int, res []Value) (int, error) {
	if len(res) > 0 && retStart+len(res)+4 > th.stackLen-stackSlack && slicesOverlapValues(res, th.stackSlice(s.arena)) {
		res = cloneValues(res)
	}
	if serr := s.ensureStackWithRoots(th, retStart+len(res)+4, NilValue(), res); serr != nil {
		return 0, serr
	}
	st := th.stackSlice(s.arena)
	oldTop := max(th.top, clearEnd)
	if len(res) > 0 {
		copy(st[retStart:retStart+len(res)], res)
		th.noteStack(retStart + len(res))
	}
	newTop := retStart + len(res)
	if end := min(oldTop, len(st)); newTop < end {
		fillNil(st[newTop:end])
	}
	th.top = newTop
	return newTop, nil
}

func (s *State) completeHostContResult(th *Thread, nfIdx, clearEnd int, res []Value, entryDepth int) (bool, error) {
	cf := &th.framesSlice(s.arena)[nfIdx]
	funcIdx := cf.funcIdx
	base := cf.base
	nresults := cf.nresults
	retStart := max(base, int(th.tbclist)+1)

	if th.hasTBCAtOrAbove(funcIdx + 1) {
		if _, serr := s.stageContReturnSlots(th, retStart, clearEnd, res); serr != nil {
			return false, serr
		}
		cf = &th.framesSlice(s.arena)[nfIdx]
		cf.dirty = true
		cf.closeLevel = funcIdx + 1
		cf.closeStatus = closeOK
		cf.closeResume = 1
		cf.closeRetSrc = retStart
		cf.closeRetN = len(res)
		_, cerr := s.resumeCloseTBC(th, cf, entryDepth)
		if cerr != nil {
			return false, cerr
		}
		if th.nframe > nfIdx {
			return false, nil
		}
		if nresults >= 0 {
			s.restoreCallerLuaTop(th)
		}
		return th.nframe <= entryDepth, nil
	}

	if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
		newTop, serr := s.stageContReturnSlots(th, retStart, clearEnd, res)
		if serr != nil {
			return false, serr
		}
		if herr := s.fireHookTransfer(th, HookReturn, -1, newTop, retStart-base+1, len(res)); herr != nil {
			return false, herr
		}
		if s.collector == nil {
			return false, ErrStateClosed
		}
		clearEnd = max(clearEnd, th.top)
		if len(res) > 0 {
			res = th.stackSlice(s.arena)[retStart : retStart+len(res)]
		}
	}

	oldTop := max(th.top, clearEnd)
	th.popNativeFrameClean(s)
	s.syncCallerOldPC(th)
	need := funcIdx + len(res)
	if nresults >= 0 {
		need = funcIdx + nresults + 4
	}
	if len(res) > 0 && need > th.stackLen-stackSlack && slicesOverlapValues(res, th.stackSlice(s.arena)) {
		res = cloneValues(res)
	}
	if err := th.placeResults(s, funcIdx, res, nresults); err != nil {
		return false, err
	}
	if oldTop > th.top {
		st := th.stackSlice(s.arena)
		if end := min(oldTop, len(st)); th.top < end {
			fillNil(st[th.top:end])
		}
	}
	if nresults >= 0 {
		s.restoreCallerLuaTop(th)
	}
	return th.nframe <= entryDepth, nil
}
