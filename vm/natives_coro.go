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

// initCoroThread allocates a suspended coroutine thread initialized with fn at stack[0]
// and inheriting the current thread's debug hooks.
func (s *State) initCoroThread(fn Value, preallocBytes int64) (*Thread, error) {
	if err := s.checkMemWithRoots(preallocBytes, fn, NilValue(), NilValue()); err != nil {
		return nil, err
	}
	co, err := s.newThread(128, defaultFrameCap)
	if err != nil {
		return nil, s.memError()
	}
	co.stackSlice(s.arena)[0] = fn
	co.top = 1
	co.inheritHook(s, s.cur())
	return co, nil
}

// resetAndCloseThread mirrors PUC-Rio lstate.c:151-160 (resetCI) + luaE_resetthread:
// clears thread error/status before running __close metamethods so re-entrant calls on co
// inside __close do not re-trigger thread reset, then finalizes co as ThreadDead.
func (s *State) resetAndCloseThread(co *Thread) (errVal Value, hasErr bool, errIsMem bool, abortErr error) {
	hasInitErr := co.status == ThreadDead && !co.errObj.IsNil()
	errVal = co.errObj
	errIsMem = co.errIsMem
	co.errObj = NilValue()
	co.errIsMem = false
	co.status = ThreadOK
	co.closing = true
	co.hookYielded = false
	co.nframe = 0
	co.nny++
	parentProt := 0
	if cur := s.cur(); cur != nil && cur != co {
		parentProt = s.countProtectedFrames(cur)
	}
	s.nCcalls += parentProt
	errVal, hasErr, _, errIsMem = co.closeAllSyncWithKind(s, 0, errVal, hasInitErr, errIsMem)
	s.nCcalls -= parentProt
	co.nny--
	co.closing = false
	co.status = ThreadDead
	co.clearDeadRefs(s)
	co.errObj = NilValue()
	co.errIsMem = false
	return errVal, hasErr, errIsMem, s.abortErr
}

// NewThread creates a new suspended coroutine ready to run fn (matching coroutine.create).
func (s *State) NewThread(fn Value) (*Thread, error) {
	if !fn.IsFunction() {
		return nil, fmt.Errorf("bad argument #1 to 'NewThread' (function expected)")
	}
	return s.initCoroThread(fn, threadInitMemBytes(128, defaultFrameCap))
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
	if s.nCcalls == 0 {
		s.abortErr = nil
	}
	ok, res, uerr := s.resumeThread(co, args)
	if uerr == nil && s.abortErr != nil {
		uerr = s.abortErr
	}
	if s.nCcalls == 0 {
		s.abortErr = nil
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
			s.abortErr = nil
		}
		errVal, hasErr, errIsMem, uerr := s.resetAndCloseThread(co)
		if uerr != nil {
			if s.nCcalls == 0 {
				s.abortErr = nil
			}
			return uerr
		}
		if hasErr {
			return s.materializeLuaError(&LuaError{Val: errVal, isMemErr: errIsMem})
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
	memErr := isMemError(err)
	s.lastResumeErrIsMem = memErr
	co.status = ThreadDead
	co.clearUnusedRefs(s)
	co.errObj = ev
	co.errIsMem = memErr
	return false, []Value{ev}, nil
}

// auxResume mirrors PUC-Rio lcorolib.c:33-54 (auxresume): checks target coroutine stack
// for incoming arguments before entering lua_resume, and checks caller stack for yielded/
// returned results before moving them back, returning literal overflow messages without
// killing co.
func (s *State) auxResume(co *Thread, args []Value) (bool, []Value, error) {
	s.lastResumeErrIsMem = false
	if len(args) > 0 {
		baseTop := co.top
		if co.status == ThreadSuspended && co.yieldDst > baseTop {
			baseTop = co.yieldDst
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

func (s *State) resumeThread(co *Thread, args []Value) (bool, []Value, error) {
	s.lastResumeErrIsMem = false
	if co == s.cur() || co.closing {
		return false, []Value{StringValue(s.intern.Intern("cannot resume non-suspended coroutine"))}, nil
	}
	if co.status == ThreadDead {
		return false, []Value{StringValue(s.intern.Intern("cannot resume dead coroutine"))}, nil
	}
	if co.status == ThreadNormal || (co.status == ThreadOK && co.nframe > 0) {
		return false, []Value{StringValue(s.intern.Intern("cannot resume non-suspended coroutine"))}, nil
	}
	parent := s.cur()
	parentProt := 0
	if parent != nil {
		parentProt = s.countProtectedFrames(parent)
	}
	if s.nCcalls+parentProt >= maxCCalls {
		return false, []Value{StringValue(s.intern.Intern("C stack overflow"))}, nil
	}
	if s.ctx != nil {
		if err := s.ctx.Err(); err != nil {
			return false, nil, err
		}
	}

	parentStatus := parent.status
	parent.status = ThreadNormal
	co.setCallerThread(s, parent)
	co.lastErrNative = NilValue()
	s.setCur(co)
	inc := 1 + parentProt
	s.nCcalls += inc
	defer func() {
		s.nCcalls -= inc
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
			return false, []Value{StringValue(s.intern.Intern("cannot resume dead coroutine"))}, nil
		}
		if fn.IsNative() {
			nf := s.asNative(fn)
			if nf.Intrinsic == intrPCall && len(args) >= 1 && isFlatProtectedTarget(args[0]) {
				if err := s.ensureStackWithRoots(co, len(args)+8, NilValue(), args); err != nil {
					return s.failCoroDead(co, err)
				}
				st := co.stackSlice(s.arena)
				st[0] = fn
				copy(st[1:1+len(args)], args)
				co.top = 1 + len(args)
				if _, err := s.pushProtectedCall(co, 0, len(args), -1, false, 0); err != nil {
					if errors.Is(err, errYieldSentinel) {
						co.status = ThreadSuspended
						return true, s.takeYieldVals(co), nil
					}
					if errors.Is(err, errCoroCloseSelf) || errors.Is(s.abortErr, errCoroCloseSelf) {
						return s.finishCoroCloseSelf(co)
					}
					if isUncatchableErr(err) {
						co.status = ThreadDead
						return false, nil, err
					}
					return s.failCoroDead(co, err)
				}
				goto runCoro
			}
			if nf.Intrinsic == intrXPCall && len(args) >= 2 && isFlatProtectedTarget(args[0]) && args[1].IsFunction() {
				if err := s.ensureStackWithRoots(co, len(args)+8, NilValue(), args); err != nil {
					return s.failCoroDead(co, err)
				}
				st := co.stackSlice(s.arena)
				st[0] = fn
				copy(st[1:1+len(args)], args)
				co.top = 1 + len(args)
				if _, err := s.pushProtectedCall(co, 0, len(args), -1, true, 0); err != nil {
					if errors.Is(err, errYieldSentinel) {
						co.status = ThreadSuspended
						return true, s.takeYieldVals(co), nil
					}
					if errors.Is(err, errCoroCloseSelf) || errors.Is(s.abortErr, errCoroCloseSelf) {
						return s.finishCoroCloseSelf(co)
					}
					if isUncatchableErr(err) {
						co.status = ThreadDead
						return false, nil, err
					}
					return s.failCoroDead(co, err)
				}
				goto runCoro
			}
			if nf.Intrinsic == intrDoFile {
				loaded, lerr := nativeLoadFile(s, dofileArgs(args))
				if lerr != nil || len(loaded) == 0 || loaded[0].IsNil() {
					co.stackSlice(s.arena)[0] = NilValue()
					if lerr != nil {
						return s.failCoroDead(co, lerr)
					}
					var ev Value
					if len(loaded) > 1 {
						ev = loaded[1]
					} else {
						ev = StringValue(s.intern.Intern("dofile failed"))
					}
					co.status = ThreadDead
					co.clearUnusedRefs(s)
					co.errObj = ev
					co.errIsMem = false
					return false, []Value{ev}, nil
				}
				cl := s.asClosure(loaded[0])
				co.stackSlice(s.arena)[0] = loaded[0]
				co.top = 1
				if err := co.pushLuaFrame(s, cl, 0, 0, -1); err != nil {
					return s.failCoroDead(co, err)
				}
				goto runCoro
			}
			if nf.Intrinsic == intrPairs && len(args) >= 1 {
				tm, cargs, tmExtra, hasTM, terr := s.resolvePairsTM(args[0])
				if terr != nil {
					co.stackSlice(s.arena)[0] = NilValue()
					return s.failCoroDead(co, terr)
				}
				if hasTM {
					if err := s.ensureStackWithRoots(co, 1+len(cargs)+8, tm, cargs); err != nil {
						return s.failCoroDead(co, err)
					}
					st := co.stackSlice(s.arena)
					st[0] = tm
					copy(st[1:1+len(cargs)], cargs)
					co.top = 1 + len(cargs)
					if tm.IsClosure() {
						cl := s.asClosure(tm)
						if err := co.pushLuaFrame(s, cl, 0, len(cargs), 4); err != nil {
							return s.failCoroDead(co, err)
						}
						co.framesSlice(s.arena)[co.nframe-1].extraArgs = tmExtra
						if herr := s.fireLuaCallHook(co, cl, len(cargs)); herr != nil {
							if errors.Is(herr, errCoroCloseSelf) {
								return s.finishCoroCloseSelf(co)
							}
							if isUncatchableErr(herr) {
								co.status = ThreadDead
								co.clearDeadRefs(s)
								return false, nil, herr
							}
							return s.failCoroDead(co, herr)
						}
						goto runCoro
					}
					if tm.IsNative() && s.asNative(tm).Intrinsic != intrNone {
						if cerr := s.checkCStackEntry(s.nCcalls + s.countProtectedFrames(co) + 1); cerr != nil {
							co.stackSlice(s.arena)[0] = NilValue()
							return s.failCoroDead(co, cerr)
						}
						s.nCcalls++
						subHandled, subPushed, subErr := s.tryDispatchYieldableIntrinsic(co, -1, 0, len(cargs), 4, tmExtra, 0)
						s.nCcalls--
						if subHandled {
							if subErr != nil {
								if errors.Is(subErr, errYieldSentinel) {
									co.status = ThreadSuspended
									return true, s.takeYieldVals(co), nil
								}
								if errors.Is(subErr, errCoroCloseSelf) || errors.Is(s.abortErr, errCoroCloseSelf) {
									return s.finishCoroCloseSelf(co)
								}
								if isUncatchableErr(subErr) {
									co.status = ThreadDead
									co.discardTBCAtOrAbove(s, 0)
									co.closeUpvals(s, 0)
									co.clearDeadRefs(s)
									return false, nil, subErr
								}
								co.stackSlice(s.arena)[0] = NilValue()
								return s.failCoroDead(co, subErr)
							}
							if subPushed {
								goto runCoro
							}
							co.status = ThreadDead
							out := []Value{NilValue(), NilValue(), NilValue(), NilValue()}
							copy(out, co.stackSlice(s.arena)[:min(4, co.top)])
							co.clearDeadRefs(s)
							return true, out, nil
						}
					}
					res, _, err := s.callNativeHooked(co, tm, 0, len(cargs), tmExtra, maxFrames+128)
					if errors.Is(err, errYieldSentinel) {
						co.status = ThreadSuspended
						co.yieldDst = 0
						co.yieldNRes = 4
						co.yieldedNative = true
						co.yieldNativeFn = tm
						return true, s.takeYieldVals(co), nil
					}
					if err != nil {
						if errors.Is(err, errCoroCloseSelf) || errors.Is(s.abortErr, errCoroCloseSelf) {
							return s.finishCoroCloseSelf(co)
						}
						if isUncatchableErr(err) {
							co.status = ThreadDead
							co.discardTBCAtOrAbove(s, 0)
							co.closeUpvals(s, 0)
							co.clearDeadRefs(s)
							return false, nil, err
						}
						co.stackSlice(s.arena)[0] = NilValue()
						return s.failCoroDead(co, err)
					}
					co.status = ThreadDead
					out := []Value{NilValue(), NilValue(), NilValue(), NilValue()}
					copy(out, res)
					co.clearDeadRefs(s)
					return true, out, nil
				}
			}
			if err := s.ensureStackWithRoots(co, 1+len(args)+8, NilValue(), args); err != nil {
				return s.failCoroDead(co, err)
			}
			st := co.stackSlice(s.arena)
			st[0] = fn
			copy(st[1:1+len(args)], args)
			res, _, err := s.callNativeHooked(co, fn, 0, len(args), 0, maxFrames+128)
			if errors.Is(err, errYieldSentinel) {
				co.status = ThreadSuspended
				co.yieldDst = 0
				co.yieldNRes = -1
				co.yieldedNative = true
				co.yieldNativeFn = fn
				return true, s.takeYieldVals(co), nil
			}
			if err != nil {
				if errors.Is(err, errCoroCloseSelf) || errors.Is(s.abortErr, errCoroCloseSelf) {
					return s.finishCoroCloseSelf(co)
				}
				if isUncatchableErr(err) {
					co.status = ThreadDead
					co.discardTBCAtOrAbove(s, 0)
					co.closeUpvals(s, 0)
					co.clearDeadRefs(s)
					return false, nil, err
				}
				co.stackSlice(s.arena)[0] = NilValue()
				return s.failCoroDead(co, err)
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
				co.discardTBCAtOrAbove(s, 0)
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
					co.discardTBCAtOrAbove(s, 0)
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
			// instruction limits. Keep hookYielded set whenever runThread will enter
			// runHooked (hooks or instruction limit active) so checkInstructionHookImpl
			// consumes it on the resumed instruction.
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
			if ferr := s.ensureFrameCapWithRoots(co, co.nframe+1, maxFrames+128, yieldNativeFn, args); ferr != nil {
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
				if isUncatchableErr(herr) {
					co.status = ThreadDead
					co.discardTBCAtOrAbove(s, 0)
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
						co.discardTBCAtOrAbove(s, 0)
						co.closeUpvals(s, 0)
						co.clearDeadRefs(s)
						return false, nil, uerr
					}
					return s.failCoroDead(co, herr)
				}
				goto runCoro
			}
		}
		if yieldedNative {
			s.syncCallerOldPC(co)
		}
		needSlots := max(len(args), co.yieldNRes)
		if err := s.ensureStackWithRoots(co, co.yieldDst+needSlots+4, NilValue(), args); err != nil {
			if !s.handleError(co, 0, err) {
				if errors.Is(s.abortErr, errCoroCloseSelf) {
					return s.finishCoroCloseSelf(co)
				}
				if isUncatchableErr(s.abortErr) {
					uerr := s.abortErr
					co.status = ThreadDead
					co.discardTBCAtOrAbove(s, 0)
					co.closeUpvals(s, 0)
					co.clearDeadRefs(s)
					return false, nil, uerr
				}
				return s.failCoroDead(co, err)
			}
			goto runCoro
		}
		if err := co.placeResults(s, co.yieldDst, args, co.yieldNRes); err != nil {
			if !s.handleError(co, 0, err) {
				if errors.Is(s.abortErr, errCoroCloseSelf) {
					return s.finishCoroCloseSelf(co)
				}
				if isUncatchableErr(s.abortErr) {
					uerr := s.abortErr
					co.status = ThreadDead
					co.discardTBCAtOrAbove(s, 0)
					co.closeUpvals(s, 0)
					co.clearDeadRefs(s)
					return false, nil, uerr
				}
				return s.failCoroDead(co, err)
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
				if isUncatchableErr(cerr) {
					co.status = ThreadDead
					co.discardTBCAtOrAbove(s, 0)
					co.closeUpvals(s, 0)
					co.clearDeadRefs(s)
					return false, nil, cerr
				}
				if !s.handleError(co, 0, cerr) {
					if errors.Is(s.abortErr, errCoroCloseSelf) {
						return s.finishCoroCloseSelf(co)
					}
					if isUncatchableErr(s.abortErr) {
						uerr := s.abortErr
						co.status = ThreadDead
						co.discardTBCAtOrAbove(s, 0)
						co.closeUpvals(s, 0)
						co.clearDeadRefs(s)
						return false, nil, uerr
					}
					return s.failCoroDead(co, cerr)
				}
				break
			}
			if cont || co.nframe == 0 {
				break
			}
		}
		if co.nframe == 0 {
			co.closeAllSync(s, 0, NilValue(), false)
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
	if errors.Is(err, errCoroCloseSelf) || errors.Is(s.abortErr, errCoroCloseSelf) {
		return s.finishCoroCloseSelf(co)
	}
	if err != nil {
		if isUncatchableErr(err) {
			co.status = ThreadDead
			co.discardTBCAtOrAbove(s, 0)
			co.closeUpvals(s, 0)
			co.clearDeadRefs(s)
			return false, nil, err
		}
		return s.failCoroDead(co, err)
	}
	co.closeAllSync(s, 0, NilValue(), false)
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

func (s *State) finishCoroCloseSelf(co *Thread) (bool, []Value, error) {
	defer func() {
		co.inHook = false
	}()
	if errors.Is(s.abortErr, errCoroCloseSelf) {
		s.abortErr = nil
	}
	co.errObj = NilValue()
	co.errIsMem = false
	co.status = ThreadOK
	co.closing = true
	co.hookYielded = false
	co.nframe = 0
	co.nny++
	errVal, hasErr, _, errIsMem := co.closeAllSyncWithKind(s, 0, NilValue(), false, false)
	co.nny--
	co.closing = false
	co.status = ThreadDead
	co.clearDeadRefs(s)
	if hasErr {
		co.errObj = errVal
		co.errIsMem = errIsMem
		s.lastResumeErrIsMem = errIsMem
		return false, []Value{errVal}, nil
	}
	co.errObj = NilValue()
	co.errIsMem = false
	s.lastResumeErrIsMem = false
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
	ok, res, uerr := s.auxResume(co, args[1:])
	if uerr != nil {
		return nil, uerr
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
			return nil, &LuaError{Val: StringValue(s.intern.Intern("attempt to yield from outside a coroutine"))}
		}
		return nil, &LuaError{Val: StringValue(s.intern.Intern("attempt to yield across a C-call boundary"))}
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
			ok, res, uerr := s.auxResume(co, callArgs)
			if uerr != nil {
				return nil, uerr
			}
			if !ok {
				errIsMem := s.lastResumeErrIsMem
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
					var uerr error
					errVal, _, errIsMem, uerr = s.resetAndCloseThread(co)
					if uerr != nil {
						return nil, uerr
					}
				}
				if errIsMem {
					return nil, &LuaError{Val: errVal, isMemErr: true}
				}
				if errVal.IsString() {
					if where := s.errorWhere(1); where != "" {
						if ls, ierr := s.TryIntern(where + s.asString(errVal).Str()); ierr == nil {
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
		return nil, errCoroCloseSelf
	case "dead", "suspended":
		errVal, hasErr, _, uerr := s.resetAndCloseThread(co)
		if uerr != nil {
			return nil, uerr
		}
		if hasErr {
			return []Value{FalseValue(), errVal}, nil
		}
		return []Value{TrueValue()}, nil
	default:
		return []Value{TrueValue()}, nil
	}
}
