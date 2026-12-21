package vm

import (
	"errors"
	"fmt"
	"strings"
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

func (s *State) initCollector() {
	s.collector = arena.NewCollector(s.arena, arena.Callbacks{
		MarkRoots:         s.gcMarkRoots,
		MarkAtomicRoots:   s.gcMarkRoots,
		RemarkUpvalues:    s.gcRemarkUpvals,
		PreSweep:          s.gcPreSweep,
		AuxBytes:          s.gcAuxBytes,
		Traverse:          s.gcTraverse,
		TraverseEphemeron: s.gcTraverseEphemeron,
		ClearByKeys:       s.gcClearByKeys,
		ClearByValues:     s.gcClearByValues,
		IsThread:          s.gcIsThread,
		IsOpenUpval:       s.gcIsOpenUpval,
		MarkLeaf:          s.gcMarkLeaf,
		FreeObject:        s.gcFreeObject,
		RunFinalizer:      s.gcRunFinalizer,
		CheckSizes:        s.gcCheckSizes,
	})
	s.collector.SetFinalizerDepthLimit(&s.nCcalls, maxCCalls-2)
	if !s.intern.isBootstrapping() {
		s.intern.arena = s.arena
		s.intern.collector = s.collector
	}
	s.intern.ledger = &s.mem
	s.mem.BindCollector(s.collector)
}

func (s *State) markValue(c *arena.Collector, v Value) {
	if v.IsGCObject() {
		c.MarkObject(v.Ref())
	}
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
	kind := s.arena.Header(ref).Kind
	switch kind {
	case gcKindShortStr, gcKindLongStr:
		return true
	case gcKindUpvalue:
		s.markValue(c, arena.AsSmall[Upvalue](s.arena, ref).Get(s))
		return true
	}
	return false
}

func (s *State) gcAuxBytes(a *arena.Arena, ref arena.ObjRef) int64 {
	switch a.Header(ref).Kind {
	case gcKindTable:
		t := arena.AsSmall[Table](a, ref)
		var total int64
		if t.arrRef != arena.NullRef {
			total += int64(a.SlotSize(t.arrRef))
		}
		if t.storageRef != arena.NullRef {
			total += int64(a.SlotSize(t.storageRef))
		}
		if t.hasHash() {
			h := arena.AsSmall[tableHash](a, t.storageRef)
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
			if h := arena.AsSmall[tableHash](a, sh.transRef); h.nodesRef != arena.NullRef {
				total += int64(a.SlotSize(h.nodesRef))
			}
		}
		if sh.indexRef != arena.NullRef {
			total += int64(a.SlotSize(sh.indexRef))
		}
		if ref == s.shapes.rootRef {
			if s.shapes.metaCacheRef != arena.NullRef {
				total += int64(a.SlotSize(s.shapes.metaCacheRef))
				if h := arena.AsSmall[tableHash](a, s.shapes.metaCacheRef); h.nodesRef != arena.NullRef {
					total += int64(a.SlotSize(h.nodesRef))
				}
			}
			if s.shapes.metaTransRef != arena.NullRef {
				total += int64(a.SlotSize(s.shapes.metaTransRef))
				if h := arena.AsSmall[tableHash](a, s.shapes.metaTransRef); h.nodesRef != arena.NullRef {
					total += int64(a.SlotSize(h.nodesRef))
				}
			}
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
		if th.deferredStacks != arena.NullRef {
			total += th.deferredStacksAuxBytes(a)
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
		if int(ap.protoIdx) > 0 && int(ap.protoIdx) < len(s.protos) {
			if bp := s.protos[ap.protoIdx]; bp != nil {
				total += bp.goBytes
				if bp.sharedStrs != nil {
					for _, sh := range bp.sharedStrs.items {
						if sh.refs > 0 {
							total += sh.bytes / int64(sh.refs)
						}
					}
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
	if s.stdinRef != arena.NullRef {
		c.MarkObject(s.stdinRef)
	}
	s.markValue(c, s.defaultInput)
	s.markValue(c, s.defaultOutput)
	if s.mainThreadRef != arena.NullRef {
		c.MarkObject(s.mainThreadRef)
	}
	if s.curRef != arena.NullRef && s.curRef != s.mainThreadRef {
		c.MarkObject(s.curRef)
	}
	s.pins.markRoots(s, c)
	s.tempRoots.markRoots(s.arena, c)
	for n := s.gcRoot; n != nil; n = n.prev {
		if !n.val.IsNil() {
			s.markValue(c, n.val)
		}
		for _, v := range n.vals {
			s.markValue(c, v)
		}
	}
	if le, ok := s.uncaughtErr.(*LuaError); ok {
		s.markValue(c, le.Val)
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
	mv := mt.RawGetStr(s, s.intern.tms[TMMode])
	if !mv.IsString() {
		return false, false
	}
	ms := s.asString(mv).Str()
	ms, _, _ = strings.Cut(ms, "\x00")
	return strings.Contains(ms, "k"), strings.Contains(ms, "v")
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

// clearDeadKey mirrors PUC-Rio Lua 5.5.1 lgc.c:clearkey (209-213) and lobject.h:setdeadkey:
// on an empty-valued hash node, marks a collectable GC key as tagDeadKey in place while
// preserving key.bits (the original ObjRef) and node.next so chains and next() stay valid
// across GC without retaining dead objects.
func clearDeadKey(nd *hashNode) {
	if nd.key.IsGCObject() {
		nd.key.tag = tagDeadKey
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
	if !weakK && !weakV {
		if t.arrKind == arrGeneric && t.arrLen > 0 {
			arr := t.arrValSlice(a)
			for _, v := range arr {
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
		if t.hasHash() {
			nodes := arena.AsSmall[tableHash](a, t.storageRef).nodesSlice(a)
			for i := range nodes {
				nd := &nodes[i]
				if nd.val.IsNil() {
					clearDeadKey(nd)
				} else {
					s.markValue(c, nd.key)
					s.markValue(c, nd.val)
				}
			}
			work += int64(len(nodes))
		}
		return work
	}
	if weakK && weakV {
		// All-weak table: mark non-weak values/keys (e.g. strings, non-collectable natives).
		if t.arrKind == arrGeneric && t.arrLen > 0 {
			for _, v := range t.arrValSlice(a) {
				if !v.IsNil() && !s.isWeakCollectable(v) {
					s.markValue(c, v)
				}
			}
		}
		for _, v := range t.slotsSlice(a) {
			if !v.IsNil() && !s.isWeakCollectable(v) {
				s.markValue(c, v)
			}
		}
		if t.hasHash() {
			nodes := arena.AsSmall[tableHash](a, t.storageRef).nodesSlice(a)
			for i := range nodes {
				nd := &nodes[i]
				if nd.val.IsNil() {
					clearDeadKey(nd)
				} else {
					if !s.isWeakCollectable(nd.key) {
						s.markValue(c, nd.key)
					}
					if !s.isWeakCollectable(nd.val) {
						s.markValue(c, nd.val)
					}
				}
			}
			work += int64(len(nodes))
		}
		c.MarkAllWeak(t.self)
		return work
	}
	if weakV {
		hasClears := false
		if t.arrKind == arrGeneric && t.arrLen > 0 {
			arr := t.arrValSlice(a)
			for _, v := range arr {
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
		if t.hasHash() {
			nodes := arena.AsSmall[tableHash](a, t.storageRef).nodesSlice(a)
			for i := range nodes {
				nd := &nodes[i]
				if nd.val.IsNil() {
					clearDeadKey(nd)
				} else {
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
		c.MarkWeakValues(t.self, hasClears)
		return work
	}
	// Ephemeron table (__mode = "k"): array & shape slots have non-weak int/string keys -> strong values!
	if t.arrKind == arrGeneric && t.arrLen > 0 {
		arr := t.arrValSlice(a)
		for _, v := range arr {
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
	if t.hasHash() {
		work += int64(arena.AsSmall[tableHash](a, t.storageRef).size())
	}
	return work
}

func (s *State) gcTraverseEphemeron(c *arena.Collector, ref arena.ObjRef, dir int) bool {
	a := s.arena
	t := arena.AsSmall[Table](a, ref)
	hasWW := false
	hasClears := false
	marked := false
	if t.hasHash() {
		nodes := arena.AsSmall[tableHash](a, t.storageRef).nodesSlice(a)
		n := len(nodes)
		for step := range n {
			i := step
			if dir&1 != 0 {
				i = n - 1 - step
			}
			nd := &nodes[i]
			if nd.val.IsNil() {
				clearDeadKey(nd)
			} else if s.isClearedWeak(c, nd.key) {
				hasClears = true
				// A white key delays marking any collectable value (lgc.c:valiswhite).
				if !hasWW && nd.val.IsGCObject() && c.IsWhite(nd.val.Ref()) {
					hasWW = true
				}
			} else if nd.val.IsGCObject() && c.MarkObject(nd.val.Ref()) {
				marked = true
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
	if t.hasHash() {
		h := arena.AsSmall[tableHash](a, t.storageRef)
		nodes := h.nodesSlice(a)
		for i := range nodes {
			nd := &nodes[i]
			if !nd.val.IsNil() && s.isClearedWeak(c, nd.val) {
				nd.val = NilValue()
				s.bumpDictGen(h)
				cleared = true
			}
			if nd.val.IsNil() {
				clearDeadKey(nd)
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
	if !t.hasHash() {
		return
	}
	h := arena.AsSmall[tableHash](a, t.storageRef)
	nodes := h.nodesSlice(a)
	cleared := false
	for i := range nodes {
		nd := &nodes[i]
		if !nd.val.IsNil() && s.isClearedWeak(c, nd.key) {
			nd.val = NilValue()
			s.bumpDictGen(h)
			cleared = true
		}
		if nd.val.IsNil() {
			clearDeadKey(nd)
		}
	}
	if cleared {
		s.protoEpoch++
	}
}

func (s *State) gcTraverseThread(c *arena.Collector, th *Thread) int64 {
	a := s.arena
	if th.hdr.IsOld() || c.State() == arena.GCSPropagate {
		c.MarkGrayAgain(th.self)
	}

	if th.callerRef != arena.NullRef {
		c.MarkObject(th.callerRef)
	}
	frames := th.framesSlice(a)
	maxFrameEnd := th.top
	preserve := s.preserveFramesInGC
	for i := range th.nframe {
		cf := &frames[i]
		if cf.kind == frameLua {
			if cf.clRef != arena.NullRef {
				c.MarkObject(cf.clRef)
				if preserve {
					cl := arena.AsSmall[Closure](a, cf.clRef)
					if end := cf.base + int(s.boundProtoOf(cl).maxStack); end > maxFrameEnd {
						maxFrameEnd = end
					}
				}
			}
			if cf.varargTabRef != arena.NullRef {
				c.MarkObject(cf.varargTabRef)
			}
		} else {
			s.markValue(c, cf.nativeFn)
		}
		if !cf.closeErr.IsNil() {
			s.markValue(c, cf.closeErr)
		}
	}
	s.markValue(c, th.errObj)
	s.markValue(c, th.hook)

	stack := th.stackSlice(a)
	lim := th.top
	inAtomic := c.State() == arena.GCSAtomic
	if s.preserveFramesInGC && maxFrameEnd > lim {
		lim = maxFrameEnd
	}
	if lim > len(stack) {
		lim = len(stack)
	}
	for i := range lim {
		s.markValue(c, stack[i])
	}
	maxOpenUpvalIdx := -1
	if th.openUpval != arena.NullRef {
		maxOpenUpvalIdx = int(arena.AsSmall[Upvalue](a, th.openUpval).stackIdx)
		for uvRef := th.openUpval; uvRef != arena.NullRef; {
			uv := arena.AsSmall[Upvalue](a, uvRef)
			c.MarkObject(uvRef)
			if idx := int(uv.stackIdx); idx >= lim && idx < len(stack) {
				s.markValue(c, stack[idx])
			}
			uvRef = uv.openNext()
		}
	}
	maxTBCIdx := int(th.tbclist)
	if maxTBCIdx >= lim {
		deltas := th.tbcDeltas(a)
		for idx := maxTBCIdx; idx >= lim; idx = prevTBC(deltas, idx) {
			if idx < len(stack) {
				s.markValue(c, stack[idx])
			}
		}
	}

	if inAtomic {
		if th.nframe < len(frames) {
			clear(frames[th.nframe:])
		}
		if clearStart := max(lim, maxOpenUpvalIdx+1, maxTBCIdx+1); clearStart < len(stack) {
			fillNil(stack[clearStart:])
		}
		// Always reclaim dead-coroutine stacks/frames (even during emergency GC),
		// and shrink oversized live-thread stacks/frames on non-emergency cycles
		// (matching lgc.c:traversethread, ldo.c:luaD_shrinkstack, lstate.c:luaE_shrinkCI).
		if th.self != s.curRef && th.self != s.mainThreadRef &&
			th.status == ThreadDead && th.nframe == 0 && th.top == 0 && th.openUpval == arena.NullRef && th.tbclist < 0 && th.nativeArgsDepth == 0 {
			if th.stackLen > 8 && th.stackRef != arena.NullRef {
				if sref, ok := s.tryReallocArenaNoGC(th.stackRef, 0, stackBytesForSlots(1), false); ok {
					arena.SliceFast[Value](a, sref, 0, 1)[0] = NilValue()
					arena.SliceFast[uint16](a, sref, int(unsafe.Sizeof(Value{})), 1)[0] = 0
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
		} else if !c.IsEmergency() && !th.inErrHandler {
			keepEnd := max(lim, maxFrameEnd, th.top)
			if th.self == s.curRef && s.gcSavedTop > keepEnd {
				keepEnd = s.gcSavedTop
			}
			if maxOpenUpvalIdx+1 > keepEnd {
				keepEnd = maxOpenUpvalIdx + 1
			}
			if maxTBCIdx+1 > keepEnd {
				keepEnd = maxTBCIdx + 1
			}
			th.shrinkStackWithKeep(s, keepEnd)
		}
		// 'remarkupvals' may have removed a thread that was later marked via grayAgain
		// or finalizer resurrection; re-link it into twups if it still has open upvalues
		// (matching lgc.c:traversethread).
		if !th.isInTwups() && th.openUpval != arena.NullRef {
			th.linkTwups(s)
		}
	}
	return int64(1 + th.nframe + lim)
}

// gcRemarkUpvals runs during atomic() before grayAgain propagation (lgc.c:remarkupvals):
// keeps marked threads with open upvalues in s.twups, unlinks unmarked threads or
// threads without open upvalues, and marks captured stack values of visited open upvalues.
func (s *State) gcRemarkUpvals(c *arena.Collector) {
	a := s.arena
	p := &s.twups
	for *p != arena.NullRef {
		thRef := *p
		th := arena.AsSmall[Thread](a, thRef)
		if !c.IsWhite(thRef) && th.openUpval != arena.NullRef {
			p = &th.twups
			continue
		}
		*p = th.twups
		th.twups = thRef
		if th.openUpval == arena.NullRef {
			continue
		}
		stack := th.stackSlice(a)
		for uvRef := th.openUpval; uvRef != arena.NullRef; {
			uv := arena.AsSmall[Upvalue](a, uvRef)
			if !c.IsWhite(uvRef) && int(uv.stackIdx) < len(stack) {
				s.markValue(c, stack[uv.stackIdx])
			}
			uvRef = uv.openNext()
		}
	}
}

// gcPreSweep runs at the end of atomic() after resurrection and weak clearing and right
// before flipping currentWhite and sweeping. Every surviving object is non-White and every
// soon-to-be-freed object is White.
func (s *State) gcPreSweep(c *arena.Collector) {
	// 1. Prune dead weak shape transitions and metatable shape caches.
	s.shapes.pruneDead(s, c)

	// 2. Sweep inline caches on all surviving ArenaProtos so no IC entry outlives a White shape/table/val.
	s.gcSweepInlineCaches(c)

	// 2b. Invalidate Tier-2 JIT code whose embedded Shape ObjRef or inlined callee proto is white.
	if s.jit != nil {
		s.jit.invalidateTier2Deps(s, c)
	}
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
		if !h.hasHash() || arena.AsSmall[tableHash](s.arena, h.storageRef).dictGen != ic.epoch {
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

func (s *State) releaseInternalUserdataData(h arena.GoHandle) {
	if h == arena.NullGoHandle || s.goRefs == nil {
		return
	}
	if lf, ok := s.goRefs.GetAs[*luaFile](h); ok && lf != nil && !lf.closed {
		if freed := lf.memBytes(); freed > 0 {
			s.subExtraMem(freed)
		}
		if !lf.isStd {
			_ = lf.closeFile()
		} else {
			_ = lf.flushWriter()
			lf.r = nil
			lf.w = nil
		}
	} else if _, ok := s.goRefs.GetAs[*gmatchState](h); ok {
		s.subExtraMem(gmatchStateBytes)
	}
}

func (s *State) gcFreeObject(a *arena.Arena, ref arena.ObjRef) {
	switch a.Header(ref).Kind {
	case gcKindShortStr:
		ls := arena.AsSmall[LuaString](a, ref)
		s.intern.unlinkBucket(ref, ls.Hash)
		a.Free(ref)
	case gcKindLongStr:
		a.Free(ref)
	case gcKindTable:
		t := arena.AsSmall[Table](a, ref)
		if t.arrRef != arena.NullRef {
			a.Free(t.arrRef)
		}
		if t.hasHash() {
			h := arena.AsSmall[tableHash](a, t.storageRef)
			if h.nodesRef != arena.NullRef {
				a.Free(h.nodesRef)
			}
		}
		if t.storageRef != arena.NullRef {
			a.Free(t.storageRef)
		}
		a.Free(ref)
	case gcKindShape:
		sh := arena.AsSmall[Shape](a, ref)
		if sh.transRef != arena.NullRef {
			if h := arena.AsSmall[tableHash](a, sh.transRef); h.nodesRef != arena.NullRef {
				a.Free(h.nodesRef)
			}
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
		uv := arena.AsSmall[Upvalue](a, ref)
		if uv.ownerRef != arena.NullRef {
			uv.unlinkOpen(a)
		}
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
		if u.dataRef != arena.NullGoHandle && s.goRefs != nil {
			s.releaseInternalUserdataData(u.dataRef)
			s.goRefs.Free(u.dataRef)
		}
		a.Free(ref)
	case gcKindThread:
		th := arena.AsSmall[Thread](a, ref)
		th.closeUpvals(s, 0)
		if th.stackRef != arena.NullRef {
			a.Free(th.stackRef)
		}
		if th.framesRef != arena.NullRef {
			a.Free(th.framesRef)
		}
		if th.deferredStacks != arena.NullRef {
			th.freeDeferredStacks(a)
		}
		if s.uncaughtErrThread == ref {
			s.uncaughtErr = nil
			s.uncaughtErrThread = arena.NullRef
		}
		if th.hostHookRef != arena.NullGoHandle && s.goRefs != nil {
			s.goRefs.Free(th.hostHookRef)
			th.hostHookRef = arena.NullGoHandle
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
		// A failed bind may leave an ArenaProto without a slot.
		if idx := ap.protoIdx; idx != 0 {
			bp := s.protos[idx]
			freed := bp.goBytes
			if bp.sharedStrs != nil {
				for _, sh := range bp.sharedStrs.items {
					sh.refs--
					if sh.refs == 0 {
						freed += sh.bytes
					}
				}
			}
			s.subExtraMem(freed)
			s.protos[idx] = nil
			if s.jit != nil {
				s.jit.invalidateProto(s, idx)
				s.jit.invalidateCallersOf(s, idx)
			}
			n := len(s.freeProtoIDs)
			s.freeProtoIDs = s.freeProtoIDs[:n+1]
			s.freeProtoIDs[n] = idx
		}
		a.Free(ref)
	default:
		a.Free(ref)
	}
}

func (s *State) gcCheckSizes(_ *arena.Collector) {
	s.intern.checkSizes()
	s.pins.shrink(s)
	s.tempRoots.shrink(s)
	s.shrinkProtoTable()
	s.compactOpenFiles()
	if s.arena != nil && s.arena.NeedsShrinkIndex() {
		s.arena.ShrinkIndex()
	}
	if s.goRefs.NeedsShrink() {
		s.goRefs.ShrinkSlow()
	}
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
	tm := mt.RawGetStr(s, s.intern.tms[TMGC])
	if tm.IsNil() {
		return
	}
	th := s.cur()
	savedNFrame := th.nframe
	savedTop := th.top
	closeLevel := s.luaFrameTop(th)
	savedSuppress := th.suppressHook
	savedErrFunc := th.errFuncSlot
	th.suppressHook = true
	th.errFuncSlot = 0 // lgc.c:984 GCTM isolates finalizers from any outer xpcall handler
	th.nny++
	// Match PUC-Rio lgc.c:983-985: set CIST_FIN on the CALLER frame (or base_ci when
	// nframe == 0) while invoking the finalizer, NOT on the finalizer's own callee frame.
	if savedNFrame > 0 {
		callerIdx := savedNFrame - 1
		cf := &th.framesSlice(s.arena)[callerIdx]
		prevFin := cf.isFinalizer
		cf.isFinalizer = true
		cf.dirty = true
		defer func() {
			if th.nframe > callerIdx {
				th.framesSlice(s.arena)[callerIdx].isFinalizer = prevFin
			}
		}()
	} else {
		prevBaseFin := th.baseFinalizer
		th.baseFinalizer = true
		defer func() {
			th.baseFinalizer = prevBaseFin
		}()
	}
	_, err := s.callOnThreadMode(th, tm, []Value{obj}, false)
	if err != nil {
		if errors.Is(err, errCoroCloseSelf) {
			th.nny--
			th.errFuncSlot = savedErrFunc
			th.suppressHook = savedSuppress
			s.closeSelfPending = true
			return
		}
		// Materialize and root error BEFORE unwinding frames so VM errors in __gc
		// retain their failing file:line prefix (ldebug.c:luaG_addinfo).
		conv := s.convertRuntimeError(th, err, true)
		ev := conv.val
		errStatus := conv.status
		s.unwindFramesTo(th, savedNFrame)
		if th.hasTBCAtOrAbove(closeLevel) {
			closeRes := th.closeAllSync(s, closeLevel, errStatus, ev)
			if s.closeSelfPending {
				if th.top > savedTop {
					st := th.stackSlice(s.arena)
					if end := min(th.top, len(st)); savedTop < end {
						fillNil(st[savedTop:end])
					}
				}
				th.top = savedTop
				th.nny--
				th.errFuncSlot = savedErrFunc
				th.suppressHook = savedSuppress
				return
			}
			if closeRes.raised || closeRes.status != errStatus {
				ev = closeRes.errVal
			}
		} else if th.openUpval != arena.NullRef {
			th.closeUpvals(s, closeLevel)
		}
		if th.top > savedTop {
			st := th.stackSlice(s.arena)
			if end := min(th.top, len(st)); savedTop < end {
				fillNil(st[savedTop:end])
			}
		}
		th.top = savedTop
		th.nny--
		th.errFuncSlot = savedErrFunc
		th.suppressHook = savedSuppress
		th.shrinkStack(s)
		if ev.IsString() {
			s.emitWarning("error in __gc (", s.asString(ev).Str(), ")")
		} else {
			s.emitWarning("error in __gc (error object is not a string)")
		}
		return
	}
	th.nny--
	th.errFuncSlot = savedErrFunc
	th.suppressHook = savedSuppress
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
}

// registerFinalizable marks ref (Table or Userdata) for __gc finalization in strict LIFO order
// when setmetatable attaches a metatable containing "__gc" (matching lgc.c:luaC_checkfinalizer).
func (s *State) registerFinalizable(ref arena.ObjRef, mt *Table) {
	if ref == arena.NullRef || mt == nil || s.collector == nil || s.collector.IsClosing() {
		return
	}
	if mt.RawGetStr(s, s.intern.tms[TMGC]).IsNil() {
		return
	}
	s.collector.RegisterFinalizer(ref)
}

// CollectFull executes a complete PUC-Rio Lua 5.5.1 GC cycle (exact lgc.c atomic() 6-step order)
// and drains all newly separated __gc finalizers synchronously on the VM thread.
func (s *State) CollectFull() {
	if s.collector == nil || !s.collector.Full(false) {
		return
	}
	s.compactOpenFiles()
	if s.arena != nil {
		s.arena.TrimIdle()
	}
}

type gcRootNode struct {
	val  Value
	vals []Value
	prev *gcRootNode
}

func (s *State) popGCRoot(node *gcRootNode) {
	s.gcRoot = node.prev
	node.val = NilValue()
	node.vals = nil
	node.prev = nil
}

// gcCheckStepWithRootSlice runs gcCheckStep while keeping roots alive across both
// the GC step and any nested emergency GC triggered inside a __gc finalizer.
//
//go:noinline
func (s *State) gcCheckStepWithRootSlice(liveTop int, roots []Value) {
	if !s.gcNeedsCheck() {
		return
	}
	if len(roots) == 0 {
		s.gcCheckStep(liveTop)
		return
	}
	node := gcRootNode{vals: roots, prev: s.gcRoot}
	s.gcRoot = &node
	defer s.popGCRoot(&node)
	s.gcCheckStep(liveTop)
}

// gcCheckStepWithRootVal runs gcCheckStep while keeping rv alive across both
// the GC step and any nested emergency GC triggered inside a __gc finalizer.
//
//go:noinline
func (s *State) gcCheckStepWithRootVal(liveTop int, rv Value) {
	if !s.gcNeedsCheck() {
		return
	}
	if !rv.IsGCObject() {
		s.gcCheckStep(liveTop)
		return
	}
	node := gcRootNode{val: rv, prev: s.gcRoot}
	s.gcRoot = &node
	defer s.popGCRoot(&node)
	s.gcCheckStep(liveTop)
}

// collectEmergency runs an emergency GC pass under memory-limit pressure without invoking __gc finalizers.
func (s *State) collectEmergency() {
	s.runEmergencyGC(nil)
}

func (s *State) runEmergencyGC(markExtra func(*arena.Collector)) {
	if s.collector == nil {
		return
	}
	prev := s.preserveFramesInGC
	s.preserveFramesInGC = true
	s.collector.FullWithRoots(true, markExtra)
	s.preserveFramesInGC = prev
}

func (s *State) tryEmergencyGC(markExtra func(*arena.Collector)) bool {
	if s.collector == nil {
		return false
	}
	return s.mem.RunEmergencyGC(func() {
		s.runEmergencyGC(markExtra)
	})
}

func (s *State) tryEmergencyGCWithRoots(r1, r2, r3 Value, extra []Value) bool {
	return s.tryEmergencyGC(func(c *arena.Collector) {
		s.markValue(c, r1)
		s.markValue(c, r2)
		s.markValue(c, r3)
		for _, v := range extra {
			s.markValue(c, v)
		}
	})
}

func (s *State) tryEmergencyGCWithRefs(r0, r1, r2, r3, r4 arena.ObjRef) bool {
	return s.tryEmergencyGC(func(c *arena.Collector) {
		if r0 != arena.NullRef {
			c.MarkObject(r0)
		}
		if r1 != arena.NullRef {
			c.MarkObject(r1)
		}
		if r2 != arena.NullRef {
			c.MarkObject(r2)
		}
		if r3 != arena.NullRef {
			c.MarkObject(r3)
		}
		if r4 != arena.NullRef {
			c.MarkObject(r4)
		}
	})
}

// IsClosed reports whether Close has completed tearing down s (false while reentrant
// Close calls are still draining __gc finalizers).
func (s *State) IsClosed() bool {
	return s == nil || s.collector == nil
}

// Close closes the State: closes remaining mainThread <close> variables, runs ALL remaining
// __gc finalizers in strict LIFO order regardless of reachability (matching lua_close),
// flushes/closes all open files, clears GoRefs, and releases all Arena pages back to Go.
func (s *State) Close() {
	if s == nil {
		return
	}
	if s.collector == nil {
		s.closeOpenFiles()
		s.releaseResources()
		return
	}
	wasInFin := s.collector.InFinalizer()
	if !s.collector.IsClosing() {
		if mt := s.mainThread(); mt != nil {
			mt.nframe = 0
			mt.nny++
			mt.closeAllSync(s, 0, closeOK, NilValue())
			mt.nny--
		}
	}
	s.collector.FreeAll()
	s.closeOpenFiles()
	if !wasInFin {
		s.releaseResources()
		s.collector = nil
	}
}

func (s *State) releaseResources() {
	s.closeJIT()
	s.natives = nativeRegistry{}
	s.builtinNext = nil
	s.builtinIPairsIter = nil
	s.immUpvalTokens = nil
	s.pins.clear(s.arena)
	s.tempRoots.clear(s.arena)
	s.gcRoot = nil
	s.twups = arena.NullRef
	s.protos = nil
	s.freeProtoIDs = nil
	s.protoShrinkArmed = false
	s.uncaughtErr = nil
	s.uncaughtErrThread = arena.NullRef
	s.prot = nil
	s.protErrCause = nil
	s.protErrKind = 0
	s.protErrCallDepth = false
	if s.goRefs != nil {
		s.goRefs.ClearAll()
		s.goRefs.UnbindLedger()
	}
	s.intern.Close()
	if s.arena != nil {
		s.shapes.freeMetaHashes(s.arena)
		s.shapes = shapeRegistry{}
		s.arena.Close()
	} else {
		s.shapes = shapeRegistry{}
	}
	s.detachHost()
	s.mainThreadRef = arena.NullRef
	s.curRef = arena.NullRef
	s.registryRef = arena.NullRef
	s.stringMetaRef = arena.NullRef
	s.fileMetaRef = arena.NullRef
	s.pkgRef = arena.NullRef
	s.stdinRef = arena.NullRef
	s.stdoutRef = arena.NullRef
	s.stderrRef = arena.NullRef
	s.typeMetaRefs = [9]arena.ObjRef{}
	s.defaultInput = NilValue()
	s.defaultOutput = NilValue()
	s.mem.Reset()
	s.extraMemBytes = 0
}

var gcParamNames = map[string]int{
	"minormul":   arena.ParamMinorMul,
	"majorminor": arena.ParamMajorMinor,
	"minormajor": arena.ParamMinorMajor,
	"pause":      arena.ParamPause,
	"stepmul":    arena.ParamStepMul,
	"stepsize":   arena.ParamStepSize,
}

func nativeCollectGarbage(s *State, args []Value) ([]Value, error) {
	opt := "collect"
	if len(args) >= 1 && !args[0].IsNil() {
		if !args[0].IsString() {
			return nil, fmt.Errorf("bad argument #1 to 'collectgarbage' (string expected, got %s)", s.objTypeName(args[0]))
		}
		opt = s.asString(args[0]).Str()
	}
	inFin := s.collector.InFinalizer()
	switch opt {
	case "collect":
		if inFin {
			return []Value{NilValue()}, nil
		}
		s.CollectFull()
		if s.closeSelfPending {
			return nil, errCoroCloseSelf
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
		if inFin {
			return []Value{NilValue()}, nil
		}
		// Mirror PUC-Rio LUA_GCCOUNT/LUA_GCCOUNTB (gettotalbytes(g)): report Lua-allocated
		// bytes (Live + Temporary, including Arena-owned string buckets) without internal Arena slab metadata.
		kb := float64(s.mem.LuaBytes()) / 1024.0
		return []Value{FloatValue(kb)}, nil
	case "step":
		var stepBytes int64
		if len(args) >= 2 && !args[1].IsNil() {
			number := s.coerceNumber(args[1])
			n, ok := number.ToInt()
			if !ok {
				if number.IsFloat() {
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
		if s.closeSelfPending {
			return nil, errCoroCloseSelf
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
		str1, err := s.Intern(prev)
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(str1)}, nil
	case "generational":
		if inFin {
			return []Value{NilValue()}, nil
		}
		prev := "incremental"
		if s.collector.Mode() != arena.ModeIncremental {
			prev = "generational"
		}
		s.collector.SetMode(arena.ModeGenMinor)
		str2, err := s.Intern(prev)
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(str2)}, nil
	case "param":
		if len(args) < 2 || !args[1].IsString() {
			got := "no value"
			if len(args) >= 2 {
				got = s.objTypeName(args[1])
			}
			return nil, fmt.Errorf("bad argument #2 to 'collectgarbage' (string expected, got %s)", got)
		}
		name := s.asString(args[1]).Str()
		idx, ok := gcParamNames[name]
		if !ok {
			return nil, fmt.Errorf("bad argument #2 to 'collectgarbage' (invalid option '%s')", name)
		}
		nv := int64(-1)
		if len(args) >= 3 && !args[2].IsNil() {
			var ok bool
			number := s.coerceNumber(args[2])
			nv, ok = number.ToInt()
			if !ok {
				if number.IsFloat() {
					return nil, fmt.Errorf("bad argument #3 to 'collectgarbage' (number has no integer representation)")
				}
				return nil, fmt.Errorf("bad argument #3 to 'collectgarbage' (number expected, got %s)", s.objTypeName(args[2]))
			}
		}
		if inFin {
			return []Value{NilValue()}, nil
		}
		var prev uint64
		if nv >= 0 {
			prev = s.collector.SetParam(idx, uint64(nv), true)
		} else {
			prev = s.collector.SetParam(idx, 0, false)
		}
		return []Value{IntValue(int64(prev))}, nil
	default:
		return nil, fmt.Errorf("bad argument #1 to 'collectgarbage' (invalid option '%s')", opt)
	}
}
