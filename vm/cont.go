package vm

import (
	"errors"
	"fmt"

	"github.com/yuchanns/moelua/internal/arena"
)

// ContFunc is invoked when a coroutine resumes after yielding inside YieldCont,
// CallCont, or PCallCont (matching PUC-Rio lua_KFunction).
// status is ErrYield when resuming without error (from YieldCont, CallCont, or PCallCont),
// or ErrRun / ErrMem / ErrErr when PCallCont caught an error after yielding.
type ContFunc func(s *State, status ErrorKind, args []Value) ([]Value, error)

// IsYieldError reports whether err is the coroutine yield sentinel returned
// by Yield, YieldCont, CallCont, or PCallCont.
func IsYieldError(err error) bool {
	return err == errYieldSentinel || errors.Is(err, ErrYielded)
}

// IsYieldable reports whether the current thread can yield (matching lua_isyieldable).
func (s *State) IsYieldable() bool {
	return s.cur().IsYieldable()
}

// CheckStack ensures the active thread has at least extra free stack slots above top
// (matching lua_checkstack). Returns false if extra < 0, exceeds LUAI_MAXSTACK, or OOM.
func (s *State) CheckStack(extra int) bool {
	return s.CheckStackOn(s.cur(), extra)
}

// CheckStackOn ensures th has at least extra free stack slots above top.
func (s *State) CheckStackOn(th *Thread, extra int) bool {
	if extra < 0 || th == nil {
		return false
	}
	limit := maxStackSlots
	if th.inErrHandler {
		limit = errorStackSize
	}
	need := th.top + extra
	if extra > maxStackSlots || need < 0 || need > limit {
		return false
	}
	if need+stackSlack <= th.stackLen {
		return true
	}
	return th.growStack(s, need, limit, true) == nil
}

// checkStackErr matches luaL_checkstack: raises msg if extra exceeds LUAI_MAXSTACK,
// while propagating ErrMem if memory limits reject stack allocation.
func (s *State) checkStackErr(extra int, msg string) error {
	if extra < 0 {
		return s.auxError(msg)
	}
	th := s.cur()
	if th == nil {
		return s.auxError(msg)
	}
	limit := maxStackSlots
	if th.inErrHandler {
		limit = errorStackSize
	}
	need := th.top + extra
	if extra > maxStackSlots || need < 0 || need > limit {
		return s.auxError(msg)
	}
	if need+stackSlack <= th.stackLen {
		return nil
	}
	if err := th.growStack(s, need, limit, true); err != nil {
		if isMemError(err) || isUncatchableErr(err) {
			return err
		}
		return s.auxError(msg)
	}
	return nil
}

// Yield suspends the current coroutine with results (matching lua_yield).
func (s *State) Yield(results ...Value) ([]Value, error) {
	th := s.cur()
	if !th.IsYieldable() {
		if s.isMainThread(th) {
			return nil, s.runError("attempt to yield from outside a coroutine")
		}
		return nil, s.runError("attempt to yield across a C-call boundary")
	}
	if err := th.setYieldVals(s, results); err != nil {
		return nil, s.memError()
	}
	return nil, errYieldSentinel
}

// YieldCont suspends the current coroutine with results and schedules k to run with
// (ErrYield, resumeArgs) when resumed (matching lua_yieldk).
// When k is nil, behaves identically to Yield without allocating a GoRefs handle.
func (s *State) YieldCont(results []Value, k ContFunc) ([]Value, error) {
	th := s.cur()
	if !th.IsYieldable() {
		if s.isMainThread(th) {
			return nil, s.runError("attempt to yield from outside a coroutine")
		}
		return nil, s.runError("attempt to yield across a C-call boundary")
	}
	if k == nil {
		return s.Yield(results...)
	}
	if err := th.setYieldVals(s, results); err != nil {
		return nil, s.memError()
	}
	ci, _, err := s.ensureNativeContFrame(th, NilValue(), NilValue(), nil)
	if err != nil {
		return nil, err
	}
	handle := s.goRefs.Alloc(k)
	cf := &th.framesSlice(s.arena)[ci]
	cf.dirty = true
	cf.contRef = handle
	cf.contFlags |= contFlagYielded
	if th.top < cf.base {
		th.top = cf.base
	}
	return nil, errYieldSentinel
}

// CallCont invokes fn(args...) yieldably with continuation k (matching lua_callk).
// When the callee finishes without yielding (or when the thread is not yieldable / k == nil),
// k is not invoked and zero GoRefs handles are allocated.
// When the callee yields, CallCont returns (nil, ErrYielded); the caller MUST immediately
// return (nil, err). Upon resume completion, k(s, ErrYield, results) is invoked.
func (s *State) CallCont(fn Value, args []Value, k ContFunc) ([]Value, error) {
	res, _, _, err := s.callContInternal(fn, NilValue(), false, args, k)
	if err != nil {
		err = s.materializeLuaError(err)
	}
	return res, err
}

// PCallCont invokes fn(args...) in protected mode with optional message handler errHandler
// and yieldable continuation k (matching lua_pcallk).
//   - Sync success: returns (results, nil)
//   - Sync caught Lua error: returns (nil, *LuaError) with Kind ErrRun / ErrMem / ErrErr
//   - Callee yielded: returns (nil, ErrYielded); upon resume, k(s, status, args) runs
//   - Uncatchable abort / close-self: returns (nil, abortErr)
//
// Zero GoRefs handles are allocated unless the callee actually yields.
func (s *State) PCallCont(fn Value, errHandler Value, args []Value, k ContFunc) ([]Value, error) {
	res, status, errObj, err := s.callContInternal(fn, errHandler, true, args, k)
	if err != nil {
		return nil, err
	}
	if status != ErrOK {
		le := &LuaError{Val: errObj, Kind: status}
		_ = s.materializeLuaError(le)
		return nil, le
	}
	return res, nil
}

func (s *State) ensureNativeContFrame(th *Thread, extra1, extra2 Value, args []Value) (int, bool, error) {
	if th.nframe > 0 && th.framesSlice(s.arena)[th.nframe-1].kind == frameNative {
		return th.nframe - 1, false, nil
	}
	if err := s.ensureFrameCapWithRoots2(th, th.nframe+1, maxFrames+128, extra1, extra2, args); err != nil {
		return -1, false, err
	}
	ci := th.nframe
	th.framesSlice(s.arena)[ci] = callFrame{
		kind:      frameNative,
		base:      th.top,
		funcIdx:   th.top,
		nresults:  -1,
		contFlags: contFlagEphemeral,
		dirty:     true,
	}
	th.nframe++
	th.noteFrame(th.nframe)
	return ci, true, nil
}

func (s *State) liveStackTop(th *Thread) int {
	base := th.top
	if th.nframe > 0 {
		cf := &th.framesSlice(s.arena)[th.nframe-1]
		if cf.kind == frameLua && cf.clRef != arena.NullRef {
			cl := arena.AsSmall[Closure](s.arena, cf.clRef)
			if end := cf.base + int(s.boundProtoOf(cl).maxStack); end > base {
				base = end
			}
		}
	}
	return base
}

func (s *State) callContInternal(fn, msgh Value, protected bool, args []Value, k ContFunc) ([]Value, ErrorKind, Value, error) {
	th := s.cur()
	if k == nil || !th.IsYieldable() {
		if !protected {
			res, err := s.callOnThread(th, fn, args)
			if err != nil {
				return nil, errKindOf(err), NilValue(), err
			}
			return res, ErrOK, NilValue(), nil
		}
		return s.callProtectedModeKind(fn, msgh, !msgh.IsNil(), args, true, NilValue())
	}

	if s.abortErr != nil {
		return nil, ErrRun, NilValue(), s.abortErr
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
	if cerr := s.checkNesting(s.nesting + int(th.cCallFrames) + 1); cerr != nil {
		if protected {
			return nil, errKindOf(cerr), errorToLuaValue(s, cerr), nil
		}
		return nil, errKindOf(cerr), NilValue(), cerr
	}

	hasMsgh := protected && !msgh.IsNil()

	ci, pushedEphemeral, ferr := s.ensureNativeContFrame(th, fn, msgh, args)
	if ferr != nil {
		if protected {
			return nil, errKindOf(ferr), errorToLuaValue(s, ferr), nil
		}
		return nil, errKindOf(ferr), NilValue(), ferr
	}

	savedTop := th.top
	callSlot := s.liveStackTop(th)

	resolvedFn, callArgs, extraDepth, rerr := s.resolveCallable(fn, args)
	if rerr != nil {
		if pushedEphemeral {
			th.popTopFrame(s)
		}
		errVal := errorToLuaValue(s, rerr)
		if protected {
			kind := errKindOf(rerr)
			if hasMsgh && kind == ErrRun {
				hv, hk, uerr := s.callXPCallHandler(th, ci, msgh, errVal)
				if uerr != nil {
					s.abortErr = uerr
					return nil, ErrRun, NilValue(), uerr
				}
				errVal, kind = hv, hk
			}
			return nil, kind, errVal, nil
		}
		return nil, errKindOf(rerr), NilValue(), rerr
	}
	fn = resolvedFn

	if err := s.ensureStackWithRoots2(th, callSlot+1+len(callArgs)+8, fn, msgh, callArgs); err != nil {
		if pushedEphemeral {
			th.popTopFrame(s)
		}
		if protected {
			return nil, errKindOf(err), errorToLuaValue(s, err), nil
		}
		return nil, errKindOf(err), NilValue(), err
	}

	stack := th.stackSlice(s.arena)
	stack[callSlot] = fn
	copy(stack[callSlot+1:callSlot+1+len(callArgs)], callArgs)
	setupEnd := callSlot + 1 + len(callArgs)
	th.top = setupEnd
	th.noteStack(setupEnd)

	cf := &th.framesSlice(s.arena)[ci]
	prevFlags := cf.contFlags
	hadCCallCost := cf.hasCCallCost()
	cf.dirty = true
	cf.contRef = arena.NullGoHandle
	cf.contResStart = int32(callSlot)
	cf.contResCount = 0
	cf.contOldTop = int32(savedTop)
	cf.protErrKind = ErrOK
	cf.contFlags = prevFlags & (contFlagEphemeral | contFlagCCallCost)
	cf.errFunc = NilValue()
	if protected {
		cf.contFlags |= contFlagProtected
		if hasMsgh {
			cf.contFlags |= contFlagHasErrFunc
			cf.errFunc = msgh
		}
		th.pcallDepth++
		if !hadCCallCost {
			th.cCallFrames++
		}
	} else if !hadCCallCost {
		cf.contFlags |= contFlagCCallCost
		th.cCallFrames++
	}

	cleanupSync := func() {
		frames := th.framesSlice(s.arena)
		if ci < len(frames) {
			c := &frames[ci]
			if c.contFlags&contFlagProtected != 0 && th.pcallDepth > 0 {
				th.pcallDepth--
			}
			if !hadCCallCost && c.hasCCallCost() && th.cCallFrames > 0 {
				th.cCallFrames--
			}
			c.contFlags = prevFlags & (contFlagEphemeral | contFlagCCallCost)
			c.contRef = arena.NullGoHandle
			c.protErrKind = ErrOK
			c.errFunc = NilValue()
		}
		if pushedEphemeral {
			th.abortNativeConts(s, ci)
		} else if th.nframe > ci+1 {
			th.abortNativeConts(s, ci+1)
		}
		st := th.stackSlice(s.arena)
		if end := min(max(th.top, setupEnd), len(st)); callSlot < end {
			fillNil(st[callSlot:end])
		}
		th.top = savedTop
	}

	attachOnYield := func() ([]Value, ErrorKind, Value, error) {
		th.framesSlice(s.arena)[ci].contRef = s.goRefs.Alloc(k)
		return nil, ErrYield, NilValue(), errYieldSentinel
	}

	if fn.isClosure() {
		cl := s.asClosure(fn)
		if err := th.pushLuaFrame(s, cl, callSlot, len(callArgs), -1); err != nil {
			if protected {
				kind := errKindOf(err)
				ev := errorToLuaValue(s, err)
				if hasMsgh && kind == ErrRun {
					hv, hk, uerr := s.callXPCallHandler(th, ci, msgh, ev)
					if uerr != nil {
						s.abortErr = uerr
						cleanupSync()
						return nil, ErrRun, NilValue(), uerr
					}
					ev, kind = hv, hk
				}
				cleanupSync()
				return nil, kind, ev, nil
			}
			cleanupSync()
			return nil, errKindOf(err), NilValue(), err
		}
		th.framesSlice(s.arena)[th.nframe-1].extraArgs = extraDepth
		if herr := s.fireLuaCallHook(th, cl, len(callArgs)); herr != nil {
			if IsYieldError(herr) {
				return attachOnYield()
			}
			if errors.Is(herr, errCoroCloseSelf) || isUncatchableErr(herr) {
				cleanupSync()
				return nil, ErrRun, NilValue(), herr
			}
			if !s.handleError(th, ci, herr) {
				if uerr := th.uncaughtErr(s); uerr != nil {
					herr = uerr
					th.setUncaughtErr(s, nil)
				}
				if s.abortErr != nil {
					herr = s.abortErr
				}
				if th.callerRef == arena.NullRef || th.pcallDepth > 0 {
					cleanupSync()
				}
				return nil, errKindOf(herr), NilValue(), herr
			}
		}
		runErr := s.runThread(th, ci)
		if uerr := th.uncaughtErr(s); uerr != nil {
			runErr = uerr
			th.setUncaughtErr(s, nil)
		}
		if runErr == nil && s.abortErr != nil {
			runErr = s.abortErr
		}
		if runErr != nil {
			if IsYieldError(runErr) {
				return attachOnYield()
			}
			if th.callerRef == arena.NullRef || th.pcallDepth > 0 {
				cleanupSync()
			}
			return nil, errKindOf(runErr), NilValue(), runErr
		}
	} else {
		// Callee is a native function: handle flat yieldable intrinsics + general yieldable natives.
		if handled, pushed, ierr := s.tryDispatchYieldableIntrinsic(th, ci, callSlot, len(callArgs), -1, extraDepth, ci); handled {
			if ierr != nil {
				if IsYieldError(ierr) {
					return attachOnYield()
				}
				if errors.Is(ierr, errCoroCloseSelf) || isUncatchableErr(ierr) {
					cleanupSync()
					return nil, ErrRun, NilValue(), ierr
				}
				if !s.handleError(th, ci, ierr) {
					if th.callerRef == arena.NullRef || th.pcallDepth > 0 {
						cleanupSync()
					}
					return nil, errKindOf(ierr), NilValue(), ierr
				}
				pushed = th.nframe > ci+1 || th.framesSlice(s.arena)[ci].finish != finishNone
			}
			if pushed {
				runErr := s.runThread(th, ci)
				if uerr := th.uncaughtErr(s); uerr != nil {
					runErr = uerr
					th.setUncaughtErr(s, nil)
				}
				if runErr == nil && s.abortErr != nil {
					runErr = s.abortErr
				}
				if runErr != nil {
					if IsYieldError(runErr) {
						return attachOnYield()
					}
					if th.callerRef == arena.NullRef || th.pcallDepth > 0 {
						cleanupSync()
					}
					return nil, errKindOf(runErr), NilValue(), runErr
				}
			}
		} else {
			res, callSt, err := s.callNativeHooked(th, fn, nativeCallOpts{
				funcIdx:    callSlot,
				nargs:      len(callArgs),
				extraDepth: extraDepth,
				nresults:   -1,
				entryDepth: ci,
			})
			if err != nil {
				if IsYieldError(err) {
					return attachOnYield()
				}
				if errors.Is(err, errCoroCloseSelf) || isUncatchableErr(err) {
					cleanupSync()
					return nil, ErrRun, NilValue(), err
				}
				if !protected {
					if th.callerRef == arena.NullRef || th.pcallDepth > 0 {
						cleanupSync()
					}
					return nil, errKindOf(err), NilValue(), err
				}
				if !s.handleError(th, ci, err) {
					if uerr := th.uncaughtErr(s); uerr != nil {
						err = uerr
						th.setUncaughtErr(s, nil)
					}
					if s.abortErr != nil {
						err = s.abortErr
					}
					if th.callerRef == arena.NullRef || th.pcallDepth > 0 {
						cleanupSync()
					}
					return nil, errKindOf(err), NilValue(), err
				}
				if th.nframe > ci+1 || th.framesSlice(s.arena)[ci].finish != finishNone {
					runErr := s.runThread(th, ci)
					if uerr := th.uncaughtErr(s); uerr != nil {
						runErr = uerr
						th.setUncaughtErr(s, nil)
					}
					if runErr == nil && s.abortErr != nil {
						runErr = s.abortErr
					}
					if runErr != nil {
						if IsYieldError(runErr) {
							return attachOnYield()
						}
						if th.callerRef == arena.NullRef || th.pcallDepth > 0 {
							cleanupSync()
						}
						return nil, errKindOf(runErr), NilValue(), runErr
					}
				}
			} else if callSt == nativeCallPushed {
				runErr := s.runThread(th, ci)
				if uerr := th.uncaughtErr(s); uerr != nil {
					runErr = uerr
					th.setUncaughtErr(s, nil)
				}
				if runErr == nil && s.abortErr != nil {
					runErr = s.abortErr
				}
				if runErr != nil {
					if IsYieldError(runErr) {
						return attachOnYield()
					}
					if th.callerRef == arena.NullRef || th.pcallDepth > 0 {
						cleanupSync()
					}
					return nil, errKindOf(runErr), NilValue(), runErr
				}
			} else if callSt == nativeCallSync {
				if perr := th.placeResults(s, callSlot, res, -1); perr != nil {
					if protected {
						cleanupSync()
						return nil, errKindOf(perr), errorToLuaValue(s, perr), nil
					}
					cleanupSync()
					return nil, errKindOf(perr), NilValue(), perr
				}
			}
		}
	}

	// Synchronous completion: inspect protErrKind on frames[ci].
	status := th.framesSlice(s.arena)[ci].protErrKind
	if status != ErrOK {
		errVal := NilValue()
		if st := th.stackSlice(s.arena); callSlot < len(st) {
			errVal = st[callSlot]
		}
		cleanupSync()
		return nil, status, errVal, nil
	}

	nres := th.top - callSlot
	var res []Value
	if nres > 0 {
		res = make([]Value, nres)
		copy(res, th.stackSlice(s.arena)[callSlot:callSlot+nres])
	}
	cleanupSync()
	if s.gcNeedsCheck() {
		mark := s.PinTempMark()
		for _, v := range res {
			s.PinTemp(v)
		}
		s.gcCheckStep(th.top)
		s.UnpinTemp(mark)
		if s.abortErr != nil {
			return nil, ErrRun, NilValue(), s.abortErr
		}
	}
	return res, ErrOK, NilValue(), nil
}

// finishNativeContReturn resumes or completes a suspended frameNative at th.frames[th.nframe-1]
// (handling plain Yield, YieldCont, CallCont, PCallCont, and yieldable pairs/__pairs).
// Returns (done=true, nil) when th.nframe reaches entryDepth or hits a synchronous CallCont/PCallCont boundary.
//
//go:noinline
func (s *State) finishNativeContReturn(th *Thread, entryDepth int) (bool, error) {
	ci := th.nframe - 1
	cf := &th.framesSlice(s.arena)[ci]

	// Case 1: yieldable pairs() awaiting __pairs return (lbaselib.c:pairscont -> exactly 4 results).
	if cf.contFlags&contFlagPairs != 0 {
		resSlot := int(cf.contResStart)
		funcIdx := cf.funcIdx
		nresults := cf.nresults
		if err := th.ensureStack(s, resSlot+4+4); err != nil {
			return false, err
		}
		st := th.stackSlice(s.arena)
		got := max(0, th.top-resSlot)
		if got < 4 {
			fillNil(st[resSlot+got : resSlot+4])
		}
		th.top = resSlot + 4
		if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
			cf = &th.framesSlice(s.arena)[ci]
			cf.ftransfer = uint16(resSlot - cf.base + 1)
			cf.ntransfer = 4
			if herr := s.fireHook(th, HookReturn, -1); herr != nil {
				th.popTopFrame(s)
				s.syncCallerOldPC(th)
				return false, herr
			}
		}
		var out [4]Value
		copy(out[:], th.stackSlice(s.arena)[resSlot:resSlot+4])
		th.popTopFrame(s)
		s.syncCallerOldPC(th)
		if perr := th.placeResults(s, funcIdx, out[:], nresults); perr != nil {
			return false, perr
		}
		if nresults >= 0 && th.nframe > 0 {
			s.restoreCallerTop(th, th.framesSlice(s.arena))
		}
		if s.gcNeedsCheck() {
			s.gcCheckStep(th.top)
			if s.abortErr != nil {
				return false, s.abortErr
			}
		}
		return th.nframe <= entryDepth, nil
	}

	// Case 2: synchronous CallCont / PCallCont boundary returning directly to Go caller.
	if cf.contRef == arena.NullGoHandle && cf.contFlags&contFlagYielded == 0 {
		return true, nil
	}

	contRef := cf.contRef
	flags := cf.contFlags
	protKind := cf.protErrKind
	resStart := int(cf.contResStart)
	resCount := int(cf.contResCount)
	oldTop := int(cf.contOldTop)
	funcIdx := cf.funcIdx
	nresults := cf.nresults

	var cont ContFunc
	if contRef != arena.NullGoHandle {
		cont, _ = s.goRefs.GetAs[ContFunc](contRef)
		s.goRefs.Free(contRef)
	}
	cf.contRef = arena.NullGoHandle
	cf.contFlags = flags & contFlagEphemeral
	cf.protErrKind = ErrOK
	cf.errFunc = NilValue()
	if flags&contFlagProtected != 0 && th.pcallDepth > 0 {
		th.pcallDepth--
	}
	if (flags&contFlagProtected != 0 || flags&contFlagCCallCost != 0) && th.cCallFrames > 0 {
		th.cCallFrames--
	}

	var (
		status   ErrorKind
		contArgs []Value
	)
	st := th.stackSlice(s.arena)
	if flags&contFlagYielded != 0 {
		status = ErrYield
		if resCount > 0 && resStart+resCount <= len(st) {
			contArgs = make([]Value, resCount)
			copy(contArgs, st[resStart:resStart+resCount])
			fillNil(st[resStart : resStart+resCount])
		}
		th.top = resStart
	} else if protKind != ErrOK {
		status = protKind
		ev := NilValue()
		if resStart < len(st) {
			ev = st[resStart]
			end := min(max(th.top, resStart+1), len(st))
			fillNil(st[resStart:end])
		}
		contArgs = []Value{ev}
		th.top = oldTop
	} else {
		// Per PUC-Rio Lua 5.5 ldo.c:finishpcallk / finishCcall, a continuation resumed
		// after a yield without error always receives LUA_YIELD (ErrYield).
		status = ErrYield
		got := max(0, th.top-resStart)
		if got > 0 && resStart+got <= len(st) {
			contArgs = make([]Value, got)
			copy(contArgs, st[resStart:resStart+got])
			fillNil(st[resStart : resStart+got])
		}
		th.top = oldTop
	}

	var (
		res []Value
		err error
	)
	if cont != nil {
		if len(contArgs) > 0 {
			mark := s.PinTempMark()
			for _, v := range contArgs {
				s.PinTemp(v)
			}
			res, err = cont(s, status, contArgs)
			s.UnpinTemp(mark)
		} else {
			res, err = cont(s, status, contArgs)
		}
	} else {
		res = contArgs
	}

	if err != nil {
		if IsYieldError(err) {
			if th.nframe > ci && th.framesSlice(s.arena)[ci].hasActiveCont() {
				// Continuation chained another YieldCont / CallCont / PCallCont.
				return false, errYieldSentinel
			}
			// Plain Yield inside continuation: keep real frameNative on th.frames!
			ef := &th.framesSlice(s.arena)[ci]
			ef.contFlags |= contFlagYielded
			ef.dirty = true
			th.top = ef.base
			return false, errYieldSentinel
		}
		if errors.Is(err, errCoroCloseSelf) || isUncatchableErr(err) {
			return false, err
		}
		if th.hasNativeTBCAtFrame(s.arena, ci) && (th.callerRef == arena.NullRef || th.pcallDepth > 0) {
			ev := s.runtimeErrorToValue(th, err)
			xpIdx := s.outerXPCatchIdx(th, ci)
			cres := th.closeAllSyncAtFrame(s, th.framesSlice(s.arena)[ci].base, ci, closeErr{val: ev, kind: errKindOf(err), set: true}, xpIdx)
			if s.abortErr != nil {
				return false, s.abortErr
			}
			if cres.raised {
				err = &LuaError{Val: cres.val, Kind: cres.kind, xpHandled: xpIdx >= 0 && cres.kind == ErrRun}
			}
		}
		return false, err
	}

	// Normal completion of native frame / continuation: close any native <close> variables owned by this frame.
	if callSt, cerr := s.closeNativeFrameTBC(th, ci, th.framesSlice(s.arena)[ci].base, entryDepth, res); cerr != nil {
		return false, cerr
	} else if callSt != nativeCallSync {
		return th.nframe <= entryDepth, nil
	}

	if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
		cf = &th.framesSlice(s.arena)[ci]
		resSlot := cf.base
		if th.top > resSlot {
			resSlot = th.top
		}
		if serr := s.ensureStackWithRoots(th, resSlot+len(res)+4, NilValue(), res); serr != nil {
			th.popTopFrame(s)
			s.syncCallerOldPC(th)
			return false, serr
		}
		if len(res) > 0 {
			copy(th.stackSlice(s.arena)[resSlot:resSlot+len(res)], res)
		}
		if end := resSlot + len(res); th.top < end {
			th.top = end
		}
		cf = &th.framesSlice(s.arena)[ci]
		cf.ftransfer = uint16(resSlot - cf.base + 1)
		cf.ntransfer = uint16(len(res))
		if herr := s.fireHook(th, HookReturn, -1); herr != nil {
			th.popTopFrame(s)
			s.syncCallerOldPC(th)
			return false, herr
		}
		if len(res) > 0 {
			out := make([]Value, len(res))
			copy(out, th.stackSlice(s.arena)[resSlot:resSlot+len(res)])
			res = out
		}
	}

	th.popTopFrame(s)
	s.syncCallerOldPC(th)
	if perr := th.placeResults(s, funcIdx, res, nresults); perr != nil {
		return false, perr
	}
	if nresults >= 0 && th.nframe > 0 {
		s.restoreCallerTop(th, th.framesSlice(s.arena))
	}
	if s.gcNeedsCheck() {
		s.gcCheckStep(th.top)
		if s.abortErr != nil {
			return false, s.abortErr
		}
	}
	return th.nframe <= entryDepth, nil
}

// ToClose marks val as a to-be-closed (<close>) variable owned by the active Go frame
// at logical slot index slot (matching lua_toclose). Falsy values (nil/false) are ignored.
func (s *State) ToClose(slot int, val Value) error {
	if val.isFalsy() {
		return nil
	}
	if s.getTMByObj(val, TMClose).IsNil() {
		// Match PUC-Rio lfunc.c:checkclosemth + ldebug.c:luaG_findlocal in a C frame:
		// bare luaG_runerror (no source:line prefix) with "(C temporary)" for slot > 0, else "?".
		vname := "?"
		if slot > 0 {
			vname = "(C temporary)"
		}
		msg := fmt.Sprintf("variable '%s' got a non-closable value", vname)
		ls, err := s.TryIntern(msg)
		if err != nil {
			return err
		}
		return &LuaError{Val: StringValue(ls), Kind: ErrRun, msg: msg, hasMsg: true}
	}
	th := s.cur()
	frameIdx := 0
	stackPos := th.top
	if th.nframe > 0 {
		cf := &th.framesSlice(s.arena)[th.nframe-1]
		if cf.kind == frameNative {
			frameIdx = th.nframe - 1
			stackPos = cf.base
		} else {
			// Unframed native (FastFn) invoked from a Lua frame: push an ephemeral
			// frameNative so the registration is owned and drained on this native's return.
			ci, _, err := s.ensureNativeContFrame(th, val, NilValue(), nil)
			if err != nil {
				return err
			}
			frameIdx = ci
			stackPos = th.framesSlice(s.arena)[ci].base
		}
	}
	return th.pushNativeTBC(s, frameIdx, stackPos, slot, val)
}

// CloseValue invokes val's __close metamethod once (passing (val) when errVal is none/nil,
// or (val, errVal) otherwise). Falsy val is a no-op returning nil.
func (s *State) CloseValue(val Value, errVal Value) error {
	if val.isFalsy() {
		return nil
	}
	tm := s.getTMByObj(val, TMClose)
	if tm.IsNil() {
		return s.runError("attempt to call a nil value (metamethod 'close')")
	}
	var args [2]Value
	if !errVal.IsNone() && !errVal.IsNil() {
		args[0] = val
		args[1] = errVal
		_, err := s.callOnThread(s.cur(), tm, args[:2])
		return err
	}
	args[0] = val
	_, err := s.callOnThread(s.cur(), tm, args[:1])
	return err
}

// CloseSlot closes all Go-registered <close> variables in the active frame with
// slot >= minSlot in strict LIFO order (matching lua_closeslot).
func (s *State) CloseSlot(minSlot int) error {
	th := s.cur()
	if th.nativeTBCLen == 0 || th.nativeTBCRef == arena.NullRef {
		return nil
	}
	curFrame := int32(max(0, th.nframe-1))
	var (
		hasErr  bool
		errVal  Value
		lastErr error
		errSlot = -1
	)
	defer func() {
		if errSlot >= 0 {
			th.popSyncCloseErr(s, errSlot)
		}
	}()
	for th.nativeTBCLen > 0 {
		buf := arena.SliceFast[nativeTBCEntry](s.arena, th.nativeTBCRef, 0, int(th.nativeTBCCap))
		top := buf[th.nativeTBCLen-1]
		if top.frameIdx != curFrame || int(top.slot) < minSlot {
			break
		}
		th.nativeTBCLen--
		buf[th.nativeTBCLen] = nativeTBCEntry{}
		if top.val.isFalsy() {
			continue
		}
		var closeArg Value
		if hasErr {
			closeArg = errVal
		} else {
			closeArg = NoneValue()
		}
		if err := s.CloseValue(top.val, closeArg); err != nil {
			if isUncatchableErr(err) || errors.Is(err, errCoroCloseSelf) {
				s.abortErr = err
				return err
			}
			lastErr = err
			hasErr = true
			errVal = errorToLuaValue(s, err)
			if errSlot < 0 {
				errSlot = th.pushSyncCloseErr(s, errVal)
			} else {
				th.setSyncCloseErr(s, errSlot, errVal)
			}
		}
	}
	return lastErr
}

// errKindOf reports the Lua 5.5 ErrorKind of err (ErrRun for plain Go errors).
func errKindOf(err error) ErrorKind {
	if err == nil {
		return ErrOK
	}
	if IsYieldError(err) {
		return ErrYield
	}
	if le, ok := err.(*LuaError); ok {
		return le.ErrorKind()
	}
	if le, ok := errors.AsType[*LuaError](err); ok {
		return le.ErrorKind()
	}
	return ErrRun
}

func isMemError(err error) bool { return errKindOf(err) == ErrMem }

func isErrErr(err error) bool { return errKindOf(err) == ErrErr }

// runError builds a LuaError matching PUC-Rio luaG_runerror (ldebug.c:857-870):
// prepends "short_src:line: " (or "?:?: " for stripped Lua functions) ONLY when
// the active top frame is frameLua (and not inside a direct native callback).
// When the top frame is C/native, leaves msg bare.
func (s *State) runError(msg string) error {
	th := s.cur()
	if th != nil && !th.inNativeCallback && th.nframe > 0 {
		cf := &th.framesSlice(s.arena)[th.nframe-1]
		if cf.kind == frameLua && cf.clRef != arena.NullRef {
			p := s.boundProtoOf(s.frameClosure(cf)).proto
			if p.NoSource {
				msg = "?:?: " + msg
			} else {
				pc := cf.pc
				if !cf.atCurrentPC && pc > 0 {
					pc--
				}
				msg = fmt.Sprintf("%s:%d: %s", shortSrc(p.Source), getFuncLine(p, pc), msg)
			}
		}
	}
	ls, err := s.TryIntern(msg)
	if err != nil {
		return err
	}
	return &LuaError{Val: StringValue(ls), Kind: ErrRun, msg: msg, hasMsg: true}
}

// runErrorf formats a luaG_runerror message.
func (s *State) runErrorf(format string, args ...any) error {
	return s.runError(fmt.Sprintf(format, args...))
}

// auxError builds a LuaError matching PUC-Rio luaL_error (lauxlib.c:238-246):
// prepends luaL_where(1) (which is "short_src:line: " ONLY if level 1 is a Lua
// frame with currentline > 0, and "" otherwise — never "?:?: ").
func (s *State) auxError(msg string) error {
	if where := s.Where(1); where != "" {
		msg = where + msg
	}
	ls, err := s.TryIntern(msg)
	if err != nil {
		return err
	}
	return &LuaError{Val: StringValue(ls), Kind: ErrRun, msg: msg, hasMsg: true}
}

// auxErrorf formats a luaL_error message.
func (s *State) auxErrorf(format string, args ...any) error {
	return s.auxError(fmt.Sprintf(format, args...))
}
