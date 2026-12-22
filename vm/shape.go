package vm

import (
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

const (
	maxShapeProps = 64

	shapeFlagTransMask         uint8 = 0x07 // bits 0..2: inline transition count (0..4; also serves as overflow when transRef != NullRef cannot grow)
	shapeFlagTracked           uint8 = 1 << 3
	shapeFlagMetaProxy         uint8 = 1 << 4 // metaRef is the __index target proto table, not the wrapper metatable
	shapeFlagMetaProxyPoisoned uint8 = 1 << 5 // proxy shape invalidated by in-place mutation of a proxy metatable
	shapeFlagProxyTracked      uint8 = 1 << 6 // linked in shapeRegistry.proxyHead
)

type shapeIndexEntry struct {
	keyRef arena.ObjRef // 4B: LuaString ObjRef
	keyTag uint8        // 1B: tagFrozenString or tagString
	slot   int8         // 1B: slot index (0..63), -1 = empty
	_      uint16       // 2B pad -> 8B exact
}

const (
	_ = uint(8 - unsafe.Sizeof(shapeIndexEntry{}))
	_ = uint(unsafe.Sizeof(shapeIndexEntry{}) - 8)
)

// Shape is a 128-byte noscan hidden class stored in State.arena (ptrdata == 0).
// Metatable identity (metaRef) is encoded directly inside the Shape so a single
// shapeRef comparison covers receiver layout, __index/__newindex, and metatable identity.
type Shape struct {
	hdr          arena.WorkHeader // 12B: Kind=gcKindShape, Flags=nTrans|shapeFlag*
	self         arena.ObjRef     // 4B: own ObjRef in State.arena
	id           uint64           // 8B: monotonic shape ID
	keyVal       Value            // 16B: short LuaString Value added by this transition (Nil on root)
	parentRef    arena.ObjRef     // 4B: parent Shape ObjRef (NullRef on root)
	metaRef      arena.ObjRef     // 4B: metatable Table ObjRef (NullRef if none)
	transRef     arena.ObjRef     // 4B: optional Arena *tableHash (keyID -> child Shape ObjRef)
	indexRef     arena.ObjRef     // 4B: lazily-built compact Arena []shapeIndexEntry for >8 props
	nextTransRef arena.ObjRef     // 4B: intrusive link in shapeRegistry.transHead
	nextProxyRef arena.ObjRef     // 4B: intrusive link in shapeRegistry.proxyHead
	transKeys    [4]uint64        // 32B: inline small transition keys (LuaString.ID, 0..4)
	transChilds  [4]arena.ObjRef  // 16B: inline small transition child Shape ObjRefs (weak)
	slot         int8             // 1B: slot index for keyVal (-1 on root)
	length       int8             // 1B: total number of properties in this shape
	indexMask    uint8            // 1B: 0 if no index, else len(entries)-1 (31/63/127)
	lookupHits   uint8            // 1B: saturated lookup count; builds index lazily on 2nd lookup
	_            [12]byte         // 12B pad -> 128B exact
}

const (
	_ = uint(128 - unsafe.Sizeof(Shape{}))
	_ = uint(unsafe.Sizeof(Shape{}) - 128)
)

func (sh *Shape) nTrans() int {
	return int(sh.hdr.Flags & shapeFlagTransMask)
}

func (sh *Shape) setNTrans(n int) {
	sh.hdr.Flags = (sh.hdr.Flags &^ shapeFlagTransMask) | (uint8(n) & shapeFlagTransMask)
}

func (sh *Shape) isTracked() bool {
	return sh.hdr.Flags&shapeFlagTracked != 0
}

func (sh *Shape) markTracked() {
	sh.hdr.Flags |= shapeFlagTracked
}

func (sh *Shape) isMetaProxy() bool {
	return sh.hdr.Flags&shapeFlagMetaProxy != 0
}

func (sh *Shape) isMetaProxyPoisoned() bool {
	return sh.hdr.Flags&shapeFlagMetaProxyPoisoned != 0
}

func shapeIndexHash(v Value, mask uint32) uint32 {
	x := v.bits ^ (v.tag * 0x9e3779b97f4a7c15)
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	return uint32(x^(x>>33)) & mask
}

func (sh *Shape) buildIndexLazy(s *State) {
	if sh.indexRef != arena.NullRef || sh.length <= 8 || s == nil || s.arena == nil {
		return
	}
	sz := 32
	for sz < int(sh.length)*2 {
		sz <<= 1
	}
	byteLen := sz * int(unsafe.Sizeof(shapeIndexEntry{}))
	idxRef, ok := s.tryAllocArenaNoGC(byteLen, false)
	if !ok {
		return
	}
	mask := uint32(sz - 1)
	entries := arena.SliceFast[shapeIndexEntry](s.arena, idxRef, 0, sz)
	for i := range entries {
		entries[i].slot = -1
	}
	a := s.arena
	for cur := sh; cur != nil && !cur.keyVal.IsNil(); {
		pos := shapeIndexHash(cur.keyVal, mask)
		for entries[pos].slot >= 0 {
			pos = (pos + 1) & mask
		}
		entries[pos] = shapeIndexEntry{
			keyRef: arena.ObjRef(cur.keyVal.bits),
			keyTag: uint8(cur.keyVal.tag),
			slot:   int8(cur.slot),
		}
		if cur.parentRef == arena.NullRef {
			break
		}
		cur = arena.AsSmall[Shape](a, cur.parentRef)
	}
	sh.indexRef = idxRef
	sh.indexMask = uint8(mask)
}

// Lookup returns the slot index for short-string key k, or -1 if absent.
func (sh *Shape) Lookup(s *State, k *LuaString) int32 {
	if sh == nil || sh.length == 0 || k == nil {
		return -1
	}
	kv := StringValue(k)
	if sh.indexRef != arena.NullRef {
		mask := uint32(sh.indexMask)
		entries := arena.SliceFast[shapeIndexEntry](s.arena, sh.indexRef, 0, int(mask)+1)
		idx := shapeIndexHash(kv, mask)
		kRef := arena.ObjRef(kv.bits)
		kTag := uint8(kv.tag)
		for {
			e := &entries[idx]
			if e.slot < 0 {
				return -1
			}
			if e.keyRef == kRef && e.keyTag == kTag {
				return int32(e.slot)
			}
			idx = (idx + 1) & mask
		}
	}
	if sh.length > 8 {
		if sh.lookupHits < 255 {
			sh.lookupHits++
		}
		if sh.lookupHits == 2 {
			sh.buildIndexLazy(s)
			if sh.indexRef != arena.NullRef {
				return sh.Lookup(s, k)
			}
		}
	}
	a := s.arena
	for cur := sh; cur != nil && !cur.keyVal.IsNil(); {
		if cur.keyVal == kv {
			return int32(cur.slot)
		}
		if cur.parentRef == arena.NullRef {
			break
		}
		cur = arena.AsSmall[Shape](a, cur.parentRef)
	}
	return -1
}

// KeyAt returns the short-string Value at property slot (0 <= slot < sh.length)
// by walking the immutable Shape parent chain without allocating.
func (sh *Shape) KeyAt(a *arena.Arena, slot int) Value {
	if sh == nil || slot < 0 || slot >= int(sh.length) {
		return NilValue()
	}
	for cur := sh; cur != nil && !cur.keyVal.IsNil(); {
		if int(cur.slot) == slot {
			return cur.keyVal
		}
		if int(cur.slot) < slot || cur.parentRef == arena.NullRef {
			return NilValue()
		}
		cur = arena.AsSmall[Shape](a, cur.parentRef)
	}
	return NilValue()
}

// FillKeys populates dst[:sh.length] with the ordered short-string Values of this shape
// (slot 0..length-1) without heap allocation when cap(dst) >= sh.length.
func (sh *Shape) FillKeys(a *arena.Arena, dst []Value) []Value {
	if sh == nil || sh.length == 0 {
		return dst[:0]
	}
	n := int(sh.length)
	out := dst
	if cap(out) < n {
		out = make([]Value, n)
	} else {
		out = out[:n]
	}
	for cur := sh; cur != nil && !cur.keyVal.IsNil(); {
		out[cur.slot] = cur.keyVal
		if cur.parentRef == arena.NullRef {
			break
		}
		cur = arena.AsSmall[Shape](a, cur.parentRef)
	}
	return out
}

// Keys returns the ordered short-string Values of this shape (slot 0..length-1).
func (sh *Shape) Keys(a *arena.Arena) []Value {
	if sh == nil || sh.length == 0 {
		return nil
	}
	return sh.FillKeys(a, nil)
}

// shapeRegistry holds pure noscan Arena ObjRef handles for a State's Shape graph
// (ptrdata == 0: zero Go maps/slices; Template.Clone copies it as a 32-byte value).
type shapeRegistry struct {
	nextID       uint64
	rootRef      arena.ObjRef
	metaCacheRef arena.ObjRef // Arena *tableHash caching canonical metaRoots (shRef == 0)
	metaTransRef arena.ObjRef // optional Arena *tableHash caching WithMeta shortcuts (shRef != 0)
	transHead    arena.ObjRef // intrusive list of Shapes with inline/hash transitions (via Shape.nextTransRef)
	proxyHead    arena.ObjRef // intrusive list of live canonical proxy Shapes (via Shape.nextProxyRef)
}

// packMetaKey losslessly packs small-slab (shRef [31b], metaRef [31b], metaProxy [1b])
// into a 63-bit IntValue key for shapeRegistry's meta hash tables.
// Canonical metaRoots (metaCacheRef) use shRef == NullRef (0); optional WithMeta
// shortcuts (metaTransRef) use shRef != NullRef.
func packMetaKey(shRef, metaRef arena.ObjRef, metaProxy bool) Value {
	k := (uint64(shRef) << 32) | (uint64(metaRef) << 1)
	if metaProxy {
		k |= 1
	}
	return IntValue(int64(k))
}

func unpackMetaKey(v Value) (shRef, metaRef arena.ObjRef, metaProxy bool) {
	k := uint64(v.Int())
	shRef = arena.ObjRef(k >> 32)
	metaRef = arena.ObjRef((k >> 1) & 0x7fffffff)
	metaProxy = (k & 1) != 0
	return shRef, metaRef, metaProxy
}

func (sr *shapeRegistry) init(s *State) error {
	sr.nextID = 1
	ref, err := s.collector.Alloc(int(unsafe.Sizeof(Shape{})), gcKindShape)
	if err != nil {
		return s.memError()
	}
	sh := arena.AsSmall[Shape](s.arena, ref)
	sh.id = sr.nextID
	sh.self = ref
	sh.keyVal = NilValue()
	sh.slot = -1
	sr.rootRef = ref
	return nil
}

func (sr *shapeRegistry) trackTrans(sh *Shape) {
	if !sh.isTracked() {
		sh.markTracked()
		sh.nextTransRef = sr.transHead
		sr.transHead = sh.self
	}
}

func (sr *shapeRegistry) trackProxy(sh *Shape) {
	if sh.hdr.Flags&shapeFlagProxyTracked == 0 {
		sh.hdr.Flags |= shapeFlagProxyTracked
		sh.nextProxyRef = sr.proxyHead
		sr.proxyHead = sh.self
	}
}

func freeMetaHash(a *arena.Arena, ref *arena.ObjRef) {
	if *ref == arena.NullRef {
		return
	}
	h := arena.AsSmall[tableHash](a, *ref)
	if h.nodesRef != arena.NullRef {
		a.Free(h.nodesRef)
	}
	a.Free(*ref)
	*ref = arena.NullRef
}

func (sr *shapeRegistry) freeMetaHashes(a *arena.Arena) {
	freeMetaHash(a, &sr.metaCacheRef)
	freeMetaHash(a, &sr.metaTransRef)
}

func metaHashGet(a *arena.Arena, ref arena.ObjRef, key Value) arena.ObjRef {
	if ref == arena.NullRef {
		return arena.NullRef
	}
	h := arena.AsSmall[tableHash](a, ref)
	if slot, ok := h.findIntSlot(a, key.Int()); ok {
		if v := h.nodesSlice(a)[slot].val; !v.IsNil() {
			return arena.ObjRef(v.Int())
		}
	}
	return arena.NullRef
}

func putShapeHashPlanned(s *State, h *tableHash, slot int, key, val Value) {
	if slot >= 0 {
		nd := &h.nodesSlice(s.arena)[slot]
		if nd.val.IsNil() {
			h.shapeLive++
		}
		nd.val = val
		return
	}
	if _, ok := h.insertKey(s, nil, key, val); !ok {
		panic("shape hash insertion without reserved capacity")
	}
	h.shapeLive++
}

// shapeHashGrowCap computes the rehash target capacity in O(1) from h.shapeLive plus any
// inline overflow entries being migrated into h. Only called after canInsertAbsentInt
// returns false (lastfree == 0, zero virgin slots), so h.shapeLive < h.size() is exact
// for whether deleted tombstones exist.
func shapeHashGrowCap(h *tableHash, extraLive int) (int, bool) {
	live := uint64(h.shapeLive)
	newCap, ok := hashCapWithSlack(live+uint64(extraLive)+1, live < uint64(h.size()))
	if !ok || newCap > arena.MaxAllocSize/int(unsafe.Sizeof(hashNode{})) {
		return 0, false
	}
	return newCap, true
}

func swapShapeHashNodes(s *State, h *tableHash, newNodesRef arena.ObjRef, newCap int) {
	oldNodesRef := h.nodesRef
	oldLen := h.size()
	h.nodesRef = newNodesRef
	h.lsize = uint8(ceilLog2(uint32(newCap)))
	h.lastfree = uint32(newCap)
	initHashNodes(h.nodesSlice(s.arena))
	if oldNodesRef != arena.NullRef {
		oldNodes := arena.SliceFast[hashNode](s.arena, oldNodesRef, 0, oldLen)
		for i := range oldNodes {
			nd := &oldNodes[i]
			if !nd.val.IsNil() {
				if _, ok := h.insertKey(s, nil, nd.key, nd.val); !ok {
					panic("shape hash rehash without reserved capacity")
				}
			}
		}
		s.arena.Free(oldNodesRef)
	}
}

// tryResizeShapeHash resizes a weak shape cache to newCap under s.mem without invoking GC.
func tryResizeShapeHash(s *State, h *tableHash, newCap int) {
	newBytes := newCap * int(unsafe.Sizeof(hashNode{}))
	var tx arena.ReserveTx
	if s.memLimit > 0 {
		var sizes [1]int
		sizes[0] = newBytes
		var oldRefs [1]arena.ObjRef
		oldRefs[0] = h.nodesRef
		var err error
		tx, err = s.tryBeginReplaceNoGC(sizes[:], oldRefs[:], 0, 0, 0)
		if err != nil {
			return
		}
		defer tx.Release(&s.mem)
	}
	newNodesRef, err := s.arena.AllocInTx(&tx, newBytes, false)
	if err != nil {
		return
	}
	swapShapeHashNodes(s, h, newNodesRef, newCap)
}

// maintainShapeHash shrinks an oversized weak shape cache by half when it stayed below
// 1/4 occupancy across the cycle (matching PUC-Rio Lua 5.5.1 lgc.c:checkSizes), or clears
// pruned tombstones without opening new Arena pages when the cache was actively used.
func maintainShapeHash(s *State, h *tableHash, c *arena.Collector, before, live int) {
	oldCap := h.size()
	if !c.IsEmergency() && before < oldCap>>2 {
		tryResizeShapeHash(s, h, oldCap>>1)
		return
	}
	if before <= live {
		return
	}
	if live == 1 {
		nodes := h.nodesSlice(s.arena)
		var k, v Value
		for i := range nodes {
			if !nodes[i].val.IsNil() {
				k, v = nodes[i].key, nodes[i].val
				break
			}
		}
		h.lastfree = uint32(oldCap)
		initHashNodes(nodes)
		if _, ok := h.insertKey(s, nil, k, v); !ok {
			panic("shape hash in-place compact failed")
		}
		h.shapeLive = 1
		return
	}
	if !c.IsEmergency() && s.arena.CanAllocFast(oldCap*int(unsafe.Sizeof(hashNode{}))) {
		tryResizeShapeHash(s, h, oldCap)
	}
}

func pruneMetaHash(s *State, c *arena.Collector, ref *arena.ObjRef) {
	if *ref == arena.NullRef {
		return
	}
	a := s.arena
	h := arena.AsSmall[tableHash](a, *ref)
	nodes := h.nodesSlice(a)
	before, live := int(h.shapeLive), 0
	for i := range nodes {
		nd := &nodes[i]
		if nd.val.IsNil() {
			continue
		}
		shRef, metaRef, _ := unpackMetaKey(nd.key)
		valRef := arena.ObjRef(nd.val.Int())
		if (shRef != arena.NullRef && c.IsWhite(shRef)) ||
			(metaRef != arena.NullRef && c.IsWhite(metaRef)) ||
			c.IsWhite(valRef) {
			nd.val = NilValue()
		} else {
			live++
		}
	}
	if live == 0 {
		freeMetaHash(a, ref)
	} else {
		h.shapeLive = uint32(live)
		maintainShapeHash(s, h, c, before, live)
	}
}

func poisonMetaHash(a *arena.Arena, ref *arena.ObjRef, protoRef arena.ObjRef) {
	if *ref == arena.NullRef {
		return
	}
	h := arena.AsSmall[tableHash](a, *ref)
	nodes := h.nodesSlice(a)
	live := 0
	for i := range nodes {
		nd := &nodes[i]
		if nd.val.IsNil() {
			continue
		}
		_, metaRef, metaProxy := unpackMetaKey(nd.key)
		if metaProxy && metaRef == protoRef {
			nd.val = NilValue()
		} else {
			live++
		}
	}
	if live == 0 {
		freeMetaHash(a, ref)
	} else {
		h.shapeLive = uint32(live)
	}
}

// pruneDead removes all weak shape cache entries referencing White (soon-to-be-freed)
// shapes or metatables during GC PreSweep, demoting sparse transition hashes back inline,
// freeing empty hashes immediately, evicting optional WithMeta shortcuts on emergency GC,
// and shrinking oversized caches on non-emergency cycles.
func (sr *shapeRegistry) pruneDead(s *State, c *arena.Collector) {
	a := s.arena
	pruneMetaHash(s, c, &sr.metaCacheRef)
	if c.IsEmergency() {
		freeMetaHash(a, &sr.metaTransRef)
	} else {
		pruneMetaHash(s, c, &sr.metaTransRef)
	}

	tp := &sr.transHead
	for *tp != arena.NullRef {
		shRef := *tp
		sh := arena.AsSmall[Shape](a, shRef)
		if c.IsWhite(shRef) {
			*tp = sh.nextTransRef
			sh.nextTransRef = arena.NullRef
			sh.hdr.Flags &^= shapeFlagTracked
			continue
		}
		n := sh.nTrans()
		kn := 0
		for i := range n {
			childRef := sh.transChilds[i]
			if childRef != arena.NullRef && !c.IsWhite(childRef) {
				sh.transKeys[kn] = sh.transKeys[i]
				sh.transChilds[kn] = childRef
				kn++
			}
		}
		for i := kn; i < n; i++ {
			sh.transKeys[i] = 0
			sh.transChilds[i] = arena.NullRef
		}
		sh.setNTrans(kn)
		live := kn
		if sh.transRef != arena.NullRef {
			h := arena.AsSmall[tableHash](a, sh.transRef)
			nodes := h.nodesSlice(a)
			before := int(h.shapeLive)
			hashLive := 0
			for i := range nodes {
				nd := &nodes[i]
				if nd.val.IsNil() {
					continue
				}
				childRef := arena.ObjRef(nd.val.Int())
				if childRef == arena.NullRef || c.IsWhite(childRef) {
					nd.val = NilValue()
				} else {
					hashLive++
				}
			}
			live = hashLive + kn
			if hashLive == 0 {
				if h.nodesRef != arena.NullRef {
					a.Free(h.nodesRef)
				}
				a.Free(sh.transRef)
				sh.transRef = arena.NullRef
			} else if live <= len(sh.transKeys) {
				idx := kn
				for i := range nodes {
					nd := &nodes[i]
					if !nd.val.IsNil() {
						sh.transKeys[idx] = uint64(nd.key.Int())
						sh.transChilds[idx] = arena.ObjRef(nd.val.Int())
						idx++
					}
				}
				sh.setNTrans(idx)
				if h.nodesRef != arena.NullRef {
					a.Free(h.nodesRef)
				}
				a.Free(sh.transRef)
				sh.transRef = arena.NullRef
			} else {
				h.shapeLive = uint32(hashLive)
				maintainShapeHash(s, h, c, before, hashLive)
			}
		}
		if live == 0 {
			*tp = sh.nextTransRef
			sh.nextTransRef = arena.NullRef
			sh.hdr.Flags &^= shapeFlagTracked
			continue
		}
		tp = &sh.nextTransRef
	}

	pp := &sr.proxyHead
	for *pp != arena.NullRef {
		shRef := *pp
		sh := arena.AsSmall[Shape](a, shRef)
		if c.IsWhite(shRef) {
			*pp = sh.nextProxyRef
			sh.nextProxyRef = arena.NullRef
			sh.hdr.Flags &^= shapeFlagProxyTracked
			continue
		}
		if sh.metaRef == arena.NullRef || c.IsWhite(sh.metaRef) {
			*pp = sh.nextProxyRef
			sh.nextProxyRef = arena.NullRef
			sh.hdr.Flags &^= shapeFlagProxyTracked
			sh.hdr.Flags |= shapeFlagMetaProxyPoisoned
			sh.metaRef = arena.NullRef
			continue
		}
		pp = &sh.nextProxyRef
	}
}

// poisonProxyProto releases strong/weak proxy-shape references to protoRef immediately
// when any wrapper metatable proxying protoRef is mutated in place.
func (sr *shapeRegistry) poisonProxyProto(a *arena.Arena, protoRef arena.ObjRef) {
	if sr.metaCacheRef != arena.NullRef {
		h := arena.AsSmall[tableHash](a, sr.metaCacheRef)
		key := packMetaKey(arena.NullRef, protoRef, true)
		if slot, ok := h.findIntSlot(a, key.Int()); ok {
			nd := &h.nodesSlice(a)[slot]
			if !nd.val.IsNil() {
				nd.val = NilValue()
				h.shapeLive--
				if h.shapeLive == 0 {
					freeMetaHash(a, &sr.metaCacheRef)
				}
			}
		}
	}
	poisonedKeyed := false
	pp := &sr.proxyHead
	for *pp != arena.NullRef {
		shRef := *pp
		sh := arena.AsSmall[Shape](a, shRef)
		if sh.metaRef == protoRef {
			*pp = sh.nextProxyRef
			sh.nextProxyRef = arena.NullRef
			sh.hdr.Flags &^= shapeFlagProxyTracked
			sh.hdr.Flags |= shapeFlagMetaProxyPoisoned
			sh.metaRef = arena.NullRef
			if sh.length > 0 {
				poisonedKeyed = true
			}
			continue
		}
		pp = &sh.nextProxyRef
	}
	if poisonedKeyed {
		poisonMetaHash(a, &sr.metaTransRef, protoRef)
	}
}

func (sr *shapeRegistry) allocShapeInTx(s *State, tx *arena.ReserveTx, parentRef, metaRef arena.ObjRef, proxyFlags uint8, keyVal Value, slot, length int8) (*Shape, error) {
	ref, err := s.collector.AllocInTx(tx, int(unsafe.Sizeof(Shape{})), gcKindShape)
	if err != nil {
		return nil, s.memError()
	}
	sr.nextID++
	sh := arena.AsSmall[Shape](s.arena, ref)
	sh.id = sr.nextID
	sh.self = ref
	sh.parentRef = parentRef
	sh.metaRef = metaRef
	sh.hdr.Flags |= proxyFlags & (shapeFlagMetaProxy | shapeFlagMetaProxyPoisoned)
	sh.keyVal = keyVal
	sh.slot = slot
	sh.length = length
	if proxyFlags&shapeFlagMetaProxy != 0 && proxyFlags&shapeFlagMetaProxyPoisoned == 0 && metaRef != arena.NullRef {
		sr.trackProxy(sh)
	}
	return sh, nil
}

const (
	shapeHashNoAlloc uint8 = iota
	shapeHashCreate
	shapeHashRehash
	shapeHashInlineOverflow

	shapeSlotAbsent  = -1
	shapeSlotUnknown = -2
)

type shapeHashPlan struct {
	mode   uint8
	slot   int
	newCap int
	oldRef arena.ObjRef
}

func planShapeHashInsert(a *arena.Arena, hashRef arena.ObjRef, ikey int64, initCap, knownSlot, extraLive int) (shapeHashPlan, bool) {
	if hashRef == arena.NullRef {
		return shapeHashPlan{mode: shapeHashCreate, slot: shapeSlotAbsent, newCap: initCap}, true
	}
	if knownSlot >= 0 {
		return shapeHashPlan{mode: shapeHashNoAlloc, slot: knownSlot}, true
	}
	h := arena.AsSmall[tableHash](a, hashRef)
	if knownSlot == shapeSlotUnknown {
		if slot, ok := h.findIntSlot(a, ikey); ok {
			return shapeHashPlan{mode: shapeHashNoAlloc, slot: slot}, true
		}
	}
	if h.canInsertAbsentInt(a, ikey) {
		return shapeHashPlan{mode: shapeHashNoAlloc, slot: shapeSlotAbsent}, true
	}
	newCap, ok := shapeHashGrowCap(h, extraLive)
	if !ok {
		return shapeHashPlan{}, false
	}
	return shapeHashPlan{mode: shapeHashRehash, slot: shapeSlotAbsent, newCap: newCap, oldRef: h.nodesRef}, true
}

func appendShapeHashPlan(sizes []int, oldRefs []arena.ObjRef, plan shapeHashPlan, withShape bool) ([]int, []arena.ObjRef) {
	switch plan.mode {
	case shapeHashCreate:
		sizes = append(sizes, int(unsafe.Sizeof(tableHash{})), plan.newCap*int(unsafe.Sizeof(hashNode{})))
	case shapeHashRehash:
		sizes = append(sizes, plan.newCap*int(unsafe.Sizeof(hashNode{})))
		oldRefs = append(oldRefs, plan.oldRef)
	}
	if withShape {
		sizes = append(sizes, int(unsafe.Sizeof(Shape{})))
	}
	return sizes, oldRefs
}

func freeShapeHashBufs(a *arena.Arena, hashRef, nodesRef arena.ObjRef) {
	if nodesRef != arena.NullRef {
		a.Free(nodesRef)
	}
	if hashRef != arena.NullRef {
		a.Free(hashRef)
	}
}

func allocShapeHashBufsInTx(s *State, tx *arena.ReserveTx, plan shapeHashPlan) (newHashRef, newNodesRef arena.ObjRef, ok bool) {
	switch plan.mode {
	case shapeHashCreate:
		var err error
		newHashRef, err = s.arena.AllocInTx(tx, int(unsafe.Sizeof(tableHash{})), true)
		if err != nil {
			return arena.NullRef, arena.NullRef, false
		}
		newNodesRef, err = s.arena.AllocInTx(tx, plan.newCap*int(unsafe.Sizeof(hashNode{})), false)
		if err != nil {
			s.arena.Free(newHashRef)
			return arena.NullRef, arena.NullRef, false
		}
	case shapeHashRehash:
		var err error
		newNodesRef, err = s.arena.AllocInTx(tx, plan.newCap*int(unsafe.Sizeof(hashNode{})), false)
		if err != nil {
			return arena.NullRef, arena.NullRef, false
		}
	}
	return newHashRef, newNodesRef, true
}

func initShapeHash(a *arena.Arena, hashRef, nodesRef arena.ObjRef, cap int) *tableHash {
	h := arena.AsSmall[tableHash](a, hashRef)
	h.nodesRef = nodesRef
	h.lsize = uint8(ceilLog2(uint32(cap)))
	h.lastfree = uint32(cap)
	h.shapeLive = 0
	initHashNodes(h.nodesSlice(a))
	return h
}

func commitMetaInsert(s *State, ref *arena.ObjRef, plan shapeHashPlan, newHashRef, newNodesRef arena.ObjRef, key Value, valRef arena.ObjRef) {
	val := IntValue(int64(valRef))
	switch plan.mode {
	case shapeHashCreate:
		h := initShapeHash(s.arena, newHashRef, newNodesRef, plan.newCap)
		*ref = newHashRef
		putShapeHashPlanned(s, h, shapeSlotAbsent, key, val)
	case shapeHashNoAlloc:
		putShapeHashPlanned(s, arena.AsSmall[tableHash](s.arena, *ref), plan.slot, key, val)
	case shapeHashRehash:
		h := arena.AsSmall[tableHash](s.arena, *ref)
		swapShapeHashNodes(s, h, newNodesRef, plan.newCap)
		putShapeHashPlanned(s, h, shapeSlotAbsent, key, val)
	}
}

// tryMetaTransPutNoGC records an optional WithMeta shortcut entry in metaTransRef without
// invoking emergency GC. Under an active memory limit, it only inserts into already-allocated
// free capacity without full-table resize counting or allocation so optional shortcuts never
// consume budget or displace required metaRoots.
func (sr *shapeRegistry) tryMetaTransPutNoGC(s *State, key Value, valRef arena.ObjRef) {
	if s.allocCanFail() {
		if sr.metaTransRef == arena.NullRef {
			return
		}
		h := arena.AsSmall[tableHash](s.arena, sr.metaTransRef)
		ikey := key.Int()
		if slot, ok := h.findIntSlot(s.arena, ikey); ok {
			putShapeHashPlanned(s, h, slot, key, IntValue(int64(valRef)))
		} else if h.canInsertAbsentInt(s.arena, ikey) {
			putShapeHashPlanned(s, h, shapeSlotAbsent, key, IntValue(int64(valRef)))
		}
		return
	}
	plan, ok := planShapeHashInsert(s.arena, sr.metaTransRef, key.Int(), 1, shapeSlotUnknown, 0)
	if !ok {
		return
	}
	if plan.mode == shapeHashNoAlloc {
		putShapeHashPlanned(s, arena.AsSmall[tableHash](s.arena, sr.metaTransRef), plan.slot, key, IntValue(int64(valRef)))
		return
	}
	var tx arena.ReserveTx
	newHashRef, newNodesRef, ok := allocShapeHashBufsInTx(s, &tx, plan)
	if !ok {
		return
	}
	commitMetaInsert(s, &sr.metaTransRef, plan, newHashRef, newNodesRef, key, valRef)
}

func (sr *shapeRegistry) lookupMetaRoot(a *arena.Arena, metaRef arena.ObjRef, metaProxy bool) (rootRef arena.ObjRef, rootKey Value, knownSlot int) {
	if metaRef == arena.NullRef {
		return sr.rootRef, NilValue(), shapeSlotAbsent
	}
	rootKey = packMetaKey(arena.NullRef, metaRef, metaProxy)
	knownSlot = shapeSlotAbsent
	if sr.metaCacheRef != arena.NullRef {
		h := arena.AsSmall[tableHash](a, sr.metaCacheRef)
		if slot, ok := h.findIntSlot(a, rootKey.Int()); ok {
			if v := h.nodesSlice(a)[slot].val; !v.IsNil() {
				return arena.ObjRef(v.Int()), rootKey, slot
			}
			knownSlot = slot
		}
	}
	return arena.NullRef, rootKey, knownSlot
}

func planTransition(a *arena.Arena, sh *Shape, kid uint64, knownSlot int) (shapeHashPlan, bool) {
	if sh.transRef == arena.NullRef && sh.nTrans() < len(sh.transKeys) {
		return shapeHashPlan{mode: shapeHashNoAlloc, slot: shapeSlotAbsent}, true
	}
	return planShapeHashInsert(a, sh.transRef, int64(kid), 8, knownSlot, sh.nTrans())
}

func lookupTransitionHash(a *arena.Arena, transRef arena.ObjRef, kid uint64) (arena.ObjRef, int) {
	h := arena.AsSmall[tableHash](a, transRef)
	if slot, ok := h.findIntSlot(a, int64(kid)); ok {
		if v := h.nodesSlice(a)[slot].val; !v.IsNil() {
			return arena.ObjRef(v.Int()), slot
		}
		return arena.NullRef, slot
	}
	return arena.NullRef, shapeSlotAbsent
}

func lookupTransitionRef(a *arena.Arena, sh *Shape, kid uint64) (arena.ObjRef, int) {
	if n := int(sh.hdr.Flags & shapeFlagTransMask); n > 0 {
		for i := range n {
			if sh.transKeys[i] == kid {
				return sh.transChilds[i], shapeSlotAbsent
			}
		}
	}
	if sh.transRef != arena.NullRef {
		return lookupTransitionHash(a, sh.transRef, kid)
	}
	return arena.NullRef, shapeSlotAbsent
}

func (sr *shapeRegistry) linkTransition(s *State, sh *Shape, kid uint64, childRef arena.ObjRef, plan shapeHashPlan, newHashRef, newNodesRef arena.ObjRef) {
	kidVal := IntValue(int64(kid))
	childVal := IntValue(int64(childRef))
	switch plan.mode {
	case shapeHashNoAlloc:
		if sh.transRef == arena.NullRef {
			n := sh.nTrans()
			sh.transKeys[n] = kid
			sh.transChilds[n] = childRef
			sh.setNTrans(n + 1)
		} else {
			putShapeHashPlanned(s, arena.AsSmall[tableHash](s.arena, sh.transRef), plan.slot, kidVal, childVal)
		}
	case shapeHashInlineOverflow:
		n := sh.nTrans()
		sh.transKeys[n] = kid
		sh.transChilds[n] = childRef
		sh.setNTrans(n + 1)
	case shapeHashCreate:
		h := initShapeHash(s.arena, newHashRef, newNodesRef, plan.newCap)
		n := sh.nTrans()
		for i := range n {
			putShapeHashPlanned(s, h, shapeSlotAbsent, IntValue(int64(sh.transKeys[i])), IntValue(int64(sh.transChilds[i])))
			sh.transKeys[i] = 0
			sh.transChilds[i] = arena.NullRef
		}
		sh.setNTrans(0)
		putShapeHashPlanned(s, h, shapeSlotAbsent, kidVal, childVal)
		sh.transRef = newHashRef
	case shapeHashRehash:
		h := arena.AsSmall[tableHash](s.arena, sh.transRef)
		swapShapeHashNodes(s, h, newNodesRef, plan.newCap)
		if n := sh.nTrans(); n > 0 {
			for i := range n {
				putShapeHashPlanned(s, h, shapeSlotAbsent, IntValue(int64(sh.transKeys[i])), IntValue(int64(sh.transChilds[i])))
				sh.transKeys[i] = 0
				sh.transChilds[i] = arena.NullRef
			}
			sh.setNTrans(0)
		}
		putShapeHashPlanned(s, h, shapeSlotAbsent, kidVal, childVal)
	}
	sr.trackTrans(sh)
}

func (sr *shapeRegistry) commitTransitionInTx(s *State, tx *arena.ReserveTx, shRef arena.ObjRef, k *LuaString, kid uint64, plan shapeHashPlan) (*Shape, error) {
	sh := arena.AsSmall[Shape](s.arena, shRef)
	newHashRef, newNodesRef, ok := allocShapeHashBufsInTx(s, tx, plan)
	if !ok {
		return nil, s.memError()
	}
	child, err := sr.allocShapeInTx(s, tx, sh.self, sh.metaRef, sh.hdr.Flags&(shapeFlagMetaProxy|shapeFlagMetaProxyPoisoned), StringValue(k), sh.length, sh.length+1)
	if err != nil {
		freeShapeHashBufs(s.arena, newHashRef, newNodesRef)
		return nil, err
	}
	sr.linkTransition(s, sh, kid, child.self, plan, newHashRef, newNodesRef)
	return child, nil
}

//go:noinline
func (sr *shapeRegistry) transitionUnlimited(s *State, shRef arena.ObjRef, k *LuaString, kid uint64, knownSlot int) (*Shape, error) {
	plan, ok := planTransition(s.arena, arena.AsSmall[Shape](s.arena, shRef), kid, knownSlot)
	if !ok {
		return nil, s.memError()
	}
	var tx arena.ReserveTx
	return sr.commitTransitionInTx(s, &tx, shRef, k, kid, plan)
}

// WithMeta returns a shape having the exact same ordered keys as shRef (non-NullRef),
// but with metatable (or canonical __index proxy prototype when metaProxy is true) metaRef.
// metaRoot must be the live metatable Value so emergency GC keeps both the wrapper and its
// target prototype rooted across shape allocation.
func (sr *shapeRegistry) WithMeta(s *State, shRef, metaRef arena.ObjRef, metaProxy bool, rootObj, metaRoot Value) (arena.ObjRef, bool) {
	sh := arena.AsSmall[Shape](s.arena, shRef)
	if sh.metaRef == metaRef && sh.isMetaProxy() == metaProxy && !sh.isMetaProxyPoisoned() {
		return shRef, true
	}
	if sh.length == 0 {
		rootRef, rootKey, knownSlot := sr.lookupMetaRoot(s.arena, metaRef, metaProxy)
		if rootRef != arena.NullRef {
			return rootRef, true
		}
		return sr.withMetaSlow(s, shRef, metaRef, metaProxy, NilValue(), rootKey, knownSlot, rootObj, metaRoot)
	}
	key := packMetaKey(shRef, metaRef, metaProxy)
	if cached := metaHashGet(s.arena, sr.metaTransRef, key); cached != arena.NullRef {
		return cached, true
	}
	return sr.withMetaSlow(s, shRef, metaRef, metaProxy, key, NilValue(), shapeSlotUnknown, rootObj, metaRoot)
}

func (sr *shapeRegistry) allocMetaChainInTx(s *State, tx *arena.ReserveTx, curRef, metaRef arena.ObjRef, metaProxy, rootCreated bool, keys []Value, missIdx int) (firstRef, finalRef arena.ObjRef, err error) {
	var proxyFlags uint8
	tailStart := 0
	if rootCreated {
		if metaProxy {
			proxyFlags = shapeFlagMetaProxy
		}
		rootSh, aerr := sr.allocShapeInTx(s, tx, arena.NullRef, metaRef, proxyFlags, NilValue(), -1, 0)
		if aerr != nil {
			return arena.NullRef, arena.NullRef, aerr
		}
		firstRef = rootSh.self
		finalRef = rootSh.self
	} else {
		parent := arena.AsSmall[Shape](s.arena, curRef)
		proxyFlags = parent.hdr.Flags & (shapeFlagMetaProxy | shapeFlagMetaProxyPoisoned)
		firstChild, aerr := sr.allocShapeInTx(s, tx, curRef, parent.metaRef, proxyFlags, keys[missIdx], parent.length, parent.length+1)
		if aerr != nil {
			return arena.NullRef, arena.NullRef, aerr
		}
		firstRef = firstChild.self
		finalRef = firstChild.self
		tailStart = missIdx + 1
	}
	for i := tailStart; i < len(keys); i++ {
		kv := keys[i]
		pSh := arena.AsSmall[Shape](s.arena, finalRef)
		child, aerr := sr.allocShapeInTx(s, tx, finalRef, pSh.metaRef, proxyFlags, kv, pSh.length, pSh.length+1)
		if aerr != nil {
			return arena.NullRef, arena.NullRef, aerr
		}
		pSh = arena.AsSmall[Shape](s.arena, finalRef)
		pSh.transKeys[0] = s.asString(kv).ID
		pSh.transChilds[0] = child.self
		pSh.setNTrans(1)
		sr.trackTrans(pSh)
		finalRef = child.self
	}
	return firstRef, finalRef, nil
}

// withMetaSlow resolves or atomically constructs the target shape (root or full key chain)
// for WithMeta, reserving the full shape + hash plan upfront under s.memLimit > 0 so OOM
// leaves zero partial roots or hash allocations behind.
//
//go:noinline
func (sr *shapeRegistry) withMetaSlow(s *State, shRef, metaRef arena.ObjRef, metaProxy bool, key, initRootKey Value, initKnownSlot int, rootObj, metaRoot Value) (arena.ObjRef, bool) {
	var keysBuf [maxShapeProps]Value
	keys := arena.AsSmall[Shape](s.arena, shRef).FillKeys(s.arena, keysBuf[:0])

	var tx arena.ReserveTx
	var curRef arena.ObjRef
	var rootKey Value
	var plan shapeHashPlan
	var rootCreated bool
	var missIdx int
	for attempt := 0; ; attempt++ {
		var rootRef arena.ObjRef
		var knownSlot int
		if attempt == 0 && !initRootKey.IsNil() {
			rootKey = initRootKey
			knownSlot = initKnownSlot
		} else {
			rootRef, rootKey, knownSlot = sr.lookupMetaRoot(s.arena, metaRef, metaProxy)
		}
		curRef = rootRef
		rootCreated = rootRef == arena.NullRef
		missIdx = 0
		if !rootCreated {
			for missIdx < len(keys) {
				nextRef, slot := lookupTransitionRef(s.arena, arena.AsSmall[Shape](s.arena, curRef), s.asString(keys[missIdx]).ID)
				if nextRef == arena.NullRef {
					knownSlot = slot
					break
				}
				curRef = nextRef
				missIdx++
			}
			if missIdx == len(keys) {
				if !key.IsNil() {
					sr.tryMetaTransPutNoGC(s, key, curRef)
				}
				return curRef, true
			}
		}
		var ok bool
		if rootCreated {
			plan, ok = planShapeHashInsert(s.arena, sr.metaCacheRef, rootKey.Int(), 1, knownSlot, 0)
		} else {
			plan, ok = planTransition(s.arena, arena.AsSmall[Shape](s.arena, curRef), s.asString(keys[missIdx]).ID, knownSlot)
		}
		if !ok {
			s.memExceeded = true
			return shRef, false
		}
		if !s.allocCanFail() {
			tx = arena.ReserveTx{}
		} else if s.memLimit <= 0 {
			tx, _ = s.mem.BeginReserveNoGC(0, 0)
		} else {
			var sizesBuf [maxShapeProps + 3]int
			var oldBuf [1]arena.ObjRef
			sizes, oldRefs := appendShapeHashPlan(sizesBuf[:0], oldBuf[:0], plan, false)
			needShapes := len(keys) - missIdx
			if rootCreated {
				needShapes++
			}
			for range needShapes {
				sizes = append(sizes, int(unsafe.Sizeof(Shape{})))
			}
			var rerr error
			tx, rerr = s.tryBeginReplaceNoGC(sizes, oldRefs, 0, 0, 0)
			if rerr == errReserveNeedGC && !rootCreated && plan.mode == shapeHashRehash &&
				arena.AsSmall[Shape](s.arena, curRef).nTrans() < len(arena.AsSmall[Shape](s.arena, curRef).transKeys) {
				plan = shapeHashPlan{mode: shapeHashInlineOverflow, slot: shapeSlotAbsent}
				sizes = sizesBuf[:0]
				for range needShapes {
					sizes = append(sizes, int(unsafe.Sizeof(Shape{})))
				}
				tx, rerr = s.tryBeginReplaceNoGC(sizes, nil, 0, 0, 0)
			}
			if rerr != nil {
				if attempt > 0 || rerr != errReserveNeedGC {
					s.memExceeded = true
					return shRef, false
				}
				if !s.tryEmergencyGCWithRefs(gcRefOf(rootObj), gcRefOf(metaRoot), shRef, metaRef, arena.NullRef) {
					s.memExceeded = true
					return shRef, false
				}
				continue
			}
		}

		newHashRef, newNodesRef, ok := allocShapeHashBufsInTx(s, &tx, plan)
		if !ok {
			tx.Release(&s.mem)
			if attempt == 0 && s.hasMemResource && s.tryEmergencyGCWithRefs(gcRefOf(rootObj), gcRefOf(metaRoot), shRef, metaRef, arena.NullRef) {
				continue
			}
			s.memExceeded = true
			return shRef, false
		}
		firstRef, finalRef, err := sr.allocMetaChainInTx(s, &tx, curRef, metaRef, metaProxy, rootCreated, keys, missIdx)
		if err != nil {
			freeShapeHashBufs(s.arena, newHashRef, newNodesRef)
			tx.Release(&s.mem)
			if attempt == 0 && s.hasMemResource && s.tryEmergencyGCWithRefs(gcRefOf(rootObj), gcRefOf(metaRoot), shRef, metaRef, arena.NullRef) {
				continue
			}
			s.memExceeded = true
			return shRef, false
		}
		if rootCreated {
			commitMetaInsert(s, &sr.metaCacheRef, plan, newHashRef, newNodesRef, rootKey, firstRef)
		} else {
			sr.linkTransition(s, arena.AsSmall[Shape](s.arena, curRef), s.asString(keys[missIdx]).ID, firstRef, plan, newHashRef, newNodesRef)
		}
		tx.Release(&s.mem)
		if !rootCreated && !key.IsNil() {
			sr.tryMetaTransPutNoGC(s, key, finalRef)
		}
		return finalRef, true
	}
}

// icKind identifies what a per-PC inline cache entry caches.
type icKind uint8

const (
	icEmpty    icKind = iota
	icOwnSlot         // receiver.shape.id == shapeID => receiver.slots[slot]
	icProtoVal        // receiver.shape.id == shapeID && (noMeta || s.protoEpoch == epoch) => ic.val
	icAddSlot         // SETFIELD transition: receiver.shape.id == shapeID && (noMeta || s.protoEpoch == epoch) => targetShapeRef
	icEnvSlot         // GETTABUP on dict table: holderRef == t.self && holder.hash.dictGen == epoch => holder.nodes[slot].val
)

// polyEntry is a 40-byte noscan slot in a lazily-allocated 4-way polymorphic IC in State.arena.
// All cached references are weak Arena ObjRefs/Values swept in Collector PreSweep (zero weak.Pointer!).
type polyEntry struct {
	val            Value
	epoch          uint64
	shapeRef       arena.ObjRef
	targetShapeRef arena.ObjRef
	slot           int32
	kind           icKind
	noMeta         bool
	protoAbsent    bool
	_              byte
}

const (
	_ = uint(40 - unsafe.Sizeof(polyEntry{}))
	_ = uint(unsafe.Sizeof(polyEntry{}) - 40)
)

// ICEntry is a 48-byte noscan per-State, per-PC inline cache entry stored in State.arena.
// Monomorphic sites hit directly on t.shapeRef == ic.shapeRef with ZERO Shape deref and ZERO
// weak.Pointer barriers; polymorphic sites (2..4 shapes) lazily allocate a 160B Arena [4]polyEntry array.
type ICEntry struct {
	val            Value        // for icProtoVal (stored directly — noscan!)
	epoch          uint64       // protoEpoch or dictGen
	shapeRef       arena.ObjRef // receiver Shape ObjRef (swept in PreSweep before Shape reuse)
	targetShapeRef arena.ObjRef // for icAddSlot
	holderRef      arena.ObjRef // for icEnvSlot
	polyRef        arena.ObjRef // optional Arena [4]polyEntry
	slot           int32
	kind           icKind
	noMeta         bool
	protoAbsent    bool
	polyCount      uint8
}

const (
	_ = uint(48 - unsafe.Sizeof(ICEntry{}))
	_ = uint(unsafe.Sizeof(ICEntry{}) - 48)
)

func (ic *ICEntry) getTabUpFast(a *arena.Arena, t *Table) (Value, bool) {
	if ic.kind == icEnvSlot && ic.holderRef == t.self && t.hasHash() {
		h := arena.AsSmall[tableHash](a, t.storageRef)
		if ic.epoch == h.dictGen && h.nodesRef != arena.NullRef {
			v := (*hashNode)(unsafe.Add(a.PtrFast(h.nodesRef), uintptr(ic.slot)*unsafe.Sizeof(hashNode{}))).val
			if !v.IsNil() || ic.noMeta {
				return v, true
			}
		}
		return NilValue(), false
	}
	if ic.kind == icOwnSlot && t.shapeRef == ic.shapeRef {
		v := t.slotAt(a, int(ic.slot))
		if !v.IsNil() || ic.noMeta {
			return v, true
		}
	}
	return NilValue(), false
}

func (ic *ICEntry) setTabUpFast(s *State, t *Table, val Value) bool {
	if ic.kind == icEnvSlot && ic.holderRef == t.self && !t.isProto() && !val.IsNil() && t.hasHash() {
		h := arena.AsSmall[tableHash](s.arena, t.storageRef)
		if ic.epoch == h.dictGen && h.nodesRef != arena.NullRef {
			nd := (*hashNode)(unsafe.Add(s.arena.PtrFast(h.nodesRef), uintptr(ic.slot)*unsafe.Sizeof(hashNode{})))
			if !nd.val.IsNil() {
				nd.val = val
				if t.tmFlags != 0 {
					t.tmFlags = 0
				}
				if val.IsGCObject() && t.hdr.IsBlack() {
					s.barrierBackRef(t.self)
				}
				return true
			}
		}
	}
	return false
}

func (ic *ICEntry) getFieldFast(a *arena.Arena, t *Table, protoEpoch uint64) (Value, bool) {
	if t.shapeRef == ic.shapeRef {
		if ic.kind == icOwnSlot {
			v := t.slotAt(a, int(ic.slot))
			if !v.IsNil() || ic.noMeta || (ic.protoAbsent && protoEpoch == ic.epoch) {
				return v, true
			}
		} else if ic.kind == icProtoVal && (ic.noMeta || protoEpoch == ic.epoch) {
			return ic.val, true
		}
	}
	if ic.polyRef != arena.NullRef {
		return ic.getFieldPoly(a, t, protoEpoch)
	}
	return NilValue(), false
}

//go:noinline
func (ic *ICEntry) getFieldPoly(a *arena.Arena, t *Table, protoEpoch uint64) (Value, bool) {
	poly := (*[4]polyEntry)(a.PtrSmall(ic.polyRef))
	shRef := t.shapeRef
	for i := range int(ic.polyCount) {
		pe := &poly[i]
		if pe.shapeRef == shRef {
			if pe.kind == icOwnSlot {
				v := t.slotAt(a, int(pe.slot))
				if !v.IsNil() || pe.noMeta || (pe.protoAbsent && protoEpoch == pe.epoch) {
					return v, true
				}
			} else if pe.kind == icProtoVal && (pe.noMeta || protoEpoch == pe.epoch) {
				return pe.val, true
			}
			return NilValue(), false
		}
	}
	return NilValue(), false
}

func (ic *ICEntry) setFieldFast(s *State, t *Table, val Value, protoEpoch uint64) bool {
	if t.hdr.Flags&tblFlagIsProto == 0 {
		if t.shapeRef == ic.shapeRef {
			if ic.kind == icOwnSlot {
				sp := t.slotPtr(s.arena, int(ic.slot))
				if !sp.IsNil() || ic.noMeta || (ic.protoAbsent && protoEpoch == ic.epoch) {
					*sp = val
					if val.IsGCObject() && t.hdr.IsBlack() {
						s.barrierBackRef(t.self)
					}
					return true
				}
				return false
			}
			if ic.kind == icAddSlot {
				return ic.setAddSlotFast(s, t, val, protoEpoch)
			}
		} else if ic.polyRef != arena.NullRef {
			return ic.setFieldPoly(s, t, val, protoEpoch)
		}
	}
	return false
}

//go:noinline
func (ic *ICEntry) setAddSlotFast(s *State, t *Table, val Value, protoEpoch uint64) bool {
	if !val.IsNil() && (ic.noMeta || protoEpoch == ic.epoch) {
		slot := int(ic.slot)
		if ic.targetShapeRef != arena.NullRef && slot < int(t.slotsCap) {
			t.slotsLen = uint8(slot + 1)
			*t.slotPtr(s.arena, slot) = val
			t.shapeRef = ic.targetShapeRef
			if t.hdr.IsBlack() {
				s.barrierBackRef(t.self)
			}
			return true
		}
	}
	return false
}

//go:noinline
func (ic *ICEntry) setFieldPoly(s *State, t *Table, val Value, protoEpoch uint64) bool {
	a := s.arena
	poly := (*[4]polyEntry)(a.PtrSmall(ic.polyRef))
	shRef := t.shapeRef
	for i := range int(ic.polyCount) {
		pe := &poly[i]
		if pe.shapeRef == shRef {
			if pe.kind == icOwnSlot {
				sp := t.slotPtr(a, int(pe.slot))
				if !sp.IsNil() || pe.noMeta || (pe.protoAbsent && protoEpoch == pe.epoch) {
					*sp = val
					if val.IsGCObject() && t.hdr.IsBlack() {
						s.barrierBackRef(t.self)
					}
					return true
				}
			} else if pe.kind == icAddSlot && !val.IsNil() && (pe.noMeta || protoEpoch == pe.epoch) {
				slot := int(pe.slot)
				if pe.targetShapeRef != arena.NullRef && slot < int(t.slotsCap) {
					t.slotsLen = uint8(slot + 1)
					*t.slotPtr(a, slot) = val
					t.shapeRef = pe.targetShapeRef
					if t.hdr.IsBlack() {
						s.barrierBackRef(t.self)
					}
					return true
				}
			}
			return false
		}
	}
	return false
}

func (ic *ICEntry) setOwnSlot(shapeRef arena.ObjRef, slot int32, noMeta, protoAbsent bool, epoch uint64) {
	ic.kind = icOwnSlot
	ic.shapeRef = shapeRef
	ic.targetShapeRef = arena.NullRef
	ic.holderRef = arena.NullRef
	ic.val = NilValue()
	ic.slot = slot
	ic.noMeta = noMeta
	ic.protoAbsent = protoAbsent
	ic.epoch = epoch
}

func (ic *ICEntry) setProtoVal(shapeRef arena.ObjRef, v Value, epoch uint64, noMeta bool) {
	ic.kind = icProtoVal
	ic.shapeRef = shapeRef
	ic.targetShapeRef = arena.NullRef
	ic.holderRef = arena.NullRef
	ic.val = v
	ic.slot = 0
	ic.noMeta = noMeta
	ic.protoAbsent = false
	ic.epoch = epoch
}

func (ic *ICEntry) setAddSlot(shapeRef, targetRef arena.ObjRef, slot int32, epoch uint64, noMeta bool) {
	ic.kind = icAddSlot
	ic.shapeRef = shapeRef
	ic.targetShapeRef = targetRef
	ic.holderRef = arena.NullRef
	ic.val = NilValue()
	ic.slot = slot
	ic.epoch = epoch
	ic.noMeta = noMeta
	ic.protoAbsent = false
}

func (ic *ICEntry) setEnvSlot(a *arena.Arena, holderRef arena.ObjRef, dictGen uint64, slot int32, noMeta bool) {
	if ic.polyRef != arena.NullRef {
		a.Free(ic.polyRef)
	}
	*ic = ICEntry{
		kind:      icEnvSlot,
		holderRef: holderRef,
		epoch:     dictGen,
		slot:      slot,
		noMeta:    noMeta,
	}
}

// polySavePrimary inserts the displaced primary entry into the 4-way polymorphic cache in Arena.
func (ic *ICEntry) polySavePrimary(s *State) {
	if ic.kind != icOwnSlot && ic.kind != icProtoVal && ic.kind != icAddSlot {
		return
	}
	a := s.arena
	if ic.polyRef == arena.NullRef {
		byteLen := 4 * int(unsafe.Sizeof(polyEntry{}))
		ref, ok := s.tryAllocArenaNoGC(byteLen, true)
		if !ok {
			return
		}
		ic.polyRef = ref
	}
	poly := arena.SliceFast[polyEntry](a, ic.polyRef, 0, 4)
	for i := range int(ic.polyCount) {
		if poly[i].shapeRef == ic.shapeRef {
			poly[i] = polyEntry{
				shapeRef: ic.shapeRef, targetShapeRef: ic.targetShapeRef,
				val: ic.val, epoch: ic.epoch, slot: ic.slot, kind: ic.kind,
				noMeta: ic.noMeta, protoAbsent: ic.protoAbsent,
			}
			return
		}
	}
	idx := int(ic.polyCount)
	if idx >= 4 {
		idx = 3
	} else {
		ic.polyCount++
	}
	poly[idx] = polyEntry{
		shapeRef: ic.shapeRef, targetShapeRef: ic.targetShapeRef,
		val: ic.val, epoch: ic.epoch, slot: ic.slot, kind: ic.kind,
		noMeta: ic.noMeta, protoAbsent: ic.protoAbsent,
	}
}

// polyLookup searches the 4-way poly array for shapeRef; on hit, swaps it into the primary MRU slot.
func (ic *ICEntry) polyLookup(a *arena.Arena, shapeRef arena.ObjRef) bool {
	if ic.polyRef == arena.NullRef {
		return false
	}
	poly := (*[4]polyEntry)(a.PtrSmall(ic.polyRef))
	for i := range int(ic.polyCount) {
		pe := &poly[i]
		if pe.shapeRef == shapeRef {
			old := polyEntry{
				shapeRef: ic.shapeRef, targetShapeRef: ic.targetShapeRef,
				val: ic.val, epoch: ic.epoch, slot: ic.slot, kind: ic.kind,
				noMeta: ic.noMeta, protoAbsent: ic.protoAbsent,
			}
			ic.shapeRef = pe.shapeRef
			ic.targetShapeRef = pe.targetShapeRef
			ic.val = pe.val
			ic.epoch = pe.epoch
			ic.slot = pe.slot
			ic.kind = pe.kind
			ic.noMeta = pe.noMeta
			ic.protoAbsent = pe.protoAbsent
			*pe = old
			return true
		}
	}
	return false
}
