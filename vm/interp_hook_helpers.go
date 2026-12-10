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
	// Per PUC-Rio ldebug.c:936-965 (luaG_traceexec): snapshot hookMask BEFORE invoking
	// the count hook so switching to HookMaskLine inside a count hook takes effect on the
	// next instruction rather than firing a spurious line hook on the current instruction.
	mask := th.hookMask
	if mask == 0 {
		return nil
	}
	p := ev.bp.proto
	// Per Lua 5.5 lvm.c/ldebug.c: OP_VARARGPREP at pc==0 is prologue, not a traced user instruction.
	if pc == 0 && len(p.Code) > 0 && p.Code[0].Op() == bytecode.OP_VARARGPREP {
		return nil
	}
	// Per PUC-Rio ldebug.c:947-951: count hook decrements and resets even when inside a hook
	// body (allowhook == 0 / th.inHook == true); firing is suppressed inside fireHook.
	var countHook bool
	if mask&HookMaskCount != 0 {
		th.hookCount--
		if th.hookCount <= 0 {
			th.hookCount = th.baseHookCount
			countHook = true
		}
	} else if mask&HookMaskLine == 0 {
		return nil
	}
	if !countHook && mask&HookMaskLine == 0 {
		return nil
	}
	if th.inHook || th.suppressHook {
		if mask&HookMaskLine != 0 && ev.bp != nil {
			th.framesSlice(s.arena)[ev.ci].oldPC = pc
		}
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
	if countHook {
		cf := &th.framesSlice(s.arena)[ev.ci]
		cf.ftransfer = 0
		cf.ntransfer = 0
		if err := s.fireHook(th, HookCount, -1); err != nil {
			return err
		}
	}
	if mask&HookMaskLine != 0 && ev.bp != nil {
		cf := &th.framesSlice(s.arena)[ev.ci]
		line := getFuncLine(p, pc)
		oldPC := cf.oldPC
		fire := false
		if oldPC < 0 || pc <= oldPC {
			fire = true
		} else if line != getFuncLine(p, oldPC) {
			fire = true
		}
		cf.oldPC = pc
		if fire {
			cf.ftransfer = 0
			cf.ntransfer = 0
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
	cf := &th.framesSlice(s.arena)[th.nframe-1]
	cf.dirty = true
	cf.ftransfer = 1
	cf.ntransfer = uint16(bp.numParams)
	if bp.isVararg && len(bp.proto.Code) > 0 && bp.proto.Code[0].Op() == bytecode.OP_VARARGPREP {
		return nil
	}
	return s.fireHook(th, HookCall, -1)
}

//go:noinline
func (s *State) fireHook(th *Thread, event HookEvent, line int) error {
	if !th.hasHook() || th.inHook || th.suppressHook {
		return nil
	}
	hookedCI := th.nframe - 1
	clearTransfer := func() {
		if hookedCI >= 0 && hookedCI < th.nframe {
			cf := &th.framesSlice(s.arena)[hookedCI]
			cf.ftransfer = 0
			cf.ntransfer = 0
		}
	}
	if th.hostHookRef != arena.NullGoHandle {
		hfn, ok := s.goRefs.GetAs[HostHookFunc](th.hostHookRef)
		if !ok || hfn == nil {
			clearTransfer()
			return nil
		}
		if cerr := s.checkNesting(s.nesting + int(th.cCallFrames) + 1); cerr != nil {
			clearTransfer()
			return cerr
		}
		savedTop := th.top
		savedNFrame := th.nframe
		if th.nframe > 0 {
			frames := th.framesSlice(s.arena)
			cf := &frames[th.nframe-1]
			if cf.kind == frameLua {
				if end := s.luaFrameEnd(cf); th.top < end {
					th.top = end
				}
			}
		}
		s.nesting++
		th.inHook = true
		defer func() {
			th.top = savedTop
			th.inHook = false
			s.nesting--
			clearTransfer()
		}()
		err := hfn(s, th, event, line)
		if th.nframe > savedNFrame {
			return errCoroCloseSelf
		}
		if err == nil && s.abortErr != nil {
			err = s.abortErr
		}
		if err == nil {
			return nil
		}
		if errors.Is(err, ErrHookYield) {
			if event != HookLine && event != HookCount {
				return s.runError("attempt to yield across a C-call boundary")
			}
			if !th.IsYieldable() {
				if s.isMainThread(th) {
					return s.runError("attempt to yield from outside a coroutine")
				}
				return s.runError("attempt to yield across a C-call boundary")
			}
			th.hookYielded = true
			th.clearYieldVals()
			return errYieldSentinel
		}
		return err
	}
	if th.hook.IsNil() {
		clearTransfer()
		return nil
	}
	// Match PUC-Rio ldblib.c:hookf: read the current Lua hook function from registry._HOOKKEY[th]
	// on every event, and only invoke it when it is a function.
	hookFn := s.lookupLuaHook(th)
	if !hookFn.IsFunction() {
		clearTransfer()
		return nil
	}
	eventName := event.String()
	lineVal := NilValue()
	if event == HookLine && line >= 0 {
		lineVal = IntValue(int64(line))
	}
	th.inHook = true
	th.nny++
	defer func() {
		th.nny--
		th.inHook = false
		clearTransfer()
	}()
	if hookFn.isClosure() {
		s.nesting++
		defer func() { s.nesting-- }()
		if cerr := s.checkNesting(s.nesting + int(th.cCallFrames)); cerr != nil {
			return cerr
		}
		cl := s.asClosure(hookFn)
		bp := s.boundProtoOf(cl)
		savedTop := th.top
		base := s.liveStackTop(th)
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
		if uerr := th.uncaughtErr(s); uerr != nil {
			err = uerr
			th.setUncaughtErr(s, nil)
		}
		if err != nil {
			if errors.Is(err, errCoroCloseSelf) {
				if errors.Is(s.abortErr, errCoroCloseSelf) {
					s.abortErr = nil
				}
				_ = th.closeAllSyncAtFrame(s, funcIdx, entryDepth, closeErr{}, -1)
				th.abortNativeConts(s, entryDepth)
				th.top = savedTop
				return errCoroCloseSelf
			}
			if isUncatchableErr(err) {
				s.abortErr = err
				th.discardTBCAtFrame(s, funcIdx, entryDepth)
				th.closeUpvals(s, funcIdx)
				th.abortNativeConts(s, entryDepth)
				th.top = savedTop
				return err
			}
			var alreadyXP bool
			if le, ok := errors.AsType[*LuaError](err); ok && le.xpHandled {
				alreadyXP = true
			}
			kind := errKindOf(err)
			ev := s.rawRuntimeErrorToValue(th, err)
			if !alreadyXP && kind == ErrRun && (th.callerRef == arena.NullRef || th.pcallDepth > 0) {
				if outerCatch := s.outerXPCatchIdx(th, entryDepth); outerCatch >= 0 {
					hv, hk, uerr := s.callXPCallHandler(th, outerCatch, th.framesSlice(s.arena)[outerCatch].errFunc, ev)
					if uerr != nil {
						s.abortErr = uerr
						th.abortNativeConts(s, entryDepth)
						th.top = savedTop
						return uerr
					}
					ev, kind, alreadyXP = hv, hk, true
				}
			}
			if th.callerRef != arena.NullRef && th.pcallDepth == 0 {
				// Uncaught hook error killing a coroutine: preserve frames & TBC for coroutine.close/traceback.
				return &LuaError{Val: s.normalizeErrVal(ev), Kind: kind, xpHandled: alreadyXP}
			}
			xpIdx := s.outerXPCatchIdx(th, entryDepth)
			cres := th.closeAllSyncAtFrame(s, funcIdx, entryDepth, closeErr{val: s.normalizeErrVal(ev), kind: kind, set: true}, xpIdx)
			th.abortNativeConts(s, entryDepth)
			th.top = savedTop
			if errors.Is(s.abortErr, errCoroCloseSelf) {
				return errCoroCloseSelf
			}
			if isUncatchableErr(s.abortErr) {
				return s.abortErr
			}
			if cres.raised {
				return &LuaError{Val: cres.val, Kind: cres.kind, xpHandled: xpIdx >= 0 && cres.kind == ErrRun}
			}
			return &LuaError{Val: s.normalizeErrVal(ev), Kind: kind, xpHandled: alreadyXP}
		}
		th.top = savedTop
		return nil
	}
	_, err := s.callOnThreadWithHookFlag(th, hookFn, []Value{StringValue(s.intern.Intern(eventName)), lineVal}, true)
	return err
}
