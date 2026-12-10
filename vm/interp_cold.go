package vm

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/internal/arena"
)

type coldAction uint8

const (
	coldContinue coldAction = iota
	coldReload
	coldReturn
)

func (s *State) catchSlow(th *Thread, ev *frameEnv, pushed bool, err error) (bool, error) {
	if err != nil {
		if s.handleError(th, ev.entryDepth, err) {
			return true, nil
		}
		if uerr := th.uncaughtErr(s); uerr != nil {
			err = uerr
			th.setUncaughtErr(s, nil)
		}
		if !IsYieldError(err) && (th.callerRef == arena.NullRef || th.pcallDepth > 0) && th.nframe > ev.ci+1 {
			if !errors.Is(err, errCoroCloseSelf) && !isUncatchableErr(err) && th.hasNativeTBCAtFrame(s.arena, ev.ci+1) {
				xpIdx := s.outerXPCatchIdx(th, ev.ci+1)
				cres := th.closeAllSyncAtFrame(s, th.framesSlice(s.arena)[ev.ci+1].base, ev.ci+1, closeErr{val: errorToLuaValue(s, err), kind: errKindOf(err), set: true}, xpIdx)
				if s.abortErr != nil {
					err = s.abortErr
				} else if cres.raised {
					err = &LuaError{Val: cres.val, Kind: cres.kind, xpHandled: xpIdx >= 0 && cres.kind == ErrRun}
				}
			}
			th.abortNativeConts(s, ev.ci+1)
		}
		if s.abortErr != nil {
			return false, s.abortErr
		}
		return false, err
	}
	return pushed, nil
}

// prepareLuaFrame completes any pending non-Lua boundary frame (framePCall/frameXPCall)
// or yieldable continuation (finish != finishNone) at the top of th.frames.
// Outlined out of (*State).run so reloadFrame stays a single fast branch.
//
//go:noinline
func (s *State) restoreCallerTop(th *Thread, frames []callFrame) {
	if cf := &frames[th.nframe-1]; cf.kind == frameLua && cf.finish == finishNone {
		th.top = s.luaFrameEnd(cf)
	}
}

// luaFrameEnd returns the first stack slot past a Lua frame's register window.
func (s *State) luaFrameEnd(cf *callFrame) int {
	return cf.base + int(s.boundProtoOf(s.frameClosure(cf)).maxStack)
}

func (s *State) syncCallerOldPC(th *Thread) {
	if th.nframe > 0 && th.hookMask != 0 && !th.inHook {
		if caller := &th.framesSlice(s.arena)[th.nframe-1]; caller.kind == frameLua && caller.pc > 0 {
			caller.oldPC = caller.pc - 1
		}
	}
}

func (s *State) checkNesting(next int) error {
	if next < maxNesting {
		return nil
	}
	if next == maxNesting {
		err := s.runError("C stack overflow")
		if le, ok := err.(*LuaError); ok {
			le.cstackBump = true
		}
		return err
	}
	if next >= maxNestingErr {
		return &LuaError{Val: StringValue(s.intern.Intern("error in error handling")), Kind: ErrErr}
	}
	return nil
}

func (s *State) outerXPCatchIdx(th *Thread, limit int) int {
	if limit > th.nframe {
		limit = th.nframe
	}
	frames := th.framesSlice(s.arena)
	for j := limit - 1; j >= 0; j-- {
		if frames[j].isProtectedFrame() {
			if frames[j].hasErrFunc() {
				return j
			}
			return -1
		}
	}
	return -1
}

func (s *State) prepareLuaFrame(th *Thread, entryDepth int) (bool, error) {
	for th.nframe > entryDepth {
		cf := &th.framesSlice(s.arena)[th.nframe-1]
		if cf.finish != finishNone {
			cont, err := s.completeFinishOp(th, cf, entryDepth)
			if err != nil {
				if IsYieldError(err) {
					return false, errYieldSentinel
				}
				if s.handleError(th, entryDepth, err) {
					continue
				}
				if uerr := th.uncaughtErr(s); uerr != nil {
					err = uerr
					th.setUncaughtErr(s, nil)
				}
				if s.abortErr != nil {
					return false, s.abortErr
				}
				return false, err
			}
			if !cont {
				continue
			}
			cf = &th.framesSlice(s.arena)[th.nframe-1]
		}
		if cf.kind != frameLua {
			var (
				done bool
				err  error
			)
			if cf.kind == frameNative {
				done, err = s.finishNativeContReturn(th, entryDepth)
			} else {
				done, err = s.finishPCallReturn(th, entryDepth)
			}
			if err != nil {
				if IsYieldError(err) {
					return false, errYieldSentinel
				}
				if s.handleError(th, entryDepth, err) {
					continue
				}
				if uerr := th.uncaughtErr(s); uerr != nil {
					err = uerr
					th.setUncaughtErr(s, nil)
				}
				if s.abortErr != nil {
					return false, s.abortErr
				}
				return false, err
			}
			if done {
				return true, nil
			}
			continue
		}
		return false, nil
	}
	return true, nil
}

// finishPCallReturn completes a protected call frame (framePCall / frameXPCall)
// whose callee returned normally, prepending `true` to the callee's results.
//
//go:noinline
func (s *State) finishPCallReturn(th *Thread, entryDepth int) (bool, error) {
	cf := &th.framesSlice(s.arena)[th.nframe-1]
	funcIdx := cf.funcIdx
	nres := cf.nresults
	topProt := cf.topProtected
	calleeStart := funcIdx + 2
	retStart := funcIdx + 1
	if cf.kind == frameXPCall {
		calleeStart = funcIdx + 4
		retStart = funcIdx + 3
	}
	got := max(0, th.top-calleeStart)
	total := 1 + got
	if err := th.ensureStack(s, max(retStart+total, funcIdx+max(nres, total))+4); err != nil {
		return false, err
	}
	th.stackSlice(s.arena)[retStart] = TrueValue()
	th.top = retStart + total
	if !topProt && th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
		cf = &th.framesSlice(s.arena)[th.nframe-1]
		cf.ftransfer = uint16(retStart - cf.base + 1)
		cf.ntransfer = uint16(total)
		if herr := s.fireHook(th, HookReturn, -1); herr != nil {
			th.popTopFrame(s)
			s.syncCallerOldPC(th)
			return false, herr
		}
	}
	th.popTopFrame(s)
	s.syncCallerOldPC(th)
	st := th.stackSlice(s.arena)
	if nres < 0 { // MULTRET
		copy(st[funcIdx:funcIdx+total], st[retStart:retStart+total])
		th.top = funcIdx + total
	} else {
		cp := min(total, nres)
		if cp > 0 {
			copy(st[funcIdx:funcIdx+cp], st[retStart:retStart+cp])
		}
		if cp < nres {
			fillNil(st[funcIdx+cp : funcIdx+nres])
		}
		th.top = funcIdx + nres
		if th.nframe > 0 {
			s.restoreCallerTop(th, th.framesSlice(s.arena))
		}
	}
	return th.nframe <= entryDepth, nil
}

// finishPCallError finishes returning [false, errVal] from a catching framePCall / frameXPCall
// (called either directly from handleError or from resumeCloseTBC after yieldable TBC close).
func (s *State) finishPCallError(th *Thread, catchIdx int, errVal Value, errKind ErrorKind, entryDepth int) (bool, error) {
	cf := &th.framesSlice(s.arena)[catchIdx]
	funcIdx := cf.funcIdx
	nres := cf.nresults
	topProt := cf.topProtected
	calleeStart := funcIdx + 2
	if cf.kind == frameXPCall {
		calleeStart = funcIdx + 4
	}
	th.errKind = errKind
	if !topProt && th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
		// Match lbaselib.c:finishpcall: stack has [..., errVal, false, errVal] -> ftransfer = calleeStart+1 - base + 1, ntransfer = 2.
		if err := s.ensureStackWithRoots(th, calleeStart+3+4, errVal, nil); err != nil {
			th.popTopFrame(s)
			s.syncCallerOldPC(th)
			return false, err
		}
		st := th.stackSlice(s.arena)
		st[calleeStart] = errVal
		st[calleeStart+1] = FalseValue()
		st[calleeStart+2] = errVal
		th.top = calleeStart + 3
		cf = &th.framesSlice(s.arena)[catchIdx]
		cf.ftransfer = uint16(calleeStart + 1 - cf.base + 1)
		cf.ntransfer = 2
		if herr := s.fireHook(th, HookReturn, -1); herr != nil {
			th.popTopFrame(s)
			s.syncCallerOldPC(th)
			return false, herr
		}
		st = th.stackSlice(s.arena)
		res0, res1 := st[calleeStart+1], st[calleeStart+2]
		th.popTopFrame(s)
		s.syncCallerOldPC(th)
		if perr := th.placeResults(s, funcIdx, []Value{res0, res1}, nres); perr != nil {
			return false, perr
		}
		if nres >= 0 && th.nframe > 0 {
			s.restoreCallerTop(th, th.framesSlice(s.arena))
		}
		return th.nframe <= entryDepth, nil
	}
	th.popTopFrame(s)
	s.syncCallerOldPC(th)
	if perr := th.placeResults(s, funcIdx, []Value{FalseValue(), errVal}, nres); perr != nil {
		return false, perr
	}
	if nres >= 0 && th.nframe > 0 {
		s.restoreCallerTop(th, th.framesSlice(s.arena))
	}
	return th.nframe <= entryDepth, nil
}

// callXPCallHandler invokes xpcall/PCallCont message handler msgh recursively on top of the
// active failing frames (matching PUC-Rio ldebug.c:840-854 luaG_errormsg, where L->errfunc
// remains active across recursive handler errors until C-stack headroom maxNestingErr=220).
//
//go:noinline
func (s *State) callXPCallHandler(th *Thread, xpFrameIdx int, msgh Value, errVal Value) (Value, ErrorKind, error) {
	if s.nesting+int(th.cCallFrames) >= maxNestingErr {
		return StringValue(s.intern.Intern("error in error handling")), ErrErr, nil
	}
	prevErrH := th.inErrHandler
	th.inErrHandler = true
	defer func() { th.inErrHandler = prevErrH }()

	// Match PUC-Rio ldebug.c:844-847: luaG_errormsg places errfunc over L->top-1
	// (e.g. error()'s slot 1) so debug.getlocal(2, 1) inside msgh sees no C temporary.
	savedTop := th.top
	if th.nframe > 0 {
		if cf := &th.framesSlice(s.arena)[th.nframe-1]; cf.kind == frameNative && th.top > cf.base {
			th.top--
			defer func() { th.top = savedTop }()
		}
	}

	hres, herr := s.callOnThread(th, msgh, []Value{errVal})
	if herr != nil {
		if errors.Is(herr, errCoroCloseSelf) || isUncatchableErr(herr) {
			return NilValue(), ErrRun, herr
		}
		if le, ok := errors.AsType[*LuaError](herr); ok {
			if le.xpHandled || le.ErrorKind() != ErrRun {
				return s.normalizeErrVal(le.Val), le.ErrorKind(), nil
			}
		}
		// Error occurred before entering Lua (e.g. non-callable msgh): bump nesting and re-enter.
		s.nesting++
		defer func() { s.nesting-- }()
		if cerr := s.checkNesting(s.nesting + int(th.cCallFrames)); cerr != nil {
			if isErrErr(cerr) {
				return StringValue(s.intern.Intern("error in error handling")), ErrErr, nil
			}
			return s.callXPCallHandler(th, xpFrameIdx, msgh, errorToLuaValue(s, cerr))
		}
		return s.callXPCallHandler(th, xpFrameIdx, msgh, s.rawRuntimeErrorToValue(th, herr))
	}
	if len(hres) == 0 || hres[0].IsNil() {
		return StringValue(s.intern.Intern("<no error object>")), ErrRun, nil
	}
	return hres[0], ErrRun, nil
}

func (s *State) normalizeErrVal(v Value) Value {
	if v.IsNil() {
		return StringValue(s.intern.Intern("<no error object>"))
	}
	return v
}

func (s *State) runtimeErrorToValue(th *Thread, err error) Value {
	if err == nil {
		return NilValue()
	}
	return s.normalizeErrVal(s.rawRuntimeErrorToValue(th, err))
}

func (s *State) rawRuntimeErrorToValue(th *Thread, err error) Value {
	if err == nil {
		return NilValue()
	}
	if le, ok := errors.AsType[*LuaError](err); ok {
		return le.Val
	}
	msg := err.Error()
	// Plain Go errors raised from a Lua frame mirror luaG_addinfo ("src:line: " or "?:?: " if stripped).
	// Plain Go errors raised from a native frame mirror luaL_error -> luaL_where(1) (only "src:line: "
	// when level 1 is a Lua frame with currentline > 0, never "?:?: ").
	if th != nil && th.nframe > 0 {
		frames := th.framesSlice(s.arena)
		topCF := &frames[th.nframe-1]
		var prefix string
		if topCF.kind == frameLua && !th.inNativeCallback && topCF.clRef != arena.NullRef {
			p := s.boundProtoOf(s.frameClosure(topCF)).proto
			if p.NoSource {
				prefix = "?:?: "
			} else {
				pc := topCF.pc
				if !topCF.atCurrentPC && pc > 0 {
					pc--
				}
				line := getFuncLine(p, pc)
				if line > 0 {
					prefix = fmt.Sprintf("%s:%d: ", shortSrc(p.Source), line)
				} else {
					prefix = fmt.Sprintf("%s:?: ", shortSrc(p.Source))
				}
			}
		} else if topCF.kind == frameNative && !errors.Is(err, errTableOverflow) && !errors.Is(err, errStackOverflow) {
			prefix = s.Where(1)
		}
		if prefix != "" {
			joined, jerr := s.joinStringsWithCancel(prefix, msg)
			if jerr != nil {
				if isUncatchableErr(jerr) || s.abortErr != nil {
					return NilValue()
				}
				return StringValue(s.intern.Intern("not enough memory"))
			}
			msg = joined
		}
	}
	if ls, ierr := s.TryIntern(msg); ierr == nil {
		return StringValue(ls)
	}
	return StringValue(s.intern.Intern("not enough memory"))
}

// handleError unwinds th.frames inside the flat loop (ZERO Go panic/recover!),
// closing upvalues & <close> TBC vars, catching errors at framePCall / frameXPCall / protected frameNative.
// Returns true if caught (caller should goto reloadFrame).
//
//go:noinline
func (s *State) handleError(th *Thread, entryDepth int, err error) bool {
	if IsYieldError(err) || err == errCoroCloseSelf || errors.Is(err, errCoroCloseSelf) || isUncatchableErr(err) {
		return false
	}
	var alreadyXPHandled, cstackBump bool
	errKind := errKindOf(err)
	if le, ok := errors.AsType[*LuaError](err); ok {
		alreadyXPHandled = le.xpHandled
		cstackBump = le.cstackBump
	}
	rawErrVal := s.rawRuntimeErrorToValue(th, err)
	if s.abortErr != nil {
		return false
	}
	// Locate nearest enclosing protected frame (framePCall, frameXPCall, or PCallCont frameNative).
	frames := th.framesSlice(s.arena)
	catchIdx := -1
	for j := th.nframe - 1; j >= entryDepth; j-- {
		if frames[j].isProtectedFrame() {
			catchIdx = j
			break
		}
	}
	invokeXPMsgh := func(xpIdx int, msgVal Value) (Value, ErrorKind, error) {
		bumped := false
		if cstackBump && s.nesting+int(th.cCallFrames) == maxNesting-1 {
			s.nesting++
			bumped = true
		}
		hv, hk, uerr := s.callXPCallHandler(th, xpIdx, th.framesSlice(s.arena)[xpIdx].errFunc, msgVal)
		if bumped {
			s.nesting--
		}
		return hv, hk, uerr
	}
	if catchIdx < 0 {
		// If this error is escaping a nested Go->Lua callback (e.g. table.sort/string.gsub/msgh/hook)
		// beneath an enclosing xpcall frame, invoke that xpcall's message handler NOW while
		// the full nested call stack (including native frames) is still intact (ldebug.c:luaG_errormsg).
		// Per Lua 5.5 §2.3, ErrMem and ErrErr never invoke message handlers.
		if !alreadyXPHandled && errKind == ErrRun && entryDepth > 0 && th.uncaughtErr(s) == nil {
			if outerCatch := s.outerXPCatchIdx(th, entryDepth); outerCatch >= 0 {
				errVal, hk, uerr := invokeXPMsgh(outerCatch, rawErrVal)
				if uerr != nil {
					s.abortErr = uerr
					return false
				}
				th.setUncaughtErr(s, &LuaError{Val: errVal, Kind: hk, xpHandled: true})
			}
		}
		// Uncaught error: leave frames & TBC open on dead coroutine (for coroutine.close/traceback).
		return false
	}
	isXP := frames[catchIdx].hasErrFunc()
	isNativeProt := frames[catchIdx].kind == frameNative
	var errVal Value
	if isXP && !alreadyXPHandled && errKind == ErrRun {
		var uerr error
		errVal, errKind, uerr = invokeXPMsgh(catchIdx, rawErrVal)
		if uerr != nil {
			s.abortErr = uerr
			return false
		}
	} else {
		errVal = s.normalizeErrVal(rawErrVal)
	}
	// Unwind frames down to catchIdx BEFORE running TBC __close so debug.getinfo(2) sees pcall/xpcall (coroutine.lua:249)!
	th.abortNativeConts(s, catchIdx+1)
	cf := &th.framesSlice(s.arena)[catchIdx]
	closeStackLevel := cf.base
	closeFrameLevel := catchIdx + 1
	if isNativeProt {
		closeStackLevel = int(cf.contResStart)
	} else if cf.kind == frameXPCall {
		closeStackLevel = cf.funcIdx + 4
	} else {
		closeStackLevel = cf.funcIdx + 2
	}
	th.closeUpvals(s, closeStackLevel)
	// If inside a yieldable coroutine and TBC vars remain, close them yieldably via finishClose (locals.lua:1015)!
	if th.nny == 0 && th.hasAnyTBCAtOrAbove(s.arena, closeStackLevel, closeFrameLevel) {
		cf.dirty = true
		cf.closeLevel = int32(closeStackLevel)
		cf.closeEntry = int32(closeFrameLevel)
		cf.closeErr = errVal
		cf.closeHasErr = true
		cf.protErrKind = errKind
		if isNativeProt {
			cf.closeResume = 4 // finish protected frameNative error unwind
		} else {
			cf.closeResume = 2 // finish framePCall/frameXPCall error unwind
		}
		cont, cerr := s.resumeCloseTBC(th, cf, entryDepth)
		if cerr != nil {
			if errors.Is(cerr, errCoroCloseSelf) || isUncatchableErr(cerr) {
				s.abortErr = cerr
				return false
			}
			if s.handleError(th, entryDepth, cerr) {
				return true
			}
			if th.uncaughtErr(s) == nil {
				th.setUncaughtErr(s, cerr)
			}
			return false
		}
		if !cont {
			return true
		}
		cf = &th.framesSlice(s.arena)[catchIdx]
		errVal = cf.closeErr
		errKind = cf.protErrKind
		cf.closeResume = 0
	} else {
		xpIdx := -1
		if isXP {
			xpIdx = catchIdx
		}
		cres := th.closeAllSyncAtFrame(s, closeStackLevel, closeFrameLevel, closeErr{val: errVal, kind: errKind, set: true}, xpIdx)
		if s.abortErr != nil {
			return false
		}
		errVal = cres.val
		errKind = cres.kind
	}
	if isNativeProt {
		cf = &th.framesSlice(s.arena)[catchIdx]
		slot := int(cf.contResStart)
		if serr := s.ensureStackWithRoots(th, slot+2, errVal, nil); serr != nil {
			errVal = errorToLuaValue(s, serr)
			errKind = errKindOf(serr)
		} else {
			th.stackSlice(s.arena)[slot] = errVal
			th.top = slot + 1
		}
		cf = &th.framesSlice(s.arena)[catchIdx]
		cf.protErrKind = errKind
		return true
	}
	if _, ferr := s.finishPCallError(th, catchIdx, errVal, errKind, entryDepth); ferr != nil {
		if errors.Is(ferr, errCoroCloseSelf) || isUncatchableErr(ferr) {
			s.abortErr = ferr
			return false
		}
		if s.handleError(th, entryDepth, ferr) {
			return true
		}
		if th.uncaughtErr(s) == nil {
			th.setUncaughtErr(s, ferr)
		}
		return false
	}
	return true
}

// completeFinishOp finishes an interrupted Lua opcode after its yieldable metamethod frame returned.
// Returns (true, nil) to continue executing cf at cf.pc, or (false, nil) if another frame was pushed.
//
//go:noinline
func (s *State) completeFinishOp(th *Thread, cf *callFrame, entryDepth int) (bool, error) {
	fk := cf.finish
	cf.finish = finishNone
	retSlot := cf.oldTop
	st := th.stackSlice(s.arena)
	var res Value
	if th.top > retSlot {
		res = st[retSlot]
	} else {
		res = NilValue()
	}
	switch fk {
	case finishSetReg:
		st[cf.base+int(cf.finishReg)] = res
		return true, nil
	case finishSetDrop:
		return true, nil
	case finishCondJump:
		cond := !res.isFalsy()
		if cond != cf.finishFlag {
			cf.pc++
		} else {
			cf.pc += 1 + s.boundProtoOf(s.frameClosure(cf)).proto.Code[cf.pc].SJ()
		}
		return true, nil
	case finishCondNot:
		cond := res.isFalsy()
		if cond != cf.finishFlag {
			cf.pc++
		} else {
			cf.pc += 1 + s.boundProtoOf(s.frameClosure(cf)).proto.Code[cf.pc].SJ()
		}
		return true, nil
	case finishConcat:
		// Store metamethod result back at concatIdx and resume remaining right-to-left steps.
		st[cf.concatIdx] = res
		if cf.concatIdx > cf.concatStart {
			pushed, err := s.concatStep(th, cf, int(cf.concatStart), int(cf.concatIdx), entryDepth)
			if err != nil {
				return false, err
			}
			if pushed {
				return false, nil
			}
		}
		return true, nil
	case finishTForCall:
		// Fuse OP_TFORLOOP directly after OP_TFORCALL without vmfetch (lvm.c:1896-1898, RC7).
		p := s.boundProtoOf(s.frameClosure(cf)).proto
		loopW := p.Code[cf.pc]
		cf.pc++
		if !st[cf.base+int(cf.finishReg)+3].IsNil() {
			cf.pc -= loopW.Bx()
		}
		return true, nil
	case finishClose:
		return s.resumeCloseTBC(th, cf, entryDepth)
	case finishTailReturn:
		nres := max(0, th.top-retSlot)
		if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
			cf.dirty = true
			cf.ftransfer = uint16(retSlot - cf.base + 1)
			cf.ntransfer = uint16(nres)
			if herr := s.fireHook(th, HookReturn, -1); herr != nil {
				return false, herr
			}
			cf = &th.framesSlice(s.arena)[th.nframe-1]
		}
		var out []Value
		if nres > 0 {
			out = make([]Value, nres)
			copy(out, th.stackSlice(s.arena)[retSlot:retSlot+nres])
		}
		funcIdx := cf.funcIdx
		want := cf.nresults
		if err := th.placeResults(s, funcIdx, out, want); err != nil {
			return false, err
		}
		th.popTopFrame(s)
		s.syncCallerOldPC(th)
		if want >= 0 && th.nframe > 0 {
			s.restoreCallerTop(th, th.framesSlice(s.arena))
		}
		if s.gcNeedsCheck() {
			s.gcCheckStep(th.top)
			if s.abortErr != nil {
				return false, s.abortErr
			}
		}
		return false, nil
	}
	return true, nil
}

// pushMetamethodFrame pushes a yieldable metamethod call onto th.frames (ZERO Go recursion!).
// Supports Lua closures, yieldable intrinsics, general native functions (including coroutine.yield),
// and callable tables (__call chains), charging +1 C-stack nesting budget (LUAI_MAXCCALLS, RC9).
func (s *State) pushMetamethodFrame(th *Thread, ev *frameEnv, tm Value, args []Value, fk finishKind, reg uint8, flag bool) (bool, error) {
	if cerr := s.checkNesting(s.nesting + int(th.cCallFrames) + 1); cerr != nil {
		return false, cerr
	}
	var extraDepth uint8
	if !tm.isClosure() && !tm.isNative() {
		cur := tm
		curArgs := args
		for depth := 1; depth <= 16; depth++ {
			callTM := s.getTMByObj(cur, TMCall)
			if callTM.IsNil() {
				if depth == 1 {
					// Decorate non-callable metamethod error with "(metamethod '<name>')" per Lua 5.5 (errors.lua:175-182).
					cf := &th.framesSlice(s.arena)[ev.ci]
					p := s.boundProtoOf(s.frameClosure(cf)).proto
					ipc := cf.pc - 1
					if ipc >= 0 && ipc < len(p.Code) {
						w := p.Code[ipc]
						mm := ""
						switch w.Op() {
						case bytecode.OP_MMBIN, bytecode.OP_MMBINI, bytecode.OP_MMBINK:
							t := TM(w.C())
							if t < tmCount {
								mm = strings.TrimPrefix(tmNames[t], "__")
							}
						case bytecode.OP_LT, bytecode.OP_LTI, bytecode.OP_GTI:
							mm = "lt"
						case bytecode.OP_LE, bytecode.OP_LEI, bytecode.OP_GEI:
							if fk == finishCondNot {
								mm = "lt"
							} else {
								mm = "le"
							}
						case bytecode.OP_EQ:
							mm = "eq"
						case bytecode.OP_LEN:
							mm = "len"
						case bytecode.OP_UNM:
							mm = "unm"
						case bytecode.OP_BNOT:
							mm = "bnot"
						case bytecode.OP_CONCAT:
							mm = "concat"
						}
						if mm != "" {
							return false, s.runErrorf("attempt to call a %s value (metamethod '%s')", s.vmObjTypeName(cur), mm)
						}
					}
				}
				return false, s.runErrorf("attempt to call a %s value", s.vmObjTypeName(cur))
			}
			if depth > 15 {
				return false, s.runError("'__call' chain too long")
			}
			nextArgs := make([]Value, 1+len(curArgs))
			nextArgs[0] = cur
			copy(nextArgs[1:], curArgs)
			curArgs = nextArgs
			cur = callTM
			extraDepth = uint8(depth)
			if cur.isClosure() || cur.isNative() {
				break
			}
		}
		tm = cur
		args = curArgs
	}
	cf := &th.framesSlice(s.arena)[ev.ci]
	slot := cf.base + int(s.boundProtoOf(s.frameClosure(cf)).proto.MaxStackSize)
	if th.top > slot {
		slot = th.top
	}
	if err := s.ensureStackWithRoots(th, slot+1+len(args)+8, tm, args); err != nil {
		return false, err
	}
	st := th.stackSlice(s.arena)
	st[slot] = tm
	copy(st[slot+1:slot+1+len(args)], args)
	th.top = slot + 1 + len(args)
	if tm.isClosure() {
		cf = &th.framesSlice(s.arena)[ev.ci]
		cf.dirty = true
		cf.oldTop = slot
		cf.finish = fk
		cf.finishReg = reg
		cf.finishFlag = flag
		cl := s.asClosure(tm)
		if err := th.pushLuaFrame(s, cl, slot, len(args), 1); err != nil {
			fillNil(th.stackSlice(s.arena)[slot : slot+1+len(args)])
			th.top = slot
			th.framesSlice(s.arena)[ev.ci].finish = finishNone
			return false, err
		}
		th.framesSlice(s.arena)[th.nframe-1].extraArgs = extraDepth
		th.setFrameCCallCost(s.arena, th.nframe-1)
		if herr := s.fireLuaCallHook(th, cl, len(args)); herr != nil {
			return false, herr
		}
		return true, nil
	}
	// Yieldable intrinsic metamethod (e.g. __index = pcall / xpcall / pairs).
	if handled, pushed, ierr := s.tryDispatchYieldableIntrinsic(th, ev.ci, slot, len(args), 1, extraDepth, ev.entryDepth); handled {
		if ierr != nil {
			if IsYieldError(ierr) {
				cf = &th.framesSlice(s.arena)[ev.ci]
				cf.dirty = true
				cf.oldTop = slot
				cf.finish = fk
				cf.finishReg = reg
				cf.finishFlag = flag
				return false, errYieldSentinel
			}
			return false, ierr
		}
		if pushed {
			cf = &th.framesSlice(s.arena)[ev.ci]
			cf.dirty = true
			cf.oldTop = slot
			cf.finish = fk
			cf.finishReg = reg
			cf.finishFlag = flag
			return true, nil
		}
		v := NilValue()
		if th.top > slot {
			v = th.stackSlice(s.arena)[slot]
		}
		th.top = slot
		cf = &th.framesSlice(s.arena)[ev.ci]
		switch fk {
		case finishSetReg:
			th.stackSlice(s.arena)[ev.base+int(reg)] = v
		case finishCondJump:
			if (!v.isFalsy()) != flag {
				cf.pc++
			} else {
				cf.pc += 1 + s.boundProtoOf(s.frameClosure(cf)).proto.Code[cf.pc].SJ()
			}
		case finishCondNot:
			if v.isFalsy() != flag {
				cf.pc++
			} else {
				cf.pc += 1 + s.boundProtoOf(s.frameClosure(cf)).proto.Code[cf.pc].SJ()
			}
		}
		return false, nil
	}
	// General yieldable native metamethod invocation (real frameNative stays on th.frames on yield/coro-error!).
	res, callSt, err := s.callNativeHooked(th, tm, nativeCallOpts{
		funcIdx:     slot,
		nargs:       len(args),
		extraDepth:  extraDepth,
		nresults:    1,
		entryDepth:  ev.entryDepth,
		chargeCCall: true,
	})
	cf = &th.framesSlice(s.arena)[ev.ci]
	if IsYieldError(err) {
		cf.dirty = true
		cf.oldTop = slot
		cf.finish = fk
		cf.finishReg = reg
		cf.finishFlag = flag
		return false, errYieldSentinel
	}
	if err != nil {
		return false, err
	}
	if callSt == nativeCallPushed {
		cf.dirty = true
		cf.oldTop = slot
		cf.finish = fk
		cf.finishReg = reg
		cf.finishFlag = flag
		return true, nil
	}
	v := NilValue()
	if callSt == nativeCallPlaced {
		v = th.stackSlice(s.arena)[slot]
	} else if len(res) > 0 {
		v = res[0]
	}
	th.top = slot
	switch fk {
	case finishSetReg:
		th.stackSlice(s.arena)[ev.base+int(reg)] = v
	case finishCondJump:
		if (!v.isFalsy()) != flag {
			cf.pc++
		} else {
			cf.pc += 1 + s.boundProtoOf(s.frameClosure(cf)).proto.Code[cf.pc].SJ()
		}
	case finishCondNot:
		if v.isFalsy() != flag {
			cf.pc++
		} else {
			cf.pc += 1 + s.boundProtoOf(s.frameClosure(cf)).proto.Code[cf.pc].SJ()
		}
	}
	if s.gcNeedsCheck() {
		s.gcCheckStep(th.top)
		if s.abortErr != nil {
			return false, s.abortErr
		}
	}
	return false, nil
}

//go:noinline
func (s *State) getTabUpSlow(th *Thread, ev *frameEnv, ipc int, w bytecode.Instruction, regs *[256]Value) (bool, error) {
	a := uint8(w >> bytecode.PosA)
	b := uint8(w >> bytecode.PosB)
	c := uint8(w >> bytecode.PosC)
	uv := s.closureUpval(ev.cl, int(b))
	tv := uv.Get(s)
	key := s.asString(ev.consts[c])
	if tv.IsTable() {
		t := s.asTable(tv)
		if err := s.ensureLookupStrKeyHash(t, key); err != nil {
			return s.catchSlow(th, ev, false, err)
		}
		if OptimizeEnabled {
			ic := icAt(ev.bp.ic, ev.bp.icSlots[ipc])
			if sh := t.shapePtr(s.arena); sh != nil && key.IsShort() {
				if slot := sh.lookupKey(s, key); slot >= 0 {
					v := t.slotAt(s.arena, int(slot))
					if !v.IsNil() || !t.hasMeta() {
						ic.setOwnSlotFor(sh, slot, !t.hasMeta(), false, 0)
						regs[a] = v
						return false, nil
					}
				}
			} else if t.shapePtr(s.arena) == nil {
				if slot, ok := t.hashFindStrSlot(s, key); ok {
					v := s.tableHashValAt(t, slot)
					if !v.IsNil() || !t.hasMeta() {
						ic.setEnvSlotFor(s, t, int32(slot), !t.hasMeta())
						regs[a] = v
						return false, nil
					}
				}
			}
		}
		v := t.RawGetStr(s, key)
		if !v.IsNil() || !t.hasMeta() {
			regs[a] = v
			return false, nil
		}
	}
	pushed, err := s.finishGetYieldable(th, ev, tv, ev.consts[c], a)
	return s.catchSlow(th, ev, pushed, err)
}

// resolvePoisonedProxyShape migrates t away from a canonical __index-proxy Shape
// if its target prototype was proxy-poisoned by an in-place mutation to any proxy metatable.
// Returns (activeShape, canCacheIC).
func (s *State) resolvePoisonedProxyShape(t *Table, sh *Shape) (*Shape, bool) {
	if !sh.isMetaProxyPoisoned() {
		return sh, true
	}
	if newRef, ok := s.shapes.WithMeta(s, t.shapeRef, t.metaRef, false, TableValue(t), tableRefValue(t.metaRef)); ok {
		t.shapeRef = newRef
		if t.hdr.IsBlack() {
			s.collector.BarrierBack(t.self)
		}
		return arena.AsSmall[Shape](s.arena, newRef), true
	}
	// Optional IC migration failed under memLimit; clear pending memExceeded and skip IC write.
	s.memExceeded = false
	return sh, false
}

//go:noinline
func (s *State) getFieldSlow(th *Thread, ev *frameEnv, ipc int, w bytecode.Instruction, regs *[256]Value) (bool, error) {
	a := uint8(w >> bytecode.PosA)
	b := uint8(w >> bytecode.PosB)
	c := uint8(w >> bytecode.PosC)
	rb := regs[b]
	key := s.asString(ev.consts[c])
	if rb.IsTable() {
		t := s.asTable(rb)
		if sh := t.shapePtr(s.arena); OptimizeEnabled && sh != nil && key.IsShort() {
			var canCacheIC bool
			sh, canCacheIC = s.resolvePoisonedProxyShape(t, sh)
			ic := icAt(ev.bp.ic, ev.bp.icSlots[ipc])
			if canCacheIC && ic.polyLookupFor(s, sh) {
				if v, ok := ic.tryPolyGetField(s, t); ok {
					regs[a] = v
					return false, nil
				}
			}
			if canCacheIC && ic.differsFromShape(sh) {
				ic.polySavePrimaryFor(s)
			}
			if slot := sh.lookupKey(s, key); slot >= 0 {
				v := t.slotAt(s.arena, int(slot))
				if !v.IsNil() || !t.hasMeta() {
					if canCacheIC {
						ic.setOwnSlotFor(sh, slot, !t.hasMeta(), false, 0)
					}
					regs[a] = v
					return false, nil
				}
				// Slot is nil and t.meta != nil: try table-only __index chain; if function, use yieldable call!
				if pv, fnTM, fnObj, cacheable, err := s.walkIndexChainOrFn(t, key); err != nil {
					return s.catchSlow(th, ev, false, err)
				} else if !fnTM.IsNil() {
					p, e := s.pushMetamethodFrame(th, ev, fnTM, []Value{fnObj, StringValue(key)}, finishSetReg, a, false)
					return s.catchSlow(th, ev, p, e)
				} else {
					if canCacheIC && cacheable && pv.IsNil() {
						ic.setOwnSlotFor(sh, slot, false, true, s.protoEpoch)
					}
					regs[a] = pv
					return false, nil
				}
			} else if !t.hasMeta() {
				if canCacheIC {
					ic.setProtoValFor(sh, NilValue(), 0, true)
				}
				regs[a] = NilValue()
				return false, nil
			} else {
				if v, fnTM, fnObj, cacheable, err := s.walkIndexChainOrFn(t, key); err != nil {
					return s.catchSlow(th, ev, false, err)
				} else if !fnTM.IsNil() {
					p, e := s.pushMetamethodFrame(th, ev, fnTM, []Value{fnObj, StringValue(key)}, finishSetReg, a, false)
					return s.catchSlow(th, ev, p, e)
				} else {
					if canCacheIC && cacheable {
						ic.setProtoValFor(sh, v, s.protoEpoch, false)
					}
					regs[a] = v
					return false, nil
				}
			}
		}
		if err := s.ensureLookupStrKeyHash(t, key); err != nil {
			return s.catchSlow(th, ev, false, err)
		}
		v := t.RawGetStr(s, key)
		if !v.IsNil() || !t.hasMeta() {
			regs[a] = v
			return false, nil
		}
	}
	pushed, err := s.finishGetYieldable(th, ev, rb, ev.consts[c], a)
	return s.catchSlow(th, ev, pushed, err)
}

//go:noinline
func (s *State) selfSlow(th *Thread, ev *frameEnv, ipc int, w bytecode.Instruction, regs *[256]Value) (bool, error) {
	return s.getFieldSlow(th, ev, ipc, w, regs)
}

const maxTagLoop = 2000 // MAXTAGLOOP (lvm.c:50)

func (s *State) walkIndexChainOrFn(orig *Table, key *LuaString) (val Value, fnTM Value, fnObj Value, cacheable bool, err error) {
	cur := TableValue(orig)
	for range maxTagLoop {
		var tm Value
		if cur.IsTable() {
			t := s.asTable(cur)
			if !t.hasMeta() {
				return NilValue(), NilValue(), NilValue(), true, nil
			}
			mt := t.Metatable(s)
			mt.markProto(s)
			tm = s.getTM(mt, TMIndex)
			if tm.IsNil() {
				return NilValue(), NilValue(), NilValue(), true, nil
			}
		} else {
			if mt := s.getMetatableOf(cur); mt != nil {
				mt.markProto(s)
			}
			tm = s.getTMByObj(cur, TMIndex)
			if tm.IsNil() {
				return NilValue(), NilValue(), NilValue(), false, s.runErrorf("attempt to index a %s value", s.vmObjTypeName(cur))
			}
		}
		if tm.IsFunction() {
			return NilValue(), tm, cur, false, nil
		}
		cur = tm
		if cur.IsTable() {
			t := s.asTable(cur)
			t.markProto(s)
			if herr := s.ensureLookupStrKeyHash(t, key); herr != nil {
				return NilValue(), NilValue(), NilValue(), false, herr
			}
			if v := t.RawGetStr(s, key); !v.IsNil() {
				return v, NilValue(), NilValue(), true, nil
			}
		}
	}
	return NilValue(), NilValue(), NilValue(), false, s.runError("'__index' chain too long; possible loop")
}

//go:noinline
func (s *State) setFieldSlow(th *Thread, ev *frameEnv, ipc int, w bytecode.Instruction, regs *[256]Value) (bool, error) {
	a := uint8(w >> bytecode.PosA)
	b := uint8(w >> bytecode.PosB)
	c := uint8(w >> bytecode.PosC)
	ra := regs[a]
	var val Value
	if w.K() {
		val = ev.consts[c]
	} else {
		val = regs[c]
	}
	key := s.asString(ev.consts[b])
	if ra.IsTable() {
		t := s.asTable(ra)
		if sh := t.shapePtr(s.arena); OptimizeEnabled && sh != nil && key.IsShort() {
			var canCacheIC bool
			sh, canCacheIC = s.resolvePoisonedProxyShape(t, sh)
			ic := icAt(ev.bp.ic, ev.bp.icSlots[ipc])
			if canCacheIC && !t.isProto() && ic.polyLookupFor(s, sh) {
				if ic.tryPolySetField(s, t, val) {
					return false, nil
				}
			}
			if canCacheIC && !t.isProto() && ic.differsFromShape(sh) {
				ic.polySavePrimaryFor(s)
			}
			if slot := sh.lookupKey(s, key); slot >= 0 {
				noNewIdx := !t.hasMeta() || s.getTM(t.Metatable(s), TMNewIndex).IsNil()
				sp := t.slotPtr(s.arena, int(slot))
				if !sp.IsNil() || noNewIdx {
					s.noteShapeMetaKeyWrite(t, key)
					if t.isProto() {
						s.onProtoMutate(t)
					}
					*sp = val
					s.barrierTableVal(t, val)
					if t.tmFlags != 0 {
						t.tmFlags = 0
					}
					if t.isProto() {
						if key == s.intern.tm(TMIndex) || key == s.intern.tm(TMNewIndex) {
							if val.IsTable() {
								s.asTable(val).markProto(s)
							}
						}
					} else if canCacheIC {
						ic.setOwnSlotFor(sh, slot, !t.hasMeta(), noNewIdx && t.hasMeta(), s.protoEpoch)
					}
					return false, nil
				}
			} else if !t.hasMeta() || s.getTM(t.Metatable(s), TMNewIndex).IsNil() {
				if val.IsNil() {
					return false, nil
				}
				s.noteShapeMetaKeyWrite(t, key)
				oldSh := sh
				next, serr := s.transitionShapeFor(oldSh, key, TableValue(t), val)
				if serr != nil {
					return s.catchSlow(th, ev, false, serr)
				}
				if next != nil {
					if err := s.checkShapeSlotMem(t, next, key, val); err != nil {
						return s.catchSlow(th, ev, false, err)
					}
					if t.isProto() {
						s.onProtoMutate(t)
					}
					if !t.appendSlotFor(s, val) {
						return s.catchSlow(th, ev, false, s.ConsumeMemErr())
					}
					t.setShape(s, next)
					s.barrierBackTable(t)
					if t.tmFlags != 0 {
						t.tmFlags = 0
					}
					if t.isProto() {
						if key == s.intern.tm(TMIndex) || key == s.intern.tm(TMNewIndex) {
							if val.IsTable() {
								s.asTable(val).markProto(s)
							}
						}
					} else if canCacheIC {
						ic.setAddSlotFor(oldSh, next, int32(next.slot), s.protoEpoch, !oldSh.hasMeta())
					}
					return false, nil
				}
				if err := s.demoteTableToDict(t, StringValue(key), val); err != nil {
					return s.catchSlow(th, ev, false, err)
				}
				t.RawSetStr(s, key, val)
				if err := s.ConsumeMemErr(); err != nil {
					return s.catchSlow(th, ev, false, err)
				}
				return false, nil
			}
		} else {
			if err := s.ensureLookupStrKeyHash(t, key); err != nil {
				return s.catchSlow(th, ev, false, err)
			}
			if !t.RawGetStr(s, key).IsNil() || !t.hasMeta() || s.getTM(t.Metatable(s), TMNewIndex).IsNil() {
				t.RawSetStr(s, key, val)
				if err := s.ConsumeMemErr(); err != nil {
					return s.catchSlow(th, ev, false, err)
				}
				return false, nil
			}
		}
	}
	pushed, err := s.finishSetYieldable(th, ev, ra, ev.consts[b], val)
	return s.catchSlow(th, ev, pushed, err)
}

//go:noinline
func (s *State) getISlow(th *Thread, ev *frameEnv, w bytecode.Instruction, regs *[256]Value) (bool, error) {
	a := uint8(w >> bytecode.PosA)
	rb := regs[uint8(w>>bytecode.PosB)]
	c := int64(uint8(w >> bytecode.PosC))
	if rb.IsTable() {
		t := s.asTable(rb)
		v := t.RawGetInt(s, c)
		if !v.IsNil() || !t.hasMeta() {
			regs[a] = v
			return false, nil
		}
	}
	pushed, err := s.finishGetYieldable(th, ev, rb, IntValue(c), a)
	return s.catchSlow(th, ev, pushed, err)
}

//go:noinline
func (s *State) getTableSlow(th *Thread, ev *frameEnv, w bytecode.Instruction, regs *[256]Value) (bool, error) {
	a := uint8(w >> bytecode.PosA)
	rb := regs[uint8(w>>bytecode.PosB)]
	rc := regs[uint8(w>>bytecode.PosC)]
	if rb.IsTable() {
		t := s.asTable(rb)
		if err := s.ensureLookupKeyHash(t, rc); err != nil {
			return s.catchSlow(th, ev, false, err)
		}
		v := t.RawGet(s, rc)
		if !v.IsNil() || !t.hasMeta() {
			regs[a] = v
			return false, nil
		}
	}
	pushed, err := s.finishGetYieldable(th, ev, rb, rc, a)
	return s.catchSlow(th, ev, pushed, err)
}

//go:noinline
func (s *State) setISlow(th *Thread, ev *frameEnv, w bytecode.Instruction, regs *[256]Value) (bool, error) {
	a := uint8(w >> bytecode.PosA)
	b := int64(uint8(w >> bytecode.PosB))
	c := uint8(w >> bytecode.PosC)
	var val Value
	if w.K() {
		val = ev.consts[c]
	} else {
		val = regs[c]
	}
	ra := regs[a]
	if ra.IsTable() {
		t := s.asTable(ra)
		if !t.RawGetInt(s, b).IsNil() || !t.hasMeta() || s.getTM(t.Metatable(s), TMNewIndex).IsNil() {
			t.RawSetInt(s, b, val)
			if err := s.ConsumeMemErr(); err != nil {
				return s.catchSlow(th, ev, false, err)
			}
			return false, nil
		}
	}
	pushed, err := s.finishSetYieldable(th, ev, ra, IntValue(b), val)
	return s.catchSlow(th, ev, pushed, err)
}

//go:noinline
func (s *State) setTableSlow(th *Thread, ev *frameEnv, w bytecode.Instruction, regs *[256]Value) (bool, error) {
	a := uint8(w >> bytecode.PosA)
	rb := regs[uint8(w>>bytecode.PosB)]
	c := uint8(w >> bytecode.PosC)
	var val Value
	if w.K() {
		val = ev.consts[c]
	} else {
		val = regs[c]
	}
	ra := regs[a]
	if ra.IsTable() {
		t := s.asTable(ra)
		if err := s.ensureLookupKeyHash(t, rb); err != nil {
			return s.catchSlow(th, ev, false, err)
		}
		if !t.RawGet(s, rb).IsNil() || !t.hasMeta() || s.getTM(t.Metatable(s), TMNewIndex).IsNil() {
			return s.catchSlow(th, ev, false, t.RawSet(s, rb, val))
		}
	}
	pushed, err := s.finishSetYieldable(th, ev, ra, rb, val)
	return s.catchSlow(th, ev, pushed, err)
}

func (s *State) indexVarInfo(th *Thread, ev *frameEnv) string {
	cf := &th.framesSlice(s.arena)[ev.ci]
	p := ev.bp.proto
	ipc := cf.pc - 1
	if p == nil || ipc < 0 || ipc >= len(p.Code) {
		return ""
	}
	w := p.Code[ipc]
	switch w.Op() {
	case bytecode.OP_GETFIELD, bytecode.OP_GETTABLE, bytecode.OP_GETI, bytecode.OP_SELF:
		return varInfo(p, ipc, int(w.B()))
	case bytecode.OP_SETFIELD, bytecode.OP_SETTABLE, bytecode.OP_SETI:
		return varInfo(p, ipc, int(w.A()))
	case bytecode.OP_GETTABUP:
		uv := int(w.B())
		if uv < len(p.Upvalues) {
			return fmt.Sprintf(" (upvalue '%s')", upvalDiagName(p.Upvalues[uv]))
		}
	case bytecode.OP_SETTABUP:
		uv := int(w.A())
		if uv < len(p.Upvalues) {
			return fmt.Sprintf(" (upvalue '%s')", upvalDiagName(p.Upvalues[uv]))
		}
	}
	return ""
}

func (s *State) finishGetYieldable(th *Thread, ev *frameEnv, obj, key Value, dstReg uint8) (bool, error) {
	cur := obj
	for loop := range maxTagLoop {
		var tm Value
		if cur.IsTable() {
			t := s.asTable(cur)
			tm = s.getTM(t.Metatable(s), TMIndex)
			if tm.IsNil() {
				th.stackSlice(s.arena)[ev.base+int(dstReg)] = NilValue()
				return false, nil
			}
		} else {
			tm = s.getTMByObj(cur, TMIndex)
			if tm.IsNil() {
				info := ""
				if loop == 0 {
					info = s.indexVarInfo(th, ev)
				}
				return false, s.runErrorf("attempt to index a %s value%s", s.vmObjTypeName(cur), info)
			}
		}
		if tm.IsFunction() {
			return s.pushMetamethodFrame(th, ev, tm, []Value{cur, key}, finishSetReg, dstReg, false)
		}
		cur = tm
		if cur.IsTable() {
			t := s.asTable(cur)
			if err := s.ensureLookupKeyHash(t, key); err != nil {
				return false, err
			}
			if v := t.RawGet(s, key); !v.IsNil() {
				th.stackSlice(s.arena)[ev.base+int(dstReg)] = v
				return false, nil
			}
		}
	}
	return false, s.runError("'__index' chain too long; possible loop")
}

func (s *State) finishSetYieldable(th *Thread, ev *frameEnv, obj, key, val Value) (bool, error) {
	cur := obj
	for loop := range maxTagLoop {
		var tm Value
		if cur.IsTable() {
			t := s.asTable(cur)
			tm = s.getTM(t.Metatable(s), TMNewIndex)
			if tm.IsNil() {
				return false, t.RawSet(s, key, val)
			}
		} else {
			tm = s.getTMByObj(cur, TMNewIndex)
			if tm.IsNil() {
				info := ""
				if loop == 0 {
					info = s.indexVarInfo(th, ev)
				}
				return false, s.runErrorf("attempt to index a %s value%s", s.vmObjTypeName(cur), info)
			}
		}
		if tm.IsFunction() {
			return s.pushMetamethodFrame(th, ev, tm, []Value{cur, key, val}, finishSetDrop, 0, false)
		}
		cur = tm
		if cur.IsTable() {
			t := s.asTable(cur)
			if err := s.ensureLookupKeyHash(t, key); err != nil {
				return false, err
			}
			if !t.RawGet(s, key).IsNil() {
				return false, t.RawSet(s, key, val)
			}
		}
	}
	return false, s.runError("'__newindex' chain too long; possible loop")
}

func (s *State) finishGet(obj, key Value) (Value, error) {
	cur := obj
	for range maxTagLoop {
		var tm Value
		if cur.IsTable() {
			t := s.asTable(cur)
			tm = s.getTM(t.Metatable(s), TMIndex)
			if tm.IsNil() {
				return NilValue(), nil
			}
		} else {
			tm = s.getTMByObj(cur, TMIndex)
			if tm.IsNil() {
				return NilValue(), s.runErrorf("attempt to index a %s value", s.vmObjTypeName(cur))
			}
		}
		if tm.IsFunction() {
			res, err := s.Call(tm, cur, key)
			if err != nil {
				return NilValue(), err
			}
			if len(res) == 0 {
				return NilValue(), nil
			}
			return res[0], nil
		}
		cur = tm
		if cur.IsTable() {
			t := s.asTable(cur)
			if err := s.ensureLookupKeyHash(t, key); err != nil {
				return NilValue(), err
			}
			if v := t.RawGet(s, key); !v.IsNil() {
				return v, nil
			}
		}
	}
	return NilValue(), s.runError("'__index' chain too long; possible loop")
}

// callError formats a non-callable value error matching PUC-Rio ldebug.c:767-773 (luaG_callerror):
// checks funcNameFromCode BEFORE varInfo so generic-for iterators report "(for iterator 'for iterator')".
func (s *State) callError(p *bytecode.Proto, ipc int, fn Value, reg int) error {
	var info string
	if p != nil && ipc >= 0 && ipc < len(p.Code) {
		if name, kind := funcNameFromCode(p, ipc); kind != "" {
			info = fmt.Sprintf(" (%s '%s')", kind, name)
		} else {
			info = varInfo(p, ipc, reg)
		}
	}
	return s.runErrorf("attempt to call a %s value%s", s.vmObjTypeName(fn), info)
}

type protectedCall struct {
	xp           bool
	topProtected bool
}

// tryDispatchYieldableIntrinsic handles flat yieldable intrinsics (pcall, xpcall, dofile, pairs with __pairs)
// uniformly across OP_CALL, OP_TAILCALL, OP_TFORCALL, CallCont/PCallCont, pushMetamethodFrame, resumeCloseTBC,
// and coroutine startup.
func (s *State) tryDispatchYieldableIntrinsic(th *Thread, callerCI, funcIdx, nargs, nresults int, extraDepth uint8, entryDepth int) (handled, pushed bool, err error) {
	st := th.stackSlice(s.arena)
	fn := st[funcIdx]
	if !fn.isNative() {
		return false, false, nil
	}
	nf := s.asNative(fn)
	switch nf.Intrinsic {
	case intrPCall:
		if nargs < 1 {
			return false, false, nil
		}
		p, e := s.pushProtectedCall(th, funcIdx, nargs, nresults, entryDepth, protectedCall{})
		return true, p, e
	case intrXPCall:
		if nargs < 2 || !st[funcIdx+2].IsFunction() {
			return false, false, nil
		}
		p, e := s.pushProtectedCall(th, funcIdx, nargs, nresults, entryDepth, protectedCall{xp: true})
		return true, p, e
	case intrDoFile:
		if extraDepth > 0 || (nargs > 0 && !st[funcIdx+1].IsNil() && !st[funcIdx+1].IsString() && !st[funcIdx+1].IsNumber()) {
			return false, false, nil
		}
		th.top = funcIdx + 1 + nargs
		loaded, lerr := nativeLoadFile(s, dofileArgs(st[funcIdx+1:funcIdx+1+nargs]))
		if lerr != nil {
			return true, false, lerr
		}
		if len(loaded) == 0 || loaded[0].IsNil() {
			if len(loaded) > 1 {
				return true, false, &LuaError{Val: loaded[1], Kind: ErrRun}
			}
			return true, false, s.auxError("dofile failed")
		}
		th.stackSlice(s.arena)[funcIdx] = loaded[0]
		cl := s.asClosure(loaded[0])
		if err := th.pushLuaFrame(s, cl, funcIdx, 0, nresults); err != nil {
			return true, false, err
		}
		if herr := s.fireLuaCallHook(th, cl, 0); herr != nil {
			return true, false, herr
		}
		return true, true, nil
	case intrPairs:
		if nargs < 1 || s.getTMByObj(st[funcIdx+1], TMPairs).IsNil() {
			return false, false, nil
		}
		return s.pushPairsCall(th, fn, funcIdx, nargs, nresults, extraDepth, entryDepth)
	}
	return false, false, nil
}

// pushPairsCall pushes a real frameNative for pairs() (with contFlagPairs | contFlagCCallCost)
// and dispatches its __pairs metamethod yieldably, matching lbaselib.c:luaB_pairs + pairscont.
func (s *State) pushPairsCall(th *Thread, pairsFn Value, funcIdx, nargs, nresults int, extraDepth uint8, entryDepth int) (handled, pushed bool, err error) {
	frameLimit := maxFrames
	if th.inErrHandler {
		frameLimit = maxFrames + 128
	}
	if err := th.ensureFrameCap(s, th.nframe+2, frameLimit); err != nil {
		return true, false, err
	}
	calleeSlot := funcIdx + 1 + nargs
	th.top = calleeSlot
	pairsCI := th.nframe
	th.framesSlice(s.arena)[pairsCI] = callFrame{
		kind:         frameNative,
		base:         funcIdx + 1,
		funcIdx:      funcIdx,
		nresults:     nresults,
		nativeFn:     pairsFn,
		extraArgs:    extraDepth,
		contFlags:    contFlagPairs | contFlagCCallCost,
		contResStart: int32(calleeSlot),
		dirty:        true,
	}
	th.nframe++
	th.cCallFrames++
	th.noteFrame(th.nframe)
	if th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook {
		pf := &th.framesSlice(s.arena)[pairsCI]
		pf.ftransfer = 1
		pf.ntransfer = uint16(nargs)
		if herr := s.fireHook(th, HookCall, -1); herr != nil {
			return true, false, herr
		}
	}
	if cerr := s.checkNesting(s.nesting + int(th.cCallFrames)); cerr != nil {
		return true, false, cerr
	}
	obj := th.stackSlice(s.arena)[funcIdx+1]
	tm := s.getTMByObj(obj, TMPairs)
	if tm.IsNil() {
		// Hook mutated arg 1 to a value without __pairs: fall back to standard pairs(obj).
		out := []Value{staticNativeValue(stdBuiltinNext.staticIdx), obj, NilValue(), NilValue()}
		th.popTopFrame(s)
		s.syncCallerOldPC(th)
		if perr := th.placeResults(s, funcIdx, out, nresults); perr != nil {
			return true, false, perr
		}
		if nresults >= 0 && th.nframe > 0 {
			s.restoreCallerTop(th, th.framesSlice(s.arena))
		}
		return true, false, nil
	}
	resolvedFn, cargs, tmExtra, rerr := s.resolveCallable(tm, []Value{obj})
	if rerr != nil {
		return true, false, rerr
	}
	if err := s.ensureStackWithRoots(th, calleeSlot+1+len(cargs)+8, resolvedFn, cargs); err != nil {
		return true, false, err
	}
	st := th.stackSlice(s.arena)
	st[calleeSlot] = resolvedFn
	copy(st[calleeSlot+1:calleeSlot+1+len(cargs)], cargs)
	th.top = calleeSlot + 1 + len(cargs)
	if resolvedFn.isClosure() {
		cl := s.asClosure(resolvedFn)
		if err := th.pushLuaFrame(s, cl, calleeSlot, len(cargs), 4); err != nil {
			return true, false, err
		}
		th.framesSlice(s.arena)[th.nframe-1].extraArgs = tmExtra
		if herr := s.fireLuaCallHook(th, cl, len(cargs)); herr != nil {
			return true, false, herr
		}
		return true, true, nil
	}
	if h, p, ierr := s.tryDispatchYieldableIntrinsic(th, pairsCI, calleeSlot, len(cargs), 4, tmExtra, entryDepth); h {
		if ierr != nil {
			return true, false, ierr
		}
		if p {
			return true, true, nil
		}
		_, ferr := s.finishNativeContReturn(th, entryDepth)
		return true, false, ferr
	}
	res, callSt, nerr := s.callNativeHooked(th, resolvedFn, nativeCallOpts{
		funcIdx:    calleeSlot,
		nargs:      len(cargs),
		extraDepth: tmExtra,
		nresults:   4,
		entryDepth: entryDepth,
	})
	if nerr != nil {
		return true, false, nerr
	}
	if callSt == nativeCallPushed {
		return true, true, nil
	}
	if callSt == nativeCallSync {
		if perr := th.placeResults(s, calleeSlot, res, 4); perr != nil {
			return true, false, perr
		}
	}
	_, ferr := s.finishNativeContReturn(th, entryDepth)
	return true, false, ferr
}

//go:noinline
func (s *State) callSlow(th *Thread, ev *frameEnv, w bytecode.Instruction, a, nargs, nresults int) (bool, error) {
	th.highStack = th.stackSize()
	th.highFrames = th.framesLen()
	funcIdx := ev.base + a
	fn := th.stackSlice(s.arena)[funcIdx]

	if fn.isClosure() {
		cl := s.asClosure(fn)
		if err := th.pushLuaFrame(s, cl, funcIdx, nargs, nresults); err != nil {
			return s.catchSlow(th, ev, false, err)
		}
		if herr := s.fireLuaCallHook(th, cl, nargs); herr != nil {
			return s.catchSlow(th, ev, false, herr)
		}
		return true, nil
	}
	if fn.isNative() {
		if handled, pushed, ierr := s.tryDispatchYieldableIntrinsic(th, ev.ci, funcIdx, nargs, nresults, 0, ev.entryDepth); handled {
			if IsYieldError(ierr) {
				return false, errYieldSentinel
			}
			if ierr != nil {
				return s.catchSlow(th, ev, false, ierr)
			}
			if !pushed && nresults >= 0 && th.nframe > 0 {
				s.restoreCallerTop(th, th.framesSlice(s.arena))
			}
			return pushed, nil
		}
		nf := s.asNative(fn)
		th.top = funcIdx + 1 + nargs
		hookedNative := th.hookMask != 0 && th.hookMask&(HookMaskCall|HookMaskRet) != 0 && !th.inHook && !th.suppressHook
		pushedFrame := hookedNative || nf.FastFn == nil || (fn.isDynNative() && s.asArenaNative(fn).numUpvals > 0)
		if pushedFrame {
			if err := th.ensureFrameCap(s, th.nframe+1, maxFrames+128); err != nil {
				return s.catchSlow(th, ev, false, err)
			}
			nativeCI := th.nframe
			th.framesSlice(s.arena)[nativeCI] = callFrame{
				kind:     frameNative,
				base:     funcIdx + 1,
				funcIdx:  funcIdx,
				nresults: nresults,
				nativeFn: fn,
				dirty:    true,
			}
			th.nframe++
			th.noteFrame(th.nframe)
			if hookedNative && th.hookMask&HookMaskCall != 0 {
				nfCF := &th.framesSlice(s.arena)[nativeCI]
				nfCF.ftransfer = 1
				nfCF.ntransfer = uint16(nargs)
				if herr := s.fireHook(th, HookCall, -1); herr != nil {
					return s.catchSlow(th, ev, false, herr)
				}
			}
		}
		// Slice arguments after any call hook in case the hook grew stackRef or modified locals via debug.setlocal.
		var args []Value
		if pushedFrame {
			args = th.stackSlice(s.arena)[funcIdx+1 : funcIdx+1+nargs]
		} else {
			args = ev.stack[funcIdx+1 : funcIdx+1+nargs]
		}
		var (
			nativeCI int
			res      []Value
			err      error
		)
		if nf.FastFn != nil && !pushedFrame {
			th.nativeArgsDepth++
			prevFast := s.fastCall
			s.fastCall = fastCallState{fn: fn, nframe: th.nframe, thread: th.self, active: true}
			rv, ferr := nf.FastFn(s, args)
			s.fastCall = prevFast
			th.finishNativeArgs(s, nil)
			if ferr == nil && th.nframe == ev.ci+1 && (th.hookMask == 0 || th.hookMask&HookMaskRet == 0 || th.inHook || th.suppressHook) {
				s.syncCallerOldPC(th)
				liveTop := funcIdx + 1
				switch nresults {
				case 1:
					th.stackSlice(s.arena)[funcIdx] = rv
					if end := ev.base + int(ev.bp.maxStack); th.top < end {
						th.top = end
					}
				case 0:
					liveTop = funcIdx
					if end := ev.base + int(ev.bp.maxStack); th.top < end {
						th.top = end
					}
				case -1:
					th.stackSlice(s.arena)[funcIdx] = rv
					th.top = funcIdx + 1
				default:
					if err := s.ensureStackWithRoots(th, funcIdx+nresults+4, rv, nil); err != nil {
						return s.catchSlow(th, ev, false, err)
					}
					st := th.stackSlice(s.arena)
					st[funcIdx] = rv
					fillNil(st[funcIdx+1 : funcIdx+nresults])
					th.top = funcIdx + nresults
					liveTop = funcIdx + nresults
					if end := ev.base + int(ev.bp.maxStack); th.top < end {
						th.top = end
					}
				}
				if s.gcNeedsCheck() {
					s.gcCheckStep(liveTop)
					if s.abortErr != nil {
						return false, s.abortErr
					}
				}
				return false, nil
			}
			// Slow path for unframed FastFn: error/yield, return hook enabled during call,
			// or ephemeral native frame pushed on demand (ToClose / YieldCont / CallCont / PCallCont).
			nativeCI = ev.ci + 1
			if th.nframe > nativeCI && th.framesSlice(s.arena)[nativeCI].kind == frameNative && th.framesSlice(s.arena)[nativeCI].contFlags&contFlagEphemeral != 0 {
				ef := &th.framesSlice(s.arena)[nativeCI]
				ef.base = funcIdx + 1
				ef.funcIdx = funcIdx
				ef.nresults = nresults
				ef.nativeFn = fn
				ef.contFlags &^= contFlagEphemeral
				ef.dirty = true
			} else if ferr != nil {
				if IsYieldError(ferr) {
					if cerr := th.ensureFrameCap(s, th.nframe+1, maxFrames+128); cerr != nil {
						return s.catchSlow(th, ev, false, cerr)
					}
					th.framesSlice(s.arena)[th.nframe] = callFrame{
						kind:      frameNative,
						base:      funcIdx + 1,
						funcIdx:   funcIdx,
						nresults:  nresults,
						nativeFn:  fn,
						contFlags: contFlagYielded,
						dirty:     true,
					}
					th.nframe++
					th.noteFrame(th.nframe)
					th.top = funcIdx + 1 + nargs
					return false, errYieldSentinel
				}
				var errRoot Value
				if le, ok := errors.AsType[*LuaError](ferr); ok {
					errRoot = le.Val
				}
				if cerr := s.ensureFrameCapWithRoots(th, th.nframe+1, maxFrames+128, errRoot, nil); cerr == nil {
					th.framesSlice(s.arena)[th.nframe] = callFrame{
						kind:     frameNative,
						base:     funcIdx + 1,
						funcIdx:  funcIdx,
						nresults: nresults,
						nativeFn: fn,
						dirty:    true,
					}
					th.nframe++
					th.noteFrame(th.nframe)
				}
				return s.catchSlow(th, ev, false, ferr)
			} else {
				// Hook was enabled during FastFn without an ephemeral frame.
				if cerr := s.ensureFrameCapWithRoots(th, th.nframe+1, maxFrames+128, rv, nil); cerr != nil {
					return s.catchSlow(th, ev, false, cerr)
				}
				th.framesSlice(s.arena)[nativeCI] = callFrame{
					kind:     frameNative,
					base:     funcIdx + 1,
					funcIdx:  funcIdx,
					nresults: nresults,
					nativeFn: fn,
					dirty:    true,
				}
				th.nframe++
				th.noteFrame(th.nframe)
			}
			err = ferr
			if err == nil {
				res = []Value{rv}
			}
		} else {
			nativeCI = th.nframe - 1
			th.nativeArgsDepth++
			res, err = nf.callMulti(s, args)
			res = th.finishNativeArgs(s, res)
		}
		if err != nil {
			if IsYieldError(err) {
				ef := &th.framesSlice(s.arena)[nativeCI]
				if !ef.hasActiveCont() {
					ef.contFlags |= contFlagYielded
					ef.dirty = true
					th.top = funcIdx + 1 + nargs
				}
				return false, errYieldSentinel
			}
			return s.catchSlow(th, ev, false, err)
		}
		// Close any native <close> variables registered by this frame via State.ToClose.
		callSt, cerr := s.closeNativeFrameTBC(th, nativeCI, funcIdx+1+nargs, ev.entryDepth, res)
		if cerr != nil {
			if IsYieldError(cerr) {
				return false, errYieldSentinel
			}
			return s.catchSlow(th, ev, false, cerr)
		}
		if callSt != nativeCallSync {
			if callSt == nativeCallPlaced && s.gcNeedsCheck() {
				s.gcCheckStep(th.top)
				if s.abortErr != nil {
					return false, s.abortErr
				}
			}
			return callSt == nativeCallPushed, nil
		}
		if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
			// Place returned results at resStart = max(th.top, funcIdx+1+nargs) matching ldo.c:rethook!
			resStart := max(th.top, funcIdx+1+nargs)
			if serr := s.ensureStackWithRoots(th, resStart+len(res)+4, NilValue(), res); serr != nil {
				th.popTopFrame(s)
				s.syncCallerOldPC(th)
				return s.catchSlow(th, ev, false, serr)
			}
			copy(th.stackSlice(s.arena)[resStart:resStart+len(res)], res)
			if end := resStart + len(res); th.top < end {
				th.top = end
			}
			frames := th.framesSlice(s.arena)
			frames[nativeCI].ftransfer = uint16(resStart - (funcIdx + 1) + 1)
			frames[nativeCI].ntransfer = uint16(len(res))
			hookErr := s.fireHook(th, HookReturn, -1)
			if hookErr == nil && len(res) > 0 {
				out := make([]Value, len(res))
				copy(out, th.stackSlice(s.arena)[resStart:resStart+len(res)])
				res = out
			}
			th.popTopFrame(s)
			s.syncCallerOldPC(th)
			if hookErr != nil {
				return s.catchSlow(th, ev, false, hookErr)
			}
		} else {
			th.popTopFrame(s)
			s.syncCallerOldPC(th)
		}
		if nresults == 1 && len(res) >= 1 {
			th.stackSlice(s.arena)[funcIdx] = res[0]
			if end := ev.base + int(ev.bp.proto.MaxStackSize); th.top < end {
				th.top = end
			}
			if s.gcNeedsCheck() {
				s.gcCheckStep(funcIdx + 1)
				if s.abortErr != nil {
					return false, s.abortErr
				}
			}
			return false, nil
		}
		if err := th.placeResults(s, funcIdx, res, nresults); err != nil {
			return s.catchSlow(th, ev, false, err)
		}
		liveTop := th.top
		if nresults >= 0 {
			liveTop = funcIdx + nresults
			if end := ev.base + int(ev.bp.proto.MaxStackSize); th.top < end {
				th.top = end
			}
		}
		if s.gcNeedsCheck() {
			s.gcCheckStep(liveTop)
			if s.abortErr != nil {
				return false, s.abortErr
			}
		}
		return false, nil
	}
	// Try __call chain (max 15 per Lua 5.5 ldo.c:tryfuncTM; check missing __call before length limit).
	ipc := th.framesSlice(s.arena)[ev.ci].pc - 1
	for depth := 1; depth <= 16; depth++ {
		tm := s.getTMByObj(fn, TMCall)
		if tm.IsNil() {
			return s.catchSlow(th, ev, false, s.callError(ev.bp.proto, ipc, fn, a))
		}
		if depth > 15 {
			return s.catchSlow(th, ev, false, s.runError("'__call' chain too long"))
		}
		if err := s.ensureStackWithRoots(th, funcIdx+nargs+4, tm, nil); err != nil {
			return s.catchSlow(th, ev, false, err)
		}
		st := th.stackSlice(s.arena)
		copy(st[funcIdx+2:funcIdx+2+nargs], st[funcIdx+1:funcIdx+1+nargs])
		st[funcIdx+1] = fn
		st[funcIdx] = tm
		nargs++
		if end := funcIdx + 1 + nargs; th.top < end {
			th.top = end
		}
		fn = tm
		if fn.isClosure() {
			cl := s.asClosure(fn)
			if err := th.pushLuaFrame(s, cl, funcIdx, nargs, nresults); err != nil {
				return s.catchSlow(th, ev, false, err)
			}
			th.framesSlice(s.arena)[th.nframe-1].extraArgs = uint8(depth)
			if herr := s.fireLuaCallHook(th, cl, nargs); herr != nil {
				return s.catchSlow(th, ev, false, herr)
			}
			return true, nil
		}
		if fn.isNative() {
			if handled, pushed, ierr := s.tryDispatchYieldableIntrinsic(th, ev.ci, funcIdx, nargs, nresults, uint8(depth), ev.entryDepth); handled {
				if IsYieldError(ierr) {
					return false, errYieldSentinel
				}
				if ierr != nil {
					return s.catchSlow(th, ev, false, ierr)
				}
				if !pushed && nresults >= 0 && th.nframe > 0 {
					s.restoreCallerTop(th, th.framesSlice(s.arena))
				}
				return pushed, nil
			}
			res, callSt, err := s.callNativeHooked(th, fn, nativeCallOpts{
				funcIdx:    funcIdx,
				nargs:      nargs,
				extraDepth: uint8(depth),
				nresults:   nresults,
				entryDepth: ev.entryDepth,
			})
			if err != nil {
				if IsYieldError(err) {
					return false, errYieldSentinel
				}
				return s.catchSlow(th, ev, false, err)
			}
			if callSt == nativeCallPushed {
				return true, nil
			}
			liveTop := th.top
			if callSt == nativeCallSync {
				if err := th.placeResults(s, funcIdx, res, nresults); err != nil {
					return s.catchSlow(th, ev, false, err)
				}
				liveTop = th.top
				if nresults >= 0 {
					liveTop = funcIdx + nresults
					if end := ev.base + int(ev.bp.proto.MaxStackSize); th.top < end {
						th.top = end
					}
				}
			}
			if s.gcNeedsCheck() {
				s.gcCheckStep(liveTop)
				if s.abortErr != nil {
					return false, s.abortErr
				}
			}
			return false, nil
		}
	}
	return s.catchSlow(th, ev, false, s.runError("'__call' chain too long"))
}

// nativeCallState describes how a native call's results and frame were finalized.
type nativeCallState uint8

const (
	nativeCallSync   nativeCallState = iota // results returned in res; caller places them
	nativeCallPlaced                        // yieldable TBC closed synchronously (case 3); frame popped & results placed
	nativeCallPushed                        // child __close frame pushed; resume via interpreter loop
)

// closeNativeFrameTBC closes any native <close> variables registered by frames[nativeCI]
// on normal return (matching PUC-Rio ldo.c:moveresults -> luaF_close(..., CLOSEKTOP, 1)).
// When th.nny == 0, it roots res on th.stack and closes yieldably via resumeCloseTBC (case 3),
// returning nativeCallPushed (child __close frame pushed) or nativeCallPlaced (case 3 already
// fired HookReturn, popped frames[nativeCI], and placed results).
// When no TBCs exist or th.nny > 0, it closes synchronously via closeNativeTBCWithRoots and returns nativeCallSync.
func (s *State) closeNativeFrameTBC(th *Thread, nativeCI, minResSlot, entryDepth int, res []Value) (nativeCallState, error) {
	if !th.hasNativeTBCAtFrame(s.arena, nativeCI) {
		return nativeCallSync, nil
	}
	if th.nny == 0 {
		if len(res) > 0 && slicesOverlapValues(res, th.stackSlice(s.arena)) {
			cp := make([]Value, len(res))
			copy(cp, res)
			res = cp
		}
		resSlot := max(th.top, minResSlot)
		if serr := s.ensureStackWithRoots(th, resSlot+len(res)+4, NilValue(), res); serr != nil {
			return nativeCallSync, serr
		}
		if len(res) > 0 {
			copy(th.stackSlice(s.arena)[resSlot:resSlot+len(res)], res)
		}
		th.top = resSlot + len(res)
		cf := &th.framesSlice(s.arena)[nativeCI]
		cf.dirty = true
		cf.closeLevel = int32(cf.base)
		cf.closeEntry = int32(nativeCI)
		cf.closeRetSrc = int32(resSlot)
		cf.closeRetN = int32(len(res))
		cf.closeHasErr = false
		cf.closeErr = NilValue()
		cf.closeResume = 3
		_, cerr := s.resumeCloseTBC(th, cf, entryDepth)
		if cerr != nil {
			return nativeCallSync, cerr
		}
		if th.nframe > nativeCI+1 {
			return nativeCallPushed, nil
		}
		return nativeCallPlaced, nil
	}
	xpIdx := s.outerXPCatchIdx(th, nativeCI)
	cres := th.closeNativeTBCWithRoots(s, th.framesSlice(s.arena)[nativeCI].base, nativeCI, res, xpIdx)
	if s.abortErr != nil {
		return nativeCallSync, s.abortErr
	}
	if cres.raised {
		return nativeCallSync, &LuaError{Val: cres.val, Kind: cres.kind, xpHandled: xpIdx >= 0 && cres.kind == ErrRun}
	}
	return nativeCallSync, nil
}

// nativeCallOpts configures a framed native invocation via callNativeHooked.
type nativeCallOpts struct {
	funcIdx     int
	nargs       int
	nresults    int
	entryDepth  int
	frameLimit  int // 0 defaults to maxFrames+128
	extraDepth  uint8
	chargeCCall bool // true for metamethod / __close / OP_TFORCALL frames (matches luaD_call -> luaE_incCstack)
}

// callNativeHooked invokes native function fn located at stack[opts.funcIdx] with arguments
// at stack[opts.funcIdx+1 : opts.funcIdx+1+opts.nargs], always pushing a real frameNative onto th.frames.
// On yield or runtime error, the real frameNative REMAINS on th.frames so handleError/xpcall
// and dead-coroutine inspection observe exact C frames without temporary frame hacks.
// When th.nny == 0 and native ToClose entries exist, closing runs yieldably via closeNativeFrameTBC.
func (s *State) callNativeHooked(th *Thread, fn Value, opts nativeCallOpts) ([]Value, nativeCallState, error) {
	funcIdx, nargs, nresults := opts.funcIdx, opts.nargs, opts.nresults
	frameLimit := opts.frameLimit
	if frameLimit == 0 {
		frameLimit = maxFrames + 128
	}
	th.top = funcIdx + 1 + nargs
	nf := s.asNative(fn)
	if err := th.ensureFrameCap(s, th.nframe+1, frameLimit); err != nil {
		return nil, nativeCallSync, err
	}
	nativeCI := th.nframe
	th.framesSlice(s.arena)[nativeCI] = callFrame{
		kind:      frameNative,
		base:      funcIdx + 1,
		funcIdx:   funcIdx,
		nresults:  nresults,
		nativeFn:  fn,
		extraArgs: opts.extraDepth,
		dirty:     true,
	}
	th.nframe++
	th.noteFrame(th.nframe)
	if opts.chargeCCall {
		th.setFrameCCallCost(s.arena, nativeCI)
	}
	if th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook {
		nfCF := &th.framesSlice(s.arena)[nativeCI]
		nfCF.ftransfer = 1
		nfCF.ntransfer = uint16(nargs)
		if herr := s.fireHook(th, HookCall, -1); herr != nil {
			return nil, nativeCallSync, herr
		}
	}
	// Re-slice arguments after any call hook in case the hook grew stackRef or modified locals via debug.setlocal.
	args := th.stackSlice(s.arena)[funcIdx+1 : funcIdx+1+nargs]
	th.nativeArgsDepth++
	res, err := nf.callMulti(s, args)
	res = th.finishNativeArgs(s, res)
	if err != nil {
		if IsYieldError(err) {
			ef := &th.framesSlice(s.arena)[nativeCI]
			if !ef.hasActiveCont() {
				ef.contFlags |= contFlagYielded
				ef.dirty = true
				th.top = funcIdx + 1 + nargs
			}
			return nil, nativeCallSync, errYieldSentinel
		}
		// Keep real frameNative on th.frames for handleError / dead-coroutine traceback!
		return nil, nativeCallSync, err
	}
	if callSt, cerr := s.closeNativeFrameTBC(th, nativeCI, funcIdx+1+nargs, opts.entryDepth, res); cerr != nil {
		return nil, nativeCallSync, cerr
	} else if callSt != nativeCallSync {
		return nil, callSt, nil
	}
	var hookErr error
	if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
		resStart := max(th.top, funcIdx+1+nargs)
		if serr := s.ensureStackWithRoots(th, resStart+len(res)+4, NilValue(), res); serr != nil {
			hookErr = serr
		} else {
			copy(th.stackSlice(s.arena)[resStart:resStart+len(res)], res)
			if end := resStart + len(res); th.top < end {
				th.top = end
			}
			frames := th.framesSlice(s.arena)
			frames[nativeCI].ftransfer = uint16(resStart - (funcIdx + 1) + 1)
			frames[nativeCI].ntransfer = uint16(len(res))
			hookErr = s.fireHook(th, HookReturn, -1)
			if hookErr == nil && len(res) > 0 {
				out := make([]Value, len(res))
				copy(out, th.stackSlice(s.arena)[resStart:resStart+len(res)])
				res = out
			}
		}
	}
	th.popTopFrame(s)
	s.syncCallerOldPC(th)
	if hookErr != nil {
		return nil, nativeCallSync, hookErr
	}
	return res, nativeCallSync, nil
}

// pushProtectedCall pushes a framePCall/frameXPCall boundary frame + target Lua closure,
// callable table (__call chain), or native (including nested pcall/xpcall and coroutine.yield!)
// directly onto th.frames so protected calls remain yieldable without a Go C-call boundary.
func (s *State) pushProtectedCall(th *Thread, funcIdx, nargs, nresults, entryDepth int, opts protectedCall) (bool, error) {
	frameLimit := maxFrames
	if th.inErrHandler {
		frameLimit = maxFrames + 128
	}
	if err := th.ensureFrameCap(s, th.nframe+2, frameLimit); err != nil {
		return false, err
	}
	if err := th.ensureStack(s, funcIdx+nargs+8); err != nil {
		return false, err
	}
	st := th.stackSlice(s.arena)
	kind := framePCall
	var errFunc Value
	if opts.xp {
		kind = frameXPCall
		errFunc = st[funcIdx+2]
	}
	th.top = funcIdx + 1 + nargs
	pcallCI := th.nframe
	th.framesSlice(s.arena)[pcallCI] = callFrame{
		kind:         kind,
		base:         funcIdx + 1,
		funcIdx:      funcIdx,
		nresults:     nresults,
		errFunc:      errFunc,
		nativeFn:     st[funcIdx],
		topProtected: opts.topProtected,
		dirty:        true,
	}
	th.nframe++
	th.pcallDepth++
	th.cCallFrames++
	th.noteFrame(th.nframe)
	if !opts.topProtected && th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook {
		pf := &th.framesSlice(s.arena)[pcallCI]
		pf.ftransfer = 1
		pf.ntransfer = uint16(nargs)
		if herr := s.fireHook(th, HookCall, -1); herr != nil {
			th.popTopFrame(s)
			s.syncCallerOldPC(th)
			return false, herr
		}
	}
	// Arrange stack slots matching lbaselib.c:luaB_pcall / luaB_xpcall:
	//   pcall:  [pcall, true, f, args...]           (calleeIdx = funcIdx + 2)
	//   xpcall: [xpcall, f, msgh, true, f, args...] (calleeIdx = funcIdx + 4)
	st = th.stackSlice(s.arena)
	var (
		targetVal  Value
		calleeIdx  int
		calleeArgs int
	)
	if opts.xp {
		targetVal = st[funcIdx+1]
		errFunc = st[funcIdx+2]
		th.framesSlice(s.arena)[pcallCI].errFunc = errFunc
		calleeArgs = nargs - 2
		calleeIdx = funcIdx + 4
		if calleeArgs > 0 {
			copy(st[calleeIdx+1:calleeIdx+1+calleeArgs], st[funcIdx+3:funcIdx+3+calleeArgs])
		}
		st[funcIdx+3] = TrueValue()
		st[calleeIdx] = targetVal
		th.top = calleeIdx + 1 + calleeArgs
	} else {
		calleeArgs = nargs - 1
		calleeIdx = funcIdx + 2
		copy(st[calleeIdx:calleeIdx+nargs], st[funcIdx+1:funcIdx+1+nargs])
		st[funcIdx+1] = TrueValue()
		targetVal = st[calleeIdx]
		th.top = calleeIdx + 1 + calleeArgs
	}
	outerDepth := th.nframe
	uncaught := func(err error) error {
		if uerr := th.uncaughtErr(s); uerr != nil {
			err = uerr
			th.setUncaughtErr(s, nil)
		}
		if s.abortErr != nil {
			return s.abortErr
		}
		return err
	}
	// Check LUAI_MAXCCALLS AFTER pushing framePCall/frameXPCall (matching lbaselib.c -> lua_pcallk -> luaE_incCstack):
	// "C stack overflow" is bare (top frame is C pcall/xpcall) and caught by this protected frame!
	if cerr := s.checkNesting(s.nesting + int(th.cCallFrames)); cerr != nil {
		if s.handleError(th, entryDepth, cerr) {
			return th.nframe > outerDepth-1, nil
		}
		return false, uncaught(cerr)
	}
	var extraDepth uint8
	if !targetVal.isClosure() && !targetVal.isNative() {
		cur := targetVal
		var prepended []Value
		for depth := 1; depth <= 16; depth++ {
			tm := s.getTMByObj(cur, TMCall)
			if tm.IsNil() {
				err := s.runErrorf("attempt to call a %s value", s.vmObjTypeName(cur))
				if s.handleError(th, entryDepth, err) {
					return th.nframe > outerDepth-1, nil
				}
				return false, uncaught(err)
			}
			if depth > 15 {
				err := s.runError("'__call' chain too long")
				if s.handleError(th, entryDepth, err) {
					return th.nframe > outerDepth-1, nil
				}
				return false, uncaught(err)
			}
			prepended = append(prepended, cur)
			cur = tm
			extraDepth = uint8(depth)
			if cur.isClosure() || cur.isNative() {
				break
			}
		}
		k := len(prepended)
		if err := s.ensureStackWithRoots(th, calleeIdx+1+k+calleeArgs+8, cur, prepended); err != nil {
			if s.handleError(th, entryDepth, err) {
				return th.nframe > outerDepth-1, nil
			}
			return false, uncaught(err)
		}
		st = th.stackSlice(s.arena)
		copy(st[calleeIdx+1+k:calleeIdx+1+k+calleeArgs], st[calleeIdx+1:calleeIdx+1+calleeArgs])
		for i := range k {
			st[calleeIdx+1+i] = prepended[k-1-i]
		}
		st[calleeIdx] = cur
		targetVal = cur
		calleeArgs += k
		if end := calleeIdx + 1 + calleeArgs; th.top < end {
			th.top = end
		}
	}
	if targetVal.isNative() {
		if handled, pushed, ierr := s.tryDispatchYieldableIntrinsic(th, pcallCI, calleeIdx, calleeArgs, -1, extraDepth, entryDepth); handled {
			if ierr != nil {
				if IsYieldError(ierr) {
					return false, errYieldSentinel
				}
				if th.nframe >= outerDepth {
					if s.handleError(th, entryDepth, ierr) {
						return th.nframe > outerDepth-1, nil
					}
				}
				return false, uncaught(ierr)
			}
			if th.nframe == outerDepth && th.framesSlice(s.arena)[outerDepth-1].kind != frameLua {
				if _, ferr := s.finishPCallReturn(th, entryDepth); ferr != nil {
					if s.handleError(th, entryDepth, ferr) {
						return th.nframe > outerDepth-1, nil
					}
					return false, uncaught(ferr)
				}
				return false, nil
			}
			return pushed, nil
		}
		// General native inside pcall/xpcall (e.g. xpcall(coroutine.yield, msgh) or xpcall(error, msgh)):
		// callNativeHooked keeps the real frameNative on th.frames across both yields AND errors!
		res, callSt, err := s.callNativeHooked(th, targetVal, nativeCallOpts{
			funcIdx:    calleeIdx,
			nargs:      calleeArgs,
			extraDepth: extraDepth,
			frameLimit: frameLimit,
			nresults:   -1,
			entryDepth: entryDepth,
		})
		if IsYieldError(err) {
			return false, errYieldSentinel
		}
		if err != nil {
			if s.handleError(th, entryDepth, err) {
				return th.nframe > outerDepth-1, nil
			}
			if th.callerRef == arena.NullRef || th.pcallDepth > 0 {
				th.abortNativeConts(s, outerDepth)
			}
			return false, uncaught(err)
		}
		if callSt == nativeCallPushed {
			return true, nil
		}
		if callSt == nativeCallSync {
			if perr := th.placeResults(s, calleeIdx, res, -1); perr != nil {
				if s.handleError(th, entryDepth, perr) {
					return th.nframe > outerDepth-1, nil
				}
				return false, uncaught(perr)
			}
		}
		if _, ferr := s.finishPCallReturn(th, entryDepth); ferr != nil {
			if s.handleError(th, entryDepth, ferr) {
				return th.nframe > outerDepth-1, nil
			}
			return false, uncaught(ferr)
		}
		if s.gcNeedsCheck() {
			s.gcCheckStep(th.top)
			if s.abortErr != nil {
				return false, s.abortErr
			}
		}
		return false, nil
	}
	cl := s.asClosure(targetVal)
	if err := th.pushLuaFrame(s, cl, calleeIdx, calleeArgs, -1); err != nil {
		if s.handleError(th, entryDepth, err) {
			return th.nframe > outerDepth-1, nil
		}
		return false, uncaught(err)
	}
	th.framesSlice(s.arena)[th.nframe-1].extraArgs = extraDepth
	if herr := s.fireLuaCallHook(th, cl, calleeArgs); herr != nil {
		if s.handleError(th, entryDepth, herr) {
			return th.nframe > outerDepth-1, nil
		}
		return false, uncaught(herr)
	}
	return true, nil
}

// fuseTForLoop executes the OP_TFORLOOP instruction immediately following OP_TFORCALL without vmfetch
// (matching PUC-Rio lvm.c:1896-1898 so count/line hooks match C Lua exactly, RC7).
func (s *State) fuseTForLoop(th *Thread, ev *frameEnv, a uint8) {
	cf := &th.framesSlice(s.arena)[ev.ci]
	loopW := ev.bp.proto.Code[cf.pc]
	cf.pc++
	if !th.stackSlice(s.arena)[ev.base+int(a)+3].IsNil() {
		cf.pc -= loopW.Bx()
	}
}

//go:noinline
func (s *State) tforCallSlow(th *Thread, ev *frameEnv, pc int, a uint8, c int) (int, bool, error) {
	pushed, err := s.tforCallImpl(th, ev, a, c)
	pushed, err = s.catchSlow(th, ev, pushed, err)
	if err == nil && !pushed {
		pc = th.framesSlice(s.arena)[ev.ci].pc
	}
	return pc, pushed, err
}

func (s *State) tforCallImpl(th *Thread, ev *frameEnv, a uint8, c int) (bool, error) {
	if cerr := s.checkNesting(s.nesting + int(th.cCallFrames) + 1); cerr != nil {
		return false, cerr
	}
	base := ev.base
	fnIdx := base + int(a) + 3
	st := th.stackSlice(s.arena)
	fn := st[base+int(a)]
	if OptimizeEnabled && (th.hookMask&(HookMaskCall|HookMaskRet) == 0 || th.inHook || th.suppressHook) && fn.isNative() && s.asNative(fn).Intrinsic == intrNext && st[base+int(a)+1].IsTable() {
		t := s.asTable(st[base+int(a)+1])
		ctrl := st[base+int(a)+3]
		if herr := s.ensureLookupKeyHash(t, ctrl); herr != nil {
			return false, herr
		}
		k, v, err := t.Next(s, ctrl)
		if err == nil {
			st[fnIdx] = k
			if c >= 2 {
				st[fnIdx+1] = v
				if c > 2 {
					fillNil(st[fnIdx+2 : fnIdx+c])
				}
			}
			s.fuseTForLoop(th, ev, a)
			return false, nil
		}
	}
	if err := th.ensureStack(s, fnIdx+max(c, 3)+4); err != nil {
		return false, err
	}
	st = th.stackSlice(s.arena)
	st[fnIdx+2] = st[base+int(a)+3] // control var
	st[fnIdx+1] = st[base+int(a)+1] // state
	st[fnIdx] = fn                  // iterator fn
	if end := fnIdx + 3; th.top < end {
		th.top = end
	}
	if fn.isNative() {
		if handled, pushed, ierr := s.tryDispatchYieldableIntrinsic(th, ev.ci, fnIdx, 2, c, 0, ev.entryDepth); handled {
			if IsYieldError(ierr) {
				cf := &th.framesSlice(s.arena)[ev.ci]
				cf.dirty = true
				cf.finish = finishTForCall
				cf.finishReg = a
				return false, errYieldSentinel
			}
			if ierr != nil {
				return false, ierr
			}
			if pushed {
				cf := &th.framesSlice(s.arena)[ev.ci]
				cf.dirty = true
				cf.finish = finishTForCall
				cf.finishReg = a
				return true, nil
			}
			s.restoreCallerTop(th, th.framesSlice(s.arena))
			s.fuseTForLoop(th, ev, a)
			return false, nil
		}
		res, callSt, err := s.callNativeHooked(th, fn, nativeCallOpts{
			funcIdx:     fnIdx,
			nargs:       2,
			nresults:    c,
			entryDepth:  ev.entryDepth,
			chargeCCall: true,
		})
		if err != nil {
			if IsYieldError(err) {
				cf := &th.framesSlice(s.arena)[ev.ci]
				cf.dirty = true
				cf.finish = finishTForCall
				cf.finishReg = a
				return false, errYieldSentinel
			}
			return false, err
		}
		if callSt == nativeCallPushed {
			cf := &th.framesSlice(s.arena)[ev.ci]
			cf.dirty = true
			cf.finish = finishTForCall
			cf.finishReg = a
			return true, nil
		}
		if callSt == nativeCallSync {
			if err := th.placeResults(s, fnIdx, res, c); err != nil {
				return false, err
			}
		}
		liveTop := max(th.top, fnIdx+c)
		if end := ev.base + int(ev.bp.maxStack); th.top < end {
			th.top = end
		}
		s.fuseTForLoop(th, ev, a)
		if s.gcNeedsCheck() {
			s.gcCheckStep(liveTop)
			if s.abortErr != nil {
				return false, s.abortErr
			}
		}
		return false, nil
	}
	if fn.isClosure() {
		cl := s.asClosure(fn)
		caller := &th.framesSlice(s.arena)[ev.ci]
		caller.dirty = true
		caller.finish = finishTForCall
		caller.finishReg = a
		if err := th.pushLuaFrame(s, cl, fnIdx, 2, c); err != nil {
			th.framesSlice(s.arena)[ev.ci].finish = finishNone
			return false, err
		}
		th.setFrameCCallCost(s.arena, th.nframe-1)
		if herr := s.fireLuaCallHook(th, cl, 2); herr != nil {
			return false, herr
		}
		return true, nil
	}
	// Resolve __call chain or raise "(for iterator 'for iterator')" (ldebug.c:767-773, RC10).
	ipc := th.framesSlice(s.arena)[ev.ci].pc - 1
	nargs := 2
	for depth := 1; depth <= 16; depth++ {
		tm := s.getTMByObj(fn, TMCall)
		if tm.IsNil() {
			return false, s.callError(ev.bp.proto, ipc, fn, int(a))
		}
		if depth > 15 {
			return false, s.runError("'__call' chain too long")
		}
		if err := s.ensureStackWithRoots(th, fnIdx+nargs+4, tm, nil); err != nil {
			return false, err
		}
		st = th.stackSlice(s.arena)
		copy(st[fnIdx+2:fnIdx+2+nargs], st[fnIdx+1:fnIdx+1+nargs])
		st[fnIdx+1] = fn
		st[fnIdx] = tm
		nargs++
		if end := fnIdx + 1 + nargs; th.top < end {
			th.top = end
		}
		fn = tm
		if fn.isClosure() {
			cl := s.asClosure(fn)
			caller := &th.framesSlice(s.arena)[ev.ci]
			caller.dirty = true
			caller.finish = finishTForCall
			caller.finishReg = a
			if err := th.pushLuaFrame(s, cl, fnIdx, nargs, c); err != nil {
				th.framesSlice(s.arena)[ev.ci].finish = finishNone
				return false, err
			}
			th.framesSlice(s.arena)[th.nframe-1].extraArgs = uint8(depth)
			th.setFrameCCallCost(s.arena, th.nframe-1)
			if herr := s.fireLuaCallHook(th, cl, nargs); herr != nil {
				return false, herr
			}
			return true, nil
		}
		if fn.isNative() {
			if handled, pushed, ierr := s.tryDispatchYieldableIntrinsic(th, ev.ci, fnIdx, nargs, c, uint8(depth), ev.entryDepth); handled {
				if IsYieldError(ierr) {
					cf := &th.framesSlice(s.arena)[ev.ci]
					cf.dirty = true
					cf.finish = finishTForCall
					cf.finishReg = a
					return false, errYieldSentinel
				}
				if ierr != nil {
					return false, ierr
				}
				if pushed {
					cf := &th.framesSlice(s.arena)[ev.ci]
					cf.dirty = true
					cf.finish = finishTForCall
					cf.finishReg = a
					return true, nil
				}
				s.restoreCallerTop(th, th.framesSlice(s.arena))
				s.fuseTForLoop(th, ev, a)
				return false, nil
			}
			res, callSt, err := s.callNativeHooked(th, fn, nativeCallOpts{
				funcIdx:     fnIdx,
				nargs:       nargs,
				extraDepth:  uint8(depth),
				nresults:    c,
				entryDepth:  ev.entryDepth,
				chargeCCall: true,
			})
			if err != nil {
				if IsYieldError(err) {
					cf := &th.framesSlice(s.arena)[ev.ci]
					cf.dirty = true
					cf.finish = finishTForCall
					cf.finishReg = a
					return false, errYieldSentinel
				}
				return false, err
			}
			if callSt == nativeCallPushed {
				cf := &th.framesSlice(s.arena)[ev.ci]
				cf.dirty = true
				cf.finish = finishTForCall
				cf.finishReg = a
				return true, nil
			}
			if callSt == nativeCallSync {
				if err := th.placeResults(s, fnIdx, res, c); err != nil {
					return false, err
				}
			}
			if end := ev.base + int(ev.bp.maxStack); th.top < end {
				th.top = end
			}
			s.fuseTForLoop(th, ev, a)
			return false, nil
		}
	}
	return false, s.runError("'__call' chain too long")
}

// resumeCloseTBC continues closing remaining Lua + native <close> TBC vars in a yieldable loop.
func (s *State) resumeCloseTBC(th *Thread, cf *callFrame, entryDepth int) (bool, error) {
	cfIdx := th.nframe - 1
	level := int(cf.closeLevel)
	frameLevel := int(cf.closeEntry)
	for {
		// Preserve Lua stack slot (clearLuaSlot=false) matching PUC-Rio lfunc.c:luaF_close
		// so `local x <close> = v; return x` still returns x after __close runs (locals.lua:304).
		obj, idx, isNat, ok := th.popNextTBC(s.arena, level, frameLevel, false)
		if !ok {
			break
		}
		if obj.isFalsy() {
			continue
		}
		if cerr := s.checkNesting(s.nesting + int(th.cCallFrames) + 1); cerr != nil {
			return false, cerr
		}
		tm := s.getTMByObj(obj, TMClose)
		if tm.IsNil() {
			return false, s.runError("attempt to call a nil value (metamethod 'close')")
		}
		// Match PUC-Rio Lua 5.5.1 lfunc.c:callclosemethod (and testes/locals.lua:314,325-330):
		// normal scope exit passes 1 argument (obj) so select('#', ...) == 1;
		// error unwinding passes 2 arguments (obj, err) so select('#', ...) == 2.
		var cargs []Value
		if cf.closeHasErr {
			cargs = []Value{obj, cf.closeErr}
		} else {
			cargs = []Value{obj}
		}
		var extraDepth uint8
		if !tm.isClosure() && !tm.isNative() {
			curTM := tm
			for depth := 1; depth <= 16; depth++ {
				callTM := s.getTMByObj(curTM, TMCall)
				if callTM.IsNil() {
					if depth == 1 {
						return false, s.runErrorf("attempt to call a %s value (metamethod 'close')", s.vmObjTypeName(curTM))
					}
					return false, s.runErrorf("attempt to call a %s value", s.vmObjTypeName(curTM))
				}
				if depth > 15 {
					return false, s.runError("'__call' chain too long")
				}
				nextArgs := make([]Value, 1+len(cargs))
				nextArgs[0] = curTM
				copy(nextArgs[1:], cargs)
				cargs = nextArgs
				curTM = callTM
				extraDepth = uint8(depth)
				if curTM.isClosure() || curTM.isNative() {
					break
				}
			}
			tm = curTM
		}
		slotBase := cf.base
		if s.frameClosure(cf) != nil {
			slotBase = cf.base + int(s.boundProtoOf(s.frameClosure(cf)).proto.MaxStackSize)
		} else if topIdx, ok := th.topTBCIndex(s.arena); ok {
			if topTBC := topIdx + 2; topTBC > slotBase {
				slotBase = topTBC
			}
		}
		if !isNat && idx+2 > slotBase {
			slotBase = idx + 2
		}
		slot := max(slotBase, th.top)
		if err := s.ensureStackWithRoots(th, slot+1+len(cargs)+8, tm, cargs); err != nil {
			return false, err
		}
		st := th.stackSlice(s.arena)
		st[slot] = tm
		copy(st[slot+1:slot+1+len(cargs)], cargs)
		th.top = slot + 1 + len(cargs)
		if tm.isClosure() {
			cf = &th.framesSlice(s.arena)[cfIdx]
			cf.dirty = true
			cf.oldTop = slot
			cf.finish = finishClose
			cl := s.asClosure(tm)
			if err := th.pushLuaFrame(s, cl, slot, len(cargs), 0); err != nil {
				fillNil(th.stackSlice(s.arena)[slot : slot+1+len(cargs)])
				th.top = slot
				th.framesSlice(s.arena)[cfIdx].finish = finishNone
				return false, err
			}
			th.framesSlice(s.arena)[th.nframe-1].extraArgs = extraDepth
			th.setFrameCCallCost(s.arena, th.nframe-1)
			if herr := s.fireLuaCallHook(th, cl, len(cargs)); herr != nil {
				return false, herr
			}
			return false, nil
		}
		if handled, pushed, ierr := s.tryDispatchYieldableIntrinsic(th, cfIdx, slot, len(cargs), 0, extraDepth, entryDepth); handled {
			if ierr != nil {
				if IsYieldError(ierr) {
					cf = &th.framesSlice(s.arena)[cfIdx]
					cf.dirty = true
					cf.oldTop = slot
					cf.finish = finishClose
					return false, errYieldSentinel
				}
				return false, ierr
			}
			if pushed {
				cf = &th.framesSlice(s.arena)[cfIdx]
				cf.dirty = true
				cf.oldTop = slot
				cf.finish = finishClose
				return false, nil
			}
			th.top = slot
			cf = &th.framesSlice(s.arena)[cfIdx]
			continue
		}
		_, callSt, err := s.callNativeHooked(th, tm, nativeCallOpts{
			funcIdx:     slot,
			nargs:       len(cargs),
			extraDepth:  extraDepth,
			nresults:    0,
			entryDepth:  entryDepth,
			chargeCCall: true,
		})
		cf = &th.framesSlice(s.arena)[cfIdx]
		if IsYieldError(err) {
			cf.dirty = true
			cf.oldTop = slot
			cf.finish = finishClose
			return false, errYieldSentinel
		}
		if err != nil {
			return false, err
		}
		if callSt == nativeCallPushed {
			cf.dirty = true
			cf.oldTop = slot
			cf.finish = finishClose
			return false, nil
		}
		th.top = slot
	}
	// All TBC vars at/above (level, frameLevel) are closed!
	cf = &th.framesSlice(s.arena)[cfIdx]
	switch cf.closeResume {
	case 4:
		// Finish protected frameNative (PCallCont) error unwind after yieldable TBC close!
		slot := int(cf.contResStart)
		errVal := cf.closeErr
		cf.closeResume = 0
		if err := s.ensureStackWithRoots(th, slot+2, errVal, nil); err != nil {
			return false, err
		}
		th.stackSlice(s.arena)[slot] = errVal
		th.top = slot + 1
		return false, nil
	case 3:
		// Finish frameNative normal return after yieldable native TBC close!
		funcIdx := cf.funcIdx
		nres := cf.nresults
		srcStart := int(cf.closeRetSrc)
		n := int(cf.closeRetN)
		cf.closeResume = 0
		if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
			cf.ftransfer = uint16(srcStart - cf.base + 1)
			cf.ntransfer = uint16(n)
			if herr := s.fireHook(th, HookReturn, -1); herr != nil {
				th.popTopFrame(s)
				s.syncCallerOldPC(th)
				return false, herr
			}
		}
		var out []Value
		if n > 0 {
			out = make([]Value, n)
			copy(out, th.stackSlice(s.arena)[srcStart:srcStart+n])
		}
		th.popTopFrame(s)
		s.syncCallerOldPC(th)
		if err := th.placeResults(s, funcIdx, out, nres); err != nil {
			return false, err
		}
		if nres >= 0 && th.nframe > 0 {
			s.restoreCallerTop(th, th.framesSlice(s.arena))
		}
		return false, nil
	case 2:
		// Finish framePCall/frameXPCall error unwind after yieldable TBC close (locals.lua:1015)!
		errVal := cf.closeErr
		errKind := cf.protErrKind
		cf.closeResume = 0
		_, err := s.finishPCallError(th, cfIdx, errVal, errKind, entryDepth)
		return false, err
	case 1:
		// Finish pending OP_RETURN (fire return hook while cf is still on top of stack, locals.lua:852)!
		if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
			cf.ftransfer = uint16(int(cf.closeRetSrc) - cf.base + 1)
			cf.ntransfer = uint16(cf.closeRetN)
			if herr := s.fireHook(th, HookReturn, -1); herr != nil {
				return false, herr
			}
			cf = &th.framesSlice(s.arena)[cfIdx]
		}
		funcIdx := cf.funcIdx
		nres := cf.nresults
		srcStart := int(cf.closeRetSrc)
		n := int(cf.closeRetN)
		cf.closeResume = 0
		if nres < 0 {
			if err := th.ensureStack(s, funcIdx+n+4); err != nil {
				return false, err
			}
			th.popTopFrame(s)
			s.syncCallerOldPC(th)
			st := th.stackSlice(s.arena)
			copy(st[funcIdx:funcIdx+n], st[srcStart:srcStart+n])
			th.top = funcIdx + n
		} else {
			if err := th.ensureStack(s, funcIdx+nres+4); err != nil {
				return false, err
			}
			th.popTopFrame(s)
			s.syncCallerOldPC(th)
			st := th.stackSlice(s.arena)
			cp := min(n, nres)
			copy(st[funcIdx:funcIdx+cp], st[srcStart:srcStart+cp])
			if cp < nres {
				fillNil(st[funcIdx+cp : funcIdx+nres])
			}
			th.top = funcIdx + nres
			if th.nframe > 0 {
				s.restoreCallerTop(th, th.framesSlice(s.arena))
			}
		}
		return false, nil
	}
	return true, nil
}

func (s *State) strToNumForLoop(v Value) (Value, error) {
	if !v.IsString() {
		return v, nil
	}
	iv, fv, isInt, ok, err := s.strToNum(s.strOf(v))
	if err != nil {
		return NilValue(), err
	}
	if !ok {
		return v, nil
	}
	if isInt {
		return IntValue(iv), nil
	}
	return FloatValue(fv), nil
}

//go:noinline
func (s *State) forPrepSlow(regs *[256]Value, a uint8) (bool, error) {
	origInit, origLim, origStep := regs[a], regs[a+1], regs[a+2]
	if BothInt(origInit, origStep) {
		initV := origInit.intVal()
		step := origStep.intVal()
		if step == 0 {
			return false, fmt.Errorf("'for' step is zero")
		}
		plim, err := s.strToNumForLoop(origLim)
		if err != nil {
			return false, err
		}
		var lim int64
		var ok bool
		if plim.isInt() {
			lim, ok = plim.intVal(), true
		} else if plim.IsFloat() {
			f := plim.floatVal()
			if step < 0 {
				lim, ok = FloatToIntCeil(f)
			} else {
				lim, ok = FloatToIntFloor(f)
			}
			if !ok {
				if f > 0 {
					if step < 0 {
						return true, nil
					}
					lim = math.MaxInt64
					ok = true
				} else {
					if step > 0 {
						return true, nil
					}
					lim = math.MinInt64
					ok = true
				}
			}
			if !ok {
				return false, s.runErrorf("bad 'for' limit (number expected, got %s)", s.vmObjTypeName(plim))
			}
		} else {
			return false, s.runErrorf("bad 'for' limit (number expected, got %s)", s.vmObjTypeName(plim))
		}
		if (step > 0 && initV > lim) || (step < 0 && initV < lim) {
			return true, nil
		}
		var cnt uint64
		if step > 0 {
			cnt = uint64(lim) - uint64(initV)
			if step != 1 {
				cnt /= uint64(step)
			}
		} else {
			cnt = uint64(initV) - uint64(lim)
			cnt /= uint64(-(step+1)) + 1
		}
		regs[a].setInt(int64(cnt))
		regs[a+1].setInt(step)
		regs[a+2].setInt(initV)
		return false, nil
	}
	plim, err := s.strToNumForLoop(origLim)
	if err != nil {
		return false, err
	}
	pstep, err := s.strToNumForLoop(origStep)
	if err != nil {
		return false, err
	}
	pinit, err := s.strToNumForLoop(origInit)
	if err != nil {
		return false, err
	}
	lim, ok := plim.toFloat()
	if !ok {
		return false, s.runErrorf("bad 'for' limit (number expected, got %s)", s.vmObjTypeName(plim))
	}
	step, ok := pstep.toFloat()
	if !ok {
		return false, s.runErrorf("bad 'for' step (number expected, got %s)", s.vmObjTypeName(pstep))
	}
	initV, ok := pinit.toFloat()
	if !ok {
		return false, s.runErrorf("bad 'for' initial value (number expected, got %s)", s.vmObjTypeName(pinit))
	}
	if step == 0 {
		return false, s.runError("'for' step is zero")
	}
	// Match Lua 5.5.1 lvm.c:forprep: luai_numlt(0, step) ? luai_numlt(limit, init) : luai_numlt(init, limit)
	// When step is NaN, step > 0 is false so the descending check (initV < lim) applies.
	var skip bool
	if step > 0 {
		skip = lim < initV
	} else {
		skip = initV < lim
	}
	if skip {
		return true, nil
	}
	regs[a].setFloat(lim)
	regs[a+1].setFloat(step)
	regs[a+2].setFloat(initV)
	return false, nil
}

//go:noinline
func (s *State) coldOp(th *Thread, ev *frameEnv, ipc int, w bytecode.Instruction, regs *[256]Value, entryDepth int) (coldAction, int, error) {
	th.highStack = th.stackSize()
	th.highFrames = th.framesLen()
	act, newPC, err := s.coldOpImpl(th, ev, ipc, w, regs, entryDepth)
	if err == nil && s.abortErr != nil {
		err = s.abortErr
	}
	if err != nil {
		if s.handleError(th, entryDepth, err) {
			return coldReload, 0, nil
		}
		if uerr := th.uncaughtErr(s); uerr != nil {
			err = uerr
			th.setUncaughtErr(s, nil)
		}
		if !IsYieldError(err) && (th.callerRef == arena.NullRef || th.pcallDepth > 0) && th.nframe > ev.ci+1 {
			if !errors.Is(err, errCoroCloseSelf) && !isUncatchableErr(err) && th.hasNativeTBCAtFrame(s.arena, ev.ci+1) {
				xpIdx := s.outerXPCatchIdx(th, ev.ci+1)
				cres := th.closeAllSyncAtFrame(s, th.framesSlice(s.arena)[ev.ci+1].base, ev.ci+1, closeErr{val: errorToLuaValue(s, err), kind: errKindOf(err), set: true}, xpIdx)
				if s.abortErr != nil {
					err = s.abortErr
				} else if cres.raised {
					err = &LuaError{Val: cres.val, Kind: cres.kind, xpHandled: xpIdx >= 0 && cres.kind == ErrRun}
				}
			}
			th.abortNativeConts(s, ev.ci+1)
		}
		if s.abortErr != nil {
			return coldContinue, 0, s.abortErr
		}
		return coldContinue, 0, err
	}
	return act, newPC, nil
}

func (s *State) coldOpImpl(th *Thread, ev *frameEnv, ipc int, w bytecode.Instruction, regs *[256]Value, entryDepth int) (coldAction, int, error) {
	pc := ipc + 1
	a := uint8(w >> bytecode.PosA)
	op := bytecode.OpCode(w & 0x7f)

	switch op {
	case bytecode.OP_LOADKX:
		ax := ev.insns.at(pc).Ax()
		pc++
		regs[a] = ev.consts[ax]
		return coldContinue, pc, nil

	case bytecode.OP_SETTABUP:
		uv := s.closureUpval(ev.cl, int(a))
		tv := uv.Get(s)
		b := uint8(w >> bytecode.PosB)
		c := uint8(w >> bytecode.PosC)
		var val Value
		if w.K() {
			val = ev.consts[c]
		} else {
			val = regs[c]
		}
		if tv.IsTable() {
			t := s.asTable(tv)
			if OptimizeEnabled {
				ic := icAt(ev.bp.ic, ev.bp.icSlots[pc-1])
				if ic.setTabUpFast(s, t, val) {
					return coldContinue, pc, nil
				}
			}
			key := s.asString(ev.consts[b])
			if err := s.ensureLookupStrKeyHash(t, key); err != nil {
				return coldContinue, pc, err
			}
			if !t.RawGetStr(s, key).IsNil() || !t.hasMeta() || s.getTM(t.Metatable(s), TMNewIndex).IsNil() {
				t.RawSetStr(s, key, val)
				if err := s.ConsumeMemErr(); err != nil {
					return coldContinue, pc, err
				}
				if OptimizeEnabled && t.shapeRef == arena.NullRef && !t.isProto() && !val.IsNil() {
					if slot, ok := t.hashFindStrSlot(s, key); ok {
						icAt(ev.bp.ic, ev.bp.icSlots[pc-1]).setEnvSlotFor(s, t, int32(slot), !t.hasMeta())
					}
				}
				return coldContinue, pc, nil
			}
		}
		pushed, err := s.finishSetYieldable(th, ev, tv, ev.consts[b], val)
		if err != nil {
			return coldContinue, pc, err
		}
		if pushed {
			return coldReload, 0, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_NEWTABLE:
		vb := w.VB()
		vc := w.VC()
		nrec := 0
		if vb > 0 {
			nrec = 1 << (vb - 1)
		}
		nseq := vc
		if w.K() {
			nseq += ev.insns.at(pc).Ax() * (bytecode.MaxArgvC + 1)
		}
		pc++
		estBytes := tablePreallocBytes(int64(nseq), int64(nrec))
		if err := s.checkMem(estBytes); err != nil {
			return coldContinue, pc, err
		}
		t := s.NewTable(nseq, nrec)
		if err := s.ConsumeMemErr(); err != nil {
			return coldContinue, pc, err
		}
		if t == nil {
			return coldContinue, pc, s.memError()
		}
		regs[a] = TableValue(t)
		s.recordNewTableAlloc(estBytes, ev.base+int(a)+1)
		if s.abortErr != nil {
			return coldContinue, pc, s.abortErr
		}
		if s.gcNeedsCheck() {
			s.gcCheckStep(ev.base + int(a) + 1)
			if s.abortErr != nil {
				return coldContinue, pc, s.abortErr
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_ADDK, bytecode.OP_SUBK, bytecode.OP_MULK, bytecode.OP_DIVK:
		rb, kc := regs[uint8(w>>bytecode.PosB)], ev.consts[uint8(w>>bytecode.PosC)]
		if rb.IsNumber() && kc.IsNumber() {
			fb, _ := rb.toFloat()
			fc, _ := kc.toFloat()
			switch op {
			case bytecode.OP_ADDK:
				regs[a].setFloat(fb + fc)
			case bytecode.OP_SUBK:
				regs[a].setFloat(fb - fc)
			case bytecode.OP_MULK:
				regs[a].setFloat(fb * fc)
			case bytecode.OP_DIVK:
				regs[a].setFloat(fb / fc)
			}
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_ADD, bytecode.OP_SUB, bytecode.OP_MUL, bytecode.OP_DIV:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if rb.IsNumber() && rc.IsNumber() {
			fb, _ := rb.toFloat()
			fc, _ := rc.toFloat()
			switch op {
			case bytecode.OP_ADD:
				regs[a].setFloat(fb + fc)
			case bytecode.OP_SUB:
				regs[a].setFloat(fb - fc)
			case bytecode.OP_MUL:
				regs[a].setFloat(fb * fc)
			case bytecode.OP_DIV:
				regs[a].setFloat(fb / fc)
			}
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_MODK:
		rb, kc := regs[uint8(w>>bytecode.PosB)], ev.consts[uint8(w>>bytecode.PosC)]
		if BothInt(rb, kc) {
			r, err := IntMod(rb.intVal(), kc.intVal())
			if err != nil {
				return coldContinue, pc, err
			}
			regs[a].setInt(r)
			return coldContinue, pc + 1, nil
		}
		if rb.IsNumber() && kc.IsNumber() {
			fb, _ := rb.toFloat()
			fc, _ := kc.toFloat()
			regs[a].setFloat(FloatMod(fb, fc))
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_POWK:
		rb, kc := regs[uint8(w>>bytecode.PosB)], ev.consts[uint8(w>>bytecode.PosC)]
		if rb.IsNumber() && kc.IsNumber() {
			fb, _ := rb.toFloat()
			fc, _ := kc.toFloat()
			regs[a].setFloat(math.Pow(fb, fc))
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_IDIVK:
		rb, kc := regs[uint8(w>>bytecode.PosB)], ev.consts[uint8(w>>bytecode.PosC)]
		if BothInt(rb, kc) {
			r, err := IntDiv(rb.intVal(), kc.intVal())
			if err != nil {
				return coldContinue, pc, err
			}
			regs[a].setInt(r)
			return coldContinue, pc + 1, nil
		}
		if rb.IsNumber() && kc.IsNumber() {
			fb, _ := rb.toFloat()
			fc, _ := kc.toFloat()
			regs[a].setFloat(math.Floor(fb / fc))
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_BANDK:
		rb, kc := regs[uint8(w>>bytecode.PosB)], ev.consts[uint8(w>>bytecode.PosC)]
		if i1, ok := rb.toInt(); ok {
			regs[a].setInt(i1 & kc.intVal())
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_BORK:
		rb, kc := regs[uint8(w>>bytecode.PosB)], ev.consts[uint8(w>>bytecode.PosC)]
		if i1, ok := rb.toInt(); ok {
			regs[a].setInt(i1 | kc.intVal())
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_BXORK:
		rb, kc := regs[uint8(w>>bytecode.PosB)], ev.consts[uint8(w>>bytecode.PosC)]
		if i1, ok := rb.toInt(); ok {
			regs[a].setInt(i1 ^ kc.intVal())
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_SHLI:
		rb := regs[uint8(w>>bytecode.PosB)]
		if ib, ok := rb.toInt(); ok {
			regs[a].setInt(ShiftLeft(int64(w.SC()), ib))
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_SHRI:
		rb := regs[uint8(w>>bytecode.PosB)]
		if ib, ok := rb.toInt(); ok {
			regs[a].setInt(ShiftRight(ib, int64(w.SC())))
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_MOD:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if BothInt(rb, rc) {
			r, err := IntMod(rb.intVal(), rc.intVal())
			if err != nil {
				return coldContinue, pc, err
			}
			regs[a].setInt(r)
			return coldContinue, pc + 1, nil
		}
		if rb.IsNumber() && rc.IsNumber() {
			fb, _ := rb.toFloat()
			fc, _ := rc.toFloat()
			regs[a].setFloat(FloatMod(fb, fc))
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_POW:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if rb.IsNumber() && rc.IsNumber() {
			fb, _ := rb.toFloat()
			fc, _ := rc.toFloat()
			regs[a].setFloat(math.Pow(fb, fc))
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_IDIV:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if BothInt(rb, rc) {
			r, err := IntDiv(rb.intVal(), rc.intVal())
			if err != nil {
				return coldContinue, pc, err
			}
			regs[a].setInt(r)
			return coldContinue, pc + 1, nil
		}
		if rb.IsNumber() && rc.IsNumber() {
			fb, _ := rb.toFloat()
			fc, _ := rc.toFloat()
			regs[a].setFloat(math.Floor(fb / fc))
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_BAND:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if i1, ok := rb.toInt(); ok {
			if i2, ok := rc.toInt(); ok {
				regs[a].setInt(i1 & i2)
				return coldContinue, pc + 1, nil
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_BOR:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if i1, ok := rb.toInt(); ok {
			if i2, ok := rc.toInt(); ok {
				regs[a].setInt(i1 | i2)
				return coldContinue, pc + 1, nil
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_BXOR:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if i1, ok := rb.toInt(); ok {
			if i2, ok := rc.toInt(); ok {
				regs[a].setInt(i1 ^ i2)
				return coldContinue, pc + 1, nil
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_SHL:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if i1, ok := rb.toInt(); ok {
			if i2, ok := rc.toInt(); ok {
				regs[a].setInt(ShiftLeft(i1, i2))
				return coldContinue, pc + 1, nil
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_SHR:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if i1, ok := rb.toInt(); ok {
			if i2, ok := rc.toInt(); ok {
				regs[a].setInt(ShiftRight(i1, i2))
				return coldContinue, pc + 1, nil
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_BNOT:
		b := uint8(w >> bytecode.PosB)
		rb := regs[b]
		if ib, ok := rb.toInt(); ok {
			regs[a].setInt(^ib)
			return coldContinue, pc, nil
		}
		f := s.getTMByObj(rb, TMBnot)
		if f.IsNil() {
			if rb.IsFloat() {
				return coldContinue, pc, s.runErrorf("number%s has no integer representation", varInfo(ev.bp.proto, ipc, int(b)))
			}
			return coldContinue, pc, s.runErrorf("attempt to perform bitwise operation on a %s value%s", s.vmObjTypeName(rb), varInfo(ev.bp.proto, ipc, int(b)))
		}
		pushed, err := s.pushMetamethodFrame(th, ev, f, []Value{rb, rb}, finishSetReg, a, false)
		if err != nil {
			return coldContinue, pc, err
		}
		if pushed {
			return coldReload, 0, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_UNM:
		b := uint8(w >> bytecode.PosB)
		rb := regs[b]
		f := s.getTMByObj(rb, TMUnm)
		if f.IsNil() {
			return coldContinue, pc, s.runErrorf("attempt to perform arithmetic on a %s value%s", s.vmObjTypeName(rb), varInfo(ev.bp.proto, ipc, int(b)))
		}
		pushed, err := s.pushMetamethodFrame(th, ev, f, []Value{rb, rb}, finishSetReg, a, false)
		if err != nil {
			return coldContinue, pc, err
		}
		if pushed {
			return coldReload, 0, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_LEN:
		b := uint8(w >> bytecode.PosB)
		rb := regs[b]
		if rb.IsString() {
			regs[a].setInt(int64(s.strLen(s.asString(rb))))
			return coldContinue, pc, nil
		}
		tm := s.getTMByObj(rb, TMLen)
		if tm.IsNil() {
			if rb.IsTable() {
				regs[a].setInt(s.asTable(rb).Len(s))
				return coldContinue, pc, nil
			}
			return coldContinue, pc, s.runErrorf("attempt to get length of a %s value%s", s.vmObjTypeName(rb), varInfo(ev.bp.proto, ipc, int(b)))
		}
		pushed, err := s.pushMetamethodFrame(th, ev, tm, []Value{rb, rb}, finishSetReg, a, false)
		if err != nil {
			return coldContinue, pc, err
		}
		if pushed {
			return coldReload, 0, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_MMBIN:
		prev := ev.insns.at(ipc - 1)
		dst := uint8(prev >> bytecode.PosA)
		tm := TM(uint8(w >> bytecode.PosC))
		b := uint8(w >> bytecode.PosB)
		p1, p2 := regs[a], regs[b]
		f := s.getTMByObj(p1, tm)
		if f.IsNil() {
			f = s.getTMByObj(p2, tm)
		}
		if f.IsNil() {
			return coldContinue, pc, s.mmBinError(ev.bp.proto, ipc-1, tm, p1, p2, int(a), int(b))
		}
		pushed, err := s.pushMetamethodFrame(th, ev, f, []Value{p1, p2}, finishSetReg, dst, false)
		if err != nil {
			return coldContinue, pc, err
		}
		if pushed {
			return coldReload, 0, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_MMBINI:
		prev := ev.insns.at(ipc - 1)
		dst := uint8(prev >> bytecode.PosA)
		tm := TM(uint8(w >> bytecode.PosC))
		p1, p2 := regs[a], IntValue(int64(w.SB()))
		r1, r2 := int(a), -1
		if w.K() {
			p1, p2 = p2, p1
			r1, r2 = -1, int(a)
		}
		f := s.getTMByObj(p1, tm)
		if f.IsNil() {
			f = s.getTMByObj(p2, tm)
		}
		if f.IsNil() {
			return coldContinue, pc, s.mmBinError(ev.bp.proto, ipc-1, tm, p1, p2, r1, r2)
		}
		pushed, err := s.pushMetamethodFrame(th, ev, f, []Value{p1, p2}, finishSetReg, dst, false)
		if err != nil {
			return coldContinue, pc, err
		}
		if pushed {
			return coldReload, 0, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_MMBINK:
		prev := ev.insns.at(ipc - 1)
		dst := uint8(prev >> bytecode.PosA)
		tm := TM(uint8(w >> bytecode.PosC))
		p1, p2 := regs[a], ev.consts[uint8(w>>bytecode.PosB)]
		r1, r2 := int(a), -1
		if w.K() {
			p1, p2 = p2, p1
			r1, r2 = -1, int(a)
		}
		f := s.getTMByObj(p1, tm)
		if f.IsNil() {
			f = s.getTMByObj(p2, tm)
		}
		if f.IsNil() {
			return coldContinue, pc, s.mmBinError(ev.bp.proto, ipc-1, tm, p1, p2, r1, r2)
		}
		pushed, err := s.pushMetamethodFrame(th, ev, f, []Value{p1, p2}, finishSetReg, dst, false)
		if err != nil {
			return coldContinue, pc, err
		}
		if pushed {
			return coldReload, 0, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_CONCAT:
		b := int(uint8(w >> bytecode.PosB))
		pushed, err := s.concatYieldable(th, &th.framesSlice(s.arena)[ev.ci], ev.base+int(a), b, entryDepth)
		if err != nil {
			return coldContinue, pc, err
		}
		if pushed {
			return coldReload, 0, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_CLOSE:
		level := ev.base + int(a)
		th.closeUpvals(s, level)
		if th.hasTBCAtOrAbove(s.arena, level) {
			cf := &th.framesSlice(s.arena)[ev.ci]
			cf.dirty = true
			cf.closeLevel = int32(level)
			cf.closeEntry = int32(ev.ci + 1)
			cf.closeHasErr = false
			cf.closeResume = 0
			cont, err := s.resumeCloseTBC(th, cf, entryDepth)
			if err != nil {
				return coldContinue, pc, err
			}
			if !cont {
				return coldReload, 0, nil
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_TBC:
		if err := th.markTBC(s, ev.base+int(a)); err != nil {
			return coldContinue, pc, err
		}
		return coldContinue, pc, nil

	case bytecode.OP_TFORPREP:
		tmp := regs[a+3]
		regs[a+3] = regs[a+2]
		regs[a+2] = tmp
		if !tmp.isFalsy() {
			if err := th.markTBC(s, ev.base+int(a)+2); err != nil {
				return coldContinue, pc, err
			}
		}
		// Fuse OP_TFORPREP -> OP_TFORCALL -> OP_TFORLOOP without vmfetch (lvm.c:1862-1898, RC7).
		tforCallPC := pc + w.Bx()
		callW := ev.insns.at(tforCallPC)
		th.framesSlice(s.arena)[ev.ci].pc = tforCallPC + 1
		pushed, err := s.tforCallImpl(th, ev, a, int(uint8(callW>>bytecode.PosC)))
		if err != nil {
			return coldContinue, tforCallPC + 1, err
		}
		if pushed {
			return coldReload, 0, nil
		}
		return coldContinue, th.framesSlice(s.arena)[ev.ci].pc, nil

	case bytecode.OP_EQ:
		ra, rb := regs[a], regs[uint8(w>>bytecode.PosB)]
		eq, err := s.rawEqual(ra, rb)
		if err != nil {
			return coldContinue, pc, err
		}
		if eq {
			if true != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			return coldContinue, pc, nil
		}
		if (ra.IsTable() && rb.IsTable()) || (ra.IsUserdata() && rb.IsUserdata()) {
			tm := s.getTMByObj(ra, TMEq)
			if tm.IsNil() {
				tm = s.getTMByObj(rb, TMEq)
			}
			if !tm.IsNil() {
				pushed, err := s.pushMetamethodFrame(th, ev, tm, []Value{ra, rb}, finishCondJump, 0, w.K())
				if err != nil {
					return coldContinue, pc, err
				}
				if pushed {
					return coldReload, 0, nil
				}
				return coldContinue, th.framesSlice(s.arena)[ev.ci].pc, nil
			}
		}
		if false != w.K() {
			pc++
		} else {
			pc += 1 + ev.insns.at(pc).SJ()
		}
		return coldContinue, pc, nil

	case bytecode.OP_EQK:
		ra, rb := regs[a], ev.consts[uint8(w>>bytecode.PosB)]
		eq, err := s.rawEqual(ra, rb)
		if err != nil {
			return coldContinue, pc, err
		}
		if eq != w.K() {
			pc++
		} else {
			pc += 1 + ev.insns.at(pc).SJ()
		}
		return coldContinue, pc, nil

	case bytecode.OP_LT:
		ra, rb := regs[a], regs[uint8(w>>bytecode.PosB)]
		if ra.IsString() && rb.IsString() {
			cmp, err := s.compareStrings(s.asString(ra), s.asString(rb))
			if err != nil {
				return coldContinue, pc, err
			}
			cond := cmp < 0
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			return coldContinue, pc, nil
		}
		if ra.isInt() && rb.IsFloat() {
			cond := LTIntFloat(ra.intVal(), rb.floatVal())
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			return coldContinue, pc, nil
		}
		if ra.IsFloat() && rb.isInt() {
			cond := LTFloatInt(ra.floatVal(), rb.intVal())
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			return coldContinue, pc, nil
		}
		tm := s.getTMByObj(ra, TMLt)
		if tm.IsNil() {
			tm = s.getTMByObj(rb, TMLt)
		}
		if tm.IsNil() {
			return coldContinue, pc, s.compareError(ra, rb)
		}
		pushed, err := s.pushMetamethodFrame(th, ev, tm, []Value{ra, rb}, finishCondJump, 0, w.K())
		if err != nil {
			return coldContinue, pc, err
		}
		if pushed {
			return coldReload, 0, nil
		}
		return coldContinue, th.framesSlice(s.arena)[ev.ci].pc, nil

	case bytecode.OP_LE:
		ra, rb := regs[a], regs[uint8(w>>bytecode.PosB)]
		if ra.IsString() && rb.IsString() {
			cmp, err := s.compareStrings(s.asString(ra), s.asString(rb))
			if err != nil {
				return coldContinue, pc, err
			}
			cond := cmp <= 0
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			return coldContinue, pc, nil
		}
		if ra.isInt() && rb.IsFloat() {
			cond := LEIntFloat(ra.intVal(), rb.floatVal())
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			return coldContinue, pc, nil
		}
		if ra.IsFloat() && rb.isInt() {
			cond := LEFloatInt(ra.floatVal(), rb.intVal())
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			return coldContinue, pc, nil
		}
		tm := s.getTMByObj(ra, TMLe)
		if tm.IsNil() {
			tm = s.getTMByObj(rb, TMLe)
		}
		if tm.IsNil() {
			return coldContinue, pc, s.compareError(ra, rb)
		}
		pushed, err := s.pushMetamethodFrame(th, ev, tm, []Value{ra, rb}, finishCondJump, 0, w.K())
		if err != nil {
			return coldContinue, pc, err
		}
		if pushed {
			return coldReload, 0, nil
		}
		return coldContinue, th.framesSlice(s.arena)[ev.ci].pc, nil

	case bytecode.OP_LTI, bytecode.OP_LEI, bytecode.OP_GTI, bytecode.OP_GEI:
		ra := regs[a]
		im := IntValue(int64(w.SB()))
		if w.C() != 0 {
			im = FloatValue(float64(w.SB()))
		}
		var p1, p2 Value
		var event TM
		switch op {
		case bytecode.OP_LTI:
			p1, p2, event = ra, im, TMLt
		case bytecode.OP_LEI:
			p1, p2, event = ra, im, TMLe
		case bytecode.OP_GTI:
			p1, p2, event = im, ra, TMLt
		case bytecode.OP_GEI:
			p1, p2, event = im, ra, TMLe
		}
		tm := s.getTMByObj(p1, event)
		if tm.IsNil() {
			tm = s.getTMByObj(p2, event)
		}
		if tm.IsNil() {
			return coldContinue, pc, s.compareError(p1, p2)
		}
		pushed, err := s.pushMetamethodFrame(th, ev, tm, []Value{p1, p2}, finishCondJump, 0, w.K())
		if err != nil {
			return coldContinue, pc, err
		}
		if pushed {
			return coldReload, 0, nil
		}
		return coldContinue, th.framesSlice(s.arena)[ev.ci].pc, nil

	case bytecode.OP_TAILCALL:
		b := int(uint8(w >> bytecode.PosB))
		nargs := b - 1
		if b == 0 {
			nargs = max(0, th.top-(ev.base+int(a)+1))
		}
		if w.K() {
			th.closeUpvals(s, ev.base)
		}
		cf := &th.framesSlice(s.arena)[ev.ci]
		funcIdx := cf.funcIdx
		srcStart := ev.base + int(a)
		fn := th.stackSlice(s.arena)[srcStart]
		// Resolve __call metamethod chain IN-PLACE (max 15 hops per Lua 5.5) so tail calls stay O(1) stack!
		extraDepth := uint8(0)
		if !fn.isClosure() && !fn.isNative() {
			for depth := 1; depth <= 16; depth++ {
				tm := s.getTMByObj(fn, TMCall)
				if tm.IsNil() {
					return coldContinue, pc, s.callError(ev.bp.proto, ipc, fn, int(a))
				}
				if depth > 15 {
					return coldContinue, pc, s.runError("'__call' chain too long")
				}
				if err := s.ensureStackWithRoots(th, srcStart+nargs+4, tm, nil); err != nil {
					return coldContinue, pc, err
				}
				st := th.stackSlice(s.arena)
				copy(st[srcStart+2:srcStart+2+nargs], st[srcStart+1:srcStart+1+nargs])
				st[srcStart+1] = fn
				st[srcStart] = tm
				nargs++
				if end := srcStart + 1 + nargs; th.top < end {
					th.top = end
				}
				fn = tm
				extraDepth = uint8(depth)
				if fn.isClosure() || fn.isNative() {
					break
				}
			}
		}
		if fn.isClosure() {
			callee := s.asClosure(fn)
			p := s.boundProtoOf(callee).proto
			if err := th.ensureStack(s, funcIdx+1+max(nargs, int(p.MaxStackSize))+int(p.NumParams)+8); err != nil {
				return coldContinue, pc, err
			}
			st := th.stackSlice(s.arena)
			copy(st[funcIdx:funcIdx+1+nargs], st[srcStart:srcStart+1+nargs])
			newBase := funcIdx + 1
			if p.IsVararg() {
				th.top = newBase + nargs
			} else {
				nparams := int(p.NumParams)
				if nargs < nparams {
					fillNil(st[newBase+nargs : newBase+nparams])
				}
				if int(p.MaxStackSize) > nparams {
					fillNil(st[newBase+nparams : newBase+int(p.MaxStackSize)])
				}
				th.top = newBase + int(p.MaxStackSize)
			}
			cf = &th.framesSlice(s.arena)[ev.ci]
			s.setFrameClosure(cf, callee)
			cf.base = newBase
			cf.pc = 0
			cf.dirty = true
			cf.nextraargs = 0
			s.setFrameVarargTab(cf, nil)
			cf.isTailCall = true
			cf.extraArgs = extraDepth
			cf.oldPC = -1
			if th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook {
				cf.ftransfer = 1
				cf.ntransfer = uint16(p.NumParams)
				if !(p.IsVararg() && len(p.Code) > 0 && p.Code[0].Op() == bytecode.OP_VARARGPREP) {
					if herr := s.fireHook(th, HookTailCall, -1); herr != nil {
						return coldContinue, pc, herr
					}
				}
			}
			return coldReload, 0, nil
		}
		// Tailcall to native (check yieldable pcall/xpcall/dofile/pairs and coroutine.yield!)
		nf := s.asNative(fn)
		st := th.stackSlice(s.arena)
		if nf.Intrinsic == intrDoFile && extraDepth == 0 && (nargs == 0 || st[srcStart+1].IsNil() || st[srcStart+1].IsString() || st[srcStart+1].IsNumber()) {
			nres := th.framesSlice(s.arena)[ev.ci].nresults
			th.top = srcStart + 1 + nargs
			loaded, lerr := nativeLoadFile(s, dofileArgs(st[srcStart+1:srcStart+1+nargs]))
			if lerr != nil {
				return coldContinue, pc, lerr
			}
			if len(loaded) == 0 || loaded[0].IsNil() {
				if len(loaded) > 1 {
					return coldContinue, pc, &LuaError{Val: loaded[1], Kind: ErrRun}
				}
				return coldContinue, pc, s.auxError("dofile failed")
			}
			th.stackSlice(s.arena)[funcIdx] = loaded[0]
			th.popTopFrame(s)
			cl := s.asClosure(loaded[0])
			if err := th.pushLuaFrame(s, cl, funcIdx, 0, nres); err != nil {
				return coldContinue, pc, err
			}
			if herr := s.fireLuaCallHook(th, cl, 0); herr != nil {
				return coldContinue, pc, herr
			}
			return coldReload, 0, nil
		}
		nextIsMatchingRet := pc < len(ev.bp.proto.Code) &&
			ev.bp.proto.Code[pc].Op() == bytecode.OP_RETURN &&
			ev.bp.proto.Code[pc].A() == int(a) &&
			ev.bp.proto.Code[pc].B() == 0
		if nf.Intrinsic == intrPCall || nf.Intrinsic == intrXPCall || nf.Intrinsic == intrPairs {
			callerCF := &th.framesSlice(s.arena)[ev.ci]
			callerCF.pc = pc
			callerCF.dirty = true
			if !nextIsMatchingRet {
				callerCF.finish = finishTailReturn
				callerCF.oldTop = srcStart
			}
			if handled, pushed, ierr := s.tryDispatchYieldableIntrinsic(th, ev.ci, srcStart, nargs, -1, extraDepth, entryDepth); handled {
				if ierr != nil {
					if !IsYieldError(ierr) && !nextIsMatchingRet && ev.ci < th.nframe {
						th.framesSlice(s.arena)[ev.ci].finish = finishNone
					}
					return coldContinue, pc, ierr
				}
				if pushed {
					return coldReload, 0, nil
				}
				if !nextIsMatchingRet && ev.ci < th.nframe {
					th.framesSlice(s.arena)[ev.ci].finish = finishNone
				}
				// Synchronous intrinsic return: complete caller's return inline matching lvm.c:1762-1767.
				got := max(0, th.top-srcStart)
				var res []Value
				if got > 0 {
					res = make([]Value, got)
					copy(res, th.stackSlice(s.arena)[srcStart:srcStart+got])
				}
				if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
					callerCF = &th.framesSlice(s.arena)[ev.ci]
					callerCF.dirty = true
					callerCF.ftransfer = uint16(srcStart - callerCF.base + 1)
					callerCF.ntransfer = uint16(len(res))
					if herr := s.fireHook(th, HookReturn, -1); herr != nil {
						return coldContinue, pc, herr
					}
					if len(res) > 0 {
						copy(res, th.stackSlice(s.arena)[srcStart:srcStart+len(res)])
					}
				}
				nres := th.framesSlice(s.arena)[ev.ci].nresults
				if err := th.placeResults(s, funcIdx, res, nres); err != nil {
					return coldContinue, pc, err
				}
				th.popTopFrame(s)
				s.syncCallerOldPC(th)
				if nres >= 0 && th.nframe > entryDepth {
					s.restoreCallerTop(th, th.framesSlice(s.arena))
				}
				if s.gcNeedsCheck() {
					s.gcCheckStep(th.top)
					if s.abortErr != nil {
						return coldContinue, pc, s.abortErr
					}
				}
				if th.nframe <= entryDepth {
					return coldReturn, 0, nil
				}
				return coldReload, 0, nil
			}
			if !nextIsMatchingRet {
				th.framesSlice(s.arena)[ev.ci].finish = finishNone
			}
		}
		nres := th.framesSlice(s.arena)[ev.ci].nresults
		th.top = srcStart + 1 + nargs
		hookedNative := th.hookMask != 0 && th.hookMask&(HookMaskCall|HookMaskRet) != 0 && !th.inHook && !th.suppressHook
		pushedFrame := hookedNative || nf.FastFn == nil || extraDepth > 0 || (fn.isDynNative() && s.asArenaNative(fn).numUpvals > 0)
		var nativeCI int
		if pushedFrame {
			if err := th.ensureFrameCap(s, th.nframe+1, maxFrames+128); err != nil {
				return coldContinue, pc, err
			}
			nativeCI = th.nframe
			th.framesSlice(s.arena)[nativeCI] = callFrame{
				kind:      frameNative,
				base:      srcStart + 1,
				funcIdx:   srcStart,
				nresults:  -1,
				nativeFn:  fn,
				extraArgs: extraDepth,
				dirty:     true,
			}
			th.nframe++
			th.noteFrame(th.nframe)
			if hookedNative && th.hookMask&HookMaskCall != 0 {
				nfCF := &th.framesSlice(s.arena)[nativeCI]
				nfCF.ftransfer = 1
				nfCF.ntransfer = uint16(nargs)
				if herr := s.fireHook(th, HookCall, -1); herr != nil {
					return coldContinue, pc, herr
				}
			}
		}
		args := make([]Value, nargs)
		copy(args, th.stackSlice(s.arena)[srcStart+1:srcStart+1+nargs])
		th.nativeArgsDepth++
		var res []Value
		var err error
		if !pushedFrame {
			prevFast := s.fastCall
			s.fastCall = fastCallState{fn: fn, nframe: th.nframe, thread: th.self, active: true}
			res, err = nf.callMulti(s, args)
			s.fastCall = prevFast
		} else {
			res, err = nf.callMulti(s, args)
		}
		res = th.finishNativeArgs(s, res)
		if !pushedFrame && th.nframe > ev.ci+1 {
			if ef := &th.framesSlice(s.arena)[ev.ci+1]; ef.kind == frameNative && ef.contFlags&contFlagEphemeral != 0 {
				nativeCI = ev.ci + 1
				ef.base = srcStart + 1
				ef.funcIdx = srcStart
				ef.nresults = -1
				ef.nativeFn = fn
				ef.extraArgs = extraDepth
				ef.contFlags &^= contFlagEphemeral
				ef.dirty = true
				pushedFrame = true
			}
		}
		if err != nil {
			if IsYieldError(err) {
				// Keep the caller Lua frame AND real native frame alive across the yielding C tail call
				// (matching Lua 5.5 lvm.c OP_TAILCALL + luaD_pretailcall).
				callerCF := &th.framesSlice(s.arena)[ev.ci]
				callerCF.pc = pc
				callerCF.dirty = true
				if !nextIsMatchingRet {
					callerCF.finish = finishTailReturn
					callerCF.oldTop = srcStart
				}
				if pushedFrame {
					ef := &th.framesSlice(s.arena)[nativeCI]
					if !ef.hasActiveCont() {
						ef.contFlags |= contFlagYielded
						ef.dirty = true
						th.top = srcStart + 1 + nargs
					}
				} else {
					if ferr := th.ensureFrameCap(s, th.nframe+1, maxFrames+128); ferr != nil {
						return coldContinue, pc, ferr
					}
					th.framesSlice(s.arena)[th.nframe] = callFrame{
						kind:      frameNative,
						base:      srcStart + 1,
						funcIdx:   srcStart,
						nresults:  -1,
						nativeFn:  fn,
						extraArgs: extraDepth,
						contFlags: contFlagYielded,
						dirty:     true,
					}
					th.nframe++
					th.noteFrame(th.nframe)
					th.top = srcStart + 1 + nargs
				}
				return coldContinue, pc, errYieldSentinel
			}
			if !pushedFrame {
				var errRoot Value
				if le, ok := errors.AsType[*LuaError](err); ok {
					errRoot = le.Val
				}
				if ferr := s.ensureFrameCapWithRoots(th, th.nframe+1, maxFrames+128, errRoot, nil); ferr == nil {
					th.framesSlice(s.arena)[th.nframe] = callFrame{
						kind:      frameNative,
						base:      srcStart + 1,
						funcIdx:   srcStart,
						nresults:  -1,
						nativeFn:  fn,
						extraArgs: extraDepth,
						dirty:     true,
					}
					th.nframe++
					th.noteFrame(th.nframe)
				}
			}
			return coldContinue, pc, err
		}
		if pushedFrame && th.hasNativeTBCAtFrame(s.arena, nativeCI) {
			if th.nny == 0 {
				callerCF := &th.framesSlice(s.arena)[ev.ci]
				callerCF.pc = pc
				callerCF.dirty = true
				if !nextIsMatchingRet {
					callerCF.finish = finishTailReturn
					callerCF.oldTop = srcStart
				}
			}
			callSt, cerr := s.closeNativeFrameTBC(th, nativeCI, srcStart+1+nargs, entryDepth, res)
			if cerr != nil {
				return coldContinue, pc, cerr
			}
			if callSt != nativeCallSync {
				return coldReload, 0, nil
			}
		}
		if pushedFrame || (th.hookMask != 0 && th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook) {
			var hookErr error
			if pushedFrame {
				if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
					resStart := max(th.top, srcStart+1+nargs)
					if serr := s.ensureStackWithRoots(th, resStart+len(res)+4, NilValue(), res); serr != nil {
						hookErr = serr
					} else {
						copy(th.stackSlice(s.arena)[resStart:resStart+len(res)], res)
						if end := resStart + len(res); th.top < end {
							th.top = end
						}
						frames := th.framesSlice(s.arena)
						frames[nativeCI].ftransfer = uint16(resStart - (srcStart + 1) + 1)
						frames[nativeCI].ntransfer = uint16(len(res))
						hookErr = s.fireHook(th, HookReturn, -1)
						if hookErr == nil && len(res) > 0 {
							copy(res, th.stackSlice(s.arena)[resStart:resStart+len(res)])
						}
					}
				}
				th.popTopFrame(s)
				s.syncCallerOldPC(th)
			} else {
				resStart := max(th.top, srcStart+1+nargs)
				if ferr := s.ensureFrameCapWithRoots(th, th.nframe+1, maxFrames+128, NilValue(), res); ferr != nil {
					hookErr = ferr
				} else if serr := s.ensureStackWithRoots(th, resStart+len(res)+4, NilValue(), res); serr != nil {
					hookErr = serr
				} else {
					copy(th.stackSlice(s.arena)[resStart:resStart+len(res)], res)
					if end := resStart + len(res); th.top < end {
						th.top = end
					}
					th.framesSlice(s.arena)[th.nframe] = callFrame{
						kind:      frameNative,
						base:      srcStart + 1,
						funcIdx:   srcStart,
						nresults:  -1,
						nativeFn:  fn,
						extraArgs: extraDepth,
						ftransfer: uint16(resStart - (srcStart + 1) + 1),
						ntransfer: uint16(len(res)),
						dirty:     true,
					}
					th.nframe++
					th.noteFrame(th.nframe)
					hookErr = s.fireHook(th, HookReturn, -1)
					if hookErr == nil && len(res) > 0 {
						copy(res, th.stackSlice(s.arena)[resStart:resStart+len(res)])
					}
					th.popTopFrame(s)
					s.syncCallerOldPC(th)
				}
			}
			if hookErr != nil {
				return coldContinue, pc, hookErr
			}
		} else {
			s.syncCallerOldPC(th)
		}
		// Fire caller Lua frame's return hook before popping it (matching Lua 5.5 lvm.c OP_TAILCALL + OP_RETURN).
		if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
			if serr := s.ensureStackWithRoots(th, srcStart+len(res)+4, NilValue(), res); serr != nil {
				return coldContinue, pc, serr
			}
			copy(th.stackSlice(s.arena)[srcStart:srcStart+len(res)], res)
			if end := srcStart + len(res); th.top < end {
				th.top = end
			}
			callerCF := &th.framesSlice(s.arena)[ev.ci]
			callerCF.dirty = true
			callerCF.ftransfer = uint16(srcStart - callerCF.base + 1)
			callerCF.ntransfer = uint16(len(res))
			if herr := s.fireHook(th, HookReturn, -1); herr != nil {
				return coldContinue, pc, herr
			}
			if len(res) > 0 {
				copy(res, th.stackSlice(s.arena)[srcStart:srcStart+len(res)])
			}
		}
		if err := th.placeResults(s, funcIdx, res, nres); err != nil {
			return coldContinue, pc, err
		}
		th.popTopFrame(s)
		s.syncCallerOldPC(th)
		if nres >= 0 && th.nframe > entryDepth {
			s.restoreCallerTop(th, th.framesSlice(s.arena))
		}
		if s.gcNeedsCheck() {
			s.gcCheckStep(th.top)
			if s.abortErr != nil {
				return coldContinue, pc, s.abortErr
			}
		}
		if th.nframe <= entryDepth {
			return coldReturn, 0, nil
		}
		return coldReload, 0, nil

	case bytecode.OP_RETURN, bytecode.OP_RETURN0, bytecode.OP_RETURN1:
		var n int
		switch op {
		case bytecode.OP_RETURN0:
			n = 0
		case bytecode.OP_RETURN1:
			n = 1
		default:
			b := int(uint8(w >> bytecode.PosB))
			n = b - 1
			if n < 0 {
				n = max(0, th.top-(ev.base+int(a)))
			}
		}
		cf := &th.framesSlice(s.arena)[ev.ci]
		srcStart := ev.base + int(a)
		if srcStart+n > th.stackSize() {
			n = max(0, th.stackSize()-srcStart)
		}
		if op == bytecode.OP_RETURN && w.K() {
			th.closeUpvals(s, ev.base)
			if th.hasTBCAtOrAbove(s.arena, ev.base) {
				// Yieldable TBC close before completing return!
				// Protect multret return values above MaxStackSize while closing TBC variables.
				if srcStart+n > th.top {
					th.top = srcStart + n
				}
				cf.dirty = true
				cf.closeLevel = int32(ev.base)
				cf.closeEntry = int32(ev.ci + 1)
				cf.closeHasErr = false
				cf.closeResume = 1
				cf.closeRetSrc = int32(srcStart)
				cf.closeRetN = int32(n)
				cont, err := s.resumeCloseTBC(th, cf, entryDepth)
				if err != nil {
					return coldContinue, pc, err
				}
				if !cont {
					if th.nframe <= entryDepth {
						return coldReturn, 0, nil
					}
					return coldReload, 0, nil
				}
				cf = &th.framesSlice(s.arena)[ev.ci]
			}
		}
		if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
			cf.dirty = true
			cf.ftransfer = uint16(srcStart - cf.base + 1)
			cf.ntransfer = uint16(n)
			if herr := s.fireHook(th, HookReturn, -1); herr != nil {
				return coldContinue, pc, herr
			}
			cf = &th.framesSlice(s.arena)[ev.ci]
		}
		funcIdx := cf.funcIdx
		nres := cf.nresults
		if nres < 0 {
			if err := th.ensureStack(s, funcIdx+n+4); err != nil {
				return coldContinue, pc, err
			}
			th.popTopFrame(s)
			s.syncCallerOldPC(th)
			st := th.stackSlice(s.arena)
			copy(st[funcIdx:funcIdx+n], st[srcStart:srcStart+n])
			th.top = funcIdx + n
		} else {
			if err := th.ensureStack(s, funcIdx+nres+4); err != nil {
				return coldContinue, pc, err
			}
			th.popTopFrame(s)
			s.syncCallerOldPC(th)
			st := th.stackSlice(s.arena)
			cp := min(n, nres)
			copy(st[funcIdx:funcIdx+cp], st[srcStart:srcStart+cp])
			if cp < nres {
				fillNil(st[funcIdx+cp : funcIdx+nres])
			}
			th.top = funcIdx + nres
			if th.nframe > entryDepth {
				s.restoreCallerTop(th, th.framesSlice(s.arena))
			}
		}
		if th.nframe <= entryDepth {
			return coldReturn, 0, nil
		}
		return coldReload, 0, nil

	case bytecode.OP_SETLIST:
		n := w.VB()
		last := w.VC()
		if n == 0 {
			n = max(0, th.top-(ev.base+int(a))-1)
		}
		if w.K() {
			last += ev.insns.at(pc).Ax() * (bytecode.MaxArgvC + 1)
			pc++
		}
		if !regs[a].IsTable() {
			return coldContinue, pc, fmt.Errorf("invalid table in SETLIST")
		}
		if ev.base+int(a)+n >= th.stackSize() {
			n = max(0, th.stackSize()-1-(ev.base+int(a)))
		}
		t := s.asTable(regs[a])
		cancelFn := s.nativeCancelFunc()
		for i := 1; i <= n; i++ {
			if cancelFn != nil && (i&1023) == 0 {
				if cerr := cancelFn(); cerr != nil {
					return coldContinue, pc, cerr
				}
			}
			t.RawSetInt(s, int64(last+i), th.stackSlice(s.arena)[ev.base+int(a)+i])
			if s.memExceeded {
				s.memExceeded = false
				return coldContinue, pc, s.memError()
			}
		}
		if w.VB() == 0 {
			if end := ev.base + int(ev.bp.maxStack); th.top < end {
				th.top = end
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_CLOSURE:
		bx := w.Bx()
		cl, estBytes, err := s.newSubClosure(th, ev.bp, ev.cl, ev.base, bx)
		if err != nil {
			return coldContinue, pc, err
		}
		regs[a] = ClosureValue(cl)
		s.recordNewTableAlloc(estBytes, ev.base+int(a)+1)
		if s.abortErr != nil {
			return coldContinue, pc, s.abortErr
		}
		if s.gcNeedsCheck() {
			s.gcCheckStep(ev.base + int(a) + 1)
			if s.abortErr != nil {
				return coldContinue, pc, s.abortErr
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_VARARGPREP:
		cf := &th.framesSlice(s.arena)[ev.ci]
		p := ev.bp.proto
		nparams := int(p.NumParams)
		nactual := max(0, th.top-cf.base)
		if cf.base+nactual > th.stackSize() {
			nactual = max(0, th.stackSize()-cf.base)
		}
		if nactual < nparams {
			fillNil(th.stackSlice(s.arena)[cf.base+nactual : cf.base+nparams])
			nactual = nparams
		}
		nextra := nactual - nparams
		if p.Flag&bytecode.PFVarargTable != 0 {
			if err := s.checkMem(tablePreallocBytes(int64(nextra), 1)); err != nil {
				return coldContinue, pc, err
			}
			vt := s.NewTable(nextra, 1)
			if err := s.ConsumeMemErr(); err != nil {
				return coldContinue, pc, err
			}
			if vt == nil {
				return coldContinue, pc, s.memError()
			}
			cancelFn := s.nativeCancelFunc()
			for i := 0; i < nextra; i++ {
				if cancelFn != nil && (i&1023) == 1023 {
					if cerr := cancelFn(); cerr != nil {
						return coldContinue, pc, cerr
					}
				}
				vt.RawSetInt(s, int64(i+1), th.stackSlice(s.arena)[cf.base+nparams+i])
				if err := s.ConsumeMemErr(); err != nil {
					return coldContinue, pc, err
				}
			}
			vt.RawSetStr(s, s.intern.Intern("n"), IntValue(int64(nextra)))
			if err := s.ConsumeMemErr(); err != nil {
				return coldContinue, pc, err
			}
			if err := s.ensureStackWithRoots(th, cf.base+int(p.MaxStackSize)+8, TableValue(vt), nil); err != nil {
				return coldContinue, pc, err
			}
			st := th.stackSlice(s.arena)
			st[cf.base+nparams] = TableValue(vt)
			if int(p.MaxStackSize) > nparams+1 {
				fillNil(st[cf.base+nparams+1 : cf.base+int(p.MaxStackSize)])
			}
			cf = &th.framesSlice(s.arena)[ev.ci]
			cf.dirty = true
			s.setFrameVarargTab(cf, vt)
			cf.nextraargs = nextra
			th.top = cf.base + int(p.MaxStackSize)
			needReload := false
			if s.gcNeedsCheck() {
				s.gcCheckStep(th.top)
				if s.abortErr != nil {
					return coldContinue, pc, s.abortErr
				}
				needReload = true
			}
			if th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook {
				cf = &th.framesSlice(s.arena)[ev.ci]
				cf.pc = pc
				cf.oldPC = -1
				if cf.ftransfer == 0 {
					cf.ftransfer = 1
					cf.ntransfer = uint16(nparams)
				}
				evKind := HookCall
				if cf.isTailCall {
					evKind = HookTailCall
				}
				if herr := s.fireHook(th, evKind, -1); herr != nil {
					return coldContinue, pc, herr
				}
				needReload = true
			}
			if needReload {
				return coldReload, 0, nil
			}
			return coldContinue, pc, nil
		}
		if nextra > 0 {
			newBase := cf.base + nactual
			if err := th.ensureStack(s, newBase+int(p.MaxStackSize)+8); err != nil {
				return coldContinue, pc, err
			}
			st := th.stackSlice(s.arena)
			copy(st[newBase:newBase+nparams], st[cf.base:cf.base+nparams])
			// Clear vacated original fixed-argument slots so dead values are not pinned by GC (ltm.c:263-266).
			if nparams > 0 {
				fillNil(st[cf.base : cf.base+nparams])
			}
			if int(p.MaxStackSize) > nparams {
				fillNil(st[newBase+nparams : newBase+int(p.MaxStackSize)])
			}
			cf = &th.framesSlice(s.arena)[ev.ci]
			cf.dirty = true
			cf.base = newBase
			cf.nextraargs = nextra
			ev.base = newBase
			th.top = newBase + int(p.MaxStackSize)
		} else {
			if err := th.ensureStack(s, cf.base+int(p.MaxStackSize)+8); err != nil {
				return coldContinue, pc, err
			}
			if int(p.MaxStackSize) > nparams {
				fillNil(th.stackSlice(s.arena)[cf.base+nparams : cf.base+int(p.MaxStackSize)])
			}
			cf = &th.framesSlice(s.arena)[ev.ci]
			cf.nextraargs = 0
			th.top = cf.base + int(p.MaxStackSize)
		}
		if th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook {
			cf = &th.framesSlice(s.arena)[ev.ci]
			cf.pc = pc
			cf.oldPC = -1
			if cf.ftransfer == 0 {
				cf.ftransfer = 1
				cf.ntransfer = uint16(nparams)
			}
			evKind := HookCall
			if cf.isTailCall {
				evKind = HookTailCall
			}
			if herr := s.fireHook(th, evKind, -1); herr != nil {
				return coldContinue, pc, herr
			}
			return coldReload, 0, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_VARARG:
		cf := &th.framesSlice(s.arena)[ev.ci]
		want := int(uint8(w>>bytecode.PosC)) - 1
		if w.K() {
			vtv := regs[uint8(w>>bytecode.PosB)]
			if !vtv.IsTable() {
				return coldContinue, pc, fmt.Errorf("vararg table expected")
			}
			vt := s.asTable(vtv)
			nv := vt.RawGetStr(s, s.intern.Intern("n"))
			if !nv.isInt() || nv.intVal() < 0 || nv.intVal() > math.MaxInt32/2 {
				return coldContinue, pc, fmt.Errorf("vararg table has no proper 'n'")
			}
			n := int(nv.intVal())
			open := want < 0
			if open {
				want = n
			}
			if ev.base+int(a)+want+4 > maxStackSlots {
				return coldContinue, pc, s.runError("stack overflow")
			}
			if err := th.ensureStack(s, ev.base+int(a)+want+4); err != nil {
				return coldContinue, pc, err
			}
			if open {
				th.top = ev.base + int(a) + want
			}
			cancelFn := s.nativeCancelFunc()
			st := th.stackSlice(s.arena)
			for i := 0; i < want; i++ {
				if cancelFn != nil && (i&1023) == 1023 {
					if cerr := cancelFn(); cerr != nil {
						return coldContinue, pc, cerr
					}
				}
				if i < n {
					st[ev.base+int(a)+i] = vt.RawGetInt(s, int64(i+1))
				} else {
					st[ev.base+int(a)+i] = NilValue()
				}
			}
			return coldContinue, pc, nil
		}
		nextra := cf.nextraargs
		if cf.hasVarargTab() || ev.base < nextra {
			return coldContinue, pc, fmt.Errorf("invalid vararg frame")
		}
		open := want < 0
		if open {
			want = nextra
		}
		if err := th.ensureStack(s, ev.base+int(a)+want+4); err != nil {
			return coldContinue, pc, err
		}
		if open {
			th.top = ev.base + int(a) + want
		}
		extraStart := ev.base - nextra
		cancelFn := s.nativeCancelFunc()
		st := th.stackSlice(s.arena)
		for i := 0; i < want; i++ {
			if cancelFn != nil && (i&1023) == 1023 {
				if cerr := cancelFn(); cerr != nil {
					return coldContinue, pc, cerr
				}
			}
			if i < nextra {
				st[ev.base+int(a)+i] = st[extraStart+i]
			} else {
				st[ev.base+int(a)+i] = NilValue()
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_GETVARG:
		cf := &th.framesSlice(s.arena)[ev.ci]
		if cf.hasVarargTab() || ev.base < cf.nextraargs {
			return coldContinue, pc, fmt.Errorf("invalid vararg frame")
		}
		rc := regs[uint8(w>>bytecode.PosC)]
		if idx, ok := rc.toInt(); ok {
			if idx >= 1 && idx <= int64(cf.nextraargs) {
				regs[a] = th.stackSlice(s.arena)[ev.base-cf.nextraargs+int(idx)-1]
			} else {
				regs[a] = NilValue()
			}
		} else if rc.IsString() && s.strOf(rc) == "n" {
			regs[a] = IntValue(int64(cf.nextraargs))
		} else {
			regs[a] = NilValue()
		}
		return coldContinue, pc, nil

	case bytecode.OP_ERRNNIL:
		if !regs[a].IsNil() {
			bx := w.Bx()
			if bx > 0 && bx-1 < len(ev.consts) && ev.consts[bx-1].IsString() {
				return coldContinue, pc, fmt.Errorf("global '%s' already defined", s.strOf(ev.consts[bx-1]))
			}
			return coldContinue, pc, fmt.Errorf("global '?' already defined")
		}
		return coldContinue, pc, nil

	default:
		return coldContinue, pc, fmt.Errorf("unimplemented opcode %s (%d) at pc %d", bytecode.OpNames[op], op, ipc)
	}
}

func varInfo(p *bytecode.Proto, pc, reg int) string {
	if p == nil || reg < 0 || pc < 0 || pc >= len(p.Code) {
		return ""
	}
	name, kind := findObjectName(p, reg, pc)
	if kind == "" {
		return ""
	}
	return fmt.Sprintf(" (%s '%s')", kind, name)
}

// objTypeName returns Lua 5.5's human-readable type name for library arg errors
// (luaL_typeerror: honors mt.__name on any type first, then "light userdata").
func (s *State) objTypeName(v Value) string {
	if v.IsNone() {
		return "no value"
	}
	if mt := s.getMetatableOf(v); mt != nil {
		if nm := mt.RawGetGoString(s, "__name"); nm.IsString() {
			return s.strOf(nm)
		}
	}
	if v.isLightUD() {
		return "light userdata"
	}
	return v.TypeName()
}

// vmObjTypeName matches PUC-Rio ltm.c:91-100 (luaT_objtypename) for VM operator type errors:
// checks metatable __name ONLY on tables and full userdata; other types return v.TypeName() (RC24).
func (s *State) vmObjTypeName(v Value) string {
	if v.IsTable() || v.IsUserdata() {
		if mt := s.getMetatableOf(v); mt != nil {
			if nm := mt.RawGetGoString(s, "__name"); nm.IsString() {
				return s.strOf(nm)
			}
		}
	}
	return v.TypeName()
}

func (s *State) mmBinError(p *bytecode.Proto, pc int, tm TM, p1, p2 Value, r1, r2 int) error {
	bad := p1
	badReg := r1
	switch tm {
	case TMBand, TMBor, TMBxor, TMShl, TMShr, TMBnot:
		// Per Lua 5.5.1 ltm.c:156-160: report non-number operand BEFORE "no integer representation".
		if !p1.IsNumber() {
			return s.runErrorf("attempt to perform bitwise operation on a %s value%s", s.vmObjTypeName(p1), varInfo(p, pc, r1))
		}
		if tm != TMBnot && !p2.IsNumber() {
			return s.runErrorf("attempt to perform bitwise operation on a %s value%s", s.vmObjTypeName(p2), varInfo(p, pc, r2))
		}
		if _, ok := p1.toInt(); !ok {
			return s.runErrorf("number%s has no integer representation", varInfo(p, pc, r1))
		}
		if tm != TMBnot {
			if _, ok := p2.toInt(); !ok {
				return s.runErrorf("number%s has no integer representation", varInfo(p, pc, r2))
			}
		}
		return s.runErrorf("attempt to perform bitwise operation on a %s value%s", s.vmObjTypeName(bad), varInfo(p, pc, badReg))
	default:
		if p1.IsNumber() {
			bad = p2
			badReg = r2
		}
		return s.runErrorf("attempt to perform arithmetic on a %s value%s", s.vmObjTypeName(bad), varInfo(p, pc, badReg))
	}
}

func (s *State) compareError(a, b Value) error {
	t1, t2 := s.vmObjTypeName(a), s.vmObjTypeName(b)
	if t1 == t2 {
		return s.runErrorf("attempt to compare two %s values", t1)
	}
	return s.runErrorf("attempt to compare %s with %s", t1, t2)
}

func (s *State) lessThan(a, b Value) (bool, error) {
	if a.IsString() && b.IsString() {
		cmp, err := s.compareStrings(s.asString(a), s.asString(b))
		if err != nil {
			return false, err
		}
		return cmp < 0, nil
	}
	if BothInt(a, b) {
		return a.intVal() < b.intVal(), nil
	}
	if BothFloat(a, b) {
		return a.floatVal() < b.floatVal(), nil
	}
	if a.isInt() && b.IsFloat() {
		return LTIntFloat(a.intVal(), b.floatVal()), nil
	}
	if a.IsFloat() && b.isInt() {
		return LTFloatInt(a.floatVal(), b.intVal()), nil
	}
	tm := s.getTMByObj(a, TMLt)
	if tm.IsNil() {
		tm = s.getTMByObj(b, TMLt)
	}
	if tm.IsNil() {
		return false, s.compareError(a, b)
	}
	res, err := s.Call(tm, a, b)
	if err != nil {
		return false, err
	}
	return len(res) > 0 && !res[0].isFalsy(), nil
}

func (s *State) equalValues(a, b Value) (bool, error) {
	eq, err := s.rawEqual(a, b)
	if err != nil {
		return false, err
	}
	if eq {
		return true, nil
	}
	if (a.IsTable() && b.IsTable()) || (a.IsUserdata() && b.IsUserdata()) {
		tm := s.getTMByObj(a, TMEq)
		if tm.IsNil() {
			tm = s.getTMByObj(b, TMEq)
		}
		if !tm.IsNil() {
			res, err := s.Call(tm, a, b)
			if err != nil {
				return false, err
			}
			return len(res) > 0 && !res[0].isFalsy(), nil
		}
	}
	return false, nil
}

func (s *State) concatYieldable(th *Thread, cf *callFrame, start, n, entryDepth int) (bool, error) {
	if n <= 1 {
		return false, nil
	}
	allSimple := true
	totalLen := 0
	var numStrs []string
	st := th.stackSlice(s.arena)
	for i := 0; i < n; i++ {
		v := st[start+i]
		if v.IsString() {
			totalLen += len(s.strOf(v))
		} else if v.IsNumber() {
			ns := s.FormatValue(v)
			totalLen += len(ns)
			numStrs = append(numStrs, ns)
		} else {
			allSimple = false
			break
		}
	}
	if allSimple {
		if s.memCtrl {
			if err := s.checkMem(stringAllocBytes(int64(totalLen))); err != nil {
				return false, err
			}
			st = th.stackSlice(s.arena)
		}
		cancelFn := s.nativeCancelFunc()
		var sb strings.Builder
		if cancelFn == nil {
			sb.Grow(totalLen)
		} else {
			if totalLen > strCloneCancelChunk {
				if err := cancelFn(); err != nil {
					return false, err
				}
			}
			sb.Grow(min(totalLen, strCloneCancelChunk))
		}
		copyWork := 0
		ni := 0
		for i := 0; i < n; i++ {
			v := st[start+i]
			var part string
			if v.IsString() {
				part = s.strOf(v)
			} else {
				part = numStrs[ni]
				ni++
			}
			if err := writeStringWithCancel(&sb, part, cancelFn, &copyWork); err != nil {
				return false, err
			}
		}
		out := sb.String()
		ls, err := s.TryIntern(out)
		if err != nil {
			return false, err
		}
		th.stackSlice(s.arena)[start] = StringValue(ls)
		if s.gcNeedsCheck() {
			s.gcCheckStep(start + 1)
			if s.abortErr != nil {
				return false, s.abortErr
			}
		}
		return false, nil
	}
	return s.concatStep(th, cf, start, start+n-1, entryDepth)
}

func (s *State) concatStep(th *Thread, cf *callFrame, start, cur, entryDepth int) (bool, error) {
	cfIdx := th.nframe - 1
	cancelFn := s.nativeCancelFunc()
	for cur > start {
		st := th.stackSlice(s.arena)
		lhs := st[cur-1]
		rhs := st[cur]
		if (lhs.IsString() || lhs.IsNumber()) && (rhs.IsString() || rhs.IsNumber()) {
			ls, rs := s.FormatValue(lhs), s.FormatValue(rhs)
			totalLen := len(ls) + len(rs)
			if s.memCtrl {
				if err := s.checkMem(stringAllocBytes(int64(totalLen))); err != nil {
					return false, err
				}
			}
			var joined string
			if cancelFn != nil && totalLen > strCloneCancelChunk {
				var sb strings.Builder
				work := 0
				if err := writeStringWithCancel(&sb, ls, cancelFn, &work); err != nil {
					return false, err
				}
				if err := writeStringWithCancel(&sb, rs, cancelFn, &work); err != nil {
					return false, err
				}
				joined = sb.String()
			} else {
				joined = ls + rs
			}
			interned, err := s.TryIntern(joined)
			if err != nil {
				return false, err
			}
			th.stackSlice(s.arena)[cur-1] = StringValue(interned)
			if s.gcNeedsCheck() {
				s.gcCheckStep(cur)
				if s.abortErr != nil {
					return false, s.abortErr
				}
			}
			cur--
			continue
		}
		tm := s.getTMByObj(lhs, TMConcat)
		if tm.IsNil() {
			tm = s.getTMByObj(rhs, TMConcat)
		}
		if tm.IsNil() {
			bad := lhs
			badIdx := cur - 1
			if lhs.IsString() || lhs.IsNumber() {
				bad = rhs
				badIdx = cur
			}
			cf = &th.framesSlice(s.arena)[cfIdx]
			var info string
			if cl := s.frameClosure(cf); cl != nil {
				info = varInfo(s.boundProtoOf(cl).proto, cf.pc-1, badIdx-cf.base)
			}
			return false, s.runErrorf("attempt to concatenate a %s value%s", s.vmObjTypeName(bad), info)
		}
		if cerr := s.checkNesting(s.nesting + int(th.cCallFrames) + 1); cerr != nil {
			return false, cerr
		}
		cargs := []Value{lhs, rhs}
		var extraDepth uint8
		if !tm.isClosure() && !tm.isNative() {
			curTM := tm
			for depth := 1; depth <= 16; depth++ {
				callTM := s.getTMByObj(curTM, TMCall)
				if callTM.IsNil() {
					if depth == 1 {
						return false, s.runErrorf("attempt to call a %s value (metamethod 'concat')", s.vmObjTypeName(curTM))
					}
					return false, s.runErrorf("attempt to call a %s value", s.vmObjTypeName(curTM))
				}
				if depth > 15 {
					return false, s.runError("'__call' chain too long")
				}
				nextArgs := make([]Value, 1+len(cargs))
				nextArgs[0] = curTM
				copy(nextArgs[1:], cargs)
				cargs = nextArgs
				curTM = callTM
				extraDepth = uint8(depth)
				if curTM.isClosure() || curTM.isNative() {
					break
				}
			}
			tm = curTM
		}
		cf = &th.framesSlice(s.arena)[cfIdx]
		slot := cf.base + int(s.boundProtoOf(s.frameClosure(cf)).proto.MaxStackSize)
		if th.top > slot {
			slot = th.top
		}
		if err := s.ensureStackWithRoots(th, slot+1+len(cargs)+8, tm, cargs); err != nil {
			return false, err
		}
		st = th.stackSlice(s.arena)
		st[slot] = tm
		copy(st[slot+1:slot+1+len(cargs)], cargs)
		th.top = slot + 1 + len(cargs)
		if tm.isClosure() {
			cf = &th.framesSlice(s.arena)[cfIdx]
			cf.dirty = true
			cf.oldTop = slot
			cf.finish = finishConcat
			cf.concatStart = int32(start)
			cf.concatIdx = int32(cur - 1)
			cl := s.asClosure(tm)
			if err := th.pushLuaFrame(s, cl, slot, len(cargs), 1); err != nil {
				fillNil(th.stackSlice(s.arena)[slot : slot+1+len(cargs)])
				th.top = slot
				th.framesSlice(s.arena)[cfIdx].finish = finishNone
				return false, err
			}
			th.framesSlice(s.arena)[th.nframe-1].extraArgs = extraDepth
			th.setFrameCCallCost(s.arena, th.nframe-1)
			if herr := s.fireLuaCallHook(th, cl, len(cargs)); herr != nil {
				return false, herr
			}
			return true, nil
		}
		if handled, pushed, ierr := s.tryDispatchYieldableIntrinsic(th, cfIdx, slot, len(cargs), 1, extraDepth, entryDepth); handled {
			if ierr != nil {
				if IsYieldError(ierr) {
					cf = &th.framesSlice(s.arena)[cfIdx]
					cf.dirty = true
					cf.oldTop = slot
					cf.finish = finishConcat
					cf.concatStart = int32(start)
					cf.concatIdx = int32(cur - 1)
					return false, errYieldSentinel
				}
				return false, ierr
			}
			if pushed {
				cf = &th.framesSlice(s.arena)[cfIdx]
				cf.dirty = true
				cf.oldTop = slot
				cf.finish = finishConcat
				cf.concatStart = int32(start)
				cf.concatIdx = int32(cur - 1)
				return true, nil
			}
			v := NilValue()
			if th.top > slot {
				v = th.stackSlice(s.arena)[slot]
			}
			th.top = slot
			th.stackSlice(s.arena)[cur-1] = v
			cur--
			continue
		}
		res, callSt, err := s.callNativeHooked(th, tm, nativeCallOpts{
			funcIdx:     slot,
			nargs:       len(cargs),
			extraDepth:  extraDepth,
			nresults:    1,
			entryDepth:  entryDepth,
			chargeCCall: true,
		})
		cf = &th.framesSlice(s.arena)[cfIdx]
		if IsYieldError(err) {
			cf.dirty = true
			cf.oldTop = slot
			cf.finish = finishConcat
			cf.concatStart = int32(start)
			cf.concatIdx = int32(cur - 1)
			return false, errYieldSentinel
		}
		if err != nil {
			return false, err
		}
		if callSt == nativeCallPushed {
			cf.dirty = true
			cf.oldTop = slot
			cf.finish = finishConcat
			cf.concatStart = int32(start)
			cf.concatIdx = int32(cur - 1)
			return true, nil
		}
		if callSt == nativeCallPlaced {
			th.stackSlice(s.arena)[cur-1] = th.stackSlice(s.arena)[slot]
		} else if len(res) > 0 {
			th.stackSlice(s.arena)[cur-1] = res[0]
		} else {
			th.stackSlice(s.arena)[cur-1] = NilValue()
		}
		th.top = slot
		if s.gcNeedsCheck() {
			s.gcCheckStep(cur)
			if s.abortErr != nil {
				return false, s.abortErr
			}
		}
		cur--
	}
	return false, nil
}
