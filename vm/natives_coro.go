package vm

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

func (s *State) initCoroLib() *Table {
	coro, err := s.NewTable(0, 10)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(TableValue(coro))
	s.registerFunc(coro, "create", intrNone, nativeCoroCreate)
	s.registerFunc(coro, "resume", intrNone, nativeCoroResume)
	yieldFn := s.registerFunc(coro, "yield", intrNone, nativeCoroYield)
	s.registerFunc(coro, "status", intrNone, nativeCoroStatus)
	s.registerFunc(coro, "running", intrNone, nativeCoroRunning)
	s.registerFunc(coro, "isyieldable", intrNone, nativeCoroIsYieldable)
	s.registerFunc(coro, "wrap", intrNone, nativeCoroWrap)
	s.registerFunc(coro, "close", intrNone, nativeCoroClose)
	if s.memExceeded {
		return nil
	}
	s.builtinCoroYield = yieldFn
	return coro
}

// NewThread creates a new suspended coroutine ready to run fn (matching coroutine.create).
func (s *State) NewThread(fn Value) (*Thread, error) {
	if !fn.IsFunction() {
		return nil, fmt.Errorf("bad argument #1 to 'NewThread' (function expected)")
	}
	co, err := s.newThreadWithRoot(128, defaultFrameCap, fn)
	if err != nil {
		return nil, err
	}
	co.stackSlice(s.arena)[0] = fn
	co.top = 1
	return co, nil
}

// Resume resumes co with args. It returns (results, yielded, err):
//   - yielded == true, err == nil: co suspended via coroutine.yield(results...)
//   - yielded == false, err == nil: co returned normally with results
//   - err != nil: co errored (LuaError) or closed itself.
func (s *State) Resume(co *Thread, args ...Value) ([]Value, bool, error) {
	if co == nil {
		return nil, false, fmt.Errorf("cannot resume nil thread")
	}
	if !s.ownsThread(co) {
		return nil, false, fmt.Errorf("cannot resume thread belonging to another State")
	}
	if s.nCcalls == 0 {
		s.closeSelfPending = false
	}
	ok, res, uerr := s.resumeThread(co, args)
	if uerr == nil && s.closeSelfPending {
		uerr = errCoroCloseSelf
	}
	if s.nCcalls == 0 {
		s.closeSelfPending = false
	}
	if uerr != nil {
		return nil, false, uerr
	}
	if !ok {
		if len(res) > 0 {
			return nil, false, s.materializeLuaError(&LuaError{Val: res[0]})
		}
		return nil, false, fmt.Errorf("coroutine error")
	}
	return res, co.status == ThreadSuspended, nil
}

// CloseThread closes a suspended or dead coroutine, running all pending <close>
// metamethods (matching coroutine.close).
func (s *State) CloseThread(co *Thread) error {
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
		if s.nCcalls == 0 {
			s.closeSelfPending = false
		}
		savedNCcalls := s.nCcalls
		defer func() {
			s.nCcalls = savedNCcalls
			if s.nCcalls == 0 {
				s.closeSelfPending = false
			}
		}()
		co.closing = true
		co.hookYielded = false
		co.nframe = 0
		co.nny++
		initStatus := closeOK
		errVal := NilValue()
		if co.status == ThreadDead && !co.errObj.IsNil() {
			initStatus = closeErrRun
			errVal = co.errObj
		}
		closeRes := co.closeAllSync(s, 0, initStatus, errVal)
		co.nny--
		co.closing = false
		co.status = ThreadDead
		co.clearDeadRefs(s)
		co.errObj = NilValue()
		if s.closeSelfPending {
			if s.nCcalls == 0 {
				s.closeSelfPending = false
			}
			return errCoroCloseSelf
		}
		if closeRes.hasErr() {
			return s.materializeLuaError(&LuaError{
				Val:      closeRes.errVal,
				isMemErr: closeRes.status == closeErrMem,
				isErrErr: closeRes.status == closeErrErr,
			})
		}
		return nil
	default:
		return nil
	}
}

func nativeCoroCreate(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || !args[0].IsFunction() {
		got := "no value"
		if len(args) >= 1 {
			got = s.objTypeName(args[0])
		}
		return nil, fmt.Errorf("bad argument #1 to 'create' (function expected, got %s)", got)
	}
	co, err := s.newThreadWithRoot(128, defaultFrameCap, args[0])
	if err != nil {
		return nil, err
	}
	co.stackSlice(s.arena)[0] = args[0]
	co.top = 1
	return []Value{ThreadValue(co)}, nil
}

func (s *State) takeYieldVals(co *Thread) []Value {
	// Yielding unwinds active C-stack slots on this coroutine in O(1) (matching
	// ldo.c:luaD_rawrunprotected restoring nCcalls on LUA_YIELD).
	if co.cStackHeldCount != 0 {
		s.discardAllThreadCStack(co)
	}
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

func (s *State) resumeThread(co *Thread, args []Value) (bool, []Value, error) {
	s.lastResumeErrIsMem = false
	if co == s.cur() || co.closing {
		str1, err := s.Intern("cannot resume non-suspended coroutine")
		if err != nil {
			return false, nil, err
		}
		return false, []Value{StringValue(str1)}, nil
	}
	if co.status == ThreadDead {
		str2, err := s.Intern("cannot resume dead coroutine")
		if err != nil {
			return false, nil, err
		}
		return false, []Value{StringValue(str2)}, nil
	}
	if co.status == ThreadNormal || (co.status == ThreadOK && co.nframe > 0) {
		str3, err := s.Intern("cannot resume non-suspended coroutine")
		if err != nil {
			return false, nil, err
		}
		return false, []Value{StringValue(str3)}, nil
	}
	if co.status == ThreadOK && co.nframe == 0 {
		stack := co.stackSlice(s.arena)
		if len(stack) == 0 || stack[0].IsNil() {
			co.status = ThreadDead
			co.clearDeadRefs(s)
			str4, err := s.Intern("cannot resume dead coroutine")
			if err != nil {
				return false, nil, err
			}
			return false, []Value{StringValue(str4)}, nil
		}
	}
	if s.nCcalls >= maxCCalls {
		return false, []Value{StringValue(s.intern.fixedErrorString("C stack overflow"))}, nil
	}
	// Match PUC-Rio lcorolib.c:35-38: check target coroutine stack headroom before
	// moving arguments or changing coroutine status so co remains suspended on overflow.
	if !co.checkStack(len(args)) {
		str, err := s.Intern("too many arguments to resume")
		if err != nil {
			return false, nil, err
		}
		return false, []Value{StringValue(str)}, nil
	}
	parent := s.cur()
	parentStatus := parent.status
	parent.status = ThreadNormal
	co.setCallerThread(s, parent)
	co.lastErrNative = NilValue()
	s.setCur(co)
	savedNCcalls := s.nCcalls
	s.nCcalls++
	defer func() {
		if co.cStackHeldCount != 0 {
			s.discardAllThreadCStack(co)
		}
		s.nCcalls = savedNCcalls
		co.setCallerThread(s, nil)
		s.setCur(parent)
		parent.status = parentStatus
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
			str4, err := s.Intern("cannot resume dead coroutine")
			if err != nil {
				return false, nil, err
			}
			return false, []Value{StringValue(str4)}, nil
		}
		// Match ldo.c:923 (resume -> ccall(L, ..., 0)): starting a fresh coroutine
		// checks C-stack overflow when parent was at maxCCalls-1 (so co starts at maxCCalls).
		if s.nCcalls >= maxCCalls {
			if err := s.checkCStack(); err != nil {
				return s.failResume(co, err)
			}
		}
		if fn.IsNative() {
			if err := s.ensureStackWithRoots(co, 1+len(args), NilValue(), args); err != nil {
				return s.failResume(co, err)
			}
			st := co.stackSlice(s.arena)
			st[0] = fn
			copy(st[1:1+len(args)], args)
			co.top = 1 + len(args)
			if intr := s.flatIntrinsicKind(fn, st[1:1+len(args)]); intr != intrNone {
				pushed, err := s.dispatchFlatIntrinsic(co, -1, false, intr, 0, len(args), -1, 0)
				if errors.Is(err, errYieldSentinel) {
					co.status = ThreadSuspended
					return true, s.takeYieldVals(co), nil
				}
				if err != nil {
					if errors.Is(err, errCoroCloseSelf) || s.closeSelfPending {
						return s.finishCoroCloseSelf(co)
					}
					co.stackSlice(s.arena)[0] = NilValue()
					return s.failResume(co, err)
				}
				if pushed || co.nframe > 0 {
					goto runCoro
				}
				co.status = ThreadDead
				n := max(co.top, 0)
				out := make([]Value, n)
				copy(out, co.stackSlice(s.arena)[:n])
				co.clearDeadRefs(s)
				return true, out, nil
			}
			res, _, err := s.callNativeHooked(co, fn, 0, len(args), 0)
			if errors.Is(err, errYieldSentinel) {
				co.status = ThreadSuspended
				co.yieldDst = 0
				co.yieldNRes = -1
				co.yieldedNative = true
				co.yieldNativeFn = fn
				return true, s.takeYieldVals(co), nil
			}
			if err != nil {
				if errors.Is(err, errCoroCloseSelf) || s.closeSelfPending {
					return s.finishCoroCloseSelf(co)
				}
				co.stackSlice(s.arena)[0] = NilValue()
				return s.failResume(co, err)
			}
			co.status = ThreadDead
			if len(res) > 0 && slicesOverlapValues(res, co.stackSlice(s.arena)) {
				cp := make([]Value, len(res))
				copy(cp, res)
				res = cp
			}
			co.clearDeadRefs(s)
			return true, res, nil
		}
		if !fn.IsClosure() {
			co.status = ThreadDead
			co.clearDeadRefs(s)
			str6, err := s.Intern("cannot resume non-function coroutine")
			if err != nil {
				return false, nil, err
			}
			return false, []Value{StringValue(str6)}, nil
		}
		cl := s.asClosure(fn)
		bp := s.boundProtoOf(cl)
		if err := s.ensureStackWithRoots(co, 1+len(args)+int(bp.maxStack), NilValue(), args); err != nil {
			return s.failResume(co, err)
		}
		st := co.stackSlice(s.arena)
		copy(st[1:1+len(args)], args)
		co.top = 1 + len(args)
		if err := co.pushLuaFrame(s, cl, 0, len(args), -1); err != nil {
			return s.failResume(co, err)
		}
		if co.hookMask&HookMaskCall != 0 && !co.inHook && !co.suppressHook {
			if herr := s.fireHook(co, HookCall, -1); herr != nil {
				if errors.Is(herr, errCoroCloseSelf) {
					return s.finishCoroCloseSelf(co)
				}
				if !s.handleError(co, 0, herr) {
					if s.closeSelfPending {
						return s.finishCoroCloseSelf(co)
					}
					return s.failResume(co, herr)
				}
			}
		}
	} else if co.status == ThreadSuspended {
		co.status = ThreadOK
		co.onResume()
		if co.hookYielded {
			// Per PUC-Rio ldo.c:927-934: resuming a coroutine suspended inside a line/count
			// hook discards resume arguments, clears atCurrentPC, and resumes execution at
			// the interrupted instruction without re-firing its hook.
			if co.nframe > 0 {
				co.framesSlice(s.arena)[co.nframe-1].atCurrentPC = false
			}
			if !s.needsHookedRun(co) {
				co.hookYielded = false
			}
			goto runCoro
		}
		yieldedNative := co.yieldedNative
		yieldNativeFn := co.yieldNativeFn
		co.yieldedNative = false
		co.yieldNativeFn = NilValue()
		if yieldedNative && co.hookMask&HookMaskRet != 0 && !co.inHook && !co.suppressHook {
			dst := co.yieldDst
			var herr error
			if ferr := s.ensureFrameCapWithRoots(co, co.nframe+1, yieldNativeFn, args); ferr != nil {
				herr = ferr
			} else if serr := s.ensureStackWithRoots(co, dst+1+len(args)+4, yieldNativeFn, args); serr != nil {
				herr = serr
			} else {
				st := co.stackSlice(s.arena)
				if !yieldNativeFn.IsNil() {
					st[dst] = yieldNativeFn
				}
				if len(args) > 0 {
					copy(st[dst+1:dst+1+len(args)], args)
				}
				if end := dst + 1 + len(args); co.top < end {
					co.top = end
				}
				co.framesSlice(s.arena)[co.nframe] = callFrame{
					kind:      frameNative,
					base:      dst + 1,
					funcIdx:   dst,
					nativeFn:  yieldNativeFn,
					ftransfer: 1,
					ntransfer: uint16(len(args)),
					dirty:     true,
				}
				co.nframe++
				herr = s.fireHook(co, HookReturn, -1)
				st = co.stackSlice(s.arena)
				if herr == nil && len(args) > 0 {
					updated := make([]Value, len(args))
					copy(updated, st[dst+1:dst+1+len(args)])
					args = updated
				}
				co.nframe--
				if len(args) > 0 {
					fillNil(st[dst+1 : dst+1+len(args)])
				}
				if co.yieldNRes == 0 {
					st[dst] = NilValue()
				}
			}
			if herr != nil {
				if errors.Is(herr, errCoroCloseSelf) {
					return s.finishCoroCloseSelf(co)
				}
				if !s.handleError(co, 0, herr) {
					if s.closeSelfPending {
						return s.finishCoroCloseSelf(co)
					}
					return s.failResume(co, herr)
				}
				goto runCoro
			}
		}
		needSlots := max(len(args), co.yieldNRes)
		if err := s.ensureStackWithRoots(co, co.yieldDst+needSlots, NilValue(), args); err != nil {
			if !s.handleError(co, 0, err) {
				if s.closeSelfPending {
					return s.finishCoroCloseSelf(co)
				}
				return s.failResume(co, err)
			}
			goto runCoro
		}
		if err := co.placeResults(s, co.yieldDst, args, co.yieldNRes); err != nil {
			if !s.handleError(co, 0, err) {
				if s.closeSelfPending {
					return s.finishCoroCloseSelf(co)
				}
				return s.failResume(co, err)
			}
			goto runCoro
		}
		for co.nframe > 0 && co.framesSlice(s.arena)[co.nframe-1].finish != finishNone {
			cf := &co.framesSlice(s.arena)[co.nframe-1]
			cont, cerr := s.completeFinishOp(co, cf, 0)
			if errors.Is(cerr, errYieldSentinel) {
				co.status = ThreadSuspended
				return true, s.takeYieldVals(co), nil
			}
			if cerr != nil {
				if errors.Is(cerr, errCoroCloseSelf) {
					return s.finishCoroCloseSelf(co)
				}
				if !s.handleError(co, 0, cerr) {
					if s.closeSelfPending {
						return s.finishCoroCloseSelf(co)
					}
					return s.failResume(co, cerr)
				}
				break
			}
			if cont || co.nframe == 0 {
				break
			}
		}
		if co.nframe == 0 {
			co.closeAllSync(s, 0, closeKeepTop, NilValue())
			co.status = ThreadDead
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
	}

runCoro:
	err := s.runThread(co, 0)
	if uerr := co.uncaughtErr(s); uerr != nil {
		err = uerr
		co.setUncaughtErr(s, nil)
	}
	if errors.Is(err, errYieldSentinel) {
		co.status = ThreadSuspended
		return true, s.takeYieldVals(co), nil
	}
	if errors.Is(err, errCoroCloseSelf) || s.closeSelfPending {
		return s.finishCoroCloseSelf(co)
	}
	if err != nil {
		return s.failResume(co, err)
	}
	co.closeAllSync(s, 0, closeKeepTop, NilValue())
	co.status = ThreadDead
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

func (s *State) failResume(co *Thread, err error) (bool, []Value, error) {
	ev := s.runtimeErrorToValue(co, err)
	s.discardAllThreadCStack(co)
	s.lastResumeErrIsMem = isMemError(err)
	co.status = ThreadDead
	co.clearUnusedRefs(s)
	co.errObj = ev
	return false, []Value{ev}, nil
}

func (s *State) finishCoroCloseSelf(co *Thread) (bool, []Value, error) {
	liveNCcalls := int(s.closeSelfNCcalls)
	s.closeSelfPending = false
	s.closeSelfNCcalls = 0
	co.closing = true
	co.hookYielded = false
	// Match lstate.c:315-337 (lua_closethread): reset frames/errfunc while carrying
	// the live nCcalls from the coroutine.close() call site into __close.
	s.discardAllThreadCStack(co)
	co.nframe = 0
	co.errFuncSlot = 0
	if liveNCcalls > 0 {
		s.nCcalls = liveNCcalls
	}
	co.nny++
	closeRes := co.closeAllSync(s, 0, closeOK, NilValue())
	co.nny--
	co.closing = false
	co.status = ThreadDead
	co.clearDeadRefs(s)
	if closeRes.hasErr() {
		co.errObj = closeRes.errVal
		return false, []Value{closeRes.errVal}, nil
	}
	co.errObj = NilValue()
	return true, nil, nil
}

func nativeCoroResume(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || !args[0].IsThread() {
		got := "no value"
		if len(args) >= 1 {
			got = s.objTypeName(args[0])
		}
		return nil, fmt.Errorf("bad argument #1 to 'resume' (thread expected, got %s)", got)
	}
	co := s.asThread(args[0])
	resumeArgs := args[1:]
	ok, res, uerr := s.resumeThread(co, resumeArgs)
	if uerr != nil {
		return nil, uerr
	}
	// Match lcorolib.c:39-42: lua_xmove popped resumeArgs from the caller before checking nres+1.
	if ok && !s.cur().checkStackAt(s.cur().top-len(resumeArgs), len(res)+1) {
		str, err := s.Intern("too many results to resume")
		if err != nil {
			return nil, err
		}
		return []Value{FalseValue(), StringValue(str)}, nil
	}
	out := make([]Value, 1+len(res))
	out[0] = BoolValue(ok)
	copy(out[1:], res)
	return out, nil
}

func nativeCoroYield(s *State, args []Value) ([]Value, error) {
	th := s.cur()
	if !th.IsYieldable() {
		if s.isMainThread(th) {
			str7, err := s.Intern("attempt to yield from outside a coroutine")
			if err != nil {
				return nil, err
			}
			return nil, &LuaError{Val: StringValue(str7)}
		}
		str8, err := s.Intern("attempt to yield across a C-call boundary")
		if err != nil {
			return nil, err
		}
		return nil, &LuaError{Val: StringValue(str8)}
	}
	if err := th.setYieldVals(s, args); err != nil {
		return nil, s.memError()
	}
	return nil, errYieldSentinel
}

func nativeCoroStatus(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || !args[0].IsThread() {
		got := "no value"
		if len(args) >= 1 {
			got = s.objTypeName(args[0])
		}
		return nil, fmt.Errorf("bad argument #1 to 'status' (thread expected, got %s)", got)
	}
	str9, err := s.Intern(s.asThread(args[0]).StatusString(s))
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(str9)}, nil
}

func nativeCoroRunning(s *State, _ []Value) ([]Value, error) {
	cur := s.cur()
	isMain := s.isMainThread(cur)
	return []Value{ThreadValue(cur), BoolValue(isMain)}, nil
}

func nativeCoroIsYieldable(s *State, args []Value) ([]Value, error) {
	th := s.cur()
	if len(args) >= 1 {
		if !args[0].IsThread() {
			return nil, fmt.Errorf("bad argument #1 to 'isyieldable' (thread expected, got %s)", s.objTypeName(args[0]))
		}
		th = s.asThread(args[0])
	}
	return []Value{BoolValue(th.IsYieldable())}, nil
}

func nativeCoroWrap(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || !args[0].IsFunction() {
		got := "no value"
		if len(args) >= 1 {
			got = s.objTypeName(args[0])
		}
		return nil, fmt.Errorf("bad argument #1 to 'wrap' (function expected, got %s)", got)
	}
	var tx arena.ReserveTx
	if s.memLimit > 0 {
		sizes := [5]int{
			int(unsafe.Sizeof(Thread{})),
			128 * int(unsafe.Sizeof(Value{})),
			defaultFrameCap * int(unsafe.Sizeof(callFrame{})),
			int(unsafe.Sizeof(ArenaNative{})),
			int(unsafe.Sizeof(Value{})),
		}
		var err error
		tx, err = s.beginReplaceTx(sizes[:], nil, 0, 0, 1, args[0], NilValue(), NilValue(), nil)
		if err != nil {
			return nil, err
		}
		defer tx.Release(&s.mem)
	}
	co, err := s.newThreadInTx(&tx, 128, defaultFrameCap)
	if err != nil {
		return nil, err
	}
	co.stackSlice(s.arena)[0] = args[0]
	co.top = 1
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
			wasActive := co == s.cur() || co.status == ThreadNormal
			ok, res, uerr := s.resumeThread(co, callArgs)
			if uerr != nil {
				return nil, uerr
			}
			// Match lcorolib.c:39-42: lua_xmove popped callArgs from the caller before checking nres+1.
			if ok && !s.cur().checkStackAt(s.cur().top-len(callArgs), len(res)+1) {
				return nil, fmt.Errorf("too many results to resume")
			}
			if !ok {
				errIsMem := s.lastResumeErrIsMem
				var errVal Value
				if len(res) > 0 {
					errVal = res[0]
				} else {
					str10, err := s.Intern("error in wrapped coroutine")
					if err != nil {
						return nil, err
					}
					errVal = StringValue(str10)
				}
				if !wasActive && co.status == ThreadDead {
					co.closing = true
					co.hookYielded = false
					s.discardAllThreadCStack(co)
					co.nframe = 0
					co.errFuncSlot = 0
					initStatus := closeErrRun
					if errIsMem {
						initStatus = closeErrMem
					}
					closeRes := co.closeAllSync(s, 0, initStatus, errVal)
					errVal = closeRes.errVal
					errIsMem = closeRes.status == closeErrMem
					co.closing = false
					co.status = ThreadDead
					co.clearDeadRefs(s)
					co.errObj = NilValue()
					if s.closeSelfPending {
						return nil, errCoroCloseSelf
					}
				}
				if errIsMem {
					return nil, &LuaError{Val: errVal, isMemErr: true}
				}
				if errVal.IsString() {
					if where := s.errorWhere(1); where != "" {
						if ls, ierr := s.Intern(where + s.asString(errVal).Str()); ierr == nil {
							errVal = StringValue(ls)
						} else {
							return nil, ierr
						}
					}
				}
				return nil, &LuaError{Val: errVal}
			}
			return res, nil
		},
	}
	val, err := s.allocArenaNativeInTx(&tx, wrapper)
	if err != nil {
		return nil, err
	}
	selfVal = val
	return []Value{val}, nil
}

func nativeCoroClose(s *State, args []Value) ([]Value, error) {
	co := s.cur()
	if len(args) >= 1 {
		if !args[0].IsThread() {
			return nil, fmt.Errorf("bad argument #1 to 'close' (thread expected, got %s)", s.objTypeName(args[0]))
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
		if !s.closeSelfPending {
			s.closeSelfPending = true
			s.closeSelfNCcalls = int32(s.nCcalls)
		}
		return nil, errCoroCloseSelf
	case "dead", "suspended":
		savedNCcalls := s.nCcalls
		defer func() { s.nCcalls = savedNCcalls }()
		co.closing = true
		co.hookYielded = false
		s.discardAllThreadCStack(co)
		co.nframe = 0
		co.errFuncSlot = 0
		co.nny++
		initStatus := closeOK
		errVal := NilValue()
		if co.status == ThreadDead && !co.errObj.IsNil() {
			initStatus = closeErrRun
			errVal = co.errObj
		}
		closeRes := co.closeAllSync(s, 0, initStatus, errVal)
		co.nny--
		co.closing = false
		co.status = ThreadDead
		co.clearDeadRefs(s)
		co.errObj = NilValue()
		if s.closeSelfPending {
			return nil, errCoroCloseSelf
		}
		if closeRes.hasErr() {
			return []Value{FalseValue(), closeRes.errVal}, nil
		}
		return []Value{TrueValue()}, nil
	default:
		return []Value{TrueValue()}, nil
	}
}
