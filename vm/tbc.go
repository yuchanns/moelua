package vm

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/internal/arena"
)

// ErrStateClosed is returned when operations are attempted on a nil or closed State.
var ErrStateClosed = errors.New("moelua: state is closed")

type savedCloseScope struct {
	id    uint64
	frame int32
}

func (th *Thread) saveCloseScope() savedCloseScope {
	return savedCloseScope{
		id:    th.topScopeID,
		frame: th.topScopeFrame,
	}
}

func (th *Thread) restoreCloseScope(sv savedCloseScope) {
	th.topScopeID = sv.id
	th.topScopeFrame = sv.frame
}

func (th *Thread) clearCloseScope() {
	th.topScopeID = 0
	th.topScopeFrame = 0
}

// takeFrameCloseScope detaches and returns any unclosed CloseScope owned specifically
// by frames[nfIdx] (1-based depth nfIdx+1), leaving any outer frame's scope intact.
func (th *Thread) takeFrameCloseScope(nfIdx int) savedCloseScope {
	if th.topScopeID != 0 && int(th.topScopeFrame) == nfIdx+1 {
		sc := th.saveCloseScope()
		th.clearCloseScope()
		return sc
	}
	return savedCloseScope{}
}

type closeSlotNode struct {
	scopeID uint64
	seq     uint64
	prev    int32 // 1-based previous active node on the same Thread (0 = none), or nextFree when free
	slotIdx int32 // stack index of this TBC slot on Thread (kept in sync across compactFrameTBCAndPayload)
}

type closeSlotPool struct {
	nodesBuf    [8]closeSlotNode
	nodes       []closeSlotNode
	freeNode    int32 // 0-based free-list head (-1 = empty)
	activeNodes uint32
	tailScopeID uint64 // scopeID of the contiguous tail run (0 = invalidated)
	tailCount   uint32 // exact count of contiguous tail nodes belonging to tailScopeID
}

const (
	closeSlotPoolBytes = int64(unsafe.Sizeof(closeSlotPool{}))
	closeSlotNodeBytes = int64(unsafe.Sizeof(closeSlotNode{}))
)

func (s *State) closeSlotPoolMetaBytes() int64 {
	if s.closeSlots == nil {
		return 0
	}
	n := closeSlotPoolBytes
	if cap(s.closeSlots.nodes) > len(s.closeSlots.nodesBuf) {
		n += int64(cap(s.closeSlots.nodes)) * closeSlotNodeBytes
	}
	return n
}

func (s *State) ensureCloseSlotPool(root Value) (*closeSlotPool, error) {
	if s.closeSlots != nil {
		return s.closeSlots, nil
	}
	if err := s.commitMetadataWithRoots(closeSlotPoolBytes, root, NilValue(), nil); err != nil {
		return nil, err
	}
	p := &closeSlotPool{freeNode: -1}
	p.nodes = p.nodesBuf[:0]
	s.closeSlots = p
	return p, nil
}

// appendTailNode appends node to p.nodes (caller guarantees len < cap) and updates the
// contiguous tail-run tracking used for O(1) CloseScope pops.
func (p *closeSlotPool) appendTailNode(node closeSlotNode) int32 {
	idx := len(p.nodes)
	p.nodes = p.nodes[:idx+1]
	p.nodes[idx] = node
	p.activeNodes++
	if p.tailScopeID == node.scopeID {
		p.tailCount++
	} else {
		p.tailScopeID = node.scopeID
		p.tailCount = 1
	}
	return int32(idx + 1)
}

func (p *closeSlotPool) tryTakeFreeNode(node closeSlotNode) int32 {
	if p.freeNode >= 0 {
		idx := p.freeNode
		p.freeNode = p.nodes[idx].prev
		p.nodes[idx] = node
		p.activeNodes++
		p.tailScopeID = 0
		p.tailCount = 0
		return idx + 1
	}
	if len(p.nodes) < cap(p.nodes) {
		return p.appendTailNode(node)
	}
	return 0
}

//go:noinline
func (s *State) allocCloseSlotNode(node closeSlotNode, root Value) (int32, error) {
	p, err := s.ensureCloseSlotPool(root)
	if err != nil {
		return 0, err
	}
	if id := p.tryTakeFreeNode(node); id > 0 {
		return id, nil
	}
	return s.allocCloseSlotNodeSlow(p, node, root)
}

//go:noinline
func (s *State) allocCloseSlotNodeSlow(p *closeSlotPool, node closeSlotNode, root Value) (int32, error) {
	oldCap := cap(p.nodes)
	leavingInline := oldCap == len(p.nodesBuf)
	newCap := max(len(p.nodesBuf)*2, oldCap*2)
	delta := int64(newCap) * closeSlotNodeBytes
	if !leavingInline {
		delta = int64(newCap-oldCap) * closeSlotNodeBytes
	}
	if err := s.commitMetadataWithRoots(delta, root, NilValue(), nil); err != nil {
		return 0, err
	}
	if p.freeNode >= 0 || len(p.nodes) < cap(p.nodes) || cap(p.nodes) != oldCap {
		// Emergency GC inside commitMetadataWithRoots freed dead coroutine close-slot
		// nodes (possibly shrinking p.nodes back to nodesBuf); refund delta and reuse.
		s.mem.AdjustMetadata(-delta)
		if id := p.tryTakeFreeNode(node); id > 0 {
			return id, nil
		}
		return s.allocCloseSlotNodeSlow(p, node, root)
	}
	grown := make([]closeSlotNode, len(p.nodes), newCap)
	copy(grown, p.nodes)
	p.nodes = grown
	return p.appendTailNode(node), nil
}

func (s *State) closeSlotNodePtr(id int32) *closeSlotNode {
	if id <= 0 || s.closeSlots == nil {
		return nil
	}
	idx := int(id - 1)
	if idx >= len(s.closeSlots.nodes) {
		return nil
	}
	return &s.closeSlots.nodes[idx]
}

func (s *State) freeCloseSlotNode(id int32) {
	if id <= 0 || s.closeSlots == nil {
		return
	}
	p := s.closeSlots
	idx := int(id - 1)
	if idx >= len(p.nodes) {
		return
	}
	if p.activeNodes > 0 {
		p.activeNodes--
	}
	if p.activeNodes == 0 {
		p.nodes = p.nodes[:0]
		p.freeNode = -1
		p.tailScopeID = 0
		p.tailCount = 0
		return
	}
	if p.freeNode < 0 && idx == len(p.nodes)-1 {
		p.nodes = p.nodes[:idx]
		if p.tailCount > 0 {
			p.tailCount--
			if p.tailCount == 0 {
				p.tailScopeID = 0
			}
		}
		return
	}
	p.nodes[idx] = closeSlotNode{prev: p.freeNode}
	p.freeNode = int32(idx)
	p.tailScopeID = 0
	p.tailCount = 0
}

// shrinkCloseSlotPool reclaims overflow CloseScope metadata capacity back to the inline
// buffer during GC once no scope slots are active.
func (s *State) shrinkCloseSlotPool() {
	p := s.closeSlots
	if p == nil || p.activeNodes != 0 {
		return
	}
	p.tailScopeID = 0
	p.tailCount = 0
	if cap(p.nodes) > len(p.nodesBuf) {
		oldCap := cap(p.nodes)
		p.nodes = p.nodesBuf[:0]
		p.freeNode = -1
		if !s.IsClosed() {
			s.mem.AdjustMetadata(-int64(oldCap) * closeSlotNodeBytes)
		}
	}
}

//go:noinline
func (s *State) freeThreadCloseSlotsAtOrAbove(th *Thread, level int) {
	if th == nil || th.tbcMetaHead == 0 || s.closeSlots == nil {
		return
	}
	for th.tbcMetaHead != 0 {
		node := s.closeSlotNodePtr(th.tbcMetaHead)
		if node == nil {
			th.tbcMetaHead = 0
			return
		}
		if int(node.slotIdx) < level {
			break
		}
		next := node.prev
		s.freeCloseSlotNode(th.tbcMetaHead)
		th.tbcMetaHead = next
	}
}

//go:noinline
func (s *State) popScopeCloseSlotsSlow(th *Thread, p *closeSlotPool, scopeID uint64) (int, int) {
	n := 0
	minSlot := -1
	for th.tbcMetaHead != 0 {
		idx := int(th.tbcMetaHead - 1)
		if idx < 0 || idx >= len(p.nodes) {
			th.tbcMetaHead = 0
			break
		}
		node := p.nodes[idx]
		if node.scopeID != scopeID {
			break
		}
		minSlot = int(node.slotIdx)
		s.freeCloseSlotNode(th.tbcMetaHead)
		th.tbcMetaHead = node.prev
		n++
	}
	return n, minSlot
}

func (s *State) popScopeCloseSlots(th *Thread, scopeID uint64) (int, int) {
	p := s.closeSlots
	if p == nil || th.tbcMetaHead == 0 {
		return 0, -1
	}
	if p.freeNode < 0 && p.tailScopeID == scopeID && p.tailCount > 0 &&
		th.tbcMetaHead == int32(len(p.nodes)) && int(p.tailCount) <= len(p.nodes) {
		// Fast O(1) bulk pop backed directly by pool-owned tail run state (immune to Go value
		// copies of CloseScope): p.nodes[base:] belongs exclusively to scopeID, and prev != scopeID
		// proves no earlier interleaved nodes of scopeID remain below base.
		base := len(p.nodes) - int(p.tailCount)
		prev := p.nodes[base].prev
		if prev == 0 || (int(prev-1) < base && p.nodes[prev-1].scopeID != scopeID) {
			n := int(p.tailCount)
			minSlot := int(p.nodes[base].slotIdx)
			p.nodes = p.nodes[:base]
			p.activeNodes -= uint32(n)
			p.tailScopeID = 0
			p.tailCount = 0
			th.tbcMetaHead = prev
			return n, minSlot
		}
	}
	return s.popScopeCloseSlotsSlow(th, p, scopeID)
}

// CloseSlot identifies an active to-be-closed resource slot registered in a CloseScope.
type CloseSlot struct {
	s       *State
	thRef   arena.ObjRef
	scopeID uint64
	seq     uint64
}

// CloseScope manages Go-scoped to-be-closed Lua resources backed directly by the active
// Thread's in-stack TBC delta chain (the Go equivalent of Lua 5.5 lua_toclose / lua_closeslot).
// Nested CloseScopes on the same frame must be closed in strict LIFO order; any unclosed
// to-be-closed resources on a returning native frame or debug hook are closed automatically
// on frame exit via the thread's in-stack TBC chain.
type CloseScope struct {
	s        *State
	thRef    arena.ObjRef
	contGen  uint32
	id       uint64
	prev     savedCloseScope
	base     int
	savedTop int
	nframe   int32
	closed   bool
}

func (sc *CloseScope) frameBase(s *State, th *Thread) int {
	if nf := int(sc.nframe); nf > 0 && nf <= th.nframe {
		return th.framesSlice(s.arena)[nf-1].base
	}
	return 0
}

//go:noinline
func (s *State) scopeToCloseSlot(th *Thread, sc *CloseScope) int {
	frames := th.framesSlice(s.arena)
	slotIdx := s.luaFrameTopIn(th, frames)
	if frames[int(sc.nframe)-1].contGen() == sc.contGen && sc.base > slotIdx {
		slotIdx = sc.base
	}
	return slotIdx
}

//go:noinline
func (s *State) openCloseScopeFrame(th *Thread) (int, uint32) {
	frames := th.framesSlice(s.arena)
	return s.luaFrameTopIn(th, frames), frames[th.nframe-1].contGen()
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
	base := th.top
	var contGen uint32
	if th.nframe > 0 {
		base, contGen = s.openCloseScopeFrame(th)
	}
	s.nextCloseScopeID++
	id := s.nextCloseScopeID
	sc := CloseScope{
		s:        s,
		thRef:    th.self,
		contGen:  contGen,
		id:       id,
		prev:     th.saveCloseScope(),
		base:     base,
		savedTop: th.top,
		nframe:   int32(th.nframe),
	}
	th.topScopeID = id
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
	if th == nil || th.self != sc.thRef || th.nframe != int(sc.nframe) || th.topScopeID != sc.id {
		return CloseSlot{}, fmt.Errorf("close scope is not active on the current frame")
	}
	closable, err := s.checkClosable(v)
	if err != nil {
		if err == errNonClosableValue {
			return CloseSlot{}, fmt.Errorf("variable '(C temporary)' got a non-closable value")
		}
		return CloseSlot{}, err
	}
	if !closable {
		return CloseSlot{}, nil
	}
	var slotIdx int
	if sc.nframe == 0 {
		slotIdx = max(th.top, sc.base)
	} else {
		slotIdx = s.scopeToCloseSlot(th, sc)
	}
	if slotIdx <= int(th.tbclist) {
		return CloseSlot{}, fmt.Errorf("to-be-closed variable index out of order")
	}
	if err := s.ensureStackWithRoots(th, slotIdx+1, v, nil); err != nil {
		return CloseSlot{}, err
	}
	s.nextCloseSlotSeq++
	seq := s.nextCloseSlotSeq
	node := closeSlotNode{
		scopeID: sc.id,
		seq:     seq,
		prev:    th.tbcMetaHead,
		slotIdx: int32(slotIdx),
	}
	if p := s.closeSlots; p != nil && p.freeNode < 0 && len(p.nodes) < cap(p.nodes) {
		th.tbcMetaHead = p.appendTailNode(node)
	} else {
		nodeID, aerr := s.allocCloseSlotNode(node, v)
		if aerr != nil {
			return CloseSlot{}, aerr
		}
		th.tbcMetaHead = nodeID
	}
	st := th.stackSlice(s.arena)
	st[slotIdx] = v
	th.top = slotIdx + 1
	th.noteStack(th.top)
	th.linkTBC(s.arena, slotIdx)
	return CloseSlot{
		s:       s,
		thRef:   th.self,
		scopeID: sc.id,
		seq:     seq,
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
	if th == nil || th.self != sc.thRef || th.nframe != int(sc.nframe) || th.topScopeID != sc.id {
		return fmt.Errorf("close scope is not active on the current frame")
	}
	if slot.s != s || slot.scopeID != sc.id || slot.thRef != sc.thRef || slot.seq == 0 || th.tbcMetaHead == 0 {
		return fmt.Errorf("no variable to close at given slot")
	}
	topNode := s.closeSlotNodePtr(th.tbcMetaHead)
	fBase := sc.frameBase(s, th)
	if topNode == nil || topNode.scopeID != sc.id || topNode.seq != slot.seq ||
		int(topNode.slotIdx) != int(th.tbclist) || int(th.tbclist) < fBase {
		return fmt.Errorf("no variable to close at given slot")
	}
	slotIdx := int(th.tbclist)
	if s.nCcalls == 0 {
		if th.closeSelfPending {
			s.clearCloseSelf(th)
		}
	} else if th.closeSelfPending {
		return errCoroCloseSelf
	}
	nextNode := topNode.prev
	s.freeCloseSlotNode(th.tbcMetaHead)
	th.tbcMetaHead = nextNode
	savedNCcalls := s.nCcalls
	savedErrFunc := th.errFuncSlot
	savedTop := th.top
	th.errFuncSlot = 0
	th.nny++
	closeRes := th.closeAllSyncMode(s, slotIdx, closeOK, NilValue(), closePreserve)
	if s.IsClosed() {
		return ErrStateClosed
	}
	th.nny--
	th.errFuncSlot = savedErrFunc
	s.nCcalls = savedNCcalls
	if savedNCcalls == 0 && th.closeSelfPending {
		s.clearCloseSelf(th)
	}
	st := th.stackSlice(s.arena)
	if slotIdx < len(st) {
		th.setLocalSlot(s.arena, slotIdx, NilValue())
	}
	if savedTop == slotIdx+1 && th.top >= slotIdx {
		if end := min(th.top, len(st)); slotIdx < end {
			fillNil(st[slotIdx:end])
		}
		th.top = slotIdx
		if th.compileTracking {
			th.noteCompileScopeTop()
		}
	}
	if th.closeSelfPending {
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

//go:noinline
func (sc *CloseScope) closeFrameMeta(s *State, th *Thread) (crossedCont bool, fBase int) {
	cf := &th.framesSlice(s.arena)[int(sc.nframe)-1]
	return cf.contGen() != sc.contGen, cf.base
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
	if th == nil || th.self != sc.thRef || th.nframe != int(sc.nframe) {
		if sc.thRef != arena.NullRef && s.arena.IsLive(sc.thRef) && s.arena.Header(sc.thRef).Kind == gcKindThread {
			owner := arena.AsSmall[Thread](s.arena, sc.thRef)
			if owner.nframe < int(sc.nframe) || owner.topScopeID == 0 ||
				(owner.topScopeFrame == sc.nframe && owner.topScopeID < sc.id) {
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
		if th.topScopeID == 0 || th.topScopeFrame != sc.nframe || th.topScopeID < sc.id {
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
	var crossedCont bool
	var fBase int
	if sc.nframe > 0 {
		crossedCont, fBase = sc.closeFrameMeta(s, th)
	}
	th.restoreCloseScope(sc.prev)
	sc.closed = true
	if th.compileTracking && th.compileScopeID == sc.id {
		th.compileScopeID = sc.prev.id
		th.compileScopeFr = sc.prev.frame
	}
	nToClose, minSlot := s.popScopeCloseSlots(th, sc.id)
	if err != nil {
		if err == errYieldSentinel || err == errContSentinel || errors.Is(err, errYieldSentinel) || errors.Is(err, errContSentinel) {
			return err
		}
		if errors.Is(err, errCoroCloseSelf) {
			return err
		}
	}
	if th.closeSelfPending {
		if err != nil {
			return err
		}
		return errCoroCloseSelf
	}
	topTBC := int(th.tbclist)
	if nToClose <= 0 || minSlot < fBase || topTBC < minSlot {
		if !crossedCont && th.openUpval != arena.NullRef {
			th.closeUpvals(s, sc.base)
		}
		if !crossedCont && sc.nframe == 0 && th.top <= sc.savedTop {
			sc.clearScopeTop(s, th)
		}
		return err
	}
	closeLevel := minSlot
	fullTail := !crossedCont && closeLevel == sc.base && th.top == sc.base+nToClose && topTBC == sc.base+nToClose-1
	closeMode := closePreserve
	if fullTail {
		closeMode = closeTruncate
	}

	savedNCcalls := s.nCcalls
	savedErrFunc := th.errFuncSlot
	th.errFuncSlot = 0
	th.nny++
	restore := func() bool {
		closedSelf := th.closeSelfPending
		th.nny--
		th.errFuncSlot = savedErrFunc
		s.nCcalls = savedNCcalls
		if savedNCcalls == 0 && closedSelf {
			s.clearCloseSelf(th)
		}
		return closedSelf
	}

	if err == nil {
		closeRes := th.closeAllSyncMode(s, closeLevel, closeOK, NilValue(), closeMode)
		if s.IsClosed() {
			return ErrStateClosed
		}
		closedSelf := restore()
		if fullTail {
			sc.clearScopeTop(s, th)
		}
		if th.compileTracking {
			th.noteCompileScopeTop()
		}
		if closedSelf {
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
	if th.closeSelfPending {
		restore()
		if fullTail {
			sc.clearScopeTop(s, th)
		} else {
			th.discardTBCAtOrAbove(s, closeLevel)
		}
		if th.compileTracking {
			th.noteCompileScopeTop()
		}
		return errCoroCloseSelf
	}
	closeRes := th.closeAllSyncMode(s, closeLevel, p.status, p.ev, closeMode)
	if s.IsClosed() {
		return ErrStateClosed
	}
	closedSelf := restore()
	p.applyCloseResult(closeRes)
	if fullTail {
		sc.clearScopeTop(s, th)
	}
	if th.compileTracking {
		th.noteCompileScopeTop()
	}
	if closedSelf {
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
func (s *State) startNativeReturnTBC(th *Thread, funcIdx int, res []Value, rv Value, single bool, entryDepth int) (bool, error) {
	nfIdx := th.nframe - 1
	if th.framesSlice(s.arena)[nfIdx].isStagedHostCont() {
		s.discardFrameStagedCont(th, nfIdx)
	}
	nRet := len(res)
	if single {
		nRet = 1
	}
	retSrc := max(th.top, max(funcIdx+1, int(th.tbclist)+1))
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

	cf := &th.framesSlice(s.arena)[nfIdx]
	cf.dirty = true
	cf.closeLevel = funcIdx + 1
	cf.closeStatus = closeOK
	cf.closeResume = 1
	cf.closeRetSrc = retSrc
	cf.closeRetN = nRet

	_, cerr := s.resumeCloseTBC(th, cf, entryDepth)
	if cerr != nil {
		return false, cerr
	}
	return th.nframe > nfIdx, nil
}

// finishDirectNativeFrames completes pushed native return-TBC or continuation frames at a
// direct Go Call boundary (entryDepth < 0) and reads the resulting slice from st[funcIdx:th.top].
func (s *State) finishDirectNativeFrames(th *Thread, funcIdx, nfIdx int, pushed bool) ([]Value, bool, error) {
	if pushed {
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

// finishDirectNativeFramesFast is the zero-alloc single-return counterpart of finishDirectNativeFrames.
func (s *State) finishDirectNativeFramesFast(th *Thread, funcIdx, nfIdx int, pushed bool) (Value, bool, error) {
	if pushed {
		if rerr := s.runNativeReturnTBC(th, nfIdx); rerr != nil {
			return NilValue(), false, rerr
		}
	}
	if th.top > funcIdx {
		return th.stackSlice(s.arena)[funcIdx], false, nil
	}
	return NilValue(), false, nil
}

// finishNativeReturnTBC runs startNativeReturnTBC for multi-return native frames.
// When entryDepth < 0 (direct Go Call boundary), any pushed __close frames run to
// completion synchronously on th before reading results (errors leave frameNative on
// th.frames so finishHostBoundaryErr unwinds it before closing remaining TBC slots).
//
//go:noinline
func (s *State) finishNativeReturnTBC(th *Thread, funcIdx int, res []Value, entryDepth int) ([]Value, bool, error) {
	nfIdx := th.nframe - 1
	runDepth := entryDepth
	if runDepth < 0 {
		runDepth = nfIdx
	}
	pushed, cerr := s.startNativeReturnTBC(th, funcIdx, res, NilValue(), false, runDepth)
	if cerr != nil {
		return nil, false, cerr
	}
	if entryDepth >= 0 && pushed {
		return nil, true, nil
	}
	return s.finishDirectNativeFrames(th, funcIdx, nfIdx, pushed)
}

// finishNativeReturnTBCFast runs startNativeReturnTBC for single-return FastFn native frames.
//
//go:noinline
func (s *State) finishNativeReturnTBCFast(th *Thread, funcIdx int, rv Value, entryDepth int) (Value, bool, error) {
	nfIdx := th.nframe - 1
	runDepth := entryDepth
	if runDepth < 0 {
		runDepth = nfIdx
	}
	pushed, cerr := s.startNativeReturnTBC(th, funcIdx, nil, rv, true, runDepth)
	if cerr != nil {
		return NilValue(), false, cerr
	}
	if entryDepth >= 0 && pushed {
		return NilValue(), true, nil
	}
	return s.finishDirectNativeFramesFast(th, funcIdx, nfIdx, pushed)
}

func (s *State) runNativeReturnTBC(th *Thread, nfIdx int) error {
	rerr := s.runThread(th, nfIdx)
	if s.collector == nil {
		return ErrStateClosed
	}
	if uerr := th.takeUncaughtErr(s); uerr != nil {
		rerr = uerr
	}
	if rerr == nil && th.closeSelfPending {
		rerr = errCoroCloseSelf
	}
	return rerr
}
