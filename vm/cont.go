package vm

import (
	"errors"
	"fmt"

	"github.com/yuchanns/moelua/internal/arena"
)

// ErrYielded is the sentinel error returned by Yield, YieldCont, CallCont, and PCallCont
// when a coroutine suspends. Host functions observing ErrYielded from CallCont or PCallCont
// must return it immediately to the VM.
var ErrYielded = errYieldSentinel

// NativeContFunc is invoked when a coroutine resumes after yielding inside YieldCont,
// CallCont, or PCallCont (matching PUC-Rio lua_KFunction).
// status is ErrYield when resuming without error (from YieldCont, CallCont, or PCallCont),
// or ErrRun / ErrMem / ErrErr when PCallCont caught an error after yielding.
type NativeContFunc func(s *State, status ErrorKind, ctx int64, args []Value) ([]Value, error)

// IsYieldError reports whether err is the internal coroutine yield sentinel returned
// by Yield, YieldCont, CallCont, or PCallCont.
func IsYieldError(err error) bool {
	return err == errYieldSentinel || errors.Is(err, errYieldSentinel)
}

// IsYieldable reports whether the current thread can yield (matching lua_isyieldable).
func (s *State) IsYieldable() bool {
	return s.cur().IsYieldable()
}

// Yield suspends the current coroutine with vals (matching lua_yield).
func (s *State) Yield(vals ...Value) ([]Value, error) {
	th := s.cur()
	if !th.IsYieldable() {
		if s.isMainThread(th) {
			return nil, &LuaError{Val: StringValue(s.intern.Intern("attempt to yield from outside a coroutine")), Kind: ErrRun}
		}
		return nil, &LuaError{Val: StringValue(s.intern.Intern("attempt to yield across a C-call boundary")), Kind: ErrRun}
	}
	if err := th.setYieldVals(s, vals); err != nil {
		return nil, s.memError()
	}
	return nil, errYieldSentinel
}

// YieldCont suspends the current coroutine with vals and schedules cont to run with
// (ErrYield, ctx, resumeArgs) when resumed (matching lua_yieldk).
// When cont is nil, behaves identically to Yield without allocating a GoRefs handle.
func (s *State) YieldCont(ctx int64, cont NativeContFunc, vals ...Value) ([]Value, error) {
	th := s.cur()
	if !th.IsYieldable() {
		if s.isMainThread(th) {
			return nil, &LuaError{Val: StringValue(s.intern.Intern("attempt to yield from outside a coroutine")), Kind: ErrRun}
		}
		return nil, &LuaError{Val: StringValue(s.intern.Intern("attempt to yield across a C-call boundary")), Kind: ErrRun}
	}
	if cont == nil {
		return s.Yield(vals...)
	}
	if err := th.setYieldVals(s, vals); err != nil {
		return nil, s.memError()
	}
	ci, _, err := s.ensureNativeContFrame(th, NilValue(), NilValue(), nil)
	if err != nil {
		return nil, err
	}
	handle := s.goRefs.Alloc(cont)
	cf := &th.framesSlice(s.arena)[ci]
	cf.dirty = true
	cf.contRef = handle
	cf.contAux = ctx
	cf.contFlags |= contFlagYielded
	return nil, errYieldSentinel
}

// CallCont invokes fn(args...) yieldably with continuation cont (matching lua_callk).
// When the callee finishes without yielding (or when the thread is not yieldable / cont == nil),
// cont is not invoked and zero GoRefs handles are allocated.
// When the callee yields, CallCont returns (nil, errYieldSentinel); the caller MUST immediately
// return (nil, err). Upon resume completion, cont(s, ErrYield, ctx, results) is invoked.
func (s *State) CallCont(fn Value, args []Value, ctx int64, cont NativeContFunc) ([]Value, error) {
	res, _, _, err := s.callContInternal(fn, NilValue(), false, args, ctx, cont)
	return res, err
}

// PCallCont invokes fn(args...) in protected mode with optional message handler msgh and
// yieldable continuation cont (matching lua_pcallk).
// Returns (results, status, errObj, err):
//   - Sync success: (results, ErrOK, NilValue(), nil)
//   - Sync caught error: (nil, ErrRun|ErrMem|ErrErr, errObj, nil)
//   - Callee yielded: (nil, ErrYield, NilValue(), errYieldSentinel)
//   - Uncatchable abort / close-self: (nil, ErrRun, NilValue(), abortErr)
//
// Zero GoRefs handles are allocated unless the callee actually yields.
func (s *State) PCallCont(fn Value, msgh Value, args []Value, ctx int64, cont NativeContFunc) ([]Value, ErrorKind, Value, error) {
	return s.callContInternal(fn, msgh, true, args, ctx, cont)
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
		nativeFn:  th.curNativeFn,
		contFlags: contFlagEphemeral,
		dirty:     true,
	}
	th.nframe++
	th.noteFrame(th.nframe)
	return ci, true, nil
}

func (s *State) liveStackTop(th *Thread) int {
	base := th.top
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
	return base
}

func (s *State) callContInternal(fn, msgh Value, protected bool, args []Value, ctx int64, cont NativeContFunc) ([]Value, ErrorKind, Value, error) {
	th := s.cur()
	if cont == nil || !th.IsYieldable() {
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
	cLimit := maxCCalls
	if th.inErrHandler {
		cLimit = maxCCallsErrHandler
	}
	if s.nCcalls >= cLimit {
		ov := StringValue(s.intern.Intern("C stack overflow"))
		if protected {
			return nil, ErrRun, ov, nil
		}
		return nil, ErrRun, NilValue(), &LuaError{Val: ov, Kind: ErrRun}
	}

	hasMsgh := protected && !msgh.IsNil()
	if hasMsgh && !msgh.IsFunction() {
		// Lua 5.5 lua_pcallk validates msgh is a function if non-nil (or lets msgh call fail -> ErrErr).
		// Keep PUC-Rio semantics: invoking non-function msgh on error produces ErrErr.
	}

	ci, pushedEphemeral, ferr := s.ensureNativeContFrame(th, fn, msgh, args)
	if ferr != nil {
		if protected {
			return nil, errKindOf(ferr), errorToLuaValue(s, ferr), nil
		}
		return nil, errKindOf(ferr), NilValue(), ferr
	}

	savedTop := th.top
	callSlot := s.liveStackTop(th)

	var extraDepth uint8
	callArgs := args
	if !fn.isClosure() && !fn.isNative() {
		cur := fn
		for depth := 1; depth <= 16; depth++ {
			tm := s.getTMByObj(cur, TMCall)
			if tm.IsNil() {
				errVal := StringValue(s.intern.Intern(fmt.Sprintf("attempt to call a %s value", cur.TypeName())))
				if pushedEphemeral {
					th.nframe = ci
				}
				if protected {
					kind := ErrRun
					if hasMsgh {
						hv, isErrErr, uerr := s.callXPCallHandler(th, ci, msgh, errVal)
						if uerr != nil {
							s.abortErr = uerr
							return nil, ErrRun, NilValue(), uerr
						}
						errVal = hv
						if isErrErr {
							kind = ErrErr
						}
					}
					return nil, kind, errVal, nil
				}
				return nil, ErrRun, NilValue(), &LuaError{Val: errVal, Kind: ErrRun}
			}
			if depth > 15 {
				errVal := StringValue(s.intern.Intern("'__call' chain too long"))
				if pushedEphemeral {
					th.nframe = ci
				}
				if protected {
					kind := ErrRun
					if hasMsgh {
						hv, isErrErr, uerr := s.callXPCallHandler(th, ci, msgh, errVal)
						if uerr != nil {
							s.abortErr = uerr
							return nil, ErrRun, NilValue(), uerr
						}
						errVal = hv
						if isErrErr {
							kind = ErrErr
						}
					}
					return nil, kind, errVal, nil
				}
				return nil, ErrRun, NilValue(), &LuaError{Val: errVal, Kind: ErrRun}
			}
			all := make([]Value, len(callArgs)+1)
			all[0] = cur
			copy(all[1:], callArgs)
			cur = tm
			callArgs = all
			extraDepth = uint8(depth)
			if cur.isClosure() || cur.isNative() {
				break
			}
		}
		fn = cur
	}

	if err := s.ensureStackWithRoots2(th, callSlot+1+len(callArgs)+8, fn, msgh, callArgs); err != nil {
		if pushedEphemeral {
			th.nframe = ci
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
	cf.dirty = true
	cf.contRef = arena.NullGoHandle
	cf.contAux = ctx
	cf.contResStart = int32(callSlot)
	cf.contResCount = 0
	cf.contOldTop = int32(savedTop)
	cf.protErrKind = ErrOK
	cf.contFlags &= contFlagEphemeral
	cf.errFunc = NilValue()
	if protected {
		cf.contFlags |= contFlagProtected
		if hasMsgh {
			cf.contFlags |= contFlagHasErrFunc
			cf.errFunc = msgh
		}
		th.pcallDepth++
	}

	cleanupSync := func() {
		frames := th.framesSlice(s.arena)
		if ci < len(frames) {
			c := &frames[ci]
			if c.contFlags&contFlagProtected != 0 && th.pcallDepth > 0 {
				th.pcallDepth--
			}
			c.contFlags &= contFlagEphemeral
			c.contRef = arena.NullGoHandle
			c.contAux = 0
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
		th.framesSlice(s.arena)[ci].contRef = s.goRefs.Alloc(cont)
		return nil, ErrYield, NilValue(), errYieldSentinel
	}

	s.nCcalls++
	defer func() { s.nCcalls-- }()

	if fn.isClosure() {
		cl := s.asClosure(fn)
		if err := th.pushLuaFrame(s, cl, callSlot, len(callArgs), -1); err != nil {
			if protected {
				kind := errKindOf(err)
				ev := errorToLuaValue(s, err)
				if hasMsgh && kind != ErrMem {
					hv, isErrErr, uerr := s.callXPCallHandler(th, ci, msgh, ev)
					if uerr != nil {
						s.abortErr = uerr
						cleanupSync()
						return nil, ErrRun, NilValue(), uerr
					}
					ev = hv
					if isErrErr {
						kind = ErrErr
					}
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
				cleanupSync()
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
			cleanupSync()
			return nil, errKindOf(runErr), NilValue(), runErr
		}
	} else {
		// Callee is a native function (handle flat pcall/xpcall intrinsics + general yieldable natives).
		nf := s.asNative(fn)
		if (nf.Intrinsic == intrPCall && len(callArgs) >= 1) ||
			(nf.Intrinsic == intrXPCall && len(callArgs) >= 2 && callArgs[1].IsFunction()) {
			pushed, err := s.pushProtectedCall(th, callSlot, len(callArgs), -1, nf.Intrinsic == intrXPCall, ci)
			if err != nil {
				if IsYieldError(err) {
					return attachOnYield()
				}
				if errors.Is(err, errCoroCloseSelf) || isUncatchableErr(err) {
					cleanupSync()
					return nil, ErrRun, NilValue(), err
				}
				if !s.handleError(th, ci, err) {
					cleanupSync()
					return nil, errKindOf(err), NilValue(), err
				}
				pushed = true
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
					cleanupSync()
					return nil, errKindOf(runErr), NilValue(), runErr
				}
			}
		} else {
			res, _, err := s.callNativeHooked(th, fn, callSlot, len(callArgs), extraDepth, maxFrames+128, -1)
			if err != nil {
				if IsYieldError(err) {
					if th.nframe == ci+1 {
						// Callee yielded directly without keeping a continuation frame.
						th.yieldDst = callSlot
						th.yieldNRes = -1
						th.yieldedNative = true
						th.yieldNativeFn = fn
					}
					return attachOnYield()
				}
				if errors.Is(err, errCoroCloseSelf) || isUncatchableErr(err) {
					cleanupSync()
					return nil, ErrRun, NilValue(), err
				}
				if !errors.Is(err, errCoroCloseSelf) {
					th.lastErrNative = fn
				}
				if !protected {
					cleanupSync()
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
					cleanupSync()
					return nil, errKindOf(err), NilValue(), err
				}
				// If handleError started yieldable TBC close, run to completion (or yield).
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
						cleanupSync()
						return nil, errKindOf(runErr), NilValue(), runErr
					}
				}
			} else {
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
		s.gcCheckStep(th.top)
		if s.abortErr != nil {
			return nil, ErrRun, NilValue(), s.abortErr
		}
	}
	return res, ErrOK, NilValue(), nil
}

// finishNativeContReturn resumes or completes a suspended frameNative at th.frames[th.nframe-1].
// Returns (done=true, nil) when th.nframe reaches entryDepth or hits a synchronous CallCont/PCallCont boundary.
//
//go:noinline
func (s *State) finishNativeContReturn(th *Thread, entryDepth int) (bool, error) {
	ci := th.nframe - 1
	cf := &th.framesSlice(s.arena)[ci]
	if cf.contRef == arena.NullGoHandle && cf.contFlags&contFlagYielded == 0 {
		// Synchronous CallCont / PCallCont boundary: return directly to Go caller.
		return true, nil
	}

	contRef := cf.contRef
	ctx := cf.contAux
	flags := cf.contFlags
	protKind := cf.protErrKind
	resStart := int(cf.contResStart)
	resCount := int(cf.contResCount)
	oldTop := int(cf.contOldTop)
	funcIdx := cf.funcIdx
	nresults := cf.nresults
	nativeFn := cf.nativeFn

	var cont NativeContFunc
	if contRef != arena.NullGoHandle {
		cont, _ = s.goRefs.GetAs[NativeContFunc](contRef)
		s.goRefs.Free(contRef)
	}
	cf.contRef = arena.NullGoHandle
	cf.contFlags &= contFlagEphemeral
	cf.contAux = 0
	cf.protErrKind = ErrOK
	cf.errFunc = NilValue()
	if flags&contFlagProtected != 0 && th.pcallDepth > 0 {
		th.pcallDepth--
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
		prevNative := th.curNativeFn
		th.curNativeFn = nativeFn
		res, err = cont(s, status, ctx, contArgs)
		th.curNativeFn = prevNative
	} else {
		res = contArgs
	}

	if err != nil {
		if IsYieldError(err) {
			if th.nframe > ci && th.framesSlice(s.arena)[ci].hasActiveCont() {
				// Continuation chained another YieldCont / CallCont / PCallCont.
				return false, errYieldSentinel
			}
			if th.hasNativeTBCAtFrame(s.arena, ci) {
				th.framesSlice(s.arena)[ci].contFlags |= contFlagYielded
				return false, errYieldSentinel
			}
			th.nframe = ci
			th.yieldDst = funcIdx
			th.yieldNRes = nresults
			th.yieldedNative = true
			th.yieldNativeFn = nativeFn
			return false, errYieldSentinel
		}
		if errors.Is(err, errCoroCloseSelf) || isUncatchableErr(err) {
			return false, err
		}
		if th.hasNativeTBCAtFrame(s.arena, ci) {
			ev := s.runtimeErrorToValue(th, err)
			newEV, _, raised, newIsMem := th.closeAllSyncAtFrame(s, th.framesSlice(s.arena)[ci].base, ci, ev, true, isMemError(err))
			if s.abortErr != nil {
				return false, s.abortErr
			}
			if raised {
				kind := ErrRun
				if newIsMem {
					kind = ErrMem
				}
				err = &LuaError{Val: newEV, Kind: kind, isMemErr: newIsMem}
			}
		}
		th.lastErrNative = nativeFn
		return false, err
	}

	// Normal completion of continuation: close any native <close> variables owned by this frame.
	if th.hasNativeTBCAtFrame(s.arena, ci) {
		if th.nny == 0 {
			resSlot := max(th.top, th.framesSlice(s.arena)[ci].base)
			if err := s.ensureStackWithRoots(th, resSlot+len(res)+4, NilValue(), res); err != nil {
				return false, err
			}
			if len(res) > 0 {
				copy(th.stackSlice(s.arena)[resSlot:resSlot+len(res)], res)
			}
			th.top = resSlot + len(res)
			cf = &th.framesSlice(s.arena)[ci]
			cf.dirty = true
			cf.closeLevel = int32(cf.base)
			cf.closeEntry = int32(ci)
			cf.closeRetSrc = int32(resSlot)
			cf.closeRetN = int32(len(res))
			cf.closeHasErr = false
			cf.closeErr = NilValue()
			cf.closeResume = 3 // native frame normal return after closing TBC
			cont, cerr := s.resumeCloseTBC(th, cf, entryDepth)
			if cerr != nil {
				return false, cerr
			}
			if !cont {
				return th.nframe <= entryDepth, nil
			}
			return th.nframe <= entryDepth, nil
		}
		newEV, _, raised, newIsMem := th.closeAllSyncAtFrame(s, th.framesSlice(s.arena)[ci].base, ci, NilValue(), false, false)
		if s.abortErr != nil {
			return false, s.abortErr
		}
		if raised {
			kind := ErrRun
			if newIsMem {
				kind = ErrMem
			}
			return false, &LuaError{Val: newEV, Kind: kind, isMemErr: newIsMem}
		}
	}

	if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
		resStart := max(th.top, th.framesSlice(s.arena)[ci].base)
		if serr := s.ensureStackWithRoots(th, resStart+len(res)+4, NilValue(), res); serr != nil {
			th.nframe = ci
			return false, serr
		}
		if len(res) > 0 {
			copy(th.stackSlice(s.arena)[resStart:resStart+len(res)], res)
		}
		if end := resStart + len(res); th.top < end {
			th.top = end
		}
		cf = &th.framesSlice(s.arena)[ci]
		cf.ftransfer = uint16(resStart - cf.base + 1)
		cf.ntransfer = uint16(len(res))
		if herr := s.fireHook(th, HookReturn, -1); herr != nil {
			th.nframe = ci
			return false, herr
		}
		if len(res) > 0 {
			out := make([]Value, len(res))
			copy(out, th.stackSlice(s.arena)[resStart:resStart+len(res)])
			res = out
		}
	}

	th.nframe = ci
	if perr := th.placeResults(s, funcIdx, res, nresults); perr != nil {
		return false, perr
	}
	if s.gcNeedsCheck() {
		s.gcCheckStep(th.top)
		if s.abortErr != nil {
			return false, s.abortErr
		}
	}
	return th.nframe <= entryDepth, nil
}

// MarkNativeTBC marks v as a to-be-closed (<close>) variable owned by the active Go frame
// at logical slot index slot (matching lua_toclose). Falsy values (nil/false) are ignored.
func (s *State) MarkNativeTBC(v Value, slot int) error {
	th := s.cur()
	frameIdx := max(0, th.nframe-1)
	stackPos := th.top
	if th.nframe > 0 {
		stackPos = th.framesSlice(s.arena)[th.nframe-1].base
	}
	return th.pushNativeTBC(s, frameIdx, stackPos, slot, v)
}

// CloseValue invokes v's __close metamethod once (passing (v) when !hasErr or (v, errVal) when hasErr).
// Falsy values (nil/false) are no-ops returning nil.
func (s *State) CloseValue(v Value, errVal Value, hasErr bool) error {
	if v.isFalsy() {
		return nil
	}
	tm := s.getTMByObj(v, TMClose)
	if tm.IsNil() {
		return &LuaError{Val: StringValue(s.intern.Intern("attempt to call a nil value (metamethod 'close')")), Kind: ErrRun}
	}
	var args [2]Value
	if hasErr {
		args[0] = v
		args[1] = errVal
		_, err := s.callOnThread(s.cur(), tm, args[:2])
		return err
	}
	args[0] = v
	_, err := s.callOnThread(s.cur(), tm, args[:1])
	return err
}

// CloseNativeSlot closes all Go-registered <close> variables in the active frame with
// slot >= minSlot in strict LIFO order (matching lua_closeslot).
func (s *State) CloseNativeSlot(minSlot int) error {
	th := s.cur()
	if th.nativeTBCLen == 0 || th.nativeTBCRef == arena.NullRef {
		return nil
	}
	curFrame := int32(max(0, th.nframe-1))
	var (
		hasErr   bool
		errVal   Value
		lastErr  error
		errSlot  = -1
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
		if err := s.CloseValue(top.val, errVal, hasErr); err != nil {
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

func errKindOf(err error) ErrorKind {
	if err == nil {
		return ErrOK
	}
	if IsYieldError(err) {
		return ErrYield
	}
	if isMemError(err) {
		return ErrMem
	}
	var le *LuaError
	if errors.As(err, &le) && le.Kind != ErrOK {
		return le.Kind
	}
	return ErrRun
}
