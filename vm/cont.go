package vm

import (
	"errors"
	"fmt"
	"math"

	"github.com/yuchanns/moelua/internal/arena"
)

// ContFunc is a Go continuation invoked after a coroutine resumes from YieldCont,
// CallCont, or PCallCont (analogous to PUC-Rio lua_KFunction).
//
// For YieldCont, results holds the values passed to Resume and err is nil.
// For CallCont, results holds the callee's return values and err is nil (errors unwind
// without invoking the continuation, matching lua_callk).
// For PCallCont, either err is nil with the callee's return values in results, or err is
// the caught *LuaError (after any message handler and <close> cleanup) with results == nil.
type ContFunc func(s *State, results []Value, err error) ([]Value, error)

type hostCont interface {
	callCont(s *State, results []Value, err error) ([]Value, error)
}

type vmCont ContFunc

func (k vmCont) callCont(s *State, results []Value, err error) ([]Value, error) {
	return k(s, results, err)
}

type ownerCont[H any] func(H, []Value, error) ([]Value, error)

func (k ownerCont[H]) callCont(s *State, results []Value, err error) ([]Value, error) {
	owner, _ := s.owner.(H)
	return k(owner, results, err)
}

// hostPCallCont wraps a PCallCont continuation handle in-place via GoRefs.Set when
// yieldable TBC error closing needs to preserve an unreplaced Go error cause without
// allocating an additional GoRefs slot under tight memory limits.
type hostPCallCont struct {
	k           hostCont
	cause       error
	isCallDepth bool
}

func (s *State) yieldBoundaryError(th *Thread) error {
	return s.yieldError(s.isMainThread(th))
}

func (s *State) yieldError(outside bool) error {
	msg := "attempt to yield across a C-call boundary"
	if outside {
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

// inDirectHostHook reports whether execution is directly inside a Go HostHookFunc
// (sharing the hooked frame with isHooked == true, matching PUC-Rio's C hook where
// isLua(L->ci) or CIST_HOOKED holds). Regular Go functions called from a Lua
// debug.sethook (or via hs.Call from a HostHookFunc) run on their own non-hooked
// frameNative with th.nny > 0 and take the normal non-yieldable synchronous path.
func (s *State) inDirectHostHook(th *Thread) bool {
	if !th.inHook {
		return false
	}
	return th.nframe == 0 || th.framesSlice(s.arena)[th.nframe-1].isHooked
}

func (s *State) clearHostContFrame(th *Thread, nfIdx int, releaseDepth bool) {
	if nfIdx >= th.nframe {
		return
	}
	cf := &th.framesSlice(s.arena)[nfIdx]
	cf.finish = finishNone
	cf.oldTop = 0
	cf.concatStart = 0
	cf.concatIdx = 0
	if h := cf.contRef; h != arena.NullGoHandle {
		s.goRefs.Free(h)
		cf.contRef = arena.NullGoHandle
	}
	if releaseDepth {
		s.releaseFrameCallDepth(th, nfIdx, false, true)
	}
}

func (s *State) resumeFrameContAndScope(th *Thread, nfIdx int) (hostCont, error) {
	cf := &th.framesSlice(s.arena)[nfIdx]
	resumedScope := cf.takeContCloseScope(nfIdx)
	k, err := s.takeFrameCont(cf)
	if err != nil {
		return nil, err
	}
	if resumedScope.id != 0 {
		th.restoreCloseScope(resumedScope)
	} else if th.topScopeID != 0 && int(th.topScopeFrame) >= nfIdx+1 {
		th.clearCloseScope()
	}
	return k, nil
}

func (s *State) takeFrameCont(cf *callFrame) (hostCont, error) {
	h := cf.contRef
	cf.contRef = arena.NullGoHandle
	if h == arena.NullGoHandle {
		return nil, fmt.Errorf("missing continuation handle on suspended frame")
	}
	raw, ok := s.goRefs.Get(h)
	s.goRefs.Free(h)
	if !ok || raw == nil {
		return nil, fmt.Errorf("invalid continuation handle on suspended frame")
	}
	switch v := raw.(type) {
	case hostCont:
		return v, nil
	case *hostPCallCont:
		if v != nil && v.k != nil {
			return v.k, nil
		}
	}
	return nil, fmt.Errorf("invalid continuation handle on suspended frame")
}

func (s *State) pcallContFrame(th *Thread, catchIdx int) *callFrame {
	if catchIdx <= 0 || th == nil || s.goRefs == nil {
		return nil
	}
	parentCF := &th.framesSlice(s.arena)[catchIdx-1]
	if parentCF.finish != finishHostPCall || parentCF.contRef == arena.NullGoHandle {
		return nil
	}
	return parentCF
}

func (s *State) setPCallCloseCause(th *Thread, catchIdx int, cause error, isCallDepth bool) {
	parentCF := s.pcallContFrame(th, catchIdx)
	if parentCF == nil {
		return
	}
	raw, ok := s.goRefs.Get(parentCF.contRef)
	if !ok || raw == nil {
		return
	}
	if pc, ok := raw.(*hostPCallCont); ok && pc != nil {
		pc.cause = cause
		pc.isCallDepth = isCallDepth
		return
	}
	if cause == nil && !isCallDepth {
		return
	}
	if k, ok := raw.(hostCont); ok && k != nil {
		s.goRefs.Set(parentCF.contRef, &hostPCallCont{
			k:           k,
			cause:       cause,
			isCallDepth: isCallDepth,
		})
	}
}

func (s *State) takePCallCloseCause(th *Thread, catchIdx int) (error, bool) {
	parentCF := s.pcallContFrame(th, catchIdx)
	if parentCF == nil {
		return nil, false
	}
	if pc, ok := s.goRefs.GetAs[*hostPCallCont](parentCF.contRef); ok && pc != nil {
		cause, isCallDepth := pc.cause, pc.isCallDepth
		pc.cause = nil
		pc.isCallDepth = false
		return cause, isCallDepth
	}
	return nil, false
}

func (s *State) buildProtLuaError(ev Value, kind ErrorKind, cause error, isCallDepth bool) *LuaError {
	if kind == 0 {
		kind = ErrorRuntime
	}
	le := &LuaError{
		Val:         ev,
		cause:       cause,
		kind:        kind,
		isCallDepth: isCallDepth,
	}
	_ = s.materializeLuaError(le)
	return le
}

// On frameNative continuations (finishHostYield / finishHostCall / finishHostPCall),
// concatStart and concatIdx (used exclusively by Lua OP_CONCAT) store the active
// same-frame CloseScope so suspended frames restore it when their continuation resumes.
func (cf *callFrame) saveContCloseScope(th *Thread) {
	if th.hasFrameCloseScope() {
		cf.concatStart = int(th.topScopeID)
		cf.concatIdx = int(th.topScopeBase)
		return
	}
	cf.concatStart = 0
	cf.concatIdx = 0
}

func (cf *callFrame) takeContCloseScope(nfIdx int) savedCloseScope {
	id := uint64(cf.concatStart)
	base := int32(cf.concatIdx)
	cf.concatStart = 0
	cf.concatIdx = 0
	if id == 0 {
		return savedCloseScope{}
	}
	return savedCloseScope{
		id:    id,
		base:  base,
		frame: int32(nfIdx + 1),
	}
}

func (s *State) restoreLuaCallerTop(th *Thread, nres int) {
	if nres < 0 || th.nframe <= 0 {
		return
	}
	if topCF := &th.framesSlice(s.arena)[th.nframe-1]; topCF.kind == frameLua && topCF.clRef != arena.NullRef {
		if end := topCF.base + int(s.boundProtoOf(s.frameClosure(topCF)).maxStack); th.top < end {
			th.top = end
			th.noteStack(th.top)
		}
	}
}

// Yield suspends the currently running yieldable coroutine from a Go callback,
// yielding results to the resumer (analogous to PUC-Rio lua_yield). When resumed,
// the Go callback's frame returns the resume arguments directly to its Lua caller.
// Callers must return the returned ErrYield directly from the Go callback.
func (s *State) Yield(results ...Value) ([]Value, error) {
	return s.yieldCont(results, nil)
}

// YieldCont suspends the currently running yieldable coroutine from a Go callback,
// yielding results to the resumer and scheduling continuation k to run on the same
// live native frame upon resume (analogous to PUC-Rio lua_yieldk). When k == nil,
// YieldCont behaves identically to Yield. Callers must return the returned ErrYield
// directly from the Go callback.
func (s *State) YieldCont(results []Value, k ContFunc) ([]Value, error) {
	var hc hostCont
	if k != nil {
		hc = vmCont(k)
	}
	return s.yieldCont(results, hc)
}

// YieldContOwner is the zero-allocation owner-dispatched counterpart to YieldCont
// used by root wrappers such as *moelua.State independently of SetHost.
func (s *State) YieldContOwner[H any](results []Value, k func(H, []Value, error) ([]Value, error)) ([]Value, error) {
	var hc hostCont
	if k != nil {
		hc = ownerCont[H](k)
	}
	return s.yieldCont(results, hc)
}

func (s *State) yieldCont(results []Value, k hostCont) ([]Value, error) {
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	th := s.cur()
	if th == nil {
		return nil, ErrStateClosed
	}
	if s.closeSelfPending {
		return nil, ErrCloseSelf
	}
	if !th.IsYieldable() {
		return nil, s.yieldBoundaryError(th)
	}
	if s.inDirectHostHook(th) {
		if k != nil {
			return nil, fmt.Errorf("hooks cannot continue after yielding")
		}
		if len(results) != 0 {
			return nil, fmt.Errorf("hooks cannot yield values")
		}
		return nil, ErrHookYield
	}
	if th.nframe == 0 {
		return nil, s.yieldBoundaryError(th)
	}
	nfIdx := th.nframe - 1
	cf := &th.framesSlice(s.arena)[nfIdx]
	if cf.kind != frameNative {
		return nil, s.yieldBoundaryError(th)
	}
	s.pushContBorrowToStack(th)
	var contRef arena.GoHandle
	if k != nil {
		var err error
		contRef, err = s.allocGoRefWithRoots(k, NilValue(), NilValue(), results)
		if err != nil {
			return nil, err
		}
	}
	cf = &th.framesSlice(s.arena)[nfIdx]
	yieldStart := max(cf.base, int(th.tbclist)+1)
	s.discardStagedAtOrAbove(th.self, th.nframe, yieldStart)
	newTop := yieldStart + len(results)
	if err := s.ensureStackWithRoots(th, newTop, NilValue(), results); err != nil {
		if contRef != arena.NullGoHandle {
			s.goRefs.Free(contRef)
		}
		return nil, err
	}
	st := th.stackSlice(s.arena)
	oldTop := th.top
	if len(results) > 0 && &st[yieldStart] != &results[0] {
		copy(st[yieldStart:newTop], results)
	}
	if oldTop > newTop {
		fillNil(st[newTop:min(oldTop, len(st))])
	}
	th.top = newTop
	th.noteStack(newTop)
	th.yieldStart = int32(yieldStart)
	th.yieldCount = int32(len(results))
	if k != nil {
		s.installHostContFrame(th, nfIdx, finishHostYield, contRef, -1)
	}
	return nil, ErrYield
}

func (s *State) installHostContFrame(th *Thread, nfIdx int, finish finishKind, contRef arena.GoHandle, oldTop int) {
	cf := &th.framesSlice(s.arena)[nfIdx]
	if cf.contRef != arena.NullGoHandle {
		s.goRefs.Free(cf.contRef)
	}
	cf.dirty = true
	cf.finish = finish
	if oldTop >= 0 {
		cf.oldTop = oldTop
	}
	cf.contRef = contRef
	cf.saveContCloseScope(th)
}

// CallCont invokes fn(args...) with continuation k (analogous to PUC-Rio lua_callk).
// When called on a yieldable coroutine with k != nil, fn may yield any number of times:
// CallCont returns (nil, ErrYield) and k runs on the same live native frame once fn
// returns. When fn completes without yielding (or on a non-yieldable thread), k runs
// synchronously and CallCont returns k's result. Like lua_callk, CallCont is unprotected
// and consumes the current native frame's argument slots on yieldable coroutines; callers
// must return CallCont's result directly without reading borrowed args afterwards.
func (s *State) CallCont(fn Value, args []Value, k ContFunc) ([]Value, error) {
	var hc hostCont
	if k != nil {
		hc = vmCont(k)
	}
	return s.callCont(fn, args, hc)
}

// CallContOwner is the zero-allocation owner-dispatched counterpart to CallCont
// used by root wrappers such as *moelua.State independently of SetHost.
func (s *State) CallContOwner[H any](fn Value, args []Value, k func(H, []Value, error) ([]Value, error)) ([]Value, error) {
	var hc hostCont
	if k != nil {
		hc = ownerCont[H](k)
	}
	return s.callCont(fn, args, hc)
}

func (s *State) callCont(fn Value, args []Value, k hostCont) ([]Value, error) {
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	th := s.cur()
	if th == nil {
		return nil, ErrStateClosed
	}
	if k != nil && s.inDirectHostHook(th) {
		return nil, fmt.Errorf("cannot use continuations inside hooks")
	}
	if s.closeSelfPending {
		return nil, ErrCloseSelf
	}
	if k == nil || !th.IsYieldable() || th.nframe == 0 || th.framesSlice(s.arena)[th.nframe-1].kind != frameNative {
		res, err := s.callUnprotected(fn, args...)
		if s.IsClosed() {
			return nil, ErrStateClosed
		}
		if err != nil {
			return res, err
		}
		if k == nil {
			if th.hasFrameCloseScopeTBC(s) {
				return s.stageFrameScopeReturn(th, -1, res, fn.IsClosure())
			}
			return res, nil
		}
		return s.invokeHostContRooted(th, k, res, nil)
	}
	nfIdx := th.nframe - 1
	contRef, err := s.allocGoRefWithRoots(k, fn, NilValue(), args)
	if err != nil {
		return nil, err
	}
	cf := &th.framesSlice(s.arena)[nfIdx]
	childSlot := max(cf.base, int(th.tbclist)+1)
	s.discardStagedAtOrAbove(th.self, th.nframe, childSlot)
	need := childSlot + 1 + len(args)
	s.pushContBorrowToStack(th)
	if err := s.ensureStackWithRoots(th, need, fn, args); err != nil {
		s.goRefs.Free(contRef)
		return nil, err
	}
	if cerr := s.acquireFrameCallDepth(th, nfIdx, false); cerr != nil {
		s.goRefs.Free(contRef)
		return nil, cerr
	}
	st := th.stackSlice(s.arena)
	oldTop := th.top
	if len(args) > 0 && &st[childSlot+1] != &args[0] {
		copy(st[childSlot+1:need], args)
	}
	st[childSlot] = fn
	if oldTop > need {
		fillNil(st[need:min(oldTop, len(st))])
	}
	th.top = need
	th.noteStack(need)

	nargs := len(args)
	var extraDepth uint8
	if !fn.IsClosure() && !fn.IsNative() {
		var rerr error
		fn, nargs, extraDepth, rerr = s.resolveCallChainOnStack(th, childSlot, nargs)
		if rerr != nil {
			rerr = s.handleNativeCallError(th, rerr)
			if s.IsClosed() {
				return nil, ErrStateClosed
			}
			s.goRefs.Free(contRef)
			s.releaseFrameCallDepth(th, nfIdx, false, true)
			return nil, rerr
		}
	}

	s.installHostContFrame(th, nfIdx, finishHostCall, contRef, childSlot)

	var pushed bool
	if fn.IsClosure() {
		cl := s.asClosure(fn)
		err = th.pushLuaFrame(s, cl, childSlot, nargs, -1)
		if err == nil {
			if extraDepth != 0 {
				f := &th.framesSlice(s.arena)[th.nframe-1]
				f.extraArgs = extraDepth
				f.dirty = true
			}
			err = s.fireLuaCallHook(th, cl)
			if err == nil {
				pushed = true
			}
		}
	} else if intr := s.flatIntrinsicKind(fn); intr != intrNone {
		pushed, err = s.dispatchFlatIntrinsic(th, intr, childSlot, nargs, -1, nfIdx+1, extraDepth)
	} else {
		if s.asNative(fn).FastFn != nil {
			var rv Value
			rv, pushed, err = s.callNativeFrameFast(th, fn, childSlot, nargs, -1, extraDepth, nfIdx+1)
			if err == nil && !pushed {
				err = th.placeSingleResult(s, childSlot, rv, -1)
			}
		} else {
			var res []Value
			res, pushed, err = s.callNativeFrame(th, fn, childSlot, nargs, -1, extraDepth, nfIdx+1)
			if err == nil && !pushed {
				err = th.placeResults(s, childSlot, res, -1)
			}
		}
	}
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	if err != nil && !errors.Is(err, ErrYield) && !(s.closeSelfPending && errors.Is(err, ErrCloseSelf)) {
		err = s.handleNativeCallError(th, err)
		if s.IsClosed() {
			return nil, ErrStateClosed
		}
	}

	if err == nil && pushed {
		err = s.runThread(th, nfIdx+1)
		if s.IsClosed() {
			return nil, ErrStateClosed
		}
		if uerr := th.takeUncaughtErr(s); uerr != nil {
			err = uerr
		}
		if err == nil && s.closeSelfPending {
			err = ErrCloseSelf
		}
	}

	if err == ErrYield || errors.Is(err, ErrYield) {
		return nil, ErrYield
	}

	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	s.clearHostContFrame(th, nfIdx, true)
	s.pullContBorrowFromStack(th)
	if err != nil {
		return nil, err
	}
	return s.invokeHostContSync(th, nfIdx, childSlot, childSlot, max(0, th.top-childSlot), k, nil)
}

// PCallCont invokes fn(args...) in protected mode with optional Lua message handler msgh
// (pass NilValue for no handler) and continuation k (analogous to PUC-Rio lua_pcallk).
// When called on a yieldable coroutine with k != nil, fn (and any <close> metamethods
// triggered on error) may yield across the protected boundary; PCallCont returns
// (nil, ErrYield) and k runs once fn returns or errors. Self-closing via ErrCloseSelf
// bypasses the protected boundary without calling k (matching luaD_throwbaselevel).
// On yieldable coroutines with k != nil, PCallCont consumes the current native frame's
// argument slots; callers must return PCallCont's result directly.
func (s *State) PCallCont(fn Value, msgh Value, args []Value, k ContFunc) ([]Value, error) {
	var hc hostCont
	if k != nil {
		hc = vmCont(k)
	}
	return s.pcallCont(fn, msgh, args, hc)
}

// PCallContOwner is the zero-allocation owner-dispatched counterpart to PCallCont
// used by root wrappers such as *moelua.State independently of SetHost.
func (s *State) PCallContOwner[H any](fn Value, msgh Value, args []Value, k func(H, []Value, error) ([]Value, error)) ([]Value, error) {
	var hc hostCont
	if k != nil {
		hc = ownerCont[H](k)
	}
	return s.pcallCont(fn, msgh, args, hc)
}

func (s *State) pcallCont(fn Value, msgh Value, args []Value, k hostCont) ([]Value, error) {
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	if !msgh.IsNil() && !msgh.IsFunction() {
		return nil, fmt.Errorf("error handler must be a function (got %s)", s.objTypeName(msgh))
	}
	th := s.cur()
	if th == nil {
		return nil, ErrStateClosed
	}
	if k != nil && s.inDirectHostHook(th) {
		return nil, fmt.Errorf("cannot use continuations inside hooks")
	}
	if s.closeSelfPending {
		return nil, ErrCloseSelf
	}
	if k == nil || !th.IsYieldable() || th.nframe == 0 || th.framesSlice(s.arena)[th.nframe-1].kind != frameNative {
		res, _, _, err := s.callProtected(fn, msgh, nil, protCallMulti, args)
		if s.IsClosed() {
			return nil, ErrStateClosed
		}
		if k == nil {
			if err == nil && th.hasFrameCloseScopeTBC(s) {
				return s.stageFrameScopeReturn(th, -1, res, true)
			}
			return res, err
		}
		if err != nil && s.closeSelfPending {
			return nil, err
		}
		return s.invokeHostContRooted(th, k, res, err)
	}

	nfIdx := th.nframe - 1
	contRef, err := s.allocGoRefWithRoots(k, fn, msgh, args)
	if err != nil {
		return s.invokeHostContRooted(th, k, nil, s.wrapProtectedErr(err))
	}
	cf := &th.framesSlice(s.arena)[nfIdx]
	childSlot := max(cf.base, int(th.tbclist)+1)
	s.discardStagedAtOrAbove(th.self, th.nframe, childSlot)
	need := childSlot + 2 + len(args)
	s.pushContBorrowToStack(th)
	if err := th.ensureStackWithRoots2(s, need, fn, msgh, args); err != nil {
		s.goRefs.Free(contRef)
		return s.invokeHostContRooted(th, k, nil, s.wrapProtectedErr(err))
	}
	isXP := !msgh.IsNil()
	st := th.stackSlice(s.arena)
	oldTop := th.top
	if len(args) > 0 && &st[childSlot+2] != &args[0] {
		copy(st[childSlot+2:need], args)
	}
	st[childSlot+1] = fn
	if isXP {
		st[childSlot] = msgh
	} else {
		st[childSlot] = TrueValue()
	}
	if oldTop > need {
		fillNil(st[need:min(oldTop, len(st))])
	}
	th.top = need
	th.noteStack(need)

	prevProtKind := s.protErrKind
	prevProtCause := s.protErrCause
	prevProtCallDepth := s.protErrCallDepth
	s.protErrKind = 0
	s.protErrCause = nil
	s.protErrCallDepth = false

	s.installHostContFrame(th, nfIdx, finishHostPCall, contRef, childSlot)
	savedInHook := th.inHook

	pushed, err := s.pushProtectedCallMode(th, childSlot, 1+len(args), -1, isXP, nfIdx+1, true, 0)
	if err == nil && pushed {
		err = s.runThread(th, nfIdx+1)
		if !s.IsClosed() {
			if uerr := th.takeUncaughtErr(s); uerr != nil {
				err = uerr
			}
			if err == nil && s.closeSelfPending {
				err = ErrCloseSelf
			}
		}
	}

	if err == ErrYield || errors.Is(err, ErrYield) {
		s.protErrKind = prevProtKind
		s.protErrCause = prevProtCause
		s.protErrCallDepth = prevProtCallDepth
		return nil, ErrYield
	}

	errKind := s.protErrKind
	errCause := s.protErrCause
	errCallDepth := s.protErrCallDepth
	s.protErrKind = prevProtKind
	s.protErrCause = prevProtCause
	s.protErrCallDepth = prevProtCallDepth

	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	s.clearHostContFrame(th, nfIdx, false)
	s.pullContBorrowFromStack(th)

	if err != nil {
		if s.closeSelfPending {
			return nil, ErrCloseSelf
		}
		th.inHook = savedInHook
		s.unwindFramesTo(th, nfIdx+1)
		th.discardTBCAtOrAbove(s, childSlot)
		s.clearHostContTail(th, childSlot, childSlot)
		return s.invokeHostContRooted(th, k, nil, s.wrapProtectedErr(err))
	}

	st = th.stackSlice(s.arena)
	nres := max(0, th.top-childSlot)
	if nres > 0 && st[childSlot].IsFalsy() {
		ev := NilValue()
		if nres > 1 {
			ev = st[childSlot+1]
		}
		le := s.buildProtLuaError(ev, errKind, errCause, errCallDepth)
		return s.invokeHostContSync(th, nfIdx, childSlot, childSlot+1, 0, k, le)
	}
	return s.invokeHostContSync(th, nfIdx, childSlot, childSlot+1, max(0, nres-1), k, nil)
}

func (s *State) clearHostContTail(th *Thread, cleanFrom, restoreTop int) {
	keepEnd := max(cleanFrom, int(th.contProtectTop), int(th.tbclist)+1)
	s.discardStagedAtOrAbove(th.self, th.nframe, keepEnd)
	st := th.stackSlice(s.arena)
	if end := min(th.top, len(st)); keepEnd < end {
		fillNil(st[keepEnd:end])
	}
	th.top = max(restoreTop, int(th.contProtectTop), int(th.tbclist)+1)
}

// pushContBorrowToStack copies Go-side writes in a detached continuation borrowed
// slice (after stack reallocation) onto th's live stack before VM code runs.
func (s *State) pushContBorrowToStack(th *Thread) {
	if s.hasContBorrow {
		s.syncContBorrowIfDetached(th, true)
	}
}

// pullContBorrowFromStack copies live stack updates (e.g. debug.setlocal) back into a
// detached continuation borrowed slice after VM code returns to the continuation's frame.
func (s *State) pullContBorrowFromStack(th *Thread) {
	if s.hasContBorrow {
		s.syncContBorrowIfDetached(th, false)
	}
}

func (s *State) pushContBorrowCur() {
	if s.hasContBorrow {
		s.syncContBorrowCurSlow(true)
	}
}

func (s *State) pullContBorrowCur() {
	if s.hasContBorrow {
		s.syncContBorrowCurSlow(false)
	}
}

//go:noinline
func (s *State) syncContBorrowCurSlow(toStack bool) {
	if th := s.cur(); th != nil {
		s.syncContBorrowIfDetached(th, toStack)
	}
}

//go:noinline
func (s *State) syncContBorrowIfDetached(th *Thread, toStack bool) {
	if th.contBorrowStack != arena.NullRef && th.contBorrowStack != th.stackRef {
		s.syncContBorrowSlow(th, toStack)
	}
}

//go:noinline
func (s *State) syncContBorrowSlow(th *Thread, toStack bool) {
	if int(th.contBorrowFrame) != th.nframe {
		return
	}
	n := int(th.contBorrowLen)
	start := int(th.contBorrowStart)
	if n <= 0 || start < 0 {
		return
	}
	st := th.stackSlice(s.arena)
	if start+n > len(st) {
		return
	}
	old := arena.SliceFast[Value](s.arena, th.contBorrowStack, 0, start+n)[start:]
	if toStack {
		copy(st[start:start+n], old)
	} else {
		copy(old, st[start:start+n])
	}
}

func (s *State) callHostCont(th *Thread, k hostCont, args []Value, argStart int, contErr error, borrowArgs bool) ([]Value, error) {
	savedScope := th.saveCloseScope()
	savedScopeMaxID := s.nextCloseScopeID
	prevProtectTop := th.contProtectTop
	prevMinClosed := th.minClosedScopeID
	s.pushContBorrowToStack(th)
	prevBorrow := th.saveContBorrow()
	prevHasBorrow := s.hasContBorrow
	th.minClosedScopeID = math.MaxUint64
	if borrowArgs && int32(th.top) > th.contProtectTop {
		th.contProtectTop = int32(th.top)
	}
	savedArgsDepth := th.nativeArgsDepth
	if borrowArgs {
		th.nativeArgsDepth = savedArgsDepth + 1
	}
	if borrowArgs && len(args) > 0 {
		th.contBorrowStack = th.stackRef
		th.contBorrowStart = int32(argStart)
		th.contBorrowLen = int32(len(args))
		th.contBorrowFrame = int32(th.nframe)
		s.hasContBorrow = true
	} else {
		th.contBorrowStack = arena.NullRef
	}
	res, err := k.callCont(s, args[:len(args):len(args)], contErr)
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	if err == nil && s.closeSelfPending {
		err = ErrCloseSelf
	}
	if err != nil {
		res = nil
	}
	if borrowArgs && th.nativeArgsDepth > savedArgsDepth {
		res = th.finishNativeArgs(s, res)
	}
	th.restoreContBorrow(prevBorrow)
	s.hasContBorrow = prevHasBorrow
	s.pullContBorrowFromStack(th)
	th.contProtectTop = prevProtectTop
	closedAtOrBelow := savedScope.id != 0 && th.minClosedScopeID <= savedScope.id
	if prevMinClosed != 0 {
		th.minClosedScopeID = min(prevMinClosed, th.minClosedScopeID)
	} else {
		th.minClosedScopeID = 0
	}
	if !closedAtOrBelow {
		th.restoreCloseScope(savedScope)
	}
	s.discardStagedReturnsSince(th.self, th.nframe, savedScopeMaxID)
	if err == ErrYield || errors.Is(err, ErrYield) {
		if !th.IsYieldable() {
			return nil, s.yieldBoundaryError(th)
		}
		return nil, ErrYield
	}
	return res, err
}

// stageFrameScopeReturn keeps host call/continuation return values in a single live
// stack region at max(topScopeBase, contProtectTop, tbclist+1) while same-frame
// to-be-closed resources are pending. Explicit CloseScope.Close / CloseSlot push
// Go-side edits to the live stack before __close and pull live stack mutations
// (debug.setlocal) back into the exclusively owned returned slice afterwards; automatic
// native frame exit reuses the same region in place without double-staging.
func (s *State) stageFrameScopeReturn(th *Thread, cleanFrom int, res []Value, owned bool) ([]Value, error) {
	if len(res) == 1 && cleanFrom < 0 && s.staged.scopeID == 0 {
		stageBase := max(int(th.topScopeBase), int(th.contProtectTop), int(th.tbclist)+1)
		if need := stageBase + 1; need <= th.stackLen-stackSlack {
			if !owned {
				res = []Value{res[0]}
			}
			st := th.stackSlice(s.arena)
			st[stageBase] = res[0]
			if end := min(th.top, len(st)); need < end {
				fillNil(st[need:end])
			}
			th.top = need
			th.noteStack(need)
			s.stageInlineReturn(th, stageBase, res)
			return res, nil
		}
	}
	return s.stageFrameScopeReturnSlow(th, cleanFrom, res, owned)
}

//go:noinline
func (s *State) stageFrameScopeReturnSlow(th *Thread, cleanFrom int, res []Value, owned bool) ([]Value, error) {
	stageBase := max(int(th.topScopeBase), int(th.contProtectTop), int(th.tbclist)+1)
	n := len(res)
	if n == 0 {
		clearFrom := stageBase
		if cleanFrom >= 0 {
			if tbcEnd := max(cleanFrom, int(th.tbclist)+1); tbcEnd < clearFrom {
				clearFrom = tbcEnd
			}
		}
		if s.staged.scopeID != 0 {
			s.clearStagedSlotsBelow(th, th.nframe, th.topScopeID, clearFrom)
			s.discardStagedScope(th.self, th.nframe, th.topScopeID)
		}
		st := th.stackSlice(s.arena)
		if end := min(th.top, len(st)); clearFrom < end {
			fillNil(st[clearFrom:end])
		}
		th.top = clearFrom
		return nil, nil
	}
	need := stageBase + n
	if !owned {
		res = cloneValues(res)
	}
	if need > th.stackLen-stackSlack {
		if err := s.ensureStackWithRoots(th, need, NilValue(), res); err != nil {
			if cleanFrom >= 0 {
				s.clearHostContTail(th, cleanFrom, cleanFrom)
			}
			return nil, err
		}
	}
	if s.staged.scopeID == 0 {
		s.stageInlineReturn(th, stageBase, res)
	} else {
		s.clearStagedSlotsBelow(th, th.nframe, th.topScopeID, stageBase)
		if err := s.setStagedReturn(stagedScopeReturn{
			ptr:     &res[0],
			scopeID: th.topScopeID,
			thRef:   th.self,
			nframe:  int32(th.nframe),
			base:    int32(stageBase),
			n:       int32(len(res)),
		}); err != nil {
			if cleanFrom >= 0 {
				s.clearHostContTail(th, cleanFrom, cleanFrom)
			}
			return nil, err
		}
	}
	st := th.stackSlice(s.arena)
	if n == 1 {
		st[stageBase] = res[0]
	} else {
		copy(st[stageBase:need], res)
	}
	if cleanFrom >= 0 {
		if tbcEnd := max(cleanFrom, int(th.tbclist)+1); tbcEnd < stageBase {
			fillNil(st[tbcEnd:stageBase])
		}
	}
	if end := min(th.top, len(st)); need < end {
		fillNil(st[need:end])
	}
	th.top = need
	th.noteStack(need)
	return res, nil
}

func (s *State) invokeHostContSync(th *Thread, nfIdx, cleanFrom, argStart, argLen int, k hostCont, contErr error) ([]Value, error) {
	var contArgs []Value
	if argLen > 0 {
		contArgs = th.stackSlice(s.arena)[argStart : argStart+argLen]
	}
	res, err := s.callHostCont(th, k, contArgs, argStart, contErr, true)
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	if err == ErrYield {
		return nil, ErrYield
	}
	if err != nil {
		if !s.closeSelfPending && th.nframe == nfIdx+1 {
			s.clearHostContTail(th, cleanFrom, cleanFrom)
		}
		return nil, err
	}
	if th.hasFrameCloseScopeTBC(s) {
		return s.stageFrameScopeReturn(th, cleanFrom, res, false)
	}
	if len(res) == 0 {
		res = nil
	} else {
		st := th.stackSlice(s.arena)
		if slicesOverlapValues(res, st) {
			if th.hookMask&HookMaskRet == 0 && !th.hasFrameCloseScope() && !th.hasTBCAtOrAbove(cleanFrom) && cleanFrom+len(res) <= len(st) {
				if &st[cleanFrom] != &res[0] {
					copy(st[cleanFrom:cleanFrom+len(res)], res)
				}
				newTop := cleanFrom + len(res)
				if end := min(th.top, len(st)); newTop < end {
					fillNil(st[newTop:end])
				}
				th.top = newTop
				th.noteStack(newTop)
				return st[cleanFrom:newTop:newTop], nil
			}
			res = cloneValues(res)
		} else if th.deferredStacks != arena.NullRef {
			res = th.detachFromDeferred(s.arena, res)
		}
	}
	s.clearHostContTail(th, cleanFrom, cleanFrom)
	return res, nil
}

func (s *State) invokeHostContRooted(th *Thread, k hostCont, res []Value, contErr error) ([]Value, error) {
	savedTop := th.top
	entryNFrame := th.nframe
	entryScopeID := th.topScopeID
	slot := max(s.luaFrameTop(th), int(th.contProtectTop), int(th.tbclist)+1)
	needRoot := 0
	var errVal Value
	if contErr != nil {
		var le *LuaError
		if errors.As(contErr, &le) && le.Val.IsGCObject() {
			errVal = le.Val
			needRoot = 1
		}
	} else {
		needRoot = len(res)
	}
	rooted := needRoot > 0
	if rooted {
		if err := s.ensureStackWithRoots(th, slot+needRoot, errVal, res); err != nil {
			return nil, err
		}
		st := th.stackSlice(s.arena)
		if contErr != nil {
			st[slot] = errVal
		} else {
			copy(st[slot:slot+len(res)], res)
		}
		th.top = slot + needRoot
		th.noteStack(th.top)
	}
	var callArgs []Value
	if contErr == nil && len(res) > 0 {
		callArgs = th.stackSlice(s.arena)[slot : slot+len(res)]
	}
	kRes, kErr := s.callHostCont(th, k, callArgs, slot, contErr, rooted)
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	if kErr == ErrYield {
		return nil, ErrYield
	}
	if kErr == nil && th.hasFrameCloseScopeTBC(s) {
		stagedRes, stagedErr := s.stageFrameScopeReturn(th, -1, kRes, false)
		if stagedErr != nil && rooted && !s.closeSelfPending && th.nframe == entryNFrame {
			s.clearHostContTail(th, slot, savedTop)
		}
		return stagedRes, stagedErr
	}
	if kErr == nil {
		kRes = th.detachIfAliased(s.arena, kRes)
	}
	if rooted {
		if kErr == nil || (!s.closeSelfPending && th.nframe == entryNFrame) {
			cleanSlot, restoreTop := slot, savedTop
			if th.topScopeID != entryScopeID && th.nframe == entryNFrame {
				baseTop := max(th.frameBase(s), int(th.contProtectTop), int(th.tbclist)+1)
				if th.hasFrameCloseScope() {
					baseTop = max(baseTop, int(th.topScopeBase))
				}
				if stagedEnd := s.maxFrameStagedEnd(th.self, th.nframe); stagedEnd > baseTop {
					baseTop = stagedEnd
				}
				cleanSlot = min(cleanSlot, baseTop)
				restoreTop = min(restoreTop, baseTop)
			}
			s.clearHostContTail(th, cleanSlot, restoreTop)
		}
	}
	return kRes, kErr
}

// finishHostContReturn completes a suspended finishHostCall or finishHostPCall
// continuation when its child frame finishes inside prepareLuaFrame.
//
//go:noinline
func (s *State) finishHostContReturn(th *Thread, nfIdx int, fk finishKind, childSlot, entryDepth int) (bool, error) {
	cf := &th.framesSlice(s.arena)[nfIdx]
	cf.oldTop = 0
	k, kerr := s.resumeFrameContAndScope(th, nfIdx)
	if kerr != nil {
		return false, kerr
	}

	argStart := max(cf.base, int(th.tbclist)+1)
	st := th.stackSlice(s.arena)
	oldTop := th.top
	nres := max(0, oldTop-childSlot)

	var (
		argLen  int
		keepLen int
		contErr error
	)
	if fk == finishHostPCall {
		errKind := s.protErrKind
		errCause := s.protErrCause
		errCallDepth := s.protErrCallDepth
		s.protErrKind = 0
		s.protErrCause = nil
		s.protErrCallDepth = false
		if nres > 0 && st[childSlot].IsFalsy() {
			ev := NilValue()
			if nres > 1 {
				ev = st[childSlot+1]
			}
			contErr = s.buildProtLuaError(ev, errKind, errCause, errCallDepth)
			st[argStart] = ev
			keepLen = 1
		} else {
			argLen = max(0, nres-1)
			keepLen = argLen
			if argLen > 0 && childSlot+1 != argStart {
				copy(st[argStart:argStart+argLen], st[childSlot+1:childSlot+1+argLen])
			}
		}
	} else {
		argLen = nres
		keepLen = argLen
		if argLen > 0 && childSlot != argStart {
			copy(st[argStart:argStart+argLen], st[childSlot:childSlot+argLen])
		}
	}
	clearFrom := argStart + keepLen
	if clearEnd := min(max(oldTop, childSlot+nres), len(st)); clearFrom < clearEnd {
		fillNil(st[clearFrom:clearEnd])
	}
	th.top = clearFrom
	th.noteStack(clearFrom)

	return s.runHostContOnFrame(th, nfIdx, k, argStart, argLen, contErr, entryDepth)
}

// runHostContOnFrame runs continuation k on the live frameNative at nfIdx and completes
// the native frame's return (GC check, yieldable TBC closing, HookReturn, frame pop, and
// result placement). Used by both YieldCont resume and CallCont/PCallCont completion.
//
//go:noinline
func (s *State) runHostContOnFrame(th *Thread, nfIdx int, k hostCont, argStart, argLen int, contErr error, entryDepth int) (done bool, err error) {
	var contArgs []Value
	if argLen > 0 {
		contArgs = th.stackSlice(s.arena)[argStart : argStart+argLen]
	}
	res, err := s.callHostCont(th, k, contArgs, argStart, contErr, true)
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

	cf := &th.framesSlice(s.arena)[nfIdx]
	funcIdx := cf.funcIdx
	nres := cf.nresults

	if th.hasTBCAtOrAbove(funcIdx + 1) {
		if len(res) == 0 || !slicesOverlapValues(res, th.stackSlice(s.arena)) {
			s.clearHostContTail(th, cf.base, cf.base)
		}
		pushed, cerr := s.startNativeReturnTBC(th, funcIdx, 0, res, NilValue(), false, entryDepth)
		if cerr != nil {
			return false, cerr
		}
		if pushed {
			return false, nil
		}
		s.restoreLuaCallerTop(th, nres)
		return th.nframe <= entryDepth, nil
	}

	if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
		res = th.detachIfAliased(s.arena, res)
		s.clearHostContTail(th, cf.base, cf.base)
		var herr error
		res, herr = s.finishNativeReturnHook(th, funcIdx, 0, res)
		if herr != nil {
			return false, herr
		}
		if s.IsClosed() {
			return false, ErrStateClosed
		}
		if s.closeSelfPending {
			return false, ErrCloseSelf
		}
	}

	th.popNativeFrameClean(s)
	if perr := th.placeResults(s, funcIdx, res, nres); perr != nil {
		return false, perr
	}
	s.restoreLuaCallerTop(th, nres)
	return th.nframe <= entryDepth, nil
}
