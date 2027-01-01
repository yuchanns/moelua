package vm

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

var stdCoroFuncs = [...]NativeFunc{
	{Name: "create", Fn: nativeCoroCreate},
	{Name: "resume", Fn: nativeCoroResume},
	{Name: "yield", Fn: nativeCoroYield},
	{Name: "status", Fn: nativeCoroStatus},
	{Name: "running", Fn: nativeCoroRunning},
	{Name: "isyieldable", Fn: nativeCoroIsYieldable},
	{Name: "wrap", Fn: nativeCoroWrap},
	{Name: "close", Fn: nativeCoroClose},
}

func (s *State) initCoroLib() (*Table, error) {
	coro, err := s.NewTable(0, 10)
	if err != nil {
		return nil, err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(TableValue(coro)); err != nil {
		return nil, err
	}
	if err := s.registerStaticFuncs(coro, stdCoroFuncs[:]); err != nil {
		return nil, err
	}
	return coro, nil
}

func (s *State) newThreadWithFn(fn Value) (*Thread, error) {
	co, err := s.newThreadWithRoot(defaultStackSlots, defaultFrameCap, fn)
	if err != nil {
		return nil, err
	}
	co.stackSlice(s.arena)[0] = fn
	co.top = 1
	co.noteStack(1)
	return co, nil
}

// NewThread creates a new Lua thread (matching PUC-Rio lua_newthread / coroutine.create).
// When called with no arguments, it creates an empty thread with status ThreadOK and an empty
// stack (StatusString reports "dead" until called via CallOnThread / CallProtectedOnThread).
// When fn is provided (extra elements beyond the first are ignored), fn must be a Lua or Go
// function and is pushed onto slot 0 so the thread is ready for Resume.
func (s *State) NewThread(fn ...Value) (*Thread, error) {
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	if len(fn) == 0 {
		if err := s.gcCheckAtCur(); err != nil {
			return nil, err
		}
		return s.newThreadWithRoot(defaultStackSlots, defaultFrameCap, NilValue())
	}
	entry := fn[0]
	if !entry.IsFunction() {
		return nil, fmt.Errorf("bad argument #1 to 'NewThread' (function expected)")
	}
	if err := s.gcCheckWithVal(entry); err != nil {
		return nil, err
	}
	return s.newThreadWithFn(entry)
}

// ThreadStackValues returns a snapshot of the live Lua values on co's active stack frame
// (matching PUC-Rio lua_gettop(co) + lua_xmove inspection across all thread lifecycles):
//   - Empty thread (NewThread()): empty
//   - Fresh unstarted coroutine (NewThread(fn)): [fn]
//   - Suspended / running / normal / unclosed errored dead thread with active frames:
//     all visible live slots on the top frame (plus any off-stack dead error such as OOM)
//   - Dead thread with pending error and no frames: [errVal]
//   - Dead thread (normal return or closed): empty
func (s *State) ThreadStackValues(co *Thread) ([]Value, error) {
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	if co == nil {
		return nil, fmt.Errorf("moelua: nil thread")
	}
	if !s.ownsThread(co) {
		return nil, fmt.Errorf("moelua: thread belongs to another State")
	}
	var extraErr Value
	hasExtraErr := false
	if co.status == ThreadDead {
		st, ev := co.deadError(s)
		if st == closeOK {
			return nil, nil
		}
		if !co.errOnStack || co.nframe == 0 {
			extraErr = ev
			hasExtraErr = true
		}
	}
	if co.nframe > 0 {
		if cfIdx := s.visibleFrameAt(co, 0); cfIdx >= 0 {
			frames := co.framesSlice(s.arena)
			base := frames[cfIdx].base
			rawEnd, sentinel := frameVisibleBounds(co, frames, cfIdx)
			stack := co.stackSlice(s.arena)
			if rawEnd > len(stack) {
				rawEnd = len(stack)
			}
			n := 0
			if rawEnd > base {
				n = rawEnd - base
				if sentinel >= base && sentinel < rawEnd {
					n--
				}
			}
			total := n
			if hasExtraErr {
				total++
			}
			if total == 0 {
				return nil, nil
			}
			out := make([]Value, 0, total)
			if sentinel >= base && sentinel < rawEnd {
				out = append(out, stack[base:sentinel]...)
				out = append(out, stack[sentinel+1:rawEnd]...)
			} else if rawEnd > base {
				out = append(out, stack[base:rawEnd]...)
			}
			if hasExtraErr {
				out = append(out, extraErr)
			}
			return out, nil
		}
	}
	if hasExtraErr {
		return []Value{extraErr}, nil
	}
	top := co.top
	if top <= 0 {
		return nil, nil
	}
	stack := co.stackSlice(s.arena)
	if top > len(stack) {
		top = len(stack)
	}
	if top <= 0 {
		return nil, nil
	}
	out := make([]Value, top)
	copy(out, stack[:top])
	return out, nil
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
		s.clearCloseSelf(co)
	}
	ok, res, uerr := s.resumeThreadMode(co, args, resumeHost)
	if uerr == nil && co.closeSelfPending {
		uerr = errCoroCloseSelf
	}
	if s.nCcalls == 0 {
		s.clearCloseSelf(co)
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

// CloseThread closes a suspended, dead, or currently running non-main coroutine,
// running all pending <close> metamethods (matching coroutine.close / lua_closethread).
func (s *State) CloseThread(co *Thread) error {
	if co == nil {
		return fmt.Errorf("cannot close nil thread")
	}
	if !s.ownsThread(co) {
		return fmt.Errorf("cannot close thread belonging to another State")
	}
	if co.status == ThreadNormal && !s.isMainThread(co) {
		return fmt.Errorf("cannot close a normal coroutine")
	}
	switch co.StatusString(s) {
	case "normal":
		return fmt.Errorf("cannot close a normal coroutine")
	case "running":
		if s.isMainThread(co) {
			return fmt.Errorf("cannot close main thread")
		}
		s.markCloseSelf(co)
		return errCoroCloseSelf
	case "dead", "suspended":
		cur := s.cur()
		if s.nCcalls == 0 {
			s.clearCloseSelf(cur)
		}
		wasCurClosing := cur != nil && cur.closeSelfPending
		savedNCcalls := s.nCcalls
		defer func() {
			s.nCcalls = savedNCcalls
			if s.nCcalls == 0 {
				s.clearCloseSelf(s.cur())
			}
		}()
		closeRes := s.closeThreadSync(co)
		if s.collector == nil {
			return ErrStateClosed
		}
		if cur = s.cur(); !wasCurClosing && cur != nil && cur.closeSelfPending {
			if s.nCcalls == 0 {
				s.clearCloseSelf(cur)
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
		var arg0 Value
		if len(args) >= 1 {
			arg0 = args[0]
		}
		return nil, s.typeArgErr(1, "function", arg0, len(args) >= 1)
	}
	if err := s.gcCheckAtCur(); err != nil {
		return nil, err
	}
	// Match lcorolib.c:99-101: re-read argument slot 1 after lua_newthread's GC check.
	fn := s.nativeArgSlot(0, args[0])
	co, err := s.newThreadWithFn(fn)
	if err != nil {
		return nil, err
	}
	return []Value{ThreadValue(co)}, nil
}

type resumeMode uint8

const (
	resumeHost resumeMode = iota // Go State.Resume: no caller arg pop, no caller stack check, no ok prefix
	resumeLua                    // Lua coroutine.resume: keep 1 caller slot, check caller stack, prepend bool ok
	resumeWrap                   // Lua coroutine.wrap: keep 0 caller slots, check caller stack, no ok prefix
)

func (m resumeMode) checkCaller() bool { return m != resumeHost }
func (m resumeMode) prependOK() bool   { return m == resumeLua }
func (m resumeMode) callerKeep() int {
	switch m {
	case resumeLua:
		return 1
	case resumeWrap:
		return 0
	default:
		return -1
	}
}

var errTooManyResumeResults = errors.New("too many results to resume")

func (s *State) restoreResumedParent(co, parent *Thread, parentStatus ThreadStatus, savedNCcalls int) {
	if co.callDepthHeldCount != 0 {
		s.discardAllThreadCallDepth(co)
	}
	s.nCcalls = savedNCcalls
	co.setCallerThread(s, nil)
	s.setCur(parent)
	parent.status = parentStatus
}

func (s *State) resumeFailVal(val Value, mode resumeMode) (bool, []Value, error) {
	if mode.prependOK() {
		return false, []Value{BoolValue(false), val}, nil
	}
	return false, []Value{val}, nil
}

func (s *State) resumeFailMsg(msg string, mode resumeMode) (bool, []Value, error) {
	str, err := s.Intern(msg)
	if err != nil {
		return false, nil, err
	}
	return s.resumeFailVal(StringValue(str), mode)
}

func (s *State) resumeTooManyResults(mode resumeMode) (bool, []Value, error) {
	if mode.prependOK() {
		return s.resumeFailMsg("too many results to resume", mode)
	}
	return false, nil, errTooManyResumeResults
}

func packResumeOK(src []Value, mode resumeMode) []Value {
	if !mode.prependOK() {
		if len(src) == 0 {
			return nil
		}
		out := make([]Value, len(src))
		copy(out, src)
		return out
	}
	out := make([]Value, 1+len(src))
	out[0] = BoolValue(true)
	copy(out[1:], src)
	return out
}

func (s *State) finishYieldResume(co, parent *Thread, mode resumeMode) (bool, []Value, error) {
	co.status = ThreadSuspended
	start, count := int(co.yieldStart), int(co.yieldCount)
	co.yieldStart = 0
	co.yieldCount = 0
	if mode.checkCaller() && !s.checkResumeResults(parent, co, count, nil) {
		co.finishYieldPop(s, start, count)
		return s.resumeTooManyResults(mode)
	}
	if count == 0 {
		co.finishYieldPop(s, start, 0)
		return true, packResumeOK(nil, mode), nil
	}
	st := co.stackSlice(s.arena)
	out := packResumeOK(st[start:start+count], mode)
	co.finishYieldPop(s, start, count)
	return true, out, nil
}

func (s *State) finishReturnResume(co, parent *Thread, mode resumeMode) (bool, []Value, error) {
	co.status = ThreadDead
	nres := max(co.top, 0)
	if mode.checkCaller() && !s.checkResumeResults(parent, co, nres, nil) {
		co.clearDeadRefs(s)
		return s.resumeTooManyResults(mode)
	}
	var src []Value
	if nres > 0 {
		src = co.stackSlice(s.arena)[:nres]
	}
	out := packResumeOK(src, mode)
	co.clearDeadRefs(s)
	return true, out, nil
}

func (s *State) finishResumeSlice(parent, co *Thread, vals []Value, mode resumeMode) (bool, []Value, error) {
	if mode.checkCaller() && !s.checkResumeResults(parent, co, len(vals), vals) {
		return s.resumeTooManyResults(mode)
	}
	if !mode.prependOK() {
		return true, vals, nil
	}
	return true, packResumeOK(vals, mode), nil
}

func (s *State) popResumeCallerArgs(parent *Thread, mode resumeMode) {
	callerKeep := mode.callerKeep()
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

func (s *State) resumeThreadMode(co *Thread, args []Value, mode resumeMode) (bool, []Value, error) {
	s.lastResumeErrStatus = closeOK
	parent := s.cur()
	// Match PUC-Rio lcorolib.c:35-40 + lapi.c:109-123: check and grow target coroutine
	// stack headroom BEFORE moving/popping caller arguments or checking coroutine status,
	// so overflow or OOM preserves caller's args and leaves co suspended and retryable.
	if !s.checkGrowStack(co, len(args), args) {
		return s.resumeFailMsg("too many arguments to resume", mode)
	}
	if co == parent || co.closing {
		s.popResumeCallerArgs(parent, mode)
		return s.resumeFailMsg("cannot resume non-suspended coroutine", mode)
	}
	if co.status == ThreadDead {
		s.popResumeCallerArgs(parent, mode)
		return s.resumeFailMsg("cannot resume dead coroutine", mode)
	}
	if co.status == ThreadNormal || (co.status == ThreadOK && co.nframe > 0) {
		s.popResumeCallerArgs(parent, mode)
		return s.resumeFailMsg("cannot resume non-suspended coroutine", mode)
	}
	if co.status == ThreadOK && co.nframe == 0 {
		stack := co.stackSlice(s.arena)
		if co.top == 0 || len(stack) == 0 || stack[0].IsNil() {
			s.popResumeCallerArgs(parent, mode)
			// Match ldo.c:975-976 (resume_error): leave co.status == ThreadOK so empty
			// lua_newthread threads remain usable for CallOnThread / CallProtectedOnThread.
			co.clearDeadRefs(s)
			return s.resumeFailMsg("cannot resume dead coroutine", mode)
		}
	}
	if s.nCcalls >= maxCCalls {
		s.popResumeCallerArgs(parent, mode)
		return s.resumeFailVal(StringValue(s.intern.fixedErrorString("C stack overflow")), mode)
	}
	parentStatus := parent.status
	parent.status = ThreadNormal
	co.setCallerThread(s, parent)
	s.setCur(co)
	savedNCcalls := s.nCcalls
	s.nCcalls++
	restored := false
	defer func() {
		if !restored && s.collector != nil {
			s.restoreResumedParent(co, parent, parentStatus, savedNCcalls)
		}
	}()

	if co.status == ThreadOK && co.nframe == 0 {
		stack := co.stackSlice(s.arena)
		fn := NilValue()
		if len(stack) > 0 {
			fn = stack[0]
		}
		if fn.IsNil() {
			s.popResumeCallerArgs(parent, mode)
			co.status = ThreadDead
			co.clearDeadRefs(s)
			return s.resumeFailMsg("cannot resume dead coroutine", mode)
		}
		// Match ldo.c:923 (resume -> ccall(L, ..., 0)): starting a fresh coroutine
		// checks call-depth overflow when parent was at maxCCalls-1 (so co starts at maxCCalls).
		if s.nCcalls >= maxCCalls {
			s.popResumeCallerArgs(parent, mode)
			if err := s.checkCallDepth(); err != nil {
				return s.failResume(co, err, mode)
			}
		}
		if fn.IsNative() {
			if err := s.ensureStackWithRoots(co, 1+len(args)+8, NilValue(), args); err != nil {
				s.popResumeCallerArgs(parent, mode)
				return s.failResume(co, err, mode)
			}
			st := co.stackSlice(s.arena)
			st[0] = fn
			copy(st[1:1+len(args)], args)
			co.top = 1 + len(args)
			co.noteStack(co.top)
			s.popResumeCallerArgs(parent, mode)
			if intr := s.flatIntrinsicKind(fn); intr != intrNone {
				pushed, err := s.dispatchFlatIntrinsic(co, intr, 0, len(args), -1, 0, 0)
				if s.collector == nil {
					return false, nil, ErrStateClosed
				}
				if errors.Is(err, errYieldSentinel) {
					goto yielded
				}
				if err != nil {
					if errors.Is(err, errCoroCloseSelf) || co.closeSelfPending {
						goto closeSelf
					}
					return s.failResume(co, err, mode)
				}
				if pushed || co.nframe > 0 {
					goto runCoro
				}
				goto returned
			}
			res, pushed, err := s.callNativeFrame(co, fn, 0, len(args), -1, 0, 0)
			if s.collector == nil {
				return false, nil, ErrStateClosed
			}
			if pushed {
				goto runCoro
			}
			if errors.Is(err, errYieldSentinel) {
				goto yielded
			}
			if co.closeSelfPending || errors.Is(err, errCoroCloseSelf) {
				goto closeSelf
			}
			if err != nil {
				return s.failResume(co, err, mode)
			}
			co.status = ThreadDead
			res = co.detachIfAliased(s.arena, res, true)
			co.clearDeadRefs(s)
			restored = true
			s.restoreResumedParent(co, parent, parentStatus, savedNCcalls)
			return s.finishResumeSlice(parent, co, res, mode)
		}
		if !fn.IsClosure() {
			s.popResumeCallerArgs(parent, mode)
			co.status = ThreadDead
			co.clearDeadRefs(s)
			return s.resumeFailMsg("cannot resume non-function coroutine", mode)
		}
		cl := s.asClosure(fn)
		bp := s.boundProtoOf(cl)
		if err := s.ensureStackWithRoots(co, 1+len(args)+int(bp.maxStack), NilValue(), args); err != nil {
			s.popResumeCallerArgs(parent, mode)
			return s.failResume(co, err, mode)
		}
		st := co.stackSlice(s.arena)
		copy(st[1:1+len(args)], args)
		co.top = 1 + len(args)
		co.noteStack(co.top)
		s.popResumeCallerArgs(parent, mode)
		if err := co.pushLuaFrame(s, cl, 0, len(args), -1); err != nil {
			return s.failResume(co, err, mode)
		}
		if herr := s.fireLuaCallHook(co, cl); herr != nil {
			if s.collector == nil {
				return false, nil, ErrStateClosed
			}
			if errors.Is(herr, errCoroCloseSelf) {
				goto closeSelf
			}
			if !s.handleError(co, 0, herr) {
				if co.closeSelfPending {
					goto closeSelf
				}
				return s.failResume(co, herr, mode)
			}
		}
	} else if co.status == ThreadSuspended {
		co.status = ThreadOK
		if co.hookYielded {
			s.popResumeCallerArgs(parent, mode)
			// Per PUC-Rio ldo.c:927-934: resuming a coroutine suspended inside a line/count
			// hook discards resume arguments, clears atCurrentPC/isHooked, and resumes execution
			// at the interrupted instruction with CIST_HOOKYIELD (cf.hookYielded) handling
			// count decrement and hook suppression in checkInstructionHookImpl.
			co.hookYielded = false
			if co.nframe > 0 {
				cf := &co.framesSlice(s.arena)[co.nframe-1]
				cf.atCurrentPC = false
				cf.isHooked = false
			}
			co.ftransfer = 0
			co.ntransfer = 0
			goto runCoro
		}
		// Resuming from a real suspended frameNative (coroutine.yield, State.Yield, or State.YieldK).
		cf := &co.framesSlice(s.arena)[co.nframe-1]
		if cf.finish == finishHostYield {
			done, herr := s.resumeHostYieldCont(co, parent, args, mode)
			if s.collector == nil {
				return false, nil, ErrStateClosed
			}
			if herr != nil {
				if herr == errYieldSentinel || errors.Is(herr, errYieldSentinel) {
					goto yielded
				}
				if herr == errCoroCloseSelf || errors.Is(herr, errCoroCloseSelf) || co.closeSelfPending {
					goto closeSelf
				}
				if !s.handleError(co, 0, herr) {
					if co.closeSelfPending {
						goto closeSelf
					}
					return s.failResume(co, herr, mode)
				}
				goto runCoro
			}
			if done {
				co.closeAllSyncMode(s, 0, closeOK, NilValue(), closeKeepTop)
				if s.collector == nil {
					return false, nil, ErrStateClosed
				}
				goto returned
			}
			goto runCoro
		}
		dst := cf.funcIdx
		nres := cf.nresults
		if co.hasTBCAtOrAbove(dst + 1) {
			if mode != resumeHost && len(args) > 0 {
				cp := make([]Value, len(args))
				copy(cp, args)
				args = cp
			}
			s.popResumeCallerArgs(parent, mode)
			pushed, cerr := s.startNativeReturnTBC(co, dst, args, NilValue(), false, 0)
			if s.collector == nil {
				return false, nil, ErrStateClosed
			}
			if cerr != nil {
				if cerr == errYieldSentinel || errors.Is(cerr, errYieldSentinel) {
					goto yielded
				}
				if cerr == errCoroCloseSelf || errors.Is(cerr, errCoroCloseSelf) || co.closeSelfPending {
					goto closeSelf
				}
				if !s.handleError(co, 0, cerr) {
					if co.closeSelfPending {
						goto closeSelf
					}
					return s.failResume(co, cerr, mode)
				}
				goto runCoro
			}
			if pushed {
				goto runCoro
			}
			if nres >= 0 {
				s.restoreCallerLuaTop(co)
			}
			if co.nframe == 0 {
				co.closeAllSyncMode(s, 0, closeOK, NilValue(), closeKeepTop)
				if s.collector == nil {
					return false, nil, ErrStateClosed
				}
				goto returned
			}
			goto runCoro
		}
		if co.hookMask == 0 {
			co.popNativeFrameClean(s)
		} else {
			if co.hookMask&HookMaskRet != 0 && !co.inHook && !co.suppressHook {
				var herr error
				if serr := s.ensureStackWithRoots(co, dst+1+len(args), NilValue(), args); serr != nil {
					s.popResumeCallerArgs(parent, mode)
					herr = serr
				} else {
					st := co.stackSlice(s.arena)
					if len(args) > 0 {
						copy(st[dst+1:dst+1+len(args)], args)
					}
					s.popResumeCallerArgs(parent, mode)
					co.top = dst + 1 + len(args)
					co.noteStack(co.top)
					herr = s.fireHookTransfer(co, HookReturn, -1, co.top, 1, len(args))
					if herr == nil && len(args) > 0 {
						st = co.stackSlice(s.arena)
						updated := make([]Value, len(args))
						copy(updated, st[dst+1:dst+1+len(args)])
						args = updated
					}
				}
				if herr != nil {
					if s.collector == nil {
						return false, nil, ErrStateClosed
					}
					if errors.Is(herr, errCoroCloseSelf) {
						goto closeSelf
					}
					if !s.handleError(co, 0, herr) {
						if co.closeSelfPending {
							goto closeSelf
						}
						return s.failResume(co, herr, mode)
					}
					goto runCoro
				}
			}
			co.popNativeFrameClean(s)
			s.syncCallerOldPCSlow(co)
		}
		if nres == 0 && len(args) == 0 {
			co.top = dst
		} else if err := co.placeResults(s, dst, args, nres); err != nil {
			s.popResumeCallerArgs(parent, mode)
			if !s.handleError(co, 0, err) {
				if co.closeSelfPending {
					goto closeSelf
				}
				return s.failResume(co, err, mode)
			}
			goto runCoro
		}
		if mode != resumeHost {
			s.popResumeCallerArgs(parent, mode)
		}
		if nres >= 0 {
			s.restoreCallerLuaTop(co)
		}
		if co.nframe == 0 {
			co.closeAllSyncMode(s, 0, closeOK, NilValue(), closeKeepTop)
			if s.collector == nil {
				return false, nil, ErrStateClosed
			}
			goto returned
		}
	}

runCoro:
	{
		err := s.runThread(co, 0)
		if s.collector == nil {
			return false, nil, ErrStateClosed
		}
		if uerr := co.takeUncaughtErr(s); uerr != nil {
			err = uerr
		}
		if err == errYieldSentinel || errors.Is(err, errYieldSentinel) {
			goto yielded
		}
		if err == errCoroCloseSelf || errors.Is(err, errCoroCloseSelf) || co.closeSelfPending {
			goto closeSelf
		}
		if err != nil {
			return s.failResume(co, err, mode)
		}
		co.closeAllSyncMode(s, 0, closeOK, NilValue(), closeKeepTop)
		if s.collector == nil {
			return false, nil, ErrStateClosed
		}
		goto returned
	}

yielded:
	restored = true
	s.restoreResumedParent(co, parent, parentStatus, savedNCcalls)
	return s.finishYieldResume(co, parent, mode)

returned:
	restored = true
	s.restoreResumedParent(co, parent, parentStatus, savedNCcalls)
	return s.finishReturnResume(co, parent, mode)

closeSelf:
	ok, vals, ferr := s.finishCoroCloseSelf(co, mode)
	if !ok || ferr != nil {
		return ok, vals, ferr
	}
	restored = true
	s.restoreResumedParent(co, parent, parentStatus, savedNCcalls)
	return s.finishResumeSlice(parent, co, nil, mode)
}

// closeThreadSync closes a dead or suspended coroutine (matching lstate.c:315-338
// lua_closethread), reading any live dead-coroutine error BEFORE resetting frames.
func (s *State) closeThreadSync(co *Thread) closeSyncResult {
	initStatus, errVal := co.deadError(s)
	co.closing = true
	co.hookYielded = false
	s.clearCloseSelf(co)
	s.discardAllThreadCallDepth(co)
	s.freeThreadContsFrom(co, 0)
	s.freeThreadCloseSlotsAtOrAbove(co, 0)
	co.nframe = 0
	co.clearCloseScope()
	co.errFuncSlot = 0
	co.nny++
	closeRes := co.closeAllSync(s, 0, initStatus, errVal)
	if s.collector == nil {
		return closeRes
	}
	co.nny--
	co.closing = false
	co.status = ThreadDead
	co.clearDeadRefs(s)
	co.errStatus = closeOK
	co.errOnStack = false
	co.errObj = NilValue()
	return closeRes
}

func (s *State) failResume(co *Thread, err error, mode resumeMode) (bool, []Value, error) {
	if s.collector == nil {
		return false, nil, ErrStateClosed
	}
	conv := s.convertRuntimeError(co, err, false)
	if s.collector == nil {
		return false, nil, ErrStateClosed
	}
	if co.closeSelfPending {
		ok, vals, ferr := s.finishCoroCloseSelf(co, mode)
		if !ok || ferr != nil {
			return ok, vals, ferr
		}
		return true, packResumeOK(nil, mode), nil
	}
	rawVal := conv.val
	ev := s.normalizeErrVal(rawVal)
	errStatus := conv.status
	s.discardAllThreadCallDepth(co)
	s.freeThreadContsFrom(co, 0)
	s.freeThreadCloseSlotsAtOrAbove(co, 0)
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
	return s.resumeFailVal(ev, mode)
}

func (s *State) finishHostSelfClose(co *Thread) closeSyncResult {
	liveNCcalls := int(co.closeSelfNCcalls)
	savedNCcalls := s.nCcalls
	s.clearCloseSelf(co)
	co.closing = true
	co.hookYielded = false
	s.discardAllThreadCallDepth(co)
	s.freeThreadContsFrom(co, 0)
	s.freeThreadCloseSlotsAtOrAbove(co, 0)
	co.nframe = 0
	co.clearCloseScope()
	co.errFuncSlot = 0
	if liveNCcalls > 0 {
		s.nCcalls = liveNCcalls
	}
	co.nny++
	closeRes := co.closeAllSync(s, 0, closeOK, NilValue())
	s.nCcalls = savedNCcalls
	if s.collector == nil {
		return closeRes
	}
	co.nny--
	co.closing = false
	// Match PUC-Rio lstate.c:315-338 (lua_closethread inside top-level lua_pcall(co)):
	// thread returns to clean LUA_OK with empty stack.
	co.status = ThreadOK
	co.clearDeadRefs(s)
	co.errStatus = closeOK
	co.errOnStack = false
	co.errObj = NilValue()
	return closeRes
}

func (s *State) finishCoroCloseSelf(co *Thread, mode resumeMode) (bool, []Value, error) {
	liveNCcalls := int(co.closeSelfNCcalls)
	s.clearCloseSelf(co)
	co.closing = true
	co.hookYielded = false
	// Match lstate.c:315-337 (lua_closethread): reset frames/errfunc while carrying
	// the live nCcalls from the coroutine.close() call site into __close.
	s.discardAllThreadCallDepth(co)
	s.freeThreadContsFrom(co, 0)
	s.freeThreadCloseSlotsAtOrAbove(co, 0)
	co.nframe = 0
	co.clearCloseScope()
	co.errFuncSlot = 0
	if liveNCcalls > 0 {
		s.nCcalls = liveNCcalls
	}
	co.nny++
	closeRes := co.closeAllSync(s, 0, closeOK, NilValue())
	if s.collector == nil {
		return false, nil, ErrStateClosed
	}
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
		return s.resumeFailVal(closeRes.errVal, mode)
	}
	co.errStatus = closeOK
	co.errObj = NilValue()
	return true, nil, nil
}

// checkResumeResults ensures caller has stack space for nres+1 resumed results (lcorolib.c:42-46).
// Fast-paths when caller already has enough stack slots; on the slow path, ends this
// call's single nativeArgsDepth borrow (args were already consumed and popped) so
// checkGrowStackRooted can reallocate caller.stackRef in place while keeping co (and its
// pending in-stack results) plus any native return slice rooted.
func (s *State) checkResumeResults(caller, co *Thread, nres int, nativeRes []Value) bool {
	if caller.top >= 0 && caller.top+nres+(stackSlack+1) < caller.stackLen {
		return true
	}
	return s.checkResumeResultsSlow(co, nres, nativeRes)
}

//go:noinline
func (s *State) checkResumeResultsSlow(co *Thread, nres int, nativeRes []Value) bool {
	caller := s.cur()
	if caller.nativeArgsDepth > 0 {
		caller.finishNativeArgs(s, nil)
	}
	return s.checkGrowStackRooted(caller, nres+1, ThreadValue(co), nativeRes)
}

func nativeCoroResume(s *State, args []Value) ([]Value, error) {
	coVal, err := s.checkTypeArg(args, 0, TypeThread)
	if err != nil {
		return nil, err
	}
	co := s.asThread(coVal)
	resumeArgs := args[1:]
	_, out, uerr := s.resumeThreadMode(co, resumeArgs, resumeLua)
	if uerr != nil {
		return nil, uerr
	}
	return out, nil
}

func nativeCoroYield(s *State, args []Value) ([]Value, error) {
	th := s.cur()
	if !th.IsYieldable() {
		return nil, s.notYieldableErr(th)
	}
	cf := &th.framesSlice(s.arena)[th.nframe-1]
	th.yieldStart = int32(cf.base)
	th.yieldCount = int32(len(args))
	return nil, errYieldSentinel
}

func nativeCoroStatus(s *State, args []Value) ([]Value, error) {
	coVal, err := s.checkTypeArg(args, 0, TypeThread)
	if err != nil {
		return nil, err
	}
	str9, err := s.Intern(s.asThread(coVal).StatusString(s))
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
		coVal, err := s.checkTypeArg(args, 0, TypeThread)
		if err != nil {
			return nil, err
		}
		th = s.asThread(coVal)
	}
	return []Value{BoolValue(th.IsYieldable())}, nil
}

var coroWrapDesc = NativeFunc{
	Name:        "coroutine.wrap",
	Collectable: true,
	internal:    true,
	Fn:          nativeCoroWrapIter,
}

func nativeCoroWrapIter(s *State, callArgs []Value) ([]Value, error) {
	uv, okUV := s.nativeUpvalGet(s.currentNativeVal(), 0)
	if !okUV || !uv.IsThread() {
		got := "no value"
		if okUV {
			got = s.objTypeName(uv)
		}
		return nil, fmt.Errorf("thread expected, got %s", got)
	}
	co := s.asThread(uv)
	wasActive := co == s.cur() || co.status == ThreadNormal
	ok, res, uerr := s.resumeThreadMode(co, callArgs, resumeWrap)
	if uerr != nil {
		return nil, uerr
	}
	if !ok {
		errStatus := s.lastResumeErrStatus
		var errVal Value
		if len(res) > 0 {
			errVal = res[0]
		} else {
			str10, err := s.InternKey("error in wrapped coroutine")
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
			if s.collector == nil {
				return nil, ErrStateClosed
			}
			errVal = closeRes.errVal
			errStatus = closeRes.status
			if caller != nil && caller.closeSelfPending {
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
				if ls, ierr := s.InternKey(where + s.strVal(errVal)); ierr == nil {
					errVal = StringValue(ls)
					if hasWrapFrame && caller.top > wrapTop {
						caller.stackSlice(s.arena)[caller.top-1] = errVal
					}
				} else {
					return nil, ierr
				}
			}
			if gerr := s.gcCheckWithVal(errVal); gerr != nil {
				return nil, gerr
			}
		}
		if s.isMemErrString(errVal) {
			return nil, &LuaError{Val: errVal, kind: ErrorMemory, onStack: hasWrapFrame}
		}
		return nil, &LuaError{Val: errVal, onStack: hasWrapFrame}
	}
	return res, nil
}

func nativeCoroWrap(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || !args[0].IsFunction() {
		var arg0 Value
		if len(args) >= 1 {
			arg0 = args[0]
		}
		return nil, s.typeArgErr(1, "function", arg0, len(args) >= 1)
	}
	if err := s.gcCheckAtCur(); err != nil {
		return nil, err
	}
	// Match lcorolib.c:99-101: re-read argument slot 1 after lua_newthread's GC check.
	fn := s.nativeArgSlot(0, args[0])
	for attempt := 0; ; attempt++ {
		var tx arena.ReserveTx
		if s.allocCanFail() {
			sizes := [4]int{
				int(unsafe.Sizeof(Thread{})),
				stackBytesForSlots(defaultStackSlots),
				defaultFrameCap * int(unsafe.Sizeof(callFrame{})),
				int(unsafe.Sizeof(arenaNative1{})),
			}
			goRefsNeed := 1
			if parent := s.cur(); parent != nil && parent.hostHookRef != arena.NullGoHandle {
				goRefsNeed = 2
			}
			var err error
			tx, err = s.beginReplaceTx(sizes[:], nil, 0, 0, goRefsNeed, fn, NilValue(), NilValue(), nil)
			if err != nil {
				return nil, err
			}
		}
		co, err := s.newThreadInTx(&tx, defaultStackSlots, defaultFrameCap)
		if err == nil {
			co.stackSlice(s.arena)[0] = fn
			co.top = 1
			co.noteStack(1)
			upvals := [1]Value{ThreadValue(co)}
			var val Value
			val, err = s.allocArenaNativeWithUpvalsInTx(&tx, &coroWrapDesc, upvals[:])
			if err == nil {
				tx.Release(&s.mem)
				return []Value{val}, nil
			}
			s.clearHostHook(co)
		}
		if s.retryMemResourceTx(attempt, &tx, fn, NilValue(), NilValue(), nil) {
			continue
		}
		return nil, err
	}
}

func nativeCoroClose(s *State, args []Value) ([]Value, error) {
	co := s.cur()
	if len(args) >= 1 {
		coVal, err := s.checkTypeArg(args, 0, TypeThread)
		if err != nil {
			return nil, err
		}
		co = s.asThread(coVal)
	}
	if co.status == ThreadNormal && !s.isMainThread(co) {
		return nil, fmt.Errorf("cannot close a normal coroutine")
	}
	status := co.StatusString(s)
	switch status {
	case "normal":
		return nil, fmt.Errorf("cannot close a normal coroutine")
	case "running":
		if s.isMainThread(co) {
			return nil, fmt.Errorf("cannot close main thread")
		}
		s.markCloseSelf(co)
		return nil, errCoroCloseSelf
	case "dead", "suspended":
		cur := s.cur()
		wasCurClosing := cur != nil && cur.closeSelfPending
		savedNCcalls := s.nCcalls
		defer func() { s.nCcalls = savedNCcalls }()
		closeRes := s.closeThreadSync(co)
		if s.collector == nil {
			return nil, ErrStateClosed
		}
		if cur = s.cur(); !wasCurClosing && cur != nil && cur.closeSelfPending {
			return nil, errCoroCloseSelf
		}
		if closeRes.hasErr() {
			return []Value{BoolValue(false), closeRes.errVal}, nil
		}
		return []Value{BoolValue(true)}, nil
	default:
		return []Value{BoolValue(true)}, nil
	}
}
