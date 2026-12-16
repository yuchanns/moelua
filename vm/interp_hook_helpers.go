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
	mask := th.hookMask & (HookMaskCount | HookMaskLine)
	if mask == 0 || th.inHook || th.suppressHook {
		return nil
	}
	// Per Lua 5.5 lvm.c/ldebug.c: OP_VARARGPREP (verified at pc==0 iff isVararg)
	// is function prologue, not a traced user instruction.
	if pc == 0 && ev.bp.isVararg {
		return nil
	}
	countHook := false
	if mask&HookMaskCount != 0 {
		th.hookCount--
		if th.hookCount <= 0 {
			th.hookCount = th.baseHookCount
			countHook = true
		}
	}
	lineHook := mask&HookMaskLine != 0
	if !countHook && !lineHook {
		return nil
	}
	// Per PUC-Rio ldebug.c:956-957 (luaG_traceexec): calibrate th.top to ci.top
	// unless the upcoming instruction consumes dynamic L->top (lopcodes.c:luaP_isIT).
	frameEnd := ev.base + int(ev.bp.maxStack)
	if !usesDynamicTop(ev.insns.at(pc)) {
		th.top = frameEnd
	}
	var (
		fireLine bool
		line     int
	)
	if !countHook {
		line, fireLine = checkLineHook(&ev.frames[ev.ci], ev.bp.proto, pc)
		if !fireLine {
			return nil
		}
	}
	cf := &ev.frames[ev.ci]
	cf.dirty = true
	cf.atCurrentPC = true
	var err error
	if countHook {
		err = s.fireHookAt(th, HookCount, -1, max(th.top, frameEnd))
		if err == nil && th.hookMask&HookMaskLine != 0 {
			line, fireLine = checkLineHook(&th.framesSlice(s.arena)[ev.ci], ev.bp.proto, pc)
		}
	}
	if err == nil && fireLine {
		err = s.fireHookAt(th, HookLine, line, max(th.top, frameEnd))
	}
	// Keep atCurrentPC set while suspended via hook yield so debug.getinfo/getlocal/traceback
	// inspect the exact suspended instruction; resumeThread clears it upon resume.
	if !th.hookYielded {
		fs := th.framesSlice(s.arena)
		if ev.ci < len(fs) {
			fs[ev.ci].atCurrentPC = false
		}
	}
	return err
}

func checkLineHook(cf *callFrame, p *bytecode.Proto, pc int) (int, bool) {
	line := getFuncLine(p, pc)
	oldPC := cf.oldPC
	cf.oldPC = pc
	return line, oldPC < 0 || pc <= oldPC || line != getFuncLine(p, oldPC)
}

//go:noinline
func (s *State) fireCallHook(th *Thread, ci, nargs, nparams, entryDepth int) (bool, error) {
	if th.hookMask&HookMaskCall == 0 || th.inHook || th.suppressHook {
		return false, nil
	}
	nt := min(nargs, nparams)
	frames := th.framesSlice(s.arena)
	cf := &frames[ci]
	cf.dirty = true
	cf.ftransfer = 1
	cf.ntransfer = uint16(nt)
	if err := s.fireHookAt(th, HookCall, -1, s.luaFrameTopIn(th, frames)); err != nil {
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
	frames := th.framesSlice(s.arena)
	cf := &frames[th.nframe-1]
	cf.dirty = true
	cf.ftransfer = 1
	cf.ntransfer = uint16(nt)
	if bp.isVararg && len(bp.proto.Code) > 0 && bp.proto.Code[0].Op() == bytecode.OP_VARARGPREP {
		return nil
	}
	return s.fireHookAt(th, HookCall, -1, s.luaFrameTopIn(th, frames))
}

func (s *State) fireHook(th *Thread, event HookEvent, line int) error {
	return s.fireHookAt(th, event, line, s.luaFrameTop(th))
}

//go:noinline
func (s *State) fireHookAt(th *Thread, event HookEvent, line, top int) error {
	if !th.hasHook() || th.inHook || th.suppressHook {
		return nil
	}
	if th.hostHookRef != arena.NullGoHandle {
		hfn, ok := s.goRefs.GetAs[HostHookFunc](th.hostHookRef)
		if !ok || hfn == nil {
			return nil
		}
		savedTop := th.top
		savedNFrame := th.nframe
		// Per PUC-Rio ldo.c:441-470 (luaD_hook): C/host hooks run directly without
		// incrementing nCcalls (unlike ldblib.c:337 hookf which invokes a Lua hook
		// via lua_call), while protecting the active Lua frame's register window.
		th.inHook = true
		th.top = top
		err := hfn(s, th, event, line)
		th.top = savedTop
		if err == nil && th.nframe <= savedNFrame && !s.closeSelfPending {
			th.inHook = false
			return nil
		}
		return s.finishHostHookErr(th, event, savedNFrame, err)
	}
	return s.fireLuaHookAt(th, event, line, top)
}

//go:noinline
func (s *State) fireLuaHookAt(th *Thread, event HookEvent, line, top int) (err error) {
	// lua_closethread resets the stack before luaD_hook can enable hooks again.
	// Keep hooks disabled until that reset has run the pending __close methods.
	th.inHook = true
	defer func() { th.inHook = errors.Is(err, errCoroCloseSelf) }()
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
		savedNCcalls := s.nCcalls
		s.nCcalls++
		defer func() { s.nCcalls = savedNCcalls }()
		if s.nCcalls >= maxCCalls {
			if cerr := s.checkCStack(); cerr != nil {
				return cerr
			}
		}
		cl := s.asClosure(hookFn)
		bp := s.boundProtoOf(cl)
		savedTop := th.top
		funcIdx := top
		if err := s.ensureStackWithRoots(th, funcIdx+3+int(bp.maxStack), hookFn, nil); err != nil {
			th.top = savedTop
			return err
		}
		stack := th.stackSlice(s.arena)
		stack[funcIdx] = hookFn
		str4, err := s.Intern(eventName)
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
		hf := &th.framesSlice(s.arena)[th.nframe-1]
		hf.isHook = true
		hf.dirty = true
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
			var le *LuaError
			if errors.As(err, &le) && le.xpHandled {
				xpHandled = true
			}
			ev := s.runtimeErrorToValue(th, err)
			status := closeStatusFromErr(err)
			s.unwindFramesTo(th, entryDepth)
			// Match ldo.c:441-470 (luaD_hook -> luaD_callnoyield): close open upvalues of
			// popped hook frames before lowering th.top, while deferring <close> metamethods
			// to the enclosing protected boundary so __close runs after L->nCcalls is restored.
			th.closeUpvals(s, funcIdx)
			if !th.hasTBCAtOrAbove(s.arena, funcIdx) {
				th.top = savedTop
				if entryDepth == 0 && !th.inErrHandler {
					th.shrinkStack(s)
				}
			}
			return &LuaError{
				Val:       ev,
				xpHandled: xpHandled,
				isMemErr:  status == closeErrMem,
				isErrErr:  status == closeErrErr,
			}
		}
		th.top = savedTop
		return nil
	}
	str5, err := s.Intern(eventName)
	if err != nil {
		return err
	}
	_, err = s.callOnThreadMode(th, hookFn, []Value{StringValue(str5), lineVal}, false)
	return err
}

//go:noinline
func (s *State) finishHostHookErr(th *Thread, event HookEvent, savedNFrame int, err error) error {
	if th.nframe > savedNFrame || (err == nil && s.closeSelfPending) {
		th.inHook = true
		return errCoroCloseSelf
	}
	if errors.Is(err, ErrHookYield) {
		th.inHook = false
		if (event != HookLine && event != HookCount) || !th.IsYieldable() {
			msg := "attempt to yield across a C-call boundary"
			if (event == HookLine || event == HookCount) && s.isMainThread(th) {
				msg = "attempt to yield from outside a coroutine"
			}
			str, ierr := s.Intern(msg)
			if ierr != nil {
				return ierr
			}
			return &LuaError{Val: StringValue(str)}
		}
		th.hookYielded = true
		th.clearYieldVals()
		return errYieldSentinel
	}
	th.inHook = errors.Is(err, errCoroCloseSelf)
	return err
}

// luaFrameTopIn returns max(th.top, ci.top) when the topmost frame in frames is a
// Lua frame (matching PUC-Rio ldo.c:454-455). Kept within the inlining budget so
// hot call paths inline it even when th.nframe > 0.
func (s *State) luaFrameTopIn(th *Thread, frames []callFrame) int {
	if th.nframe > 0 {
		prev := &frames[th.nframe-1]
		if prev.kind == frameLua && prev.clRef != arena.NullRef {
			prevCL := (*Closure)(arena.PtrInPages(s.arena.PagePtrs(), prev.clRef))
			return max(th.top, prev.base+int(s.protos[prevCL.protoIdx].maxStack))
		}
	}
	return th.top
}

// luaFrameTop returns max(th.top, ci.top) when the topmost frame is a Lua frame
// (matching PUC-Rio ldo.c:454-455).
func (s *State) luaFrameTop(th *Thread) int {
	if th.nframe == 0 {
		return th.top
	}
	return s.luaFrameTopIn(th, th.framesSlice(s.arena))
}

// usesDynamicTop reports whether a traced instruction reads dynamic L->top set by the
// previous instruction (matching PUC-Rio lopcodes.c:luaP_isIT; OP_VARARGPREP only appears
// at pc==0 of vararg protos per bytecode/verify.go and is skipped before tracing).
func usesDynamicTop(inst bytecode.Instruction) bool {
	op := inst.Op()
	if op < bytecode.OP_CALL {
		return false
	}
	switch op {
	case bytecode.OP_CALL, bytecode.OP_TAILCALL, bytecode.OP_RETURN:
		return inst.B() == 0
	case bytecode.OP_SETLIST:
		return inst.VB() == 0
	default:
		return false
	}
}
