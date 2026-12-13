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
	if s.closeSelfPending {
		return errCoroCloseSelf
	}
	if s.intrFlag != nil && s.intrFlag.Load() {
		s.intrFlag.Store(false)
		return &LuaError{Val: StringValue(s.intern.fixedErrorString("interrupted!"))}
	}
	// Per PUC-Rio ldebug.c:952-955 (CIST_HOOKYIELD): when resuming an instruction
	// previously suspended by a line/count hook yield, clear the flag and execute
	// the instruction without re-firing hooks.
	if th.hookYielded {
		th.hookYielded = false
		return nil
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
	if th.hookMask&HookMaskCount != 0 {
		th.hookCount--
		if th.hookCount <= 0 {
			th.hookCount = th.baseHookCount
			if err := s.fireHook(th, HookCount, -1); err != nil {
				return err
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
			if err := s.fireHook(th, HookLine, line); err != nil {
				return err
			}
		}
	}
	return nil
}

//go:noinline
func (s *State) fireCallHook(th *Thread, ci, nargs, nparams, entryDepth int) (bool, error) {
	if th.hookMask&HookMaskCall == 0 || th.inHook || th.suppressHook {
		return false, nil
	}
	nt := min(nargs, nparams)
	cf := &th.framesSlice(s.arena)[ci]
	cf.dirty = true
	cf.ftransfer = 1
	cf.ntransfer = uint16(nt)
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
	nt := min(nargs, int(bp.numParams))
	cf := &th.framesSlice(s.arena)[th.nframe-1]
	cf.dirty = true
	cf.ftransfer = 1
	cf.ntransfer = uint16(nt)
	if bp.isVararg && len(bp.proto.Code) > 0 && bp.proto.Code[0].Op() == bytecode.OP_VARARGPREP {
		return nil
	}
	return s.fireHook(th, HookCall, -1)
}

//go:noinline
func (s *State) fireHook(th *Thread, event HookEvent, line int) (err error) {
	if !th.hasHook() || th.inHook || th.suppressHook {
		return nil
	}
	// lua_closethread resets the stack before luaD_hook can enable hooks again.
	// Keep hooks disabled until that reset has run the pending __close methods.
	th.inHook = true
	defer func() { th.inHook = errors.Is(err, errCoroCloseSelf) }()
	if th.hostHookRef != arena.NullGoHandle {
		hfn, ok := s.goRefs.GetAs[HostHookFunc](th.hostHookRef)
		if !ok || hfn == nil {
			return nil
		}
		if s.nCcalls >= maxCCalls {
			return &LuaError{Val: StringValue(s.intern.fixedErrorString("C stack overflow"))}
		}
		savedTop := th.top
		savedNFrame := th.nframe
		s.nCcalls++
		defer func() {
			th.top = savedTop
			s.nCcalls--
		}()
		err := hfn(s, th, event, line)
		if th.nframe > savedNFrame {
			return errCoroCloseSelf
		}
		if err == nil && s.closeSelfPending {
			err = errCoroCloseSelf
		}
		if err == nil {
			return nil
		}
		if errors.Is(err, ErrHookYield) {
			if event != HookLine && event != HookCount {
				str1, err := s.intern.Intern("attempt to yield across a C-call boundary")
				if err != nil {
					return err
				}
				return &LuaError{Val: StringValue(str1)}
			}
			if !th.IsYieldable() {
				if s.isMainThread(th) {
					str2, err := s.intern.Intern("attempt to yield from outside a coroutine")
					if err != nil {
						return err
					}
					return &LuaError{Val: StringValue(str2)}
				}
				str3, err := s.intern.Intern("attempt to yield across a C-call boundary")
				if err != nil {
					return err
				}
				return &LuaError{Val: StringValue(str3)}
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
	th.nny++
	defer func() { th.nny-- }()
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
		if err := s.ensureStackWithRoots(th, funcIdx+3+int(bp.maxStack), hookFn, []Value{lineVal}); err != nil {
			th.top = savedTop
			return err
		}
		stack := th.stackSlice(s.arena)
		stack[funcIdx] = hookFn
		str4, err := s.intern.Intern(eventName)
		if err != nil {
			th.top = savedTop
			return err
		}
		stack[funcIdx+1] = StringValue(str4)
		stack[funcIdx+2] = lineVal
		th.top = funcIdx + 3
		entryDepth := th.nframe
		if err := th.pushLuaFrame(s, cl, funcIdx, 2, 0); err != nil {
			th.top = savedTop
			return err
		}
		th.framesSlice(s.arena)[th.nframe-1].isHook = true
		if s.needsHookedRun(th) {
			err = s.runHooked(th, entryDepth)
		} else {
			err = s.runFast(th, entryDepth)
		}
		if uerr := th.uncaughtErr(s); uerr != nil {
			err = uerr
			th.setUncaughtErr(s, nil)
		}
		if err == nil && s.closeSelfPending {
			err = errCoroCloseSelf
		}
		if err != nil {
			if errors.Is(err, errCoroCloseSelf) {
				return errCoroCloseSelf
			}
			var xpHandled bool
			if le, ok := err.(*LuaError); ok && le.xpHandled {
				xpHandled = true
			}
			ev := s.runtimeErrorToValue(th, err)
			th.nframe = entryDepth
			closeRes := th.closeAllSync(s, funcIdx, closeStatusFromErr(err), ev)
			if closeRes.raised {
				xpHandled = false
			}
			th.nframe = entryDepth
			th.top = savedTop
			if s.closeSelfPending {
				return errCoroCloseSelf
			}
			if entryDepth == 0 && !th.inErrHandler {
				th.shrinkStack(s)
			}
			return &LuaError{
				Val:       closeRes.errVal,
				xpHandled: xpHandled,
				isMemErr:  closeRes.status == closeErrMem,
				isErrErr:  closeRes.status == closeErrErr,
			}
		}
		th.top = savedTop
		return nil
	}
	str5, err := s.intern.Intern(eventName)
	if err != nil {
		return err
	}
	_, err = s.callOnThread(th, hookFn, []Value{StringValue(str5), lineVal})
	return err
}
