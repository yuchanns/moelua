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
	s.registerFunc(coro, "yield", intrNone, nativeCoroYield)
	s.registerFunc(coro, "status", intrNone, nativeCoroStatus)
	s.registerFunc(coro, "running", intrNone, nativeCoroRunning)
	s.registerFunc(coro, "isyieldable", intrNone, nativeCoroIsYieldable)
	s.registerFunc(coro, "wrap", intrNone, nativeCoroWrap)
	s.registerFunc(coro, "close", intrNone, nativeCoroClose)
	if s.memExceeded {
		return nil
	}
	return coro
}

// NewThread creates a new suspended coroutine ready to run fn (matching coroutine.create).
func (s *State) NewThread(fn Value) (*Thread, error) {
	if !fn.IsFunction() {
		return nil, fmt.Errorf("bad argument #1 to 'NewThread' (function expected)")
	}
	co, err := s.newThreadWithRoot(defaultStackSlots, defaultFrameCap, fn)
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
	ok, res, uerr := s.resumeThreadMode(co, args, -1)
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
			return nil, false, s.materializeLuaError(&LuaError{
				Val:  res[0],
				kind: errorKindFromCloseStatus(s.lastResumeErrStatus),
			})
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
		closeRes := s.closeThreadSync(co)
		if s.closeSelfPending {
			if s.nCcalls == 0 {
				s.closeSelfPending = false
			}
			return errCoroCloseSelf
		}
		if closeRes.hasErr() {
			return s.closeErrToLuaError(closeRes)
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
	co, err := s.newThreadWithRoot(defaultStackSlots, defaultFrameCap, args[0])
	if err != nil {
		return nil, err
	}
	co.stackSlice(s.arena)[0] = args[0]
	co.top = 1
	return []Value{ThreadValue(co)}, nil
}

func (s *State) takeYieldVals(co *Thread) []Value {
	// Yielding unwinds active call-depth slots on this coroutine in O(1) (matching
	// ldo.c:luaD_rawrunprotected restoring nCcalls on LUA_YIELD).
	if co.callDepthHeldCount != 0 {
		s.discardAllThreadCallDepth(co)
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

func (s *State) popResumeCallerArgs(parent *Thread, callerKeep int) {
	if callerKeep < 0 || parent == nil || parent.nframe == 0 {
		return
	}
	frames := parent.framesSlice(s.arena)
	cf := &frames[parent.nframe-1]
	if cf.kind != frameNative {
		return
	}
	newTop := cf.base + callerKeep
	st := parent.stackSlice(s.arena)
	if parent.top > newTop {
		fillNil(st[newTop:min(parent.top, len(st))])
	}
	parent.top = newTop
}

func (s *State) resumeThreadMode(co *Thread, args []Value, callerKeep int) (bool, []Value, error) {
	s.lastResumeErrStatus = closeOK
	parent := s.cur()
	// Match PUC-Rio lcorolib.c:35-40 + lapi.c:109-123: check and grow target coroutine
	// stack headroom BEFORE moving/popping caller arguments or checking coroutine status,
	// so overflow or OOM preserves caller's args and leaves co suspended and retryable.
	if !s.checkGrowStack(co, len(args), args) {
		str, err := s.Intern("too many arguments to resume")
		if err != nil {
			return false, nil, err
		}
		return false, []Value{StringValue(str)}, nil
	}
	if co == parent || co.closing {
		s.popResumeCallerArgs(parent, callerKeep)
		str1, err := s.Intern("cannot resume non-suspended coroutine")
		if err != nil {
			return false, nil, err
		}
		return false, []Value{StringValue(str1)}, nil
	}
	if co.status == ThreadDead {
		s.popResumeCallerArgs(parent, callerKeep)
		str2, err := s.Intern("cannot resume dead coroutine")
		if err != nil {
			return false, nil, err
		}
		return false, []Value{StringValue(str2)}, nil
	}
	if co.status == ThreadNormal || (co.status == ThreadOK && co.nframe > 0) {
		s.popResumeCallerArgs(parent, callerKeep)
		str3, err := s.Intern("cannot resume non-suspended coroutine")
		if err != nil {
			return false, nil, err
		}
		return false, []Value{StringValue(str3)}, nil
	}
	if co.status == ThreadOK && co.nframe == 0 {
		stack := co.stackSlice(s.arena)
		if len(stack) == 0 || stack[0].IsNil() {
			s.popResumeCallerArgs(parent, callerKeep)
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
		s.popResumeCallerArgs(parent, callerKeep)
		return false, []Value{StringValue(s.intern.fixedErrorString("C stack overflow"))}, nil
	}
	parentStatus := parent.status
	parent.status = ThreadNormal
	co.setCallerThread(s, parent)
	s.setCur(co)
	savedNCcalls := s.nCcalls
	s.nCcalls++
	defer func() {
		if co.callDepthHeldCount != 0 {
			s.discardAllThreadCallDepth(co)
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
			s.popResumeCallerArgs(parent, callerKeep)
			co.status = ThreadDead
			co.clearDeadRefs(s)
			str4, err := s.Intern("cannot resume dead coroutine")
			if err != nil {
				return false, nil, err
			}
			return false, []Value{StringValue(str4)}, nil
		}
		// Match ldo.c:923 (resume -> ccall(L, ..., 0)): starting a fresh coroutine
		// checks call-depth overflow when parent was at maxCCalls-1 (so co starts at maxCCalls).
		if s.nCcalls >= maxCCalls {
			s.popResumeCallerArgs(parent, callerKeep)
			if err := s.checkCallDepth(); err != nil {
				return s.failResume(co, err)
			}
		}
		if fn.IsNative() {
			if err := s.ensureStackWithRoots(co, 1+len(args)+8, NilValue(), args); err != nil {
				s.popResumeCallerArgs(parent, callerKeep)
				return s.failResume(co, err)
			}
			st := co.stackSlice(s.arena)
			st[0] = fn
			copy(st[1:1+len(args)], args)
			co.top = 1 + len(args)
			s.popResumeCallerArgs(parent, callerKeep)
			if intr := s.flatIntrinsicKind(fn); intr != intrNone {
				pushed, err := s.dispatchFlatIntrinsic(co, intr, 0, len(args), -1, 0, 0)
				if errors.Is(err, errYieldSentinel) {
					co.status = ThreadSuspended
					return true, s.takeYieldVals(co), nil
				}
				if err != nil {
					if errors.Is(err, errCoroCloseSelf) || s.closeSelfPending {
						return s.finishCoroCloseSelf(co)
					}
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
			res, pushed, err := s.callNativeFrame(co, fn, 0, len(args), -1, 0, 0)
			if pushed {
				goto runCoro
			}
			if errors.Is(err, errYieldSentinel) {
				co.status = ThreadSuspended
				return true, s.takeYieldVals(co), nil
			}
			if err != nil {
				if errors.Is(err, errCoroCloseSelf) || s.closeSelfPending {
					return s.finishCoroCloseSelf(co)
				}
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
			s.popResumeCallerArgs(parent, callerKeep)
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
			s.popResumeCallerArgs(parent, callerKeep)
			return s.failResume(co, err)
		}
		st := co.stackSlice(s.arena)
		copy(st[1:1+len(args)], args)
		co.top = 1 + len(args)
		s.popResumeCallerArgs(parent, callerKeep)
		if err := co.pushLuaFrame(s, cl, 0, len(args), -1); err != nil {
			return s.failResume(co, err)
		}
		if herr := s.fireLuaCallHook(co, cl); herr != nil {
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
	} else if co.status == ThreadSuspended {
		co.status = ThreadOK
		co.onResume()
		if co.hookYielded {
			s.popResumeCallerArgs(parent, callerKeep)
			// Per PUC-Rio ldo.c:927-934: resuming a coroutine suspended inside a line/count
			// hook discards resume arguments, clears atCurrentPC/isHooked, and resumes execution
			// at the interrupted instruction without re-firing its hook.
			if co.nframe > 0 {
				cf := &co.framesSlice(s.arena)[co.nframe-1]
				cf.atCurrentPC = false
				cf.isHooked = false
			}
			co.ftransfer = 0
			co.ntransfer = 0
			if !s.needsHookedRun(co) {
				co.hookYielded = false
			}
			goto runCoro
		}
		// Resuming from a real suspended frameNative (coroutine.yield): fire HookReturn
		// directly on the live frameNative, pop it, place resume arguments at cf.funcIdx,
		// and let runCoro / prepareLuaFrame complete any frame below it.
		cf := &co.framesSlice(s.arena)[co.nframe-1]
		dst := cf.funcIdx
		nres := cf.nresults
		if co.hookMask&HookMaskRet != 0 && !co.inHook && !co.suppressHook {
			var herr error
			if serr := s.ensureStackWithRoots(co, dst+1+len(args), NilValue(), args); serr != nil {
				s.popResumeCallerArgs(parent, callerKeep)
				herr = serr
			} else {
				st := co.stackSlice(s.arena)
				if len(args) > 0 {
					copy(st[dst+1:dst+1+len(args)], args)
				}
				s.popResumeCallerArgs(parent, callerKeep)
				co.top = dst + 1 + len(args)
				herr = s.fireHookTransfer(co, HookReturn, -1, co.top, 1, len(args))
				st = co.stackSlice(s.arena)
				if herr == nil && len(args) > 0 {
					updated := make([]Value, len(args))
					copy(updated, st[dst+1:dst+1+len(args)])
					args = updated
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
		co.popNativeFrameClean(s)
		if nres == 0 && len(args) == 0 {
			co.top = dst
		} else if err := co.placeResults(s, dst, args, nres); err != nil {
			s.popResumeCallerArgs(parent, callerKeep)
			if !s.handleError(co, 0, err) {
				if s.closeSelfPending {
					return s.finishCoroCloseSelf(co)
				}
				return s.failResume(co, err)
			}
			goto runCoro
		}
		if callerKeep >= 0 {
			s.popResumeCallerArgs(parent, callerKeep)
		}
		if nres >= 0 && co.nframe > 0 {
			if topCF := &co.framesSlice(s.arena)[co.nframe-1]; topCF.kind == frameLua && topCF.clRef != arena.NullRef {
				if end := topCF.base + int(s.boundProtoOf(s.frameClosure(topCF)).maxStack); co.top < end {
					co.top = end
				}
			}
		}
		if co.nframe == 0 {
			co.closeAllSync(s, 0, closeKeepTop, NilValue())
			co.status = ThreadDead
			n := co.top
			if n <= 0 {
				co.clearDeadRefs(s)
				return true, nil, nil
			}
			res := make([]Value, n)
			copy(res, co.stackSlice(s.arena)[:n])
			co.clearDeadRefs(s)
			return true, res, nil
		}
	}

runCoro:
	err := s.runThread(co, 0)
	if uerr := co.takeUncaughtErr(s); uerr != nil {
		err = uerr
	}
	if err == errYieldSentinel || errors.Is(err, errYieldSentinel) {
		co.status = ThreadSuspended
		return true, s.takeYieldVals(co), nil
	}
	if err == errCoroCloseSelf || errors.Is(err, errCoroCloseSelf) || s.closeSelfPending {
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

// closeThreadSync closes a dead or suspended coroutine (matching lstate.c:315-338
// lua_closethread), reading any live dead-coroutine error BEFORE resetting frames.
func (s *State) closeThreadSync(co *Thread) closeSyncResult {
	initStatus, errVal := co.deadError(s)
	co.closing = true
	co.hookYielded = false
	s.discardAllThreadCallDepth(co)
	co.nframe = 0
	co.clearCloseScope()
	co.errFuncSlot = 0
	co.nny++
	closeRes := co.closeAllSync(s, 0, initStatus, errVal)
	co.nny--
	co.closing = false
	co.status = ThreadDead
	co.clearDeadRefs(s)
	co.errStatus = closeOK
	co.errOnStack = false
	co.errObj = NilValue()
	return closeRes
}

func (s *State) failResume(co *Thread, err error) (bool, []Value, error) {
	conv := s.convertRuntimeError(co, err, false)
	rawVal := conv.val
	ev := s.normalizeErrVal(rawVal)
	errStatus := conv.status
	s.discardAllThreadCallDepth(co)
	co.clearCloseScope()
	s.lastResumeErrStatus = errStatus
	co.status = ThreadDead
	co.errStatus = errStatus
	co.errOnStack = false
	co.errObj = NilValue()
	if errStatus != closeErrMem {
		if errIsOnStack(err) && co.nframe > 0 && co.top > 0 {
			// Match PUC-Rio ldebug.c:849-852 (luaG_errormsg): normalize a nil error object
			// sitting at L->top - 1 to "<no error object>" after xpcall handlers are bypassed.
			if st := co.stackSlice(s.arena); co.top-1 < len(st) {
				if rawVal.IsNil() {
					st[co.top-1] = ev
				}
				co.errOnStack = true
			} else {
				co.errObj = ev
			}
		} else if co.nframe > 0 {
			// Match PUC-Rio lstate.h:135-142 (EXTRA_STACK), ldo.c:112-123, 992-995, and
			// lcorolib.c:48-52: push the error onto co.top using an already-allocated
			// physical slack slot when available so writing a single dead-coroutine error
			// does not force a full next-call stack growth under tight memory limits.
			top := co.top
			if base := co.framesSlice(s.arena)[co.nframe-1].base; top < base {
				top = base
			}
			if top >= co.stackLen {
				_ = s.ensureStackWithRoots(co, top+1, ev, nil)
			}
			if st := co.stackSlice(s.arena); top < len(st) {
				st[top] = ev
				co.top = top + 1
				co.noteStack(co.top)
				co.errOnStack = true
			} else {
				co.errObj = ev
			}
		} else {
			co.errObj = ev
		}
	}
	co.clearUnusedRefs(s)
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
	s.discardAllThreadCallDepth(co)
	co.nframe = 0
	co.clearCloseScope()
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
	co.errOnStack = false
	if closeRes.hasErr() {
		s.lastResumeErrStatus = closeRes.status
		co.errStatus = closeRes.status
		if closeRes.status == closeErrMem {
			co.errObj = NilValue()
		} else {
			co.errObj = closeRes.errVal
		}
		return false, []Value{closeRes.errVal}, nil
	}
	co.errStatus = closeOK
	co.errObj = NilValue()
	return true, nil, nil
}

// checkResumeResults ensures caller has stack space for len(res)+1 resumed results (lcorolib.c:42-46).
// Fast-paths when caller already has enough stack slots; on the slow path, ends this
// call's single nativeArgsDepth borrow (args were already consumed and popped by
// resumeThreadMode) so checkGrowStack can reallocate caller.stackRef in place while
// preserving any outer native borrow (nativeArgsDepth > 1) and keeping res rooted.
// Under a memory limit, if stack growth still fails while co holds an empty reusable
// yield buffer, reclaim co's buffer and retry once before reporting failure.
func (s *State) checkResumeResults(caller, co *Thread, res []Value) bool {
	if caller.top >= 0 && caller.top+len(res)+(stackSlack+1) < caller.stackLen {
		return true
	}
	return s.checkResumeResultsSlow(co, res)
}

//go:noinline
func (s *State) checkResumeResultsSlow(co *Thread, res []Value) bool {
	caller := s.cur()
	if caller.nativeArgsDepth > 0 {
		caller.finishNativeArgs(s, nil)
	}
	n := len(res) + 1
	if s.memLimit > 0 && co.yieldValsLen == 0 && co.yieldValsRef != arena.NullRef {
		s.mem.EnterStopEmergency()
		ok := s.checkGrowStack(caller, n, nil)
		s.mem.LeaveStopEmergency()
		if ok {
			return true
		}
		if !caller.checkStack(n) {
			return false
		}
		co.freeYieldVals(s.arena)
	}
	return s.checkGrowStack(caller, n, res)
}

func nativeCoroResume(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.typeArgErr(1, "coroutine.resume", "thread", NilValue(), false)
	}
	if !args[0].IsThread() {
		return nil, s.typeArgErr(1, "coroutine.resume", "thread", args[0], true)
	}
	co := s.asThread(args[0])
	resumeArgs := args[1:]
	ok, res, uerr := s.resumeThreadMode(co, resumeArgs, 1)
	if uerr != nil {
		return nil, uerr
	}
	if ok && !s.checkResumeResults(s.cur(), co, res) {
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
			stackBytesForSlots(defaultStackSlots),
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
	co, err := s.newThreadInTx(&tx, defaultStackSlots, defaultFrameCap)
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
			ok, res, uerr := s.resumeThreadMode(co, callArgs, 0)
			if uerr != nil {
				return nil, uerr
			}
			if ok && !s.checkResumeResults(s.cur(), co, res) {
				return nil, fmt.Errorf("too many results to resume")
			}
			if !ok {
				errStatus := s.lastResumeErrStatus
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
				// Match lcorolib.c:35-38,48-52,77-90 (auxresume + luaB_auxwrap):
				// 1) push initial error above caller.top (preserving un-moved args when
				//    lua_checkstack(co, narg) rejected before lua_xmove);
				// 2) if co errored (stat != LUA_OK && stat != LUA_YIELD), lua_closethread(co, L)
				//    closes TBC vars and lua_xmove(co, L, 1) pushes the post-close error next;
				// 3) luaL_where + lua_concat replaces top slot before lua_error(L) (onStack: true).
				caller := s.cur()
				var wrapTop int
				hasWrapFrame := false
				if caller != nil && caller.nframe > 0 {
					frames := caller.framesSlice(s.arena)
					if cf := &frames[caller.nframe-1]; cf.kind == frameNative {
						hasWrapFrame = true
						wrapTop = caller.top
						if err := s.ensureStackWithRoots(caller, wrapTop+2+4, errVal, nil); err != nil {
							return nil, err
						}
						caller.stackSlice(s.arena)[wrapTop] = errVal
						caller.top = wrapTop + 1
						caller.noteStack(caller.top)
					}
				}
				if !wasActive && co.status == ThreadDead && co.errStatus != closeOK {
					closeRes := s.closeThreadSync(co)
					errVal = closeRes.errVal
					errStatus = closeRes.status
					if s.closeSelfPending {
						return nil, errCoroCloseSelf
					}
					if hasWrapFrame {
						if err := s.ensureStackWithRoots(caller, wrapTop+2+4, errVal, nil); err != nil {
							return nil, err
						}
						caller.stackSlice(s.arena)[wrapTop+1] = errVal
						caller.top = wrapTop + 2
						caller.noteStack(caller.top)
					}
				}
				if errStatus == closeErrMem {
					return nil, &LuaError{Val: errVal, kind: ErrorMemory, onStack: hasWrapFrame}
				}
				if errVal.IsString() {
					if where := s.errorWhere(1); where != "" {
						if ls, ierr := s.Intern(where + s.asString(errVal).Str()); ierr == nil {
							errVal = StringValue(ls)
							if hasWrapFrame && caller.top > wrapTop {
								caller.stackSlice(s.arena)[caller.top-1] = errVal
							}
						} else {
							return nil, ierr
						}
					}
				}
				if s.isMemErrString(errVal) {
					return nil, &LuaError{Val: errVal, kind: ErrorMemory, onStack: hasWrapFrame}
				}
				return nil, &LuaError{Val: errVal, onStack: hasWrapFrame}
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
		closeRes := s.closeThreadSync(co)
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
