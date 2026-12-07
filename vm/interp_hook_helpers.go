package vm

import (
	"errors"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/internal/arena"
)

// checkInstructionHook runs count & line debug hooks in runHooked() (never called from fast run()).
// Returns (reload, err) where reload==true means an error was caught by pcall/xpcall.
//
//go:noinline
func (s *State) checkInstructionHook(th *Thread, ev *frameEnv, pc int, entryDepth int) (bool, error) {
	err := s.checkInstructionHookImpl(th, ev, pc)
	if err != nil {
		if errors.Is(err, errYieldSentinel) {
			return false, errYieldSentinel
		}
		if s.handleError(th, entryDepth, err) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

func (s *State) checkInstructionHookImpl(th *Thread, ev *frameEnv, pc int) error {
	if s.abortErr != nil {
		return s.abortErr
	}
	if s.intrFlag != nil || s.ctx != nil {
		s.intrTicks++
		if s.intrTicks&0x3ff == 0 || s.intrTicks == 1 {
			if s.intrFlag != nil && s.intrFlag.Load() {
				s.intrFlag.Store(false)
				return &LuaError{Val: StringValue(s.intern.Intern("interrupted!"))}
			}
			if s.ctx != nil {
				if err := s.ctx.Err(); err != nil {
					s.abortErr = err
					return err
				}
			}
		}
	}
	// Per PUC-Rio ldebug.c:952-955 (CIST_HOOKYIELD): when resuming an instruction
	// previously suspended by a line/count hook yield, clear the flag and execute
	// the instruction without re-firing hooks or double-counting instruction limits.
	if th.hookYielded {
		th.hookYielded = false
		return nil
	}
	if s.insnLimit > 0 {
		s.insnCount++
		if s.insnCount > s.insnLimit {
			s.abortErr = ErrInstructionLimit
			return ErrInstructionLimit
		}
	}
	if th.hookMask == 0 || th.inHook || th.suppressHook {
		return nil
	}
	p := ev.bp.proto
	// Per Lua 5.5 lvm.c/ldebug.c: OP_VARARGPREP at pc==0 is prologue, not a traced user instruction.
	if pc == 0 && len(p.Code) > 0 && p.Code[0].Op() == bytecode.OP_VARARGPREP {
		return nil
	}
	frames := th.framesSlice(s.arena)
	frames[ev.ci].dirty = true
	frames[ev.ci].atCurrentPC = true
	defer func() {
		// Keep atCurrentPC set while suspended via hook yield so debug.getinfo/getlocal/traceback
		// inspect the exact suspended instruction; resumeThread clears it upon resume.
		if th.hookYielded {
			return
		}
		fs := th.framesSlice(s.arena)
		if ev.ci < len(fs) {
			fs[ev.ci].atCurrentPC = false
		}
	}()
	hookYielded := false
	if th.hookMask&HookMaskCount != 0 {
		th.hookCount--
		if th.hookCount <= 0 {
			th.hookCount = th.baseHookCount
			cf := &th.framesSlice(s.arena)[ev.ci]
			cf.ftransfer = 0
			cf.ntransfer = 0
			if err := s.fireHook(th, HookCount, -1); err != nil {
				if errors.Is(err, errYieldSentinel) {
					hookYielded = true
				} else {
					return err
				}
			}
		}
	}
	if th.hookMask&HookMaskLine != 0 && ev.bp != nil {
		cf := &th.framesSlice(s.arena)[ev.ci]
		line := getFuncLine(p, pc)
		oldPC := cf.oldPC
		fire := false
		if oldPC < 0 {
			fire = true
		} else if pc <= oldPC {
			fire = true
		} else {
			oldLine := getFuncLine(p, oldPC)
			if line != oldLine {
				fire = true
			}
		}
		cf.oldPC = pc
		if fire {
			cf.ftransfer = 0
			cf.ntransfer = 0
			if err := s.fireHook(th, HookLine, line); err != nil {
				if errors.Is(err, errYieldSentinel) {
					hookYielded = true
				} else {
					th.hookYielded = false
					return err
				}
			}
		}
	}
	if hookYielded {
		return errYieldSentinel
	}
	return nil
}

//go:noinline
func (s *State) fireCallHook(th *Thread, ci, nargs, nparams, entryDepth int) (bool, error) {
	if th.hookMask&HookMaskCall == 0 || th.inHook || th.suppressHook {
		return false, nil
	}
	cf := &th.framesSlice(s.arena)[ci]
	cf.dirty = true
	cf.ftransfer = 1
	cf.ntransfer = uint16(nparams)
	if err := s.fireHook(th, HookCall, -1); err != nil {
		if s.handleError(th, entryDepth, err) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

// fireLuaCallHook triggers a Lua "call" hook for the newly pushed Lua frame at th.frames[th.nframe-1].
// For vararg functions starting with OP_VARARGPREP, the hook is deferred until OP_VARARGPREP
// completes (matching Lua 5.5.1 lvm.c:1961-1968 so debug.getlocal(2, -1) and ...t are visible).
func (s *State) fireLuaCallHook(th *Thread, cl *Closure, nargs int) error {
	if th.hookMask&HookMaskCall == 0 || th.inHook || th.suppressHook {
		return nil
	}
	bp := s.boundProtoOf(cl)
	if bp.isVararg && len(bp.proto.Code) > 0 && bp.proto.Code[0].Op() == bytecode.OP_VARARGPREP {
		return nil
	}
	cf := &th.framesSlice(s.arena)[th.nframe-1]
	cf.dirty = true
	cf.ftransfer = 1
	cf.ntransfer = uint16(bp.numParams)
	return s.fireHook(th, HookCall, -1)
}

//go:noinline
func (s *State) fireHook(th *Thread, event HookEvent, line int) error {
	if !th.hasHook() || th.inHook || th.suppressHook {
		return nil
	}
	// Clear ftransfer/ntransfer on the hooked frame once this hook finishes so
	// debug.getinfo(lvl, "r") outside call/return hooks sees (0, 0) (ldebug.c:376-384).
	hookedFrameIdx := th.nframe - 1
	defer func() {
		if hookedFrameIdx >= 0 && hookedFrameIdx < th.nframe {
			f := &th.framesSlice(s.arena)[hookedFrameIdx]
			f.ftransfer = 0
			f.ntransfer = 0
		}
	}()
	if th.hostHookRef != arena.NullGoHandle {
		hfn, ok := s.goRefs.GetAs[HostHookFunc](th.hostHookRef)
		if !ok || hfn == nil {
			return nil
		}
		if s.nesting >= maxNesting {
			return &LuaError{Val: StringValue(s.intern.Intern("C stack overflow"))}
		}
		savedTop := th.top
		savedNFrame := th.nframe
		if th.nframe > 0 {
			frames := th.framesSlice(s.arena)
			cf := &frames[th.nframe-1]
			if cf.kind == frameLua {
				if end := cf.base + int(s.boundProtoOf(s.frameClosure(cf)).maxStack); th.top < end {
					th.top = end
				}
			}
		}
		s.nesting++
		th.inHook = true
		keepInHook := false
		defer func() {
			th.top = savedTop
			if !keepInHook {
				th.inHook = false
			}
			s.nesting--
		}()
		err := hfn(s, th, event, line)
		if th.nframe > savedNFrame {
			keepInHook = true
			return errCoroCloseSelf
		}
		if err == nil && s.abortErr != nil {
			err = s.abortErr
		}
		if errors.Is(err, errCoroCloseSelf) {
			keepInHook = true
			return err
		}
		if err == nil {
			return nil
		}
		if errors.Is(err, ErrHookYield) {
			if event != HookLine && event != HookCount {
				return &LuaError{Val: StringValue(s.intern.Intern("attempt to yield across a C-call boundary"))}
			}
			if !th.IsYieldable() {
				if s.isMainThread(th) {
					return &LuaError{Val: StringValue(s.intern.Intern("attempt to yield from outside a coroutine"))}
				}
				return &LuaError{Val: StringValue(s.intern.Intern("attempt to yield across a C-call boundary"))}
			}
			th.hookYielded = true
			th.clearYieldVals()
			return errYieldSentinel
		}
		return err
	}
	if th.hook.IsNil() {
		return nil
	}
	// Match PUC-Rio ldblib.c:hookf: read the current Lua hook function from registry._HOOKKEY[th]
	// on every event, and only invoke it when it is a function.
	hookFn := s.lookupLuaHook(th)
	if !hookFn.IsFunction() {
		return nil
	}
	eventName := event.String()
	lineVal := NilValue()
	if event == HookLine && line >= 0 {
		lineVal = IntValue(int64(line))
	}
	th.inHook = true
	th.nny++
	keepInHook := false
	defer func() {
		th.nny--
		if !keepInHook {
			th.inHook = false
		}
	}()
	if hookFn.IsClosure() {
		cl := s.asClosure(hookFn)
		bp := s.boundProtoOf(cl)
		savedTop := th.top
		base := th.top
		if th.nframe > 0 {
			prev := &th.framesSlice(s.arena)[th.nframe-1]
			if prev.kind == frameLua {
				if prevCL := s.frameClosure(prev); prevCL != nil {
					if prevEnd := prev.base + int(s.boundProtoOf(prevCL).maxStack); prevEnd > base {
						base = prevEnd
					}
				}
			}
		}
		funcIdx := base
		if err := s.ensureStackWithRoots(th, funcIdx+3+int(bp.maxStack)+8, hookFn, []Value{lineVal}); err != nil {
			th.top = savedTop
			return err
		}
		stack := th.stackSlice(s.arena)
		stack[funcIdx] = hookFn
		stack[funcIdx+1] = StringValue(s.intern.Intern(eventName))
		stack[funcIdx+2] = lineVal
		th.top = funcIdx + 3
		entryDepth := th.nframe
		if err := th.pushLuaFrame(s, cl, funcIdx, 2, 0); err != nil {
			th.top = savedTop
			return err
		}
		th.framesSlice(s.arena)[th.nframe-1].isHook = true
		var err error
		if s.needsHookedRun(th) {
			err = s.runHooked(th, entryDepth)
		} else {
			err = s.runFast(th, entryDepth)
		}
		if err != nil {
			if errors.Is(err, errCoroCloseSelf) {
				if errors.Is(s.abortErr, errCoroCloseSelf) {
					s.abortErr = nil
				}
				// Leave hook TBC vars open (and th.top covering them) and keep th.inHook
				// set (matching ldo.c:459 + lstate.c:333 where L->allowhook remains 0
				// during luaE_resetthread) so finishCoroCloseSelf closes hook + outer
				// TBC vars in one LIFO chain without re-firing hooks inside __close.
				keepInHook = true
				th.nframe = entryDepth
				return errCoroCloseSelf
			}
			if isUncatchableErr(err) {
				s.abortErr = err
				th.discardTBCAtOrAbove(s, funcIdx)
				th.closeUpvals(s, funcIdx)
				th.nframe = entryDepth
				th.top = savedTop
				return err
			}
			ev := s.runtimeErrorToValue(th, err)
			errIsMem := isMemError(err)
			ev, _, _, errIsMem = th.closeAllSyncWithKind(s, funcIdx, ev, true, errIsMem)
			th.nframe = entryDepth
			th.top = savedTop
			if errors.Is(s.abortErr, errCoroCloseSelf) {
				keepInHook = true
				return errCoroCloseSelf
			}
			if isUncatchableErr(s.abortErr) {
				return s.abortErr
			}
			return &LuaError{Val: ev, isMemErr: errIsMem}
		}
		th.top = savedTop
		return nil
	}
	_, err := s.callOnThreadWithHookFlag(th, hookFn, []Value{StringValue(s.intern.Intern(eventName)), lineVal}, true)
	if errors.Is(err, errCoroCloseSelf) || errors.Is(s.abortErr, errCoroCloseSelf) {
		keepInHook = true
	}
	return err
}
