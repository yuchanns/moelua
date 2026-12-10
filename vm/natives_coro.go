package vm

import (
	"errors"
	"fmt"
)

func (s *State) initCoroLib() *Table {
	coro := s.newLibTable(0, 10)
	if coro == nil {
		return nil
	}
	pin := s.pinRuntime(TableValue(coro))
	defer s.unpinRuntime(pin)
	s.registerStdFunc(coro, stdBuiltinCoroCreate)
	s.registerStdFunc(coro, stdBuiltinCoroResume)
	s.registerStdFunc(coro, stdBuiltinCoroYield)
	s.registerStdFunc(coro, stdBuiltinCoroStatus)
	s.registerStdFunc(coro, stdBuiltinCoroRunning)
	s.registerStdFunc(coro, stdBuiltinCoroIsYieldable)
	s.registerStdFunc(coro, stdBuiltinCoroWrap)
	s.registerStdFunc(coro, stdBuiltinCoroClose)
	if s.memExceeded {
		return nil
	}
	return coro
}

// initCoroThread allocates a coroutine thread inheriting the current thread's debug hooks.
// When fn is non-nil, fn is placed at stack[0] with top=1 (ready for first resume).
func (s *State) initCoroThread(fn Value, preallocBytes int64) (*Thread, error) {
	if err := s.checkMemWithRoots(preallocBytes, fn, NilValue(), NilValue()); err != nil {
		return nil, err
	}
	co, err := s.newThread(128, defaultFrameCap)
	if err != nil {
		return nil, s.memError()
	}
	if !fn.IsNil() {
		co.stackSlice(s.arena)[0] = fn
		co.top = 1
	}
	co.inheritHook(s, s.cur())
	return co, nil
}

// NewEmptyThread creates a fresh empty coroutine thread (status ThreadOK, top 0),
// matching PUC-Rio lua_newthread.
func (s *State) NewEmptyThread() (*Thread, error) {
	return s.initCoroThread(NilValue(), threadInitMemBytes(128, defaultFrameCap))
}

// NewThread creates a new suspended coroutine ready to run fn (matching coroutine.create).
func (s *State) NewThread(fn Value) (*Thread, error) {
	if !fn.IsFunction() {
		return nil, fmt.Errorf("bad argument #1 to 'NewThread' (function expected)")
	}
	return s.initCoroThread(fn, threadInitMemBytes(128, defaultFrameCap))
}

// SetThreadFunc binds entry function fn onto an empty/reset ThreadOK coroutine so it can be resumed.
func (s *State) SetThreadFunc(co *Thread, fn Value) error {
	if co == nil {
		return fmt.Errorf("cannot prepare nil thread")
	}
	if !s.ownsThread(co) {
		return fmt.Errorf("cannot prepare thread belonging to another State")
	}
	if !fn.IsFunction() {
		return fmt.Errorf("function expected, got %s", s.objTypeName(fn))
	}
	if co.status != ThreadOK || co.nframe != 0 {
		return fmt.Errorf("thread must be reset before setting a new entry function")
	}
	if err := s.ensureStackWithRoots(co, 16, fn, nil); err != nil {
		return err
	}
	if err := s.ensureFrameCapWithRoots(co, defaultFrameCap, maxFrames, fn, nil); err != nil {
		return err
	}
	co.stackSlice(s.arena)[0] = fn
	co.top = 1
	co.errObj = NilValue()
	co.errKind = ErrOK
	return nil
}

// resetAndCloseThread mirrors PUC-Rio lstate.c:151-160 (resetCI) + luaE_resetthread:
// clears thread error/status before running __close metamethods so re-entrant calls on co
// inside __close do not re-trigger thread reset, then finalizes co as ThreadOK (reusable)
// or ThreadDead. Returns the error left pending after closing and any uncatchable abort error.
func (s *State) resetAndCloseThread(co *Thread, reusable bool) (closeErr, error) {
	in := closeErr{
		val:  co.errObj,
		kind: co.errKind,
		set:  co.status == ThreadDead && !co.errObj.IsNil(),
	}
	if in.set && in.kind == ErrOK {
		in.kind = ErrRun
	}
	co.errObj = NilValue()
	co.errKind = ErrOK
	co.status = ThreadOK
	co.closing = true
	co.hookYielded = false
	co.abortNativeConts(s, 0)
	co.nny++
	parentCCalls := 0
	if cur := s.cur(); cur != nil && cur != co {
		parentCCalls = int(cur.cCallFrames)
	}
	s.nesting += parentCCalls
	res := co.closeAllSync(s, 0, in, -1)
	s.nesting -= parentCCalls
	co.nny--
	co.closing = false
	if reusable {
		co.status = ThreadOK
	} else {
		co.status = ThreadDead
	}
	co.clearDeadRefs(s)
	co.errObj = NilValue()
	co.errKind = ErrOK
	co.inHook = false
	return res.closeErr, s.abortErr
}

// ResetThread closes all pending upvalues and <close> variables on co and resets co to
// a clean, reusable empty ThreadOK state (matching PUC-Rio lua_closethread).
func (s *State) ResetThread(co *Thread) error {
	return s.closeThreadInternal(co, true)
}

// CloseThread closes a suspended or dead coroutine, running all pending <close>
// metamethods (matching coroutine.close).
func (s *State) CloseThread(co *Thread) error {
	return s.closeThreadInternal(co, false)
}

func (s *State) closeThreadInternal(co *Thread, reusable bool) error {
	if co == nil {
		return fmt.Errorf("cannot close nil thread")
	}
	if !s.ownsThread(co) {
		return fmt.Errorf("cannot close thread belonging to another State")
	}
	switch co.StatusString(s) {
	case "normal":
		return fmt.Errorf("cannot close a normal coroutine")
	case "running":
		if s.isMainThread(co) {
			return fmt.Errorf("cannot close main thread")
		}
		return fmt.Errorf("cannot close a running coroutine from Go")
	case "dead", "suspended":
		isTop := s.nesting == 0 && (s.cur() == nil || s.cur().cCallFrames == 0)
		if isTop {
			s.abortErr = nil
		}
		ce, uerr := s.resetAndCloseThread(co, reusable)
		if uerr != nil {
			if isTop {
				s.abortErr = nil
			}
			return uerr
		}
		if ce.set {
			return s.materializeLuaError(&LuaError{Val: ce.val, Kind: ce.kind})
		}
		return nil
	default:
		return nil
	}
}

// Resume resumes co with args. It returns (results, yielded, err):
//   - yielded == true, err == nil: co suspended via coroutine.yield(results...)
//   - yielded == false, err == nil: co returned normally with results
//   - err != nil: co errored (LuaError) or aborted via uncatchable cancellation/limit.
func (s *State) Resume(co *Thread, args ...Value) ([]Value, bool, error) {
	if co == nil {
		return nil, false, fmt.Errorf("cannot resume nil thread")
	}
	if !s.ownsThread(co) {
		return nil, false, fmt.Errorf("cannot resume thread belonging to another State")
	}
	isTop := s.nesting == 0 && (s.cur() == nil || s.cur().cCallFrames == 0)
	if isTop {
		s.abortErr = nil
	}
	ok, res, uerr := s.resumeThread(co, args)
	if uerr == nil && s.abortErr != nil {
		uerr = s.abortErr
	}
	if isTop {
		s.abortErr = nil
	}
	if uerr != nil {
		return nil, false, uerr
	}
	if !ok {
		if len(res) > 0 {
			kind := co.errKind
			if kind == ErrOK {
				kind = ErrRun
			}
			return nil, false, s.materializeLuaError(&LuaError{Val: res[0], Kind: kind})
		}
		return nil, false, fmt.Errorf("coroutine error")
	}
	return res, co.status == ThreadSuspended, nil
}

func nativeCoroCreate(s *State, args []Value) ([]Value, error) {
	if err := s.CheckType(args, 1, TypeFunction); err != nil {
		return nil, err
	}
	co, err := s.initCoroThread(args[0], threadInitMemBytes(128, defaultFrameCap))
	if err != nil {
		return nil, err
	}
	return []Value{ThreadValue(co)}, nil
}

func (s *State) takeYieldVals(co *Thread) []Value {
	co.onSuspend()
	yv := co.yieldValsSlice(s.arena)
	if len(yv) == 0 {
		return nil
	}
	out := make([]Value, len(yv))
	copy(out, yv)
	co.clearYieldVals()
	return out
}

func (s *State) failCoroDead(co *Thread, err error) (bool, []Value, error) {
	ev := s.runtimeErrorToValue(co, err)
	kind := errKindOf(err)
	if kind == ErrOK {
		kind = ErrRun
	}
	co.status = ThreadDead
	co.inHook = false
	co.clearUnusedRefs(s)
	co.errObj = ev
	co.errKind = kind
	return false, []Value{ev}, nil
}

// resumeCoroutine mirrors PUC-Rio lcorolib.c:33-54 (auxresume): checks target coroutine stack
// for incoming arguments before entering lua_resume, and checks caller stack for yielded/
// returned results before moving them back, returning literal overflow messages without
// killing co.
func (s *State) resumeCoroutine(co *Thread, args []Value) (bool, []Value, error) {
	if len(args) > 0 {
		baseTop := co.top
		if co.status == ThreadSuspended {
			baseTop = s.liveStackTop(co)
		}
		needArgs := baseTop + len(args)
		if needArgs < 0 || needArgs+stackSlack > maxStackSlots {
			return false, []Value{StringValue(s.intern.Intern("too many arguments to resume"))}, nil
		}
		resumable := (co.status == ThreadOK && co.nframe == 0 && co.top > 0) || co.status == ThreadSuspended
		if resumable && needArgs+stackSlack > co.stackLen {
			if err := s.ensureStackWithRoots(co, needArgs, NilValue(), args); err != nil {
				if isUncatchableErr(err) {
					return false, nil, err
				}
				return false, []Value{StringValue(s.intern.Intern("too many arguments to resume"))}, nil
			}
		}
	}
	ok, res, uerr := s.resumeThread(co, args)
	if uerr != nil {
		return false, nil, uerr
	}
	if !ok {
		return false, res, nil
	}
	if len(res) > 0 {
		caller := s.cur()
		if caller != nil {
			needCaller := caller.top + len(res) + 1
			if needCaller < 0 || needCaller+stackSlack > maxStackSlots {
				return false, []Value{StringValue(s.intern.Intern("too many results to resume"))}, nil
			}
			if needCaller+stackSlack > caller.stackLen {
				if err := s.ensureStackWithRoots(caller, needCaller, NilValue(), res); err != nil {
					if isUncatchableErr(err) {
						return false, nil, err
					}
					return false, []Value{StringValue(s.intern.Intern("too many results to resume"))}, nil
				}
			}
		}
	}
	return true, res, nil
}

func (s *State) setCoroCompletedStatus(co *Thread) {
	if s.isMainThread(co) {
		co.status = ThreadOK
	} else {
		co.status = ThreadDead
	}
}

func (s *State) resumeThread(co *Thread, args []Value) (bool, []Value, error) {
	if co.closing {
		return false, []Value{StringValue(s.intern.Intern("cannot resume non-suspended coroutine"))}, nil
	}
	if co == s.cur() {
		// Resuming an active running thread is forbidden; only an idle or suspended
		// main thread resumed directly from Go (s.nesting == 0) may be resumed as a
		// coroutine (matching PUC-Rio ldo.c:lua_resume(mainth, NULL, ...)).
		if s.nesting > 0 || (co.status != ThreadSuspended && (co.status != ThreadOK || co.nframe > 0)) {
			return false, []Value{StringValue(s.intern.Intern("cannot resume non-suspended coroutine"))}, nil
		}
	}
	if co.status == ThreadDead {
		return false, []Value{StringValue(s.intern.Intern("cannot resume dead coroutine"))}, nil
	}
	if co.status == ThreadNormal || (co.status == ThreadOK && co.nframe > 0) {
		return false, []Value{StringValue(s.intern.Intern("cannot resume non-suspended coroutine"))}, nil
	}
	parent := s.cur()
	if parent == co {
		parent = nil
	}
	parentCCalls := 0
	if parent != nil {
		parentCCalls = int(parent.cCallFrames)
	}
	if s.nesting+parentCCalls+1 >= maxNesting {
		return false, []Value{StringValue(s.intern.Intern("C stack overflow"))}, nil
	}
	if s.ctx != nil {
		if err := s.ctx.Err(); err != nil {
			return false, nil, err
		}
	}

	var parentStatus ThreadStatus
	if parent != nil {
		parentStatus = parent.status
		parent.status = ThreadNormal
		co.setCallerThread(s, parent)
	}
	savedNNY := co.nny
	if s.isMainThread(co) {
		co.nny = 0
	}
	co.errKind = ErrOK
	s.setCur(co)
	inc := 1 + parentCCalls
	s.nesting += inc
	defer func() {
		s.nesting -= inc
		co.nny = savedNNY
		if parent != nil {
			co.setCallerThread(s, nil)
			s.setCur(parent)
			parent.status = parentStatus
		}
	}()

	if co.status == ThreadOK && co.nframe == 0 {
		stack := co.stackSlice(s.arena)
		fn := NilValue()
		if len(stack) > 0 {
			fn = stack[0]
		}
		if fn.IsNil() {
			co.status = ThreadDead
			co.clearDeadRefs(s)
			return false, []Value{StringValue(s.intern.Intern("cannot resume dead coroutine"))}, nil
		}
		if fn.isNative() {
			if err := s.ensureStackWithRoots(co, 1+len(args)+8, fn, args); err != nil {
				return s.failCoroDead(co, err)
			}
			st := co.stackSlice(s.arena)
			st[0] = fn
			copy(st[1:1+len(args)], args)
			co.top = 1 + len(args)
			if handled, pushed, ierr := s.tryDispatchYieldableIntrinsic(co, -1, 0, len(args), -1, 0, 0); handled {
				if ierr != nil {
					if IsYieldError(ierr) {
						co.status = ThreadSuspended
						return true, s.takeYieldVals(co), nil
					}
					if errors.Is(ierr, errCoroCloseSelf) || errors.Is(s.abortErr, errCoroCloseSelf) {
						return s.finishCoroCloseSelf(co)
					}
					if isUncatchableErr(ierr) {
						co.status = ThreadDead
						co.discardTBCAtFrame(s, 0, 0)
						co.closeUpvals(s, 0)
						co.clearDeadRefs(s)
						return false, nil, ierr
					}
					return s.failCoroDead(co, ierr)
				}
				if pushed {
					goto runCoro
				}
				co.closeAllSync(s, 0, closeErr{}, -1)
				s.setCoroCompletedStatus(co)
				nres := co.top
				if nres <= 0 {
					co.clearDeadRefs(s)
					return true, nil, nil
				}
				res := make([]Value, nres)
				copy(res, co.stackSlice(s.arena)[:nres])
				co.clearDeadRefs(s)
				return true, res, nil
			}
			res, callSt, err := s.callNativeHooked(co, fn, nativeCallOpts{
				funcIdx:  0,
				nargs:    len(args),
				nresults: -1,
			})
			if IsYieldError(err) {
				co.status = ThreadSuspended
				return true, s.takeYieldVals(co), nil
			}
			if err != nil {
				if errors.Is(err, errCoroCloseSelf) || errors.Is(s.abortErr, errCoroCloseSelf) {
					return s.finishCoroCloseSelf(co)
				}
				if isUncatchableErr(err) {
					co.status = ThreadDead
					co.discardTBCAtFrame(s, 0, 0)
					co.closeUpvals(s, 0)
					co.clearDeadRefs(s)
					return false, nil, err
				}
				return s.failCoroDead(co, err)
			}
			if callSt == nativeCallPushed {
				goto runCoro
			}
			if callSt == nativeCallPlaced {
				s.setCoroCompletedStatus(co)
				nres := co.top
				if nres <= 0 {
					co.clearDeadRefs(s)
					return true, nil, nil
				}
				out := make([]Value, nres)
				copy(out, co.stackSlice(s.arena)[:nres])
				co.clearDeadRefs(s)
				return true, out, nil
			}
			s.setCoroCompletedStatus(co)
			if len(res) > 0 && slicesOverlapValues(res, co.stackSlice(s.arena)) {
				cp := make([]Value, len(res))
				copy(cp, res)
				res = cp
			}
			co.clearDeadRefs(s)
			return true, res, nil
		}
		if !fn.isClosure() {
			co.status = ThreadDead
			co.clearDeadRefs(s)
			return false, []Value{StringValue(s.intern.Intern("cannot resume non-function coroutine"))}, nil
		}
		cl := s.asClosure(fn)
		bp := s.boundProtoOf(cl)
		if err := s.ensureStackWithRoots(co, 1+len(args)+int(bp.maxStack)+16, NilValue(), args); err != nil {
			return s.failCoroDead(co, err)
		}
		st := co.stackSlice(s.arena)
		copy(st[1:1+len(args)], args)
		co.top = 1 + len(args)
		if err := co.pushLuaFrame(s, cl, 0, len(args), -1); err != nil {
			return s.failCoroDead(co, err)
		}
		if herr := s.fireLuaCallHook(co, cl, len(args)); herr != nil {
			if errors.Is(herr, errCoroCloseSelf) {
				return s.finishCoroCloseSelf(co)
			}
			if isUncatchableErr(herr) {
				co.status = ThreadDead
				co.discardTBCAtFrame(s, 0, 0)
				co.closeUpvals(s, 0)
				co.clearDeadRefs(s)
				return false, nil, herr
			}
			if !s.handleError(co, 0, herr) {
				if errors.Is(s.abortErr, errCoroCloseSelf) {
					return s.finishCoroCloseSelf(co)
				}
				if isUncatchableErr(s.abortErr) {
					uerr := s.abortErr
					co.status = ThreadDead
					co.discardTBCAtFrame(s, 0, 0)
					co.closeUpvals(s, 0)
					co.clearDeadRefs(s)
					return false, nil, uerr
				}
				return s.failCoroDead(co, herr)
			}
		}
	} else if co.status == ThreadSuspended {
		co.status = ThreadOK
		co.onResume()
		if co.hookYielded {
			// Per PUC-Rio ldo.c:927-934: resuming a coroutine suspended inside a line/count
			// hook discards resume arguments, clears atCurrentPC, and resumes execution at
			// the interrupted instruction without re-firing its hook or double-counting
			// instruction limits.
			if co.nframe > 0 {
				co.framesSlice(s.arena)[co.nframe-1].atCurrentPC = false
			}
			if !s.needsHookedRun(co) {
				co.hookYielded = false
			}
			goto runCoro
		}
		if co.nframe > 0 && co.framesSlice(s.arena)[co.nframe-1].kind == frameNative &&
			co.framesSlice(s.arena)[co.nframe-1].contFlags&contFlagYielded != 0 {
			resSlot := s.liveStackTop(co)
			if err := s.ensureStackWithRoots(co, resSlot+len(args)+4, NilValue(), args); err != nil {
				if !s.handleError(co, 0, err) {
					if errors.Is(s.abortErr, errCoroCloseSelf) {
						return s.finishCoroCloseSelf(co)
					}
					if isUncatchableErr(s.abortErr) {
						uerr := s.abortErr
						co.status = ThreadDead
						co.discardTBCAtFrame(s, 0, 0)
						co.closeUpvals(s, 0)
						co.clearDeadRefs(s)
						return false, nil, uerr
					}
					return s.failCoroDead(co, err)
				}
				goto runCoro
			}
			if len(args) > 0 {
				copy(co.stackSlice(s.arena)[resSlot:resSlot+len(args)], args)
			}
			co.top = resSlot + len(args)
			topCF := &co.framesSlice(s.arena)[co.nframe-1]
			topCF.contResStart = int32(resSlot)
			topCF.contResCount = int32(len(args))
			goto runCoro
		}
	}

runCoro:
	err := s.runThread(co, 0)
	if uerr := co.uncaughtErr(s); uerr != nil {
		err = uerr
		co.setUncaughtErr(s, nil)
	}
	if IsYieldError(err) {
		co.status = ThreadSuspended
		return true, s.takeYieldVals(co), nil
	}
	if errors.Is(err, errCoroCloseSelf) || errors.Is(s.abortErr, errCoroCloseSelf) {
		return s.finishCoroCloseSelf(co)
	}
	if err != nil {
		if isUncatchableErr(err) {
			co.status = ThreadDead
			co.discardTBCAtFrame(s, 0, 0)
			co.closeUpvals(s, 0)
			co.clearDeadRefs(s)
			return false, nil, err
		}
		return s.failCoroDead(co, err)
	}
	co.closeAllSync(s, 0, closeErr{}, -1)
	s.setCoroCompletedStatus(co)
	nres := co.top
	if nres <= 0 {
		co.clearDeadRefs(s)
		return true, nil, nil
	}
	res := make([]Value, nres)
	copy(res, co.stackSlice(s.arena)[:nres])
	co.clearDeadRefs(s)
	return true, res, nil
}

func (s *State) finishCoroCloseSelf(co *Thread) (bool, []Value, error) {
	defer func() {
		co.inHook = false
	}()
	if errors.Is(s.abortErr, errCoroCloseSelf) {
		s.abortErr = nil
	}
	co.errObj = NilValue()
	co.errKind = ErrOK
	co.status = ThreadOK
	co.closing = true
	co.hookYielded = false
	co.abortNativeConts(s, 0)
	co.nny++
	res := co.closeAllSync(s, 0, closeErr{}, -1)
	co.nny--
	co.closing = false
	co.status = ThreadDead
	co.clearDeadRefs(s)
	if res.set {
		co.errObj = res.val
		co.errKind = res.kind
		return false, []Value{res.val}, nil
	}
	co.errObj = NilValue()
	co.errKind = ErrOK
	return true, nil, nil
}

func nativeCoroResume(s *State, args []Value) ([]Value, error) {
	if err := s.CheckType(args, 1, TypeThread); err != nil {
		return nil, err
	}
	co := s.asThread(args[0])
	ok, res, uerr := s.resumeCoroutine(co, args[1:])
	if uerr != nil {
		return nil, uerr
	}
	out := make([]Value, 1+len(res))
	out[0] = BoolValue(ok)
	copy(out[1:], res)
	return out, nil
}

func nativeCoroYield(s *State, args []Value) ([]Value, error) {
	return s.Yield(args...)
}

func nativeCoroStatus(s *State, args []Value) ([]Value, error) {
	if err := s.CheckType(args, 1, TypeThread); err != nil {
		return nil, err
	}
	return []Value{StringValue(s.intern.Intern(s.asThread(args[0]).StatusString(s)))}, nil
}

func nativeCoroRunning(s *State, _ []Value) ([]Value, error) {
	cur := s.cur()
	isMain := s.isMainThread(cur)
	return []Value{ThreadValue(cur), BoolValue(isMain)}, nil
}

func nativeCoroIsYieldable(s *State, args []Value) ([]Value, error) {
	th := s.cur()
	if len(args) >= 1 {
		if err := s.CheckType(args, 1, TypeThread); err != nil {
			return nil, err
		}
		th = s.asThread(args[0])
	}
	return []Value{BoolValue(th.IsYieldable())}, nil
}

func nativeCoroWrap(s *State, args []Value) ([]Value, error) {
	if err := s.CheckType(args, 1, TypeFunction); err != nil {
		return nil, err
	}
	co, err := s.initCoroThread(args[0], s.coroWrapPreallocBytes())
	if err != nil {
		return nil, err
	}
	var selfVal Value
	wrapper := &NativeFunc{
		Name:        "coroutine.wrap",
		NumUpvals:   1,
		Collectable: true,
		upvals:      []Value{ThreadValue(co)},
		Fn: func(s *State, callArgs []Value) ([]Value, error) {
			uv, okUV := s.nativeUpvalGet(selfVal, 0)
			if !okUV || !uv.IsThread() {
				got := "no value"
				if okUV {
					got = s.objTypeName(uv)
				}
				return nil, fmt.Errorf("thread expected, got %s", got)
			}
			co := s.asThread(uv)
			ok, res, uerr := s.resumeCoroutine(co, callArgs)
			if uerr != nil {
				return nil, uerr
			}
			if !ok {
				errKind := co.errKind
				var errVal Value
				if len(res) > 0 {
					errVal = res[0]
				} else {
					errVal = StringValue(s.intern.Intern("error in wrapped coroutine"))
				}
				// Match lcorolib.c:78-83: only close co if co itself is in an error
				// status (stat != LUA_OK && stat != LUA_YIELD). Resume-call failures
				// ("C stack overflow", "too many arguments/results to resume",
				// "cannot resume non-suspended/dead coroutine" on non-errored co)
				// must not close or kill co.
				if !co.closing && co.status == ThreadDead && !co.errObj.IsNil() {
					ce, uerr := s.resetAndCloseThread(co, false)
					if uerr != nil {
						return nil, uerr
					}
					errVal, errKind = ce.val, ce.kind
				}
				if errKind == ErrMem {
					return nil, &LuaError{Val: errVal, Kind: ErrMem}
				}
				if errKind == ErrOK {
					errKind = ErrRun
				}
				if errVal.IsString() {
					if where := s.Where(1); where != "" {
						if ls, ierr := s.TryIntern(where + s.strOf(errVal)); ierr == nil {
							errVal = StringValue(ls)
						} else {
							return nil, ierr
						}
					}
				}
				return nil, &LuaError{Val: errVal, Kind: errKind}
			}
			return res, nil
		},
	}
	val, err := s.allocDynNative(wrapper)
	if err != nil {
		return nil, s.memError()
	}
	selfVal = val
	return []Value{val}, nil
}

func nativeCoroClose(s *State, args []Value) ([]Value, error) {
	co := s.cur()
	if len(args) >= 1 {
		if err := s.CheckType(args, 1, TypeThread); err != nil {
			return nil, err
		}
		co = s.asThread(args[0])
	}
	status := co.StatusString(s)
	switch status {
	case "normal":
		return nil, fmt.Errorf("cannot close a normal coroutine")
	case "running":
		if s.isMainThread(co) {
			return nil, fmt.Errorf("cannot close main thread")
		}
		return nil, errCoroCloseSelf
	case "dead", "suspended":
		ce, uerr := s.resetAndCloseThread(co, false)
		if uerr != nil {
			return nil, uerr
		}
		if ce.set {
			return []Value{FalseValue(), ce.val}, nil
		}
		return []Value{TrueValue()}, nil
	default:
		return []Value{TrueValue()}, nil
	}
}
