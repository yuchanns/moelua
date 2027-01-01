package vm

import (
	"errors"

	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/bytecode"
)

// checkInstructionHook runs count & line debug hooks in runHooked() (never called from fast run()).
// Returns (reload, err) where reload==true means an error was caught by pcall/xpcall.
//
//go:noinline
func (s *State) checkInstructionHook(th *Thread, ev *frameEnv, pc int, entryDepth int) (bool, error) {
	err := s.checkInstructionHookImpl(th, ev, pc)
	if err != nil {
		if err == errYieldSentinel || errors.Is(err, errYieldSentinel) {
			return false, errYieldSentinel
		}
		if s.IsClosed() {
			return false, ErrStateClosed
		}
		if s.handleError(th, entryDepth, err) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

func (s *State) checkInstructionHookImpl(th *Thread, ev *frameEnv, pc int) error {
	if th.closeSelfPending {
		return errCoroCloseSelf
	}
	if s.intrFlag != nil && s.intrFlag.Load() {
		s.intrFlag.Store(false)
		return &LuaError{Val: StringValue(s.intern.fixedErrorString("interrupted!"))}
	}
	mask := th.hookMask & (HookMaskCount | HookMaskLine)
	if mask == 0 {
		return nil
	}
	// Per Lua 5.5 lvm.c/ldebug.c: OP_VARARGPREP (verified at pc==0 iff isVararg)
	// is function prologue, not a traced user instruction.
	if pc == 0 && ev.bp.isVararg {
		return nil
	}
	// Match PUC-Rio ldebug.c:947-955 & ldo.c:444: decrement hookCount even while
	// allowhook==0 (inHook/suppressHook), while suppressing recursive hook calls.
	countHook := false
	if mask&HookMaskCount != 0 && th.hookCount > 0 {
		th.hookCount--
		if th.hookCount == 0 {
			th.hookCount = th.baseHookCount
			countHook = true
		}
	}
	if th.inHook || th.suppressHook {
		return nil
	}
	if !countHook && mask&HookMaskLine == 0 {
		return nil
	}
	cf := &ev.frames[ev.ci]
	if cf.hookYielded {
		cf.hookYielded = false
		return nil
	}
	// Per PUC-Rio ldebug.c:956-957 (luaG_traceexec): calibrate th.top to ci.top
	// unless the upcoming instruction consumes dynamic L->top (lopcodes.c:luaP_isIT).
	frameEnd := ev.base + int(ev.bp.maxStack)
	if !usesDynamicTop(ev.insns.at(pc)) {
		th.top = frameEnd
	}
	if !countHook {
		origFramesGen := th.framesGen
		line, fireLine := shouldFireLineHook(cf, ev.bp.proto, pc)
		if !fireLine {
			cf.oldPC = pc
			cf.dirty = true
			return nil
		}
		cf.dirty = true
		cf.atCurrentPC = true
		err := s.fireHookAt(th, HookLine, line, max(th.top, frameEnd))
		if err == nil {
			if th.framesGen == origFramesGen {
				cf.atCurrentPC = false
				cf.oldPC = pc
				cf.dirty = true
			} else if fs := th.framesSlice(s.arena); ev.ci < len(fs) {
				fs[ev.ci].atCurrentPC = false
				fs[ev.ci].oldPC = pc
				fs[ev.ci].dirty = true
			}
			return nil
		}
		if err == errYieldSentinel || errors.Is(err, errYieldSentinel) {
			if fs := th.framesSlice(s.arena); ev.ci < len(fs) {
				fs[ev.ci].oldPC = pc
				fs[ev.ci].dirty = true
				fs[ev.ci].hookYielded = true
			}
			th.hookYielded = true
			th.yieldStart = 0
			th.yieldCount = 0
			return errYieldSentinel
		}
		// On hook error or closed State, leave atCurrentPC intact (matching C savedpc)
		// and avoid touching framesSlice on a possibly closed arena.
		return err
	}
	cf.dirty = true
	cf.atCurrentPC = true
	// Match PUC-Rio ldebug.c:958-976: count hook fires first; if it yields, defer the
	// throw so any line hook on the same instruction (per the initial mask snapshot)
	// still runs and updates oldPC before luaD_throw(L, LUA_YIELD).
	yielded := false
	if err := s.fireHookAt(th, HookCount, -1, max(th.top, frameEnd)); err != nil {
		if err == errYieldSentinel || errors.Is(err, errYieldSentinel) {
			yielded = true
		} else {
			return err
		}
	}
	if mask&HookMaskLine != 0 {
		cf = &th.framesSlice(s.arena)[ev.ci]
		line, fireLine := shouldFireLineHook(cf, ev.bp.proto, pc)
		if fireLine {
			if lerr := s.fireHookAt(th, HookLine, line, max(th.top, frameEnd)); lerr != nil {
				if lerr == errYieldSentinel || errors.Is(lerr, errYieldSentinel) {
					yielded = true
				} else {
					return lerr
				}
			}
		}
		if fs := th.framesSlice(s.arena); ev.ci < len(fs) {
			fs[ev.ci].oldPC = pc
			fs[ev.ci].dirty = true
		}
	}
	if yielded {
		th.hookCount = 1 // ldebug.c:972-973: undo decrement to zero
		if fs := th.framesSlice(s.arena); ev.ci < len(fs) {
			fs[ev.ci].dirty = true
			fs[ev.ci].hookYielded = true // ldebug.c:974: CIST_HOOKYIELD
		}
		th.hookYielded = true
		th.yieldStart = 0
		th.yieldCount = 0
		return errYieldSentinel
	}
	if fs := th.framesSlice(s.arena); ev.ci < len(fs) {
		fs[ev.ci].atCurrentPC = false
	}
	return nil
}

func shouldFireLineHook(cf *callFrame, p *bytecode.Proto, pc int) (int, bool) {
	oldPC := cf.oldPC
	if oldPC >= 0 && pc == oldPC+1 && pc < len(p.LineInfo) && p.LineInfo[pc] == 0 {
		return 0, false
	}
	line := getFuncLine(p, pc)
	return line, oldPC < 0 || pc <= oldPC || line != getFuncLine(p, oldPC)
}

// syncCallerOldPC updates the newly exposed Lua caller frame's oldPC after a callee
// returns while any hook is active (matching PUC-Rio ldo.c:511-512 rethook, which
// updates L->oldpc even when allowhook == 0 inside a hook or finalizer).
// Kept tiny so unhooked callers inline the zero-mask guard with no call overhead.
func (s *State) syncCallerOldPC(th *Thread) {
	if th.hookMask != 0 {
		s.syncCallerOldPCSlow(th)
	}
}

//go:noinline
func (s *State) syncCallerOldPCSlow(th *Thread) {
	if th.nframe <= 0 {
		return
	}
	caller := &th.framesSlice(s.arena)[th.nframe-1]
	if caller.kind == frameLua {
		if caller.atCurrentPC {
			caller.oldPC = caller.pc
			caller.dirty = true
		} else if caller.pc > 0 {
			caller.oldPC = caller.pc - 1
			caller.dirty = true
		}
	}
}

//go:noinline
func (s *State) fireCallHook(th *Thread, nparams, entryDepth int) (bool, error) {
	if th.hookMask&HookMaskCall == 0 || th.inHook || th.suppressHook {
		return false, nil
	}
	frames := th.framesSlice(s.arena)
	if err := s.fireHookTransfer(th, HookCall, -1, s.luaFrameTopIn(th, frames), 1, nparams); err != nil {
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

// fireVarargPrepCallHook fires the deferred call/tailcall hook right after OP_VARARGPREP
// completes, temporarily marking atCurrentPC so the hook observes the first body instruction
// (matching PUC-Rio lvm.c:1964 + ldo.c:484-486).
func (s *State) fireVarargPrepCallHook(th *Thread, ci, pc, nparams int) error {
	cf := &th.framesSlice(s.arena)[ci]
	cf.dirty = true
	cf.pc = pc
	cf.oldPC = -1
	cf.atCurrentPC = true
	evKind := HookCall
	if cf.isTailCall {
		evKind = HookTailCall
	}
	if herr := s.fireHookTransfer(th, evKind, -1, s.luaFrameTop(th), 1, nparams); herr != nil {
		return herr
	}
	if fs := th.framesSlice(s.arena); ci < len(fs) {
		fs[ci].atCurrentPC = false
	}
	return nil
}

func (s *State) fireHookAt(th *Thread, event HookEvent, line, top int) error {
	return s.fireHookTransfer(th, event, line, top, 0, 0)
}

//go:noinline
func (s *State) fireHookTransfer(th *Thread, event HookEvent, line, top int, ftransfer, ntransfer int) error {
	if !th.hasHook() || th.inHook || th.suppressHook {
		return nil
	}
	hookedIdx := th.nframe - 1
	var savedFT, savedNT int
	var hookedCF *callFrame
	var origFramesGen uint32
	if hookedIdx >= 0 {
		origFramesGen = th.framesGen
		hookedCF = &th.framesSlice(s.arena)[hookedIdx]
		hookedCF.dirty = true
		hookedCF.isHooked = true
		savedFT, savedNT = th.ftransfer, th.ntransfer
		th.ftransfer = ftransfer
		th.ntransfer = ntransfer
	}
	var err error
	if th.hostHookRef != arena.NullGoHandle {
		raw, ok := s.goRefs.Get(th.hostHookRef)
		if !ok {
			goto finish
		}
		hfn, ok := raw.(hostHookRunner)
		if !ok || hfn == nil {
			goto finish
		}
		savedTop := th.top
		savedNFrame := th.nframe
		// Per PUC-Rio ldo.c:441-470 (luaD_hook): C/host hooks run directly without
		// incrementing nCcalls (unlike ldblib.c:337 hookf which invokes a Lua hook
		// via lua_call), while protecting the active Lua frame's register window.
		savedScope := th.saveCloseScope()
		savedTBC := int(th.tbclist)
		th.inHook = true
		th.top = top
		err = hfn.invoke(s, th, event, line)
		if s.IsClosed() {
			return ErrStateClosed
		}
		th.restoreCloseScope(savedScope)
		if int(th.tbclist) > savedTBC || th.top > top {
			hookBase := max(top, savedTBC+1)
			if th.hasTBCAtOrAbove(hookBase) && (err == nil || err == ErrHookYield || errors.Is(err, ErrHookYield) || th.nframe <= savedNFrame) {
				err = s.closeHostHookTBC(th, hookBase, err)
				if s.IsClosed() {
					return ErrStateClosed
				}
			} else if th.top > hookBase && (err == nil || err == ErrHookYield || errors.Is(err, ErrHookYield) || th.nframe <= savedNFrame) {
				st := th.stackSlice(s.arena)
				if end := min(th.top, len(st)); hookBase < end {
					fillNil(st[hookBase:end])
				}
			}
		}
		if err == nil && !th.closeSelfPending {
			th.top = savedTop
			th.inHook = false
		} else {
			err = s.finishHostHookErr(th, event, savedTop, savedNFrame, err)
		}
	} else {
		err = s.fireLuaHookAt(th, event, line, top)
	}
finish:
	// Match PUC-Rio ldo.c:452-469: clear CIST_HOOKED / L->transferinfo on normal
	// hook return or deferred hook yield; on hook error, leave them intact so dead
	// coroutines and xpcall handlers observe the hooked frame's exact transfer range.
	if hookedIdx >= 0 && s.collector != nil && !th.hookYielded && (err == nil || err == errYieldSentinel || errors.Is(err, errYieldSentinel)) {
		if hookedIdx < th.nframe {
			if th.framesGen == origFramesGen {
				hookedCF.isHooked = false
			} else {
				th.framesSlice(s.arena)[hookedIdx].isHooked = false
			}
		}
		th.ftransfer = savedFT
		th.ntransfer = savedNT
	}
	return err
}

//go:noinline
func (s *State) fireLuaHookAt(th *Thread, event HookEvent, line, top int) error {
	if th.hook.IsNil() {
		return nil
	}
	// lua_closethread resets the stack before luaD_hook can enable hooks again.
	// Keep hooks disabled until that reset has run the pending __close methods.
	th.inHook = true
	savedTop := th.top
	if top > th.top {
		th.top = top
	}
	th.nny++
	// Match PUC-Rio ldblib.c:326-339 (hookf): fetch registry._HOOKKEY via normal table
	// access onto the stack at top, then raw-read registry._HOOKKEY[th] and invoke it at top+1.
	hookTable, hookFn, err := s.lookupLuaHookWithTable(th)
	if err != nil {
		if s.collector != nil {
			th.nny--
			th.inHook = errors.Is(err, errCoroCloseSelf)
		}
		return err
	}
	if !hookFn.IsFunction() {
		if s.collector != nil {
			th.top = savedTop
			th.nny--
			th.inHook = false
		}
		return nil
	}
	eventName := event.String()
	lineVal := NilValue()
	if event == HookLine && line >= 0 {
		lineVal = IntValue(int64(line))
	}
	tableIdx := top
	funcIdx := top + 1
	if !hookFn.IsClosure() {
		return s.fireNativeLuaHookAt(th, hookTable, hookFn, eventName, lineVal, tableIdx, funcIdx, savedTop)
	}
	savedNCcalls := s.nCcalls
	s.nCcalls++
	if s.nCcalls >= maxCCalls {
		if cerr := s.checkCallDepth(); cerr != nil {
			s.nCcalls = savedNCcalls
			if s.collector != nil {
				th.nny--
				th.inHook = false
			}
			return cerr
		}
	}
	cl := s.asClosure(hookFn)
	bp := s.boundProtoOf(cl)
	if err := th.ensureStackWithRoots2(s, funcIdx+3+int(bp.maxStack), hookTable, hookFn, nil); err != nil {
		s.nCcalls = savedNCcalls
		if s.collector != nil {
			th.top = savedTop
			th.nny--
			th.inHook = errors.Is(err, errCoroCloseSelf)
		}
		return err
	}
	origStackGen := th.stackGen
	stack := th.stackSlice(s.arena)
	stack[tableIdx] = hookTable
	stack[funcIdx] = hookFn
	th.top = funcIdx + 1
	str4, err := s.Intern(eventName)
	if err != nil {
		s.nCcalls = savedNCcalls
		if s.collector != nil {
			stack = th.stackSlice(s.arena)
			stack[tableIdx] = NilValue()
			stack[funcIdx] = NilValue()
			th.top = savedTop
			th.nny--
			th.inHook = errors.Is(err, errCoroCloseSelf)
		}
		return err
	}
	if th.stackGen != origStackGen {
		stack = th.stackSlice(s.arena)
		origStackGen = th.stackGen
	}
	stack[funcIdx+1] = StringValue(str4)
	th.top = funcIdx + 2
	// Match ldblib.c:332 + lapi.c:570-583 (lua_pushstring -> luaC_checkGC): run pending GC
	// with [hookTable, hookFn, eventName] live on the stack so __gc can observe/edit them.
	if s.gcNeedsCheck() {
		if gerr := s.runNativeSlotGC(NilValue(), false); gerr != nil {
			s.nCcalls = savedNCcalls
			if s.collector != nil {
				th.nny--
				th.inHook = errors.Is(gerr, errCoroCloseSelf)
			}
			return gerr
		}
		stack = th.stackSlice(s.arena)
		origStackGen = th.stackGen
		if liveFn := stack[funcIdx]; liveFn != hookFn {
			hookFn = liveFn
			if !hookFn.IsClosure() {
				liveEv := stack[funcIdx+1]
				stack[funcIdx] = NilValue()
				stack[funcIdx+1] = NilValue()
				th.top = funcIdx
				s.nCcalls = savedNCcalls
				return s.callNativeLuaHookAt(th, hookFn, liveEv, lineVal, tableIdx, savedTop)
			}
			cl = s.asClosure(hookFn)
		}
	} else {
		s.clearGCCheckArmed()
	}
	stack[funcIdx+2] = lineVal
	th.top = funcIdx + 3
	entryDepth := th.nframe
	if err := th.pushLuaFrame(s, cl, funcIdx, 2, 0); err != nil {
		s.nCcalls = savedNCcalls
		if s.collector != nil {
			stack = th.stackSlice(s.arena)
			fillNil(stack[tableIdx : funcIdx+3])
			th.top = savedTop
			th.nny--
			th.inHook = errors.Is(err, errCoroCloseSelf)
		}
		return err
	}
	if s.needsHookedRun(th) {
		err = s.runHooked(th, entryDepth)
	} else {
		err = s.runFast(th, entryDepth)
	}
	if uerr := th.takeUncaughtErr(s); uerr != nil {
		err = uerr
	}
	if err == nil && th.closeSelfPending {
		err = errCoroCloseSelf
	}
	if err != nil {
		// Match ldo.c:441-470,956-996 (luaD_hook -> luaD_callnoyield): do NOT unwind
		// hook frames, close upvalues, or lower th.top here — let the actual enclosing
		// catching boundary (pcall/xpcall handleError, dead coroutine failResume, or
		// top-level host State.Call) preserve or unwind the live error stack. Release
		// frame-owned call-depth slots before restoring savedNCcalls so a later
		// unwindFramesTo cannot subtract them a second time.
		if s.collector != nil {
			s.releaseFrameCallDepthFrom(th, entryDepth)
		}
		s.nCcalls = savedNCcalls
		if s.collector != nil {
			th.nny--
			th.inHook = errors.Is(err, errCoroCloseSelf)
		}
		return err
	}
	s.nCcalls = savedNCcalls
	if s.collector != nil {
		if th.stackGen == origStackGen {
			stack[tableIdx] = NilValue()
		} else if st := th.stackSlice(s.arena); tableIdx < len(st) {
			st[tableIdx] = NilValue()
		}
		th.top = savedTop
		th.nny--
		th.inHook = false
	}
	return nil
}

//go:noinline
func (s *State) fireNativeLuaHookAt(th *Thread, hookTable, hookFn Value, eventName string, lineVal Value, tableIdx, funcIdx, savedTop int) error {
	if err := th.ensureStackWithRoots2(s, funcIdx+3, hookTable, hookFn, nil); err != nil {
		if s.collector != nil {
			th.top = savedTop
			th.nny--
			th.inHook = errors.Is(err, errCoroCloseSelf)
		}
		return err
	}
	st := th.stackSlice(s.arena)
	st[tableIdx] = hookTable
	st[funcIdx] = hookFn
	th.top = funcIdx + 1
	str5, ierr := s.Intern(eventName)
	if ierr != nil {
		if s.collector != nil {
			if st := th.stackSlice(s.arena); funcIdx < len(st) {
				st[tableIdx] = NilValue()
				st[funcIdx] = NilValue()
			}
			th.top = savedTop
			th.nny--
			th.inHook = errors.Is(ierr, errCoroCloseSelf)
		}
		return ierr
	}
	st = th.stackSlice(s.arena)
	st[funcIdx+1] = StringValue(str5)
	th.top = funcIdx + 2
	if s.gcNeedsCheck() {
		if gerr := s.runNativeSlotGC(NilValue(), false); gerr != nil {
			if s.collector != nil {
				th.nny--
				th.inHook = errors.Is(gerr, errCoroCloseSelf)
			}
			return gerr
		}
		st = th.stackSlice(s.arena)
	} else {
		s.clearGCCheckArmed()
	}
	liveFn := st[funcIdx]
	liveEv := st[funcIdx+1]
	st[funcIdx] = NilValue()
	st[funcIdx+1] = NilValue()
	th.top = funcIdx
	return s.callNativeLuaHookAt(th, liveFn, liveEv, lineVal, tableIdx, savedTop)
}

func (s *State) callNativeLuaHookAt(th *Thread, hookFn, evVal, lineVal Value, tableIdx, savedTop int) error {
	_, err := s.callOnThreadMode(th, hookFn, []Value{evVal, lineVal}, false)
	if s.collector != nil {
		if err == nil {
			if st := th.stackSlice(s.arena); tableIdx < len(st) {
				st[tableIdx] = NilValue()
			}
			th.top = savedTop
		}
		th.nny--
		th.inHook = err != nil && errors.Is(err, errCoroCloseSelf)
	}
	return err
}

// closeHostHookTBC closes any to-be-closed slots registered by a Go HostHookFunc
// above hookBase before the hook restores th.top to savedTop (matching ldo.c:441-470
// where C hooks share the hooked frame without a separate return frame).
//
//go:noinline
func (s *State) closeHostHookTBC(th *Thread, hookBase int, err error) error {
	if th.closeSelfPending || errors.Is(err, errCoroCloseSelf) {
		return err
	}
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
			s.clearCloseSelf(th)
		}
	}()

	if err == nil || errors.Is(err, ErrHookYield) {
		closeRes := th.closeAllSync(s, hookBase, closeOK, NilValue())
		if s.IsClosed() {
			return ErrStateClosed
		}
		if th.closeSelfPending {
			return errCoroCloseSelf
		}
		if closeRes.hasErr() {
			return s.closeErrToLuaError(closeRes)
		}
		return err
	}

	p := s.prepareCloseError(th, err)
	if s.IsClosed() {
		return ErrStateClosed
	}
	if th.closeSelfPending {
		return errCoroCloseSelf
	}
	closeRes := th.closeAllSync(s, hookBase, p.status, p.ev)
	if s.IsClosed() {
		return ErrStateClosed
	}
	p.applyCloseResult(closeRes)
	if th.closeSelfPending {
		return errCoroCloseSelf
	}
	return s.finalizeCloseError(&p, err, true)
}

//go:noinline
func (s *State) finishHostHookErr(th *Thread, event HookEvent, savedTop, savedNFrame int, err error) error {
	if th.closeSelfPending || errors.Is(err, errCoroCloseSelf) {
		th.top = savedTop
		th.inHook = true
		return errCoroCloseSelf
	}
	if errors.Is(err, ErrHookYield) {
		th.top = savedTop
		th.inHook = false
		if (event != HookLine && event != HookCount) || !th.IsYieldable() {
			msg := "attempt to yield across a C-call boundary"
			if (event == HookLine || event == HookCount) && s.isMainThread(th) {
				msg = "attempt to yield from outside a coroutine"
			}
			str, ierr := s.InternKey(msg)
			if ierr != nil {
				return ierr
			}
			sv := StringValue(str)
			if gerr := s.gcCheckWithVal(sv); gerr != nil {
				return gerr
			}
			return &LuaError{Val: sv}
		}
		return errYieldSentinel
	}
	// Preserve th.top and live failing frames above savedNFrame when a host hook
	// returns an error from an Unprotected operation (matching fireLuaHookAt).
	if th.nframe <= savedNFrame {
		th.top = savedTop
	}
	th.inHook = false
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
