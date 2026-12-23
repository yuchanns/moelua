package vm

import (
	"errors"
	"fmt"
	"slices"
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
		s.markValue(c, arena.AsSmall[Upvalue](s.arena, ref).Get(s))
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
	if s.defaultInputRef != arena.NullRef {
		c.MarkObject(s.defaultInputRef)
	}
	if s.defaultOutputRef != arena.NullRef {
		c.MarkObject(s.defaultOutputRef)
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

//go:noinline
func (s *State) markBorrowedThreadStack(c *arena.Collector, th *Thread, stack []Value, lim int) {
	borrowStart := int(th.contBorrowStart)
	borrowEnd := borrowStart + int(th.contBorrowLen)
	for _, v := range arena.SliceFast[Value](s.arena, th.contBorrowStack, 0, borrowEnd)[borrowStart:] {
		s.markValue(c, v)
	}
	for i := range lim {
		if i < borrowStart || i >= borrowEnd {
			s.markValue(c, stack[i])
		}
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
	stack := th.stackSlice(a)
	if s.staged.scopeID != 0 {
		s.syncStagedSlow(th, stack, 0, 0, stagedPushThread)
	}
	lim := th.top
	inAtomic := c.State() == arena.GCSAtomic
	if s.preserveFramesInGC && maxFrameEnd > lim {
		lim = maxFrameEnd
	}
	if lim > len(stack) {
		lim = len(stack)
	}
	if s.hasContBorrow && th.contBorrowStack != arena.NullRef && th.contBorrowStack != th.stackRef &&
		th.contBorrowLen > 0 && th.self == s.curRef && th.nframe == int(th.contBorrowFrame) {
		s.markBorrowedThreadStack(c, th, stack, lim)
	} else {
		for i := range lim {
			s.markValue(c, stack[i])
		}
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
			if u.isInternal() {
				s.releaseInternalUserdataData(u.dataRef)
			}
			s.goRefs.Free(u.dataRef)
		}
		a.Free(ref)
	case gcKindThread:
		th := arena.AsSmall[Thread](a, ref)
		if th.nframe > 0 {
			th.freeFrameContRefsFrom(s, 0)
		}
		if th.openUpval != arena.NullRef {
			th.closeUpvals(s, 0)
		}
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
		obj = UserdataValue(u)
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
	th := s.cur()
	savedNFrame := th.nframe
	savedTop := th.top
	closeLevel := s.luaFrameTop(th)
	savedSuppress := th.suppressHook
	savedInHook := th.inHook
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
			if !s.IsClosed() && th.nframe > callerIdx {
				th.framesSlice(s.arena)[callerIdx].isFinalizer = prevFin
			}
		}()
	} else {
		prevBaseFin := th.baseFinalizer
		th.baseFinalizer = true
		defer func() {
			if !s.IsClosed() {
				th.baseFinalizer = prevBaseFin
			}
		}()
	}
	_, err := s.callOnThreadMode(th, tm, []Value{obj}, threadCallInternal)
	if s.IsClosed() {
		return true
	}
	if err != nil {
		if errors.Is(err, errCoroCloseSelf) {
			s.closeSelfPending = true
			goto selfClose
		}
		// Materialize and root error BEFORE unwinding frames so VM errors in __gc
		// retain their failing file:line prefix (ldebug.c:luaG_addinfo).
		conv := s.convertRuntimeError(th, err, true)
		if s.closeSelfPending {
			goto selfClose
		}
		ev := conv.val
		errStatus := conv.status
		s.unwindFramesTo(th, savedNFrame)
		if th.hasTBCAtOrAbove(closeLevel) {
			closeRes := th.closeAllSync(s, closeLevel, errStatus, ev)
			if s.IsClosed() {
				return true
			}
			if s.closeSelfPending {
				goto selfClose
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
		th.inHook = savedInHook
		th.shrinkStack(s)
		if ev.IsString() {
			s.emitWarning("error in __gc (", s.strVal(ev), ")")
		} else {
			s.emitWarning("error in __gc (error object is not a string)")
		}
		return false
	}
	th.nny--
	th.errFuncSlot = savedErrFunc
	th.suppressHook = savedSuppress
	th.inHook = savedInHook
	return false

selfClose:
	// lua_closethread(L, L) runs pending close methods before leaving
	// GCTM. Keep hooks disabled through reset, as in lgc.c:980-987.
	th.nny--
	th.errFuncSlot = savedErrFunc
	return true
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
	s.gcCheckArmed = s.closeSelfPending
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
func (s *State) gcStepNow(liveTop int) {
	s.gcCheckArmed = s.closeSelfPending
	th := s.cur()
	if th != nil {
		s.pushContBorrowToStack(th)
	}
	if th != nil && liveTop > 0 {
		savedTop := th.top
		prevSavedTop := s.gcSavedTop
		if savedTop > s.gcSavedTop {
			s.gcSavedTop = savedTop
		}
		th.top = liveTop
		s.collector.Step()
		if s.IsClosed() {
			return
		}
		s.gcSavedTop = prevSavedTop
		if savedTop > th.top {
			th.top = savedTop
		}
	} else {
		s.collector.Step()
		if s.IsClosed() {
			return
		}
	}
	if th = s.cur(); th != nil {
		s.pullContBorrowFromStack(th)
	}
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
	s.gcStepNow(s.curLiveTop())
	if s.closeSelfPending {
		return errCoroCloseSelf
	}
	return nil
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
	s.gcCheckArmed = s.closeSelfPending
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
		s.gcStepNow(liveTop)
	} else if mark, ok := s.tryPinTempNoAlloc(ref1, ref2, ref3); ok {
		s.gcStepNow(liveTop)
		s.UnpinTemp(mark)
	} else {
		s.gcStepWithRootNode(liveTop, r1, r2, r3)
	}
	if s.closeSelfPending {
		return errCoroCloseSelf
	}
	return nil
}

//go:noinline
func (s *State) gcStepWithRootNode(liveTop int, r1, r2, r3 Value) {
	node := gcRootNode{val: r1, val2: r2, val3: r3, prev: s.gcRoot}
	s.gcRoot = &node
	defer s.popGCRoot(&node)
	s.gcStepNow(liveTop)
}

//go:noinline
func (s *State) gcStepWithRootNodeSlice(liveTop int, vals []Value) {
	node := gcRootNode{vals: vals, prev: s.gcRoot}
	s.gcRoot = &node
	defer s.popGCRoot(&node)
	s.gcStepNow(liveTop)
}

//go:noinline
func (s *State) gcStepNativeVal(rv Value) (Value, error) {
	if s.closeSelfPending {
		return NilValue(), errCoroCloseSelf
	}
	s.gcCheckArmed = false
	if !s.gcNeedsCheck() {
		return rv, nil
	}
	return s.gcStepOnNativeSlot(rv, NilValue(), false)
}

// syncReturnedSlice reconciles a native-returned slice against post-GC/post-hook stack
// values without ever mutating res in place (which may be a host-shared read-only slice).
func syncReturnedSlice(res, cur []Value) []Value {
	if slices.Equal(res, cur) {
		return res
	}
	return cloneValues(cur)
}

//go:noinline
func (s *State) gcStepNativeSlice(th *Thread, res []Value) ([]Value, error) {
	if s.closeSelfPending {
		return nil, errCoroCloseSelf
	}
	s.gcCheckArmed = false
	if !s.gcNeedsCheck() {
		return res, nil
	}
	res = th.detachIfAliased(s.arena, res)
	if len(res) == 0 {
		s.gcStepNow(th.top)
		if s.IsClosed() {
			return nil, ErrStateClosed
		}
		if s.closeSelfPending {
			return nil, errCoroCloseSelf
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
		s.gcStepNow(th.top)
		if s.IsClosed() {
			return nil, ErrStateClosed
		}
		st = th.stackSlice(s.arena)
		if slot+len(res) <= len(st) {
			res = syncReturnedSlice(res, st[slot:slot+len(res)])
			end := min(th.top, slot+len(res))
			if slot < end {
				fillNil(st[slot:end])
			}
			if th.top == slot+len(res) {
				th.top = slot
			}
		}
		if s.closeSelfPending {
			return nil, errCoroCloseSelf
		}
		return res, nil
	}
	if mark, ok := s.tryPinTempNoAllocSlice(res); ok {
		s.gcStepNow(th.top)
		if s.IsClosed() {
			return nil, ErrStateClosed
		}
		s.UnpinTemp(mark)
	} else {
		s.gcStepWithRootNodeSlice(th.top, res)
		if s.IsClosed() {
			return nil, ErrStateClosed
		}
	}
	if s.closeSelfPending {
		return nil, errCoroCloseSelf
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
func (s *State) coerceArgString(argIdx int, v, pin1, pin2 Value) (strArg, error) {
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
	if th := s.cur(); th != nil && th.nframe > 0 {
		frames := th.framesSlice(s.arena)
		if cf := &frames[th.nframe-1]; cf.kind == frameNative {
			slot := cf.base + argIdx
			if slot >= cf.base && slot < th.top {
				th.stackSlice(s.arena)[slot] = sv
				if s.gcNeedsCheck() {
					if !s.allocCanFail() {
						pin = s.pinTempValues(pin1, pin2, NilValue())
					}
					err = s.gcStepAtCurSlow()
					pin.unpin(s)
					if err != nil {
						return strArg{gcRan: true}, err
					}
					if nv := th.stackSlice(s.arena)[slot]; nv != sv {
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
	return strArg{str: strings.Clone(s.strOf(ls)), val: sv, present: true, gcRan: gcRan}, nil
}

type strArg struct {
	str     string
	val     Value
	present bool
	gcRan   bool
}

// resolveStringArg converts v at argument slot idx to a Lua string, coercing numbers via
// coerceArgString while keeping pin1 and pin2 rooted across any GC triggered by coercion.
func (s *State) resolveStringArg(v Value, idx int, fnName string, pin1, pin2 Value) (strArg, error) {
	if v.IsString() {
		return strArg{str: s.strVal(v), val: v, present: true}, nil
	}
	if v.IsNumber() {
		return s.coerceArgString(idx, v, pin1, pin2)
	}
	return strArg{}, s.typeArgErr(idx+1, fnName, "string", v, true)
}

// optStringArg reads optional string argument slot idx (re-reading the live frame stack
// only when reread is true), returning def when missing or nil and delegating value
// resolution to resolveStringArg.
func (s *State) optStringArg(args []Value, idx int, def, fnName string, reread bool, pin1, pin2 Value) (strArg, error) {
	if idx >= len(args) {
		return strArg{str: def}, nil
	}
	v := args[idx]
	if reread {
		v = s.nativeArgSlot(idx, v)
	}
	if v.IsNil() {
		return strArg{str: def}, nil
	}
	return s.resolveStringArg(v, idx, fnName, pin1, pin2)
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
	if p.pinned {
		p.pinned = false
		s.UnpinTemp(p.mark)
	} else if p.node != nil {
		n := p.node
		p.node = nil
		s.popGCRoot(n)
	}
}

// luaBufBox mirrors PUC-Rio Lua 5.5.1's luaL_Buffer box lifecycle (lauxlib.c:530-681):
//   - ensureSlot lazily reserves a real live slot on the active frameNative (matching
//     luaL_buffinit) right before any Lua callback, metamethod, or GC step can observe it,
//     keeping pure non-GC hot paths free of Arena slice/stack overhead.
//   - grow runs pending GC BEFORE accounting newCap on first spill (newbox -> resizebox).
//   - pushResult delivers the interned result on the active native frame across either
//     the unboxed GC check (lua_pushlstring) or boxed explicit step (lua_gc(LUA_GCSTEP, len))
//     and re-reads the slot in case a finalizer replaced it via debug.setlocal.
//   - release frees Temporary accounting and pops the frame slot on return, error, or self-close.
type luaBufBox struct {
	temp       tempMemTracker
	ext        arena.ExternalBuf
	slot       int
	logicalCap int
	extraSlots uint8
	hasSlot    bool
	onBox      bool
	gcRan      bool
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
				if err := th.ensureStackWithRoots2(s, th.top+need, r1, r2, nil); err != nil {
					return err
				}
			}
			b.slot = th.top
			fillNil(th.stackSlice(s.arena)[b.slot : b.slot+need])
			th.top = b.slot + need
			th.noteStack(th.top)
			b.hasSlot = true
		}
	}
	return nil
}

func (b *luaBufBox) freeResBuf(s *State) {
	if !b.ext.Active() {
		return
	}
	if s.arena != nil {
		s.arena.FreeExternal(&b.ext)
	} else {
		b.ext.FreeDirect()
	}
}

func (b *luaBufBox) release(s *State) {
	b.freeResBuf(s)
	if b.temp.held != 0 {
		b.temp.release(s)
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

// fail runs any active xpcall message handler while the boxed buffer and its
// native frame slot are still live (matching ldebug.c:840-853 + lauxlib.c:589-594),
// then releases the buffer and slot exactly once before returning the handled error.
func (b *luaBufBox) fail(s *State, err error) error {
	if b.onBox && err != nil {
		if th := s.cur(); th != nil {
			err = s.handleNativeCallError(th, err)
		}
	}
	if s.IsClosed() {
		return ErrStateClosed
	}
	b.release(s)
	return err
}

// grow accounts a logical luaL_Buffer growth to newCap bytes while rooting r1 and r2.
// On first box creation (lauxlib.c:589-593), any pending GC runs BEFORE accounting
// newCap so finalizers observe Temporary==0 and can tighten or lift MemoryLimit before
// the allocation check. Box storage is tracked as external temporary memory (matching
// lauxlib.c:484-500 resizebox calling allocf directly without an emergency-GC retry):
// every growth enforces MemoryLimit without advancing Collector GC debt ahead of
// pushResult.
//
// When a custom MemoryResource is active (or b.ext is migrating back to Go's default
// heap), grow returns a backing slice of cap == newCap for the caller to write into:
// len == curLen when existing bytes were already preserved via ext, or len == 0 when
// freshly allocated from a custom resource so the caller copies its prior slice once.
// On the pure default-heap path, grow returns (nil, nil) so callers keep stack buffers.
func (b *luaBufBox) grow(s *State, newCap, curLen int, r1, r2 Value) ([]byte, error) {
	if !b.hasSlot {
		if err := b.ensureSlotSlow(s, r1, r2); err != nil {
			return nil, err
		}
	}
	if !b.onBox {
		if s.gcNeedsCheck() {
			if err := s.gcStepCurRootsSlow(r1, r2, NilValue()); err != nil {
				return nil, err
			}
			b.gcRan = true
		}
		b.onBox = true
		b.temp.external = true
	}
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
	prevHeld := b.temp.held
	if err := b.temp.setWithRoots(s, int64(newCap), roots); err != nil {
		return nil, err
	}
	var out []byte
	if s.hasMemResource || b.ext.Active() {
		wasActive := b.ext.Active()
		nextBuf, err := s.arena.ReallocExternal(&b.ext, newCap, curLen)
		if err != nil {
			b.temp.setNoGC(s, prevHeld)
			return nil, s.memError()
		}
		if wasActive {
			out = nextBuf[:curLen:newCap]
		} else {
			out = nextBuf[:0:newCap]
		}
	}
	b.logicalCap = newCap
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
		return nil, nil
	}
	nextCap, ok := luastdlib.NextBufferSize(capNow, curLen, extra, maxLuaStringLen)
	if !ok {
		return nil, fmt.Errorf("resulting string too large")
	}
	return b.grow(s, nextCap, curLen, r1, r2)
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
		return nil, nil
	}
	if int64(addLen) > int64(maxLuaStringLen)-int64(curLen) {
		return nil, fmt.Errorf("resulting string too large")
	}
	target := curLen + addLen
	hadExt := b.ext.Active()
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
		nb, err := b.grow(s, nextCap, copyLen, r1, r2)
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
	if b.ext.Active() {
		b.freeResBuf(s)
	}
	if !b.hasSlot && !s.gcNeedsCheck() {
		return resVal, nil
	}
	return b.pushResultSlow(s, resVal)
}

//go:noinline
func (b *luaBufBox) pushResultSlow(s *State, resVal Value) (Value, error) {
	if b.onBox && resVal.IsString() && s.collector != nil {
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
	var err error
	if s.gcNeedsCheck() {
		if !b.hasSlot {
			if err = b.ensureSlotSlow(s, resVal, NilValue()); err != nil {
				b.release(s)
				return NilValue(), err
			}
		}
		resVal, err = s.gcStepOnNativeSlot(resVal, NilValue(), b.onBox)
		s.gcCheckArmed = s.closeSelfPending
	}
	b.release(s)
	return resVal, err
}

// finishValue releases Temporary box accounting, interns out while any custom-resource
// working buffer stays live, releases that resource buffer, and delivers the result via pushResult.
func (b *luaBufBox) finishValue(s *State, out string) (Value, error) {
	b.temp.release(s)
	ls, err := s.Intern(out)
	b.freeResBuf(s)
	if err != nil {
		b.release(s)
		return NilValue(), err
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
			slot := th.top
			if slot >= th.stackLen {
				if err := th.ensureStackWithRoots2(s, slot+1, val, r1, nil); err != nil {
					return NilValue(), err
				}
			}
			th.stackSlice(s.arena)[slot] = val
			th.top = slot + 1
			th.noteStack(th.top)
			var err error
			if forceStep {
				s.pushContBorrowToStack(th)
				s.collector.StepIfDue()
				if s.IsClosed() {
					return NilValue(), ErrStateClosed
				}
				s.pullContBorrowFromStack(th)
				s.gcCheckArmed = s.closeSelfPending
				if s.closeSelfPending {
					err = errCoroCloseSelf
				}
			} else if r1.IsNil() {
				err = s.gcStepAtCurSlow()
			} else {
				err = s.gcStepCurValSlow(r1)
			}
			if s.IsClosed() {
				return NilValue(), ErrStateClosed
			}
			st := th.stackSlice(s.arena)
			nv := val
			if slot < len(st) {
				nv = st[slot]
				if slot < th.top {
					st[slot] = NilValue()
					th.top = slot
				}
			}
			if err != nil {
				return NilValue(), err
			}
			return nv, nil
		}
	}
	if forceStep {
		s.pushContBorrowCur()
		pin := s.pinTempValues(val, NilValue(), NilValue())
		s.collector.StepIfDue()
		if s.IsClosed() {
			return NilValue(), ErrStateClosed
		}
		pin.unpin(s)
		s.pullContBorrowCur()
		s.gcCheckArmed = s.closeSelfPending
		if s.closeSelfPending {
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
	s.pushContBorrowCur()
	if !s.collector.Full(false) {
		return ErrGCStopped
	}
	if s.IsClosed() {
		return ErrStateClosed
	}
	s.pullContBorrowCur()
	s.gcCheckArmed = s.closeSelfPending
	if s.closeSelfPending {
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
	s.gcCheckArmed = s.closeSelfPending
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
	s.pushContBorrowCur()
	finished, err := s.collector.StepBytes(stepBytes)
	if err != nil {
		return false, err
	}
	if s.IsClosed() {
		return false, ErrStateClosed
	}
	s.pullContBorrowCur()
	s.gcCheckArmed = s.closeSelfPending
	if s.closeSelfPending {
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
	s.pushContBorrowCur()
	prevArena, err := s.collector.SetMode(target)
	if err != nil {
		return 0, err
	}
	if s.IsClosed() {
		return 0, ErrStateClosed
	}
	s.pullContBorrowCur()
	s.gcCheckArmed = s.closeSelfPending
	prev := GCIncremental
	if prevArena != arena.ModeIncremental {
		prev = GCGenerational
	}
	if s.closeSelfPending {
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
	s.pushContBorrowCur()
	s.gcCheckArmed = s.closeSelfPending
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
			if mt.nframe > 0 {
				mt.freeFrameContRefsFrom(s, 0)
				mt.nframe = 0
			}
			if mt.tbclist >= 0 || mt.openUpval != arena.NullRef || mt.top > 0 {
				mt.nny++
				mt.closeAllSync(s, 0, closeOK, NilValue())
				if s.IsClosed() {
					return
				}
				mt.nny--
			}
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
	if s.staged.scopeID != 0 {
		s.staged = stagedScopeReturn{}
	}
	s.hasContBorrow = false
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
	s.defaultInputRef = arena.NullRef
	s.defaultOutputRef = arena.NullRef
	s.mem.Reset()
	s.mem.SetLimit(0)
	s.memLimit = 0
	s.memExceeded = false
	s.hasMemResource = false
	s.allocGuarded = false
	s.extraMemBytes = 0
}

func nativeCollectGarbage(s *State, args []Value) ([]Value, error) {
	optRes, err := s.optStringArg(args, 0, "collect", "collectgarbage", false, NilValue(), NilValue())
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
		n, err := s.optIntArg(args, 1, 0, "collectgarbage")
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
			return nil, s.typeArgErr(2, "collectgarbage", "string", NilValue(), false)
		}
		arg1 := args[1]
		if optRes.gcRan {
			arg1 = s.nativeArgSlot(1, arg1)
		}
		nameRes, err := s.resolveStringArg(arg1, 1, "collectgarbage", NilValue(), NilValue())
		if err != nil {
			return nil, err
		}
		name := cStringPrefix(nameRes.str)
		param, ok := parseGCParam(name)
		if !ok {
			return nil, s.badArgErr(2, "collectgarbage", fmt.Sprintf("invalid option '%s'", name))
		}
		nv, err := s.optIntArg(args, 2, -1, "collectgarbage")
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
		return nil, s.badArgErr(1, "collectgarbage", fmt.Sprintf("invalid option '%s'", opt))
	}
}
