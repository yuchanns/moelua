package vm

import (
	"errors"
	"fmt"

	"github.com/yuchanns/moelua/internal/arena"
)

// ErrNativeYield is returned by a NativeFunc or NativeContinuation.Resume to
// indicate that the current coroutine suspended via YieldNativeCont or
// CallYieldableOnThread.
var ErrNativeYield = errYieldSentinel

// IsYieldError reports whether err signals a coroutine yield.
func IsYieldError(err error) bool {
	return err == errYieldSentinel || errors.Is(err, errYieldSentinel)
}

// NativeContinuation represents a suspended host/C-extension call frame
// (lua_yieldk, lua_callk, lua_pcallk) stored on Thread.frames via State.goRefs.
type NativeContinuation interface {
	// Resume continues the suspended native frame after coroutine resume or
	// sub-call completion/error catch.
	// status is a Lua 5.5 API status code: 1=LUA_YIELD, 2=LUA_ERRRUN,
	// 4=LUA_ERRMEM, 5=LUA_ERRERR.
	// Returning (nil, ErrNativeYield) indicates the continuation re-armed
	// the frame and suspended again.
	Resume(s *State, th *Thread, status int, vals []Value) ([]Value, error)

	// Abort releases the suspended native frame without resuming it (error
	// unwinding past an unprotected frame, coroutine.close / lua_closethread,
	// uncatchable abort, or GC sweep). When runTBC is true, pending
	// frame-scoped to-be-closed resources are closed in LIFO order.
	Abort(s *State, th *Thread, errVal Value, hasErr bool, runTBC bool) error
}

func nativeFrameBase(cf *callFrame) int {
	if cf.kind == frameNativeCont && cf.contFlags&contFlagDirectYield == 0 {
		if orig := cf.contOrigBase(); orig > 0 {
			return orig
		}
	}
	return cf.base
}

// closeValueOnThread invokes val's __close metamethod on target thread th (switching s.curRef
// when th != nil && th != s.cur(), mirroring Thread.closeAllSyncWithKind). Per Lua 5.5.1
// lfunc.c:107-120, normal close (!hasErr) passes 1 argument (val), and error close passes 2
// arguments (val, errVal).
func (s *State) closeValueOnThread(th *Thread, val, errVal Value, hasErr bool) error {
	if val.isFalsy() || val.IsNone() {
		return nil
	}
	tm := s.getTMByObj(val, TMClose)
	if tm.IsNil() {
		return fmt.Errorf("variable got a non-closable value")
	}
	if th == nil {
		th = s.cur()
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(val)
	s.PinTemp(errVal)
	s.PinTemp(tm)
	if th != nil {
		s.PinTemp(ThreadValue(th))
	}

	prevCurRef := s.curRef
	var prevStatus ThreadStatus
	var prevCurPin int
	switched := th != nil && prevCurRef != arena.NullRef && prevCurRef != th.self
	if switched {
		prevCur := arena.AsSmall[Thread](s.arena, prevCurRef)
		prevStatus = prevCur.status
		prevCur.status = ThreadNormal
		prevCurPin = s.Ref(threadRefValue(prevCurRef))
		s.curRef = th.self
		defer func() {
			s.curRef = prevCurRef
			arena.AsSmall[Thread](s.arena, prevCurRef).status = prevStatus
			s.Unref(prevCurPin)
		}()
	}

	var args []Value
	if hasErr {
		args = []Value{val, errVal}
	} else {
		args = []Value{val}
	}
	_, err := s.callOnThread(th, tm, args)
	return err
}

// CloseValue directly invokes val's __close metamethod with errVal (matching Lua 5.5
// to-be-closed semantics). Nil, false, and None are no-ops; any other value without __close
// returns a Lua runtime error. Passing nil/None errVal invokes __close(val) with 1 argument;
// passing a non-nil errVal invokes __close(val, errVal) with 2 arguments.
func (s *State) CloseValue(val, errVal Value) error {
	hasErr := !errVal.IsNil() && !errVal.IsNone()
	return s.closeValueOnThread(s.cur(), val, errVal, hasErr)
}

// NativeToClose binds val to slot on the active native call frame's <close> list
// (matching PUC-Rio lua_toclose). Slot numbers on the same frame must be strictly
// increasing. Nil and false are accepted (closing them is a no-op); all other values
// must have a __close metamethod.
func (s *State) NativeToClose(slot int, val Value) error {
	th := s.cur()
	if th.nframe == 0 {
		return fmt.Errorf("ToClose requires an active native call frame")
	}
	frameIdx := th.nframe - 1
	cf := &th.framesSlice(s.arena)[frameIdx]
	if cf.kind != frameNative {
		return fmt.Errorf("ToClose requires an active native call frame")
	}
	for i := len(s.nativeTBC) - 1; i >= 0; i-- {
		e := s.nativeTBC[i]
		if e.thRef == th.self && e.frameIdx == frameIdx {
			if slot <= e.slot {
				return fmt.Errorf("given index below or equal a marked one")
			}
			break
		}
	}
	if !val.isFalsy() && !val.IsNone() && s.getTMByObj(val, TMClose).IsNil() {
		return fmt.Errorf("variable got a non-closable value")
	}
	s.nativeTBC = append(s.nativeTBC, nativeTBCEntry{
		thRef:    th.self,
		frameIdx: frameIdx,
		slot:     slot,
		val:      val,
	})
	return nil
}

// NativeCloseSlot closes all <close> bindings at or above slot on the active native
// call frame in strict LIFO order (matching PUC-Rio lua_closeslot).
func (s *State) NativeCloseSlot(slot int) error {
	th := s.cur()
	if th.nframe == 0 {
		return fmt.Errorf("no variable to close at given level")
	}
	frameIdx := th.nframe - 1
	cf := &th.framesSlice(s.arena)[frameIdx]
	if cf.kind != frameNative {
		return fmt.Errorf("no variable to close at given level")
	}
	found := false
	for i := len(s.nativeTBC) - 1; i >= 0; i-- {
		e := s.nativeTBC[i]
		if e.thRef == th.self && e.frameIdx == frameIdx && e.slot == slot {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("no variable to close at given level")
	}
	var errVal Value
	hasErr := false
	var firstErr error
	for {
		idx := -1
		for i := len(s.nativeTBC) - 1; i >= 0; i-- {
			e := s.nativeTBC[i]
			if e.thRef == th.self && e.frameIdx == frameIdx && e.slot >= slot {
				idx = i
				break
			}
		}
		if idx < 0 {
			break
		}
		entry := s.nativeTBC[idx]
		s.nativeTBC = append(s.nativeTBC[:idx], s.nativeTBC[idx+1:]...)
		if entry.val.isFalsy() || entry.val.IsNone() {
			continue
		}
		ev := NilValue()
		if hasErr {
			ev = errVal
		}
		if cerr := s.closeValueOnThread(th, entry.val, ev, hasErr); cerr != nil {
			if errors.Is(cerr, errCoroCloseSelf) && th.closing {
				if errors.Is(s.abortErr, errCoroCloseSelf) {
					s.abortErr = nil
				}
				continue
			}
			if isUncatchableErr(cerr) || errors.Is(cerr, errCoroCloseSelf) {
				s.abortErr = cerr
				return cerr
			}
			firstErr = cerr
			hasErr = true
			errVal = s.runtimeErrorToValue(th, cerr)
		}
	}
	return firstErr
}

// discardNativeTBCAtOrAbove removes all native TBC entries on th at frameIdx >= minFrame
// without invoking __close (used on uncatchable abort, dead thread cleanup, and GC sweep).
func (th *Thread) discardNativeTBCAtOrAbove(s *State, minFrame int) {
	if len(s.nativeTBC) == 0 {
		return
	}
	keep := s.nativeTBC[:0]
	for _, e := range s.nativeTBC {
		if e.thRef == th.self && e.frameIdx >= minFrame {
			continue
		}
		keep = append(keep, e)
	}
	s.nativeTBC = keep
}

func (s *State) discardNativeTBCForThreadRef(thRef arena.ObjRef) {
	if len(s.nativeTBC) == 0 {
		return
	}
	keep := s.nativeTBC[:0]
	for _, e := range s.nativeTBC {
		if e.thRef == thRef {
			continue
		}
		keep = append(keep, e)
	}
	s.nativeTBC = keep
}

// closeNativeTBCForFrame closes all remaining native TBC bindings on (th, frameIdx) in LIFO
// order when a native frame returns or errors synchronously, pinning pendingResults across
// any __close metamethod calls. Returns a replacement error if any __close metamethod fails,
// or curErr otherwise.
func (s *State) closeNativeTBCForFrame(th *Thread, frameIdx int, pendingResults []Value, curErr error) error {
	if len(s.nativeTBC) == 0 {
		return curErr
	}
	if isUncatchableErr(curErr) || errors.Is(curErr, errCoroCloseSelf) {
		th.discardNativeTBCAtOrAbove(s, frameIdx)
		return curErr
	}
	if IsYieldError(curErr) {
		return curErr
	}
	hasAny := false
	for i := len(s.nativeTBC) - 1; i >= 0; i-- {
		e := s.nativeTBC[i]
		if e.thRef == th.self && e.frameIdx == frameIdx {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return curErr
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	for _, v := range pendingResults {
		s.PinTemp(v)
	}
	hasErr := curErr != nil
	var errVal Value
	if hasErr {
		errVal = s.runtimeErrorToValue(th, curErr)
		s.PinTemp(errVal)
	}
	outErr := curErr
	for {
		idx := -1
		for i := len(s.nativeTBC) - 1; i >= 0; i-- {
			e := s.nativeTBC[i]
			if e.thRef == th.self && e.frameIdx == frameIdx {
				idx = i
				break
			}
		}
		if idx < 0 {
			break
		}
		entry := s.nativeTBC[idx]
		s.nativeTBC = append(s.nativeTBC[:idx], s.nativeTBC[idx+1:]...)
		if entry.val.isFalsy() || entry.val.IsNone() {
			continue
		}
		ev := NilValue()
		if hasErr {
			ev = errVal
		}
		if cerr := s.closeValueOnThread(th, entry.val, ev, hasErr); cerr != nil {
			if errors.Is(cerr, errCoroCloseSelf) && th.closing {
				if errors.Is(s.abortErr, errCoroCloseSelf) {
					s.abortErr = nil
				}
				continue
			}
			if isUncatchableErr(cerr) || errors.Is(cerr, errCoroCloseSelf) {
				s.abortErr = cerr
				th.discardNativeTBCAtOrAbove(s, frameIdx)
				return cerr
			}
			outErr = cerr
			hasErr = true
			errVal = s.runtimeErrorToValue(th, cerr)
			s.PinTemp(errVal)
		}
	}
	return outErr
}

// closeNativeTBCFrameSync closes all native TBC entries on (th, frameIdx) during stack unwind
// or coroutine close, returning the updated (errVal, hasErr, raised).
func (s *State) closeNativeTBCFrameSync(th *Thread, frameIdx int, errVal Value, hasErr bool) (Value, bool, bool) {
	if len(s.nativeTBC) == 0 {
		return errVal, hasErr, false
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if hasErr {
		s.PinTemp(errVal)
	}
	raised := false
	for {
		idx := -1
		for i := len(s.nativeTBC) - 1; i >= 0; i-- {
			e := s.nativeTBC[i]
			if e.thRef == th.self && e.frameIdx == frameIdx {
				idx = i
				break
			}
		}
		if idx < 0 {
			break
		}
		entry := s.nativeTBC[idx]
		s.nativeTBC = append(s.nativeTBC[:idx], s.nativeTBC[idx+1:]...)
		if entry.val.isFalsy() || entry.val.IsNone() || s.abortErr != nil {
			continue
		}
		ev := NilValue()
		if hasErr {
			ev = errVal
		}
		if cerr := s.closeValueOnThread(th, entry.val, ev, hasErr); cerr != nil {
			if errors.Is(cerr, errCoroCloseSelf) && th.closing {
				if errors.Is(s.abortErr, errCoroCloseSelf) {
					s.abortErr = nil
				}
				continue
			}
			if isUncatchableErr(cerr) || errors.Is(cerr, errCoroCloseSelf) {
				s.abortErr = cerr
				return errVal, hasErr, raised
			}
			hasErr = true
			raised = true
			errVal = s.runtimeErrorToValue(th, cerr)
			s.PinTemp(errVal)
		}
	}
	return errVal, hasErr, raised
}

// closeNativeTBCAllSync closes all remaining native TBC entries on th at frameIdx >= minFrame
// in LIFO order.
func (s *State) closeNativeTBCAllSync(th *Thread, minFrame int, errVal Value, hasErr bool) (Value, bool, bool) {
	if len(s.nativeTBC) == 0 {
		return errVal, hasErr, false
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if hasErr {
		s.PinTemp(errVal)
	}
	raised := false
	for {
		idx := -1
		for i := len(s.nativeTBC) - 1; i >= 0; i-- {
			e := s.nativeTBC[i]
			if e.thRef == th.self && e.frameIdx >= minFrame {
				idx = i
				break
			}
		}
		if idx < 0 {
			break
		}
		entry := s.nativeTBC[idx]
		s.nativeTBC = append(s.nativeTBC[:idx], s.nativeTBC[idx+1:]...)
		if entry.val.isFalsy() || entry.val.IsNone() || s.abortErr != nil {
			continue
		}
		ev := NilValue()
		if hasErr {
			ev = errVal
		}
		if cerr := s.closeValueOnThread(th, entry.val, ev, hasErr); cerr != nil {
			if errors.Is(cerr, errCoroCloseSelf) && th.closing {
				if errors.Is(s.abortErr, errCoroCloseSelf) {
					s.abortErr = nil
				}
				continue
			}
			if isUncatchableErr(cerr) || errors.Is(cerr, errCoroCloseSelf) {
				s.abortErr = cerr
				return errVal, hasErr, raised
			}
			hasErr = true
			raised = true
			errVal = s.runtimeErrorToValue(th, cerr)
			s.PinTemp(errVal)
		}
	}
	return errVal, hasErr, raised
}

// YieldNativeCont suspends the currently executing native frame at frameIdx
// with yieldVals and registers cont as its resumption continuation (matching
// PUC-Rio lua_yieldk).
func (s *State) YieldNativeCont(th *Thread, frameIdx int, yieldVals []Value, cont NativeContinuation) error {
	if th == nil {
		th = s.cur()
	}
	if !th.IsYieldable() {
		if s.isMainThread(th) {
			return &LuaError{Val: StringValue(s.intern.Intern("attempt to yield from outside a coroutine"))}
		}
		return &LuaError{Val: StringValue(s.intern.Intern("attempt to yield across a C-call boundary"))}
	}
	if frameIdx < 0 || frameIdx >= th.nframe || th.framesSlice(s.arena)[frameIdx].kind != frameNative {
		return &LuaError{Val: StringValue(s.intern.Intern("attempt to yield across a C-call boundary"))}
	}
	if err := th.setYieldVals(s, yieldVals); err != nil {
		return s.memError()
	}
	handle := arena.NullGoHandle
	if cont != nil {
		handle = s.goRefs.Alloc(cont)
	}
	cf := &th.framesSlice(s.arena)[frameIdx]
	cf.kind = frameNativeCont
	cf.dirty = true
	cf.setContHandle(handle)
	cf.setContOrigBase(cf.base)
	cf.contStatus = 1 // LUA_YIELD
	cf.contFlags = contFlagDirectYield
	return errYieldSentinel
}

// hasNativeContAt reports whether frameIdx on th is an armed frameNativeCont.
func (th *Thread) hasNativeContAt(s *State, frameIdx int) bool {
	return frameIdx >= 0 && frameIdx < th.nframe && th.framesSlice(s.arena)[frameIdx].kind == frameNativeCont
}

// freeNativeContHandles aborts (without running __close) and releases all
// NativeContinuation GoRefs handles on th.frames[0:th.nframe].
func (th *Thread) freeNativeContHandles(s *State) {
	if th.framesRef == arena.NullRef || th.nframe <= 0 || s.goRefs == nil {
		return
	}
	frames := th.framesSlice(s.arena)
	lim := min(th.nframe, len(frames))
	for i := lim - 1; i >= 0; i-- {
		cf := &frames[i]
		if cf.kind != frameNativeCont {
			continue
		}
		h := cf.contHandle()
		cf.setContHandle(arena.NullGoHandle)
		cf.contFlags = 0
		cf.contStatus = 0
		if h != arena.NullGoHandle {
			cont, _ := s.goRefs.GetAs[NativeContinuation](h)
			s.goRefs.Free(h)
			if cont != nil {
				_ = cont.Abort(s, th, NilValue(), false, false)
			}
		}
	}
}

// abortNativeConts unwinds all frameNativeCont and frameNative entries at index >= minFrame in
// LIFO order. When runTBC is true, interleaved Lua <close> variables above each
// frame's base are closed before that C frame's own lua_toclose resources,
// matching PUC-Rio Lua 5.5 LIFO close semantics.
func (th *Thread) abortNativeConts(s *State, minFrame int, errVal Value, hasErr bool, runTBC bool) (Value, bool, bool) {
	if th.framesRef == arena.NullRef || th.nframe <= minFrame || s.goRefs == nil {
		if runTBC && s.abortErr == nil {
			return s.closeNativeTBCAllSync(th, minFrame, errVal, hasErr)
		}
		th.discardNativeTBCAtOrAbove(s, minFrame)
		return errVal, hasErr, false
	}
	raised := false
	for i := th.nframe - 1; i >= minFrame; i-- {
		frames := th.framesSlice(s.arena)
		if i >= len(frames) {
			continue
		}
		kind := frames[i].kind
		if kind != frameNativeCont && kind != frameNative {
			continue
		}
		cfBase := frames[i].base
		var h arena.GoHandle
		if kind == frameNativeCont {
			h = frames[i].contHandle()
			frames[i].setContHandle(arena.NullGoHandle)
			frames[i].kind = frameNative
			frames[i].contFlags = 0
			frames[i].contStatus = 0
		}
		if runTBC && s.abortErr == nil {
			var luaRaised bool
			errVal, hasErr, luaRaised = th.closeAllSync(s, cfBase, errVal, hasErr)
			if luaRaised {
				raised = true
			}
			if s.abortErr != nil {
				runTBC = false
			}
		}
		if runTBC && s.abortErr == nil {
			var ntbcRaised bool
			errVal, hasErr, ntbcRaised = s.closeNativeTBCFrameSync(th, i, errVal, hasErr)
			if ntbcRaised {
				raised = true
			}
			if s.abortErr != nil {
				runTBC = false
			}
		} else {
			th.discardNativeTBCAtOrAbove(s, i)
		}
		if h != arena.NullGoHandle {
			cont, _ := s.goRefs.GetAs[NativeContinuation](h)
			s.goRefs.Free(h)
			if cont != nil {
				if aerr := cont.Abort(s, th, errVal, hasErr, runTBC && s.abortErr == nil); aerr != nil {
					if isUncatchableErr(aerr) || errors.Is(aerr, errCoroCloseSelf) {
						s.abortErr = aerr
						runTBC = false
					} else {
						hasErr = true
						raised = true
						errVal = s.runtimeErrorToValue(th, aerr)
					}
				}
			}
		}
	}
	if runTBC && s.abortErr == nil {
		var remRaised bool
		errVal, hasErr, remRaised = s.closeNativeTBCAllSync(th, minFrame, errVal, hasErr)
		if remRaised {
			raised = true
		}
	} else {
		th.discardNativeTBCAtOrAbove(s, minFrame)
	}
	return errVal, hasErr, raised
}

// CallYieldableOnThread invokes fn(args...) on yieldable thread th from inside
// active native frame frameIdx (matching PUC-Rio lua_callk / lua_pcallk with a
// non-NULL continuation).
func (s *State) CallYieldableOnThread(
	th *Thread,
	frameIdx int,
	fn Value,
	args []Value,
	isProtected bool,
	hasErrFunc bool,
	msgh Value,
	cont NativeContinuation,
) ([]Value, int, Value, error) {
	if th == nil {
		th = s.cur()
	}
	if !th.IsYieldable() || th.inHook || frameIdx < 0 || frameIdx >= th.nframe || th.framesSlice(s.arena)[frameIdx].kind != frameNative {
		if isProtected {
			res, errObj, st, abortErr := s.CallProtectedStatusOnThread(th, fn, msgh, hasErrFunc, args...)
			return res, st, errObj, abortErr
		}
		res, err := s.CallOnThread(th, fn, args...)
		return res, 0, NilValue(), err
	}

	// Enforce Lua 5.5 LUAI_MAXCCALLS across nested C + protected calls.
	pcalls := 0
	frames := th.framesSlice(s.arena)
	for i := 0; i < th.nframe; i++ {
		if frames[i].kind == framePCall || frames[i].kind == frameXPCall ||
			(frames[i].kind == frameNativeCont && frames[i].contFlags&contFlagProtected != 0) {
			pcalls++
		}
	}
	cLimit := maxCCalls
	if th.inErrHandler {
		cLimit = maxCCallsErrHandler
	}
	if s.nCcalls+pcalls >= cLimit {
		err := fmt.Errorf("C stack overflow")
		if isProtected {
			return nil, 2, errorToLuaValue(s, err), nil
		}
		return nil, 0, NilValue(), err
	}
	rootArgs := args
	if hasErrFunc && !msgh.IsNil() {
		rootArgs = make([]Value, len(args)+1)
		rootArgs[0] = msgh
		copy(rootArgs[1:], args)
	}
	frameLimit := maxFrames
	if th.inErrHandler {
		frameLimit = maxFrames + 128
	}
	if err := s.ensureFrameCapWithRoots(th, th.nframe+2, frameLimit, fn, rootArgs); err != nil {
		if isProtected {
			st := 2
			if isMemError(err) {
				st = 4
			}
			return nil, st, errorToLuaValue(s, err), nil
		}
		return nil, 0, NilValue(), err
	}

	s.nCcalls++
	defer func() {
		s.nCcalls--
	}()

	origTop := th.top
	frames = th.framesSlice(s.arena)
	origBase := frames[frameIdx].base
	calleeSlot := origTop
	if origBase > calleeSlot {
		calleeSlot = origBase
	}
	for fi := range th.nframe {
		cf := &frames[fi]
		if cf.kind == frameLua && cf.clRef != arena.NullRef {
			cl := arena.AsSmall[Closure](s.arena, cf.clRef)
			if end := cf.base + int(s.boundProtoOf(cl).maxStack); end > calleeSlot {
				calleeSlot = end
			}
		}
	}
	if topTBC, ok := th.topTBCIndex(s.arena); ok && topTBC+2 > calleeSlot {
		calleeSlot = topTBC + 2
	}

	if err := s.ensureStackWithRoots(th, calleeSlot+1+len(args)+8, fn, rootArgs); err != nil {
		if isProtected {
			st := 2
			if isMemError(err) {
				st = 4
			}
			return nil, st, errorToLuaValue(s, err), nil
		}
		return nil, 0, NilValue(), err
	}

	st := th.stackSlice(s.arena)
	st[calleeSlot] = fn
	copy(st[calleeSlot+1:calleeSlot+1+len(args)], args)
	th.top = calleeSlot + 1 + len(args)
	th.noteStack(th.top)

	handle := arena.NullGoHandle
	if cont != nil {
		handle = s.goRefs.Alloc(cont)
	}
	flags := contFlagSyncCatch
	if isProtected {
		flags |= contFlagProtected
		if hasErrFunc {
			flags |= contFlagHasErrFunc
		}
	}
	cf := &th.framesSlice(s.arena)[frameIdx]
	cf.kind = frameNativeCont
	cf.dirty = true
	cf.base = calleeSlot
	cf.setContOrigBase(origBase)
	cf.setContHandle(handle)
	cf.contStatus = 0
	cf.contFlags = flags
	if isProtected && hasErrFunc {
		cf.errFunc = msgh
	} else {
		cf.errFunc = NilValue()
	}
	cf.closeErr = NilValue()
	cf.closeResume = 0
	cf.finish = finishNone

	disarm := func() {
		f := &th.framesSlice(s.arena)[frameIdx]
		if h := f.contHandle(); h != arena.NullGoHandle {
			s.goRefs.Free(h)
			f.setContHandle(arena.NullGoHandle)
		}
		f.kind = frameNative
		f.base = origBase
		f.setContOrigBase(0)
		f.contStatus = 0
		f.contFlags = 0
		f.errFunc = NilValue()
		f.closeErr = NilValue()
		f.closeResume = 0
		f.finish = finishNone
	}
	clearCalleeStack := func() {
		th.nframe = frameIdx + 1
		stack := th.stackSlice(s.arena)
		end := min(max(th.highStack, th.top, calleeSlot+1+len(args)), len(stack))
		if calleeSlot < end {
			fillNil(stack[calleeSlot:end])
		}
		th.top = origTop
		if th.highStack > calleeSlot {
			th.highStack = max(origTop, calleeSlot)
		}
	}

	finishYield := func() ([]Value, int, Value, error) {
		th.framesSlice(s.arena)[frameIdx].contFlags &^= contFlagSyncCatch
		return nil, 1, NilValue(), errYieldSentinel
	}

	finishSyncErr := func(err error) ([]Value, int, Value, error) {
		if uerr := th.uncaughtErr(s); uerr != nil {
			err = uerr
			th.setUncaughtErr(s, nil)
		}
		if s.abortErr != nil {
			err = s.abortErr
		}
		if errors.Is(err, errCoroCloseSelf) || isUncatchableErr(err) {
			th.abortNativeConts(s, frameIdx+1, NilValue(), false, false)
			th.discardTBCAtOrAbove(s, calleeSlot)
			th.closeUpvals(s, calleeSlot)
			disarm()
			clearCalleeStack()
			return nil, 0, NilValue(), err
		}
		errVal := s.runtimeErrorToValue(th, err)
		if th.nframe > frameIdx+1 {
			newContErr, _, contRaised := th.abortNativeConts(s, frameIdx+1, errVal, true, true)
			if s.abortErr != nil {
				uerr := s.abortErr
				disarm()
				clearCalleeStack()
				return nil, 0, NilValue(), uerr
			}
			if contRaised {
				errVal = newContErr
				err = &LuaError{Val: newContErr}
			}
		}
		th.nframe = frameIdx + 1
		th.closeUpvals(s, calleeSlot)
		newErr, _, raised := th.closeAllSync(s, calleeSlot, errVal, true)
		if s.abortErr != nil {
			uerr := s.abortErr
			disarm()
			clearCalleeStack()
			return nil, 0, NilValue(), uerr
		}
		if raised {
			err = &LuaError{Val: newErr}
		}
		disarm()
		clearCalleeStack()
		return nil, 0, NilValue(), err
	}

	finishCaughtOrOK := func() ([]Value, int, Value, error) {
		f := &th.framesSlice(s.arena)[frameIdx]
		caughtStatus := f.contStatus
		caughtErr := f.closeErr
		disarm()
		if caughtStatus != 0 {
			clearCalleeStack()
			return nil, int(caughtStatus), caughtErr, nil
		}
		got := th.top - calleeSlot
		var results []Value
		if got > 0 {
			results = make([]Value, got)
			copy(results, th.stackSlice(s.arena)[calleeSlot:calleeSlot+got])
		}
		clearCalleeStack()
		if s.gcNeedsCheck() {
			mark := s.PinTempMark()
			for _, v := range results {
				s.PinTemp(v)
			}
			s.gcCheckStep(th.top)
			s.UnpinTemp(mark)
			if s.abortErr != nil {
				return nil, 0, NilValue(), s.abortErr
			}
		}
		return results, 0, NilValue(), nil
	}

	// Resolve __call metamethod chain if fn is not directly callable.
	targetVal := fn
	calleeArgs := len(args)
	var extraDepth uint8
	if !targetVal.isClosure() && !targetVal.isNative() {
		cur := targetVal
		var prepended []Value
		for depth := 1; depth <= 15; depth++ {
			tm := s.getTMByObj(cur, TMCall)
			if tm.IsNil() {
				err := fmt.Errorf("attempt to call a %s value", cur.TypeName())
				if isProtected && s.handleError(th, frameIdx, err) {
					if th.nframe > frameIdx+1 {
						runErr := s.runThread(th, frameIdx)
						if IsYieldError(runErr) {
							return finishYield()
						}
						if runErr != nil {
							return finishSyncErr(runErr)
						}
					}
					return finishCaughtOrOK()
				}
				return finishSyncErr(err)
			}
			prepended = append(prepended, cur)
			cur = tm
			extraDepth = uint8(depth)
			if cur.isClosure() || cur.isNative() {
				break
			}
		}
		if !cur.isClosure() && !cur.isNative() {
			err := fmt.Errorf("'__call' chain too long")
			if isProtected && s.handleError(th, frameIdx, err) {
				if th.nframe > frameIdx+1 {
					runErr := s.runThread(th, frameIdx)
					if IsYieldError(runErr) {
						return finishYield()
					}
					if runErr != nil {
						return finishSyncErr(runErr)
					}
				}
				return finishCaughtOrOK()
			}
			return finishSyncErr(err)
		}
		k := len(prepended)
		if err := s.ensureStackWithRoots(th, calleeSlot+1+k+calleeArgs+8, cur, prepended); err != nil {
			if isProtected && s.handleError(th, frameIdx, err) {
				return finishCaughtOrOK()
			}
			return finishSyncErr(err)
		}
		st = th.stackSlice(s.arena)
		copy(st[calleeSlot+1+k:calleeSlot+1+k+calleeArgs], st[calleeSlot+1:calleeSlot+1+calleeArgs])
		for i := range k {
			st[calleeSlot+1+i] = prepended[k-1-i]
		}
		st[calleeSlot] = cur
		targetVal = cur
		calleeArgs += k
		if end := calleeSlot + 1 + calleeArgs; th.top < end {
			th.top = end
		}
	}

	pushed := false
	if targetVal.isNative() {
		nf := s.asNative(targetVal)
		intr := nf.Intrinsic
		st = th.stackSlice(s.arena)
		switch {
		case (intr == intrPCall && calleeArgs >= 1 && isFlatProtectedTarget(st[calleeSlot+1])) ||
			(intr == intrXPCall && calleeArgs >= 2 && isFlatProtectedTarget(st[calleeSlot+1]) && st[calleeSlot+2].IsFunction()):
			ok, err := s.pushProtectedCall(th, calleeSlot, calleeArgs, -1, intr == intrXPCall, frameIdx)
			if err != nil {
				if IsYieldError(err) {
					return finishYield()
				}
				if isProtected && s.handleError(th, frameIdx, err) {
					if th.nframe > frameIdx+1 {
						runErr := s.runThread(th, frameIdx)
						if IsYieldError(runErr) {
							return finishYield()
						}
						if runErr != nil {
							return finishSyncErr(runErr)
						}
					}
					return finishCaughtOrOK()
				}
				return finishSyncErr(err)
			}
			pushed = ok

		case intr == intrDoFile:
			th.top = calleeSlot + 1 + calleeArgs
			loaded, lerr := nativeLoadFile(s, dofileArgs(st[calleeSlot+1:calleeSlot+1+calleeArgs]))
			if lerr != nil || len(loaded) == 0 || loaded[0].IsNil() {
				var derr error
				if lerr != nil {
					derr = lerr
				} else if len(loaded) > 1 {
					derr = &LuaError{Val: loaded[1]}
				} else {
					derr = fmt.Errorf("dofile failed")
				}
				if isProtected && s.handleError(th, frameIdx, derr) {
					return finishCaughtOrOK()
				}
				return finishSyncErr(derr)
			}
			th.stackSlice(s.arena)[calleeSlot] = loaded[0]
			cl := s.asClosure(loaded[0])
			if err := th.pushLuaFrame(s, cl, calleeSlot, 0, -1); err != nil {
				if isProtected && s.handleError(th, frameIdx, err) {
					return finishCaughtOrOK()
				}
				return finishSyncErr(err)
			}
			if herr := s.fireLuaCallHook(th, cl, 0); herr != nil {
				if isProtected && s.handleError(th, frameIdx, herr) {
					if th.nframe > frameIdx+1 {
						runErr := s.runThread(th, frameIdx)
						if IsYieldError(runErr) {
							return finishYield()
						}
						if runErr != nil {
							return finishSyncErr(runErr)
						}
					}
					return finishCaughtOrOK()
				}
				return finishSyncErr(herr)
			}
			pushed = true

		default:
			if intr == intrPairs && calleeArgs >= 1 {
				tm, cargs, tmExtra, hasTM, terr := s.resolvePairsTM(st[calleeSlot+1])
				if terr != nil {
					if isProtected && s.handleError(th, frameIdx, terr) {
						return finishCaughtOrOK()
					}
					return finishSyncErr(terr)
				}
				if hasTM {
					if err := s.ensureStackWithRoots(th, calleeSlot+1+len(cargs)+8, tm, cargs); err != nil {
						if isProtected && s.handleError(th, frameIdx, err) {
							return finishCaughtOrOK()
						}
						return finishSyncErr(err)
					}
					st = th.stackSlice(s.arena)
					st[calleeSlot] = tm
					copy(st[calleeSlot+1:calleeSlot+1+len(cargs)], cargs)
					th.top = calleeSlot + 1 + len(cargs)
					if tm.isClosure() {
						cl := s.asClosure(tm)
						if err := th.pushLuaFrame(s, cl, calleeSlot, len(cargs), 4); err != nil {
							if isProtected && s.handleError(th, frameIdx, err) {
								return finishCaughtOrOK()
							}
							return finishSyncErr(err)
						}
						th.framesSlice(s.arena)[th.nframe-1].extraArgs = tmExtra
						if herr := s.fireLuaCallHook(th, cl, len(cargs)); herr != nil {
							if isProtected && s.handleError(th, frameIdx, herr) {
								if th.nframe > frameIdx+1 {
									runErr := s.runThread(th, frameIdx)
									if IsYieldError(runErr) {
										return finishYield()
									}
									if runErr != nil {
										return finishSyncErr(runErr)
									}
								}
								return finishCaughtOrOK()
							}
							return finishSyncErr(herr)
						}
						pushed = true
						break
					}
					targetVal = tm
					calleeArgs = len(cargs)
					extraDepth = tmExtra
					beforeDepth := th.nframe
					res, _, err := s.callNativeHookedWithNRes(th, targetVal, calleeSlot, calleeArgs, 4, extraDepth, frameLimit)
					if IsYieldError(err) {
						if !th.hasNativeContAt(s, beforeDepth) {
							th.yieldDst = calleeSlot
							th.yieldNRes = 4
							th.yieldedNative = true
							th.yieldNativeFn = targetVal
						}
						return finishYield()
					}
					if err != nil {
						if !errors.Is(err, errCoroCloseSelf) {
							th.lastErrNative = targetVal
						}
						if isProtected && s.handleError(th, frameIdx, err) {
							if th.nframe > frameIdx+1 {
								runErr := s.runThread(th, frameIdx)
								if IsYieldError(runErr) {
									return finishYield()
								}
								if runErr != nil {
									return finishSyncErr(runErr)
								}
							}
							return finishCaughtOrOK()
						}
						return finishSyncErr(err)
					}
					out := []Value{NilValue(), NilValue(), NilValue(), NilValue()}
					copy(out, res)
					if perr := th.placeResults(s, calleeSlot, out, 4); perr != nil {
						if isProtected && s.handleError(th, frameIdx, perr) {
							return finishCaughtOrOK()
						}
						return finishSyncErr(perr)
					}
					return finishCaughtOrOK()
				}
			}

			beforeDepth := th.nframe
			res, _, err := s.callNativeHookedWithNRes(th, targetVal, calleeSlot, calleeArgs, -1, extraDepth, frameLimit)
			if IsYieldError(err) {
				if !th.hasNativeContAt(s, beforeDepth) {
					th.yieldDst = calleeSlot
					th.yieldNRes = -1
					th.yieldedNative = true
					th.yieldNativeFn = targetVal
				}
				return finishYield()
			}
			if err != nil {
				if !errors.Is(err, errCoroCloseSelf) {
					th.lastErrNative = targetVal
				}
				var pushedTemp bool
				var errRoot Value
				if le, ok := err.(*LuaError); ok {
					errRoot = le.Val
				}
				if ferr := s.ensureFrameCapWithRoots(th, th.nframe+1, frameLimit, errRoot, nil); ferr == nil {
					th.framesSlice(s.arena)[th.nframe] = callFrame{
						kind:      frameNative,
						base:      calleeSlot + 1,
						funcIdx:   calleeSlot,
						nresults:  -1,
						nativeFn:  targetVal,
						ftransfer: 1,
						ntransfer: uint16(calleeArgs),
						extraArgs: extraDepth,
						dirty:     true,
					}
					th.nframe++
					pushedTemp = true
				}
				if isProtected && s.handleError(th, frameIdx, err) {
					if th.nframe > frameIdx+1 {
						runErr := s.runThread(th, frameIdx)
						if IsYieldError(runErr) {
							return finishYield()
						}
						if runErr != nil {
							return finishSyncErr(runErr)
						}
					}
					return finishCaughtOrOK()
				}
				if pushedTemp && th.nframe > frameIdx+1 {
					th.nframe--
				}
				return finishSyncErr(err)
			}
			if perr := th.placeResults(s, calleeSlot, res, -1); perr != nil {
				if isProtected && s.handleError(th, frameIdx, perr) {
					return finishCaughtOrOK()
				}
				return finishSyncErr(perr)
			}
			return finishCaughtOrOK()
		}
	} else {
		cl := s.asClosure(targetVal)
		if err := th.pushLuaFrame(s, cl, calleeSlot, calleeArgs, -1); err != nil {
			if isProtected && s.handleError(th, frameIdx, err) {
				return finishCaughtOrOK()
			}
			return finishSyncErr(err)
		}
		th.framesSlice(s.arena)[th.nframe-1].extraArgs = extraDepth
		if herr := s.fireLuaCallHook(th, cl, calleeArgs); herr != nil {
			if isProtected && s.handleError(th, frameIdx, herr) {
				if th.nframe > frameIdx+1 {
					runErr := s.runThread(th, frameIdx)
					if IsYieldError(runErr) {
						return finishYield()
					}
					if runErr != nil {
						return finishSyncErr(runErr)
					}
				}
				return finishCaughtOrOK()
			}
			return finishSyncErr(herr)
		}
		pushed = true
	}

	if pushed {
		runErr := s.runThread(th, frameIdx)
		if IsYieldError(runErr) {
			return finishYield()
		}
		if runErr != nil {
			return finishSyncErr(runErr)
		}
	}
	return finishCaughtOrOK()
}

// finishNativeCont resumes a suspended frameNativeCont at the top of th.frames
// (matching PUC-Rio ldo.c:finishCcall / resume continuation dispatch).
//
//go:noinline
func (s *State) finishNativeCont(th *Thread, entryDepth int) (bool, error) {
	frameIdx := th.nframe - 1
	cf := &th.framesSlice(s.arena)[frameIdx]
	if cf.contFlags&contFlagSyncCatch != 0 {
		// Synchronous CallYieldableOnThread is waiting on the Go stack right below us.
		return true, nil
	}

	handle := cf.contHandle()
	var cont NativeContinuation
	if handle != arena.NullGoHandle {
		cont, _ = s.goRefs.GetAs[NativeContinuation](handle)
	}
	isCaughtErr := cf.contStatus != 0 && cf.contFlags&contFlagDirectYield == 0
	var (
		status int
		vals   []Value
	)
	if isCaughtErr {
		status = int(cf.contStatus)
		vals = []Value{cf.closeErr}
	} else {
		status = 1 // LUA_YIELD (PUC-Rio ldo.c:809 & 938)
		got := th.top - cf.base
		if got > 0 {
			vals = make([]Value, got)
			copy(vals, th.stackSlice(s.arena)[cf.base:cf.base+got])
			fillNil(th.stackSlice(s.arena)[cf.base : cf.base+got])
		}
		th.top = cf.base
	}

	funcIdx := cf.funcIdx
	wantNRes := cf.nresults
	origBase := cf.contOrigBase()
	if origBase == 0 && cf.base > 0 {
		origBase = cf.base
	}
	fnVal := cf.nativeFn

	// Restore frame to active frameNative while the continuation runs, so a
	// nested lua_yieldk / lua_callk / lua_pcallk inside k re-arms frameIdx cleanly.
	cf.kind = frameNative
	cf.base = origBase
	cf.setContHandle(arena.NullGoHandle)
	cf.setContOrigBase(0)
	cf.contStatus = 0
	cf.contFlags = 0
	cf.errFunc = NilValue()
	cf.closeErr = NilValue()
	cf.closeResume = 0
	cf.finish = finishNone
	if handle != arena.NullGoHandle {
		s.goRefs.Free(handle)
	}

	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(fnVal)
	for _, v := range vals {
		s.PinTemp(v)
	}

	var (
		res []Value
		err error
	)
	if cont != nil {
		res, err = cont.Resume(s, th, status, vals)
		if IsYieldError(err) {
			return false, errYieldSentinel
		}
	} else {
		// Nil continuation (plain lua_yield(L, n)): return resume values directly to caller.
		res = vals
	}

	// Close any remaining frame-scoped native TBC bindings in LIFO order before leaving frameIdx.
	if cerr := s.closeNativeTBCForFrame(th, frameIdx, res, err); cerr != nil {
		err = cerr
	}
	if err != nil {
		if !errors.Is(err, errCoroCloseSelf) {
			th.lastErrNative = fnVal
		}
		// Keep frameNative on th.frames during prepareLuaFrame's handleError so
		// xpcall/lua_pcallk message handlers see this C frame in debug.traceback.
		return false, err
	}

	// Normal return from continuation k: fire return hook while frameNative is on top.
	if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook {
		resStart := origBase
		if th.top > resStart {
			resStart = th.top
		}
		if serr := s.ensureStackWithRoots(th, resStart+len(res)+4, NilValue(), res); serr != nil {
			return false, serr
		}
		if len(res) > 0 {
			copy(th.stackSlice(s.arena)[resStart:resStart+len(res)], res)
		}
		if end := resStart + len(res); th.top < end {
			th.top = end
		}
		f := &th.framesSlice(s.arena)[frameIdx]
		f.ftransfer = uint16(max(1, resStart-origBase+1))
		f.ntransfer = uint16(len(res))
		if herr := s.fireHook(th, HookReturn, -1); herr != nil {
			th.nframe--
			return false, herr
		}
		if len(res) > 0 {
			out := make([]Value, len(res))
			copy(out, th.stackSlice(s.arena)[resStart:resStart+len(res)])
			res = out
		}
	}

	th.nframe = frameIdx
	if perr := th.placeResults(s, funcIdx, res, wantNRes); perr != nil {
		return false, perr
	}
	liveTop := th.top
	if wantNRes >= 0 {
		liveTop = funcIdx + wantNRes
		if th.nframe > 0 {
			caller := &th.framesSlice(s.arena)[th.nframe-1]
			if caller.kind == frameLua && caller.clRef != arena.NullRef {
				if end := caller.base + int(s.boundProtoOf(s.frameClosure(caller)).proto.MaxStackSize); th.top < end {
					th.top = end
				}
			}
		}
	}
	if s.gcNeedsCheck() {
		s.gcCheckStep(liveTop)
		if s.abortErr != nil {
			return false, s.abortErr
		}
	}
	return th.nframe <= entryDepth, nil
}

// CallOnThread invokes fn(args...) on th (switching s.cur() for the duration of the call
// when th != nil && th != s.cur()).
func (s *State) CallOnThread(th *Thread, fn Value, args ...Value) ([]Value, error) {
	cur := s.cur()
	if th == nil || th == cur {
		return s.callOnThread(cur, fn, args)
	}
	if !s.ownsThread(th) {
		return nil, fmt.Errorf("cannot call on thread belonging to another State")
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	var prevStatus ThreadStatus
	if cur != nil {
		s.PinTemp(ThreadValue(cur))
		prevStatus = cur.status
		cur.status = ThreadNormal
	}
	s.setCur(th)
	defer func() {
		s.setCur(cur)
		if cur != nil {
			cur.status = prevStatus
		}
	}()
	return s.callOnThread(th, fn, args)
}

// CallProtectedStatusOnThread invokes fn(args...) in protected mode on th with message handler
// msgh (when hasMsgh is true) and returns the exact Lua 5.5 status code (0=LUA_OK, 2=LUA_ERRRUN,
// 4=LUA_ERRMEM, 5=LUA_ERRERR).
func (s *State) CallProtectedStatusOnThread(th *Thread, fn Value, msgh Value, hasMsgh bool, args ...Value) ([]Value, Value, int, error) {
	cur := s.cur()
	if th == nil || th == cur {
		return s.callProtectedModeStatus(fn, msgh, hasMsgh, args, true, NilValue())
	}
	if !s.ownsThread(th) {
		return nil, NilValue(), 2, fmt.Errorf("cannot call on thread belonging to another State")
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	var prevStatus ThreadStatus
	if cur != nil {
		s.PinTemp(ThreadValue(cur))
		prevStatus = cur.status
		cur.status = ThreadNormal
	}
	s.setCur(th)
	defer func() {
		s.setCur(cur)
		if cur != nil {
			cur.status = prevStatus
		}
	}()
	return s.callProtectedModeStatus(fn, msgh, hasMsgh, args, true, NilValue())
}
