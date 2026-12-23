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
		if s.IsClosed() {
			return false, ErrStateClosed
		}
		if errors.Is(err, errYieldSentinel) {
			return false, errYieldSentinel
		}
		if s.handleError(th, entryDepth, err) {
			return true, nil
		}
		if s.IsClosed() {
			return false, ErrStateClosed
		}
		if uerr := th.takeUncaughtErr(s); uerr != nil {
			err = uerr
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
		if s.IsClosed() {
			return ErrStateClosed
		}
		if err == nil && th.hookMask&HookMaskLine != 0 {
			line, fireLine = checkLineHook(&th.framesSlice(s.arena)[ev.ci], ev.bp.proto, pc)
		}
	}
	if err == nil && fireLine {
		err = s.fireHookAt(th, HookLine, line, max(th.top, frameEnd))
		if s.IsClosed() {
			return ErrStateClosed
		}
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
func (s *State) fireCallHook(th *Thread, nparams, entryDepth int) (bool, error) {
	if th.hookMask&HookMaskCall == 0 || th.inHook || th.suppressHook {
		return false, nil
	}
	frames := th.framesSlice(s.arena)
	if err := s.fireHookTransfer(th, HookCall, -1, s.luaFrameTopIn(th, frames), 1, nparams); err != nil {
		if s.IsClosed() {
			return false, ErrStateClosed
		}
		if s.handleError(th, entryDepth, err) {
			return true, nil
		}
		if s.IsClosed() {
			return false, ErrStateClosed
		}
		if uerr := th.takeUncaughtErr(s); uerr != nil {
			err = uerr
		}
		return false, err
	}
	return false, nil
}

// fireLuaCallHook triggers a Lua "call" hook for the newly pushed Lua frame at th.frames[th.nframe-1].
// For vararg functions starting with OP_VARARGPREP, the hook is deferred until OP_VARARGPREP
// completes (matching Lua 5.5.1 lvm.c:1961-1968 so debug.getlocal(2, -1) and ...t are visible).
func (s *State) fireLuaCallHook(th *Thread, cl *Closure) error {
	if th.hookMask&HookMaskCall == 0 || th.inHook || th.suppressHook {
		return nil
	}
	bp := s.boundProtoOf(cl)
	if bp.isVararg && len(bp.proto.Code) > 0 && bp.proto.Code[0].Op() == bytecode.OP_VARARGPREP {
		return nil
	}
	frames := th.framesSlice(s.arena)
	return s.fireHookTransfer(th, HookCall, -1, s.luaFrameTopIn(th, frames), 1, int(bp.numParams))
}

func (s *State) fireHookAt(th *Thread, event HookEvent, line, top int) error {
	return s.fireHookTransfer(th, event, line, top, 0, 0)
}

//go:noinline
func (s *State) fireHookTransfer(th *Thread, event HookEvent, line, top int, ftransfer, ntransfer int) (err error) {
	if !th.hasHook() || th.inHook || th.suppressHook {
		return nil
	}
	hookedIdx := th.nframe - 1
	if hookedIdx >= 0 {
		cf := &th.framesSlice(s.arena)[hookedIdx]
		cf.dirty = true
		cf.isHooked = true
		savedFT, savedNT := th.ftransfer, th.ntransfer
		th.ftransfer = int32(ftransfer)
		th.ntransfer = int32(ntransfer)
		defer func() {
			if s.IsClosed() {
				return
			}
			// Match PUC-Rio ldo.c:452-469: only clear CIST_HOOKED / L->transferinfo on
			// normal hook return; on hook error or hook yield, leave them intact so dead
			// coroutines and xpcall handlers observe the hooked frame's exact transfer range.
			if err == nil && !th.hookYielded {
				if hookedIdx < th.nframe {
					th.framesSlice(s.arena)[hookedIdx].isHooked = false
				}
				th.ftransfer = savedFT
				th.ntransfer = savedNT
			}
		}()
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
		savedScope := th.saveCloseScope()
		savedScopeMaxID := s.nextCloseScopeID
		th.clearCloseScope()
		th.inHook = true
		th.top = top
		hookBase := max(s.luaFrameTop(th), int(th.tbclist)+1)
		err := hfn(s, th, event, line)
		if s.IsClosed() {
			return ErrStateClosed
		}
		th.restoreCloseScope(savedScope)
		s.discardStagedReturnsSince(th.self, savedNFrame, savedScopeMaxID)
		yield := false
		if err != nil && !s.closeSelfPending {
			yield, err = s.resolveHostHookYield(th, event, err)
			if s.IsClosed() {
				return ErrStateClosed
			}
		}
		if err == nil && !s.closeSelfPending {
			if th.hasTBCAtOrAbove(hookBase) {
				err = s.closeHostHookTBC(th, hookBase)
				if s.IsClosed() {
					return ErrStateClosed
				}
			} else if th.top > hookBase {
				st := th.stackSlice(s.arena)
				if end := min(th.top, len(st)); hookBase < end {
					fillNil(st[hookBase:end])
				}
			}
		}
		if err == nil && !s.closeSelfPending {
			th.top = savedTop
			th.inHook = false
			if yield {
				th.hookYielded = true
				th.yieldStart = 0
				th.yieldCount = 0
				return errYieldSentinel
			}
			return nil
		}
		return s.finishHostHookErr(th, err)
	}
	return s.fireLuaHookAt(th, event, line, top)
}

//go:noinline
func (s *State) fireLuaHookAt(th *Thread, event HookEvent, line, top int) (err error) {
	// Per PUC-Rio ldo.c:459-465 (luaD_hook): disable hooks on entry and only
	// re-enable on normal return; on error or self-close, the enclosing protected
	// boundary (finishpcallk / luaD_pcall / luaD_closeprotected) or thread reset
	// restores L->allowhook.
	th.inHook = true
	defer func() {
		if !s.IsClosed() && err == nil && !s.closeSelfPending {
			th.inHook = false
		}
	}()
	if !th.luaHook {
		return nil
	}
	// Match PUC-Rio ldblib.c:326-339 (hookf): fetch registry._HOOKKEY onto the stack at
	// top, then look up registry._HOOKKEY[th] and invoke it at top+1 when it is a function.
	hookTable, hookFn := s.lookupLuaHookWithTable(th)
	if !hookFn.IsFunction() {
		return nil
	}
	eventName := event.String()
	lineVal := NilValue()
	if event == HookLine && line >= 0 {
		lineVal = IntValue(int64(line))
	}
	th.nny++
	defer func() {
		if !s.IsClosed() {
			th.nny--
		}
	}()
	savedTop := th.top
	tableIdx := top
	funcIdx := top + 1
	if hookFn.IsClosure() {
		savedNCcalls := s.nCcalls
		s.nCcalls++
		defer func() { s.nCcalls = savedNCcalls }()
		if s.nCcalls >= maxCCalls {
			if cerr := s.checkCallDepth(); cerr != nil {
				return cerr
			}
		}
		cl := s.asClosure(hookFn)
		bp := s.boundProtoOf(cl)
		if err := s.ensureStackWithRoots(th, funcIdx+3+int(bp.maxStack), hookFn, nil); err != nil {
			th.top = savedTop
			return err
		}
		stack := th.stackSlice(s.arena)
		stack[tableIdx] = hookTable
		stack[funcIdx] = hookFn
		th.top = funcIdx + 1
		str4, err := s.Intern(eventName)
		if err != nil {
			stack = th.stackSlice(s.arena)
			stack[tableIdx] = NilValue()
			stack[funcIdx] = NilValue()
			th.top = savedTop
			return err
		}
		stack = th.stackSlice(s.arena)
		stack[funcIdx+1] = StringValue(str4)
		stack[funcIdx+2] = lineVal
		th.top = funcIdx + 3
		entryDepth := th.nframe
		if err := th.pushLuaFrame(s, cl, funcIdx, 2, 0); err != nil {
			stack = th.stackSlice(s.arena)
			fillNil(stack[tableIdx : funcIdx+3])
			th.top = savedTop
			return err
		}
		if s.needsHookedRun(th) {
			err = s.runHooked(th, entryDepth)
		} else {
			err = s.runFast(th, entryDepth)
		}
		if s.IsClosed() {
			return ErrStateClosed
		}
		if uerr := th.takeUncaughtErr(s); uerr != nil {
			err = uerr
		}
		if err == nil && s.closeSelfPending {
			err = errCoroCloseSelf
		}
		if err != nil {
			// Match ldo.c:441-470,956-996 (luaD_hook -> luaD_callnoyield): do NOT unwind
			// hook frames, close upvalues, or lower th.top here — let the actual enclosing
			// catching boundary (pcall/xpcall handleError, dead coroutine failResume, or
			// top-level host State.Call) preserve or unwind the live error stack. Release
			// frame-owned call-depth slots before defer restores savedNCcalls so a later
			// unwindFramesTo cannot subtract them a second time.
			s.releaseFrameCallDepthFrom(th, entryDepth)
			return err
		}
		if st := th.stackSlice(s.arena); tableIdx < len(st) {
			st[tableIdx] = NilValue()
		}
		th.top = savedTop
		return nil
	}
	if err := s.ensureStackWithRoots(th, funcIdx+1, hookFn, nil); err != nil {
		return err
	}
	th.stackSlice(s.arena)[tableIdx] = hookTable
	th.top = funcIdx
	str5, ierr := s.Intern(eventName)
	if ierr != nil {
		if st := th.stackSlice(s.arena); tableIdx < len(st) {
			st[tableIdx] = NilValue()
		}
		th.top = savedTop
		return ierr
	}
	_, err = s.callOnThreadMode(th, hookFn, []Value{StringValue(str5), lineVal}, threadCallInternal)
	if s.IsClosed() {
		return ErrStateClosed
	}
	if err == nil && s.closeSelfPending {
		err = errCoroCloseSelf
	}
	if err == nil {
		if st := th.stackSlice(s.arena); tableIdx < len(st) {
			st[tableIdx] = NilValue()
		}
		th.top = savedTop
	}
	return err
}

//go:noinline
func (s *State) resolveHostHookYield(th *Thread, event HookEvent, err error) (bool, error) {
	if !errors.Is(err, ErrHookYield) {
		return false, err
	}
	lineOrCount := event == HookLine || event == HookCount
	if lineOrCount && th.IsYieldable() {
		return true, nil
	}
	return false, s.yieldError(lineOrCount && s.isMainThread(th))
}

// closeHostHookTBC closes any to-be-closed slots registered by a Go HostHookFunc
// above hookBase before the hook restores th.top to savedTop (matching ldo.c:441-470
// where C hooks share the hooked frame without a separate return frame).
//
//go:noinline
func (s *State) closeHostHookTBC(th *Thread, hookBase int) error {
	savedNCcalls := s.nCcalls
	savedErrFunc := th.errFuncSlot
	th.errFuncSlot = 0
	th.nny++
	defer func() {
		if s.IsClosed() {
			return
		}
		th.nny--
		th.errFuncSlot = savedErrFunc
		s.nCcalls = savedNCcalls
		if savedNCcalls == 0 {
			s.closeSelfPending = false
		}
	}()

	closeRes := th.closeAllSync(s, hookBase, closeOK, NilValue())
	if s.IsClosed() {
		return ErrStateClosed
	}
	if s.closeSelfPending {
		return errCoroCloseSelf
	}
	if closeRes.hasErr() {
		return s.closeErrToLuaError(closeRes)
	}
	return nil
}

//go:noinline
func (s *State) finishHostHookErr(th *Thread, err error) error {
	if s.closeSelfPending || errors.Is(err, errCoroCloseSelf) {
		th.inHook = true
		return errCoroCloseSelf
	}
	// Per PUC-Rio ldo.c:459-465 & ldebug.c:840: a failing hook keeps hooks
	// disabled and preserves its stack & pending TBC slots through any active
	// message handler; the enclosing protected boundary or thread reset restores
	// th.inHook before closing TBC slots.
	return s.handleNativeCallError(th, err)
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
