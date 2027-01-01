package vm

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/luastdlib"
)

// GCMode selects the public Lua 5.5.1 garbage collection mode (matching LUA_GCINC / LUA_GCGEN).
type GCMode uint8

const (
	GCIncremental  GCMode = iota // incremental tri-color mark-sweep (default, LUA_GCINC)
	GCGenerational               // generational minor/major collection (LUA_GCGEN)
)

// String returns the Lua 5.5.1 mode name ("incremental" or "generational").
func (m GCMode) String() string {
	switch m {
	case GCIncremental:
		return "incremental"
	case GCGenerational:
		return "generational"
	default:
		return fmt.Sprintf("GCMode(%d)", m)
	}
}

// GCParam identifies a Lua 5.5.1 garbage collector tuning parameter (matching LUA_GCP*).
type GCParam uint8

const (
	GCParamMinorMul   GCParam = arena.ParamMinorMul   // LUA_GCPMINORMUL ("minormul", default 20)
	GCParamMajorMinor GCParam = arena.ParamMajorMinor // LUA_GCPMAJORMINOR ("majorminor", default 50)
	GCParamMinorMajor GCParam = arena.ParamMinorMajor // LUA_GCPMINORMAJOR ("minormajor", default 70 -> decoded 68)
	GCParamPause      GCParam = arena.ParamPause      // LUA_GCPPAUSE ("pause", default 250)
	GCParamStepMul    GCParam = arena.ParamStepMul    // LUA_GCPSTEPMUL ("stepmul", default 200)
	GCParamStepSize   GCParam = arena.ParamStepSize   // LUA_GCPSTEPSIZE ("stepsize", default 9600)
)

var gcParamNames = [...]string{
	GCParamMinorMul:   "minormul",
	GCParamMajorMinor: "majorminor",
	GCParamMinorMajor: "minormajor",
	GCParamPause:      "pause",
	GCParamStepMul:    "stepmul",
	GCParamStepSize:   "stepsize",
}

// String returns the Lua 5.5.1 collectgarbage("param", name) parameter name.
func (p GCParam) String() string {
	if int(p) < len(gcParamNames) {
		return gcParamNames[p]
	}
	return fmt.Sprintf("GCParam(%d)", p)
}

func parseGCParam(name string) (GCParam, bool) {
	for i, n := range gcParamNames {
		if n == name {
			return GCParam(i), true
		}
	}
	return 0, false
}

// ErrGCStopped is returned when GC control is invoked while the collector is internally
// stopped (during GC work, a __gc finalizer, or State.Close teardown), matching PUC-Rio
// lapi.c:lua_gc returning -1 under GCSTPGC | GCSTPCLS.
var ErrGCStopped = arena.ErrGCStopped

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
		CanRunFinalizer:   s.gcCanRunFinalizer,
		RunFinalizer:      s.gcRunFinalizer,
		CheckSizes:        s.gcCheckSizes,
	})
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
	if kind <= gcKindLongStr {
		return true
	}
	if kind < gcKindUpvalue {
		return false
	}
	return s.gcMarkLeafSlow(c, ref, kind)
}

//go:noinline
func (s *State) gcMarkLeafSlow(c *arena.Collector, ref arena.ObjRef, kind uint8) bool {
	if kind == gcKindUpvalue {
		s.markValue(c, arena.AsSmall[Upvalue](s.arena, ref).get(s))
		return true
	}
	if kind == gcKindUserdata {
		u := arena.AsSmall[Userdata](s.arena, ref)
		if u.nUValues == 0 && u.nGCRefs == 0 {
			if u.metaRef != arena.NullRef {
				c.MarkObject(u.metaRef)
			}
			return true
		}
	}
	return false
}

func (s *State) gcAuxBytes(a *arena.Arena, ref arena.ObjRef) int64 {
	switch a.Header(ref).Kind {
	case gcKindLongStr:
		if a.Header(ref).Flags&strFlagExternal != 0 && arena.AsSmall[LuaString](a, ref).extHandle() != arena.NullGoHandle {
			return externalStringGoBytes
		}
		return 0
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
		if !n.val2.IsNil() {
			s.markValue(c, n.val2)
		}
		if !n.val3.IsNil() {
			s.markValue(c, n.val3)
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
	ms := s.strVal(mv)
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
		if hf := min(max(th.highFrames, th.nframe), len(frames)); th.nframe < hf {
			clear(frames[th.nframe:hf])
		}
		th.highFrames = th.nframe
		if clearStart := max(lim, maxOpenUpvalIdx+1, maxTBCIdx+1); clearStart < len(stack) {
			if end := min(max(th.highStack, th.top, clearStart), len(stack)); clearStart < end {
				fillNil(stack[clearStart:end])
			}
			th.highStack = clearStart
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
				th.framesGen++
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
	if lf, ok := s.goRefs.GetAs[*luaFile](h); ok && lf != nil && !lf.closed && lf.f != nil && !lf.isStd {
		// Standard stream wrappers are owned by State.stdFiles so collecting one userdata
		// alias never clears or double-deducts buffers shared with live or reopened aliases.
		if freed := lf.memBytes(); freed > 0 {
			s.subExtraMem(freed)
		}
		_ = lf.closeFile()
	} else if _, ok := s.goRefs.GetAs[*gmatchState](h); ok {
		s.subExtraMem(gmatchStateBytes)
	} else if bs, ok := s.goRefs.GetAs[*luaBufBoxState](h); ok && bs != nil {
		bs.free(s)
	}
}

func (s *State) gcFreeObject(a *arena.Arena, ref arena.ObjRef) {
	switch a.Header(ref).Kind {
	case gcKindShortStr:
		ls := arena.AsSmall[LuaString](a, ref)
		s.intern.unlinkBucket(ref, ls.Hash)
		a.Free(ref)
	case gcKindLongStr:
		if a.Header(ref).Flags&strFlagExternal != 0 {
			data, rel := s.detachExternalString(arena.AsSmall[LuaString](a, ref))
			a.Free(ref)
			invokeExtRelease(s, data, rel)
		} else {
			a.Free(ref)
		}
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
		if an.hdr.Flags&natFlagStaticDesc == 0 && an.goRef != arena.NullGoHandle && s.goRefs != nil {
			s.goRefs.Free(an.goRef)
		}
		a.Free(ref)
	case gcKindUserdata:
		u := arena.AsSmall[Userdata](a, ref)
		for i := range s.stdRefs {
			if ref == s.stdRefs[i] {
				s.stdRefs[i] = arena.NullRef
				break
			}
		}
		if u.uvalsRef != arena.NullRef {
			a.Free(u.uvalsRef)
		}
		if u.gcRefsRef != arena.NullRef {
			a.Free(u.gcRefsRef)
		}
		if u.isBufBox() {
			s.freeBufBoxTemp(u)
		} else if u.dataRef != arena.NullGoHandle && s.goRefs != nil {
			if u.isInternal() {
				s.releaseInternalUserdataData(u.dataRef)
			}
			s.goRefs.Free(u.dataRef)
		}
		a.Free(ref)
	case gcKindThread:
		th := arena.AsSmall[Thread](a, ref)
		s.clearCloseSelf(th)
		th.closeUpvals(s, 0)
		s.freeThreadContsFrom(th, 0)
		s.freeThreadCloseSlotsAtOrAbove(th, 0)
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
	s.shrinkContPool()
	s.shrinkCloseSlotPool()
	s.compactOpenFiles()
	if s.arena != nil && s.arena.NeedsShrinkIndex() {
		s.arena.ShrinkIndex()
	}
	if s.goRefs.NeedsShrink() {
		s.goRefs.ShrinkSlow()
	}
}

// gcCanRunFinalizer mirrors PUC-Rio ldo.c:228-239 (luaD_checkminstack):
// ensures before popping an entry from tobefnz that at least 2 C-call slots, 2 free
// CallFrames, and BASIC_STACK_SIZE (40) free Lua stack slots are available (attempting
// to grow frames/stack under emergency-GC suppression without leaving memExceeded set).
func (s *State) gcCanRunFinalizer(_ *arena.Collector) bool {
	if s.nCcalls >= maxCCalls-2 {
		return false
	}
	th := s.cur()
	if th == nil {
		return true
	}
	needFrames := th.nframe + 2
	base := th.top
	if th.nframe > 0 {
		if ft := s.luaFrameTop(th); ft > base {
			base = ft
		}
	}
	const basicStackSize = 40 // lstate.h: BASIC_STACK_SIZE = 2 * LUA_MINSTACK
	needStack := base + basicStackSize
	if needStack > maxStackSlots {
		return false
	}
	if needFrames <= th.framesCap && needStack <= th.stackLen-stackSlack {
		return true
	}
	s.mem.EnterStopEmergency()
	defer s.mem.LeaveStopEmergency()
	if needFrames > th.framesCap {
		if err := th.ensureFrameCap(s, needFrames); err != nil {
			s.memExceeded = false
			return false
		}
	}
	if needStack > th.stackLen-stackSlack {
		if err := th.ensureStack(s, needStack); err != nil {
			s.memExceeded = false
			return false
		}
	}
	return true
}

func (s *State) gcRunFinalizer(_ *arena.Collector, ref arena.ObjRef) bool {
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
		obj = userdataValue(u)
		mt = s.UserdataMeta(u)
	default:
		return false
	}
	if mt == nil {
		return false
	}
	tm := mt.RawGetStr(s, s.intern.tms[TMGC])
	if tm.IsNil() {
		return false
	}
	if s.isBufBoxCloseVal(tm) && obj.IsUserdata() {
		s.freeBufBoxUserdata(s.asUserdata(obj))
		return false
	}
	if s.isFileGCCloseVal(tm) && obj.IsUserdata() && s.tryFastFileGCClose(obj, s.asUserdata(obj), mt) {
		return false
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
	callerIdx := -1
	var prevFin, prevBaseFin bool
	if savedNFrame > 0 {
		callerIdx = savedNFrame - 1
		cf := &th.framesSlice(s.arena)[callerIdx]
		prevFin = cf.isFinalizer
		cf.isFinalizer = true
		cf.dirty = true
	} else {
		prevBaseFin = th.baseFinalizer
		th.baseFinalizer = true
	}
	finFlagCleared := false
	restoreFinFlag := func() {
		if finFlagCleared {
			return
		}
		finFlagCleared = true
		if s.collector == nil {
			return
		}
		if callerIdx >= 0 {
			if th.nframe > callerIdx {
				th.framesSlice(s.arena)[callerIdx].isFinalizer = prevFin
			}
		} else {
			th.baseFinalizer = prevBaseFin
		}
	}
	defer restoreFinFlag()
	_, err := s.callOnThreadMode(th, tm, []Value{obj}, false)
	if s.collector == nil {
		return true
	}
	if s.closeDeferred {
		th.nny--
		th.errFuncSlot = savedErrFunc
		th.suppressHook = savedSuppress
		return true
	}
	if err != nil {
		if errors.Is(err, errCoroCloseSelf) {
			th.nny--
			th.errFuncSlot = savedErrFunc
			th.suppressHook = savedSuppress
			s.markCloseSelf(th)
			return true
		}
		// Materialize and root error BEFORE unwinding frames so VM errors in __gc
		// retain their failing file:line prefix (ldebug.c:luaG_addinfo).
		conv := s.convertRuntimeError(th, err, true)
		ev := conv.val
		errStatus := conv.status
		s.unwindFramesTo(th, savedNFrame)
		if th.hasTBCAtOrAbove(closeLevel) {
			closeRes := th.closeAllSync(s, closeLevel, errStatus, ev)
			if s.collector == nil {
				return true
			}
			if s.closeDeferred || th.closeSelfPending {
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
				return true
			}
			if closeRes.raised || closeRes.status != errStatus {
				ev = closeRes.errVal
			}
		} else if th.openUpval != arena.NullRef {
			th.closeUpvals(s, closeLevel)
		}
		// Match lgc.c:984-991: clear CIST_FIN, restore hooks and GCSTPGC, emit the
		// 5-fragment warning with ev still on top of the stack (L->top.p - 1), then pop ev.
		pushedErr := th.ensureStackWithRoots(s, savedTop+1, ev, nil) == nil
		if pushedErr {
			st := th.stackSlice(s.arena)
			st[savedTop] = ev
			if th.top > savedTop+1 {
				if end := min(th.top, len(st)); savedTop+1 < end {
					fillNil(st[savedTop+1 : end])
				}
			}
			th.top = savedTop + 1
			th.noteStack(th.top)
		} else {
			if th.top > savedTop {
				st := th.stackSlice(s.arena)
				if end := min(th.top, len(st)); savedTop < end {
					fillNil(st[savedTop:end])
				}
			}
			th.top = savedTop
			th.shrinkStack(s)
		}
		restoreFinFlag()
		th.nny--
		th.errFuncSlot = savedErrFunc
		th.suppressHook = savedSuppress
		s.collector.ClearFinalizerGCStop()
		s.warnError("__gc", ev)
		if s.collector == nil {
			return true
		}
		if pushedErr {
			if th.top > savedTop {
				st := th.stackSlice(s.arena)
				if end := min(th.top, len(st)); savedTop < end {
					fillNil(st[savedTop:end])
				}
			}
			th.top = savedTop
			th.shrinkStack(s)
		}
		return s.closeDeferred || th.closeSelfPending
	}
	restoreFinFlag()
	th.nny--
	th.errFuncSlot = savedErrFunc
	th.suppressHook = savedSuppress
	return false
}

// armGCCheck records that an official Lua C-API luaC_checkGC object-creation/push entry
// point ran so the enclosing call-return safepoint checks GC pacing once results are rooted.
func (s *State) armGCCheck() {
	s.gcCheckArmed = true
}

// gcNeedsCheck reports whether an automatic GC step is due at a safepoint.
func (s *State) gcNeedsCheck() bool {
	return s.collector != nil && s.collector.NeedsStep()
}

// gcCheckOp clears any armed call-return flag and reports whether an automatic GC step
// is due at an official Lua allocating opcode safepoint (lvm.c:luaC_condGC).
func (s *State) gcCheckOp() bool {
	s.clearGCCheckArmed()
	return s.gcNeedsCheck()
}

func (s *State) curLiveTop() int {
	if th := s.cur(); th != nil {
		return th.top
	}
	return 0
}

// gcStepNow executes one automatic GC step assuming gcNeedsCheck() is already true.
// liveTop matches PUC-Rio lvm.c checkGC(L, c): only stack[0..liveTop) is live in s.cur.
func (s *State) gcStepNow(liveTop int) error {
	s.clearGCCheckArmed()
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
		if s.finishDeferredClose() {
			return ErrStateClosed
		}
		if savedTop > th.top {
			th.top = savedTop
		}
	} else {
		s.collector.Step()
		if s.finishDeferredClose() {
			return ErrStateClosed
		}
	}
	if s.curCloseSelf() {
		return errCoroCloseSelf
	}
	return nil
}

// gcCheckAtCur mirrors PUC-Rio luaC_checkGC(L) when all live values are already rooted on th.stack.
func (s *State) gcCheckAtCur() error {
	if !s.gcNeedsCheck() {
		return nil
	}
	return s.gcStepAtCurSlow()
}

//go:noinline
func (s *State) gcStepAtCurSlow() error {
	return s.gcStepNow(s.curLiveTop())
}

// gcCheckWithVal mirrors PUC-Rio luaC_checkGC(L) while keeping rv rooted across the step.
func (s *State) gcCheckWithVal(rv Value) error {
	if !s.gcNeedsCheck() {
		return nil
	}
	return s.gcStepCurValSlow(rv)
}

// gcCheckWithRoots mirrors PUC-Rio luaC_checkGC(L) while keeping up to three Go-held values rooted.
func (s *State) gcCheckWithRoots(r1, r2, r3 Value) error {
	if !s.gcNeedsCheck() {
		return nil
	}
	return s.gcStepCurRootsSlow(r1, r2, r3)
}

// GCCheckHostVal mirrors PUC-Rio C API luaC_checkGC(L) immediately after a host constructor
// creates a Lua object, clearing any armed call-return check and keeping rv rooted across GC.
func (s *State) GCCheckHostVal(rv Value) error {
	s.clearGCCheckArmed()
	if !s.gcNeedsCheck() {
		return nil
	}
	return s.gcStepCurValSlow(rv)
}

//go:noinline
func (s *State) gcStepCurValSlow(rv Value) error {
	return s.gcStepWithRootsSlow(s.curLiveTop(), rv, NilValue(), NilValue())
}

//go:noinline
func (s *State) gcStepCurRootsSlow(r1, r2, r3 Value) error {
	return s.gcStepWithRootsSlow(s.curLiveTop(), r1, r2, r3)
}

//go:noinline
func (s *State) gcStepWithRootsSlow(liveTop int, r1, r2, r3 Value) error {
	ref1, ref2, ref3 := gcRefOf(r1), gcRefOf(r2), gcRefOf(r3)
	if ref1 == arena.NullRef && ref2 == arena.NullRef && ref3 == arena.NullRef {
		return s.gcStepNow(liveTop)
	}
	if mark, ok := s.tryPinTempNoAlloc(ref1, ref2, ref3); ok {
		err := s.gcStepNow(liveTop)
		s.UnpinTemp(mark)
		return err
	}
	return s.gcStepWithRootNode(liveTop, r1, r2, r3)
}

//go:noinline
func (s *State) gcStepWithRootNode(liveTop int, r1, r2, r3 Value) error {
	node := gcRootNode{val: r1, val2: r2, val3: r3, prev: s.gcRoot}
	s.gcRoot = &node
	defer s.popGCRoot(&node)
	return s.gcStepNow(liveTop)
}

//go:noinline
func (s *State) gcStepWithRootNodeSlice(liveTop int, vals []Value) error {
	node := gcRootNode{vals: vals, prev: s.gcRoot}
	s.gcRoot = &node
	defer s.popGCRoot(&node)
	return s.gcStepNow(liveTop)
}

//go:noinline
func (s *State) gcStepNativeVal(rv Value) (Value, error) {
	if th := s.cur(); th != nil {
		if th.closeSelfPending {
			s.discardFrameStagedCont(th, th.nframe-1)
			return NilValue(), errCoroCloseSelf
		}
		if th.nframe > 0 && th.framesSlice(s.arena)[th.nframe-1].isStagedHostCont() {
			s.discardFrameStagedCont(th, th.nframe-1)
		}
	}
	s.clearGCCheckArmed()
	if !s.gcNeedsCheck() {
		return rv, nil
	}
	return s.gcStepOnNativeSlot(rv, NilValue(), false)
}

//go:noinline
func (s *State) gcStepNativeSlice(th *Thread, res []Value) ([]Value, error) {
	if th.closeSelfPending {
		s.discardFrameStagedCont(th, th.nframe-1)
		return nil, errCoroCloseSelf
	}
	if th.nframe > 0 && th.framesSlice(s.arena)[th.nframe-1].isStagedHostCont() {
		s.discardFrameStagedCont(th, th.nframe-1)
	}
	s.clearGCCheckArmed()
	if !s.gcNeedsCheck() {
		return res, nil
	}
	res = th.detachIfAliased(s.arena, res, true)
	if len(res) == 0 {
		if err := s.gcStepNow(th.top); err != nil {
			return nil, err
		}
		return res, nil
	}
	if th.nframe > 0 && th.framesSlice(s.arena)[th.nframe-1].kind == frameNative {
		slot := th.top
		if slot+len(res) > th.stackLen {
			if err := s.ensureStackWithRoots(th, slot+len(res), NilValue(), res); err != nil {
				return nil, err
			}
		}
		st := th.stackSlice(s.arena)
		copy(st[slot:slot+len(res)], res)
		th.top = slot + len(res)
		th.noteStack(th.top)
		err := s.gcStepNow(th.top)
		if s.collector == nil {
			return nil, ErrStateClosed
		}
		st = th.stackSlice(s.arena)
		if slot+len(res) <= len(st) {
			copy(res, st[slot:slot+len(res)])
			end := min(th.top, slot+len(res))
			if slot < end {
				fillNil(st[slot:end])
			}
			if th.top == slot+len(res) {
				th.top = slot
			}
		}
		if err != nil {
			return nil, err
		}
		return res, nil
	}
	var err error
	if mark, ok := s.tryPinTempNoAllocSlice(res); ok {
		err = s.gcStepNow(th.top)
		s.UnpinTemp(mark)
	} else {
		err = s.gcStepWithRootNodeSlice(th.top, res)
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

// getMetafieldIn mirrors lauxlib.c:897-909 (luaL_getmetafield) once mt != nil is known:
// interns event as an internal key, runs luaC_checkGC (matching lua_pushstring(L, event))
// while keeping v, mt, and key rooted, then reads mt[key].
func (s *State) getMetafieldIn(v Value, mt *Table, event string) (Value, error) {
	key, err := s.InternKey(event)
	if err != nil {
		return NilValue(), err
	}
	if err := s.gcCheckWithRoots(v, TableValue(mt), StringValue(key)); err != nil {
		return NilValue(), err
	}
	return mt.RawGetStr(s, key), nil
}

// getMetafieldTMIn is the pre-interned TM equivalent of getMetafieldIn.
func (s *State) getMetafieldTMIn(v Value, mt *Table, tm TM) (Value, error) {
	if err := s.gcCheckWithRoots(v, TableValue(mt), NilValue()); err != nil {
		return NilValue(), err
	}
	return mt.RawGetStr(s, s.intern.tms[tm]), nil
}

// nativeArgSlotOK re-reads argument argIdx from the active native frame's live stack
// after GC or stack growth, returning (val, true) when a native frame owns slot argIdx.
func (s *State) nativeArgSlotOK(argIdx int) (Value, bool) {
	if th := s.cur(); th != nil && th.nframe > 0 {
		frames := th.framesSlice(s.arena)
		if cf := &frames[th.nframe-1]; cf.kind == frameNative {
			if slot := cf.base + argIdx; slot >= cf.base && slot < th.top {
				return th.stackSlice(s.arena)[slot], true
			}
		}
	}
	return NilValue(), false
}

// nativeArgSlot re-reads argument argIdx from the active native frame's live stack
// after GC or stack growth so debug.setlocal mutations inside __gc take effect.
func (s *State) nativeArgSlot(argIdx int, fallback Value) Value {
	if v, ok := s.nativeArgSlotOK(argIdx); ok {
		return v
	}
	return fallback
}

// internNumberKey formats numeric Value v into a stack buffer (for integers) and interns
// it via InternKey without arming gcCheckArmed (matching lobject.c:luaO_tostring).
func (s *State) internNumberKey(v Value) (*LuaString, error) {
	var numBuf [20]byte
	var raw string
	if v.IsInt() {
		b := strconv.AppendInt(numBuf[:0], v.Int(), 10)
		raw = unsafe.String(unsafe.SliceData(b), len(b))
	} else {
		raw = FormatFloat(v.Float())
	}
	return s.InternKey(raw)
}

// coerceArgString converts numeric argument argIdx to a Lua string via internNumberKey
// (charging Arena memory and GC debt), writes the resulting Lua string back into the active
// native frame's argument slot (matching lapi.c:415-435 lua_tolstring / lobject.c:464-468),
// runs luaC_checkGC if due (rooting pin1 and pin2), and re-reads the live slot if GC ran.
func (s *State) coerceArgString(argIdx int, v Value, pin1, pin2 Value) (strArg, error) {
	stackSlot := -1
	if th := s.cur(); th != nil && th.nframe > 0 {
		if cf := &th.framesSlice(s.arena)[th.nframe-1]; cf.kind == frameNative {
			stackSlot = cf.base + argIdx
		}
	}
	return s.coerceArgStringAt(stackSlot, v, pin1, pin2)
}

func (s *State) coerceArgStringAt(stackSlot int, v Value, pin1, pin2 Value) (strArg, error) {
	var pin tempPin
	if s.allocCanFail() {
		pin = s.pinTempValues(pin1, pin2, NilValue())
	}
	ls, err := s.internNumberKey(v)
	if err != nil {
		pin.unpin(s)
		return strArg{}, err
	}
	sv := StringValue(ls)
	if stackSlot >= 0 {
		if th := s.cur(); th != nil && th.nframe > 0 {
			frames := th.framesSlice(s.arena)
			if cf := &frames[th.nframe-1]; cf.kind == frameNative && stackSlot >= cf.base && stackSlot < th.top {
				th.setLocalSlot(s.arena, stackSlot, sv)
				if s.gcNeedsCheck() {
					if !s.allocCanFail() {
						pin = s.pinTempValues(pin1, pin2, NilValue())
					}
					err = s.gcStepAtCurSlow()
					pin.unpin(s)
					if err != nil {
						return strArg{gcRan: true}, err
					}
					if nv := th.stackSlice(s.arena)[stackSlot]; nv != sv {
						if nv.IsString() {
							return strArg{str: strings.Clone(s.strVal(nv)), val: nv, present: true, gcRan: true}, nil
						}
						return strArg{str: s.FormatValue(nv), val: nv, present: true, gcRan: true}, nil
					}
					return strArg{str: s.strOf(ls), val: sv, present: true, gcRan: true}, nil
				}
				pin.unpin(s)
				return strArg{str: s.strOf(ls), val: sv, present: true}, nil
			}
		}
	}
	gcRan := false
	if s.gcNeedsCheck() {
		gcRan = true
		if !s.allocCanFail() {
			pin = s.pinTempValues(pin1, pin2, NilValue())
		}
		err = s.gcStepCurValSlow(sv)
		pin.unpin(s)
		if err != nil {
			return strArg{gcRan: true}, err
		}
	} else {
		pin.unpin(s)
	}
	return strArg{str: s.strOf(ls), val: sv, present: true, gcRan: gcRan}, nil
}

type strArg struct {
	str     string
	val     Value
	present bool
	gcRan   bool
}

// resolveStringArgAt converts v (1-based diagnostic argNum) to a Lua string, coercing
// numbers into active stack slot stackSlot (or no slot when < 0) while keeping pin1 and pin2 rooted.
func (s *State) resolveStringArgAt(v Value, argNum, stackSlot int, target errTarget, pin1, pin2 Value) (strArg, error) {
	if v.IsString() {
		return strArg{str: s.strVal(v), val: v, present: true}, nil
	}
	if v.IsNumber() {
		return s.coerceArgStringAt(stackSlot, v, pin1, pin2)
	}
	return strArg{}, s.typeArgErrMode(argNum, "string", v, true, target)
}

// resolveStringArg converts stdlib argument idx to a Lua string, writing coercions back to
// cf.base+idx while keeping pin1 and pin2 rooted across any GC triggered by coercion.
func (s *State) resolveStringArg(v Value, idx int, target errTarget, pin1, pin2 Value) (strArg, error) {
	stackSlot := -1
	if v.IsNumber() {
		if th := s.cur(); th != nil && th.nframe > 0 {
			if cf := &th.framesSlice(s.arena)[th.nframe-1]; cf.kind == frameNative {
				stackSlot = cf.base + idx
			}
		}
	}
	return s.resolveStringArgAt(v, idx+1, stackSlot, target, pin1, pin2)
}

// optStringArg reads optional string argument slot idx (re-reading the live frame stack
// only when reread is true), returning def when missing or nil and delegating value
// resolution to resolveStringArg.
func (s *State) optStringArg(args []Value, idx int, def string, reread bool, pin1, pin2 Value) (strArg, error) {
	if idx < 0 || idx >= len(args) {
		return strArg{str: def}, nil
	}
	v := args[idx]
	if reread {
		v = s.nativeArgSlot(idx, v)
	}
	if v.IsNil() {
		return strArg{str: def}, nil
	}
	return s.resolveStringArg(v, idx, errPushFrame, pin1, pin2)
}

type tempPin struct {
	mark   int
	node   *gcRootNode
	pinned bool
}

func (s *State) pinTempValues(v1, v2, v3 Value) tempPin {
	r1, r2, r3 := gcRefOf(v1), gcRefOf(v2), gcRefOf(v3)
	if r1 == arena.NullRef && r2 == arena.NullRef && r3 == arena.NullRef {
		return tempPin{}
	}
	if mark, ok := s.tryPinTempNoAlloc(r1, r2, r3); ok {
		return tempPin{mark: mark, pinned: true}
	}
	return s.pinTempValuesSlow(v1, v2, v3)
}

//go:noinline
func (s *State) pinTempValuesSlow(v1, v2, v3 Value) tempPin {
	node := &gcRootNode{val: v1, val2: v2, val3: v3, prev: s.gcRoot}
	s.gcRoot = node
	return tempPin{node: node}
}

func (p *tempPin) unpin(s *State) {
	if s.IsClosed() {
		p.pinned = false
		p.node = nil
		return
	}
	if p.pinned {
		p.pinned = false
		s.UnpinTemp(p.mark)
	} else if p.node != nil {
		n := p.node
		p.node = nil
		s.popGCRoot(n)
	}
}

// luaBufBoxState holds the heap-backed temporary memory accounting and optional
// custom-resource buffer owned by a spilled luaL_Buffer UBox userdata (lauxlib.c:474-536).
// Kept separate from stack-allocated luaBufBox so unboxed fast paths stay 0-alloc.
type luaBufBoxState struct {
	temp  tempMemTracker
	ext   arena.ExternalBuf
	freed bool
}

func (bs *luaBufBoxState) freeExt(s *State) {
	if !bs.ext.Active() {
		return
	}
	if s.arena != nil {
		s.arena.FreeExternal(&bs.ext)
	} else {
		bs.ext.FreeDirect()
	}
}

func (bs *luaBufBoxState) free(s *State) {
	bs.freed = true
	bs.freeExt(s)
	if bs.temp.held != 0 {
		bs.temp.release(s)
	}
}

var bufBoxCloseDesc = NativeFunc{
	Name: "__close",
	Fn:   nativeBufBoxClose,
}

func (s *State) freeBufBoxTemp(u *Userdata) {
	u.hdr.Flags |= udFlagBufBoxClosed
	if held := int64(u.dataRef); held != 0 {
		s.mem.SubExternalTemporary(held)
		u.dataRef = 0
	}
}

func (s *State) freeBufBoxUserdata(u *Userdata) {
	if u == nil {
		return
	}
	if u.isBufBox() {
		s.freeBufBoxTemp(u)
		return
	}
	if bs, ok := s.internalUserdataData[*luaBufBoxState](u); ok && bs != nil {
		bs.free(s)
	}
}

func (s *State) isBufBoxCloseVal(v Value) bool {
	idx := s.natives.bufBoxCloseIdx
	return idx != 0 && v.tag == tagStaticNative && v.staticNativeIdx() == uint32(idx)
}

func nativeBufBoxClose(s *State, args []Value) ([]Value, error) {
	if len(args) > 0 && args[0].IsUserdata() {
		s.freeBufBoxUserdata(s.asUserdata(args[0]))
	}
	return nil, nil
}

func asTableOrNil(s *State, v Value) *Table {
	if v.IsTable() {
		return s.asTable(v)
	}
	return nil
}

// getBufBoxMetaSlow handles the cold path of lauxlib.c:519-527 (getBoxMT) when
// registry["_UBOX*"] is absent: interns "_UBOX*", runs registry __index if present,
// and when nil creates the metatable with __gc/__close = boxgc and stores it (honoring
// existing-key fast-set and registry __newindex).
//
//go:noinline
func (s *State) getBufBoxMetaSlow(reg *Table) (*Table, bool, error) {
	ls, err := s.InternKey("_UBOX*")
	if err != nil {
		return nil, false, err
	}
	// Root the interned "_UBOX*" short string across newBufBoxMetaTable and registry
	// writeback so emergency GC under MemoryLimit/MemoryResource cannot sweep keyLS.
	keyPin := s.pinTempValues(StringValue(ls), NilValue(), NilValue())
	defer keyPin.unpin(s)
	if !reg.hasMeta() {
		mt, cerr := s.createBufBoxMetaRaw(reg, ls)
		return mt, false, cerr
	}
	return s.getBufBoxMetaWithMeta(reg, ls)
}

//go:noinline
func (s *State) newBufBoxMetaTable() (*Table, error) {
	mt, err := s.NewTable(0, 2)
	if err != nil {
		return nil, err
	}
	mtPin := s.pinTempValues(TableValue(mt), NilValue(), NilValue())
	defer mtPin.unpin(s)
	closeFn, err := s.staticNative(&bufBoxCloseDesc)
	if err != nil {
		return nil, err
	}
	if err := mt.RawSet(s, StringValue(s.intern.tms[TMGC]), closeFn); err != nil {
		return nil, err
	}
	if err := mt.RawSet(s, StringValue(s.intern.tms[TMClose]), closeFn); err != nil {
		return nil, err
	}
	return mt, nil
}

//go:noinline
func (s *State) createBufBoxMetaRaw(reg *Table, keyLS *LuaString) (*Table, error) {
	mt, err := s.newBufBoxMetaTable()
	if err != nil {
		return nil, err
	}
	pin := s.pinTempValues(TableValue(mt), StringValue(keyLS), NilValue())
	err = reg.RawSet(s, StringValue(keyLS), TableValue(mt))
	pin.unpin(s)
	if err != nil {
		return nil, err
	}
	return mt, nil
}

//go:noinline
func (s *State) getBufBoxMetaWithMeta(reg *Table, keyLS *LuaString) (*Table, bool, error) {
	regVal := TableValue(reg)
	keyVal := StringValue(keyLS)
	th := s.cur()
	onFrame := th != nil && th.nframe > 0 && th.framesSlice(s.arena)[th.nframe-1].kind == frameNative

	// Match auxgetstr / lua_getfield (lapi.c): keep key on the active native frame
	// during __index callbacks so debug.getlocal observes it.
	var keySlot int
	if onFrame {
		var serr error
		keySlot, serr = pushNativeSlot(s, th, keyVal, NilValue())
		if serr != nil {
			return nil, true, serr
		}
	}
	v, err := s.finishGet(regVal, keyVal)
	if onFrame {
		popNativeSlot(s, th, keySlot, NilValue())
	}
	if err != nil {
		return nil, true, err
	}
	if !v.IsNil() {
		return asTableOrNil(s, v), true, nil
	}

	mt, err := s.newBufBoxMetaTable()
	if err != nil {
		return nil, true, err
	}
	mtVal := TableValue(mt)
	// Match lapi.c:859-876 (auxsetstr -> luaV_fastset): attempt an existing-key
	// overwrite first so a rawset performed inside __index is updated in place
	// without pushing [mt, mt, key] or invoking __newindex.
	if _, ok := reg.trySetExistingStr(s, keyLS, mtVal); ok {
		if merr := s.consumeMemErr(); merr != nil {
			return nil, true, merr
		}
		return mt, true, nil
	}
	if !reg.hasMeta() {
		mtPin := s.pinTempValues(mtVal, keyVal, NilValue())
		err = reg.RawSet(s, keyVal, mtVal)
		mtPin.unpin(s)
		if err != nil {
			return nil, true, err
		}
		return mt, true, nil
	}
	if !onFrame {
		mtPin := s.pinTempValues(mtVal, keyVal, NilValue())
		err = s.finishSet(regVal, keyVal, mtVal)
		mtPin.unpin(s)
		if err != nil {
			return nil, true, err
		}
		return mt, true, nil
	}
	// Match lauxlib.c:524-525 (lua_copy + lua_setfield) + lapi.c:859-876 (auxsetstr):
	// keep [mt (to install), mt (value), "_UBOX*" (key)] on the live native frame so
	// __newindex can inspect or replace the to-be-installed metatable slot via debug.setlocal.
	mtSlot := th.top
	if mtSlot+3 > th.stackLen {
		if serr := th.ensureStackWithRoots2(s, mtSlot+3, mtVal, keyVal, nil); serr != nil {
			return nil, true, serr
		}
	}
	st := th.stackSlice(s.arena)
	st[mtSlot] = mtVal
	st[mtSlot+1] = mtVal
	st[mtSlot+2] = keyVal
	th.top = mtSlot + 3
	th.noteStack(th.top)

	err = s.finishSet(regVal, keyVal, mtVal)
	if !s.IsClosed() {
		st = th.stackSlice(s.arena)
		if mtSlot < len(st) {
			mtVal = st[mtSlot]
			if end := min(th.top, min(mtSlot+3, len(st))); mtSlot < end {
				fillNil(st[mtSlot:end])
			}
			if th.top == mtSlot+3 {
				th.top = mtSlot
			}
		}
	}
	if err != nil {
		return nil, true, err
	}
	return asTableOrNil(s, mtVal), true, nil
}

// luaBufBox mirrors PUC-Rio Lua 5.5.1's luaL_Buffer box lifecycle (lauxlib.c:474-681):
//   - ensureSlot lazily reserves a live frameNative slot with a light userdata placeholder
//     (matching luaL_buffinit) right before any Lua callback, error, or GC step can observe it.
//   - grow runs pending GC BEFORE first spill, then replaces the placeholder with a fresh
//     full userdata carrying registry["_UBOX*"] (__gc + __close) and registers it via markTBC
//     (matching newbox + lua_toclose in lauxlib.c:589-594) before accounting newCap.
//   - pushResult pushes resVal at boxSlot+1, runs non-yieldable lua_closeslot (lauxlib.c:640-641),
//     runs post-push GC, re-reads any debug.setlocal mutation, and pops the buffer slots.
//   - fail leaves any live placeholder/UBox TBC slot intact so enclosing pcall/xpcall
//     (yieldably on coroutines), host boundary, or dead-coroutine coroutine.close performs
//     the actual unwind and close (matching ldo.c:813, 968).
type luaBufBox struct {
	state      *luaBufBoxState
	udRef      arena.ObjRef
	bufRef     arena.ObjRef
	bufCap     int
	slot       int
	logicalCap int
	boxGen     uint32
	extraSlots uint8
	hasSlot    bool
	onBox      bool
	tbcArmed   bool
	gcRan      bool
	noScratch  bool
	addVal     bool
	closeUnmod bool
}

func (b *luaBufBox) ensureSlot(s *State) error {
	if b.hasSlot {
		return nil
	}
	return b.ensureSlotSlow(s, NilValue(), NilValue())
}

//go:noinline
func (b *luaBufBox) ensureSlotSlow(s *State, r1, r2 Value) error {
	need := 1 + int(b.extraSlots)
	if th := s.cur(); th != nil && th.nframe > 0 {
		if frames := th.framesSlice(s.arena); frames[th.nframe-1].kind == frameNative {
			if th.top+need > th.stackLen {
				origGen := th.stackGen
				if err := th.ensureStackWithRoots2(s, th.top+need, r1, r2, nil); err != nil {
					return err
				}
				if th.stackGen != origGen {
					b.gcRan = true
				}
			}
			b.slot = th.top
			st := th.stackSlice(s.arena)
			if b.extraSlots > 0 {
				fillNil(st[b.slot : b.slot+int(b.extraSlots)])
			}
			// Match lauxlib.c:679 (luaL_buffinit -> lua_pushlightuserdata(L, B)):
			// place a non-escaping light userdata token in the buffer slot while unboxed.
			st[b.slot+int(b.extraSlots)] = lightUDTokenValue((uint64(th.nframe) << 32) | uint64(b.slot+1))
			th.top = b.slot + need
			th.noteStack(th.top)
			b.hasSlot = true
		}
	}
	return nil
}

func (b *luaBufBox) releaseTemp(s *State) {
	if b.udRef != arena.NullRef {
		s.freeBufBoxTemp(arena.AsSmall[Userdata](s.arena, b.udRef))
	} else if b.state != nil && b.state.temp.held != 0 {
		b.state.temp.release(s)
	}
}

// freeScratchBuf releases only the default-heap transient Arena scratch slot,
// leaving any MemoryResource-owned UBox external buffer intact for TBC close or GC.
func (b *luaBufBox) freeScratchBuf(s *State) {
	if b.bufRef != arena.NullRef {
		if !s.IsClosed() && s.arena != nil {
			s.arena.FreeScratch(b.bufRef)
		}
		b.bufRef = arena.NullRef
		b.bufCap = 0
	}
}

func (b *luaBufBox) freeResBuf(s *State) {
	b.freeScratchBuf(s)
	if b.state != nil {
		b.state.freeExt(s)
	}
}

// tryFastCloseUnmodified handles the common case where the UBox TBC slot still holds
// the unmodified built-in boxgc native with no active debug hooks and safe C call depth,
// matching lua_closeslot / moveresults semantics without pushing a native call frame.
func (b *luaBufBox) tryFastCloseUnmodified(s *State) bool {
	if !b.tbcArmed || !b.hasSlot || s.IsClosed() || s.curCloseSelf() {
		return false
	}
	th := s.cur()
	if th == nil || th.hookMask != 0 || th.inHook || s.nCcalls >= maxCCalls-1 {
		return false
	}
	boxSlot := b.slot + int(b.extraSlots)
	if int(th.tbclist) != boxSlot {
		return false
	}
	st := th.stackSlice(s.arena)
	boxVal := st[boxSlot]
	if !b.closeUnmod {
		tm := s.getTMByObj(boxVal, TMClose)
		if !s.isBufBoxCloseVal(tm) {
			return false
		}
	}
	b.tbcArmed = false
	th.popTBC(s.arena)
	if th.openUpval != arena.NullRef {
		th.closeUpvals(s, boxSlot)
	}
	if boxVal.IsUserdata() {
		s.freeBufBoxUserdata(s.asUserdata(boxVal))
	}
	st[boxSlot] = NilValue()
	return true
}

//go:noinline
func (b *luaBufBox) closeTBCSlotSync(s *State, th *Thread, boxSlot int) error {
	// Match lapi.c:212 (lua_closeslot -> luaF_close(L, level, CLOSEKTOP, 0)):
	// non-yieldable close passing only (box), preserving th.top (resVal at boxSlot+1)
	// and propagating any error raised by __close.
	th.nny++
	closeRes := th.closeAllSyncMode(s, boxSlot, closeOK, NilValue(), closeKeepTop)
	if s.IsClosed() {
		return ErrStateClosed
	}
	th.nny--
	if th.closeSelfPending {
		return errCoroCloseSelf
	}
	if closeRes.hasErr() {
		return s.closeErrToLuaError(closeRes)
	}
	return nil
}

func (b *luaBufBox) release(s *State) {
	b.freeResBuf(s)
	if b.state != nil {
		b.state.free(s)
	}
	if b.hasSlot {
		b.hasSlot = false
		need := 1 + int(b.extraSlots)
		if th := s.cur(); th != nil && !s.IsClosed() && b.slot < th.top && b.slot < th.stackLen {
			end := min(th.top, min(b.slot+need, th.stackLen))
			if b.slot < end {
				fillNil(th.stackSlice(s.arena)[b.slot:end])
			}
			if th.top == b.slot+need {
				th.top = b.slot
			}
		}
	}
}

// fail propagates an error raised while a luaL_Buffer is live without closing an armed
// UBox TBC slot, freeing its MemoryResource external buffer, or popping its frame slots:
// the enclosing pcall/xpcall (yieldably on coroutines), host boundary, or dead-coroutine
// coroutine.close performs the actual unwind and close (matching lauxlib.c + ldo.c:813, 968).
func (b *luaBufBox) fail(s *State, err error) error {
	b.freeScratchBuf(s)
	if !b.tbcArmed && b.state != nil {
		b.state.free(s)
	}
	b.hasSlot = false
	return err
}

func (b *luaBufBox) failBadArg(s *State, argNum int, detail string) error {
	if err := b.ensureSlot(s); err != nil {
		return b.fail(s, err)
	}
	return b.fail(s, s.badArgErr(argNum, detail))
}

func (b *luaBufBox) failStdlib(s *State, err error) error {
	if serr := b.ensureSlot(s); serr != nil {
		return b.fail(s, serr)
	}
	return b.fail(s, s.mapStdlibErr(err))
}

// growScratch maintains a default-heap Arena scratch buffer whose physical capacity b.bufCap
// always covers minNeed (capped to wantCap in the returned slice so callers checking cap(out)
// cannot skip logical growth), migrating cleanly to a Go heap slice and releasing b.bufRef
// when exceeding arena.MaxSmallSize.
func (b *luaBufBox) growScratch(s *State, wantCap, minNeed, curLen int) []byte {
	if b.noScratch || s.memLimit != 0 || s.hasMemResource || b.udRef == arena.NullRef {
		return nil
	}
	if minNeed <= arena.MaxSmallSize {
		if b.bufRef != arena.NullRef {
			if b.bufCap >= minNeed {
				retCap := min(wantCap, b.bufCap)
				if retCap < minNeed {
					retCap = b.bufCap
				}
				return s.arena.Bytes(b.bufRef, b.bufCap)[:curLen:retCap]
			}
			allocSize := max(min(wantCap, arena.MaxSmallSize), minNeed)
			if newRef, newBuf, err := s.arena.AllocScratch(allocSize); err == nil {
				if curLen > 0 {
					copy(newBuf[:curLen], s.arena.Bytes(b.bufRef, b.bufCap)[:curLen])
				}
				s.arena.FreeScratch(b.bufRef)
				b.bufRef = newRef
				b.bufCap = len(newBuf)
				retCap := min(wantCap, b.bufCap)
				if retCap < minNeed {
					retCap = b.bufCap
				}
				return newBuf[:curLen:retCap]
			}
			next := make([]byte, curLen, max(wantCap, minNeed))
			if curLen > 0 {
				copy(next, s.arena.Bytes(b.bufRef, b.bufCap)[:curLen])
			}
			s.arena.FreeScratch(b.bufRef)
			b.bufRef = arena.NullRef
			b.bufCap = 0
			return next
		}
		allocSize := max(min(wantCap, arena.MaxSmallSize), minNeed)
		if newRef, newBuf, err := s.arena.AllocScratch(allocSize); err == nil {
			b.bufRef = newRef
			b.bufCap = len(newBuf)
			retCap := min(wantCap, b.bufCap)
			if retCap < minNeed {
				retCap = b.bufCap
			}
			return newBuf[:0:retCap]
		}
		return nil
	}
	if b.bufRef != arena.NullRef {
		next := make([]byte, curLen, max(wantCap, minNeed))
		if curLen > 0 {
			copy(next, s.arena.Bytes(b.bufRef, b.bufCap)[:curLen])
		}
		s.arena.FreeScratch(b.bufRef)
		b.bufRef = arena.NullRef
		b.bufCap = 0
		return next
	}
	return nil
}

// nonClosableTempErr mirrors lfunc.c:127-135 (checkclosemth -> luaG_runerror):
// from a C/native frame (!isLua(L->ci)), luaG_runerror emits the exact message
// without prepending an outer Lua src:line: prefix.
//
//go:noinline
func (s *State) nonClosableTempErr() error {
	const msg = "variable '(C temporary)' got a non-closable value"
	ls, err := s.InternKey(msg)
	if err != nil {
		return err
	}
	return &LuaError{Val: StringValue(ls)}
}

// exposeAddValSlot places addVal above the UBox slot (matching lauxlib.c:591-594, 667)
// before propagating a lua_toclose or resizebox error from luaL_addvalue.
//
//go:noinline
func (b *luaBufBox) exposeAddValSlot(s *State, addVal Value) {
	if !b.addVal || !b.hasSlot || s.IsClosed() {
		return
	}
	th := s.cur()
	if th == nil {
		return
	}
	boxSlot := b.slot + int(b.extraSlots)
	// Never overwrite a newer occupied slot (e.g. CloseScope.ToClose or a second Buffer) above boxSlot.
	if th.top > boxSlot+1 {
		return
	}
	if boxSlot+2 > th.stackLen {
		if err := th.ensureStackWithRoots2(s, boxSlot+2, addVal, NilValue(), nil); err != nil {
			return
		}
	}
	st := th.stackSlice(s.arena)
	st[boxSlot+1] = addVal
	if th.top < boxSlot+2 {
		th.top = boxSlot + 2
		th.noteStack(th.top)
	}
}

//go:noinline
func (b *luaBufBox) popAddValSlot(s *State) {
	if s.IsClosed() {
		return
	}
	th := s.cur()
	if th == nil {
		return
	}
	boxSlot := b.slot + int(b.extraSlots)
	if th.top == boxSlot+2 {
		st := th.stackSlice(s.arena)
		if boxSlot+1 < len(st) {
			st[boxSlot+1] = NilValue()
		}
		th.top = boxSlot + 1
	}
}

// grow accounts a logical luaL_Buffer growth to newCap bytes while rooting r1 and r2.
// On first box creation (lauxlib.c:589-594), any pending GC runs BEFORE allocating the
// UBox full userdata (with registry["_UBOX*"] __gc/__close + markTBC) and accounting
// newCap. Box storage is tracked as external temporary memory (matching lauxlib.c:484-500
// resizebox calling allocf directly without an emergency-GC retry): every growth enforces
// MemoryLimit without advancing Collector GC debt ahead of pushResult.
func (b *luaBufBox) grow(s *State, newCap, curLen int, r1, r2 Value) ([]byte, error) {
	return b.growMin(s, newCap, newCap, curLen, r1, r2)
}

func (b *luaBufBox) growAddValue(s *State, newCap, curLen int, r1, addVal Value) ([]byte, error) {
	b.addVal = true
	nb, err := b.growMin(s, newCap, newCap, curLen, r1, addVal)
	b.addVal = false
	return nb, err
}

func (b *luaBufBox) growMin(s *State, newCap, minNeed, curLen int, r1, r2 Value) ([]byte, error) {
	addValOnStack := false
	if !b.onBox {
		if !b.hasSlot {
			if s.gcNeedsCheck() {
				if err := b.ensureSlotSlow(s, r1, r2); err != nil {
					return nil, err
				}
			} else if th := s.cur(); th != nil && th.nframe > 0 {
				if frames := th.framesSlice(s.arena); frames[th.nframe-1].kind == frameNative {
					need := 1 + int(b.extraSlots)
					if th.top+need > th.stackLen {
						origGen := th.stackGen
						if err := th.ensureStackWithRoots2(s, th.top+need, r1, r2, nil); err != nil {
							return nil, err
						}
						if th.stackGen != origGen {
							b.gcRan = true
						}
					}
					b.slot = th.top
					st := th.stackSlice(s.arena)
					if b.extraSlots > 0 {
						fillNil(st[b.slot : b.slot+int(b.extraSlots)])
					}
					st[b.slot+int(b.extraSlots)] = lightUDTokenValue((uint64(th.nframe) << 32) | uint64(b.slot+1))
					th.top = b.slot + need
					th.noteStack(th.top)
					b.hasSlot = true
				}
			}
		}
		if s.gcNeedsCheck() {
			if b.addVal && b.hasSlot {
				th := s.cur()
				th.stackSlice(s.arena)[b.slot+int(b.extraSlots)] = r2
			}
			if err := s.gcStepCurRootsSlow(r1, r2, NilValue()); err != nil {
				return nil, err
			}
			b.gcRan = true
		}
		if b.hasSlot {
			var (
				udVal    Value
				u        *Userdata
				udRef    arena.ObjRef
				boxState *luaBufBoxState
				err      error
				pin      tempPin
				havePin  bool
			)
			if !s.allocCanFail() {
				var ref arena.ObjRef
				ref, err = s.collector.Alloc(int(unsafe.Sizeof(Userdata{})), gcKindUserdata)
				if err != nil {
					if b.addVal {
						s.cur().stackSlice(s.arena)[b.slot+int(b.extraSlots)] = r2
					}
					return nil, s.memError()
				}
				u = arena.AsSmall[Userdata](s.arena, ref)
				u.self = ref
				u.hdr.Flags |= udFlagInternal | udFlagBufBox
				udVal = userdataValue(u)
				udRef = ref
			} else if !s.hasMemResource {
				pin = s.pinTempValues(r1, r2, NilValue())
				havePin = true
				udVal, err = s.NewUserdata(nil, 0)
				if err != nil {
					pin.unpin(s)
					if b.addVal {
						s.cur().stackSlice(s.arena)[b.slot+int(b.extraSlots)] = r2
					}
					return nil, err
				}
				u = s.asUserdata(udVal)
				u.hdr.Flags |= udFlagInternal | udFlagBufBox
				udRef = u.self
			} else {
				pin = s.pinTempValues(r1, r2, NilValue())
				havePin = true
				bs := &luaBufBoxState{temp: tempMemTracker{external: true}}
				udVal, err = s.NewUserdata(bs, 0)
				if err != nil {
					pin.unpin(s)
					if b.addVal {
						s.cur().stackSlice(s.arena)[b.slot+int(b.extraSlots)] = r2
					}
					return nil, err
				}
				u = s.asUserdata(udVal)
				u.hdr.Flags |= udFlagInternal
				boxState = bs
			}
			gen := s.nextBufBoxGen()
			u.boxGen = gen
			th := s.cur()
			boxSlot := b.slot + int(b.extraSlots)
			reg := s.registry()
			var mt *Table
			if ls, _ := s.intern.findShort("_UBOX*", true); ls != nil {
				if v := reg.RawGetStr(s, ls); !v.IsNil() {
					mt = asTableOrNil(s, v)
					th.stackSlice(s.arena)[boxSlot] = udVal
					goto haveMeta
				}
			}
			// Cold path: _UBOX* absent from registry; pin r1/r2 before getBufBoxMetaSlow
			// because table allocation or registry __index/__newindex may trigger GC.
			if !havePin {
				pin = s.pinTempValues(r1, r2, NilValue())
				havePin = true
			}
			{
				origStackGen := th.stackGen
				if b.addVal {
					// Match lauxlib.c:589-592 (luaL_addvalue -> prepbuffsize(B, len, -2)):
					// keep [addVal, UBox] on the active native frame across getBoxMT.
					if boxSlot+2 > th.stackLen {
						if serr := th.ensureStackWithRoots2(s, boxSlot+2, udVal, r2, nil); serr != nil {
							pin.unpin(s)
							return nil, serr
						}
					}
					st := th.stackSlice(s.arena)
					st[boxSlot] = r2
					st[boxSlot+1] = udVal
					th.top = boxSlot + 2
					th.noteStack(th.top)
					addValOnStack = true
				} else {
					th.stackSlice(s.arena)[boxSlot] = udVal
				}
				var ranMeta bool
				mt, ranMeta, err = s.getBufBoxMetaSlow(reg)
				s.clearGCCheckArmed()
				if ranMeta || th.stackGen != origStackGen {
					b.gcRan = true
				}
				if err != nil {
					pin.unpin(s)
					return nil, err
				}
				if addValOnStack {
					// Match lauxlib.c:591 (lua_insert(L, -2)): place UBox at boxSlot and
					// keep addVal at boxSlot+1 through lua_toclose and resizebox.
					st := th.stackSlice(s.arena)
					liveAddVal := st[boxSlot]
					st[boxSlot] = udVal
					st[boxSlot+1] = liveAddVal
				}
			}
		haveMeta:
			if mt != nil {
				s.attachUserdataMeta(u, mt)
			}
			err = s.consumeMemErr()
			pin.unpin(s)
			if err != nil {
				if !addValOnStack {
					b.exposeAddValSlot(s, r2)
				}
				return nil, err
			}
			if boxSlot <= int(th.tbclist) {
				if !addValOnStack {
					b.exposeAddValSlot(s, r2)
				}
				return nil, fmt.Errorf("to-be-closed variable index out of order")
			}
			if mt == nil {
				if !addValOnStack {
					b.exposeAddValSlot(s, r2)
				}
				return nil, s.nonClosableTempErr()
			}
			closeTM := s.getTM(mt, TMClose)
			if closeTM.IsNil() {
				if !addValOnStack {
					b.exposeAddValSlot(s, r2)
				}
				return nil, s.nonClosableTempErr()
			}
			th.linkTBC(s.arena, boxSlot)
			b.udRef = udRef
			b.state = boxState
			b.boxGen = gen
			b.tbcArmed = true
			b.closeUnmod = b.noScratch && s.isBufBoxCloseVal(closeTM)
		} else {
			b.state = &luaBufBoxState{temp: tempMemTracker{external: true}}
		}
		b.onBox = true
	}
	if b.udRef != arena.NullRef {
		u := arena.AsSmall[Userdata](s.arena, b.udRef)
		held := int64(u.dataRef)
		delta := int64(newCap) - held
		if s.hasMemResource {
			if s.memLimit > 0 {
				metaCost, ok := s.goRefs.AllocCost()
				if !ok {
					if !addValOnStack {
						b.exposeAddValSlot(s, r2)
					}
					return nil, s.memError()
				}
				need := metaCost
				if delta > 0 {
					need += delta
				}
				if need > 0 {
					var rootBuf [2]Value
					var roots []Value
					if r1.IsGCObject() {
						rootBuf[0] = r1
						roots = rootBuf[:1]
					}
					if r2.IsGCObject() {
						rootBuf[len(roots)] = r2
						roots = rootBuf[:len(roots)+1]
					}
					if err := s.checkMemWithRoots(need, roots); err != nil {
						if !addValOnStack {
							b.exposeAddValSlot(s, r2)
						}
						return nil, err
					}
					if s.IsClosed() {
						return nil, ErrStateClosed
					}
				}
			}
			// Keep r1/r2 rooted across s.goRefs.Alloc in case its slow path still triggers
			// an emergency GC (e.g. after a finalizer changed MemoryLimit or GoRefs grew).
			pin := s.pinTempValues(r1, r2, NilValue())
			bs := &luaBufBoxState{temp: tempMemTracker{external: true}}
			nextBuf, err := s.arena.ReallocExternal(&bs.ext, newCap, 0)
			if err != nil {
				pin.unpin(s)
				if !addValOnStack {
					b.exposeAddValSlot(s, r2)
				}
				return nil, s.memError()
			}
			h, herr := s.goRefs.Alloc(bs)
			pin.unpin(s)
			if herr != nil {
				bs.freeExt(s)
				if !addValOnStack {
					b.exposeAddValSlot(s, r2)
				}
				return nil, s.memError()
			}
			if s.IsClosed() {
				bs.freeExt(s)
				return nil, ErrStateClosed
			}
			bs.temp.held = held
			if !bs.temp.setNoGC(s, int64(newCap)) {
				s.goRefs.Free(h)
				bs.freeExt(s)
				if !addValOnStack {
					b.exposeAddValSlot(s, r2)
				}
				return nil, s.memError()
			}
			u = arena.AsSmall[Userdata](s.arena, b.udRef)
			var out []byte
			if b.bufRef != arena.NullRef {
				if curLen > 0 {
					copy(nextBuf[:curLen], s.arena.Bytes(b.bufRef, b.bufCap)[:curLen])
				}
				b.freeScratchBuf(s)
				out = nextBuf[:curLen:newCap]
			} else {
				out = nextBuf[:0:newCap]
			}
			u.hdr.Flags &^= udFlagBufBox
			u.dataRef = h
			b.udRef = arena.NullRef
			b.state = bs
			b.logicalCap = newCap
			if addValOnStack {
				b.popAddValSlot(s)
			}
			return out, nil
		}
		if delta > 0 {
			if s.memLimit > 0 {
				var rootBuf [2]Value
				var roots []Value
				if r1.IsGCObject() {
					rootBuf[0] = r1
					roots = rootBuf[:1]
				}
				if r2.IsGCObject() {
					rootBuf[len(roots)] = r2
					roots = rootBuf[:len(roots)+1]
				}
				if err := s.checkMemWithRoots(delta, roots); err != nil {
					if !addValOnStack {
						b.exposeAddValSlot(s, r2)
					}
					return nil, err
				}
				u = arena.AsSmall[Userdata](s.arena, b.udRef)
			}
			s.mem.AddExternalTemporaryUnchecked(delta)
			u.dataRef = arena.GoHandle(newCap)
		} else if delta < 0 {
			s.mem.SubExternalTemporary(-delta)
			u.dataRef = arena.GoHandle(newCap)
		}
		b.logicalCap = newCap
		if addValOnStack {
			b.popAddValSlot(s)
		}
		return b.growScratch(s, newCap, minNeed, curLen), nil
	}
	bs := b.state
	var rootBuf [2]Value
	var roots []Value
	if r1.IsGCObject() {
		rootBuf[0] = r1
		roots = rootBuf[:1]
	}
	if r2.IsGCObject() {
		rootBuf[len(roots)] = r2
		roots = rootBuf[:len(roots)+1]
	}
	prevHeld := bs.temp.held
	if err := bs.temp.setWithRoots(s, int64(newCap), roots); err != nil {
		if !addValOnStack {
			b.exposeAddValSlot(s, r2)
		}
		return nil, err
	}
	var out []byte
	if s.hasMemResource || bs.ext.Active() {
		wasActive := bs.ext.Active()
		nextBuf, err := s.arena.ReallocExternal(&bs.ext, newCap, curLen)
		if err != nil {
			bs.temp.setNoGC(s, prevHeld)
			if !addValOnStack {
				b.exposeAddValSlot(s, r2)
			}
			return nil, s.memError()
		}
		if wasActive {
			out = nextBuf[:curLen:newCap]
		} else {
			out = nextBuf[:0:newCap]
		}
	}
	b.logicalCap = newCap
	if addValOnStack {
		b.popAddValSlot(s)
	}
	return out, nil
}

// prepare mirrors lauxlib.c:577-600 (prepbuffsize): fast-returns (nil, nil) when
// remaining logical capacity (starting at LUAL_BUFFERSIZE = 1024 B stack space) covers
// extra without checking MemoryLimit on unboxed scratch reservations; otherwise expands
// using Lua 5.5.1's NextBufferSize (1.5x growth and +1 NUL) and returns any resource-backed
// working buffer produced by grow.
func (b *luaBufBox) prepare(s *State, curLen, extra int, r1, r2 Value) ([]byte, error) {
	if extra <= 0 {
		return nil, nil
	}
	capNow := b.logicalCap
	if capNow == 0 {
		capNow = luastdlib.LuaBufferSize
	}
	if capNow-curLen >= extra {
		if b.bufRef != arena.NullRef && curLen+extra > b.bufCap {
			if s.hasMemResource {
				return b.growMin(s, capNow, curLen+extra, curLen, r1, r2)
			}
			return b.growScratch(s, capNow, curLen+extra, curLen), nil
		}
		return nil, nil
	}
	nextCap, ok := luastdlib.NextBufferSize(capNow, curLen, extra, maxLuaStringLen)
	if !ok {
		return nil, fmt.Errorf("resulting string too large")
	}
	return b.growMin(s, nextCap, curLen+extra, curLen, r1, r2)
}

// prepareAddValue mirrors lauxlib.c:663-671 (luaL_addvalue -> prepbuffsize(B, len, -2)),
// exposing addVal below the new UBox on the active native frame if registry metamethods run.
func (b *luaBufBox) prepareAddValue(s *State, curLen, extra int, r1, addVal Value) ([]byte, error) {
	b.addVal = true
	nb, err := b.prepare(s, curLen, extra, r1, addVal)
	b.addVal = false
	return nb, err
}

// prepareStepwise mirrors repeated luaL_addchar calls (lauxlib.h:201-203) over a
// contiguous run of addLen bytes (used by string.format literal runs and %q), stepping
// logicalCap along Lua 5.5.1's exact 1.5x sequence (1024 -> 1536 -> 2304 -> ...) so
// boxed buffer accounting and growth boundaries match C Lua 5.5.1 byte for byte.
func (b *luaBufBox) prepareStepwise(s *State, curLen, addLen int, r1, r2 Value) ([]byte, error) {
	if addLen <= 0 {
		return nil, nil
	}
	capNow := b.logicalCap
	if capNow == 0 {
		capNow = luastdlib.LuaBufferSize
	}
	if capNow-curLen >= addLen {
		if b.bufRef != arena.NullRef && curLen+addLen > b.bufCap {
			if s.hasMemResource {
				return b.growMin(s, capNow, curLen+addLen, curLen, r1, r2)
			}
			return b.growScratch(s, capNow, curLen+addLen, curLen), nil
		}
		return nil, nil
	}
	if int64(addLen) > int64(maxLuaStringLen)-int64(curLen) {
		return nil, fmt.Errorf("resulting string too large")
	}
	target := curLen + addLen
	hadExt := b.bufRef != arena.NullRef || (b.state != nil && b.state.ext.Active())
	copyLen := 0
	if hadExt {
		copyLen = curLen
	}
	var out []byte
	for capNow < target {
		nextCap, ok := luastdlib.NextBufferSize(capNow, capNow, 1, maxLuaStringLen)
		if !ok {
			return nil, fmt.Errorf("resulting string too large")
		}
		nb, err := b.growMin(s, nextCap, target, copyLen, r1, r2)
		if err != nil {
			return nil, err
		}
		if nb != nil {
			out = nb
		}
		capNow = nextCap
	}
	if !hadExt && out != nil {
		out = out[:0:cap(out)]
	}
	return out, nil
}

// initSize mirrors lauxlib.c:683-686 (luaL_buffinitsize): expands into a boxed buffer
// using NextBufferSize when size exceeds LUAL_BUFFERSIZE, and leaves unboxed sizes
// (<= LUAL_BUFFERSIZE) to final string interning so stack-backed buffers never suffer
// spurious pre-allocation rejections. Returns the backing working slice when a custom
// MemoryResource allocated the box (nil on the default-heap / unboxed path).
func (b *luaBufBox) initSize(s *State, size int64, r1, r2 Value) ([]byte, error) {
	if size > int64(luastdlib.LuaBufferSize) {
		if size > int64(maxLuaStringLen) {
			return nil, fmt.Errorf("resulting string too large")
		}
		return b.prepare(s, 0, int(size), r1, r2)
	}
	return nil, nil
}

// pushResult delivers the interned result string across luaL_pushresult's post-push
// GC check (unboxed: lua_pushlstring -> luaC_checkGC; boxed: lua_gc(LUA_GCSTEP, len))
// on the active native frame slot, re-reads any debug.setlocal mutation, and releases
// the buffer slot. Fast path is a single inline check when no slot is open and GC is not due.
func (b *luaBufBox) pushResult(s *State, resVal Value) (Value, error) {
	if b.bufRef != arena.NullRef || (b.state != nil && b.state.ext.Active()) {
		b.freeResBuf(s)
	}
	if !b.hasSlot && !s.gcNeedsCheck() {
		return resVal, nil
	}
	return b.pushResultSlow(s, resVal)
}

func pushNativeSlot(s *State, th *Thread, val, r1 Value) (int, error) {
	slot := th.top
	if slot >= th.stackLen {
		if err := th.ensureStackWithRoots2(s, slot+1, val, r1, nil); err != nil {
			return 0, err
		}
	}
	th.stackSlice(s.arena)[slot] = val
	th.top = slot + 1
	th.noteStack(th.top)
	return slot, nil
}

func (s *State) runNativeSlotGC(r1 Value, forceStep bool) error {
	if forceStep {
		s.collector.StepIfDue()
		if s.finishDeferredClose() {
			return ErrStateClosed
		}
		s.clearGCCheckArmed()
		if s.curCloseSelf() {
			return errCoroCloseSelf
		}
		return nil
	}
	if r1.IsNil() {
		err := s.gcStepAtCurSlow()
		s.clearGCCheckArmed()
		return err
	}
	return s.gcStepCurValSlow(r1)
}

func popNativeSlot(s *State, th *Thread, slot int, fallback Value) Value {
	if th == nil || s.IsClosed() {
		return fallback
	}
	st := th.stackSlice(s.arena)
	if slot >= len(st) {
		return fallback
	}
	v := st[slot]
	if slot < th.top {
		st[slot] = NilValue()
		th.top = slot
	}
	return v
}

//go:noinline
func (b *luaBufBox) pushResultSlow(s *State, resVal Value) (Value, error) {
	if b.onBox {
		if resVal.IsString() && s.collector != nil {
			// Match lauxlib.c:640-642 (lua_pushexternalstring + lua_gc(LUA_GCSTEP, len)):
			// exclude Arena slab-class rounding slack from GC pacing debt so boxed buffers
			// cross GC thresholds at the logical string size rather than a rounded slab class.
			if ls := s.asString(resVal); !ls.IsExternal() && int(ls.Len) > maxShortStringLen {
				total := luaStringHeaderSize + int(ls.Len)
				if _, slotBytes := arena.SizeClassFor(total); slotBytes > total {
					s.collector.AdjustDebt(-int64(slotBytes - total))
				}
			}
		}
		// lua_pushexternalstring does not run luaC_checkGC before lua_closeslot; the
		// explicit post-close lua_gc(LUA_GCSTEP, len) runs below.
		s.clearGCCheckArmed()
	}

	th := s.cur()
	hasNativeFrame := b.hasSlot && th != nil && th.nframe > 0 && th.framesSlice(s.arena)[th.nframe-1].kind == frameNative
	hasResSlot := false
	resSlot := 0

	if b.tbcArmed {
		if !b.tryFastCloseUnmodified(s) {
			if hasNativeFrame && !s.IsClosed() && !th.closeSelfPending {
				boxSlot := b.slot + int(b.extraSlots)
				if int(th.tbclist) == boxSlot {
					// Match lauxlib.c:640-641: push resVal onto the active frame stack
					// at boxSlot+1 BEFORE non-yieldable lua_closeslot so __close sees
					// and can mutate the result slot via debug.getlocal/setlocal.
					var serr error
					resSlot, serr = pushNativeSlot(s, th, resVal, NilValue())
					if serr != nil {
						return NilValue(), b.fail(s, serr)
					}
					hasResSlot = true
					b.tbcArmed = false
					if err := b.closeTBCSlotSync(s, th, boxSlot); err != nil {
						return NilValue(), b.fail(s, err)
					}
					st := th.stackSlice(s.arena)
					if boxSlot < len(st) {
						st[boxSlot] = NilValue()
					}
				} else {
					b.tbcArmed = false
				}
			} else {
				b.tbcArmed = false
			}
		}
	}

	var err error
	if s.gcNeedsCheck() {
		if !b.hasSlot {
			if err = b.ensureSlotSlow(s, resVal, NilValue()); err != nil {
				return NilValue(), b.fail(s, err)
			}
			th = s.cur()
			hasNativeFrame = b.hasSlot && th != nil && th.nframe > 0 && th.framesSlice(s.arena)[th.nframe-1].kind == frameNative
		}
		if hasNativeFrame {
			if !hasResSlot {
				resSlot, err = pushNativeSlot(s, th, resVal, NilValue())
				if err != nil {
					return NilValue(), b.fail(s, err)
				}
				hasResSlot = true
			}
			err = s.runNativeSlotGC(NilValue(), b.onBox)
		} else {
			resVal, err = s.gcStepOnNativeSlot(resVal, NilValue(), b.onBox)
			s.clearGCCheckArmed()
		}
	}

	if hasResSlot {
		resVal = popNativeSlot(s, th, resSlot, resVal)
	}
	b.release(s)
	if err != nil {
		return NilValue(), err
	}
	return resVal, nil
}

// finishValue releases Temporary box accounting, interns out while any custom-resource
// working buffer stays live, releases that resource buffer, and delivers the result via pushResult.
func (b *luaBufBox) finishValue(s *State, out string) (Value, error) {
	b.releaseTemp(s)
	ls, err := s.Intern(out)
	b.freeResBuf(s)
	if err != nil {
		return NilValue(), b.fail(s, err)
	}
	return b.pushResult(s, StringValue(ls))
}

// finishBytes releases Temporary box accounting, interns out without copying to a Go string,
// and delivers the result Value via pushResult. Safe because State.Intern copies bytes into
// the noscan Arena without retaining the Go backing pointer.
func (b *luaBufBox) finishBytes(s *State, out []byte) (Value, error) {
	var outStr string
	if len(out) > 0 {
		outStr = unsafe.String(unsafe.SliceData(out), len(out))
	}
	return b.finishValue(s, outStr)
}

// gcStepOnNativeSlot pushes val onto the active frameNative's VM stack slot (growing
// the stack with val and r1 rooted if needed), runs either an explicit boxed step
// (forceStep=true -> Collector.StepIfDue, ignoring user stop) or a regular GC step
// (forceStep=false -> gcStepAtCurSlow/gcStepCurValSlow), re-reads the slot after GC
// in case a __gc finalizer replaced it via debug.setlocal, and pops the slot.
// Only called on the slow path when GC is actually due (zero hot-path overhead).
//
//go:noinline
func (s *State) gcStepOnNativeSlot(val, r1 Value, forceStep bool) (Value, error) {
	if th := s.cur(); th != nil && th.nframe > 0 {
		if frames := th.framesSlice(s.arena); frames[th.nframe-1].kind == frameNative {
			slot, err := pushNativeSlot(s, th, val, r1)
			if err != nil {
				return NilValue(), err
			}
			err = s.runNativeSlotGC(r1, forceStep)
			nv := popNativeSlot(s, th, slot, val)
			if err != nil {
				return NilValue(), err
			}
			return nv, nil
		}
	}
	if forceStep {
		pin := s.pinTempValues(val, NilValue(), NilValue())
		s.collector.StepIfDue()
		if s.finishDeferredClose() {
			return NilValue(), ErrStateClosed
		}
		pin.unpin(s)
		s.clearGCCheckArmed()
		if s.curCloseSelf() {
			return NilValue(), errCoroCloseSelf
		}
		return val, nil
	}
	var err error
	if r1.IsNil() {
		err = s.gcStepCurValSlow(val)
	} else {
		err = s.gcStepCurRootsSlow(val, r1, NilValue())
	}
	if err != nil {
		return NilValue(), err
	}
	return val, nil
}

// gcStepCoercedStr runs a pending GC check with ls pushed onto the active native
// frame's VM stack (matching lapi.c:415-435 lua_tolstring) while keeping r1 rooted,
// and re-reads the stack slot after GC in case a __gc finalizer replaced it via
// debug.setlocal. Only called when s.collector.NeedsStep() is true.
//
//go:noinline
func (s *State) gcStepCoercedStr(ls *LuaString, r1 Value) (string, Value, error) {
	sv := StringValue(ls)
	nv, err := s.gcStepOnNativeSlot(sv, r1, false)
	if err != nil {
		return "", NilValue(), err
	}
	if nv != sv {
		if nv.IsString() {
			return s.strVal(nv), nv, nil
		}
		return s.FormatValue(nv), nv, nil
	}
	return s.strOf(ls), sv, nil
}

// coerceValStringRooted converts a non-slot numeric Lua value (such as a numeric
// reader piece, gsub callback/table/position result, or table.concat element) to a
// Lua string via internNumberKey and runs luaC_checkGC on the active native stack slot
// while rooting r1, returning the post-GC string, its Value root, and whether GC ran.
func (s *State) coerceValStringRooted(v, r1 Value) (string, Value, bool, error) {
	ls, err := s.internNumberKey(v)
	if err != nil {
		return "", NilValue(), false, err
	}
	if s.collector != nil && s.collector.NeedsStep() {
		str, nv, serr := s.gcStepCoercedStr(ls, r1)
		if serr != nil {
			return "", NilValue(), true, serr
		}
		return str, nv, true, nil
	}
	return s.strOf(ls), StringValue(ls), false, nil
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
// and drains all newly separated __gc finalizers synchronously on the VM thread (matching LUA_GCCOLLECT).
// Returns ErrStateClosed if s is closed, or ErrGCStopped if called while internally stopped.
func (s *State) CollectFull() error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	if !s.collector.Full(false) {
		return ErrGCStopped
	}
	if s.finishDeferredClose() {
		return ErrStateClosed
	}
	s.clearGCCheckArmed()
	if s.curCloseSelf() {
		return errCoroCloseSelf
	}
	s.compactOpenFiles()
	if s.arena != nil {
		s.arena.TrimIdle()
	}
	return nil
}

// StopGC pauses automatic garbage collection steps (matching LUA_GCSTOP).
// Returns ErrStateClosed if s is closed, or ErrGCStopped if called while internally stopped.
func (s *State) StopGC() error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	return s.collector.Stop()
}

// RestartGC resumes automatic garbage collection steps and resets pacing debt to 0
// (matching LUA_GCRESTART). Returns ErrStateClosed if s is closed, or ErrGCStopped if
// called while internally stopped.
func (s *State) RestartGC() error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	if err := s.collector.Restart(); err != nil {
		return err
	}
	s.clearGCCheckArmed()
	return nil
}

// GCIsRunning reports whether automatic garbage collection is running (matching LUA_GCISRUNNING).
// Returns ErrStateClosed if s is closed, or ErrGCStopped if called while internally stopped.
func (s *State) GCIsRunning() (bool, error) {
	if s.IsClosed() {
		return false, ErrStateClosed
	}
	if s.collector.IsInternallyStopped() {
		return false, ErrGCStopped
	}
	return s.collector.IsRunning(), nil
}

// StepGC performs an explicit garbage collection step (matching LUA_GCSTEP):
//   - stepBytes <= 0 forces one basic step immediately;
//   - stepBytes > 0 advances GC debt by stepBytes and runs one basic step only when debt
//     reaches the pacing threshold.
//
// Returns true iff GC work ran and ended a collection cycle in pause state, preserving the
// collector's stopped/running state. Returns ErrStateClosed if s is closed, or ErrGCStopped
// if called while internally stopped.
func (s *State) StepGC(stepBytes int64) (bool, error) {
	if s.IsClosed() {
		return false, ErrStateClosed
	}
	finished, err := s.collector.StepBytes(stepBytes)
	if s.finishDeferredClose() {
		return false, ErrStateClosed
	}
	if err != nil {
		return false, err
	}
	s.clearGCCheckArmed()
	if s.curCloseSelf() {
		return false, errCoroCloseSelf
	}
	return finished, nil
}

// GCMode returns the State's active public GC mode (GCIncremental or GCGenerational).
// Returns GCIncremental if s is closed.
func (s *State) GCMode() GCMode {
	if s.IsClosed() || s.collector.Mode() == arena.ModeIncremental {
		return GCIncremental
	}
	return GCGenerational
}

// SetGCMode switches the State's GC mode to mode (matching LUA_GCINC / LUA_GCGEN) and
// returns the previous public mode. Returns ErrStateClosed if s is closed, ErrGCStopped
// if called while internally stopped, or an error if mode is invalid.
func (s *State) SetGCMode(mode GCMode) (GCMode, error) {
	if s.IsClosed() {
		return 0, ErrStateClosed
	}
	var target arena.GCMode
	switch mode {
	case GCIncremental:
		target = arena.ModeIncremental
	case GCGenerational:
		target = arena.ModeGenMinor
	default:
		return 0, fmt.Errorf("moelua: invalid GC mode %d", mode)
	}
	prevArena, err := s.collector.SetMode(target)
	if s.finishDeferredClose() {
		return 0, ErrStateClosed
	}
	if err != nil {
		return 0, err
	}
	s.clearGCCheckArmed()
	prev := GCIncremental
	if prevArena != arena.ModeIncremental {
		prev = GCGenerational
	}
	if s.curCloseSelf() {
		return prev, errCoroCloseSelf
	}
	return prev, nil
}

func (s *State) gcParam(param GCParam, value int, update bool) (int, error) {
	if s.IsClosed() {
		return 0, ErrStateClosed
	}
	if int(param) >= len(gcParamNames) {
		return 0, fmt.Errorf("moelua: invalid GC parameter %d", param)
	}
	if update && value < 0 {
		return 0, fmt.Errorf("moelua: GC parameter %s value must be non-negative (got %d)", param, value)
	}
	prev, err := s.collector.SetParam(int(param), uint64(value), update)
	if err != nil {
		return 0, err
	}
	return int(prev), nil
}

// GCParam returns the current decoded value of GC parameter param (matching LUA_GCPARAM query).
// Returns ErrStateClosed if s is closed, ErrGCStopped if internally stopped, or an error if param is invalid.
func (s *State) GCParam(param GCParam) (int, error) {
	return s.gcParam(param, 0, false)
}

// SetGCParam updates GC parameter param to value (encoded via Lua 5.5 luaO_codeparam) and
// returns the previous decoded value (matching LUA_GCPARAM update).
// Returns ErrStateClosed if s is closed, ErrGCStopped if internally stopped, or an error
// if param is invalid or value is negative.
func (s *State) SetGCParam(param GCParam, value int) (int, error) {
	return s.gcParam(param, value, true)
}

// GCCount returns Lua-visible GC-tracked allocated bytes (Live + GC-tracked Temporary,
// excluding internal Arena/VM metadata and external luaL_Buffer scratch boxes), matching
// PUC-Rio lua_gc(LUA_GCCOUNT/LUA_GCCOUNTB) and collectgarbage("count") * 1024.
// Returns ErrStateClosed if s is closed, or ErrGCStopped if called while internally stopped.
func (s *State) GCCount() (int64, error) {
	if s.IsClosed() {
		return 0, ErrStateClosed
	}
	if s.collector.IsInternallyStopped() {
		return 0, ErrGCStopped
	}
	return s.mem.GCBytes(), nil
}

type gcRootNode struct {
	val, val2, val3 Value
	vals            []Value
	prev            *gcRootNode
}

func (s *State) popGCRoot(node *gcRootNode) {
	s.gcRoot = node.prev
	node.val = NilValue()
	node.val2 = NilValue()
	node.val3 = NilValue()
	node.vals = nil
	node.prev = nil
}

// collectEmergency runs an emergency GC pass under memory-limit pressure without invoking __gc finalizers.
func (s *State) collectEmergency() {
	s.runEmergencyGC(nil)
}

func (s *State) runEmergencyGC(markExtra func(*arena.Collector)) {
	if s.collector == nil {
		return
	}
	s.clearGCCheckArmed()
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
	if s.closing {
		// Reentrant Close() while an outer State.Close() owns teardown:
		// drain remaining pending finalizers in LIFO order if inside FreeAll()'s finalizer
		// loop (preserving Raw() visibility until outer Close finishes); otherwise return
		// immediately so only the outermost Close() performs final release once.
		if s.collector.IsClosing() && s.collector.InFinalizer() {
			s.collector.FreeAll()
		}
		return
	}
	if s.collector.InFinalizer() {
		// Close() called from inside a normal-GC __gc finalizer (not an outer Close()):
		// keep active call frames and Arena live while unwinding out of the finalizer,
		// and let finishDeferredClose() run the full close sequence (main-thread <close>,
		// remaining __gc finalizers LIFO, open files, Arena release) once InFinalizer() ends.
		s.closing = true
		s.closeDeferred = true
		return
	}
	s.finishClose()
}

// finishClose runs Lua 5.5.1's synchronous state teardown on mainThread (matching
// lstate.c:close_state): switches execution to mainThread (marking any displaced
// coroutine ThreadNormal and anchoring it on mainThread.callerRef), closes mainThread
// <close> variables, drains remaining __gc finalizers LIFO, closes open files, and
// releases all Arena/GoRefs resources.
func (s *State) finishClose() {
	if s.collector == nil {
		s.closeOpenFiles()
		s.releaseResources()
		return
	}
	s.closing = true
	s.closeDeferred = false
	if mt := s.mainThread(); mt != nil {
		if prevRef := s.curRef; prevRef != arena.NullRef && prevRef != mt.self {
			prev := arena.AsSmall[Thread](s.arena, prevRef)
			prev.status = ThreadNormal
			mt.callerRef = prevRef
		}
		s.curRef = mt.self
		mt.nframe = 0
		mt.nny++
		mt.closeAllSync(s, 0, closeOK, NilValue())
		mt.nny--
	}
	s.collector.FreeAll()
	s.closeOpenFiles()
	s.releaseResources()
	s.collector = nil
}

func (s *State) finishDeferredClose() bool {
	if s.collector == nil {
		return true
	}
	if s.closeDeferred && !s.collector.InFinalizer() {
		s.finishClose()
		return true
	}
	return false
}

func (s *State) releaseResources() {
	s.closeJIT()
	s.natives = nativeRegistry{}
	s.pins.clear(s.arena)
	s.tempRootsReservePow = 0
	s.tempRoots.clear(s.arena)
	s.gcRoot = nil
	s.twups = arena.NullRef
	s.protos = nil
	s.freeProtoIDs = nil
	s.protoShrinkArmed = false
	s.uncaughtErr = nil
	s.uncaughtErrThread = arena.NullRef
	s.prot = nil
	s.conts = nil
	s.closeSlots = nil
	s.reqLoader = requireLoaderSlot{}
	s.hasFullPkg = false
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
	s.warnFn = nil
	s.warnMode = warnStateOff
	s.errOut = nil
	s.mainThreadRef = arena.NullRef
	s.curRef = arena.NullRef
	s.registryRef = arena.NullRef
	s.stringMetaRef = arena.NullRef
	s.stdRefs = [3]arena.ObjRef{}
	s.stdFiles = [3]*luaFile{}
	s.typeMetaRefs = [9]arena.ObjRef{}
	s.mem.Reset()
	s.mem.SetLimit(0)
	s.memLimit = 0
	s.memExceeded = false
	s.hasMemResource = false
	s.allocGuarded = false
	s.extraMemBytes = 0
}

func nativeCollectGarbage(s *State, args []Value) ([]Value, error) {
	optRes, err := s.optStringArg(args, 0, "collect", false, NilValue(), NilValue())
	if err != nil {
		return nil, err
	}
	opt := cStringPrefix(optRes.str)
	switch opt {
	case "collect":
		err := s.CollectFull()
		if errors.Is(err, ErrGCStopped) {
			return []Value{NilValue()}, nil
		}
		if err != nil {
			return nil, err
		}
		return []Value{IntValue(0)}, nil
	case "stop":
		if err := s.StopGC(); errors.Is(err, ErrGCStopped) {
			return []Value{NilValue()}, nil
		} else if err != nil {
			return nil, err
		}
		return []Value{IntValue(0)}, nil
	case "restart":
		if err := s.RestartGC(); errors.Is(err, ErrGCStopped) {
			return []Value{NilValue()}, nil
		} else if err != nil {
			return nil, err
		}
		return []Value{IntValue(0)}, nil
	case "count":
		bytes, err := s.GCCount()
		if errors.Is(err, ErrGCStopped) {
			return []Value{NilValue()}, nil
		}
		if err != nil {
			return nil, err
		}
		return []Value{FloatValue(float64(bytes) / 1024.0)}, nil
	case "step":
		n, err := s.optIntArg(args, 1, 0)
		if err != nil {
			return nil, err
		}
		var stepBytes int64
		if n > 0 {
			stepBytes = n
		}
		finished, err := s.StepGC(stepBytes)
		if errors.Is(err, ErrGCStopped) {
			return []Value{NilValue()}, nil
		}
		if err != nil {
			return nil, err
		}
		return []Value{BoolValue(finished)}, nil
	case "isrunning":
		running, err := s.GCIsRunning()
		if errors.Is(err, ErrGCStopped) {
			return []Value{NilValue()}, nil
		}
		if err != nil {
			return nil, err
		}
		return []Value{BoolValue(running)}, nil
	case "incremental", "generational":
		target := GCIncremental
		if opt == "generational" {
			target = GCGenerational
		}
		prev, err := s.SetGCMode(target)
		if errors.Is(err, ErrGCStopped) {
			return []Value{NilValue()}, nil
		}
		if err != nil {
			return nil, err
		}
		str, ierr := s.Intern(prev.String())
		if ierr != nil {
			return nil, ierr
		}
		return []Value{StringValue(str)}, nil
	case "param":
		if len(args) < 2 {
			return nil, s.typeArgErr(2, "string", NilValue(), false)
		}
		arg1 := args[1]
		if optRes.gcRan {
			arg1 = s.nativeArgSlot(1, arg1)
		}
		nameRes, err := s.resolveStringArg(arg1, 1, errPushFrame, NilValue(), NilValue())
		if err != nil {
			return nil, err
		}
		name := cStringPrefix(nameRes.str)
		param, ok := parseGCParam(name)
		if !ok {
			return nil, s.invalidOptionErr(2, name, errPushFrame)
		}
		nv, err := s.optIntArg(args, 2, -1)
		if err != nil {
			return nil, err
		}
		// Match lbaselib.c:245 (int)luaL_optinteger(L, 3, -1): truncate to C int (int32)
		// before checking >= 0 so out-of-range integers match PUC-Rio Lua 5.5.1.
		val := int32(nv)
		var prev int
		if val >= 0 {
			prev, err = s.SetGCParam(param, int(val))
		} else {
			prev, err = s.GCParam(param)
		}
		if errors.Is(err, ErrGCStopped) {
			// Match PUC-Rio lbaselib.c:245: collectgarbage("param", ...) pushes lua_gc's -1 directly.
			return []Value{IntValue(-1)}, nil
		}
		if err != nil {
			return nil, err
		}
		return []Value{IntValue(int64(prev))}, nil
	default:
		return nil, s.invalidOptionErr(1, opt, errPushFrame)
	}
}
