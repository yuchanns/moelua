package vm

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

// Per-State PUC-Rio Lua 5.5.1 Incremental & Generational GC Bridge:
//
// Wires State's noscan Arena objects (LuaString, Table, Shape, Closure, Upvalue,
// ArenaNative, Userdata, Thread, ArenaProto) directly into internal/arena.Collector.
// Go's GC never scans Lua heaps (O(pages) mark per VM), while Lua's Collector runs
// exact PUC-Rio lgc.c incremental tri-color + generational minor/major cycles,
// weak/ephemeron clearing, LIFO __gc finalizers, and automatic GoRefs reclamation.

// gcClient adapts *State to arena.CollectorClient without per-State callback closure allocations.
type gcClient State

func (g *gcClient) MarkRoots(c *arena.Collector)                       { (*State)(g).gcMarkRoots(c) }
func (g *gcClient) MarkAtomicRoots(c *arena.Collector)                 { (*State)(g).gcMarkRoots(c) }
func (g *gcClient) AfterGrayAgain(c *arena.Collector)                  { (*State)(g).gcRemarkUpvals(c) }
func (g *gcClient) PreSweep(c *arena.Collector)                        { (*State)(g).gcPreSweep(c) }
func (g *gcClient) AuxBytes(a *arena.Arena, ref arena.ObjRef) int64    { return (*State)(g).gcAuxBytes(a, ref) }
func (g *gcClient) Traverse(c *arena.Collector, ref arena.ObjRef) int64 { return (*State)(g).gcTraverse(c, ref) }
func (g *gcClient) TraverseEphemeron(c *arena.Collector, ref arena.ObjRef, dir int) bool {
	return (*State)(g).gcTraverseEphemeron(c, ref, dir)
}
func (g *gcClient) ClearByKeys(c *arena.Collector, ref arena.ObjRef)   { (*State)(g).gcClearByKeys(c, ref) }
func (g *gcClient) ClearByValues(c *arena.Collector, ref arena.ObjRef) { (*State)(g).gcClearByValues(c, ref) }
func (g *gcClient) IsThread(ref arena.ObjRef) bool                     { return (*State)(g).gcIsThread(ref) }
func (g *gcClient) IsOpenUpval(ref arena.ObjRef) bool                  { return (*State)(g).gcIsOpenUpval(ref) }
func (g *gcClient) MarkLeaf(c *arena.Collector, ref arena.ObjRef) bool { return (*State)(g).gcMarkLeaf(c, ref) }
func (g *gcClient) FreeObject(a *arena.Arena, ref arena.ObjRef)        { (*State)(g).gcFreeObject(a, ref) }
func (g *gcClient) RunFinalizer(c *arena.Collector, ref arena.ObjRef)  { (*State)(g).gcRunFinalizer(c, ref) }
func (g *gcClient) CanRunFinalizer() bool                              { return (*State)(g).gcCanRunFinalizer() }
func (g *gcClient) CheckSizes(c *arena.Collector)                      { (*State)(g).gcCheckSizes(c) }
func (g *gcClient) CancelCheck() error                                 { return (*State)(g).gcCancelCheck() }

func (s *State) initCollector() {
	s.collectorVal.InitClient(s.arena, (*gcClient)(s))
	s.collector = &s.collectorVal
	s.intern.arena = s.arena
	s.intern.collector = s.collector
}

func (s *State) markValue(c *arena.Collector, v Value) {
	if v.IsGCObject() {
		c.MarkObject(v.Ref())
	}
}

func (s *State) gcCancelCheck() error {
	if s.abortErr != nil {
		return s.abortErr
	}
	if s.ctx != nil || s.insnLimit > 0 {
		return s.checkNativeCancelStep()
	}
	return nil
}

func (s *State) gcIsThread(ref arena.ObjRef) bool {
	return s.arena.Header(ref).Kind == gcKindThread
}

func (s *State) gcIsOpenUpval(ref arena.ObjRef) bool {
	if s.arena.Header(ref).Kind != gcKindUpvalue {
		return false
	}
	return arena.AsSmall[Upvalue](s.arena, ref).ownerRef != arena.NullRef
}

func (s *State) gcMarkLeaf(c *arena.Collector, ref arena.ObjRef) bool {
	switch s.arena.Header(ref).Kind {
	case gcKindShortStr, gcKindLongStr:
		return true
	case gcKindNative:
		return arena.AsSmall[ArenaNative](s.arena, ref).upvalsRef == arena.NullRef
	case gcKindUpvalue:
		// Match PUC-Rio lgc.c:reallymarkobject (347-355): mark an upvalue's content immediately
		// (both open and closed), while keeping open upvalues gray for gcRemarkUpvals.
		// This prevents UAF when an open upvalue on an unreachable thread is resurrected during
		// ephemeron convergence or finalizer marking after gcRemarkUpvals has already run.
		uv := arena.AsSmall[Upvalue](s.arena, ref)
		if uv.ownerRef == arena.NullRef {
			s.markValue(c, uv.closed)
		} else {
			th := arena.AsSmall[Thread](s.arena, uv.ownerRef)
			stack := th.stackSlice(s.arena)
			if int(uv.stackIdx) < len(stack) {
				s.markValue(c, stack[uv.stackIdx])
			}
		}
		return true
	default:
		return false
	}
}

func (s *State) gcAuxBytes(a *arena.Arena, ref arena.ObjRef) int64 {
	switch a.Header(ref).Kind {
	case gcKindTable:
		t := arena.AsSmall[Table](a, ref)
		var total int64
		if t.arrRef != arena.NullRef {
			total += int64(a.SlotSize(t.arrRef))
		}
		if t.slotsRef != arena.NullRef {
			total += int64(a.SlotSize(t.slotsRef))
		}
		if t.hashRef != arena.NullRef {
			total += int64(a.SlotSize(t.hashRef))
			h := arena.AsSmall[tableHash](a, t.hashRef)
			if h.nodesRef != arena.NullRef {
				total += int64(a.SlotSize(h.nodesRef))
			}
		}
		return total
	case gcKindShape:
		sh := arena.AsSmall[Shape](a, ref)
		var total int64
		if sh.transRef != arena.NullRef {
			total += int64(a.SlotSize(sh.transRef))
		}
		if sh.indexRef != arena.NullRef {
			total += int64(a.SlotSize(sh.indexRef))
		}
		return total
	case gcKindClosure:
		cl := arena.AsSmall[Closure](a, ref)
		if cl.upvalsRef != arena.NullRef {
			return int64(a.SlotSize(cl.upvalsRef))
		}
		return 0
	case gcKindNative:
		an := arena.AsSmall[ArenaNative](a, ref)
		var total int64
		if an.upvalsRef != arena.NullRef {
			total += int64(a.SlotSize(an.upvalsRef))
		}
		if an.upvalIDsRef != arena.NullRef {
			total += int64(a.SlotSize(an.upvalIDsRef))
		}
		return total
	case gcKindUserdata:
		u := arena.AsSmall[Userdata](a, ref)
		var total int64
		if u.uvalsRef != arena.NullRef {
			total += int64(a.SlotSize(u.uvalsRef))
		}
		if u.gcRefsRef != arena.NullRef {
			total += int64(a.SlotSize(u.gcRefsRef))
		}
		if u.bytesRef != arena.NullRef {
			total += int64(a.SlotSize(u.bytesRef))
		}
		return total
	case gcKindThread:
		th := arena.AsSmall[Thread](a, ref)
		var total int64
		if th.stackRef != arena.NullRef {
			total += int64(a.SlotSize(th.stackRef))
		}
		if th.framesRef != arena.NullRef {
			total += int64(a.SlotSize(th.framesRef))
		}
		if th.openUpvalsRef != arena.NullRef {
			total += int64(a.SlotSize(th.openUpvalsRef))
		}
		if th.tbcRef != arena.NullRef {
			total += int64(a.SlotSize(th.tbcRef))
		}
		if th.nativeTBCRef != arena.NullRef {
			total += int64(a.SlotSize(th.nativeTBCRef))
		}
		if th.yieldValsRef != arena.NullRef {
			total += int64(a.SlotSize(th.yieldValsRef))
		}
		if th.syncCloseRef != arena.NullRef {
			total += int64(a.SlotSize(th.syncCloseRef))
		}
		return total
	case gcKindProto:
		ap := arena.AsSmall[ArenaProto](a, ref)
		var total int64
		if ap.constsRef != arena.NullRef {
			total += int64(a.SlotSize(ap.constsRef))
		}
		if ap.subRef != arena.NullRef {
			total += int64(a.SlotSize(ap.subRef))
		}
		if ap.icRef != arena.NullRef {
			total += int64(a.SlotSize(ap.icRef))
			ics := arena.SliceFast[ICEntry](a, ap.icRef, 0, int(ap.nIC))
			for i := range ics {
				if ics[i].polyRef != arena.NullRef {
					total += int64(a.SlotSize(ics[i].polyRef))
				}
			}
		}
		return total
	default:
		return 0
	}
}

func (s *State) gcMarkRoots(c *arena.Collector) {
	if s.registryRef != arena.NullRef {
		c.MarkObject(s.registryRef)
	}
	if s.pkgRef != arena.NullRef {
		c.MarkObject(s.pkgRef)
	}
	if s.fileMetaRef != arena.NullRef {
		c.MarkObject(s.fileMetaRef)
	}
	if s.stringMetaRef != arena.NullRef {
		c.MarkObject(s.stringMetaRef)
	}
	for _, ref := range s.typeMetaRefs {
		if ref != arena.NullRef {
			c.MarkObject(ref)
		}
	}
	if s.shapes.rootRef != arena.NullRef {
		c.MarkObject(s.shapes.rootRef)
	}
	if s.pinnedShapeRef != arena.NullRef {
		c.MarkObject(s.pinnedShapeRef)
	}
	s.markValue(c, s.stdinInput)
	s.markValue(c, s.defaultInput)
	s.markValue(c, s.defaultOutput)
	if s.mainThreadRef != arena.NullRef {
		c.MarkObject(s.mainThreadRef)
	}
	if s.curRef != arena.NullRef && s.curRef != s.mainThreadRef {
		c.MarkObject(s.curRef)
	}
	if s.ext != nil && s.ext.pinnedLive > 0 {
		for i := 1; i < len(s.ext.pinned); i++ {
			if slot := &s.ext.pinned[i]; slot.live {
				s.markValue(c, slot.val)
			}
		}
	}
	if s.tempRootsLen > 0 {
		n := min(s.tempRootsLen, len(s.tempRootsBuf))
		for i := range n {
			if ref := s.tempRootsBuf[i]; ref != arena.NullRef {
				c.MarkObject(ref)
			}
		}
		for _, ref := range s.tempRootsOverflow {
			if ref != arena.NullRef {
				c.MarkObject(ref)
			}
		}
	}
}

// isWeakCollectable reports whether v can be cleared from a weak table.
// Per Lua 5.5 spec (lgc.c:iscleared): strings, numbers, bools, nil, lightud, and
// non-collectable C functions are NEVER weak!
func (s *State) isWeakCollectable(v Value) bool {
	switch v.tag {
	case tagTable, tagClosure, tagUserdata, tagThread:
		return true
	case tagNative:
		return arena.AsSmall[ArenaNative](s.arena, v.Ref()).isCollectable()
	default:
		return false
	}
}

func (s *State) isClearedWeak(c *arena.Collector, v Value) bool {
	if !s.isWeakCollectable(v) {
		// Strings and non-collectable natives survive weak tables; ensure they are marked!
		if v.IsGCObject() {
			c.MarkObject(v.Ref())
		}
		return false
	}
	return c.IsWhite(v.Ref())
}

func (s *State) weakModeOf(t *Table) (weakK, weakV bool) {
	if t.metaRef == arena.NullRef {
		return false, false
	}
	mt := arena.AsSmall[Table](s.arena, t.metaRef)
	mv := mt.RawGetStr(s, s.intern.tm(TMMode))
	if !mv.IsString() {
		return false, false
	}
	ms := s.strOf(mv)
	cancelFn := s.nativeCancelFunc()
	if nul, err := indexByteWithCancel(ms, 0, cancelFn); err != nil {
		return false, false
	} else if nul >= 0 {
		ms = ms[:nul]
	}
	wk, err := containsByteWithCancel(ms, 'k', cancelFn)
	if err != nil {
		return false, false
	}
	wv, err := containsByteWithCancel(ms, 'v', cancelFn)
	if err != nil {
		return false, false
	}
	return wk, wv
}

func (s *State) gcTraverse(c *arena.Collector, ref arena.ObjRef) int64 {
	a := s.arena
	switch a.Header(ref).Kind {
	case gcKindTable:
		return s.gcTraverseTable(c, arena.AsSmall[Table](a, ref))
	case gcKindShape:
		sh := arena.AsSmall[Shape](a, ref)
		if sh.parentRef != arena.NullRef {
			c.MarkObject(sh.parentRef)
		}
		if sh.metaRef != arena.NullRef && !sh.isMetaProxy() {
			c.MarkObject(sh.metaRef)
		}
		s.markValue(c, sh.keyVal)
		return 1
	case gcKindClosure:
		cl := arena.AsSmall[Closure](a, ref)
		if cl.protoRef != arena.NullRef {
			c.MarkObject(cl.protoRef)
		}
		ups := cl.upvalsSlice(a)
		for _, uvRef := range ups {
			if uvRef != arena.NullRef {
				c.MarkObject(uvRef)
			}
		}
		return int64(1 + len(ups))
	case gcKindUpvalue:
		uv := arena.AsSmall[Upvalue](a, ref)
		if uv.ownerRef == arena.NullRef {
			s.markValue(c, uv.closed)
		}
		return 1
	case gcKindNative:
		an := arena.AsSmall[ArenaNative](a, ref)
		ups := an.upvalsSlice(a)
		for _, v := range ups {
			s.markValue(c, v)
		}
		return int64(1 + len(ups))
	case gcKindUserdata:
		u := arena.AsSmall[Userdata](a, ref)
		if u.metaRef != arena.NullRef {
			c.MarkObject(u.metaRef)
		}
		uvals := u.uvalsSlice(a)
		for _, v := range uvals {
			s.markValue(c, v)
		}
		grefs := u.gcRefsSlice(a)
		for _, v := range grefs {
			s.markValue(c, v)
		}
		return int64(1 + len(uvals) + len(grefs))
	case gcKindThread:
		return s.gcTraverseThread(c, arena.AsSmall[Thread](a, ref))
	case gcKindProto:
		ap := arena.AsSmall[ArenaProto](a, ref)
		if ap.constsRef != arena.NullRef {
			consts := arena.SliceFast[Value](a, ap.constsRef, 0, int(ap.nConsts))
			for _, v := range consts {
				s.markValue(c, v)
			}
		}
		if ap.subRef != arena.NullRef {
			subs := arena.SliceFast[arena.ObjRef](a, ap.subRef, 0, int(ap.nSub))
			for _, subRef := range subs {
				if subRef != arena.NullRef {
					c.MarkObject(subRef)
				}
			}
		}
		return int64(1 + ap.nConsts + ap.nSub)
	default:
		return 1
	}
}

func (s *State) gcTraverseTable(c *arena.Collector, t *Table) int64 {
	a := s.arena
	if t.shapeRef != arena.NullRef {
		c.MarkObject(t.shapeRef)
	}
	if t.metaRef != arena.NullRef {
		c.MarkObject(t.metaRef)
	}
	var work int64 = 1
	weakK, weakV := s.weakModeOf(t)
	checkCancel := s.hasInterruptControl()
	if !weakK && !weakV {
		if t.arrKind == arrGeneric && t.arrLen > 0 {
			arr := t.arrValSlice(a)
			for i, v := range arr {
				if checkCancel && (i&4095) == 4095 {
					if err := s.gcCancelCheck(); err != nil {
						c.SetCancelErr(err)
						return work + int64(i)
					}
				}
				s.markValue(c, v)
			}
			work += int64(len(arr))
		}
		if slots := t.slotsSlice(a); len(slots) > 0 {
			for _, v := range slots {
				s.markValue(c, v)
			}
			work += int64(len(slots))
		}
		if t.hashRef != arena.NullRef {
			h := arena.AsSmall[tableHash](a, t.hashRef)
			if h.count > 0 {
				nodes := h.nodesSlice(a)
				for i := range nodes {
					if checkCancel && (i&4095) == 4095 {
						if err := s.gcCancelCheck(); err != nil {
							c.SetCancelErr(err)
							return work + int64(i)
						}
					}
					nd := &nodes[i]
					if nd.state == nodeLive && !nd.val.IsNil() {
						s.markValue(c, nd.key)
						s.markValue(c, nd.val)
					}
				}
				work += int64(len(nodes))
			}
		}
		return work
	}
	if weakK && weakV {
		// All-weak table (lgc.c:620-625): defer clearing to atomic ClearByValues/ClearByKeys
		// without eagerly marking non-weak strings paired with dead keys or values.
		c.MarkAllWeak(t.self)
		return work
	}
	if weakV {
		hasClears := false
		if t.arrKind == arrGeneric && t.arrLen > 0 {
			arr := t.arrValSlice(a)
			for i, v := range arr {
				if checkCancel && (i&4095) == 4095 {
					if err := s.gcCancelCheck(); err != nil {
						c.SetCancelErr(err)
						return work + int64(i)
					}
				}
				if !v.IsNil() {
					if !s.isWeakCollectable(v) {
						s.markValue(c, v)
					} else if c.IsWhite(v.Ref()) {
						hasClears = true
					}
				}
			}
			work += int64(len(arr))
		}
		if slots := t.slotsSlice(a); len(slots) > 0 {
			for _, v := range slots {
				if !v.IsNil() {
					if !s.isWeakCollectable(v) {
						s.markValue(c, v)
					} else if c.IsWhite(v.Ref()) {
						hasClears = true
					}
				}
			}
			work += int64(len(slots))
		}
		if t.hashRef != arena.NullRef {
			h := arena.AsSmall[tableHash](a, t.hashRef)
			if h.count > 0 {
				nodes := h.nodesSlice(a)
				for i := range nodes {
					if checkCancel && (i&4095) == 4095 {
						if err := s.gcCancelCheck(); err != nil {
							c.SetCancelErr(err)
							return work + int64(i)
						}
					}
					nd := &nodes[i]
					if nd.state == nodeLive && !nd.val.IsNil() {
						s.markValue(c, nd.key)
						if !s.isWeakCollectable(nd.val) {
							s.markValue(c, nd.val)
						} else if c.IsWhite(nd.val.Ref()) {
							hasClears = true
						}
					}
				}
				work += int64(len(nodes))
			}
		}
		c.MarkWeakValues(t.self, hasClears)
		return work
	}
	// Ephemeron table (__mode = "k"): array & shape slots have non-weak int/string keys -> strong values!
	if t.arrKind == arrGeneric && t.arrLen > 0 {
		arr := t.arrValSlice(a)
		for i, v := range arr {
			if checkCancel && (i&4095) == 4095 {
				if err := s.gcCancelCheck(); err != nil {
					c.SetCancelErr(err)
					return work + int64(i)
				}
			}
			s.markValue(c, v)
		}
		work += int64(len(arr))
	}
	if slots := t.slotsSlice(a); len(slots) > 0 {
		for _, v := range slots {
			s.markValue(c, v)
		}
		work += int64(len(slots))
	}
	s.gcTraverseEphemeron(c, t.self, 0)
	if t.hashRef != arena.NullRef {
		h := arena.AsSmall[tableHash](a, t.hashRef)
		if h.count > 0 {
			work += int64(h.mask) + 1
		}
	}
	return work
}

func (s *State) gcTraverseEphemeron(c *arena.Collector, ref arena.ObjRef, dir int) bool {
	a := s.arena
	t := arena.AsSmall[Table](a, ref)
	hasWW := false
	hasClears := false
	marked := false
	if t.hashRef != arena.NullRef {
		h := arena.AsSmall[tableHash](a, t.hashRef)
		if h.count > 0 {
			nodes := h.nodesSlice(a)
			n := len(nodes)
			for step := range n {
				i := step
				if dir&1 != 0 {
					i = n - 1 - step
				}
				nd := &nodes[i]
				if nd.state != nodeLive || nd.val.IsNil() {
					continue
				}
				if s.isClearedWeak(c, nd.key) {
					hasClears = true
					// Match lgc.c:553-557: do not eagerly mark non-weak values (e.g. strings)
					// under an unmarked key so they are collected in the same cycle if the key dies.
					if !hasWW && nd.val.IsGCObject() && c.IsWhite(nd.val.Ref()) {
						hasWW = true
					}
				} else {
					if nd.val.IsGCObject() && c.IsWhite(nd.val.Ref()) {
						c.MarkObject(nd.val.Ref())
						marked = true
						// Follow intra-table ephemeron chains directly in O(1) per hop so
						// hashed key layouts converge in O(N) instead of O(N^2) passes.
						for cur := nd.val; s.isWeakCollectable(cur); {
							slot, ok := t.hashFindSlot(s, cur)
							if !ok {
								break
							}
							nextVal := nodes[slot].val
							if !nextVal.IsGCObject() || !c.IsWhite(nextVal.Ref()) {
								break
							}
							c.MarkObject(nextVal.Ref())
							cur = nextVal
						}
					}
				}
			}
		}
	}
	c.MarkEphemeron(ref, hasWW, hasClears)
	return marked
}

func (s *State) gcClearByValues(c *arena.Collector, ref arena.ObjRef) {
	a := s.arena
	t := arena.AsSmall[Table](a, ref)
	cleared := false
	if t.arrKind == arrGeneric && t.arrLen > 0 {
		arr := t.arrValSlice(a)
		for i := range arr {
			if !arr[i].IsNil() && s.isClearedWeak(c, arr[i]) {
				arr[i] = NilValue()
				cleared = true
			}
		}
	}
	if slots := t.slotsSlice(a); len(slots) > 0 {
		for i := range slots {
			if !slots[i].IsNil() && s.isClearedWeak(c, slots[i]) {
				slots[i] = NilValue()
				cleared = true
			}
		}
	}
	if t.hashRef != arena.NullRef {
		h := arena.AsSmall[tableHash](a, t.hashRef)
		nodes := h.nodesSlice(a)
		for i := range nodes {
			nd := &nodes[i]
			if nd.state != nodeLive || nd.val.IsNil() {
				continue
			}
			if s.isWeakCollectable(nd.val) {
				if c.IsWhite(nd.val.Ref()) {
					h.markDead(a, i)
					if nd.key.IsGCObject() {
						t.hdr.Flags |= tblFlagHasDeadKeys
						s.hasDeadHashKeys = true
					}
					cleared = true
				}
			} else if nd.val.IsGCObject() {
				// Mark non-weak value (string/0-upval native) only if its key is not a dead
				// weak-collectable; resurrected weak keys in all-weak tables are marked in gcClearByKeys.
				if !(s.isWeakCollectable(nd.key) && c.IsWhite(nd.key.Ref())) {
					c.MarkObject(nd.val.Ref())
				}
			}
		}
	}
	if cleared {
		s.protoEpoch++
	}
}

func (s *State) gcClearByKeys(c *arena.Collector, ref arena.ObjRef) {
	a := s.arena
	t := arena.AsSmall[Table](a, ref)
	if t.hashRef == arena.NullRef {
		return
	}
	h := arena.AsSmall[tableHash](a, t.hashRef)
	nodes := h.nodesSlice(a)
	cleared := false
	for i := range nodes {
		nd := &nodes[i]
		if nd.state != nodeLive || nd.val.IsNil() {
			continue
		}
		if s.isWeakCollectable(nd.key) && c.IsWhite(nd.key.Ref()) {
			nd.key = deadKeyValue()
			nd.val = NilValue()
			nd.state = nodeDead
			h.live--
			h.dictGen++
			cleared = true
		} else if !(s.isWeakCollectable(nd.val) && c.IsWhite(nd.val.Ref())) {
			// Entry survives both key and value checks: ensure non-weak string/native ends are marked.
			if !s.isWeakCollectable(nd.key) && nd.key.IsGCObject() {
				c.MarkObject(nd.key.Ref())
			}
			if !s.isWeakCollectable(nd.val) && nd.val.IsGCObject() {
				c.MarkObject(nd.val.Ref())
			}
		}
	}
	if cleared {
		s.protoEpoch++
	}
}

func (s *State) gcTraverseThread(c *arena.Collector, th *Thread) int64 {
	a := s.arena
	// Threads always stay on grayAgain so stack writes need zero write barriers (lgc.c:traversethread).
	c.MarkGrayAgain(th.self)

	if th.callerRef != arena.NullRef {
		c.MarkObject(th.callerRef)
	}
	frames := th.framesSlice(a)
	maxFrameEnd := th.top
	for i := range th.nframe {
		cf := &frames[i]
		if cf.clRef != arena.NullRef {
			c.MarkObject(cf.clRef)
			cl := arena.AsSmall[Closure](a, cf.clRef)
			if end := cf.base + int(s.boundProtoOf(cl).maxStack); end > maxFrameEnd {
				maxFrameEnd = end
			}
		}
		s.markValue(c, cf.errFunc)
		s.markValue(c, cf.closeErr)
		s.markValue(c, cf.nativeFn)
		if cf.varargTabRef != arena.NullRef {
			c.MarkObject(cf.varargTabRef)
		}
	}
	s.markValue(c, th.errObj)
	s.markValue(c, th.hook)
	for _, yv := range th.yieldValsSlice(a) {
		s.markValue(c, yv)
	}
	for _, ce := range th.syncCloseSlice(a) {
		s.markValue(c, ce)
	}
	if th.nativeTBCLen > 0 {
		for _, e := range th.nativeTBCSlice(a) {
			s.markValue(c, e.val)
		}
	}

	stack := th.stackSlice(a)
	lim := th.top
	inAtomic := c.State() == arena.GCSAtomic
	if !inAtomic || s.preserveFramesInGC || th.hookYielded || th.inHook {
		if maxFrameEnd > lim {
			lim = maxFrameEnd
		}
	}
	if lim > len(stack) {
		lim = len(stack)
	}
	for i := range lim {
		s.markValue(c, stack[i])
	}
	maxOpenUpvalIdx := -1
	for _, uvRef := range th.openUpvalsSlice(a) {
		uv := arena.AsSmall[Upvalue](a, uvRef)
		idx := int(uv.stackIdx)
		if idx < len(stack) {
			s.markValue(c, stack[idx])
		}
		if idx > maxOpenUpvalIdx {
			maxOpenUpvalIdx = idx
		}
	}
	maxTBCIdx := -1
	for _, rawIdx := range th.tbcSlice(a) {
		idx := int(rawIdx)
		if idx >= 0 && idx < len(stack) {
			s.markValue(c, stack[idx])
			if idx > maxTBCIdx {
				maxTBCIdx = idx
			}
		}
	}
	clearLim := lim
	if maxOpenUpvalIdx+1 > clearLim {
		clearLim = maxOpenUpvalIdx + 1
	}
	if maxTBCIdx+1 > clearLim {
		clearLim = maxTBCIdx + 1
	}
	if clearLim > len(stack) {
		clearLim = len(stack)
	}

	if inAtomic {
		if th.nframe < len(frames) {
			clear(frames[th.nframe:])
		}
		if clearLim < len(stack) {
			fillNil(stack[clearLim:])
		}
		// Always reclaim dead-coroutine stacks/frames (even during emergency GC),
		// and shrink oversized live-thread stacks/frames on non-emergency cycles
		// (matching lgc.c:traversethread, ldo.c:luaD_shrinkstack, lstate.c:luaE_shrinkCI).
		if th.self != s.curRef && th.self != s.mainThreadRef &&
			(th.status == ThreadDead || th.status == ThreadOK) && th.nframe == 0 && th.top == 0 &&
			th.openUpvalsLen == 0 && th.tbcLen == 0 && th.nativeTBCLen == 0 {
			if th.stackLen > 8 && th.stackRef != arena.NullRef {
				if sref, err := a.Alloc(16); err == nil {
					arena.SliceFast[Value](a, sref, 0, 1)[0] = NilValue()
					a.Free(th.stackRef)
					th.stackRef = sref
					th.stackLen = 1
					th.highStack = 1
					th.stackGen++
				} else {
					a.Free(th.stackRef)
					th.stackRef = arena.NullRef
					th.stackLen = 0
					th.highStack = 0
					th.stackGen++
				}
			}
			if th.framesRef != arena.NullRef {
				a.Free(th.framesRef)
				th.framesRef = arena.NullRef
				th.framesCap = 0
				th.highFrames = 0
			}
			if th.openUpvalsRef != arena.NullRef {
				a.Free(th.openUpvalsRef)
				th.openUpvalsRef = arena.NullRef
				th.openUpvalsCap = 0
			}
			if th.tbcRef != arena.NullRef {
				a.Free(th.tbcRef)
				th.tbcRef = arena.NullRef
				th.tbcCap = 0
			}
			if th.nativeTBCRef != arena.NullRef {
				a.Free(th.nativeTBCRef)
				th.nativeTBCRef = arena.NullRef
				th.nativeTBCCap = 0
			}
			if th.yieldValsRef != arena.NullRef && th.yieldValsLen == 0 {
				a.Free(th.yieldValsRef)
				th.yieldValsRef = arena.NullRef
				th.yieldValsCap = 0
			}
			if th.syncCloseRef != arena.NullRef && th.syncCloseLen == 0 {
				a.Free(th.syncCloseRef)
				th.syncCloseRef = arena.NullRef
				th.syncCloseCap = 0
			}
		} else if !c.IsEmergency() && !th.inErrHandler {
				if th.yieldValsRef != arena.NullRef && th.yieldValsLen == 0 && th.yieldValsCap > 16 {
					a.Free(th.yieldValsRef)
					th.yieldValsRef = arena.NullRef
					th.yieldValsCap = 0
				}
				if th.openUpvalsRef != arena.NullRef && th.openUpvalsLen == 0 && th.openUpvalsCap > 16 {
					a.Free(th.openUpvalsRef)
					th.openUpvalsRef = arena.NullRef
					th.openUpvalsCap = 0
				} else if th.openUpvalsRef != arena.NullRef && th.openUpvalsCap > 64 && th.openUpvalsLen*4 < th.openUpvalsCap {
					newCap := max(int(th.openUpvalsLen)*2, 16)
					if nref, err := a.Alloc(newCap * int(unsafe.Sizeof(arena.ObjRef(0)))); err == nil {
						copy(arena.SliceFast[arena.ObjRef](a, nref, 0, newCap), th.openUpvalsSlice(a))
						a.Free(th.openUpvalsRef)
						th.openUpvalsRef = nref
						th.openUpvalsCap = int32(newCap)
					}
				}
				if th.tbcRef != arena.NullRef && th.tbcLen == 0 && th.tbcCap > 16 {
					a.Free(th.tbcRef)
					th.tbcRef = arena.NullRef
					th.tbcCap = 0
				} else if th.tbcRef != arena.NullRef && th.tbcCap > 64 && th.tbcLen*4 < th.tbcCap {
					newCap := max(int(th.tbcLen)*2, 16)
					if nref, err := a.Alloc(newCap * int(unsafe.Sizeof(int32(0)))); err == nil {
						copy(arena.SliceFast[int32](a, nref, 0, newCap), th.tbcSlice(a))
						a.Free(th.tbcRef)
						th.tbcRef = nref
						th.tbcCap = int32(newCap)
					}
				}
				if th.syncCloseRef != arena.NullRef && th.syncCloseLen == 0 && th.syncCloseCap > 16 {
					a.Free(th.syncCloseRef)
					th.syncCloseRef = arena.NullRef
					th.syncCloseCap = 0
				}
				keepEnd := max(lim, maxFrameEnd, th.top)
				if th.self == s.curRef && s.gcSavedTop > keepEnd {
					keepEnd = s.gcSavedTop
				}
				if maxOpenUpvalIdx+1 > keepEnd {
					keepEnd = maxOpenUpvalIdx + 1
				}
				if tbc := th.tbcSlice(a); len(tbc) > 0 && int(tbc[len(tbc)-1])+1 > keepEnd {
					keepEnd = int(tbc[len(tbc)-1]) + 1
				}
				needed := max(keepEnd+stackSlack, 128)
				if th.stackLen > needed*3 && th.stackLen > 512 {
					newLen := max(keepEnd*2+stackSlack, 128)
					if newLen < needed {
						newLen = needed
					}
					if newLen < th.stackLen {
						if sref, err := a.Alloc(newLen * int(unsafe.Sizeof(Value{}))); err == nil {
							shrunk := arena.SliceFast[Value](a, sref, 0, newLen)
							copyLen := min(keepEnd, len(stack))
							copy(shrunk, stack[:copyLen])
							fillNil(shrunk[copyLen:])
							oldRef, oldLen := th.stackRef, th.stackLen
							th.stackRef = sref
							th.stackLen = newLen
							if th.highStack > newLen {
								th.highStack = newLen
							}
							th.stackGen++
							if th.nativeArgsDepth == 0 {
								a.Free(oldRef)
							} else {
								s.deferredStackFrees = append(s.deferredStackFrees, deferredStackFree{owner: th.self, ref: oldRef, len: oldLen})
							}
						}
					}
				}
				minFrames := max(defaultFrameCap, 16)
				inuseFrames := max(th.nframe, 1)
				if th.framesRef != arena.NullRef && th.framesCap > max(inuseFrames*3, minFrames*2) {
					newCap := max(inuseFrames*2, minFrames)
					if newCap < th.framesCap {
						if fref, err := a.AllocZeroed(newCap * int(unsafe.Sizeof(callFrame{}))); err == nil {
							shrunk := arena.SliceFast[callFrame](a, fref, 0, newCap)
							copy(shrunk, frames[:th.nframe])
							oldFRef := th.framesRef
							th.framesRef = fref
							th.framesCap = newCap
							if th.highFrames > newCap {
								th.highFrames = newCap
							}
							a.Free(oldFRef)
						}
					}
				}
			}
		}
	return int64(1 + th.nframe + lim)
}

// gcRemarkUpvals runs during atomic() right after grayAgain propagation (lgc.c:remarkupvals):
// marks the captured stack values of any open upvalue reachable from a live closure,
// even if the upvalue's owning coroutine thread itself is unreachable.
func (s *State) gcRemarkUpvals(c *arena.Collector) {
	a := s.arena
	for _, thRef := range s.twups {
		th := arena.AsSmall[Thread](a, thRef)
		stack := th.stackSlice(a)
		for _, uvRef := range th.openUpvalsSlice(a) {
			if !c.IsWhite(uvRef) {
				uv := arena.AsSmall[Upvalue](a, uvRef)
				if uv.ownerRef == thRef && int(uv.stackIdx) < len(stack) {
					s.markValue(c, stack[uv.stackIdx])
				}
			}
		}
	}
}

// gcPreSweep runs at the end of atomic() after resurrection and weak clearing and right
// before flipping currentWhite and sweeping. Every surviving object is non-White and every
// soon-to-be-freed object is White.
func (s *State) gcPreSweep(c *arena.Collector) {
	a := s.arena

	// 1. Close surviving open upvalues on dead threads; prune dead open upvalues on live threads.
	keptTwups := 0
	for _, thRef := range s.twups {
		th := arena.AsSmall[Thread](a, thRef)
		if c.IsWhite(thRef) {
			stack := th.stackSlice(a)
			for _, uvRef := range th.openUpvalsSlice(a) {
				if !c.IsWhite(uvRef) {
					uv := arena.AsSmall[Upvalue](a, uvRef)
					if uv.ownerRef == thRef {
						val := NilValue()
						if int(uv.stackIdx) < len(stack) {
							val = stack[uv.stackIdx]
						}
						closeUpvalObj(s, uv, val)
					}
				}
			}
			th.openUpvalsLen = 0
			th.hdr.Flags &^= thFlagInTwups
			continue
		}
		// Live thread: unlink dead open upvalues before sweep frees them.
		ups := th.openUpvalsSlice(a)
		k := 0
		for _, uvRef := range ups {
			if !c.IsWhite(uvRef) {
				ups[k] = uvRef
				k++
			}
		}
		th.openUpvalsLen = int32(k)
		if k == 0 {
			th.hdr.Flags &^= thFlagInTwups
			continue
		}
		s.twups[keptTwups] = thRef
		keptTwups++
	}
	s.twups = s.twups[:keptTwups]

	// 2. Prune dead weak shape transitions and metatable shape caches.
	s.shapes.pruneDead(a, c)

	// 3. Sweep inline caches on all surviving ArenaProtos so no IC entry outlives a White shape/table/val.
	s.gcSweepInlineCaches(c)

	// 3b. Invalidate Tier-2 JIT code whose embedded Shape ObjRef or inlined callee proto is white.
	if s.jit != nil {
		s.jit.invalidateTier2Deps(s, c)
	}

	// 4. Sweep dead collectable tombstoned hash keys (replacing dead keys with deadKeyValue)
	// and compact dead tables out of s.hashedTables.
	anyDead := false
	keptHashed := 0
	for _, tRef := range s.hashedTables {
		if c.IsWhite(tRef) {
			continue
		}
		t := arena.AsSmall[Table](a, tRef)
		if t.hashRef == arena.NullRef {
			t.hdr.Flags &^= tblFlagTrackedHash | tblFlagHasDeadKeys
			continue
		}
		if s.hasDeadHashKeys && t.hdr.Flags&tblFlagHasDeadKeys != 0 {
			tableHasDead := false
			nodes := arena.AsSmall[tableHash](a, t.hashRef).nodesSlice(a)
			for i := range nodes {
				nd := &nodes[i]
				if nd.state == nodeDead && nd.key.IsGCObject() {
					if c.IsWhite(nd.key.Ref()) {
						nd.key = deadKeyValue()
					} else {
						tableHasDead = true
					}
				}
			}
			if !tableHasDead {
				t.hdr.Flags &^= tblFlagHasDeadKeys
			} else {
				anyDead = true
			}
		}
		s.hashedTables[keptHashed] = tRef
		keptHashed++
	}
	s.hashedTables = s.hashedTables[:keptHashed]
	s.hasDeadHashKeys = anyDead
}

func (s *State) icValAlive(c *arena.Collector, v Value) bool {
	if v.IsGCObject() {
		return !c.IsWhite(v.Ref())
	}
	return true
}

func (s *State) icPrimaryAlive(c *arena.Collector, ic *ICEntry) bool {
	switch ic.kind {
	case icEmpty:
		return false
	case icEnvSlot:
		if ic.holderRef == arena.NullRef || c.IsWhite(ic.holderRef) {
			return false
		}
		h := arena.AsSmall[Table](s.arena, ic.holderRef)
		if h.hashRef == arena.NullRef || arena.AsSmall[tableHash](s.arena, h.hashRef).dictGen != ic.epoch {
			return false
		}
		return true
	case icProtoVal:
		if !ic.noMeta && ic.epoch != s.protoEpoch {
			return false
		}
		return ic.shapeRef != arena.NullRef && !c.IsWhite(ic.shapeRef) && s.icValAlive(c, ic.val)
	case icAddSlot:
		if !ic.noMeta && ic.epoch != s.protoEpoch {
			return false
		}
		return ic.shapeRef != arena.NullRef && !c.IsWhite(ic.shapeRef) &&
			ic.targetShapeRef != arena.NullRef && !c.IsWhite(ic.targetShapeRef)
	case icOwnSlot:
		if !ic.noMeta && ic.epoch != s.protoEpoch {
			return false
		}
		return ic.shapeRef != arena.NullRef && !c.IsWhite(ic.shapeRef)
	default:
		return false
	}
}

func (s *State) icPolyAlive(c *arena.Collector, pe *polyEntry) bool {
	switch pe.kind {
	case icEmpty:
		return false
	case icProtoVal:
		if !pe.noMeta && pe.epoch != s.protoEpoch {
			return false
		}
		return pe.shapeRef != arena.NullRef && !c.IsWhite(pe.shapeRef) && s.icValAlive(c, pe.val)
	case icAddSlot:
		if !pe.noMeta && pe.epoch != s.protoEpoch {
			return false
		}
		return pe.shapeRef != arena.NullRef && !c.IsWhite(pe.shapeRef) &&
			pe.targetShapeRef != arena.NullRef && !c.IsWhite(pe.targetShapeRef)
	case icOwnSlot:
		if !pe.noMeta && pe.epoch != s.protoEpoch {
			return false
		}
		return pe.shapeRef != arena.NullRef && !c.IsWhite(pe.shapeRef)
	default:
		return false
	}
}

func (s *State) gcSweepInlineCaches(c *arena.Collector) {
	a := s.arena
	for idx := 1; idx < len(s.protos); idx++ {
		bp := s.protos[idx]
		if bp == nil || c.IsWhite(bp.arenaRef) {
			continue
		}
		ics := bp.ic
		for i := range ics {
			ic := &ics[i]
			if ic.kind == icEmpty && ic.polyRef == arena.NullRef {
				continue
			}
			if ic.polyRef != arena.NullRef {
				poly := arena.SliceFast[polyEntry](a, ic.polyRef, 0, 4)
				kept := 0
				for j := range int(ic.polyCount) {
					pe := &poly[j]
					if s.icPolyAlive(c, pe) {
						if kept != j {
							poly[kept] = *pe
						}
						kept++
					}
				}
				for j := kept; j < int(ic.polyCount); j++ {
					poly[j] = polyEntry{}
				}
				ic.polyCount = uint8(kept)
				if kept == 0 {
					a.Free(ic.polyRef)
					ic.polyRef = arena.NullRef
				}
			}
			if !s.icPrimaryAlive(c, ic) {
				if ic.polyRef != arena.NullRef && ic.polyCount > 0 {
					poly := arena.SliceFast[polyEntry](a, ic.polyRef, 0, 4)
					pe := poly[0]
					for j := 1; j < int(ic.polyCount); j++ {
						poly[j-1] = poly[j]
					}
					poly[ic.polyCount-1] = polyEntry{}
					ic.polyCount--
					if ic.polyCount == 0 {
						a.Free(ic.polyRef)
						ic.polyRef = arena.NullRef
					}
					ic.shapeRef = pe.shapeRef
					ic.targetShapeRef = pe.targetShapeRef
					ic.holderRef = arena.NullRef
					ic.val = pe.val
					ic.epoch = pe.epoch
					ic.slot = pe.slot
					ic.kind = pe.kind
					ic.noMeta = pe.noMeta
					ic.protoAbsent = pe.protoAbsent
				} else {
					*ic = ICEntry{}
				}
			}
		}
	}
}

func (s *State) gcFreeObject(a *arena.Arena, ref arena.ObjRef) {
	switch a.Header(ref).Kind {
	case gcKindShortStr:
		ls := arena.AsSmall[LuaString](a, ref)
		s.intern.unlinkBucket(ref, ls.Hash)
		a.Free(ref)
	case gcKindLongStr:
		ls := arena.AsFast[LuaString](a, ref)
		if ls.hdr.Flags&strFlagExternal != 0 {
			s.freeExternalString(ls)
		}
		a.Free(ref)
	case gcKindTable:
		t := arena.AsSmall[Table](a, ref)
		t.consumeArrHint(s)
		if t.arrRef != arena.NullRef {
			a.Free(t.arrRef)
		}
		if t.slotsRef != arena.NullRef {
			a.Free(t.slotsRef)
		}
		if t.hashRef != arena.NullRef {
			h := arena.AsSmall[tableHash](a, t.hashRef)
			if h.nodesRef != arena.NullRef {
				a.Free(h.nodesRef)
			}
			a.Free(t.hashRef)
		}
		a.Free(ref)
	case gcKindShape:
		sh := arena.AsSmall[Shape](a, ref)
		if sh.transRef != arena.NullRef {
			a.Free(sh.transRef)
		}
		if sh.indexRef != arena.NullRef {
			a.Free(sh.indexRef)
		}
		a.Free(ref)
	case gcKindClosure:
		cl := arena.AsSmall[Closure](a, ref)
		if cl.upvalsRef != arena.NullRef {
			a.Free(cl.upvalsRef)
		}
		a.Free(ref)
	case gcKindUpvalue:
		a.Free(ref)
	case gcKindNative:
		an := arena.AsSmall[ArenaNative](a, ref)
		if an.upvalsRef != arena.NullRef {
			a.Free(an.upvalsRef)
		}
		if an.upvalIDsRef != arena.NullRef {
			a.Free(an.upvalIDsRef)
		}
		if an.goRef != arena.NullGoHandle && s.goRefs != nil {
			s.goRefs.Free(an.goRef)
		}
		a.Free(ref)
	case gcKindUserdata:
		u := arena.AsSmall[Userdata](a, ref)
		if ref == s.stdinRef {
			s.stdinRef = arena.NullRef
		} else if ref == s.stdoutRef {
			s.stdoutRef = arena.NullRef
		} else if ref == s.stderrRef {
			s.stderrRef = arena.NullRef
		}
		if u.uvalsRef != arena.NullRef {
			a.Free(u.uvalsRef)
		}
		if u.gcRefsRef != arena.NullRef {
			a.Free(u.gcRefsRef)
		}
		if u.bytesRef != arena.NullRef {
			a.Free(u.bytesRef)
		}
		if u.dataRef != arena.NullGoHandle && s.goRefs != nil {
			if u.hdr.Flags&udFlagFile != 0 {
				if lf, ok := s.goRefs.GetAs[*luaFile](u.dataRef); ok && lf != nil && !lf.closed {
					if !lf.isStd {
						if freed := lf.memBytes(); freed > 0 {
							s.subExtraMem(freed)
						}
					} else {
						if lf.w != nil {
							s.subExtraMem(int64(lf.w.Size()))
						}
						if lf.r != nil {
							s.subExtraMem(int64(lf.r.Size()))
						}
					}
				}
			}
			s.goRefs.Free(u.dataRef)
		}
		a.Free(ref)
	case gcKindThread:
		th := arena.AsSmall[Thread](a, ref)
		if th.uncaughtErrRef != arena.NullGoHandle && s.goRefs != nil {
			s.goRefs.Free(th.uncaughtErrRef)
			th.uncaughtErrRef = arena.NullGoHandle
		}
		if th.hostHookRef != arena.NullGoHandle && s.goRefs != nil {
			s.goRefs.Free(th.hostHookRef)
			th.hostHookRef = arena.NullGoHandle
		}
		if th.stackRef != arena.NullRef {
			a.Free(th.stackRef)
		}
		if th.framesRef != arena.NullRef {
			if s.goRefs != nil && th.nframe > 0 {
				frames := th.framesSlice(a)
				lim := min(th.nframe, len(frames))
				for i := range lim {
					if cref := frames[i].contRef; cref != arena.NullGoHandle {
						s.goRefs.Free(cref)
					}
				}
			}
			a.Free(th.framesRef)
		}
		if th.openUpvalsRef != arena.NullRef {
			a.Free(th.openUpvalsRef)
		}
		if th.tbcRef != arena.NullRef {
			a.Free(th.tbcRef)
		}
		if th.nativeTBCRef != arena.NullRef {
			a.Free(th.nativeTBCRef)
		}
		if th.yieldValsRef != arena.NullRef {
			a.Free(th.yieldValsRef)
		}
		if th.syncCloseRef != arena.NullRef {
			a.Free(th.syncCloseRef)
		}
		if len(s.deferredStackFrees) > 0 {
			keep := s.deferredStackFrees[:0]
			for _, df := range s.deferredStackFrees {
				if df.owner == ref {
					a.Free(df.ref)
				} else {
					keep = append(keep, df)
				}
			}
			s.deferredStackFrees = keep
		}
		a.Free(ref)
	case gcKindProto:
		ap := arena.AsSmall[ArenaProto](a, ref)
		if ap.icRef != arena.NullRef {
			ics := arena.SliceFast[ICEntry](a, ap.icRef, 0, int(ap.nIC))
			for i := range ics {
				if ics[i].polyRef != arena.NullRef {
					a.Free(ics[i].polyRef)
				}
			}
			a.Free(ap.icRef)
		}
		if ap.constsRef != arena.NullRef {
			a.Free(ap.constsRef)
		}
		if ap.subRef != arena.NullRef {
			a.Free(ap.subRef)
		}
		if int(ap.protoIdx) > 0 && int(ap.protoIdx) < len(s.protos) {
			if bp := s.protos[ap.protoIdx]; bp != nil {
				s.subExtraMem(bp.goBytes)
				if bp.srcCharge != nil {
					bp.srcCharge.refs--
					if bp.srcCharge.refs == 0 {
						s.subExtraMem(bp.srcCharge.bytes)
					}
					bp.srcCharge = nil
				}
				s.protos[ap.protoIdx] = nil
				if s.jit != nil {
					s.jit.invalidateProto(ap.protoIdx)
					s.jit.invalidateCallersOf(ap.protoIdx)
				}
				s.freeProtoIDs = append(s.freeProtoIDs, ap.protoIdx)
			}
		}
		a.Free(ref)
	default:
		a.Free(ref)
	}
}

func (s *State) gcCheckSizes(_ *arena.Collector) {
	s.intern.checkSizes()
	s.compactOpenFiles()
	s.compactSideTables()
	s.shapes.shrinkMaps()
	if s.goRefs != nil {
		s.goRefs.Trim()
	}
	if s.collector != nil {
		s.collector.TrimWorklists()
	}
}

func (s *State) gcCanRunFinalizer() bool {
	if s.collector != nil && s.collector.IsClosing() {
		return true
	}
	// Match ldo.c:228-240 (luaD_checkminstack): require at least 2 C-stack slots,
	// 2 available CallInfos, and BASIC_STACK_SIZE (40) free Lua stack slots,
	// pre-growing without emergency GC or error raising before popping tobefnz.
	th := s.cur()
	if th == nil {
		return s.nesting < maxNesting-2
	}
	if s.nesting+int(th.cCallFrames) >= maxNesting-2 {
		return false
	}
	if th.nframe+2 > th.framesCap {
		if th.growFrames(s, th.nframe+2, maxFrames, false) != nil {
			return false
		}
	}
	const basicStackSize = 40 // 2 * LUA_MINSTACK (lstate.h:42)
	if th.stackLen > maxStackSlots+stackSlack {
		return false
	}
	base := th.top
	if th.nframe > 0 {
		prev := &th.framesSlice(s.arena)[th.nframe-1]
		if prev.kind == frameLua && prev.clRef != arena.NullRef {
			prevCL := arena.AsSmall[Closure](s.arena, prev.clRef)
			if prevEnd := prev.base + int(s.boundProtoOf(prevCL).maxStack); prevEnd > base {
				base = prevEnd
			}
		}
	}
	needStack := base + basicStackSize
	if needStack+stackSlack > th.stackLen {
		if th.growStack(s, needStack, maxStackSlots, false) != nil {
			return false
		}
	}
	return true
}

func (s *State) gcRunFinalizer(_ *arena.Collector, ref arena.ObjRef) {
	var (
		obj Value
		mt  *Table
	)
	switch s.arena.Header(ref).Kind {
	case gcKindTable:
		t := arena.AsSmall[Table](s.arena, ref)
		obj = TableValue(t)
		mt = t.Metatable(s)
	case gcKindUserdata:
		u := arena.AsSmall[Userdata](s.arena, ref)
		obj = UserdataValue(u)
		mt = s.UserdataMeta(u)
	default:
		return
	}
	if mt == nil {
		return
	}
	tm := mt.RawGetStr(s, s.intern.tm(TMGC))
	if tm.IsNil() {
		return
	}
	if !tm.IsClosure() && !tm.IsNative() && s.getTMByObj(tm, TMCall).IsNil() {
		s.emitWarning(fmt.Sprintf("error in __gc (attempt to call a %s value (metamethod '__gc'))", s.objTypeName(tm)))
		return
	}
	th := s.cur()
	if th == nil {
		return
	}
	savedSuppress := th.suppressHook
	th.suppressHook = true
	th.nny++
	th.nextFrameFinalizer = true
	_, err := s.callOnThread(th, tm, []Value{obj})
	th.nextFrameFinalizer = false
	th.nny--
	th.suppressHook = savedSuppress
	if err != nil {
		if errors.Is(err, errCoroCloseSelf) || isUncatchableErr(err) {
			s.abortErr = err
			return
		}
		var le *LuaError
		if errors.As(err, &le) {
			if le.Val.IsString() {
				if werr := s.emitWarningParts("error in __gc (", s.strOf(le.Val), ")"); werr != nil {
					s.abortErr = werr
					return
				}
			} else {
				s.emitWarning("error in __gc (error object is not a string)")
			}
		} else {
			if werr := s.emitWarningParts("error in __gc (", err.Error(), ")"); werr != nil {
				s.abortErr = werr
				return
			}
		}
	}
}

func (s *State) subExtraMem(delta int64) {
	if delta <= 0 {
		return
	}
	if s.extraMemBytes > delta {
		s.extraMemBytes -= delta
	} else {
		s.extraMemBytes = 0
	}
}

// gcNeedsCheck reports whether an automatic GC step is due at the next safepoint.
func (s *State) gcNeedsCheck() bool {
	return s.collector != nil && s.collector.NeedsStep()
}

// gcCheckStep runs one automatic incremental or generational GC step if pacing debt is due.
// liveTop matches PUC-Rio lvm.c checkGC(L, c): only stack[0..liveTop) is live in s.cur.
func (s *State) gcCheckStep(liveTop int) {
	if s.collector == nil || !s.collector.NeedsStep() {
		return
	}
	th := s.cur()
	if th != nil && liveTop > 0 {
		savedTop := th.top
		prevSavedTop := s.gcSavedTop
		if savedTop > s.gcSavedTop {
			s.gcSavedTop = savedTop
		}
		th.top = liveTop
		s.collector.Step()
		s.gcSavedTop = prevSavedTop
		if savedTop > th.top {
			th.top = savedTop
		}
	} else {
		s.collector.Step()
	}
	if err := s.collector.CancelErr(); err != nil && s.abortErr == nil {
		s.abortErr = err
	}
}

// registerFinalizable marks ref (Table or Userdata) for __gc finalization in strict LIFO order
// when setmetatable attaches a metatable containing "__gc" (matching lgc.c:luaC_checkfinalizer).
func (s *State) registerFinalizable(ref arena.ObjRef, mt *Table) {
	if ref == arena.NullRef || mt == nil || s.collector == nil || s.collector.IsClosing() {
		return
	}
	if mt.RawGetStr(s, s.intern.tm(TMGC)).IsNil() {
		return
	}
	s.collector.RegisterFinalizer(ref)
}

func (s *State) registerWeakCandidate(t, mt *Table) {
	if mt == nil {
		return
	}
	if !mt.RawGetStr(s, s.intern.tm(TMMode)).IsNil() {
		t.hdr.Flags |= tblFlagGCWeakCand
	}
}

// Pin anchors v as a live GC root in a flat noscan generational slot table and returns (slot, gen).
func (s *State) Pin(v Value) (slot, gen uint32) {
	if v.IsNone() {
		v = NilValue()
	}
	ext := s.ensureExt()
	if len(ext.pinned) == 0 {
		ext.pinned = make([]pinnedSlot, 1, 8) // slot 0 unused sentinel
	}
	if ext.pinnedFree != 0 {
		idx := ext.pinnedFree
		ps := &ext.pinned[idx]
		ext.pinnedFree = ps.nextFree
		ps.nextFree = 0
		ps.val = v
		ps.live = true
		ext.pinnedLive++
		return idx, ps.gen
	}
	idx := uint32(len(ext.pinned))
	ext.pinned = append(ext.pinned, pinnedSlot{val: v, gen: 1, live: true})
	ext.pinnedLive++
	return idx, 1
}

// Unpin releases a slot pinned via Pin. Idempotent and safe against stale generations.
func (s *State) Unpin(slot, gen uint32) {
	if s.ext == nil || slot == 0 || int(slot) >= len(s.ext.pinned) {
		return
	}
	ps := &s.ext.pinned[slot]
	if !ps.live || ps.gen != gen {
		return
	}
	ps.val = NilValue()
	ps.live = false
	ps.gen++
	if ps.gen == 0 {
		ps.gen = 1
	}
	ps.nextFree = s.ext.pinnedFree
	s.ext.pinnedFree = slot
	s.ext.pinnedLive--
}

func (s *State) pinnedCount() int {
	if s.ext == nil {
		return 0
	}
	return s.ext.pinnedLive
}

// Ref pins a Lua Value so Lua's Arena GC keeps it reachable from the Go host (like luaL_ref).
func (s *State) Ref(v Value) int {
	slot, gen := s.Pin(v)
	return int(slot) | int(gen&0x7F)<<24
}

// Unref releases a host-pinned reference created by Ref.
func (s *State) Unref(id int) {
	if id <= 0 || s.ext == nil {
		return
	}
	slot := uint32(id) & 0x00FFFFFF
	if slot == 0 || int(slot) >= len(s.ext.pinned) {
		return
	}
	ps := &s.ext.pinned[slot]
	if !ps.live || (ps.gen&0x7F) != (uint32(id)>>24)&0x7F {
		return
	}
	s.Unpin(slot, ps.gen)
}

// PinTempMark returns the current depth of the transient GC root stack.
// Pair with UnpinTemp(mark) to release any roots pushed via PinTemp.
func (s *State) PinTempMark() int {
	return s.tempRootsLen
}

// PinTemp pushes a GC-managed Value onto the linear transient root stack so an emergency
// GC triggered by a subsequent allocation still traces and recounts it. Immediate non-GC
// values (nil, bool, int, float, light userdata, frozen strings, static natives) are skipped.
func (s *State) PinTemp(v Value) {
	if !v.IsGCObject() {
		return
	}
	ref := v.Ref()
	if ref == arena.NullRef {
		return
	}
	if s.tempRootsLen < len(s.tempRootsBuf) {
		s.tempRootsBuf[s.tempRootsLen] = ref
	} else {
		s.tempRootsOverflow = append(s.tempRootsOverflow, ref)
	}
	s.tempRootsLen++
}

// UnpinTemp restores the transient GC root stack to mark.
func (s *State) UnpinTemp(mark int) {
	if mark < 0 || mark >= s.tempRootsLen {
		return
	}
	if mark <= len(s.tempRootsBuf) {
		if cap(s.tempRootsOverflow) > 64 {
			s.tempRootsOverflow = nil
		} else {
			s.tempRootsOverflow = s.tempRootsOverflow[:0]
		}
	} else {
		s.tempRootsOverflow = s.tempRootsOverflow[:mark-len(s.tempRootsBuf)]
	}
	s.tempRootsLen = mark
}

// CollectFull executes a complete PUC-Rio Lua 5.5.1 GC cycle (exact lgc.c atomic() 6-step order)
// and drains all newly separated __gc finalizers synchronously on the VM thread.
func (s *State) CollectFull() {
	if s.collector == nil {
		return
	}
	s.collector.Full(false)
	if err := s.collector.CancelErr(); err != nil && s.abortErr == nil {
		s.abortErr = err
	}
	s.compactOpenFiles()
	if s.arena != nil {
		s.arena.TrimIdle()
	}
}

// collectEmergency runs an emergency GC pass under memory-limit pressure without invoking __gc finalizers.
func (s *State) collectEmergency() {
	if s.collector == nil {
		return
	}
	prev := s.preserveFramesInGC
	s.preserveFramesInGC = true
	s.collector.Full(true)
	s.preserveFramesInGC = prev
	s.intern.checkSizesEmergency()
	s.compactSideTables()
	s.shapes.shrinkMaps()
	if s.goRefs != nil {
		s.goRefs.Trim()
	}
	if s.arena != nil {
		s.arena.TrimIdle()
	}
	if err := s.collector.CancelErr(); err != nil && s.abortErr == nil {
		s.abortErr = err
	}
}

// Close closes the State: closes remaining mainThread <close> variables, runs ALL remaining
// __gc finalizers in strict LIFO order regardless of reachability (matching lua_close),
// flushes/closes all open files, clears GoRefs, and releases all Arena pages back to Go.
func (s *State) Close() {
	_ = s.CloseWithError()
}

// CloseWithError closes the State like Close and returns the last error (if any) from
// flushing/closing open file handles or main-thread <close> variables. Idempotent.
func (s *State) CloseWithError() error {
	if s.collector == nil {
		return s.closeOpenFilesWithErr()
	}
	var retErr error
	wasInFin := s.collector.InFinalizer()
	if !s.collector.IsClosing() {
		if mt := s.mainThread(); mt != nil {
			mt.abortNativeConts(s, 0)
			mt.nny++
			res := mt.closeAllSync(s, 0, closeErr{}, -1)
			mt.nny--
			if res.raised {
				retErr = s.materializeLuaError(&LuaError{Val: res.val, Kind: res.kind})
			}
		}
	}
	s.collector.FreeAll()
	if ferr := s.closeOpenFilesWithErr(); ferr != nil && retErr == nil {
		retErr = ferr
	}
	if !wasInFin {
		s.closeJIT()
		s.tempRootsLen = 0
		s.tempRootsOverflow = nil
		s.hashedTables = nil
		s.twups = nil
		s.deferredStackFrees = nil
		s.protos = nil
		s.freeProtoIDs = nil
		s.goRefsVal.Clear()
		s.goRefs = nil
		s.collectorVal.ReleaseWorklists()
		s.collector = nil
		s.intern.Close()
		s.shapes.Close()
		if s.arena != nil {
			s.arena.Close()
			s.arena = nil
		}
		s.ext = nil
		s.extStrBytes = 0
		s.memCtrl = false
	}
	return retErr
}

// GCModeKind selects the Lua 5.5 garbage collector mode (LUA_GCINC / LUA_GCGEN).
type GCModeKind int

const (
	GCModeIncremental  GCModeKind = 0
	GCModeGenerational GCModeKind = 1
)

// GCParamKind selects a Lua 5.5 GC tuning parameter (LUA_GCP*).
type GCParamKind int

const (
	GCParamMinorMul   GCParamKind = arena.ParamMinorMul
	GCParamMajorMinor GCParamKind = arena.ParamMajorMinor
	GCParamMinorMajor GCParamKind = arena.ParamMinorMajor
	GCParamPause      GCParamKind = arena.ParamPause
	GCParamStepMul    GCParamKind = arena.ParamStepMul
	GCParamStepSize   GCParamKind = arena.ParamStepSize
)

// GCCollect performs a full GC cycle (matching lua_gc(L, LUA_GCCOLLECT)).
func (s *State) GCCollect() {
	if s.collector == nil || s.collector.InFinalizer() {
		return
	}
	s.CollectFull()
}

// GCStop stops automatic garbage collection (matching lua_gc(L, LUA_GCSTOP)).
func (s *State) GCStop() {
	if s.collector == nil || s.collector.InFinalizer() {
		return
	}
	s.collector.Stop()
}

// GCRestart restarts automatic garbage collection (matching lua_gc(L, LUA_GCRESTART)).
func (s *State) GCRestart() {
	if s.collector == nil || s.collector.InFinalizer() {
		return
	}
	s.collector.Restart()
}

// GCCount returns Lua's GC-managed memory as (kbytes, remBytes) where total = kbytes*1024 + remBytes
// (matching lua_gc LUA_GCCOUNT + LUA_GCCOUNTB). Returns (-1, -1) when invoked inside a finalizer.
func (s *State) GCCount() (kb int, remBytes int) {
	if s.collector == nil || s.collector.InFinalizer() {
		return -1, -1
	}
	total := s.gcTotalBytes()
	return int(total >> 10), int(total & 0x3FF)
}

// GCStep performs an incremental GC step of bytes work (matching lua_gc(L, LUA_GCSTEP, bytes)).
func (s *State) GCStep(bytes int) bool {
	if s.collector == nil || s.collector.InFinalizer() {
		return false
	}
	var step int64
	if bytes > 0 {
		step = int64(bytes)
	}
	finished := s.collector.StepBytes(step)
	if err := s.collector.CancelErr(); err != nil && s.abortErr == nil {
		s.abortErr = err
	}
	return finished
}

// GCIsRunning reports whether automatic garbage collection is running (matching LUA_GCISRUNNING).
func (s *State) GCIsRunning() bool {
	if s.collector == nil || s.collector.InFinalizer() {
		return false
	}
	return s.collector.IsRunning()
}

// GCMode returns the currently active GC mode.
func (s *State) GCMode() GCModeKind {
	if s.collector == nil || s.collector.Mode() == arena.ModeIncremental {
		return GCModeIncremental
	}
	return GCModeGenerational
}

// SetGCMode switches the GC mode and returns the previous mode (matching LUA_GCINC / LUA_GCGEN).
// Returns -1 when invoked inside a finalizer.
func (s *State) SetGCMode(mode GCModeKind) GCModeKind {
	if s.collector == nil || s.collector.InFinalizer() {
		return -1
	}
	prev := s.GCMode()
	if mode == GCModeGenerational {
		s.collector.SetMode(arena.ModeGenMinor)
	} else {
		s.collector.SetMode(arena.ModeIncremental)
	}
	return prev
}

// GCParam returns the current value of GC parameter p (matching lua_gc(L, LUA_GCPARAM, p, -1)).
// Returns -1 when invoked inside a finalizer.
func (s *State) GCParam(p GCParamKind) int {
	if s.collector == nil || s.collector.InFinalizer() {
		return -1
	}
	return int(s.collector.SetParam(int(p), 0, false))
}

// SetGCParam updates GC parameter p to val (if val >= 0) and returns its previous value
// (matching lua_gc(L, LUA_GCPARAM, p, val)). Returns -1 when invoked inside a finalizer.
func (s *State) SetGCParam(p GCParamKind, val int) int {
	if s.collector == nil || s.collector.InFinalizer() {
		return -1
	}
	if val < 0 {
		return int(s.collector.SetParam(int(p), 0, false))
	}
	return int(s.collector.SetParam(int(p), uint64(val), true))
}

var gcParamNames = map[string]GCParamKind{
	"minormul":   GCParamMinorMul,
	"majorminor": GCParamMajorMinor,
	"minormajor": GCParamMinorMajor,
	"pause":      GCParamPause,
	"stepmul":    GCParamStepMul,
	"stepsize":   GCParamStepSize,
}

func nativeCollectGarbage(s *State, args []Value) ([]Value, error) {
	opt := "collect"
	if len(args) >= 1 && !args[0].IsNil() {
		if !args[0].IsString() {
			return nil, fmt.Errorf("bad argument #1 to 'collectgarbage' (string expected, got %s)", s.objTypeName(args[0]))
		}
		opt = s.strOf(args[0])
	}
	inFin := s.collector.InFinalizer()
	switch opt {
	case "collect":
		if inFin {
			return []Value{NilValue()}, nil
		}
		s.CollectFull()
		if s.abortErr != nil {
			return nil, s.abortErr
		}
		return []Value{IntValue(0)}, nil
	case "stop":
		if inFin {
			return []Value{NilValue()}, nil
		}
		s.collector.Stop()
		return []Value{IntValue(0)}, nil
	case "restart":
		if inFin {
			return []Value{NilValue()}, nil
		}
		s.collector.Restart()
		return []Value{IntValue(0)}, nil
	case "count":
		k, b := s.GCCount()
		if k < 0 {
			return []Value{NilValue()}, nil
		}
		return []Value{FloatValue(float64(k) + float64(b)/1024.0)}, nil
	case "step":
		var stepBytes int64
		if len(args) >= 2 && !args[1].IsNil() {
			n, ok, nonInt, err := s.coerceIntKind(args[1])
			if err != nil {
				return nil, err
			}
			if !ok {
				if nonInt {
					return nil, fmt.Errorf("bad argument #2 to 'collectgarbage' (number has no integer representation)")
				}
				return nil, fmt.Errorf("bad argument #2 to 'collectgarbage' (number expected, got %s)", s.objTypeName(args[1]))
			}
			if n > 0 {
				stepBytes = n
			}
		}
		if inFin {
			return []Value{NilValue()}, nil
		}
		finished := s.collector.StepBytes(stepBytes)
		if err := s.collector.CancelErr(); err != nil {
			s.abortErr = err
			return nil, err
		}
		if s.abortErr != nil {
			return nil, s.abortErr
		}
		return []Value{BoolValue(finished)}, nil
	case "isrunning":
		if inFin {
			return []Value{NilValue()}, nil
		}
		return []Value{BoolValue(s.collector.IsRunning())}, nil
	case "incremental":
		if inFin {
			return []Value{NilValue()}, nil
		}
		prev := "incremental"
		if s.collector.Mode() != arena.ModeIncremental {
			prev = "generational"
		}
		s.collector.SetMode(arena.ModeIncremental)
		return []Value{StringValue(s.intern.Intern(prev))}, nil
	case "generational":
		if inFin {
			return []Value{NilValue()}, nil
		}
		prev := "incremental"
		if s.collector.Mode() != arena.ModeIncremental {
			prev = "generational"
		}
		s.collector.SetMode(arena.ModeGenMinor)
		return []Value{StringValue(s.intern.Intern(prev))}, nil
	case "param":
		if len(args) < 2 || !args[1].IsString() {
			got := "no value"
			if len(args) >= 2 {
				got = s.objTypeName(args[1])
			}
			return nil, fmt.Errorf("bad argument #2 to 'collectgarbage' (string expected, got %s)", got)
		}
		name := s.strOf(args[1])
		idx, ok := gcParamNames[name]
		if !ok {
			return nil, fmt.Errorf("bad argument #2 to 'collectgarbage' (invalid option '%s')", name)
		}
		nv := int64(-1)
		if len(args) >= 3 && !args[2].IsNil() {
			var ok, nonInt bool
			var err error
			nv, ok, nonInt, err = s.coerceIntKind(args[2])
			if err != nil {
				return nil, err
			}
			if !ok {
				if nonInt {
					return nil, fmt.Errorf("bad argument #3 to 'collectgarbage' (number has no integer representation)")
				}
				return nil, fmt.Errorf("bad argument #3 to 'collectgarbage' (number expected, got %s)", s.objTypeName(args[2]))
			}
		}
		// Match Lua 5.5 lbaselib.c:245 + lapi.c:1175-1176: LUA_GCPARAM pushes lua_gc's
		// raw integer return value (-1 when called inside a finalizer), not nil.
		if inFin {
			return []Value{IntValue(-1)}, nil
		}
		prev := s.SetGCParam(idx, int(nv))
		return []Value{IntValue(int64(prev))}, nil
	default:
		return nil, fmt.Errorf("bad argument #1 to 'collectgarbage' (invalid option '%s')", opt)
	}
}
