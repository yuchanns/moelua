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

func (th *Thread) hasFrameCloseScope() bool {
	return th.topScopeID != 0 && int(th.topScopeFrame) == th.nframe
}

func (th *Thread) frameBase(s *State) int {
	if th.nframe <= 0 {
		return 0
	}
	return th.framesSlice(s.arena)[th.nframe-1].base
}

// hasFrameTBC reports whether the current frame has at least one active TBC variable.
func (th *Thread) hasFrameTBC(s *State) bool {
	return th.tbclist >= 0 && (th.nframe == 0 || th.hasFrameTBCSlow(s))
}

//go:noinline
func (th *Thread) hasFrameTBCSlow(s *State) bool {
	return int(th.tbclist) >= th.framesSlice(s.arena)[th.nframe-1].base
}

// hasFrameCloseScopeTBC reports whether the current frame has an active CloseScope
// and at least one active to-be-closed variable on this frame (in the current scope
// or an enclosing same-frame scope).
func (th *Thread) hasFrameCloseScopeTBC(s *State) bool {
	if th.topScopeID == 0 || th.tbclist < 0 || int(th.topScopeFrame) != th.nframe {
		return false
	}
	return th.nframe == 0 || int(th.tbclist) >= th.framesSlice(s.arena)[th.nframe-1].base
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
	floor := max(sc.base, int(th.contProtectTop))
	var hadScopeStaged bool
	if s.staged.scopeID != 0 {
		if s.hasSingleStagedOnFrame(th.self, sc.nframe) {
			s.staged.syncOneStaged(st, stagedPushFrame)
			hadScopeStaged = s.staged.scopeID == sc.id
		} else {
			hadScopeStaged = s.syncStagedSlow(th, st, sc.nframe, sc.id, stagedPushFrame)
		}
	}
	th.errFuncSlot = 0
	th.nny++
	closeRes := th.closeAllSyncMode(s, slot.idx, closeKeepTop, NilValue(), true)
	if s.IsClosed() {
		return ErrStateClosed
	}
	th.nny--
	th.errFuncSlot = savedErrFunc
	s.nCcalls = savedNCcalls
	if s.closeSelfPending {
		if savedNCcalls == 0 {
			s.closeSelfPending = false
		}
		if hadScopeStaged {
			s.discardStagedScope(th.self, sc.nframe, sc.id)
		}
		// Leave remaining unclosed TBC slots (including slot.idx if an inner TBC
		// self-closed before popping it) intact for closeThreadSync.
		return errCoroCloseSelf
	}
	st = th.stackSlice(s.arena)
	var singleStaged bool
	if s.staged.scopeID != 0 {
		singleStaged = s.hasSingleStagedOnFrame(th.self, sc.nframe)
		if singleStaged {
			s.staged.syncOneStaged(st, stagedPullFrame)
		} else {
			s.syncStagedSlow(th, st, sc.nframe, 0, stagedPullFrame)
		}
	}
	if hadScopeStaged && s.staged.scopeID != 0 && th.hasFrameTBC(s) {
		dstBase := max(floor, int(th.tbclist)+1)
		if singleStaged && s.staged.scopeID == sc.id {
			src := int(s.staged.base)
			if dstBase < src && src < len(st) {
				st[dstBase] = st[src]
				s.staged.base = int32(dstBase)
				dstBase++
			} else {
				dstBase = max(dstBase, src+1)
			}
			if end := min(th.top, len(st)); dstBase < end {
				fillNil(st[dstBase:end])
			}
			th.top = dstBase
		} else {
			s.repackStagedScope(th, sc.nframe, sc.id, dstBase, sc.id, false)
		}
	} else if hadScopeStaged || (savedTop == slot.idx+1 && th.top >= slot.idx-1) {
		if hadScopeStaged {
			s.discardStagedScope(th.self, sc.nframe, sc.id)
		}
		rewindTop := max(floor, int(th.tbclist)+1)
		if end := min(th.top, len(st)); rewindTop < end {
			fillNil(st[rewindTop:end])
		}
		th.top = rewindTop
	} else if slot.idx < len(st) {
		st[slot.idx] = NilValue()
	}
	if closeRes.hasErr() {
		return s.closeErrToLuaError(closeRes)
	}
	return nil
}

func (sc *CloseScope) clearScopeTopWithStack(th *Thread, st []Value, protectTop int) {
	if protectTop > sc.base {
		if end := min(th.top, len(st)); protectTop < end {
			fillNil(st[protectTop:end])
		}
		th.top = protectTop
		return
	}
	if end := min(th.top, len(st)); sc.base < end {
		fillNil(st[sc.base:end])
	}
	th.top = sc.savedTop
	if sc.nframe == 0 && th.openUpval == arena.NullRef && th.highStack > sc.base {
		th.highStack = sc.base
	}
}

func (sc *CloseScope) clearScopeTop(s *State, th *Thread, protectTop int) {
	var st []Value
	if th.top > max(sc.base, protectTop) {
		st = th.stackSlice(s.arena)
	}
	sc.clearScopeTopWithStack(th, st, protectTop)
}

//go:noinline
func (sc *CloseScope) closeMismatch(s *State, th *Thread, err error) error {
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
	if th == nil || th.self != sc.thRef || th.nframe != sc.nframe || th.topScopeID != sc.id {
		return sc.closeMismatch(s, th, err)
	}
	protectTop := int(th.contProtectTop)
	th.restoreCloseScope(sc.prev)
	sc.closed = true
	if sc.id < th.minClosedScopeID {
		th.minClosedScopeID = sc.id
	}
	if th.nframe > 0 {
		cf := &th.framesSlice(s.arena)[th.nframe-1]
		if cf.kind == frameNative && uint64(cf.concatStart) == sc.id {
			cf.saveContCloseScope(th)
		}
	}
	if err != nil {
		if err == errYieldSentinel || errors.Is(err, errYieldSentinel) {
			s.discardStagedScope(th.self, sc.nframe, sc.id)
			return err
		}
		if err == errCoroCloseSelf || errors.Is(err, errCoroCloseSelf) {
			s.discardStagedScope(th.self, sc.nframe, sc.id)
			return err
		}
	}
	if s.closeSelfPending {
		s.discardStagedScope(th.self, sc.nframe, sc.id)
		if err != nil {
			return err
		}
		return errCoroCloseSelf
	}
	hasOuterSameFrame := sc.prev.id != 0 && int(sc.prev.frame) == sc.nframe
	if !th.hasTBCAtOrAbove(sc.base) {
		if th.openUpval != arena.NullRef {
			th.closeUpvals(s, sc.base)
		}
		if s.staged.scopeID != 0 {
			if err == nil && hasOuterSameFrame && th.hasFrameTBC(s) {
				if s.pushStagedScopeToStack(th, sc.nframe, sc.id) {
					s.promoteStagedScope(th, sc, protectTop)
					return nil
				}
			} else {
				s.discardStagedScope(th.self, sc.nframe, sc.id)
			}
		}
		sc.clearScopeTop(s, th, protectTop)
		return err
	}

	savedNCcalls := s.nCcalls
	savedErrFunc := th.errFuncSlot
	th.errFuncSlot = 0
	th.nny++

	var p preparedCloseErr
	var hasScopeStaged bool
	if err == nil {
		if s.staged.scopeID != 0 {
			hasScopeStaged = s.pushStagedFrameToStack(th, th.stackSlice(s.arena), sc.nframe, sc.id)
		}
		if hasScopeStaged || protectTop > sc.base {
			p.status = closeKeepTop
		}
	} else {
		if s.staged.scopeID != 0 {
			s.discardStagedScope(th.self, sc.nframe, sc.id)
			if s.staged.scopeID != 0 {
				s.pushStagedFrameToStack(th, th.stackSlice(s.arena), sc.nframe, 0)
			}
		}
		p = s.prepareCloseError(th, err)
	}
	var closeRes closeSyncResult
	if !s.closeSelfPending {
		closeRes = th.closeAllSyncMode(s, sc.base, p.status, p.ev, true)
	}
	if s.IsClosed() {
		return ErrStateClosed
	}
	th.nny--
	th.errFuncSlot = savedErrFunc
	s.nCcalls = savedNCcalls
	if s.closeSelfPending {
		if savedNCcalls == 0 {
			s.closeSelfPending = false
		}
		if hasScopeStaged {
			s.discardStagedScope(th.self, sc.nframe, sc.id)
		}
		// Leave the remaining stack chain intact for closeThreadSync.
		return errCoroCloseSelf
	}
	st := th.stackSlice(s.arena)
	if s.staged.scopeID != 0 {
		s.pullStagedFrameFromStack(th, st, sc.nframe)
		if hasScopeStaged {
			if !closeRes.hasErr() && hasOuterSameFrame && th.hasFrameTBC(s) {
				s.promoteStagedScope(th, sc, protectTop)
				return nil
			}
			if s.prot == nil && s.staged.scopeID == sc.id {
				s.staged = stagedScopeReturn{}
			} else {
				s.discardStagedScope(th.self, sc.nframe, sc.id)
			}
		}
	}
	sc.clearScopeTopWithStack(th, st, protectTop)
	if sc.nframe == 0 && !th.inErrHandler {
		th.shrinkStack(s)
	}
	if err != nil {
		p.applyCloseResult(closeRes)
		return s.finalizeCloseError(&p, err, true)
	}
	if closeRes.hasErr() {
		return s.closeErrToLuaError(closeRes)
	}
	return nil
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
	st := th.stackSlice(s.arena)
	retSrc := max(th.top, funcIdx+1+nargs)
	inPlace := false

	retBase := max(funcIdx+1+nargs, int(th.tbclist)+1)
	minStagedBase, hasStaged := s.takeFrameStagedReturns(th.self, th.nframe)
	if !single && nRet > 0 {
		if idx, ok := stackSliceIndex(st, res); ok && idx >= retBase {
			retSrc = retBase
			inPlace = true
		}
	}
	if !inPlace && hasStaged {
		retSrc = max(minStagedBase, retBase)
		inPlace = retSrc+nRet <= th.stackLen-stackSlack
	}

	if !inPlace {
		if !single && nRet > 0 && retSrc+nRet+4 > th.stackLen-stackSlack && slicesOverlapValues(res, st) {
			res = cloneValues(res)
		}
		if err := s.ensureStackWithRoots(th, retSrc+nRet+4, rv, res); err != nil {
			return false, err
		}
		st = th.stackSlice(s.arena)
	}
	if single {
		st[retSrc] = rv
	} else if nRet > 0 && &st[retSrc] != &res[0] {
		copy(st[retSrc:retSrc+nRet], res)
	}
	if end := min(th.top, len(st)); retSrc+nRet < end {
		fillNil(st[retSrc+nRet : end])
	}
	th.top = retSrc + nRet
	th.noteStack(th.top)

	nfIdx := th.nframe - 1
	cf := &th.framesSlice(s.arena)[nfIdx]
	cf.dirty = true
	cf.closeLevel = funcIdx + 1
	cf.closeHasErr = false
	cf.closeResume = 1
	cf.closeRetSrc = int32(retSrc)
	cf.closeRetN = int32(nRet)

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
	if uerr := th.takeUncaughtErr(s); uerr != nil {
		rerr = uerr
	}
	if rerr == nil && s.closeSelfPending {
		rerr = errCoroCloseSelf
	}
	return rerr
}
