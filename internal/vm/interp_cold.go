package vm

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/bytecode"
	"github.com/yuchanns/moelua/internal/compiler"
)

type coldAction uint8

const (
	coldContinue coldAction = iota
	coldReload
	coldReturn
)

func (s *State) catchSlow(th *Thread, ev *frameEnv, pushed bool, err error) (bool, error) {
	if err != nil {
		if s.collector == nil {
			return false, ErrStateClosed
		}
		if s.handleError(th, ev.entryDepth, err) {
			return true, nil
		}
		if s.collector == nil {
			return false, ErrStateClosed
		}
		if uerr := th.takeUncaughtErr(s); uerr != nil {
			err = uerr
		}
		if th.closeSelfPending {
			return false, errCoroCloseSelf
		}
		return false, err
	}
	return pushed, nil
}

// movePCallResults shifts [true, res...] from stack[boolSlot:boolSlot+total] to
// stack[funcIdx..] according to nres and returns the new th.top. Kept small so both
// prepareLuaFrame's fast path and finishPCallReturn inline it with zero memmove on cp<=3.
func movePCallResults(st []Value, funcIdx, boolSlot, total, nres int) int {
	cp := total
	if nres >= 0 {
		cp = min(total, nres)
	}
	if funcIdx != boolSlot {
		switch cp {
		case 0:
		case 1:
			st[funcIdx] = st[boolSlot]
		case 2:
			st[funcIdx] = st[boolSlot]
			st[funcIdx+1] = st[boolSlot+1]
		case 3:
			st[funcIdx] = st[boolSlot]
			st[funcIdx+1] = st[boolSlot+1]
			st[funcIdx+2] = st[boolSlot+2]
		default:
			copy(st[funcIdx:funcIdx+cp], st[boolSlot:boolSlot+cp])
		}
	}
	if nres < 0 {
		return funcIdx + total
	}
	if cp < nres {
		fillNil(st[funcIdx+cp : funcIdx+nres])
	}
	return funcIdx + nres
}

func (s *State) handlePrepareErr(th *Thread, entryDepth int, err error) (bool, error) {
	if err == errYieldSentinel || errors.Is(err, errYieldSentinel) {
		return false, errYieldSentinel
	}
	if s.handleError(th, entryDepth, err) {
		return true, nil
	}
	if uerr := th.takeUncaughtErr(s); uerr != nil {
		err = uerr
	}
	if th.closeSelfPending {
		return false, errCoroCloseSelf
	}
	return false, err
}

// prepareLuaFrame completes any pending non-Lua boundary frame (frameNative continuations,
// framePCall/frameXPCall) or yieldable continuation (finish != finishNone) at the top of th.frames.
// Outlined out of (*State).run so reloadFrame stays a single fast branch.
//
//go:noinline
func (s *State) prepareLuaFrame(th *Thread, entryDepth int) (bool, error) {
	frames := th.framesSlice(s.arena)
	for th.nframe > entryDepth {
		idx := th.nframe - 1
		cf := &frames[idx]
		if cf.finish == finishNone {
			if cf.kind == frameLua {
				return false, nil
			}
			if cf.kind == framePCall || cf.kind == frameXPCall {
				// Fast path: unhooked normal return from pcall/xpcall without extra call or memmove.
				if cf.topProtected || th.hookMask&HookMaskRet == 0 || th.inHook || th.suppressHook {
					funcIdx := cf.funcIdx
					nres := cf.nresults
					boolSlot := cf.pcallBoolSlot()
					got := max(0, th.top-(boolSlot+1))
					total := 1 + got
					need := funcIdx + nres
					if nres < 0 {
						need = funcIdx + total
					}
					if need <= th.stackLen-stackSlack {
						st := th.stackSlice(s.arena)
						if cf.topProtected {
							st[funcIdx] = BoolValue(true)
						}
						s.releaseFrameCallDepthSlot(th, cf)
						th.errFuncSlot = cf.prevErrFuncSlot
						th.nframe = idx
						th.top = movePCallResults(st, funcIdx, boolSlot, total, nres)
						s.syncCallerOldPC(th)
						if idx <= entryDepth {
							return true, nil
						}
						continue
					}
				}
			}
		}
		if cf.kind == frameNative && cf.finish != finishClose {
			var (
				done bool
				err  error
			)
			switch cf.finish {
			case finishPendingNative:
				done, err = s.runPendingNativeFrame(th, entryDepth)
			case finishHostCall, finishHostPCall:
				done, err = s.finishHostContReturn(th, entryDepth)
			default:
				done, err = s.finishNativeContReturn(th, entryDepth)
			}
			if err != nil {
				if caught, perr := s.handlePrepareErr(th, entryDepth, err); caught {
					frames = th.framesSlice(s.arena)
					continue
				} else {
					return false, perr
				}
			}
			if done {
				return true, nil
			}
			frames = th.framesSlice(s.arena)
			continue
		}
		if cf.finish != finishNone {
			cont, err := s.completeFinishOp(th, cf, entryDepth)
			if err != nil {
				if caught, perr := s.handlePrepareErr(th, entryDepth, err); caught {
					frames = th.framesSlice(s.arena)
					continue
				} else {
					return false, perr
				}
			}
			frames = th.framesSlice(s.arena)
			if !cont {
				continue
			}
			cf = &frames[th.nframe-1]
		}
		if cf.kind != frameLua {
			done, err := s.finishPCallReturn(th, entryDepth)
			if err != nil {
				if caught, perr := s.handlePrepareErr(th, entryDepth, err); caught {
					frames = th.framesSlice(s.arena)
					continue
				} else {
					return false, perr
				}
			}
			if done {
				return true, nil
			}
			frames = th.framesSlice(s.arena)
			continue
		}
		return false, nil
	}
	return true, nil
}

// finishNativeContReturn completes a real frameNative continuation (finishDoFile / finishPairs)
// whose child frame returned normally, firing HookReturn on the native frame before popping it.
//
//go:noinline
func (s *State) finishNativeContReturn(th *Thread, entryDepth int) (bool, error) {
	idx := th.nframe - 1
	cf := &th.framesSlice(s.arena)[idx]
	fk := cf.finish
	cf.finish = finishNone
	s.releaseFrameCallDepthSlot(th, cf)
	funcIdx := cf.funcIdx
	base := cf.base
	nres := cf.nresults
	childSlot := cf.oldTop
	var got int
	switch fk {
	case finishPairs:
		got = 4
		if err := th.ensureStack(s, childSlot+4+4); err != nil {
			return false, err
		}
		curGot := max(0, th.top-childSlot)
		if curGot < 4 {
			fillNil(th.stackSlice(s.arena)[childSlot+curGot : childSlot+4])
		}
		th.top = childSlot + 4
	default: // finishDoFile
		got = max(0, th.top-childSlot)
		th.top = childSlot + got
	}
	if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
		if err := th.ensureStack(s, childSlot+got+4); err != nil {
			return false, err
		}
		if herr := s.fireHookTransfer(th, HookReturn, -1, childSlot+got, childSlot-base+1, got); herr != nil {
			return false, herr
		}
	}
	if nres < 0 {
		if err := th.ensureStack(s, funcIdx+got+4); err != nil {
			return false, err
		}
		th.nframe--
		st := th.stackSlice(s.arena)
		if got > 0 && childSlot != funcIdx {
			copy(st[funcIdx:funcIdx+got], st[childSlot:childSlot+got])
		}
		th.top = funcIdx + got
	} else {
		if err := th.ensureStack(s, funcIdx+nres+4); err != nil {
			return false, err
		}
		oldTop := th.top
		th.nframe--
		st := th.stackSlice(s.arena)
		cp := min(got, nres)
		if cp > 0 && childSlot != funcIdx {
			copy(st[funcIdx:funcIdx+cp], st[childSlot:childSlot+cp])
		}
		if cp < nres {
			fillNil(st[funcIdx+cp : funcIdx+nres])
		}
		th.top = funcIdx + nres
		if end := min(oldTop, len(st)); th.top < end {
			fillNil(st[th.top:end])
		}
		s.restoreCallerLuaTop(th)
	}
	s.syncCallerOldPC(th)
	return th.nframe <= entryDepth, nil
}

// finishPCallReturn completes a protected call frame (framePCall / frameXPCall)
// whose callee returned normally, forwarding [true, res...] from the exact PUC-Rio
// stack layout (lbaselib.c:464-499) and exposing exact HookReturn transfer slots.
//
//go:noinline
func (s *State) finishPCallReturn(th *Thread, entryDepth int) (bool, error) {
	idx := th.nframe - 1
	cf := &th.framesSlice(s.arena)[idx]
	funcIdx := cf.funcIdx
	base := cf.base
	nres := cf.nresults
	topProtected := cf.topProtected
	boolSlot := cf.pcallBoolSlot()
	calleeStart := boolSlot + 1
	prevErrFunc := cf.prevErrFuncSlot
	got := max(0, th.top-calleeStart)
	// Release protected call's call-depth slots and restore L->errfunc BEFORE firing
	// HookReturn (matching ldo.c:1098 & lapi.c:lua_pcallk returning from ccall
	// before luaD_poscall invokes the return hook).
	s.releaseFrameCallDepthSlot(th, cf)
	th.errFuncSlot = prevErrFunc
	// Results sit contiguously at stack[boolSlot : boolSlot+1+got] = [true, res0, ...].
	total := 1 + got
	if !topProtected && th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
		// Flip to frameNative before HookReturn so an error raised by HookReturn escapes
		// to the outer frame while keeping pcall/xpcall visible on the traceback.
		cf.kind = frameNative
		if err := th.ensureStack(s, boolSlot+total); err != nil {
			return false, err
		}
		th.top = boolSlot + total
		if herr := s.fireHookTransfer(th, HookReturn, -1, th.top, boolSlot-base+1, total); herr != nil {
			return false, herr
		}
	}
	need := funcIdx + nres
	if nres < 0 {
		need = funcIdx + total
	}
	if need > th.stackLen-stackSlack {
		if err := th.ensureStack(s, need); err != nil {
			return false, err
		}
	}
	st := th.stackSlice(s.arena)
	if topProtected {
		st[funcIdx] = BoolValue(true)
	}
	th.nframe--
	th.top = movePCallResults(st, funcIdx, boolSlot, total, nres)
	s.syncCallerOldPC(th)
	return th.nframe <= entryDepth, nil
}

// finishPCallError finishes an error return from framePCall / frameXPCall after all
// TBC variables at/above calleeStart have been closed, matching lbaselib.c:465-469.
//
//go:noinline
func (s *State) finishPCallError(th *Thread, catchIdx int, errVal Value) error {
	cf := &th.framesSlice(s.arena)[catchIdx]
	base := cf.base
	calleeStart := cf.pcallCalleeStart()
	topProtected := cf.topProtected
	if err := s.ensureStackWithRoots(th, calleeStart+3, errVal, nil); err != nil {
		return err
	}
	st := th.stackSlice(s.arena)
	st[calleeStart] = errVal
	st[calleeStart+1] = BoolValue(false)
	st[calleeStart+2] = errVal
	th.top = calleeStart + 3
	th.noteStack(th.top)

	frames := th.framesSlice(s.arena)
	cf = &frames[catchIdx]
	s.releaseFrameCallDepthSlot(th, cf)
	th.errFuncSlot = cf.prevErrFuncSlot
	cf.closeResume = 0
	cf.closeStatus = closeOK
	cf.closeErr = NilValue()
	// Flip to frameNative before HookReturn so an error raised by HookReturn escapes
	// to the outer frame while keeping pcall/xpcall visible on the traceback.
	cf.kind = frameNative
	if !topProtected && th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
		if herr := s.fireHookTransfer(th, HookReturn, -1, th.top, calleeStart-base+2, 2); herr != nil {
			return herr
		}
		st = th.stackSlice(s.arena)
		frames = th.framesSlice(s.arena)
		cf = &frames[catchIdx]
	}
	out := [2]Value{st[calleeStart+1], st[calleeStart+2]}
	funcIdx := cf.funcIdx
	nres := cf.nresults
	th.nframe = catchIdx
	s.syncCallerOldPC(th)
	if err := th.placeResults(s, funcIdx, out[:], nres); err != nil {
		return err
	}
	if !topProtected && nres >= 0 && th.nframe > 0 {
		if caller := &frames[th.nframe-1]; caller.kind == frameLua && caller.clRef != arena.NullRef {
			th.top = caller.base + int(s.boundProtoOf(s.frameClosure(caller)).maxStack)
		}
	}
	th.shrinkStack(s)
	return nil
}

func errIsOnStack(err error) bool {
	le, ok := err.(*LuaError)
	return ok && le.onStack
}

// handleError unwinds th.frames inside the flat loop (ZERO Go panic/recover!),
// closing upvalues & <close> TBC vars, catching errors at framePCall/frameXPCall.
// Returns true if caught by pcall/xpcall (caller should goto reloadFrame).
//
//go:noinline
func (s *State) callXPCallHandler(th *Thread, msgh Value, errVal Value, errOnStack bool) (Value, closeStatus, error) {
	if s.nCcalls >= maxCCallsErrHandler {
		return StringValue(s.intern.fixedErrorString("error in error handling")), closeErrErr, nil
	}
	savedNCcalls := s.nCcalls
	defer func() { s.nCcalls = savedNCcalls }()
	prevErrH := th.inErrHandler
	th.inErrHandler = true
	defer func() {
		if s.collector != nil {
			th.inErrHandler = prevErrH
		}
	}()
	// Match PUC-Rio ldebug.c:840-848 (luaG_errormsg): call msgh right at the live
	// error position (L->top, or L->top - 1 when the error object already sits on the
	// active native frame), without inflating th.top to ci.top via luaFrameTop.
	base := th.top
	if th.nframe > 0 {
		frames := th.framesSlice(s.arena)
		cf := &frames[th.nframe-1]
		if errOnStack && cf.kind != frameLua && base > cf.base {
			base--
			th.top = base
		} else if base < cf.base {
			base = cf.base
		}
	}
	hres, herr := s.callOnThreadAt(th, base, msgh, []Value{errVal}, false)
	if s.collector == nil {
		return NilValue(), closeErrRun, ErrStateClosed
	}
	if herr != nil {
		if errors.Is(herr, errCoroCloseSelf) {
			return NilValue(), closeErrRun, herr
		}
		if isErrErr(herr) {
			return StringValue(s.intern.fixedErrorString("error in error handling")), closeErrErr, nil
		}
		if isMemError(herr) {
			return StringValue(s.intern.fixedErrorString("not enough memory")), closeErrMem, nil
		}
		if le, ok := herr.(*LuaError); ok && le.xpHandled {
			return s.normalizeErrVal(le.Val), closeErrRun, nil
		}
		// Fallback if a non-xpHandled error escaped callOnThreadMode: re-enter at +1 call-depth level
		// unless converting the error itself failed with LUA_ERRMEM.
		conv := s.convertRuntimeError(th, herr, false)
		if s.collector == nil {
			return NilValue(), closeErrRun, ErrStateClosed
		}
		if th.closeSelfPending {
			return NilValue(), closeErrRun, errCoroCloseSelf
		}
		if conv.status == closeErrMem {
			return conv.val, closeErrMem, nil
		}
		s.nCcalls++
		return s.callXPCallHandler(th, msgh, conv.val, errIsOnStack(herr))
	}
	if len(hres) == 0 || hres[0].IsNil() {
		return StringValue(s.intern.fixedErrorString("<no error object>")), closeErrRun, nil
	}
	return hres[0], closeErrRun, nil
}

func (s *State) normalizeErrVal(v Value) Value {
	if v.IsNil() {
		return StringValue(s.intern.fixedErrorString("<no error object>"))
	}
	return v
}

type runtimeErrVal struct {
	val      Value
	status   closeStatus
	modified bool
}

func (s *State) addLuaFrameLineInfo(cf *callFrame, msg string) (string, bool, error) {
	prefix, ok := s.luaFrameLinePrefix(cf)
	if !ok {
		return msg, false, nil
	}
	joined, jerr := s.joinStrings(prefix, msg)
	if jerr != nil {
		return "", true, jerr
	}
	return joined, true, nil
}

// luaGRunError implements PUC-Rio ldebug.c:857-870 (luaG_runerror): prepends
// source:line ONLY when the active frame L->ci is a Lua frame (never walking
// past a C/native frame such as pairs/pcall/xpcall).
func (s *State) luaGRunError(th *Thread, msg string) error {
	if th != nil && th.nframe > 0 {
		cf := &th.framesSlice(s.arena)[th.nframe-1]
		if cf.kind == frameLua {
			joined, _, jerr := s.addLuaFrameLineInfo(cf, msg)
			if jerr != nil {
				return s.memError()
			}
			msg = joined
		}
	}
	ls, err := s.InternKey(msg)
	if err != nil {
		return s.memError()
	}
	sv := StringValue(ls)
	if gerr := s.gcCheckWithVal(sv); gerr != nil {
		return gerr
	}
	return &LuaError{Val: sv}
}

// pushFormatVarInfo mirrors PUC-Rio ldebug.c:715-721 (formatvarinfo): formats
// " (kind 'name')" (truncating name at NUL per C %s) and pushes the Lua string
// onto th.top so debug.getlocal sees the live temporary slot left before luaG_runerror.
func (s *State) pushFormatVarInfo(th *Thread, kind, name string) string {
	if kind == "" {
		return ""
	}
	info := fmt.Sprintf(" (%s '%s')", kind, cStringPrefix(name))
	if th != nil {
		if ls, err := s.InternKey(info); err == nil {
			top := th.top
			if top >= th.stackLen {
				_ = s.ensureStackWithRoots(th, top+1, StringValue(ls), nil)
			}
			if st := th.stackSlice(s.arena); top < len(st) {
				st[top] = StringValue(ls)
				th.top = top + 1
				th.noteStack(th.top)
			}
		}
	}
	return info
}

func (s *State) pushVarInfo(th *Thread, p *bytecode.Proto, pc, reg int) string {
	if p == nil || reg < 0 || pc < 0 || pc >= len(p.Code) {
		return ""
	}
	name, kind := findObjectName(p, reg, pc)
	return s.pushFormatVarInfo(th, kind, name)
}

// callValueError implements PUC-Rio ldebug.c:767-773 (luaG_callerror) -> luaG_runerror:
// inspects the active frame L->ci for call context (hook / __gc / Lua instruction /
// register name), pushes any non-empty varinfo string onto th.top, formats with
// vmObjTypeName (luaT_objtypename), and adds source:line only for Lua frames.
func (s *State) callValueError(th *Thread, funcIdx int, fn Value) error {
	var kind, name string
	if th != nil {
		if th.nframe > 0 {
			cf := &th.framesSlice(s.arena)[th.nframe-1]
			if cf.isHooked {
				kind, name = "hook", "?"
			} else if cf.isFinalizer {
				kind, name = "metamethod", "__gc"
			} else if cf.kind == frameLua {
				name, kind = s.funcNameFromCallerFrame(cf)
				if kind == "" {
					if cl := s.frameClosure(cf); cl != nil {
						p := s.boundProtoOf(cl).proto
						reg := funcIdx - cf.base
						if reg >= 0 && reg < int(p.MaxStackSize) {
							name, kind = findObjectName(p, reg, cf.pc-1)
						}
					}
				}
			}
		} else if th.baseFinalizer {
			kind, name = "metamethod", "__gc"
		}
	}
	extra := s.pushFormatVarInfo(th, kind, name)
	return s.luaGRunError(th, fmt.Sprintf("attempt to call a %s value%s", s.vmObjTypeName(fn), extra))
}

// resolveCallChainOnStack resolves a non-callable value at th.stack[funcIdx]
// (with nargs arguments in stack[funcIdx+1 : funcIdx+1+nargs]) in-place on
// th.stack, matching PUC-Rio ldo.c:525-540 (tryfuncTM) + ldo.c:742-746.
// Each __call link immediately shifts [funcIdx .. funcIdx+nargs] up by 1, writes
// the metamethod at funcIdx, and advances th.top so live temporary slots and GC
// references remain exact if a later link is uncallable or the chain overflows.
func (s *State) resolveCallChainOnStack(th *Thread, funcIdx, nargs int) (Value, int, uint8, error) {
	fn := th.stackSlice(s.arena)[funcIdx]
	var extraDepth uint8
	for depth := 1; ; depth++ {
		tm := s.getTMByObj(fn, TMCall)
		if tm.IsNil() {
			return NilValue(), nargs, extraDepth, s.callValueError(th, funcIdx, fn)
		}
		if err := s.ensureStackWithRoots(th, funcIdx+1+nargs+1, tm, nil); err != nil {
			return NilValue(), nargs, extraDepth, err
		}
		st := th.stackSlice(s.arena)
		copy(st[funcIdx+2:funcIdx+2+nargs], st[funcIdx+1:funcIdx+1+nargs])
		st[funcIdx+1] = fn
		st[funcIdx] = tm
		nargs++
		th.top = funcIdx + 1 + nargs
		th.noteStack(th.top)
		if depth > 15 {
			return NilValue(), nargs, extraDepth, s.luaGRunError(th, "'__call' chain too long")
		}
		fn = tm
		extraDepth = uint8(depth)
		if fn.IsClosure() || fn.IsNative() {
			return fn, nargs, extraDepth, nil
		}
	}
}

func (s *State) convertRuntimeError(th *Thread, err error, normalize bool) runtimeErrVal {
	if err == nil {
		return runtimeErrVal{val: NilValue(), status: closeOK}
	}
	if le, ok := err.(*LuaError); ok {
		if le.kind == ErrorMemory {
			return runtimeErrVal{
				val:    StringValue(s.intern.fixedErrorString("not enough memory")),
				status: closeErrMem,
			}
		}
		v := le.Val
		if normalize {
			v = s.normalizeErrVal(v)
		}
		return runtimeErrVal{val: v, status: closeStatusFromErr(err)}
	}
	msg := err.Error()
	modified := false
	// Prepend Lua file:line: prefix for runtime VM errors (matching ldebug.c:luaG_addinfo / lauxlib.c:luaL_where(1)).
	// Do NOT walk past framePCall/frameXPCall (C boundary), so pcall(require, 'XXX') has no caller prefix (attrib.lua:67).
	if th != nil && th.nframe > 0 {
		frames := th.framesSlice(s.arena)
		topIdx := th.nframe - 1
		if frames[topIdx].kind == frameNative {
			topIdx--
		}
		if topIdx >= 0 {
			joined, pref, jerr := s.addLuaFrameLineInfo(&frames[topIdx], msg)
			if jerr != nil {
				return runtimeErrVal{
					val:      StringValue(s.intern.fixedErrorString("not enough memory")),
					status:   closeErrMem,
					modified: true,
				}
			}
			if pref {
				msg = joined
				modified = true
			}
		}
	}
	if ls, ierr := s.InternKey(msg); ierr == nil {
		sv := StringValue(ls)
		_ = s.gcCheckWithVal(sv)
		return runtimeErrVal{val: sv, status: closeStatusFromErr(err), modified: modified}
	}
	return runtimeErrVal{
		val:      StringValue(s.intern.fixedErrorString("not enough memory")),
		status:   closeErrMem,
		modified: true,
	}
}

func (s *State) handleError(th *Thread, entryDepth int, err error) bool {
	if s.collector == nil || s.closeDeferred || err == errYieldSentinel || err == errContSentinel || err == errCoroCloseSelf || errors.Is(err, errYieldSentinel) || errors.Is(err, errContSentinel) || errors.Is(err, errCoroCloseSelf) {
		return false
	}
	var alreadyXPHandled bool
	var errOnStack bool
	var origCause error
	var origCallDepth bool
	if le, ok := err.(*LuaError); ok {
		alreadyXPHandled = le.xpHandled
		errOnStack = le.onStack
		origCause = le.cause
		origCallDepth = le.isCallDepth
	} else {
		origCause = err
		origCallDepth = errors.Is(err, compiler.ErrCStackOverflow)
	}
	conv := s.convertRuntimeError(th, err, false)
	if s.collector == nil || th.closeSelfPending {
		return false
	}
	rawErrVal := conv.val
	errStatus := conv.status
	skipMsgh := errStatus == closeErrMem || errStatus == closeErrErr
	if errStatus == closeErrMem && !isMemError(err) {
		origCause = nil
		origCallDepth = false
	}
	// Locate nearest enclosing pcall/xpcall frame before unwinding anything.
	frames := th.framesSlice(s.arena)
	catchIdx := -1
	for j := th.nframe - 1; j >= entryDepth; j-- {
		if frames[j].kind == framePCall || frames[j].kind == frameXPCall {
			catchIdx = j
			break
		}
	}
	if catchIdx < 0 {
		// If this error is escaping a nested Go->Lua callback (e.g. table.sort/string.gsub)
		// beneath an enclosing xpcall frame, invoke that xpcall's message handler NOW while
		// the full nested call stack (including native frames) is still intact (ldebug.c:luaG_errormsg).
		// Per Lua 5.5 §2.3 & ldo.c:215, LUA_ERRMEM and LUA_ERRERR never invoke message handlers.
		if errStatus == closeErrMem && !isMemError(err) && th.uncaughtErr(s) == nil {
			th.setUncaughtErr(s, s.memError())
		} else if !alreadyXPHandled && !skipMsgh && entryDepth > 0 && th.uncaughtErr(s) == nil {
			if outerCatch := s.activeXPCallFrame(th); outerCatch >= 0 && outerCatch < entryDepth {
				errVal, errSt, uerr := s.callXPCallHandler(th, s.xpcallErrFunc(th, outerCatch), rawErrVal, errOnStack)
				if s.collector == nil {
					return false
				}
				if uerr != nil {
					s.markCloseSelf(th)
					return false
				}
				th.setUncaughtErr(s, &LuaError{
					Val:       errVal,
					xpHandled: true,
					kind:      errorKindFromCloseStatus(errSt),
				})
			}
		}
		// Uncaught error: leave TBC open on dead coroutine (for coroutine.close) or let top Call clean up.
		return false
	}
	isXP := frames[catchIdx].kind == frameXPCall
	var msgh Value
	var errVal Value
	xpHandled := alreadyXPHandled
	if isXP && !alreadyXPHandled && !skipMsgh {
		msgh = s.xpcallErrFunc(th, catchIdx)
		// Call xpcall message handler BEFORE unwinding so debug.traceback/getinfo see full stack,
		// passing raw error value (including nil) per ldebug.c:luaG_errormsg.
		var (
			errSt closeStatus
			uerr  error
		)
		errVal, errSt, uerr = s.callXPCallHandler(th, msgh, rawErrVal, errOnStack)
		if s.collector == nil {
			return false
		}
		if uerr != nil {
			s.markCloseSelf(th)
			return false
		}
		xpHandled = true
		if errSt != closeErrRun {
			errStatus = errSt
		}
	} else {
		errVal = s.normalizeErrVal(rawErrVal)
	}
	// Unwind frames down to catchIdx BEFORE running TBC __close so debug.getinfo(2) sees pcall/xpcall (coroutine.lua:249).
	// On a yieldable coroutine (th.nny == 0), lua_pcallk relies on lua_resume's luaD_rawrunprotected /
	// precover (lapi.c:1091-1111, ldo.c:161-168,954-989) which restores nCcalls to resume entry, releasing
	// all call-depth slots on th in O(1). On the main thread or non-yieldable callbacks (th.nny > 0),
	// lua_pcallk uses per-call luaD_pcall so only [catchIdx .. th.nframe-1] unwind.
	if th.nny == 0 {
		s.releaseAllThreadCallDepth(th)
		s.freeThreadContsFrom(th, catchIdx+1)
		if th.tbcMetaHead != 0 && catchIdx+1 < th.nframe {
			s.freeThreadCloseSlotsAtOrAbove(th, th.framesSlice(s.arena)[catchIdx+1].funcIdx)
		}
		th.nframe = catchIdx + 1
	} else {
		s.unwindFramesTo(th, catchIdx+1)
		s.releaseFrameCallDepth(th, catchIdx, false, true)
	}
	if isXP {
		th.errFuncSlot = uint32(catchIdx + 1)
	} else {
		th.errFuncSlot = 0
	}
	cf := &th.framesSlice(s.arena)[catchIdx]
	calleeStart := cf.pcallCalleeStart()
	th.closeUpvals(s, calleeStart)
	// If inside a yieldable coroutine and TBC vars remain, close them yieldably via finishClose (locals.lua:1015)!
	if th.nny == 0 && th.hasTBCAtOrAbove(calleeStart) {
		if cf.topProtected {
			s.recordTopProtectedErr(th, catchIdx, errStatus, origCause, origCallDepth, xpHandled)
		}
		cf.closeLevel = calleeStart
		cf.closeErr = errVal
		cf.closeStatus = errStatus
		cf.closeResume = 2 // finish protected-call error return after all TBC close
		_, cerr := s.resumeCloseTBC(th, cf, entryDepth)
		if s.collector == nil {
			return false
		}
		if cerr != nil {
			if errors.Is(cerr, errCoroCloseSelf) {
				s.markCloseSelf(th)
				return false
			}
			// Nested sync error during yieldable TBC setup: recurse to handle!
			if s.handleError(th, entryDepth, cerr) {
				return true
			}
			if th.uncaughtErr(s) == nil {
				th.setUncaughtErr(s, cerr)
			}
			return false
		}
		return true
	} else {
		closeRes := th.closeAllSync(s, calleeStart, errStatus, errVal)
		if s.collector == nil {
			return false
		}
		if th.closeSelfPending {
			return false
		}
		if closeRes.raised || closeRes.errVal != errVal || closeRes.status != errStatus {
			if closeRes.raised && closeRes.status == closeErrRun {
				origCause = closeRes.cause
				origCallDepth = closeRes.isCallDepth
			} else {
				origCause = nil
				origCallDepth = false
			}
		}
		if closeRes.raised && isXP && closeRes.status == closeErrRun {
			var (
				errSt closeStatus
				uerr  error
			)
			errVal, errSt, uerr = s.callXPCallHandler(th, s.xpcallErrFunc(th, catchIdx), closeRes.errVal, false)
			if s.collector == nil {
				return false
			}
			if uerr != nil {
				s.markCloseSelf(th)
				return false
			}
			errStatus = errSt
			xpHandled = true
		} else {
			errVal = closeRes.errVal
			errStatus = closeRes.status
			if closeRes.raised {
				xpHandled = false
			}
		}
		if th.framesSlice(s.arena)[catchIdx].topProtected {
			s.recordTopProtectedErr(th, catchIdx, errStatus, origCause, origCallDepth, xpHandled)
		}
	}
	if ferr := s.finishPCallError(th, catchIdx, errVal); ferr != nil {
		if s.collector == nil {
			return false
		}
		if errors.Is(ferr, errCoroCloseSelf) {
			s.markCloseSelf(th)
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
	cfIdx := th.nframe - 1
	fk := cf.finish
	cf.finish = finishNone
	// Detect yield or coroutine pcall/xpcall precover in O(1) via callDepthGen BEFORE
	// releaseFrameCallDepth clears cf.callDepthGen (matching ldo.c unroll -> luaV_finishOp
	// skipping OP_CONCAT's post-instruction checkGC).
	unrolled := cf.callDepthGen != th.callDepthGen
	if fk == finishConcat && unrolled {
		cf.finishFlag = true
	}
	s.releaseFrameCallDepth(th, cfIdx, true, true)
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
		cond := !res.IsFalsy()
		if cond != cf.finishFlag {
			cf.pc++
		} else {
			cf.pc += 1 + s.boundProtoOf(s.frameClosure(cf)).proto.Code[cf.pc].SJ()
		}
		return true, nil
	case finishConcat:
		// Store metamethod result back at concatIdx, shrink th.top to concatIdx+1
		// (matching lvm.c:729), and resume remaining right-to-left steps. Non-yielding
		// __concat completions run OP_CONCAT's single post-instruction checkGC (lvm.c:1636);
		// resumed yields skip checkGC to match luaV_finishOp (lvm.c:888-895).
		st[cf.concatIdx] = res
		th.top = cf.concatIdx + 1
		pushed, err := s.concatStep(th, cf, cf.concatStart, cf.concatIdx, entryDepth, cf.finishFlag)
		if err != nil {
			return false, err
		}
		if pushed {
			return false, nil
		}
		return true, nil
	case finishTForCall:
		// Match lvm.c:1894-1905 vs ldo.c:868-878: normal OP_TFORCALL returns straight into
		// OP_TFORLOOP without vmfetch; after yield or yieldable precover (unrolled), let
		// luaV_execute fetch and trace OP_TFORLOOP.
		if cl := s.frameClosure(cf); cl != nil {
			bp := s.boundProtoOf(cl)
			th.top = cf.base + int(bp.maxStack)
			if !unrolled {
				w2 := bp.insns.at(cf.pc)
				cf.pc++
				if !st[cf.base+int(cf.finishReg)+3].IsNil() {
					cf.pc -= w2.Bx()
				}
			}
		}
		return true, nil
	case finishClose:
		if cf.closeStatus >= closeErrRun && retSlot > 0 {
			s.refreshCloseErrFromSlot(th, cf, retSlot-1)
		}
		if unrolled && cf.kind == frameLua && (cf.closeResume == 0 || cf.closeResume == 1) {
			// Match ldo.c:868-878 + lvm.c:897-909 (unroll -> luaV_finishOp): after an
			// interrupted __close returns to OP_CLOSE or OP_RETURN, restore dynamic return
			// top (for OP_RETURN) and step pc back to repeat and re-trace the opcode.
			if cf.closeResume == 1 {
				th.top = cf.closeRetSrc + cf.closeRetN
			}
			cf.closeResume = 0
			if cf.pc > 0 {
				cf.pc--
			}
			return true, nil
		}
		return s.resumeCloseTBC(th, cf, entryDepth)
	case finishTailReturn:
		nres := max(0, th.top-retSlot)
		if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
			if herr := s.fireHookTransfer(th, HookReturn, -1, s.luaFrameTop(th), retSlot-cf.base+1, nres); herr != nil {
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
		th.nframe--
		return false, nil
	case finishCallDepth:
		if cf.closeRetN >= 0 && s.frameClosure(cf) != nil {
			th.top = cf.base + int(s.boundProtoOf(s.frameClosure(cf)).maxStack)
		}
		return true, nil
	}
	return true, nil
}

// pushMetamethodFrame pushes a yieldable metamethod call onto th.frames (ZERO Go recursion!).
// Supports Lua closures, native functions (including coroutine.yield), and callable tables (__call chains).
// Returns (true, nil) if a Lua closure frame was pushed (caller must goto reloadFrame),
// or (false, nil) if completed inline via native function.
func (s *State) pushMetamethodFrame(th *Thread, ev *frameEnv, tm Value, args []Value, fk finishKind, reg uint8, flag bool) (bool, error) {
	// Match lvm.c:Protect -> savestate(L, ci) BEFORE ltm.c:103-134 -> ldo.c:759-773 (ccall):
	// protect the active frame's maxStack before checking call depth so C stack overflow
	// cannot overwrite live locals or <close> vars after a short call return.
	slot := ev.base + int(ev.bp.maxStack)
	th.top = slot
	savedNCcalls, cerr := s.enterCallDepth()
	if cerr != nil {
		return false, cerr
	}
	if err := s.ensureStackWithRoots(th, slot+1+len(args)+8, tm, args); err != nil {
		s.nCcalls = savedNCcalls
		return false, err
	}
	st := th.stackSlice(s.arena)
	st[slot] = tm
	copy(st[slot+1:slot+1+len(args)], args)
	nargs := len(args)
	th.top = slot + 1 + nargs
	th.noteStack(th.top)
	var extraDepth uint8
	if !tm.IsClosure() && !tm.IsNative() {
		var rerr error
		tm, nargs, extraDepth, rerr = s.resolveCallChainOnStack(th, slot, nargs)
		if rerr != nil {
			rerr = s.handleNativeCallError(th, rerr)
			s.nCcalls = savedNCcalls
			return false, rerr
		}
	}
	if tm.IsClosure() {
		s.attachFrameCallDepth(th, ev.ci, true)
		cf := &th.framesSlice(s.arena)[ev.ci]
		cf.dirty = true
		cf.oldTop = slot
		cf.finish = fk
		cf.finishReg = reg
		cf.finishFlag = flag
		cl := s.asClosure(tm)
		if err := th.pushLuaFrame(s, cl, slot, nargs, 1); err != nil {
			fillNil(th.stackSlice(s.arena)[slot : slot+1+nargs])
			th.top = slot
			th.framesSlice(s.arena)[ev.ci].finish = finishNone
			s.releaseFrameCallDepth(th, ev.ci, true, false)
			return false, err
		}
		if extraDepth != 0 {
			f := &th.framesSlice(s.arena)[th.nframe-1]
			f.extraArgs = extraDepth
			f.dirty = true
		}
		if herr := s.fireLuaCallHook(th, cl); herr != nil {
			return false, herr
		}
		return true, nil
	}
	// Yieldable native metamethod invocation (supports coroutine.yield, flat pcall/xpcall/pairs/dofile, and debug hooks!).
	if intr := s.flatIntrinsicKind(tm); intr != intrNone {
		s.attachFrameCallDepth(th, ev.ci, true)
		cf := &th.framesSlice(s.arena)[ev.ci]
		cf.dirty = true
		cf.oldTop = slot
		cf.finish = fk
		cf.finishReg = reg
		cf.finishFlag = flag
		_, perr := s.dispatchFlatIntrinsic(th, intr, slot, nargs, 1, ev.entryDepth, extraDepth)
		if perr != nil {
			if errors.Is(perr, errYieldSentinel) {
				return false, errYieldSentinel
			}
			perr = s.handleNativeCallError(th, perr)
			if th.nframe > ev.ci {
				th.framesSlice(s.arena)[ev.ci].finish = finishNone
				s.releaseFrameCallDepth(th, ev.ci, true, true)
			}
			return false, perr
		}
		return true, nil
	}
	res, pushed, err := s.callNativeFrame(th, tm, slot, nargs, 1, extraDepth, ev.entryDepth)
	if pushed {
		s.attachFrameCallDepth(th, ev.ci, true)
		cf := &th.framesSlice(s.arena)[ev.ci]
		cf.dirty = true
		cf.oldTop = slot
		cf.finish = fk
		cf.finishReg = reg
		cf.finishFlag = flag
		return true, nil
	}
	if err != nil {
		err = s.handleNativeCallError(th, err)
	}
	s.nCcalls = savedNCcalls
	cf := &th.framesSlice(s.arena)[ev.ci]
	if errors.Is(err, errYieldSentinel) {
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
	th.top = slot
	v := NilValue()
	if len(res) > 0 {
		v = res[0]
	}
	switch fk {
	case finishSetReg:
		th.stackSlice(s.arena)[ev.base+int(reg)] = v
	case finishCondJump:
		if (!v.IsFalsy()) != flag {
			cf.pc++
		} else {
			cf.pc += 1 + s.boundProtoOf(s.frameClosure(cf)).proto.Code[cf.pc].SJ()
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
	tv := uv.get(s)
	key := s.asString(ev.consts[c])
	if tv.IsTable() {
		t := s.asTable(tv)
		if OptimizeEnabled {
			if icSlots := ev.bp.icSlots; uint(ipc) < uint(len(icSlots)) {
				ic := icAt(ev.bp.ic, icSlots[ipc])
				if sh := t.shapePtr(s.arena); sh != nil && key.IsShort() {
					if slot := sh.lookup(s, key); slot >= 0 {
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
						if !v.IsNil() {
							ic.setEnvSlotFor(s, t, int32(slot), !t.hasMeta())
							regs[a] = v
							return false, nil
						}
						if !t.hasMeta() {
							regs[a] = v
							return false, nil
						}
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
		if sh := t.shapePtr(s.arena); OptimizeEnabled && uint(ipc) < uint(len(ev.bp.icSlots)) && sh != nil && key.IsShort() {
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
			if slot := sh.lookup(s, key); slot >= 0 {
				v := t.slotAt(s.arena, int(slot))
				if !v.IsNil() || !t.hasMeta() {
					if canCacheIC {
						ic.setOwnSlotFor(sh, slot, !t.hasMeta(), false, 0)
					}
					regs[a] = v
					return false, nil
				}
				// Slot is nil and t.meta != nil: try table-only __index chain; if function, use yieldable call!
				th.top = ev.base + int(ev.bp.maxStack)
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
				th.top = ev.base + int(ev.bp.maxStack)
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

func (s *State) walkIndexChainOrFn(orig *Table, key *LuaString) (val Value, fnTM Value, fnObj Value, cacheable bool, err error) {
	cur := TableValue(orig)
	for range 2000 {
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
				return NilValue(), NilValue(), NilValue(), false, fmt.Errorf("attempt to index a %s value", s.vmObjTypeName(cur))
			}
		}
		if tm.IsFunction() {
			return NilValue(), tm, cur, false, nil
		}
		cur = tm
		if cur.IsTable() {
			t := s.asTable(cur)
			t.markProto(s)
			if v := t.RawGetStr(s, key); !v.IsNil() {
				return v, NilValue(), NilValue(), true, nil
			}
		}
	}
	return NilValue(), NilValue(), NilValue(), false, fmt.Errorf("'__index' chain too long; possible loop")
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
	firstTM := NilValue()
	if ra.IsTable() {
		t := s.asTable(ra)
		if sh := t.shapePtr(s.arena); OptimizeEnabled && uint(ipc) < uint(len(ev.bp.icSlots)) && sh != nil && key.IsShort() {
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
			if t.hasMeta() {
				firstTM = s.getTM(t.Metatable(s), TMNewIndex)
			}
			noNewIdx := firstTM.IsNil()
			if slot := sh.lookup(s, key); slot >= 0 {
				sp := t.slotPtr(s.arena, int(slot))
				if !sp.IsNil() || noNewIdx {
					t.beforeSetStr(s, key, val)
					*sp = val
					s.barrierTableVal(t, val)
					if !t.isProto() && canCacheIC {
						ic.setOwnSlotFor(sh, slot, !t.hasMeta(), noNewIdx && t.hasMeta(), s.protoEpoch)
					}
					return false, nil
				}
			} else if noNewIdx {
				if val.IsNil() {
					return false, nil
				}
				if t.isProto() {
					s.onProtoMutate(t)
				}
				oldSh := sh
				top, aerr := s.anchorSetTarget(th, ev, t, ev.consts[b], val)
				if aerr != nil {
					return s.catchSlow(th, ev, false, aerr)
				}
				nextRef := t.setAbsentShortStr(s, oldSh, key, val)
				if err := s.consumeMemErr(); err != nil {
					return s.catchSlow(th, ev, false, err)
				}
				th.top = top
				if t.tmFlags != 0 {
					t.tmFlags = 0
				}
				if t.isProto() {
					if key == s.intern.tms[TMIndex] || key == s.intern.tms[TMNewIndex] {
						if val.IsTable() {
							s.asTable(val).markProto(s)
						}
					}
				} else if nextRef != arena.NullRef && canCacheIC {
					ic.setAddSlot(oldSh.self, nextRef, int32(t.slotsLen-1), s.protoEpoch, !oldSh.hasMeta())
				}
				return false, nil
			}
		} else {
			if _, ok := t.trySetExistingStr(s, key, val); ok {
				return false, nil
			}
			if !t.hasMeta() {
				top, aerr := s.anchorSetTarget(th, ev, t, ev.consts[b], val)
				if aerr != nil {
					return s.catchSlow(th, ev, false, aerr)
				}
				if err := t.RawSetStr(s, key, val); err != nil {
					return s.catchSlow(th, ev, false, err)
				}
				th.top = top
				return false, nil
			}
		}
	}
	pushed, err := s.finishSetYieldable(th, ev, ra, ev.consts[b], val, firstTM)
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
		if t.trySetExistingInt(s, b, val) {
			if err := s.consumeMemErr(); err != nil {
				th.top = ev.base + int(ev.bp.maxStack)
				return s.catchSlow(th, ev, false, err)
			}
			return false, nil
		}
		if !t.hasMeta() {
			top, aerr := s.anchorSetTarget(th, ev, t, IntValue(b), val)
			if aerr != nil {
				return s.catchSlow(th, ev, false, aerr)
			}
			if err := t.RawSetInt(s, b, val); err != nil {
				return s.catchSlow(th, ev, false, err)
			}
			th.top = top
			return false, nil
		}
	}
	pushed, err := s.finishSetYieldable(th, ev, ra, IntValue(b), val, NilValue())
	return s.catchSlow(th, ev, pushed, err)
}

// anchorSetTarget mirrors PUC-Rio lvm.c:343-345 (luaV_finishset): anchors target table t
// at th.top (using physical slack / EXTRA_STACK) before an absent-key write that may
// trigger emergency GC or fail with nil/NaN/OOM. Callers restore th.top = top on success
// and leave t anchored on error.
func (s *State) anchorSetTarget(th *Thread, ev *frameEnv, t *Table, key, val Value) (int, error) {
	top := ev.base + int(ev.bp.maxStack)
	th.top = top
	if top >= th.stackLen {
		if err := s.ensureStackWithRoots(th, top+1, TableValue(t), []Value{key, val}); err != nil {
			return top, err
		}
	}
	th.stackSlice(s.arena)[top] = TableValue(t)
	th.top = top + 1
	th.noteStack(th.top)
	return top, nil
}

// finishTableRawSet mirrors PUC-Rio lvm.c:343-349 (luaV_finishset):
// anchors the target table t at th.top before inserting a new key or raising
// nil/NaN/OOM errors, popping th.top only on success.
func (s *State) finishTableRawSet(th *Thread, ev *frameEnv, t *Table, key, val Value) error {
	top, err := s.anchorSetTarget(th, ev, t, key, val)
	if err != nil {
		return err
	}
	if key.IsInt() {
		err = t.RawSetInt(s, key.Int(), val)
	} else {
		err = t.RawSet(s, key, val)
	}
	if err != nil {
		return err
	}
	th.top = top
	return nil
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
		if t.trySetExisting(s, rb, val) {
			if err := s.consumeMemErr(); err != nil {
				th.top = ev.base + int(ev.bp.maxStack)
				return s.catchSlow(th, ev, false, err)
			}
			return false, nil
		}
		if !t.hasMeta() {
			if err := s.finishTableRawSet(th, ev, t, rb, val); err != nil {
				return s.catchSlow(th, ev, false, err)
			}
			return false, nil
		}
	}
	pushed, err := s.finishSetYieldable(th, ev, ra, rb, val, NilValue())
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
		return s.pushVarInfo(th, p, ipc, int(w.B()))
	case bytecode.OP_SETFIELD, bytecode.OP_SETTABLE, bytecode.OP_SETI:
		return s.pushVarInfo(th, p, ipc, int(w.A()))
	case bytecode.OP_GETTABUP:
		uv := int(w.B())
		if uv < len(p.Upvalues) {
			return s.pushFormatVarInfo(th, "upvalue", upvalDiagName(p.Upvalues[uv]))
		}
	case bytecode.OP_SETTABUP:
		uv := int(w.A())
		if uv < len(p.Upvalues) {
			return s.pushFormatVarInfo(th, "upvalue", upvalDiagName(p.Upvalues[uv]))
		}
	}
	return ""
}

func (s *State) finishGetYieldable(th *Thread, ev *frameEnv, obj, key Value, dstReg uint8) (bool, error) {
	th.top = ev.base + int(ev.bp.maxStack)
	step := s.walkIndexChain(obj, key)
	switch step.kind {
	case indexResolved:
		th.stackSlice(s.arena)[ev.base+int(dstReg)] = step.val
		return false, nil
	case indexCallTM:
		return s.pushMetamethodFrame(th, ev, step.fnTM, []Value{step.fnObj, key}, finishSetReg, dstReg, false)
	case indexTypeErr:
		info := ""
		if step.errAt0 {
			info = s.indexVarInfo(th, ev)
		}
		return false, fmt.Errorf("attempt to index a %s value%s", s.vmObjTypeName(step.errObj), info)
	default:
		return false, fmt.Errorf("'__index' chain too long; possible loop")
	}
}

func (s *State) finishSetYieldable(th *Thread, ev *frameEnv, obj, key, val, firstTM Value) (bool, error) {
	th.top = ev.base + int(ev.bp.maxStack)
	step := s.walkNewIndexChain(obj, key, val, firstTM)
	switch step.kind {
	case newIndexDone:
		return false, s.consumeMemErr()
	case newIndexRawSet:
		return false, s.finishTableRawSet(th, ev, step.target, key, val)
	case newIndexCallTM:
		return s.pushMetamethodFrame(th, ev, step.fnTM, []Value{step.fnObj, key, val}, finishSetDrop, 0, false)
	case newIndexTypeErr:
		info := ""
		if step.errAt0 {
			info = s.indexVarInfo(th, ev)
		}
		return false, fmt.Errorf("attempt to index a %s value%s", s.vmObjTypeName(step.errObj), info)
	default:
		return false, fmt.Errorf("'__newindex' chain too long; possible loop")
	}
}

//go:noinline
func (s *State) callSlow(th *Thread, ev *frameEnv, w bytecode.Instruction, a, nargs, nresults int) (bool, error) {
	funcIdx := ev.base + a
	fn := th.stackSlice(s.arena)[funcIdx]

	if fn.IsClosure() {
		cl := s.asClosure(fn)
		if err := th.pushLuaFrame(s, cl, funcIdx, nargs, nresults); err != nil {
			return s.catchSlow(th, ev, false, err)
		}
		if herr := s.fireLuaCallHook(th, cl); herr != nil {
			return s.catchSlow(th, ev, false, herr)
		}
		return true, nil
	}
	var extraDepth uint8
	if !fn.IsNative() {
		th.top = funcIdx + 1 + nargs
		th.noteStack(th.top)
		var rerr error
		fn, nargs, extraDepth, rerr = s.resolveCallChainOnStack(th, funcIdx, nargs)
		if rerr != nil {
			return s.catchSlow(th, ev, false, rerr)
		}
		if fn.IsClosure() {
			cl := s.asClosure(fn)
			if err := th.pushLuaFrame(s, cl, funcIdx, nargs, nresults); err != nil {
				return s.catchSlow(th, ev, false, err)
			}
			f := &th.framesSlice(s.arena)[th.nframe-1]
			f.extraArgs = extraDepth
			f.dirty = true
			if herr := s.fireLuaCallHook(th, cl); herr != nil {
				return s.catchSlow(th, ev, false, herr)
			}
			return true, nil
		}
	}
	{
		nf := s.asNative(fn)
		if intr := nf.Intrinsic; intr != intrNone {
			if intr == intrPCall || intr == intrXPCall {
				pushed, perr := s.pushProtectedCallMode(th, funcIdx, nargs, nresults, intr == intrXPCall, ev.entryDepth, false, extraDepth)
				if perr != nil {
					if errors.Is(perr, errYieldSentinel) {
						return false, errYieldSentinel
					}
					return s.catchSlow(th, ev, false, perr)
				}
				if pushed {
					if nresults >= 0 && th.nframe == ev.ci+1 {
						th.top = ev.base + int(ev.bp.maxStack)
					}
					return true, nil
				}
				if nresults >= 0 {
					th.top = ev.base + int(ev.bp.maxStack)
				}
				return false, nil
			}
			if intr == intrDoFile || intr == intrPairs {
				pushed, perr := s.dispatchFlatSlow(th, intr, funcIdx, nargs, nresults, ev.entryDepth, extraDepth)
				if perr != nil {
					if errors.Is(perr, errYieldSentinel) {
						return false, errYieldSentinel
					}
					return s.catchSlow(th, ev, false, perr)
				}
				if pushed {
					if nresults >= 0 && th.nframe == ev.ci+1 {
						th.top = ev.base + int(ev.bp.maxStack)
					}
					return true, nil
				}
				if nresults >= 0 {
					th.top = ev.base + int(ev.bp.maxStack)
				}
				return false, nil
			}
		}
		th.top = funcIdx + 1 + nargs
		th.noteStack(th.top)
		nfIdx := th.nframe
		origFramesGen := th.framesGen
		origStackGen := th.stackGen
		var cf *callFrame
		if nfIdx < th.framesCap {
			cf = &ev.frames[nfIdx]
			if cf.dirty {
				*cf = callFrame{}
			}
			cf.kind = frameNative
			cf.clRef = arena.NullRef
			cf.base = funcIdx + 1
			cf.funcIdx = funcIdx
			cf.nresults = nresults
			cf.nativeFn = fn
			cf.extraArgs = extraDepth
			cf.dirty = true
			th.nframe = nfIdx + 1
			if th.nframe > th.highFrames {
				th.highFrames = th.nframe
			}
		} else {
			if err := th.pushNativeFrame(s, fn, funcIdx, nresults, extraDepth); err != nil {
				return s.catchSlow(th, ev, false, err)
			}
		}
		hookCall := th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook
		if hookCall {
			if herr := s.fireHookTransfer(th, HookCall, -1, funcIdx+1+nargs, 1, nargs); herr != nil {
				return s.catchSlow(th, ev, false, herr)
			}
		}
		// Slice arguments with cap == len after any call hook or __call stack growth so
		// host append(args, ...) never overwrites adjacent TBC or stack slots.
		var args []Value
		if hookCall || th.stackGen != origStackGen {
			args = th.stackSlice(s.arena)[funcIdx+1 : funcIdx+1+nargs : funcIdx+1+nargs]
		} else {
			args = ev.stack[funcIdx+1 : funcIdx+1+nargs : funcIdx+1+nargs]
		}
		if nf.FastFn != nil {
			var (
				rv  Value
				err error
			)
			if th.topScopeID == 0 {
				th.nativeArgsDepth++
				rv, err = nf.FastFn(s, args)
				if s.collector == nil {
					return false, ErrStateClosed
				}
				th.finishNativeArgs(s, nil)
				if err != nil {
					return s.handleCallSlowErr(th, ev, nargs, err)
				}
				if th.topScopeID != 0 {
					th.clearCloseScope()
				}
			} else {
				var outcome scopedCallOutcome
				rv, outcome, err = s.callFastNativeScopedSlow(th, ev, nf, args)
				if outcome != scopedCallReturn || err != nil {
					return outcome == scopedCallPushed, err
				}
			}
			if s.gcCheckArmed {
				var gerr error
				rv, gerr = s.gcStepNativeVal(rv)
				if gerr != nil {
					return false, gerr
				}
			}
			if th.hasTBCAtOrAbove(funcIdx + 1) {
				return s.finishCallSlowTBC(th, ev, funcIdx, nresults, nil, rv, true)
			}
			if th.hookMask == 0 {
				if !th.tryFastPopNativeFrame(cf, nfIdx, hookCall, origFramesGen) {
					th.popNativeFrameClean(s)
				}
			} else {
				if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
					var herr error
					rv, herr = s.finishFastNativeReturnHook(th, funcIdx, nargs, rv)
					if herr != nil {
						return s.catchSlow(th, ev, false, herr)
					}
					th.popNativeFrameClean(s)
				} else if !th.tryFastPopNativeFrame(cf, nfIdx, hookCall, origFramesGen) {
					th.popNativeFrameClean(s)
				}
				s.syncCallerOldPCSlow(th)
			}
			switch nresults {
			case 1:
				if th.stackGen == origStackGen {
					ev.stack[funcIdx] = rv
				} else {
					th.stackSlice(s.arena)[funcIdx] = rv
				}
				th.top = ev.base + int(ev.bp.maxStack)
			case 0:
				th.top = ev.base + int(ev.bp.maxStack)
			case -1:
				if th.stackGen == origStackGen {
					ev.stack[funcIdx] = rv
				} else {
					th.stackSlice(s.arena)[funcIdx] = rv
				}
				th.top = funcIdx + 1
			default:
				if err := s.ensureStackWithRoots(th, funcIdx+nresults+4, rv, nil); err != nil {
					return s.catchSlow(th, ev, false, err)
				}
				st := th.stackSlice(s.arena)
				st[funcIdx] = rv
				fillNil(st[funcIdx+1 : funcIdx+nresults])
				th.noteStack(funcIdx + nresults)
				th.top = ev.base + int(ev.bp.maxStack)
			}
			return false, nil
		}
		var (
			res []Value
			err error
		)
		if th.topScopeID == 0 {
			savedArgsDepth := th.nativeArgsDepth
			th.nativeArgsDepth = savedArgsDepth + 1
			res, err = nf.callMulti(s, args)
			if s.collector == nil || s.closeDeferred {
				return false, ErrStateClosed
			}
			if th.nativeArgsDepth > savedArgsDepth {
				res = th.finishNativeArgs(s, res)
			}
			if err != nil {
				return s.handleCallSlowErr(th, ev, nargs, err)
			}
			if th.topScopeID != 0 {
				th.clearCloseScope()
			}
		} else {
			var outcome scopedCallOutcome
			res, outcome, err = s.callMultiNativeScopedSlow(th, ev, nf, args)
			if outcome != scopedCallReturn || err != nil {
				return outcome == scopedCallPushed, err
			}
		}
		if s.gcCheckArmed {
			var gerr error
			res, gerr = s.gcStepNativeSlice(th, res)
			if gerr != nil {
				return false, gerr
			}
		}
		if th.hasTBCAtOrAbove(funcIdx + 1) {
			return s.finishCallSlowTBC(th, ev, funcIdx, nresults, res, NilValue(), false)
		}
		if th.hookMask == 0 {
			if !th.tryFastPopNativeFrame(cf, nfIdx, hookCall, origFramesGen) {
				th.popNativeFrameClean(s)
			}
		} else {
			if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
				var herr error
				res, herr = s.finishNativeReturnHook(th, funcIdx, nargs, res)
				if herr != nil {
					return s.catchSlow(th, ev, false, herr)
				}
				th.popNativeFrameClean(s)
			} else if !th.tryFastPopNativeFrame(cf, nfIdx, hookCall, origFramesGen) {
				th.popNativeFrameClean(s)
			}
			s.syncCallerOldPCSlow(th)
		}
		if nresults == 1 && len(res) >= 1 {
			if th.stackGen == origStackGen {
				ev.stack[funcIdx] = res[0]
			} else {
				th.stackSlice(s.arena)[funcIdx] = res[0]
			}
			th.top = ev.base + int(ev.bp.maxStack)
			return false, nil
		}
		if err := th.placeResults(s, funcIdx, res, nresults); err != nil {
			return s.catchSlow(th, ev, false, err)
		}
		if nresults >= 0 {
			th.top = ev.base + int(ev.bp.maxStack)
		}
		return false, nil
	}
}

// fireNativeReturnHookCore clears popped argument slots above resStart+nres, sets th.top,
// and fires HookReturn on the live frameNative (shared by FastFn and multi-return natives).
func (s *State) fireNativeReturnHookCore(th *Thread, base, nargs, resStart, nres int) error {
	st := th.stackSlice(s.arena)
	newTop := resStart + nres
	if oldEnd := base + nargs; newTop < oldEnd && oldEnd <= len(st) {
		fillNil(st[newTop:oldEnd])
	}
	th.top = newTop
	return s.fireHookTransfer(th, HookReturn, -1, newTop, resStart-base+1, nres)
}

// finishNativeReturnHook places native results at max(th.top, funcIdx+1) on the active
// frameNative's stack (honoring in-place/popped slots set via setNativeRetSlot), clears
// popped argument slots, fires HookReturn, and reads back post-hook values so debug.setlocal
// mutations take effect.
//
//go:noinline
func (s *State) finishNativeReturnHook(th *Thread, funcIdx, nargs int, res []Value) ([]Value, error) {
	if th.nframe > 0 && th.framesSlice(s.arena)[th.nframe-1].isStagedHostCont() {
		s.discardFrameStagedCont(th, th.nframe-1)
	}
	base := funcIdx + 1
	resStart := max(th.top, base)
	if len(res) > 0 && resStart+len(res)+4 > th.stackLen-stackSlack && slicesOverlapValues(res, th.stackSlice(s.arena)) {
		cp := make([]Value, len(res))
		copy(cp, res)
		res = cp
	}
	if serr := s.ensureStackWithRoots(th, resStart+len(res)+4, NilValue(), res); serr != nil {
		return nil, serr
	}
	if len(res) > 0 {
		copy(th.stackSlice(s.arena)[resStart:resStart+len(res)], res)
		th.noteStack(resStart + len(res))
	}
	if herr := s.fireNativeReturnHookCore(th, base, nargs, resStart, len(res)); herr != nil {
		return nil, herr
	}
	if s.collector == nil {
		return nil, ErrStateClosed
	}
	if len(res) > 0 {
		out := make([]Value, len(res))
		copy(out, th.stackSlice(s.arena)[resStart:resStart+len(res)])
		res = out
	}
	return res, nil
}

//go:noinline
func (s *State) finishFastNativeReturnHook(th *Thread, funcIdx, nargs int, rv Value) (Value, error) {
	if th.nframe > 0 && th.framesSlice(s.arena)[th.nframe-1].isStagedHostCont() {
		s.discardFrameStagedCont(th, th.nframe-1)
	}
	resSlot := max(th.top, funcIdx+1)
	if serr := s.ensureStackWithRoots(th, resSlot+5, rv, nil); serr != nil {
		return NilValue(), serr
	}
	th.stackSlice(s.arena)[resSlot] = rv
	th.noteStack(resSlot + 1)
	if herr := s.fireNativeReturnHookCore(th, funcIdx+1, nargs, resSlot, 1); herr != nil {
		return NilValue(), herr
	}
	if s.collector == nil {
		return NilValue(), ErrStateClosed
	}
	return th.stackSlice(s.arena)[resSlot], nil
}

// beginNativeFrame fires HookCall (if active), refreshes fn in case the hook replaced it,
// slices the live arguments from th.stack, and bumps nativeArgsDepth.
func (s *State) beginNativeFrame(th *Thread, fn Value, funcIdx, nargs int) (Value, []Value, uint16, error) {
	if th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook {
		if herr := s.fireHookTransfer(th, HookCall, -1, th.top, 1, nargs); herr != nil {
			return NilValue(), nil, 0, herr
		}
		if s.collector == nil {
			return NilValue(), nil, 0, ErrStateClosed
		}
		if liveFn := th.framesSlice(s.arena)[th.nframe-1].nativeFn; liveFn != fn && liveFn.IsNative() {
			fn = liveFn
		}
	}
	// Re-slice arguments with cap == len after any call hook in case the hook grew stackRef
	// or modified locals via debug.setlocal, preventing append(args, ...) from clobbering stack.
	args := th.stackSlice(s.arena)[funcIdx+1 : funcIdx+1+nargs : funcIdx+1+nargs]
	savedArgsDepth := th.nativeArgsDepth
	th.nativeArgsDepth = savedArgsDepth + 1
	return fn, args, savedArgsDepth, nil
}

func (s *State) enterNativeFrame(th *Thread, fn Value, funcIdx, nargs, nresults int, extraDepth uint8) (Value, []Value, uint16, error) {
	th.top = funcIdx + 1 + nargs
	th.noteStack(th.top)
	if err := th.pushNativeFrame(s, fn, funcIdx, nresults, extraDepth); err != nil {
		return NilValue(), nil, 0, err
	}
	return s.beginNativeFrame(th, fn, funcIdx, nargs)
}

type scopedCallOutcome uint8

const (
	scopedCallReturn scopedCallOutcome = iota // normal native return; use rv/res
	scopedCallDone                            // handled in current frame (return false, err)
	scopedCallPushed                          // pushed child/continuation frame (return true, err)
)

//go:noinline
func (s *State) callFastNativeScopedSlow(th *Thread, ev *frameEnv, nf *NativeFunc, args []Value) (Value, scopedCallOutcome, error) {
	rv, activeScope, err := s.callFastNativeScoped(th, nf, args, th.nativeArgsDepth)
	if s.collector == nil || s.closeDeferred {
		return NilValue(), scopedCallDone, ErrStateClosed
	}
	if err != nil {
		pushed, herr := s.handleCallSlowNativeErr(th, ev, len(args), activeScope, err)
		if pushed {
			return NilValue(), scopedCallPushed, herr
		}
		return NilValue(), scopedCallDone, herr
	}
	return rv, scopedCallReturn, nil
}

//go:noinline
func (s *State) callMultiNativeScopedSlow(th *Thread, ev *frameEnv, nf *NativeFunc, args []Value) ([]Value, scopedCallOutcome, error) {
	res, activeScope, err := s.callMultiNativeScoped(th, nf, args, th.nativeArgsDepth)
	if s.collector == nil || s.closeDeferred {
		return nil, scopedCallDone, ErrStateClosed
	}
	if err != nil {
		pushed, herr := s.handleCallSlowNativeErr(th, ev, len(args), activeScope, err)
		if pushed {
			return nil, scopedCallPushed, herr
		}
		return nil, scopedCallDone, herr
	}
	return res, scopedCallReturn, nil
}

//go:noinline
func (s *State) handleCallSlowErr(th *Thread, ev *frameEnv, nargs int, err error) (bool, error) {
	return s.handleCallSlowNativeErr(th, ev, nargs, savedCloseScope{}, err)
}

//go:noinline
func (s *State) handleCallSlowNativeErr(th *Thread, ev *frameEnv, nargs int, activeScope savedCloseScope, err error) (bool, error) {
	nfIdx := th.nframe - 1
	funcIdx := th.framesSlice(s.arena)[nfIdx].funcIdx
	if activeScope.id == 0 {
		activeScope = th.takeFrameCloseScope(nfIdx)
	}
	if th.closeSelfPending {
		s.discardFrameStagedCont(th, nfIdx)
		return false, errCoroCloseSelf
	}
	if err == errContSentinel || errors.Is(err, errContSentinel) {
		pushed, cerr := s.startHostCont(th, nfIdx, ev.entryDepth, activeScope)
		if cerr != nil {
			if cerr == errYieldSentinel || errors.Is(cerr, errYieldSentinel) {
				return false, errYieldSentinel
			}
			if cerr == errCoroCloseSelf || errors.Is(cerr, errCoroCloseSelf) || th.closeSelfPending {
				return false, errCoroCloseSelf
			}
			return s.catchSlow(th, ev, false, cerr)
		}
		return pushed, nil
	}
	if err == errYieldSentinel || errors.Is(err, errYieldSentinel) {
		if !s.consumeStagedYield(th, nfIdx) && th.yieldStart == 0 && th.yieldCount == 0 {
			th.scrubYieldArgs(s, funcIdx, nargs)
		}
		return false, errYieldSentinel
	}
	s.discardFrameStagedCont(th, nfIdx)
	return s.catchSlow(th, ev, false, err)
}

//go:noinline
func (s *State) handleNativeFrameErr(th *Thread, funcIdx, nargs, entryDepth int, activeScope savedCloseScope, err error) ([]Value, bool, error) {
	nfIdx := th.nframe - 1
	if activeScope.id == 0 {
		activeScope = th.takeFrameCloseScope(nfIdx)
	}
	if th.closeSelfPending {
		s.discardFrameStagedCont(th, nfIdx)
		return nil, false, errCoroCloseSelf
	}
	if err == errContSentinel || errors.Is(err, errContSentinel) {
		return s.finishNativeHostCont(th, funcIdx, nfIdx, entryDepth, activeScope)
	}
	return nil, false, s.finishNativeFrameErr(th, funcIdx, nfIdx, nargs, err)
}

//go:noinline
func (s *State) handleFastNativeFrameErr(th *Thread, funcIdx, nargs, entryDepth int, activeScope savedCloseScope, err error) (Value, bool, error) {
	nfIdx := th.nframe - 1
	if activeScope.id == 0 {
		activeScope = th.takeFrameCloseScope(nfIdx)
	}
	if th.closeSelfPending {
		s.discardFrameStagedCont(th, nfIdx)
		return NilValue(), false, errCoroCloseSelf
	}
	if err == errContSentinel || errors.Is(err, errContSentinel) {
		return s.finishNativeHostContFast(th, funcIdx, nfIdx, entryDepth, activeScope)
	}
	return NilValue(), false, s.finishNativeFrameErr(th, funcIdx, nfIdx, nargs, err)
}

func (s *State) finishNativeFrameErr(th *Thread, funcIdx, nfIdx, nargs int, err error) error {
	if err == errYieldSentinel || errors.Is(err, errYieldSentinel) {
		if !s.consumeStagedYield(th, nfIdx) && th.yieldStart == 0 && th.yieldCount == 0 {
			th.scrubYieldArgs(s, funcIdx, nargs)
		}
		return errYieldSentinel
	}
	s.discardFrameStagedCont(th, nfIdx)
	return err
}

//go:noinline
func (s *State) finishCallSlowTBC(th *Thread, ev *frameEnv, funcIdx, nresults int, res []Value, rv Value, single bool) (bool, error) {
	pushed, cerr := s.startNativeReturnTBC(th, funcIdx, res, rv, single, ev.entryDepth)
	if cerr != nil {
		if errors.Is(cerr, errYieldSentinel) {
			return false, errYieldSentinel
		}
		return s.catchSlow(th, ev, false, cerr)
	}
	if pushed {
		return true, nil
	}
	if nresults >= 0 {
		th.top = ev.base + int(ev.bp.maxStack)
	}
	return false, nil
}

//go:noinline
func (s *State) callFastNativeScoped(th *Thread, nf *NativeFunc, args []Value, savedArgsDepth uint16) (Value, savedCloseScope, error) {
	savedScope := th.saveCloseScope()
	th.nativeArgsDepth = savedArgsDepth + 1
	rv, err := nf.FastFn(s, args)
	if s.IsClosed() || s.closeDeferred {
		return NilValue(), savedCloseScope{}, ErrStateClosed
	}
	if th.nativeArgsDepth > savedArgsDepth {
		th.finishNativeArgs(s, nil)
	}
	var activeScope savedCloseScope
	if err != nil && th.topScopeID != savedScope.id && int(th.topScopeFrame) == th.nframe {
		activeScope = th.saveCloseScope()
	}
	th.restoreCloseScope(savedScope)
	return rv, activeScope, err
}

//go:noinline
func (s *State) callMultiNativeScoped(th *Thread, nf *NativeFunc, args []Value, savedArgsDepth uint16) ([]Value, savedCloseScope, error) {
	savedScope := th.saveCloseScope()
	th.nativeArgsDepth = savedArgsDepth + 1
	res, err := nf.callMulti(s, args)
	if s.IsClosed() || s.closeDeferred {
		return nil, savedCloseScope{}, ErrStateClosed
	}
	if th.nativeArgsDepth > savedArgsDepth {
		res = th.finishNativeArgs(s, res)
	}
	var activeScope savedCloseScope
	if err != nil && th.topScopeID != savedScope.id && int(th.topScopeFrame) == th.nframe {
		activeScope = th.saveCloseScope()
	}
	th.restoreCloseScope(savedScope)
	return res, activeScope, err
}

// callNativeFrame invokes native function fn located at stack[funcIdx] with arguments
// at stack[funcIdx+1 : funcIdx+1+nargs] on a real frameNative, firing call/return debug hooks.
// Pass entryDepth >= 0 inside the flat interpreter loop (returning pushed=true when TBC closing
// pushes a child frame) or entryDepth < 0 at a direct Go Call boundary (running any pushed TBC
// closing frames synchronously before returning).
func (s *State) callNativeFrame(th *Thread, fn Value, funcIdx, nargs, nresults int, extraDepth uint8, entryDepth int) ([]Value, bool, error) {
	fn, args, savedArgsDepth, err := s.enterNativeFrame(th, fn, funcIdx, nargs, nresults, extraDepth)
	if err != nil {
		return nil, false, err
	}
	return s.runMultiNativeFrame(th, s.asNative(fn), args, savedArgsDepth, funcIdx, entryDepth)
}

// runMultiNativeFrame executes an already-entered multi-return native frame and handles its
// argument cleanup, GC check, <close> variables, return hook, closed-State guard, and pop.
func (s *State) runMultiNativeFrame(th *Thread, nf *NativeFunc, args []Value, savedArgsDepth uint16, funcIdx, entryDepth int) ([]Value, bool, error) {
	var (
		res []Value
		err error
	)
	if th.topScopeID == 0 {
		res, err = nf.callMulti(s, args)
		if s.collector == nil || s.closeDeferred {
			return nil, false, ErrStateClosed
		}
		if th.nativeArgsDepth > savedArgsDepth {
			res = th.finishNativeArgs(s, res)
		}
		if err != nil {
			return s.handleNativeFrameErr(th, funcIdx, len(args), entryDepth, savedCloseScope{}, err)
		}
		if th.topScopeID != 0 {
			th.clearCloseScope()
		}
	} else {
		var activeScope savedCloseScope
		res, activeScope, err = s.callMultiNativeScoped(th, nf, args, savedArgsDepth)
		if s.collector == nil || s.closeDeferred {
			return nil, false, ErrStateClosed
		}
		if err != nil {
			return s.handleNativeFrameErr(th, funcIdx, len(args), entryDepth, activeScope, err)
		}
	}
	if s.gcCheckArmed {
		var gerr error
		res, gerr = s.gcStepNativeSlice(th, res)
		if gerr != nil {
			return nil, false, gerr
		}
	}
	if th.hasTBCAtOrAbove(funcIdx + 1) {
		return s.finishNativeReturnTBC(th, funcIdx, res, entryDepth)
	}
	if th.hookMask == 0 {
		if s.collector == nil {
			return nil, false, ErrStateClosed
		}
		th.popNativeFrameClean(s)
		return res, false, nil
	}
	if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
		var herr error
		res, herr = s.finishNativeReturnHook(th, funcIdx, len(args), res)
		if herr != nil {
			return nil, false, herr
		}
	}
	if s.collector == nil {
		return nil, false, ErrStateClosed
	}
	th.popNativeFrameClean(s)
	s.syncCallerOldPC(th)
	return res, false, nil
}

// callNativeFrameFast invokes an already-resolved FastFn native on a real frameNative
// and returns its single Value without allocating a return slice.
func (s *State) callNativeFrameFast(th *Thread, nf *NativeFunc, fn Value, funcIdx, nargs, nresults int, extraDepth uint8, entryDepth int) (Value, bool, error) {
	liveFn, args, savedArgsDepth, err := s.enterNativeFrame(th, fn, funcIdx, nargs, nresults, extraDepth)
	if err != nil {
		return NilValue(), false, err
	}
	if liveFn != fn {
		nf = s.asNative(liveFn)
	}
	return s.runFastNativeFrame(th, nf, args, savedArgsDepth, funcIdx, entryDepth)
}

// runFastNativeFrame executes an already-entered FastFn native frame and handles its
// argument cleanup, GC check, <close> variables, return hook, closed-State guard, and pop.
func (s *State) runFastNativeFrame(th *Thread, nf *NativeFunc, args []Value, savedArgsDepth uint16, funcIdx, entryDepth int) (Value, bool, error) {
	var (
		rv  Value
		err error
	)
	if th.topScopeID == 0 {
		rv, err = nf.FastFn(s, args)
		if s.collector == nil || s.closeDeferred {
			return NilValue(), false, ErrStateClosed
		}
		if th.nativeArgsDepth > savedArgsDepth {
			th.finishNativeArgs(s, nil)
		}
		if err != nil {
			return s.handleFastNativeFrameErr(th, funcIdx, len(args), entryDepth, savedCloseScope{}, err)
		}
		if th.topScopeID != 0 {
			th.clearCloseScope()
		}
	} else {
		var activeScope savedCloseScope
		rv, activeScope, err = s.callFastNativeScoped(th, nf, args, savedArgsDepth)
		if s.collector == nil || s.closeDeferred {
			return NilValue(), false, ErrStateClosed
		}
		if err != nil {
			return s.handleFastNativeFrameErr(th, funcIdx, len(args), entryDepth, activeScope, err)
		}
	}
	if s.gcCheckArmed {
		var gerr error
		rv, gerr = s.gcStepNativeVal(rv)
		if gerr != nil {
			return NilValue(), false, gerr
		}
	}
	if th.hasTBCAtOrAbove(funcIdx + 1) {
		rv, pushed, terr := s.finishNativeReturnTBCFast(th, funcIdx, rv, entryDepth)
		if s.collector == nil {
			return NilValue(), false, ErrStateClosed
		}
		return rv, pushed, terr
	}
	if th.hookMask == 0 {
		th.popNativeFrameClean(s)
		return rv, false, nil
	}
	if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
		var herr error
		rv, herr = s.finishFastNativeReturnHook(th, funcIdx, len(args), rv)
		if s.collector == nil {
			return NilValue(), false, ErrStateClosed
		}
		if herr != nil {
			return NilValue(), false, herr
		}
	}
	th.popNativeFrameClean(s)
	s.syncCallerOldPC(th)
	return rv, false, nil
}

// hasFlatIntrinsicKind reports whether native intrinsic kind intr should dispatch on the
// flat Arena call stack (keeping real native frames, hooks, yields, and precover exact).
func (s *State) hasFlatIntrinsicKind(intr uint8) bool {
	switch intr {
	case intrPCall, intrXPCall, intrDoFile, intrPairs:
		return true
	default:
		return false
	}
}

// flatIntrinsicKind returns fn's flat-dispatch intrinsic kind, or intrNone.
func (s *State) flatIntrinsicKind(fn Value) uint8 {
	if !fn.IsNative() {
		return intrNone
	}
	intr := s.asNative(fn).Intrinsic
	if intr != intrNone && s.hasFlatIntrinsicKind(intr) {
		return intr
	}
	return intrNone
}

// dispatchFlatIntrinsic executes a yieldable flat intrinsic (pcall/xpcall/dofile/pairs)
// located at stack[slot] with arguments at stack[slot+1 : slot+1+nargs].
func (s *State) dispatchFlatIntrinsic(th *Thread, intr uint8, slot, nargs, nresults, entryDepth int, extraDepth uint8) (bool, error) {
	if intr == intrPCall || intr == intrXPCall {
		return s.pushProtectedCallMode(th, slot, nargs, nresults, intr == intrXPCall, entryDepth, false, extraDepth)
	}
	return s.dispatchFlatSlow(th, intr, slot, nargs, nresults, entryDepth, extraDepth)
}

func (s *State) dispatchFlatSlow(th *Thread, intr uint8, slot, nargs, nresults, entryDepth int, extraDepth uint8) (bool, error) {
	st := th.stackSlice(s.arena)
	switch intr {
	case intrDoFile:
		th.top = slot + 1 + nargs
		th.noteStack(th.top)
		if err := th.pushNativeFrame(s, st[slot], slot, nresults, extraDepth); err != nil {
			return false, err
		}
		dfIdx := th.nframe - 1
		if th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook {
			if herr := s.fireHookTransfer(th, HookCall, -1, th.top, 1, nargs); herr != nil {
				return false, herr
			}
		}
		// Match lbaselib.c:419-422: validate/convert fname with luaL_optstring(L, 1, NULL)
		// BEFORE lua_settop(L, 1), then push any loadfile error onto slot 2 before lua_error.
		st = th.stackSlice(s.arena)
		if nargs >= 1 && !st[slot+1].IsNil() {
			if !st[slot+1].IsString() && !st[slot+1].IsNumber() {
				return false, s.typeArgErr(1, "string", st[slot+1], true)
			}
			if st[slot+1].IsNumber() {
				if _, ierr := s.coerceArgString(0, st[slot+1], NilValue(), NilValue()); ierr != nil {
					return false, ierr
				}
			}
		}
		if err := th.ensureStack(s, slot+3+4); err != nil {
			return false, err
		}
		st = th.stackSlice(s.arena)
		var lfArgs []Value
		if nargs >= 1 {
			lfArgs = st[slot+1 : slot+2]
			if nargs > 1 {
				fillNil(st[slot+2 : slot+1+nargs])
			}
		} else {
			st[slot+1] = NilValue()
		}
		th.top = slot + 2
		loaded, lerr := nativeLoadFile(s, lfArgs)
		if lerr != nil {
			return false, lerr
		}
		if len(loaded) == 0 || loaded[0].IsNil() {
			var errVal Value
			if len(loaded) > 1 {
				errVal = loaded[1]
			} else {
				ls, ierr := s.Intern("dofile failed")
				if ierr != nil {
					return false, ierr
				}
				errVal = StringValue(ls)
			}
			if err := s.ensureStackWithRoots(th, slot+3+4, errVal, nil); err != nil {
				return false, err
			}
			th.stackSlice(s.arena)[slot+2] = errVal
			th.top = slot + 3
			th.noteStack(th.top)
			return false, &LuaError{Val: errVal, onStack: true}
		}
		// Match lbaselib.c:423 (luaB_dofile -> lua_callk): +1 call depth on dofile's frameNative.
		if cerr := s.acquireFrameCallDepth(th, dfIdx, false); cerr != nil {
			return false, cerr
		}
		childSlot := slot + 2
		dfCF := &th.framesSlice(s.arena)[dfIdx]
		dfCF.finish = finishDoFile
		dfCF.oldTop = childSlot
		th.stackSlice(s.arena)[childSlot] = loaded[0]
		th.top = childSlot + 1
		if s.gcCheckArmed {
			s.clearGCCheckArmed()
			if err := s.gcCheckAtCur(); err != nil {
				return false, err
			}
		}
		cl := s.asClosure(loaded[0])
		if err := th.pushLuaFrame(s, cl, childSlot, 0, -1); err != nil {
			s.releaseFrameCallDepth(th, dfIdx, false, true)
			th.framesSlice(s.arena)[dfIdx].finish = finishNone
			return false, err
		}
		if herr := s.fireLuaCallHook(th, cl); herr != nil {
			return false, herr
		}
		return true, nil
	case intrPairs:
		th.top = slot + 1 + nargs
		th.noteStack(th.top)
		if err := th.pushNativeFrame(s, st[slot], slot, nresults, extraDepth); err != nil {
			return false, err
		}
		pairsIdx := th.nframe - 1
		if th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook {
			if herr := s.fireHookTransfer(th, HookCall, -1, th.top, 1, nargs); herr != nil {
				return false, herr
			}
		}
		if nargs < 1 {
			return false, s.badArgErr(1, "value expected")
		}
		st = th.stackSlice(s.arena)
		obj := st[slot+1]
		childSlot := slot + 1 + nargs
		tm := NilValue()
		if mt := s.getMetatableOf(obj); mt != nil {
			var gerr error
			tm, gerr = s.getMetafieldTMIn(obj, mt, TMPairs)
			if gerr != nil {
				return false, gerr
			}
			st = th.stackSlice(s.arena)
		}
		if tm.IsNil() {
			nextFn, err := s.staticNative(stdNext)
			if err != nil {
				return false, err
			}
			if err := th.ensureStack(s, childSlot+4+4); err != nil {
				return false, err
			}
			st = th.stackSlice(s.arena)
			st[childSlot] = nextFn
			st[childSlot+1] = st[slot+1]
			st[childSlot+2] = NilValue()
			st[childSlot+3] = NilValue()
			th.top = childSlot + 4
			th.noteStack(th.top)
			pcf := &th.framesSlice(s.arena)[pairsIdx]
			pcf.finish = finishPairs
			pcf.oldTop = childSlot
			_, ferr := s.finishNativeContReturn(th, entryDepth)
			if ferr != nil {
				return false, ferr
			}
			return false, nil
		}
		// Match PUC-Rio lbaselib.c:287,294-295: push __pairs metamethod and self onto
		// pairs' live stack BEFORE lua_callk (call-depth acquisition and __call chain
		// resolution), preserving live slots and GC reachability if resolution fails.
		if err := s.ensureStackWithRoots(th, childSlot+2+8, tm, nil); err != nil {
			return false, err
		}
		st = th.stackSlice(s.arena)
		st[childSlot] = tm
		st[childSlot+1] = st[slot+1]
		th.top = childSlot + 2
		th.noteStack(th.top)
		if cerr := s.acquireFrameCallDepth(th, pairsIdx, false); cerr != nil {
			return false, cerr
		}
		nTMArgs := 1
		var tmExtra uint8
		if !tm.IsClosure() && !tm.IsNative() {
			var terr error
			tm, nTMArgs, tmExtra, terr = s.resolveCallChainOnStack(th, childSlot, 1)
			if terr != nil {
				terr = s.handleNativeCallError(th, terr)
				s.releaseFrameCallDepth(th, pairsIdx, false, true)
				return false, terr
			}
		}
		pcf := &th.framesSlice(s.arena)[pairsIdx]
		pcf.finish = finishPairs
		pcf.oldTop = childSlot
		if tm.IsClosure() {
			cl := s.asClosure(tm)
			if err := th.pushLuaFrame(s, cl, childSlot, nTMArgs, 4); err != nil {
				s.releaseFrameCallDepth(th, pairsIdx, false, true)
				th.framesSlice(s.arena)[pairsIdx].finish = finishNone
				return false, err
			}
			if tmExtra != 0 {
				f := &th.framesSlice(s.arena)[th.nframe-1]
				f.extraArgs = tmExtra
				f.dirty = true
			}
			if herr := s.fireLuaCallHook(th, cl); herr != nil {
				return false, herr
			}
			return true, nil
		}
		if tmIntr := s.flatIntrinsicKind(tm); tmIntr != intrNone {
			pushed, perr := s.dispatchFlatIntrinsic(th, tmIntr, childSlot, nTMArgs, 4, entryDepth, tmExtra)
			if perr != nil {
				if errors.Is(perr, errYieldSentinel) {
					return false, errYieldSentinel
				}
				return false, perr
			}
			if pushed || th.nframe > pairsIdx+1 {
				return true, nil
			}
			_, ferr := s.finishNativeContReturn(th, entryDepth)
			if ferr != nil {
				return false, ferr
			}
			return false, nil
		}
		res, pushed, err := s.callNativeFrame(th, tm, childSlot, nTMArgs, 4, tmExtra, entryDepth)
		if pushed {
			return true, nil
		}
		if errors.Is(err, errYieldSentinel) {
			return false, errYieldSentinel
		}
		if err != nil {
			err = s.handleNativeCallError(th, err)
			return false, err
		}
		if perr := th.placeResults(s, childSlot, res, 4); perr != nil {
			return false, perr
		}
		_, ferr := s.finishNativeContReturn(th, entryDepth)
		if ferr != nil {
			return false, ferr
		}
		return false, nil
	default:
		return false, nil
	}
}

//go:noinline
func (s *State) uncaughtProtectedErr(th *Thread, err error) error {
	if s.collector == nil {
		return ErrStateClosed
	}
	if uerr := th.takeUncaughtErr(s); uerr != nil {
		err = uerr
	}
	if th.closeSelfPending {
		return errCoroCloseSelf
	}
	return err
}

//go:noinline
func (s *State) finishProtectedCallErr(th *Thread, entryDepth, outerDepth int, topProtected bool, err error) (bool, error) {
	if s.handleError(th, entryDepth, err) {
		return th.nframe != outerDepth-1 || (!topProtected && th.nny == 0), nil
	}
	return false, s.uncaughtProtectedErr(th, err)
}

func (s *State) pushProtectedCallMode(th *Thread, funcIdx, nargs, nresults int, isXP bool, entryDepth int, topProtected bool, extraDepth uint8) (bool, error) {
	if th.nframe+2 > th.framesCap {
		if err := th.ensureFrameCap(s, th.nframe+2); err != nil {
			return false, err
		}
	}
	base := funcIdx + 1
	pcallIdx := th.nframe
	st := th.stackSlice(s.arena)
	kind := framePCall
	if isXP {
		kind = frameXPCall
	}
	frames := th.framesSlice(s.arena)
	cf := &frames[pcallIdx]
	if cf.dirty {
		if cf.kind != kind || cf.finish != finishNone || cf.closeStatus != closeOK || cf.closeResume != 0 ||
			cf.callDepthSlots != 0 || cf.isHooked || cf.isFinalizer || cf.atCurrentPC || cf.hookYielded {
			*cf = callFrame{}
		}
	}
	cf.clRef = arena.NullRef
	cf.base = base
	cf.funcIdx = funcIdx
	cf.nresults = nresults
	if topProtected {
		cf.nativeFn = NilValue()
	} else {
		cf.nativeFn = st[funcIdx]
	}
	cf.extraArgs = extraDepth
	cf.topProtected = topProtected
	cf.prevErrFuncSlot = th.errFuncSlot
	cf.dirty = true
	th.nframe = pcallIdx + 1
	if th.nframe > th.highFrames {
		th.highFrames = th.nframe
	}
	// Match PUC-Rio lvm.c OP_CALL + ldo.c:647-658: establish the callee argument
	// boundary before hook dispatch and argument validation so dead slots from the
	// caller's register window are never exposed or kept alive across GC.
	th.top = base + nargs
	fireCallHook := !topProtected && th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook
	if fireCallHook {
		cf.kind = frameNative
		// Per ldo.c:652-655 & lbaselib.c:475-499: HookCall on pcall/xpcall runs BEFORE
		// argument validation, stack rearrangement, L->errfunc, and call-depth entry so
		// debug.setlocal can rewrite target, msgh, and args and any error escapes pcall.
		if herr := s.fireHookTransfer(th, HookCall, -1, th.top, 1, nargs); herr != nil {
			return false, herr
		}
		st = th.stackSlice(s.arena)
		frames = th.framesSlice(s.arena)
		cf = &frames[pcallIdx]
	}
	if !topProtected {
		if isXP {
			if nargs < 2 || !st[base+1].IsFunction() {
				cf.kind = frameNative
				if nargs < 2 {
					return false, s.typeArgErr(2, "function", NilValue(), false)
				}
				return false, s.typeArgErr(2, "function", st[base+1], true)
			}
		} else if nargs < 1 {
			cf.kind = frameNative
			return false, s.badArgErr(1, "value expected")
		}
	}
	// Rearrange stack slots to exact PUC-Rio lbaselib.c:475-499 layout for Lua pcall/xpcall:
	//   pcall:  [funcIdx: pcall,  base+0: true, base+1: f, base+2..: args]
	//   xpcall: [funcIdx: xpcall, base+0: f,    base+1: msgh, base+2: true, base+3: f, base+4..: args]
	// Host CallProtected/CallProtectedWithHandler (topProtected) already laid out the C lua_pcall
	// frame directly at [funcIdx: true/msgh, base+0: f, base+1..: args].
	var calleeIdx, calleeArgs int
	if topProtected {
		calleeIdx = base
		calleeArgs = nargs - 1
		th.top = base + nargs
	} else if isXP {
		if need := base + 2 + nargs; need > th.stackLen-stackSlack {
			cf.kind = frameNative
			if err := th.ensureStack(s, need); err != nil {
				return false, err
			}
			st = th.stackSlice(s.arena)
		}
		if nargs == 3 {
			st[base+4] = st[base+2]
		} else if nargs > 3 {
			copy(st[base+4:base+2+nargs], st[base+2:base+nargs])
		}
		st[base+3] = st[base]
		st[base+2] = BoolValue(true)
		calleeIdx = base + 3
		calleeArgs = nargs - 2
		th.top = base + 2 + nargs
	} else {
		if need := base + 1 + nargs; need > th.stackLen-stackSlack {
			cf.kind = frameNative
			if err := th.ensureStack(s, need); err != nil {
				return false, err
			}
			st = th.stackSlice(s.arena)
		}
		switch nargs {
		case 1:
			st[base+1] = st[base]
		case 2:
			st[base+2] = st[base+1]
			st[base+1] = st[base]
		default:
			copy(st[base+1:base+1+nargs], st[base:base+nargs])
		}
		st[base] = BoolValue(true)
		calleeIdx = base + 1
		calleeArgs = nargs - 1
		th.top = base + 1 + nargs
	}
	if th.top > th.highStack {
		th.highStack = th.top
	}
	targetVal := st[calleeIdx]
	cf.kind = kind
	if fireCallHook {
		s.addFrameCallDepth(th, pcallIdx)
	} else {
		cf.callDepthSlots = 1
		cf.callDepthGen = th.callDepthGen
		th.callDepthHeldCount++
		s.nCcalls++
	}
	outerDepth := pcallIdx + 1
	// Install L->errfunc (matching lapi.c:lua_pcallk -> ldo.c:luaD_pcall / ccall)
	// after HookCall and validation so overflow at maxCCalls is caught by this pcall/xpcall
	// (invoking its own msgh for xpcall).
	if isXP {
		th.errFuncSlot = uint32(pcallIdx + 1)
	} else {
		th.errFuncSlot = 0
	}
	if s.nCcalls >= maxCCalls {
		if err := s.checkCallDepth(); err != nil {
			return s.finishProtectedCallErr(th, entryDepth, outerDepth, topProtected, err)
		}
	}
	calleeNRes := -1
	if topProtected && nresults == 2 {
		calleeNRes = 1
	}
	if targetVal.IsClosure() {
		cl := s.asClosure(targetVal)
		bp := s.boundProtoOf(cl)
		calleeBase := calleeIdx + 1
		maxStack := int(bp.maxStack)
		if !bp.isVararg && outerDepth < th.framesCap && calleeBase+calleeArgs+maxStack <= th.stackLen-stackSlack {
			nparams := int(bp.numParams)
			if calleeArgs < nparams {
				fillNil(st[calleeBase+calleeArgs : calleeBase+nparams])
			}
			if maxStack > nparams {
				fillNil(st[calleeBase+nparams : calleeBase+maxStack])
			}
			frameEnd := calleeBase + maxStack
			th.top = frameEnd
			if frameEnd > th.highStack {
				th.highStack = frameEnd
			}
			nf := &frames[outerDepth]
			if nf.dirty {
				*nf = callFrame{}
			}
			nf.kind = frameLua
			nf.clRef = cl.self
			nf.base = calleeBase
			nf.funcIdx = calleeIdx
			nf.pc = 0
			nf.nresults = calleeNRes
			nf.oldPC = -1
			if th.hookMask != 0 {
				nf.dirty = true
			}
			th.nframe = outerDepth + 1
			if th.nframe > th.highFrames {
				th.highFrames = th.nframe
			}
			if th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook {
				if herr := s.fireHookTransfer(th, HookCall, -1, frameEnd, 1, nparams); herr != nil {
					return s.finishProtectedCallErr(th, entryDepth, outerDepth, topProtected, herr)
				}
			}
			return true, nil
		}
		if err := th.pushLuaFrame(s, cl, calleeIdx, calleeArgs, calleeNRes); err != nil {
			return s.finishProtectedCallErr(th, entryDepth, outerDepth, topProtected, err)
		}
		if th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook {
			if herr := s.fireLuaCallHook(th, cl); herr != nil {
				return s.finishProtectedCallErr(th, entryDepth, outerDepth, topProtected, herr)
			}
		}
		return true, nil
	}
	var targetExtra uint8
	if !targetVal.IsNative() {
		var rerr error
		targetVal, calleeArgs, targetExtra, rerr = s.resolveCallChainOnStack(th, calleeIdx, calleeArgs)
		if rerr != nil {
			return s.finishProtectedCallErr(th, entryDepth, outerDepth, topProtected, rerr)
		}
	}
	if targetVal.IsNative() {
		if intr := s.flatIntrinsicKind(targetVal); intr != intrNone {
			ok, err := s.dispatchFlatIntrinsic(th, intr, calleeIdx, calleeArgs, calleeNRes, entryDepth, targetExtra)
			if err != nil {
				if errors.Is(err, errYieldSentinel) {
					return false, errYieldSentinel
				}
				if th.nframe >= outerDepth {
					return s.finishProtectedCallErr(th, entryDepth, outerDepth, topProtected, err)
				}
				return false, s.uncaughtProtectedErr(th, err)
			}
			// If the nested flat call completed synchronously (either via a normal native
			// return or by catching an error at its own inner frame), our outer framePCall/frameXPCall
			// is back on top of th.frames with the inner results at calleeIdx..th.top. Complete it now!
			if th.nframe == outerDepth && th.framesSlice(s.arena)[outerDepth-1].kind != frameLua {
				if _, ferr := s.finishPCallReturn(th, entryDepth); ferr != nil {
					return s.finishProtectedCallErr(th, entryDepth, outerDepth, topProtected, ferr)
				}
				return ok, nil
			}
			return ok, nil
		}
		if pcallIdx > 0 {
			if pfk := th.framesSlice(s.arena)[pcallIdx-1].finish; pfk == finishHostPCall || pfk == finishHostCall {
				if err := s.pushPendingNativeFrame(th, targetVal, calleeIdx, calleeArgs, calleeNRes, targetExtra); err != nil {
					return s.finishProtectedCallErr(th, entryDepth, outerDepth, topProtected, err)
				}
				return true, nil
			}
		}
		// General native inside pcall/xpcall (e.g. xpcall(coroutine.yield, msgh) in coroutine.lua:568!):
		var (
			res    []Value
			rv     Value
			pushed bool
			err    error
		)
		targetNF := s.asNative(targetVal)
		isFast := targetNF.FastFn != nil
		if isFast {
			rv, pushed, err = s.callNativeFrameFast(th, targetNF, targetVal, calleeIdx, calleeArgs, calleeNRes, targetExtra, entryDepth)
		} else {
			res, pushed, err = s.callNativeFrame(th, targetVal, calleeIdx, calleeArgs, calleeNRes, targetExtra, entryDepth)
		}
		if pushed {
			return true, nil
		}
		if errors.Is(err, errYieldSentinel) {
			return false, errYieldSentinel
		}
		if err != nil {
			// Target native's real frameNative is already on th.frames for xpcall handlers / tracebacks.
			return s.finishProtectedCallErr(th, entryDepth, outerDepth, topProtected, err)
		}
		// Normal return from native inside pcall/xpcall: place results at calleeIdx and finishPCallReturn!
		if isFast {
			th.stackSlice(s.arena)[calleeIdx] = rv
			th.top = calleeIdx + 1
			th.noteStack(th.top)
		} else if perr := th.placeResults(s, calleeIdx, res, calleeNRes); perr != nil {
			return s.finishProtectedCallErr(th, entryDepth, outerDepth, topProtected, perr)
		}
		if _, ferr := s.finishPCallReturn(th, entryDepth); ferr != nil {
			return s.finishProtectedCallErr(th, entryDepth, outerDepth, topProtected, ferr)
		}
		return false, nil
	}
	cl := s.asClosure(targetVal)
	if err := th.pushLuaFrame(s, cl, calleeIdx, calleeArgs, calleeNRes); err != nil {
		return s.finishProtectedCallErr(th, entryDepth, outerDepth, topProtected, err)
	}
	if targetExtra != 0 {
		f := &th.framesSlice(s.arena)[th.nframe-1]
		f.extraArgs = targetExtra
		f.dirty = true
	}
	if th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook {
		if herr := s.fireLuaCallHook(th, cl); herr != nil {
			return s.finishProtectedCallErr(th, entryDepth, outerDepth, topProtected, herr)
		}
	}
	return true, nil
}

func writeIPairsResult(regs *[256]Value, base, c int, ni int64, v Value) bool {
	if v.tag == tagNil {
		regs[base] = Value{tag: tagNil}
		return false
	}
	regs[base] = Value{bits: uint64(ni), tag: tagInt}
	if c >= 2 {
		regs[base+1] = v
		if c > 2 {
			fillNil(regs[base+2 : base+c])
		}
	}
	return true
}

//go:noinline
func (s *State) tforCallStepSlow(th *Thread, ev *frameEnv, pc int, a uint8, c int) (int, bool, error) {
	base := ev.base
	st := ev.stack
	fn := st[base+int(a)]
	if OptimizeEnabled && s.nCcalls < maxCCalls-1 && (th.hookMask&(HookMaskCall|HookMaskRet) == 0 || th.inHook || th.suppressHook) && fn.IsNative() && s.asNative(fn).Intrinsic == intrNext && st[base+int(a)+1].IsTable() {
		t := s.asTable(st[base+int(a)+1])
		fnIdx := base + int(a) + 3
		k, v, err := t.Next(s, st[fnIdx])
		if err == nil {
			st[fnIdx] = k
			if c >= 2 {
				st[fnIdx+1] = v
				if c > 2 {
					fillNil(st[fnIdx+2 : fnIdx+c])
				}
			}
			if th.hookMask != 0 {
				s.syncCallerOldPCSlow(th)
			}
			w2 := ev.insns.at(pc)
			pc++
			if !k.IsNil() {
				pc -= w2.Bx()
			}
			return pc, false, nil
		}
	}
	pushed, err := s.tforCallSlow(th, ev, a, c)
	if err != nil || pushed {
		return pc, pushed, err
	}
	w2 := ev.insns.at(pc)
	pc++
	if !th.stackSlice(s.arena)[base+int(a)+3].IsNil() {
		pc -= w2.Bx()
	}
	return pc, false, nil
}

//go:noinline
func (s *State) tforPrepHookedStep(th *Thread, ev *frameEnv, callPC int) (coldAction, int, error) {
	// Match lvm.c:1876-1905: OP_TFORPREP falls straight into the first OP_TFORCALL
	// (and on normal return straight into OP_TFORLOOP) without another vmfetch.
	callW := ev.insns.at(callPC)
	nextPC := callPC + 1
	th.framesSlice(s.arena)[ev.ci].pc = nextPC
	newPC, pushed, err := s.tforCallStepSlow(th, ev, nextPC, uint8(callW.A()), int(uint8(callW>>bytecode.PosC)))
	if err != nil {
		return coldContinue, nextPC, err
	}
	if pushed {
		return coldReload, 0, nil
	}
	return coldContinue, newPC, nil
}

func (th *Thread) tryFastPopNativeFrame(cf *callFrame, nfIdx int, hookCall bool, origFramesGen uint32) bool {
	if cf != nil && !hookCall && th.framesGen == origFramesGen {
		th.nframe = nfIdx
		cf.kind = frameLua
		cf.nativeFn = Value{}
		cf.extraArgs = 0
		cf.dirty = false
		return true
	}
	return false
}

func (s *State) tforCallSlow(th *Thread, ev *frameEnv, a uint8, c int) (bool, error) {
	base := ev.base
	fnIdx := base + int(a) + 3
	fn := ev.stack[base+int(a)]
	if err := th.ensureStack(s, fnIdx+max(c, 3)+4); err != nil {
		return s.catchSlow(th, ev, false, err)
	}
	st := th.stackSlice(s.arena)
	st[fnIdx+2] = st[base+int(a)+3] // control var
	st[fnIdx+1] = st[base+int(a)+1] // state
	st[fnIdx] = fn                  // iterator fn
	th.top = fnIdx + 3
	if fn.IsNative() && s.flatIntrinsicKind(fn) == intrNone {
		// Match lvm.c:1894 (OP_TFORCALL -> luaD_call): +1 nCcalls.
		savedNC, cerr := s.enterCallDepth()
		if cerr != nil {
			return s.catchSlow(th, ev, false, cerr)
		}
		res, pushed, err := s.callNativeFrame(th, fn, fnIdx, 2, c, 0, ev.entryDepth)
		if pushed {
			s.attachFrameCallDepth(th, ev.ci, true)
			caller := &th.framesSlice(s.arena)[ev.ci]
			caller.dirty = true
			caller.finish = finishTForCall
			caller.finishReg = a
			return true, nil
		}
		if err != nil {
			err = s.handleNativeCallError(th, err)
		}
		s.nCcalls = savedNC
		if err != nil {
			if errors.Is(err, errYieldSentinel) {
				return false, errYieldSentinel
			}
			return s.catchSlow(th, ev, false, err)
		}
		if err := th.placeResults(s, fnIdx, res, c); err != nil {
			return s.catchSlow(th, ev, false, err)
		}
		if end := ev.base + int(ev.bp.maxStack); th.top < end {
			th.top = end
		}
		return false, nil
	}
	if fn.IsClosure() {
		// Match lvm.c:1894 (OP_TFORCALL -> luaD_call): +1 nCcalls.
		if err := s.acquireFrameCallDepth(th, ev.ci, true); err != nil {
			return s.catchSlow(th, ev, false, err)
		}
		caller := &th.framesSlice(s.arena)[ev.ci]
		caller.dirty = true
		caller.finish = finishTForCall
		caller.finishReg = a
		cl := s.asClosure(fn)
		if err := th.pushLuaFrame(s, cl, fnIdx, 2, c); err != nil {
			th.framesSlice(s.arena)[ev.ci].finish = finishNone
			s.releaseFrameCallDepth(th, ev.ci, true, false)
			return s.catchSlow(th, ev, false, err)
		}
		if herr := s.fireLuaCallHook(th, cl); herr != nil {
			return s.catchSlow(th, ev, false, herr)
		}
		return true, nil
	}
	if err := s.acquireFrameCallDepth(th, ev.ci, true); err != nil {
		return s.catchSlow(th, ev, false, err)
	}
	pushed, err := s.callSlow(th, ev, 0, int(a)+3, 2, c)
	if err != nil {
		if !errors.Is(err, errYieldSentinel) {
			s.releaseFrameCallDepth(th, ev.ci, true, false)
		}
		return pushed, err
	}
	if !pushed {
		s.releaseFrameCallDepth(th, ev.ci, true, false)
		return false, nil
	}
	if th.nframe > ev.ci+1 {
		caller := &th.framesSlice(s.arena)[ev.ci]
		if caller.finish == finishNone {
			caller.dirty = true
			caller.finish = finishTForCall
			caller.finishReg = a
		}
	} else if th.nframe == ev.ci+1 {
		// callSlow completed inline or unwound via yieldable precover without leaving a
		// callee frame above ev.ci: release OP_TFORCALL's slot and restore caller top.
		s.releaseFrameCallDepth(th, ev.ci, true, false)
		if end := ev.base + int(ev.bp.maxStack); th.top < end {
			th.top = end
		}
	}
	return true, nil
}

// refreshCloseErrFromSlot restores cf.closeErr after a yieldable __close returns,
// matching PUC-Rio ldo.c:112-123,801-831 (LUA_ERRMEM always uses G(L)->memerrmsg;
// other error statuses read back live stack[errSlot]).
func (s *State) refreshCloseErrFromSlot(th *Thread, cf *callFrame, errSlot int) {
	if cf.closeStatus < closeErrRun {
		return
	}
	if cf.closeStatus == closeErrMem {
		cf.closeErr = StringValue(s.intern.fixedErrorString("not enough memory"))
		return
	}
	if st := th.stackSlice(s.arena); errSlot >= 0 && errSlot < len(st) {
		cf.closeErr = st[errSlot]
	}
}

// resumeCloseTBC continues closing remaining <close> TBC vars in a yieldable loop.
func (s *State) resumeCloseTBC(th *Thread, cf *callFrame, entryDepth int) (bool, error) {
	cfIdx := th.nframe - 1
	level := cf.closeLevel
	for {
		idx, ok := th.popTBCAtOrAbove(s.arena, level)
		if !ok {
			break
		}
		if th.tbcMetaHead != 0 {
			s.freeThreadCloseSlotsAtOrAbove(th, idx)
		}
		obj := th.stackSlice(s.arena)[idx]
		tm := s.getTMByObj(obj, TMClose)
		// Match PUC-Rio lfunc.c:145-162 (prepcallclosemth):
		//   - LUA_OK (OP_CLOSE, closeResume == 0): L->top = idx + 1, 1 arg (obj)
		//   - CLOSEKTOP (OP_RETURN, closeResume == 1): keep L->top (>= idx + 1), 1 arg (obj)
		//   - Error unwind (closeStatus >= closeErrRun / closeResume == 2): st[idx+1] = err, L->top = idx + 2, 2 args (obj, err)
		closeHasErr := cf.closeStatus >= closeErrRun
		closeErr := cf.closeErr
		if cf.closeStatus == closeErrMem {
			closeErr = StringValue(s.intern.fixedErrorString("not enough memory"))
		}
		var slot, nArgs int
		if closeHasErr {
			slot = idx + 2
			nArgs = 2
		} else if cf.closeResume == 1 {
			slot = max(th.top, idx+1)
			nArgs = 1
		} else {
			slot = idx + 1
			nArgs = 1
		}
		th.top = slot
		// Match lfunc.c:107-120 (callclosemethod -> luaD_call -> ccall): increment & check
		// nCcalls BEFORE rejecting nil/non-callable __close or resolving __call chains.
		savedNCcalls, cerr := s.enterCallDepth()
		if cerr != nil {
			return false, cerr
		}
		if err := s.ensureStackWithRoots(th, slot+1+nArgs+8, tm, nil); err != nil {
			s.nCcalls = savedNCcalls
			return false, err
		}
		st := th.stackSlice(s.arena)
		if closeHasErr {
			st[idx+1] = closeErr
		}
		st[slot] = tm
		st[slot+1] = st[idx]
		if closeHasErr {
			st[slot+2] = closeErr
		}
		th.top = slot + 1 + nArgs
		th.noteStack(th.top)
		// Now that st[idx+1] roots the live error object on the thread stack, record oldTop
		// (so debug.setlocal/SetLocal can identify the exact active error slot idx+1 == oldTop-1)
		// and clear the duplicate cf.closeErr root so replacing st[idx+1] lets GC collect immediately.
		if closeHasErr {
			cf = &th.framesSlice(s.arena)[cfIdx]
			cf.oldTop = slot
			cf.closeErr = NilValue()
		}
		var extraDepth uint8
		if !tm.IsClosure() && !tm.IsNative() {
			var rerr error
			tm, nArgs, extraDepth, rerr = s.resolveCallChainOnStack(th, slot, nArgs)
			if rerr != nil {
				rerr = s.handleNativeCallError(th, rerr)
				s.nCcalls = savedNCcalls
				return false, rerr
			}
		}
		if tm.IsClosure() {
			s.attachFrameCallDepth(th, cfIdx, true)
			cf = &th.framesSlice(s.arena)[cfIdx]
			cf.dirty = true
			cf.oldTop = slot
			cf.finish = finishClose
			cl := s.asClosure(tm)
			if err := th.pushLuaFrame(s, cl, slot, nArgs, 0); err != nil {
				fillNil(th.stackSlice(s.arena)[slot : slot+1+nArgs])
				th.top = slot
				th.framesSlice(s.arena)[cfIdx].finish = finishNone
				s.releaseFrameCallDepth(th, cfIdx, true, false)
				return false, err
			}
			if extraDepth != 0 {
				f := &th.framesSlice(s.arena)[th.nframe-1]
				f.extraArgs = extraDepth
				f.dirty = true
			}
			if herr := s.fireLuaCallHook(th, cl); herr != nil {
				return false, herr
			}
			return false, nil
		}
		if intr := s.flatIntrinsicKind(tm); intr != intrNone {
			s.attachFrameCallDepth(th, cfIdx, true)
			cf = &th.framesSlice(s.arena)[cfIdx]
			cf.dirty = true
			cf.oldTop = slot
			cf.finish = finishClose
			_, perr := s.dispatchFlatIntrinsic(th, intr, slot, nArgs, 0, entryDepth, extraDepth)
			if s.collector == nil {
				s.nCcalls = savedNCcalls
				return false, ErrStateClosed
			}
			if perr != nil {
				if errors.Is(perr, errYieldSentinel) {
					return false, errYieldSentinel
				}
				perr = s.handleNativeCallError(th, perr)
				if th.nframe > cfIdx {
					th.framesSlice(s.arena)[cfIdx].finish = finishNone
					s.releaseFrameCallDepth(th, cfIdx, true, true)
				}
				return false, perr
			}
			return false, nil
		}
		_, pushed, err := s.callNativeFrame(th, tm, slot, nArgs, 0, extraDepth, entryDepth)
		if s.collector == nil {
			s.nCcalls = savedNCcalls
			return false, ErrStateClosed
		}
		if pushed {
			s.attachFrameCallDepth(th, cfIdx, true)
			cf = &th.framesSlice(s.arena)[cfIdx]
			cf.dirty = true
			cf.oldTop = slot
			cf.finish = finishClose
			return false, nil
		}
		if err != nil {
			err = s.handleNativeCallError(th, err)
		}
		s.nCcalls = savedNCcalls
		cf = &th.framesSlice(s.arena)[cfIdx]
		if errors.Is(err, errYieldSentinel) {
			cf.dirty = true
			cf.oldTop = slot
			cf.finish = finishClose
			cf.callDepthGen = 0
			return false, errYieldSentinel
		}
		if err != nil {
			return false, err
		}
		if cf.closeStatus >= closeErrRun {
			s.refreshCloseErrFromSlot(th, cf, idx+1)
		}
		th.top = slot
	}
	// All TBC vars >= level are closed!
	cf = &th.framesSlice(s.arena)[cfIdx]
	if cf.closeResume == 2 {
		// Finish protected-call error unwind after yieldable TBC close (locals.lua:1015)!
		if err := s.finishPCallError(th, cfIdx, cf.closeErr); err != nil {
			return false, err
		}
		if s.collector == nil {
			return false, ErrStateClosed
		}
		return false, nil
	}
	if cf.closeResume == 1 {
		// Finish pending OP_RETURN or frameNative return (fire return hook while cf is still on top of stack, locals.lua:852, ldo.c:586).
		if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
			if end := cf.closeRetSrc + cf.closeRetN; th.top < end {
				th.top = end
			}
			if herr := s.fireHookTransfer(th, HookReturn, -1, s.luaFrameTop(th), cf.closeRetSrc-cf.base+1, cf.closeRetN); herr != nil {
				return false, herr
			}
			if s.collector == nil {
				return false, ErrStateClosed
			}
			cf = &th.framesSlice(s.arena)[cfIdx]
		}
		isNative := cf.kind == frameNative
		funcIdx := cf.funcIdx
		nres := cf.nresults
		srcStart := cf.closeRetSrc
		n := cf.closeRetN
		oldEnd := max(th.top, srcStart+n)
		if nres < 0 {
			if err := th.ensureStack(s, funcIdx+n+4); err != nil {
				return false, err
			}
			th.nframe--
			st := th.stackSlice(s.arena)
			copy(st[funcIdx:funcIdx+n], st[srcStart:srcStart+n])
			th.top = funcIdx + n
			if isNative {
				if end := min(oldEnd, len(st)); th.top < end {
					fillNil(st[th.top:end])
				}
			}
		} else {
			if err := th.ensureStack(s, funcIdx+nres+4); err != nil {
				return false, err
			}
			th.nframe--
			st := th.stackSlice(s.arena)
			cp := min(n, nres)
			copy(st[funcIdx:funcIdx+cp], st[srcStart:srcStart+cp])
			if cp < nres {
				fillNil(st[funcIdx+cp : funcIdx+nres])
			}
			th.top = funcIdx + nres
			if isNative {
				if end := min(oldEnd, len(st)); th.top < end {
					fillNil(st[th.top:end])
				}
				s.restoreCallerLuaTop(th)
			}
		}
		s.syncCallerOldPC(th)
		return false, nil
	}
	return true, nil
}

//go:noinline
func (s *State) forPrepSlow(regs *[256]Value, a uint8) (bool, error) {
	origInit, origLim, origStep := regs[a], regs[a+1], regs[a+2]
	if bothInt(origInit, origStep) {
		initV := origInit.Int()
		step := origStep.Int()
		if step == 0 {
			return false, fmt.Errorf("'for' step is zero")
		}
		plim := s.coerceNumber(origLim)
		var lim int64
		var ok bool
		if plim.IsInt() {
			lim, ok = plim.Int(), true
		} else if plim.IsFloat() {
			f := plim.Float()
			if step < 0 {
				lim, ok = floatToIntCeil(f)
			} else {
				lim, ok = floatToIntFloor(f)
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
				return false, fmt.Errorf("bad 'for' limit (number expected, got %s)", s.vmObjTypeName(plim))
			}
		} else {
			return false, fmt.Errorf("bad 'for' limit (number expected, got %s)", s.vmObjTypeName(plim))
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
			cnt /= uint64(-(step + 1)) + 1
		}
		regs[a].setInt(int64(cnt))
		regs[a+1].setInt(step)
		regs[a+2].setInt(initV)
		return false, nil
	}
	plim := s.coerceNumber(origLim)
	pstep := s.coerceNumber(origStep)
	pinit := s.coerceNumber(origInit)
	lim, ok := plim.ToFloat()
	if !ok {
		return false, fmt.Errorf("bad 'for' limit (number expected, got %s)", s.vmObjTypeName(plim))
	}
	step, ok := pstep.ToFloat()
	if !ok {
		return false, fmt.Errorf("bad 'for' step (number expected, got %s)", s.vmObjTypeName(pstep))
	}
	initV, ok := pinit.ToFloat()
	if !ok {
		return false, fmt.Errorf("bad 'for' initial value (number expected, got %s)", s.vmObjTypeName(pinit))
	}
	if step == 0 {
		return false, fmt.Errorf("'for' step is zero")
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

func (s *State) markTBCSlot(th *Thread, ev *frameEnv, reg, pc int) error {
	th.top = ev.base + int(ev.bp.maxStack)
	err := th.markTBC(s, ev.base+reg)
	if err == errNonClosableValue {
		if name, ok := findLocalName(ev.bp.proto, reg+1, pc); ok {
			return fmt.Errorf("variable '%s' got a non-closable value", name)
		}
		return &LuaError{Val: StringValue(s.intern.fixedErrorString("variable '?' got a non-closable value"))}
	}
	return err
}

//go:noinline
func (s *State) coldOp(th *Thread, ev *frameEnv, ipc int, w bytecode.Instruction, regs *[256]Value, entryDepth int) (coldAction, int, error) {
	if bytecode.OpCode(w&0x7f) != bytecode.OP_TAILCALL {
		th.highStack = th.stackSize()
		th.highFrames = th.framesLen()
	}
	act, newPC, err := s.coldOpImpl(th, ev, ipc, w, regs, entryDepth)
	if err == nil && th.closeSelfPending {
		err = errCoroCloseSelf
	}
	if err != nil {
		if s.handleError(th, entryDepth, err) {
			return coldReload, 0, nil
		}
		if uerr := th.takeUncaughtErr(s); uerr != nil {
			err = uerr
		}
		if th.closeSelfPending {
			return coldContinue, 0, errCoroCloseSelf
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
		tv := uv.get(s)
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
			if OptimizeEnabled && t.hasHash() {
				if icSlots := ev.bp.icSlots; uint(pc-1) < uint(len(icSlots)) {
					if icAt(ev.bp.ic, icSlots[pc-1]).setTabUpFast(s, t, val) {
						return coldContinue, pc, nil
					}
				}
			}
			key := s.asString(ev.consts[b])
			if slot, ok := t.trySetExistingStr(s, key, val); ok {
				if OptimizeEnabled && slot >= 0 && !t.isProto() && !val.IsNil() {
					if icSlots := ev.bp.icSlots; uint(pc-1) < uint(len(icSlots)) {
						icAt(ev.bp.ic, icSlots[pc-1]).setEnvSlotFor(s, t, int32(slot), !t.hasMeta())
					}
				}
				return coldContinue, pc, nil
			}
			if !t.hasMeta() {
				top, aerr := s.anchorSetTarget(th, ev, t, ev.consts[b], val)
				if aerr != nil {
					return coldContinue, pc, aerr
				}
				if err := t.RawSetStr(s, key, val); err != nil {
					return coldContinue, pc, err
				}
				th.top = top
				if OptimizeEnabled && t.shapeRef == arena.NullRef && !t.isProto() && !val.IsNil() {
					if icSlots := ev.bp.icSlots; uint(pc-1) < uint(len(icSlots)) {
						if slot, ok := t.hashFindStrSlot(s, key); ok {
							icAt(ev.bp.ic, icSlots[pc-1]).setEnvSlotFor(s, t, int32(slot), true)
						}
					}
				}
				return coldContinue, pc, nil
			}
		}
		pushed, err := s.finishSetYieldable(th, ev, tv, ev.consts[b], val, NilValue())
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
		th.top = ev.base + int(a) + 1
		t, err := s.NewTable(nseq, nrec)
		if err != nil {
			return coldContinue, pc, err
		}
		regs[a] = TableValue(t)
		if th.closeSelfPending {
			return coldContinue, pc, errCoroCloseSelf
		}
		if s.gcCheckOp() {
			if err := s.gcStepNow(ev.base + int(a) + 1); err != nil {
				return coldContinue, pc, err
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_ADDK, bytecode.OP_SUBK, bytecode.OP_MULK, bytecode.OP_DIVK:
		rb, kc := regs[uint8(w>>bytecode.PosB)], ev.consts[uint8(w>>bytecode.PosC)]
		if rb.IsNumber() && kc.IsNumber() {
			fb, _ := rb.ToFloat()
			fc, _ := kc.ToFloat()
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
			fb, _ := rb.ToFloat()
			fc, _ := rc.ToFloat()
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
		if bothInt(rb, kc) {
			r, err := intMod(rb.Int(), kc.Int())
			if err != nil {
				th.top = ev.base + int(ev.bp.maxStack)
				return coldContinue, pc, err
			}
			regs[a].setInt(r)
			return coldContinue, pc + 1, nil
		}
		if rb.IsNumber() && kc.IsNumber() {
			fb, _ := rb.ToFloat()
			fc, _ := kc.ToFloat()
			regs[a].setFloat(floatMod(fb, fc))
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_POWK:
		rb, kc := regs[uint8(w>>bytecode.PosB)], ev.consts[uint8(w>>bytecode.PosC)]
		if rb.IsNumber() && kc.IsNumber() {
			fb, _ := rb.ToFloat()
			fc, _ := kc.ToFloat()
			regs[a].setFloat(math.Pow(fb, fc))
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_IDIVK:
		rb, kc := regs[uint8(w>>bytecode.PosB)], ev.consts[uint8(w>>bytecode.PosC)]
		if bothInt(rb, kc) {
			r, err := intDiv(rb.Int(), kc.Int())
			if err != nil {
				th.top = ev.base + int(ev.bp.maxStack)
				return coldContinue, pc, err
			}
			regs[a].setInt(r)
			return coldContinue, pc + 1, nil
		}
		if rb.IsNumber() && kc.IsNumber() {
			fb, _ := rb.ToFloat()
			fc, _ := kc.ToFloat()
			regs[a].setFloat(math.Floor(fb / fc))
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_BANDK:
		rb, kc := regs[uint8(w>>bytecode.PosB)], ev.consts[uint8(w>>bytecode.PosC)]
		if i1, ok := rb.ToInt(); ok {
			regs[a].setInt(i1 & kc.Int())
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_BORK:
		rb, kc := regs[uint8(w>>bytecode.PosB)], ev.consts[uint8(w>>bytecode.PosC)]
		if i1, ok := rb.ToInt(); ok {
			regs[a].setInt(i1 | kc.Int())
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_BXORK:
		rb, kc := regs[uint8(w>>bytecode.PosB)], ev.consts[uint8(w>>bytecode.PosC)]
		if i1, ok := rb.ToInt(); ok {
			regs[a].setInt(i1 ^ kc.Int())
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_SHLI:
		rb := regs[uint8(w>>bytecode.PosB)]
		if ib, ok := rb.ToInt(); ok {
			regs[a].setInt(shiftLeft(int64(w.SC()), ib))
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_SHRI:
		rb := regs[uint8(w>>bytecode.PosB)]
		if ib, ok := rb.ToInt(); ok {
			regs[a].setInt(shiftRight(ib, int64(w.SC())))
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_MOD:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if bothInt(rb, rc) {
			r, err := intMod(rb.Int(), rc.Int())
			if err != nil {
				th.top = ev.base + int(ev.bp.maxStack)
				return coldContinue, pc, err
			}
			regs[a].setInt(r)
			return coldContinue, pc + 1, nil
		}
		if rb.IsNumber() && rc.IsNumber() {
			fb, _ := rb.ToFloat()
			fc, _ := rc.ToFloat()
			regs[a].setFloat(floatMod(fb, fc))
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_POW:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if rb.IsNumber() && rc.IsNumber() {
			fb, _ := rb.ToFloat()
			fc, _ := rc.ToFloat()
			regs[a].setFloat(math.Pow(fb, fc))
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_IDIV:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if bothInt(rb, rc) {
			r, err := intDiv(rb.Int(), rc.Int())
			if err != nil {
				th.top = ev.base + int(ev.bp.maxStack)
				return coldContinue, pc, err
			}
			regs[a].setInt(r)
			return coldContinue, pc + 1, nil
		}
		if rb.IsNumber() && rc.IsNumber() {
			fb, _ := rb.ToFloat()
			fc, _ := rc.ToFloat()
			regs[a].setFloat(math.Floor(fb / fc))
			return coldContinue, pc + 1, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_BAND:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if i1, ok := rb.ToInt(); ok {
			if i2, ok := rc.ToInt(); ok {
				regs[a].setInt(i1 & i2)
				return coldContinue, pc + 1, nil
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_BOR:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if i1, ok := rb.ToInt(); ok {
			if i2, ok := rc.ToInt(); ok {
				regs[a].setInt(i1 | i2)
				return coldContinue, pc + 1, nil
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_BXOR:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if i1, ok := rb.ToInt(); ok {
			if i2, ok := rc.ToInt(); ok {
				regs[a].setInt(i1 ^ i2)
				return coldContinue, pc + 1, nil
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_SHL:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if i1, ok := rb.ToInt(); ok {
			if i2, ok := rc.ToInt(); ok {
				regs[a].setInt(shiftLeft(i1, i2))
				return coldContinue, pc + 1, nil
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_SHR:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if i1, ok := rb.ToInt(); ok {
			if i2, ok := rc.ToInt(); ok {
				regs[a].setInt(shiftRight(i1, i2))
				return coldContinue, pc + 1, nil
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_BNOT:
		b := uint8(w >> bytecode.PosB)
		rb := regs[b]
		if ib, ok := rb.ToInt(); ok {
			regs[a].setInt(^ib)
			return coldContinue, pc, nil
		}
		f := s.getTMByObj(rb, TMBnot)
		if f.IsNil() {
			th.top = ev.base + int(ev.bp.maxStack)
			if rb.IsFloat() {
				return coldContinue, pc, fmt.Errorf("number%s has no integer representation", s.pushVarInfo(th, ev.bp.proto, ipc, int(b)))
			}
			return coldContinue, pc, fmt.Errorf("attempt to perform bitwise operation on a %s value%s", s.vmObjTypeName(rb), s.pushVarInfo(th, ev.bp.proto, ipc, int(b)))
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
			th.top = ev.base + int(ev.bp.maxStack)
			return coldContinue, pc, fmt.Errorf("attempt to perform arithmetic on a %s value%s", s.vmObjTypeName(rb), s.pushVarInfo(th, ev.bp.proto, ipc, int(b)))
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
		tm := s.getTMByObj(rb, TMLen)
		if tm.IsNil() {
			if rb.IsTable() {
				regs[a].setInt(s.asTable(rb).Len(s))
				return coldContinue, pc, nil
			}
			th.top = ev.base + int(ev.bp.maxStack)
			return coldContinue, pc, fmt.Errorf("attempt to get length of a %s value%s", s.vmObjTypeName(rb), s.pushVarInfo(th, ev.bp.proto, ipc, int(b)))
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
			th.top = ev.base + int(ev.bp.maxStack)
			return coldContinue, pc, s.mmBinError(th, ev.bp.proto, ipc-1, tm, p1, p2, int(a), int(b))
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
			th.top = ev.base + int(ev.bp.maxStack)
			return coldContinue, pc, s.mmBinError(th, ev.bp.proto, ipc-1, tm, p1, p2, r1, r2)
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
			th.top = ev.base + int(ev.bp.maxStack)
			return coldContinue, pc, s.mmBinError(th, ev.bp.proto, ipc-1, tm, p1, p2, r1, r2)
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
		th.top = ev.base + int(ev.bp.maxStack)
		level := ev.base + int(a)
		th.closeUpvals(s, level)
		if th.hasTBCAtOrAbove(level) {
			cf := &th.framesSlice(s.arena)[ev.ci]
			cf.dirty = true
			cf.closeLevel = level
			cf.closeStatus = closeOK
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
		return coldContinue, pc, s.markTBCSlot(th, ev, int(a), pc)

	case bytecode.OP_TFORPREP:
		tmp := regs[a+3]
		regs[a+3] = regs[a+2]
		regs[a+2] = tmp
		if err := s.markTBCSlot(th, ev, int(a)+2, pc); err != nil {
			return coldContinue, pc, err
		}
		callPC := pc + w.Bx()
		// When hooks or async interrupts are active, fall straight into OP_TFORCALL;
		// otherwise return to the main loop to reuse the zero-alloc inline ipairs fast path.
		if th.hookMask != 0 || s.intrFlag != nil {
			return s.tforPrepHookedStep(th, ev, callPC)
		}
		return coldContinue, callPC, nil

	case bytecode.OP_EQ:
		th.top = ev.base + int(ev.bp.maxStack)
		ra, rb := regs[a], regs[uint8(w>>bytecode.PosB)]
		eq := s.RawEqual(ra, rb)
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
		eq := s.RawEqual(ra, rb)
		if eq != w.K() {
			pc++
		} else {
			pc += 1 + ev.insns.at(pc).SJ()
		}
		return coldContinue, pc, nil

	case bytecode.OP_LT:
		ra, rb := regs[a], regs[uint8(w>>bytecode.PosB)]
		if ra.IsInt() && rb.IsFloat() {
			cond := ltIntFloat(ra.Int(), rb.Float())
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			return coldContinue, pc, nil
		}
		if ra.IsFloat() && rb.IsInt() {
			cond := ltFloatInt(ra.Float(), rb.Int())
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			return coldContinue, pc, nil
		}
		th.top = ev.base + int(ev.bp.maxStack)
		if ra.IsString() && rb.IsString() {
			cond := s.strVal(ra) < s.strVal(rb)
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
		if ra.IsInt() && rb.IsFloat() {
			cond := leIntFloat(ra.Int(), rb.Float())
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			return coldContinue, pc, nil
		}
		if ra.IsFloat() && rb.IsInt() {
			cond := leFloatInt(ra.Float(), rb.Int())
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			return coldContinue, pc, nil
		}
		th.top = ev.base + int(ev.bp.maxStack)
		if ra.IsString() && rb.IsString() {
			cond := s.strVal(ra) <= s.strVal(rb)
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
		th.top = ev.base + int(ev.bp.maxStack)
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
		if !fn.IsClosure() && !fn.IsNative() {
			th.top = srcStart + 1 + nargs
			var rerr error
			fn, nargs, extraDepth, rerr = s.resolveCallChainOnStack(th, srcStart, nargs)
			if rerr != nil {
				return coldContinue, pc, rerr
			}
		}
		if fn.IsClosure() {
			callee := s.asClosure(fn)
			p := s.boundProtoOf(callee).proto
			// Match PUC-Rio ldo.c:682 (luaD_pretailcall): checkstackp(L, fsize - delta, func)
			// while L->top == srcStart + 1 + nargs.
			delta := (ev.base - 1) - funcIdx
			if err := th.ensureStack(s, srcStart+1+nargs+int(p.MaxStackSize)-delta); err != nil {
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
			th.noteStack(max(th.top, srcStart+1+nargs))
			cf = &th.framesSlice(s.arena)[ev.ci]
			s.setFrameClosure(cf, callee)
			cf.base = newBase
			cf.pc = 0
			cf.dirty = true
			cf.nextraargs = 0
			s.setFrameVarargTab(cf, nil)
			// Match PUC-Rio ldo.c:680-697 (luaD_pretailcall): Lua tailcalls reuse the caller's
			// CallInfo, setting CIST_TAIL while preserving the original CIST_CCMT (extraArgs).
			cf.isTailCall = true
			cf.oldPC = -1
			if th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook {
				if !(p.IsVararg() && len(p.Code) > 0 && p.Code[0].Op() == bytecode.OP_VARARGPREP) {
					if herr := s.fireHookTransfer(th, HookTailCall, -1, s.luaFrameTop(th), 1, int(p.NumParams)); herr != nil {
						return coldContinue, pc, herr
					}
				}
			}
			return coldReload, 0, nil
		}
		// Tailcall to native (keep caller Lua frame alive per PUC-Rio lvm.c OP_TAILCALL -> C).
		nf := s.asNative(fn)
		nextIsMatchingRet := pc < len(ev.bp.proto.Code) &&
			ev.bp.proto.Code[pc].Op() == bytecode.OP_RETURN &&
			ev.bp.proto.Code[pc].A() == int(a) &&
			ev.bp.proto.Code[pc].B() == 0
		if nf.Intrinsic == intrPCall || nf.Intrinsic == intrXPCall {
			isXP := nf.Intrinsic == intrXPCall
			callerCF := &th.framesSlice(s.arena)[ev.ci]
			callerCF.pc = pc
			if !nextIsMatchingRet {
				callerCF.dirty = true
				callerCF.finish = finishTailReturn
				callerCF.oldTop = srcStart
			}
			pushed, err := s.pushProtectedCallMode(th, srcStart, nargs, -1, isXP, entryDepth, false, extraDepth)
			if err != nil {
				if errors.Is(err, errYieldSentinel) {
					return coldContinue, pc, errYieldSentinel
				}
				if !nextIsMatchingRet && th.nframe > ev.ci {
					th.framesSlice(s.arena)[ev.ci].finish = finishNone
				}
				return coldContinue, pc, err
			}
			if pushed || !nextIsMatchingRet {
				return coldReload, 0, nil
			}
			return coldContinue, pc, nil
		}
		if nf.Intrinsic == intrDoFile || nf.Intrinsic == intrPairs {
			callerCF := &th.framesSlice(s.arena)[ev.ci]
			callerCF.pc = pc
			if !nextIsMatchingRet {
				callerCF.dirty = true
				callerCF.finish = finishTailReturn
				callerCF.oldTop = srcStart
			}
			pushed, perr := s.dispatchFlatSlow(th, nf.Intrinsic, srcStart, nargs, -1, entryDepth, extraDepth)
			if perr != nil {
				if errors.Is(perr, errYieldSentinel) {
					return coldContinue, pc, errYieldSentinel
				}
				if !nextIsMatchingRet && th.nframe > ev.ci {
					th.framesSlice(s.arena)[ev.ci].finish = finishNone
				}
				return coldContinue, pc, perr
			}
			if pushed || !nextIsMatchingRet {
				return coldReload, 0, nil
			}
			return coldContinue, pc, nil
		}
		nres := th.framesSlice(s.arena)[ev.ci].nresults
		th.framesSlice(s.arena)[ev.ci].pc = pc
		var (
			res    []Value
			rv     Value
			pushed bool
			err    error
		)
		isFast := nf.FastFn != nil
		if isFast {
			rv, pushed, err = s.callNativeFrameFast(th, nf, fn, srcStart, nargs, -1, extraDepth, entryDepth)
		} else {
			res, pushed, err = s.callNativeFrame(th, fn, srcStart, nargs, -1, extraDepth, entryDepth)
		}
		if pushed {
			if !nextIsMatchingRet {
				callerCF := &th.framesSlice(s.arena)[ev.ci]
				callerCF.dirty = true
				callerCF.finish = finishTailReturn
				callerCF.oldTop = srcStart
			}
			return coldReload, 0, nil
		}
		if err != nil {
			if errors.Is(err, errYieldSentinel) {
				callerCF := &th.framesSlice(s.arena)[ev.ci]
				callerCF.dirty = true
				if !nextIsMatchingRet {
					callerCF.finish = finishTailReturn
					callerCF.oldTop = srcStart
				}
				return coldContinue, pc, errYieldSentinel
			}
			handled, cerr := s.catchSlow(th, ev, false, err)
			if handled {
				return coldReload, 0, nil
			}
			return coldContinue, pc, cerr
		}
		if th.hookMask == 0 {
			if isFast {
				if err := th.placeSingleResult(s, funcIdx, rv, nres); err != nil {
					return coldContinue, pc, err
				}
			} else if err := th.placeResults(s, funcIdx, res, nres); err != nil {
				return coldContinue, pc, err
			}
			th.nframe--
			if th.nframe <= entryDepth {
				return coldReturn, 0, nil
			}
			return coldReload, 0, nil
		}
		// Fire caller Lua frame's return hook before popping it (matching Lua 5.5 lvm.c OP_TAILCALL + OP_RETURN).
		if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
			if isFast {
				if serr := s.ensureStackWithRoots(th, srcStart+5, rv, nil); serr != nil {
					return coldContinue, pc, serr
				}
				th.stackSlice(s.arena)[srcStart] = rv
				if end := srcStart + 1; th.top < end {
					th.top = end
				}
				callerCF := &th.framesSlice(s.arena)[ev.ci]
				if herr := s.fireHookTransfer(th, HookReturn, -1, s.luaFrameTop(th), srcStart-callerCF.base+1, 1); herr != nil {
					return coldContinue, pc, herr
				}
				rv = th.stackSlice(s.arena)[srcStart]
			} else {
				if serr := s.ensureStackWithRoots(th, srcStart+len(res)+4, NilValue(), res); serr != nil {
					return coldContinue, pc, serr
				}
				copy(th.stackSlice(s.arena)[srcStart:srcStart+len(res)], res)
				if end := srcStart + len(res); th.top < end {
					th.top = end
				}
				th.noteStack(srcStart + len(res))
				callerCF := &th.framesSlice(s.arena)[ev.ci]
				if herr := s.fireHookTransfer(th, HookReturn, -1, s.luaFrameTop(th), srcStart-callerCF.base+1, len(res)); herr != nil {
					return coldContinue, pc, herr
				}
				if len(res) > 0 {
					copy(res, th.stackSlice(s.arena)[srcStart:srcStart+len(res)])
				}
			}
		}
		if isFast {
			if err := th.placeSingleResult(s, funcIdx, rv, nres); err != nil {
				return coldContinue, pc, err
			}
		} else if err := th.placeResults(s, funcIdx, res, nres); err != nil {
			return coldContinue, pc, err
		}
		th.nframe--
		if th.hookMask != 0 {
			s.syncCallerOldPCSlow(th)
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
			if th.hasTBCAtOrAbove(ev.base) {
				// Yieldable TBC close before completing return!
				// Match PUC-Rio lvm.c:1778-1780: protect ci->top and multret return values while closing TBC variables.
				if minTop := max(ev.base+int(ev.bp.maxStack), srcStart+n); th.top < minTop {
					th.top = minTop
				}
				cf.dirty = true
				cf.closeLevel = ev.base
				cf.closeStatus = closeOK
				cf.closeResume = 1
				cf.closeRetSrc = srcStart
				cf.closeRetN = n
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
			if herr := s.fireHookTransfer(th, HookReturn, -1, s.luaFrameTop(th), srcStart-cf.base+1, n); herr != nil {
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
			th.nframe--
			st := th.stackSlice(s.arena)
			copy(st[funcIdx:funcIdx+n], st[srcStart:srcStart+n])
			th.top = funcIdx + n
		} else {
			if err := th.ensureStack(s, funcIdx+nres+4); err != nil {
				return coldContinue, pc, err
			}
			th.nframe--
			st := th.stackSlice(s.arena)
			cp := min(n, nres)
			copy(st[funcIdx:funcIdx+cp], st[srcStart:srcStart+cp])
			if cp < nres {
				fillNil(st[funcIdx+cp : funcIdx+nres])
			}
			th.top = funcIdx + nres
		}
		if th.hookMask != 0 {
			s.syncCallerOldPCSlow(th)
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
		} else {
			th.top = ev.base + int(ev.bp.maxStack)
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
		if target := uint64(last) + uint64(n); target > uint64(t.arrCap) {
			if target > maxArrSize {
				return coldContinue, pc, fmt.Errorf("table overflow")
			}
			if err := t.resizeArray(s, uint32(target)); err != nil {
				return coldContinue, pc, err
			}
			t = s.asTable(th.stackSlice(s.arena)[ev.base+int(a)])
		}
		for i := 1; i <= n; i++ {
			if err := t.RawSetInt(s, int64(last+i), th.stackSlice(s.arena)[ev.base+int(a)+i]); err != nil {
				return coldContinue, pc, err
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_CLOSURE:
		th.top = ev.base + int(ev.bp.maxStack)
		bx := w.Bx()
		cl, err := s.newSubClosure(th, ev.bp, ev.cl, ev.base, bx)
		if err != nil {
			return coldContinue, pc, err
		}
		regs[a] = ClosureValue(cl)
		if th.closeSelfPending {
			return coldContinue, pc, errCoroCloseSelf
		}
		if s.gcCheckOp() {
			if err := s.gcStepNow(ev.base + int(a) + 1); err != nil {
				return coldContinue, pc, err
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_VARARGPREP:
		cf := &ev.frames[ev.ci]
		st := ev.stack
		p := ev.bp.proto
		nparams := int(ev.bp.numParams)
		maxStack := int(ev.bp.maxStack)
		oldBase := cf.base
		nactual := max(0, th.top-oldBase)
		if oldBase+nactual > len(st) {
			nactual = max(0, len(st)-oldBase)
		}
		if nactual < nparams {
			fillNil(st[oldBase+nactual : oldBase+nparams])
			nactual = nparams
		}
		nextra := nactual - nparams
		if p.Flag&bytecode.PFVarargTable != 0 {
			vt, err := s.NewTable(nextra, 1)
			if err != nil {
				return coldContinue, pc, err
			}
			for i := 0; i < nextra; i++ {
				if err := vt.RawSetInt(s, int64(i+1), th.stackSlice(s.arena)[oldBase+nparams+i]); err != nil {
					return coldContinue, pc, err
				}
			}
			if err := s.rawSetStrVal(vt, "n", IntValue(int64(nextra))); err != nil {
				return coldContinue, pc, err
			}
			if err := s.ensureStackWithRoots(th, oldBase+maxStack, TableValue(vt), nil); err != nil {
				return coldContinue, pc, err
			}
			st = th.stackSlice(s.arena)
			st[oldBase+nparams] = TableValue(vt)
			if maxStack > nparams+1 {
				fillNil(st[oldBase+nparams+1 : oldBase+maxStack])
			}
			cf = &th.framesSlice(s.arena)[ev.ci]
			cf.dirty = true
			s.setFrameVarargTab(cf, vt)
			cf.nextraargs = nextra
			th.top = oldBase + maxStack
			th.noteStack(th.top)
			needReload := false
			if s.gcCheckOp() {
				if err := s.gcStepNow(th.top); err != nil {
					return coldContinue, pc, err
				}
				needReload = true
			}
			if th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook {
				if herr := s.fireVarargPrepCallHook(th, ev.ci, pc, nparams); herr != nil {
					return coldContinue, pc, herr
				}
				needReload = true
			}
			if needReload {
				return coldReload, 0, nil
			}
			return coldContinue, pc, nil
		}
		// Match PUC-Rio ltm.c:255-269 (buildhiddenargs): always copy func + fixed params
		// above the hidden extra arguments (even when nextra == 0) so ci->func shifts to
		// newFunc = oldBase + nactual, fixed arg slots are cleared to nil, and parent frames
		// see the exact shifted call boundary via frames[i+1].base - 1.
		newFunc := oldBase + nactual
		newBase := newFunc + 1
		newTop := newBase + maxStack
		if newTop > th.stackLen-stackSlack {
			if err := th.ensureStack(s, newTop); err != nil {
				return coldContinue, pc, err
			}
			st = th.stackSlice(s.arena)
			ev.stack = st
			ev.frames = th.framesSlice(s.arena)
			cf = &ev.frames[ev.ci]
		}
		st[newFunc] = st[cf.funcIdx]
		for i := range nparams {
			st[newBase+i] = st[oldBase+i]
			st[oldBase+i] = NilValue()
		}
		for i := newBase + nparams; i < newTop; i++ {
			st[i] = NilValue()
		}
		cf.base = newBase
		cf.nextraargs = nextra
		ev.base = newBase
		th.top = newTop
		if newTop > th.highStack {
			th.highStack = newTop
		}
		if th.hookMask&HookMaskCall != 0 && !th.inHook && !th.suppressHook {
			if herr := s.fireVarargPrepCallHook(th, ev.ci, pc, nparams); herr != nil {
				return coldContinue, pc, herr
			}
			return coldReload, 0, nil
		}
		return coldContinue, pc, nil

	case bytecode.OP_VARARG:
		th.top = ev.base + int(ev.bp.maxStack)
		cf := &ev.frames[ev.ci]
		want := int(uint8(w>>bytecode.PosC)) - 1
		if w.K() {
			vtv := regs[uint8(w>>bytecode.PosB)]
			if !vtv.IsTable() {
				return coldContinue, pc, fmt.Errorf("vararg table expected")
			}
			vt := s.asTable(vtv)
			str2, err := s.InternKey("n")
			if err != nil {
				return coldContinue, pc, err
			}
			nv := vt.RawGetStr(s, str2)
			if !nv.IsInt() || nv.Int() < 0 || nv.Int() > math.MaxInt32/2 {
				return coldContinue, pc, fmt.Errorf("vararg table has no proper 'n'")
			}
			n := int(nv.Int())
			open := want < 0
			if open {
				want = n
			}
			if err := th.ensureStack(s, ev.base+int(a)+want+4); err != nil {
				return coldContinue, pc, err
			}
			if open {
				th.top = ev.base + int(a) + want
			}
			st := th.stackSlice(s.arena)
			for i := 0; i < want; i++ {
				if i < n {
					st[ev.base+int(a)+i] = vt.RawGetInt(s, int64(i+1))
				} else {
					st[ev.base+int(a)+i] = NilValue()
				}
			}
			return coldContinue, pc, nil
		}
		nextra := cf.nextraargs
		if cf.hasVarargTab() || ev.base-1 < nextra {
			return coldContinue, pc, fmt.Errorf("invalid vararg frame")
		}
		if want == 1 {
			if nextra > 0 {
				regs[a] = ev.stack[ev.base-1-nextra]
			} else {
				regs[a] = NilValue()
			}
			return coldContinue, pc, nil
		}
		open := want < 0
		if open {
			want = nextra
		}
		st := ev.stack
		if need := ev.base + int(a) + want + 4; need > th.stackLen-stackSlack {
			if err := th.ensureStack(s, need); err != nil {
				return coldContinue, pc, err
			}
			st = th.stackSlice(s.arena)
			ev.stack = st
		}
		if open {
			th.top = ev.base + int(a) + want
		}
		extraStart := ev.base - 1 - nextra
		for i := 0; i < want; i++ {
			if i < nextra {
				st[ev.base+int(a)+i] = st[extraStart+i]
			} else {
				st[ev.base+int(a)+i] = NilValue()
			}
		}
		return coldContinue, pc, nil

	case bytecode.OP_GETVARG:
		cf := &ev.frames[ev.ci]
		if cf.hasVarargTab() || ev.base-1 < cf.nextraargs {
			return coldContinue, pc, fmt.Errorf("invalid vararg frame")
		}
		rc := regs[uint8(w>>bytecode.PosC)]
		if idx, ok := rc.ToInt(); ok {
			if idx >= 1 && idx <= int64(cf.nextraargs) {
				regs[a] = ev.stack[ev.base-1-cf.nextraargs+int(idx)-1]
			} else {
				regs[a] = NilValue()
			}
		} else if rc.IsString() && s.strVal(rc) == "n" {
			regs[a] = IntValue(int64(cf.nextraargs))
		} else {
			regs[a] = NilValue()
		}
		return coldContinue, pc, nil

	case bytecode.OP_ERRNNIL:
		if !regs[a].IsNil() {
			th.top = ev.base + int(ev.bp.maxStack)
			bx := w.Bx()
			if bx > 0 && bx-1 < len(ev.consts) && ev.consts[bx-1].IsString() {
				return coldContinue, pc, fmt.Errorf("global '%s' already defined", s.strVal(ev.consts[bx-1]))
			}
			return coldContinue, pc, fmt.Errorf("global '?' already defined")
		}
		return coldContinue, pc, nil

	default:
		return coldContinue, pc, fmt.Errorf("unimplemented opcode %s (%d) at pc %d", bytecode.OpNames[op], op, ipc)
	}
}

// cStringPrefix returns s truncated at its first NUL byte (matching C %s / lua_pushstring).
func cStringPrefix(s string) string {
	if i := strings.IndexByte(s, 0); i >= 0 {
		return s[:i]
	}
	return s
}

// objTypeNameVal mirrors lauxlib.c:197-208, 897-910 and lobject.c:603-607:
// returns the C-string display type name (truncated at first NUL when sourced from
// mt.__name) together with any non-nil mt.__name Value left on the stack by
// luaL_getmetafield.
func (s *State) objTypeNameVal(v Value) (string, Value, error) {
	metaVal := NilValue()
	if mt := s.getMetatableOf(v); mt != nil {
		nm, err := s.getMetafieldIn(v, mt, "__name")
		if err != nil {
			return "", NilValue(), err
		}
		if !nm.IsNil() {
			metaVal = nm
			if nm.IsString() {
				return cStringPrefix(s.strVal(nm)), metaVal, nil
			}
		}
	}
	if v.IsLightUD() {
		return "light userdata", metaVal, nil
	}
	return v.TypeName(), metaVal, nil
}

// vmObjTypeName mirrors PUC-Rio ltm.c:91-100 (luaT_objtypename): uses mt.__name
// ONLY for tables and full userdata; other types return their plain Lua type name.
func (s *State) vmObjTypeName(v Value) string {
	var mt *Table
	if v.IsTable() {
		mt = s.asTable(v).Metatable(s)
	} else if v.IsUserdata() {
		mt = s.UserdataMeta(s.asUserdata(v))
	}
	if mt != nil {
		if key, ok := s.LookupString("__name"); ok {
			if nm := mt.RawGetStr(s, key); nm.IsString() {
				return cStringPrefix(s.strVal(nm))
			}
		}
	}
	return v.TypeName()
}

// objTypeName returns Lua 5.5's human-readable type name, honoring mt.__name and "light userdata".
func (s *State) objTypeName(v Value) string {
	if mt := s.getMetatableOf(v); mt != nil {
		if key, ok := s.LookupString("__name"); ok {
			if nm := mt.RawGetStr(s, key); nm.IsString() {
				return cStringPrefix(s.strVal(nm))
			}
		}
	}
	if v.IsLightUD() {
		return "light userdata"
	}
	return v.TypeName()
}

func (s *State) mmBinError(th *Thread, p *bytecode.Proto, pc int, tm TM, p1, p2 Value, r1, r2 int) error {
	bad := p1
	badReg := r1
	switch tm {
	case TMBand, TMBor, TMBxor, TMShl, TMShr, TMBnot:
		// Per Lua 5.5.1 ltm.c:156-160: report non-number operand BEFORE "no integer representation".
		if !p1.IsNumber() {
			return fmt.Errorf("attempt to perform bitwise operation on a %s value%s", s.vmObjTypeName(p1), s.pushVarInfo(th, p, pc, r1))
		}
		if tm != TMBnot && !p2.IsNumber() {
			return fmt.Errorf("attempt to perform bitwise operation on a %s value%s", s.vmObjTypeName(p2), s.pushVarInfo(th, p, pc, r2))
		}
		if _, ok := p1.ToInt(); !ok {
			return fmt.Errorf("number%s has no integer representation", s.pushVarInfo(th, p, pc, r1))
		}
		if tm != TMBnot {
			if _, ok := p2.ToInt(); !ok {
				return fmt.Errorf("number%s has no integer representation", s.pushVarInfo(th, p, pc, r2))
			}
		}
		return fmt.Errorf("attempt to perform bitwise operation on a %s value%s", s.vmObjTypeName(bad), s.pushVarInfo(th, p, pc, badReg))
	default:
		if p1.IsNumber() {
			bad = p2
			badReg = r2
		}
		return fmt.Errorf("attempt to perform arithmetic on a %s value%s", s.vmObjTypeName(bad), s.pushVarInfo(th, p, pc, badReg))
	}
}

func (s *State) compareError(a, b Value) error {
	t1, t2 := s.vmObjTypeName(a), s.vmObjTypeName(b)
	if t1 == t2 {
		return fmt.Errorf("attempt to compare two %s values", t1)
	}
	return fmt.Errorf("attempt to compare %s with %s", t1, t2)
}

// isEmptyShortStr mirrors PUC-Rio lvm.c:671 (isemptystr): only interned short empty strings
// ("") act as a zero-allocation identity in concatenation; empty external strings use
// gcKindLongStr and concatenate like non-empty strings.
func (s *State) isEmptyShortStr(v Value) bool {
	if !v.IsString() {
		return false
	}
	ls := s.asString(v)
	return ls.IsShort() && ls.Len == 0
}

func (s *State) concatYieldable(th *Thread, cf *callFrame, start, n, entryDepth int) (bool, error) {
	// Match PUC-Rio lvm.c:1635-1637 (OP_CONCAT): mark active concat operand end via ProtectNT,
	// run luaV_concat (n >= 1 verified by bytecode verifier), then run a single checkGC.
	th.top = start + n
	return s.concatStep(th, cf, start, start+n-1, entryDepth, false)
}

func (s *State) concatStep(th *Thread, cf *callFrame, start, cur, entryDepth int, skipGC bool) (bool, error) {
	cfIdx := th.nframe - 1
	for cur > start {
		th.top = cur + 1
		st := th.stackSlice(s.arena)
		lhs := st[cur-1]
		rhs := st[cur]
		if (lhs.IsString() || lhs.IsNumber()) && (rhs.IsString() || rhs.IsNumber()) {
			nextCur, err := s.concatStringRun(th, start, cur)
			if err != nil {
				return false, err
			}
			cur = nextCur
			th.top = cur + 1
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
			p := s.boundProtoOf(s.frameClosure(cf)).proto
			return false, fmt.Errorf("attempt to concatenate a %s value%s", s.vmObjTypeName(bad), s.pushVarInfo(th, p, cf.pc-1, badIdx-cf.base))
		}
		// Match lvm.c:1635 + ltm.c:118-132,164-177 -> ldo.c:759-773 (ccall):
		// push __concat call right at active L->top = cur + 1 (NOT cf.base + maxStack),
		// incrementing & checking nCcalls BEFORE resolving __call chains.
		savedNCcalls, cerr := s.enterCallDepth()
		if cerr != nil {
			return false, cerr
		}
		slot := cur + 1
		if err := s.ensureStackWithRoots(th, slot+3+8, tm, nil); err != nil {
			s.nCcalls = savedNCcalls
			return false, err
		}
		st = th.stackSlice(s.arena)
		st[slot] = tm
		st[slot+1] = st[cur-1]
		st[slot+2] = st[cur]
		nArgs := 2
		th.top = slot + 3
		th.noteStack(th.top)
		var extraDepth uint8
		if !tm.IsClosure() && !tm.IsNative() {
			var rerr error
			tm, nArgs, extraDepth, rerr = s.resolveCallChainOnStack(th, slot, 2)
			if rerr != nil {
				rerr = s.handleNativeCallError(th, rerr)
				s.nCcalls = savedNCcalls
				return false, rerr
			}
		}
		if tm.IsClosure() {
			s.attachFrameCallDepth(th, cfIdx, true)
			cf = &th.framesSlice(s.arena)[cfIdx]
			cf.dirty = true
			cf.oldTop = slot
			cf.finish = finishConcat
			cf.finishFlag = skipGC
			cf.concatStart = start
			cf.concatIdx = cur - 1
			cl := s.asClosure(tm)
			if err := th.pushLuaFrame(s, cl, slot, nArgs, 1); err != nil {
				fillNil(th.stackSlice(s.arena)[slot : slot+1+nArgs])
				th.top = slot
				th.framesSlice(s.arena)[cfIdx].finish = finishNone
				s.releaseFrameCallDepth(th, cfIdx, true, false)
				return false, err
			}
			if extraDepth != 0 {
				f := &th.framesSlice(s.arena)[th.nframe-1]
				f.extraArgs = extraDepth
				f.dirty = true
			}
			if herr := s.fireLuaCallHook(th, cl); herr != nil {
				return false, herr
			}
			return true, nil
		}
		if intr := s.flatIntrinsicKind(tm); intr != intrNone {
			s.attachFrameCallDepth(th, cfIdx, true)
			cf = &th.framesSlice(s.arena)[cfIdx]
			cf.dirty = true
			cf.oldTop = slot
			cf.finish = finishConcat
			cf.finishFlag = skipGC
			cf.concatStart = start
			cf.concatIdx = cur - 1
			_, perr := s.dispatchFlatIntrinsic(th, intr, slot, nArgs, 1, entryDepth, extraDepth)
			if perr != nil {
				if errors.Is(perr, errYieldSentinel) {
					return false, errYieldSentinel
				}
				perr = s.handleNativeCallError(th, perr)
				if th.nframe > cfIdx {
					th.framesSlice(s.arena)[cfIdx].finish = finishNone
					s.releaseFrameCallDepth(th, cfIdx, true, true)
				}
				return false, perr
			}
			return true, nil
		}
		res, pushed, err := s.callNativeFrame(th, tm, slot, nArgs, 1, extraDepth, entryDepth)
		if pushed {
			s.attachFrameCallDepth(th, cfIdx, true)
			cf = &th.framesSlice(s.arena)[cfIdx]
			cf.dirty = true
			cf.oldTop = slot
			cf.finish = finishConcat
			cf.finishFlag = skipGC
			cf.concatStart = start
			cf.concatIdx = cur - 1
			return true, nil
		}
		if err != nil {
			err = s.handleNativeCallError(th, err)
		}
		s.nCcalls = savedNCcalls
		cf = &th.framesSlice(s.arena)[cfIdx]
		if errors.Is(err, errYieldSentinel) {
			cf.dirty = true
			cf.oldTop = slot
			cf.finish = finishConcat
			cf.finishFlag = true
			cf.concatStart = start
			cf.concatIdx = cur - 1
			return false, errYieldSentinel
		}
		if err != nil {
			return false, err
		}
		if len(res) > 0 {
			th.stackSlice(s.arena)[cur-1] = res[0]
		} else {
			th.stackSlice(s.arena)[cur-1] = NilValue()
		}
		cur--
		th.top = cur + 1
	}
	th.top = start + 1
	if !skipGC && s.gcCheckOp() {
		if err := s.gcStepNow(start + 1); err != nil {
			return false, err
		}
	}
	return false, nil
}
