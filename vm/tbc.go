package vm

import (
	"errors"
	"fmt"

	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/internal/arena"
)

// ErrStateClosed is returned when operations are attempted on a nil or closed State.
var ErrStateClosed = errors.New("moelua: state is closed")

type savedCloseScope struct {
	id    uint64
	base  int32
	frame int32
}

func (th *Thread) saveCloseScope() savedCloseScope {
	return savedCloseScope{
		id:    th.topScopeID,
		base:  th.topScopeBase,
		frame: th.topScopeFrame,
	}
}

func (th *Thread) restoreCloseScope(sv savedCloseScope) {
	th.topScopeID = sv.id
	th.topScopeBase = sv.base
	th.topScopeFrame = sv.frame
}

func (th *Thread) clearCloseScope() {
	th.topScopeID = 0
	th.topScopeBase = 0
	th.topScopeFrame = 0
}

// CloseSlot identifies an active to-be-closed resource slot registered in a CloseScope.
type CloseSlot struct {
	s       *State
	thRef   arena.ObjRef
	scopeID uint64
	seq     uint64
	idx     int
}

// CloseScope manages Go-scoped to-be-closed Lua resources backed directly by the active
// Thread's in-stack TBC delta chain (the Go equivalent of Lua 5.5 lua_toclose / lua_closeslot).
// Nested CloseScopes on the same frame must be closed in strict LIFO order; any unclosed
// to-be-closed resources on a returning native frame or debug hook are closed automatically
// on frame exit via the thread's in-stack TBC chain.
type CloseScope struct {
	s        *State
	thRef    arena.ObjRef
	id       uint64
	prev     savedCloseScope
	base     int
	savedTop int
	nframe   int
	closed   bool
}

// OpenCloseScope opens a lexical Go host scope for to-be-closed Lua resources on the
// currently executing Thread. Allocates zero VM or Go heap memory.
func (s *State) OpenCloseScope() CloseScope {
	if s == nil || s.IsClosed() {
		return CloseScope{s: s}
	}
	th := s.cur()
	if th == nil {
		return CloseScope{s: s}
	}
	base := s.luaFrameTop(th)
	s.nextCloseScopeID++
	id := s.nextCloseScopeID
	sc := CloseScope{
		s:        s,
		thRef:    th.self,
		id:       id,
		prev:     th.saveCloseScope(),
		base:     base,
		savedTop: th.top,
		nframe:   th.nframe,
	}
	th.topScopeID = id
	th.topScopeBase = int32(base)
	th.topScopeFrame = int32(th.nframe)
	return sc
}

func (s *State) closeErrToLuaError(res closeSyncResult) error {
	le := &LuaError{
		Val:         res.errVal,
		cause:       res.cause,
		xpHandled:   !res.raised,
		kind:        errorKindFromCloseStatus(res.status),
		isCallDepth: res.isCallDepth,
	}
	return s.materializeLuaError(le)
}

type preparedCloseErr struct {
	ev          Value
	status      closeStatus
	modified    bool
	isDirectLE  bool
	xpHandled   bool
	isCallDepth bool
	replaced    bool
	cause       error
}

// prepareCloseError extracts Go cause / xpHandled / callDepth metadata and converts err
// into its Lua error value + closeStatus for synchronous TBC error closing (shared by
// CloseScope.Close, finishHostBoundaryErr, and closeHostHookTBC).
func (s *State) prepareCloseError(th *Thread, err error) preparedCloseErr {
	var p preparedCloseErr
	origLE, isDirectLE := err.(*LuaError)
	p.isDirectLE = isDirectLE
	if isDirectLE {
		p.xpHandled = origLE.xpHandled
		p.isCallDepth = origLE.isCallDepth
	} else {
		p.isCallDepth = errors.Is(err, compiler.ErrCStackOverflow)
	}
	conv := s.convertRuntimeError(th, err, true)
	p.ev = conv.val
	p.status = conv.status
	p.modified = conv.modified
	p.replaced = p.status == closeErrMem && !isMemError(err)
	if !p.replaced && !p.xpHandled {
		if !isDirectLE {
			p.cause = err
		} else {
			p.cause = origLE.cause
		}
	}
	if p.replaced {
		p.xpHandled = false
		p.isCallDepth = false
	}
	return p
}

// applyCloseResult merges closeAllSync's replacement result into p, preserving any
// Go error cause raised by __close while clearing causes on handler/OOM replacements.
func (p *preparedCloseErr) applyCloseResult(closeRes closeSyncResult) {
	if closeRes.raised || closeRes.errVal != p.ev || closeRes.status != p.status {
		p.replaced = true
		if closeRes.raised && closeRes.status == closeErrRun {
			p.cause = closeRes.cause
			p.isCallDepth = closeRes.isCallDepth
			p.xpHandled = false
		} else {
			p.cause = nil
			p.isCallDepth = false
		}
	}
	p.ev = closeRes.errVal
	p.status = closeRes.status
}

func (s *State) finalizeCloseError(p *preparedCloseErr, origErr error, preserveModified bool) error {
	if !p.replaced && (preserveModified || (!p.isDirectLE && !p.modified)) {
		return origErr
	}
	le := &LuaError{
		Val:         p.ev,
		cause:       p.cause,
		xpHandled:   p.xpHandled,
		kind:        errorKindFromCloseStatus(p.status),
		isCallDepth: p.isCallDepth && !p.xpHandled && p.status == closeErrRun,
	}
	_ = s.materializeLuaError(le)
	return le
}

// ToClose marks v as a to-be-closed value in sc (analogous to Lua 5.5 lua_toclose).
// If v is nil or false, it is ignored and a zero CloseSlot is returned with nil error.
// Otherwise v must have a __close metamethod, and v stays GC-rooted on the Thread stack
// until closed via CloseSlot, Close, or frame/error unwind.
func (sc *CloseScope) ToClose(v Value) (CloseSlot, error) {
	if sc == nil || sc.s == nil || sc.s.IsClosed() {
		return CloseSlot{}, ErrStateClosed
	}
	if sc.closed || sc.id == 0 {
		return CloseSlot{}, fmt.Errorf("close scope is already closed")
	}
	s := sc.s
	th := s.cur()
	if th == nil || th.self != sc.thRef || th.nframe != sc.nframe || th.topScopeID != sc.id {
		return CloseSlot{}, fmt.Errorf("close scope is not active on the current frame")
	}
	closable, err := s.checkClosable(v)
	if err == errNonClosableValue {
		return CloseSlot{}, fmt.Errorf("variable '(C temporary)' got a non-closable value")
	}
	if !closable {
		return CloseSlot{}, nil
	}
	// Store a unique monotonic token right below the TBC value slot inside the budgeted
	// Thread stack so reusing a vacated stack index after CloseSlot cannot alias an older
	// CloseSlot handle (zero auxiliary Go slices or unaccounted memory).
	seqIdx := max(s.luaFrameTop(th), sc.base)
	slotIdx := seqIdx + 1
	if slotIdx <= int(th.tbclist) {
		return CloseSlot{}, fmt.Errorf("to-be-closed variable index out of order")
	}
	if err := s.ensureStackWithRoots(th, slotIdx+1, v, nil); err != nil {
		return CloseSlot{}, err
	}
	s.nextCloseSlotSeq++
	seq := s.nextCloseSlotSeq
	st := th.stackSlice(s.arena)
	st[seqIdx] = IntValue(int64(seq))
	st[slotIdx] = v
	th.top = slotIdx + 1
	th.noteStack(th.top)
	th.linkTBC(s.arena, slotIdx)
	return CloseSlot{
		s:       s,
		thRef:   th.self,
		scopeID: sc.id,
		seq:     seq,
		idx:     slotIdx,
	}, nil
}

// CloseSlot closes the most recent active to-be-closed slot registered in sc and clears
// its stack slot to nil (analogous to Lua 5.5 lua_closeslot; non-yieldable per §4.6).
// Closing out of LIFO order, passing a slot from another State/scope, reusing an
// already-closed slot token, or passing a falsy/zero CloseSlot returns an error.
func (sc *CloseScope) CloseSlot(slot CloseSlot) error {
	if sc == nil || sc.s == nil || sc.s.IsClosed() {
		return ErrStateClosed
	}
	if sc.closed || sc.id == 0 {
		return fmt.Errorf("close scope is already closed")
	}
	s := sc.s
	th := s.cur()
	if th == nil || th.self != sc.thRef || th.nframe != sc.nframe || th.topScopeID != sc.id {
		return fmt.Errorf("close scope is not active on the current frame")
	}
	if slot.s != s || slot.scopeID != sc.id || slot.thRef != sc.thRef || slot.seq == 0 ||
		slot.idx <= sc.base || int(th.tbclist) != slot.idx {
		return fmt.Errorf("no variable to close at given slot")
	}
	st := th.stackSlice(s.arena)
	if slot.idx >= len(st) || st[slot.idx-1] != IntValue(int64(slot.seq)) {
		return fmt.Errorf("no variable to close at given slot")
	}
	if s.nCcalls == 0 {
		s.closeSelfPending = false
	} else if s.closeSelfPending {
		return errCoroCloseSelf
	}
	st[slot.idx-1] = NilValue()
	savedNCcalls := s.nCcalls
	savedErrFunc := th.errFuncSlot
	savedTop := th.top
	th.errFuncSlot = 0
	th.nny++
	closeRes := th.closeAllSync(s, slot.idx, closeKeepTop, NilValue())
	if s.IsClosed() {
		return ErrStateClosed
	}
	th.nny--
	th.errFuncSlot = savedErrFunc
	s.nCcalls = savedNCcalls
	if savedNCcalls == 0 {
		s.closeSelfPending = false
	}
	st = th.stackSlice(s.arena)
	if slot.idx < len(st) {
		st[slot.idx] = NilValue()
		st[slot.idx-1] = NilValue()
	}
	if savedTop == slot.idx+1 && th.top >= slot.idx-1 {
		if end := min(th.top, len(st)); slot.idx-1 < end {
			fillNil(st[slot.idx-1 : end])
		}
		th.top = slot.idx - 1
	}
	if s.closeSelfPending {
		return errCoroCloseSelf
	}
	if closeRes.hasErr() {
		return s.closeErrToLuaError(closeRes)
	}
	return nil
}

func (sc *CloseScope) clearScopeTop(s *State, th *Thread) {
	if th.top > sc.base {
		st := th.stackSlice(s.arena)
		if end := min(th.top, len(st)); sc.base < end {
			fillNil(st[sc.base:end])
		}
	}
	th.top = sc.savedTop
	if sc.nframe == 0 && th.openUpval == arena.NullRef && th.highStack > sc.base {
		th.highStack = sc.base
	}
}

// Close closes all remaining to-be-closed values registered in sc in strict LIFO order.
// Nested scopes on the same frame must be closed in LIFO order: calling Close on a
// non-innermost scope or a stale value copy while a newer scope is active returns an
// error without disturbing the active scope. Calling Close multiple times on the same
// CloseScope instance is safe and idempotent.
func (sc *CloseScope) Close(err error) error {
	if sc == nil || sc.closed {
		return err
	}
	if sc.s == nil || sc.s.IsClosed() {
		sc.closed = true
		if err != nil {
			return err
		}
		return ErrStateClosed
	}
	if sc.id == 0 {
		sc.closed = true
		return err
	}
	s := sc.s
	th := s.cur()
	if th == nil || th.self != sc.thRef || th.nframe != sc.nframe {
		if sc.thRef != arena.NullRef && s.arena.IsLive(sc.thRef) && s.arena.Header(sc.thRef).Kind == gcKindThread {
			owner := arena.AsSmall[Thread](s.arena, sc.thRef)
			if owner.nframe < sc.nframe || owner.topScopeID == 0 ||
				(int(owner.topScopeFrame) == sc.nframe && owner.topScopeID < sc.id) {
				sc.closed = true
				return err
			}
		}
		if err != nil {
			return err
		}
		return fmt.Errorf("close scope closed on wrong thread or frame")
	}
	if th.topScopeID != sc.id {
		if th.topScopeID == 0 || int(th.topScopeFrame) != sc.nframe || th.topScopeID < sc.id {
			// Already closed via frame unwind or an earlier Close on a value copy.
			sc.closed = true
			return err
		}
		// Another scope with a higher ID is currently active on this frame; do not guess
		// containment or disturb its resources.
		if err != nil {
			return err
		}
		return fmt.Errorf("close scope is not the innermost active scope")
	}
	th.restoreCloseScope(sc.prev)
	sc.closed = true
	if errors.Is(err, errYieldSentinel) {
		return err
	}
	if errors.Is(err, errCoroCloseSelf) || s.closeSelfPending {
		if err != nil {
			return err
		}
		return errCoroCloseSelf
	}
	if !th.hasTBCAtOrAbove(sc.base) {
		if th.openUpval != arena.NullRef {
			th.closeUpvals(s, sc.base)
		}
		sc.clearScopeTop(s, th)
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
			s.closeSelfPending = false
		}
	}()

	if err == nil {
		closeRes := th.closeAllSync(s, sc.base, closeOK, NilValue())
		if s.IsClosed() {
			return ErrStateClosed
		}
		sc.clearScopeTop(s, th)
		if s.closeSelfPending {
			return errCoroCloseSelf
		}
		if sc.nframe == 0 && !th.inErrHandler {
			th.shrinkStack(s)
		}
		if !closeRes.hasErr() {
			return nil
		}
		return s.closeErrToLuaError(closeRes)
	}

	p := s.prepareCloseError(th, err)
	if s.IsClosed() {
		return ErrStateClosed
	}
	if s.closeSelfPending {
		sc.clearScopeTop(s, th)
		return errCoroCloseSelf
	}
	closeRes := th.closeAllSync(s, sc.base, p.status, p.ev)
	if s.IsClosed() {
		return ErrStateClosed
	}
	p.applyCloseResult(closeRes)
	sc.clearScopeTop(s, th)
	if s.closeSelfPending {
		return errCoroCloseSelf
	}
	if sc.nframe == 0 && !th.inErrHandler {
		th.shrinkStack(s)
	}
	return s.finalizeCloseError(&p, err, true)
}

// startNativeReturnTBC initiates TBC closing for a native frame returning normally,
// mirroring PUC-Rio ldo.c:581-594 (moveresults CIST_TBC) and ldo.c:841-859 (finishCcall
// CIST_CLSRET) across both yieldable coroutines and non-yieldable main/host calls.
//
// Returns (pushed=true, nil) when a Lua/flat/native __close frame was pushed on top of the
// live frameNative, (pushed=false, nil) when all TBC variables closed synchronously and
// frameNative was already popped with results placed at st[funcIdx:th.top], or (false, err)
// on yield (errYieldSentinel) or error (leaving frameNative on th.frames for the enclosing
// pcall/xpcall or host boundary to unwind before closing remaining outer TBC variables).
//
//go:noinline
func (s *State) startNativeReturnTBC(th *Thread, funcIdx, nargs int, res []Value, rv Value, single bool, entryDepth int) (bool, error) {
	nRet := len(res)
	if single {
		nRet = 1
	}
	retSrc := max(th.top, funcIdx+1+nargs)
	if !single && nRet > 0 && retSrc+nRet+4 > th.stackLen-stackSlack && slicesOverlapValues(res, th.stackSlice(s.arena)) {
		cp := make([]Value, nRet)
		copy(cp, res)
		res = cp
	}
	if err := s.ensureStackWithRoots(th, retSrc+nRet+4, rv, res); err != nil {
		return false, err
	}
	st := th.stackSlice(s.arena)
	if single {
		st[retSrc] = rv
	} else if nRet > 0 {
		copy(st[retSrc:retSrc+nRet], res)
	}
	th.top = retSrc + nRet
	th.noteStack(th.top)

	nfIdx := th.nframe - 1
	cf := &th.framesSlice(s.arena)[nfIdx]
	cf.dirty = true
	cf.closeLevel = funcIdx + 1
	cf.closeHasErr = false
	cf.closeResume = 1
	cf.closeRetSrc = retSrc
	cf.closeRetN = nRet

	_, cerr := s.resumeCloseTBC(th, cf, entryDepth)
	if cerr != nil {
		return false, cerr
	}
	return th.nframe > nfIdx, nil
}

// finishNativeReturnTBC runs startNativeReturnTBC for multi-return native frames.
// When entryDepth < 0 (direct Go Call boundary), any pushed __close frames run to
// completion synchronously on th before reading results (errors leave frameNative on
// th.frames so finishHostBoundaryErr unwinds it before closing remaining TBC slots).
//
//go:noinline
func (s *State) finishNativeReturnTBC(th *Thread, funcIdx, nargs int, res []Value, entryDepth int) ([]Value, bool, error) {
	nfIdx := th.nframe - 1
	runDepth := entryDepth
	if runDepth < 0 {
		runDepth = nfIdx
	}
	pushed, cerr := s.startNativeReturnTBC(th, funcIdx, nargs, res, NilValue(), false, runDepth)
	if cerr != nil {
		return nil, false, cerr
	}
	if pushed {
		if entryDepth >= 0 {
			return nil, true, nil
		}
		if rerr := s.runNativeReturnTBC(th, nfIdx); rerr != nil {
			return nil, false, rerr
		}
	}
	n := th.top - funcIdx
	var out []Value
	if n > 0 {
		out = make([]Value, n)
		copy(out, th.stackSlice(s.arena)[funcIdx:th.top])
	}
	return out, false, nil
}

// finishNativeReturnTBCFast runs startNativeReturnTBC for single-return FastFn native frames.
//
//go:noinline
func (s *State) finishNativeReturnTBCFast(th *Thread, funcIdx, nargs int, rv Value, entryDepth int) (Value, bool, error) {
	nfIdx := th.nframe - 1
	runDepth := entryDepth
	if runDepth < 0 {
		runDepth = nfIdx
	}
	pushed, cerr := s.startNativeReturnTBC(th, funcIdx, nargs, nil, rv, true, runDepth)
	if cerr != nil {
		return NilValue(), false, cerr
	}
	if pushed {
		if entryDepth >= 0 {
			return NilValue(), true, nil
		}
		if rerr := s.runNativeReturnTBC(th, nfIdx); rerr != nil {
			return NilValue(), false, rerr
		}
	}
	if th.top > funcIdx {
		return th.stackSlice(s.arena)[funcIdx], false, nil
	}
	return NilValue(), false, nil
}

func (s *State) runNativeReturnTBC(th *Thread, nfIdx int) error {
	rerr := s.runThread(th, nfIdx)
	if s.collector == nil {
		return ErrStateClosed
	}
	if uerr := th.takeUncaughtErr(s); uerr != nil {
		rerr = uerr
	}
	if rerr == nil && s.closeSelfPending {
		rerr = errCoroCloseSelf
	}
	return rerr
}
