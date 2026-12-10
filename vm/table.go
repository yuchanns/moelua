package vm

import (
	"math"
	"math/bits"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

type arrKind uint8

const (
	arrEmpty   arrKind = iota
	arrInt             // homogeneous 1..N dense []int64 in Arena
	arrFloat           // homogeneous 1..N dense []float64 in Arena
	arrBool            // homogeneous 1..N dense []bool in Arena
	arrGeneric         // general 1..N []Value in Arena (may contain nil holes)
)

const (
	tblFlagIsProto       uint8 = 1 << 0
	tblFlagGCWeakCand    uint8 = 1 << 1
	tblFlagHasDeadKeys   uint8 = 1 << 2
	tblFlagTrackedHash   uint8 = 1 << 3
	tblFlagIndexProxy    uint8 = 1 << 4 // unmutated single-entry {__index = protoTable} proxy metatable
	tblFlagProxyPoisoned uint8 = 1 << 5 // proto table had one of its proxy metatables mutated in place
)

const (
	nodeEmpty uint8 = 0
	nodeLive  uint8 = 1
	nodeDead  uint8 = 2 // deleted tombstone (preserves probe chains & live next() keys; dead collectable keys swept in PreSweep)
)

// hashNode is a 40-byte noscan open-addressing hash slot stored inside State.arena.
type hashNode struct {
	key   Value // 16B
	val   Value // 16B
	state uint8 // 1B: nodeEmpty / nodeLive / nodeDead
	_     [7]byte
}

const (
	_ = uint(40 - unsafe.Sizeof(hashNode{}))
	_ = uint(unsafe.Sizeof(hashNode{}) - 40)
)

// tableHash is a 32-byte noscan hash/dict header stored inside State.arena.
// Pure record tables (Shape/slots) and pure dense arrays never allocate a tableHash.
type tableHash struct {
	nodesRef arena.ObjRef // 4B: raw Arena []hashNode (length == mask + 1)
	mask     uint32       // 4B
	dictGen  uint64       // 8B: bumped on rehash / structural change for _ENV IC
	count    int32        // 4B: live + dead slots (for load factor)
	live     int32        // 4B: active non-nil entries
	_        uint64       // 8B pad -> 32B exact
}

const (
	_ = uint(32 - unsafe.Sizeof(tableHash{}))
	_ = uint(unsafe.Sizeof(tableHash{}) - 32)
)

func (h *tableHash) nodesSlice(a *arena.Arena) []hashNode {
	if h.nodesRef == arena.NullRef {
		return nil
	}
	return arena.SliceFast[hashNode](a, h.nodesRef, 0, int(h.mask)+1)
}

func (h *tableHash) markDead(a *arena.Arena, slot int) {
	nd := &h.nodesSlice(a)[slot]
	nd.val = NilValue()
	nd.state = nodeDead
	h.live--
	h.dictGen++
}

// Table is an 80-byte zero-pointer (noscan, ptrdata == 0) Lua 5.5 table stored in State.arena.
// Supports both:
//   - Gate 1 (-tags moeluafaithful): hybrid Arena []Value array + open-addressing hash map
//   - Gate 2 (default): homogeneous Arena []int64 / []float64 / []bool arrays + Shape/slots + lazy dict fallback
type Table struct {
	hdr         arena.GCHeader // 8B: Next, Kind=gcKindTable, Mark, Class, Flags(tblFlag*)
	self        arena.ObjRef   // 4B: own ObjRef inside State.arena
	shapeRef    arena.ObjRef   // 4B: Shape ObjRef (NullRef in dict/faithful mode)
	metaRef     arena.ObjRef   // 4B: metatable Table ObjRef (NullRef if none)
	hashRef     arena.ObjRef   // 4B: raw Arena tableHash ObjRef (NullRef if none)
	arrRef      arena.ObjRef   // 4B: raw Arena backing array ObjRef (NullRef if arrEmpty)
	slotsRef    arena.ObjRef   // 4B: raw Arena []Value for record slots (NullRef => uses inlineSlots)
	arrLen      uint32         // 4B: active length of array part
	arrCap      uint32         // 4B: element capacity of arrRef
	arrHint     int32          // 4B: arrEmpty=>uint32 prealloc nseq hint; arrInt/Float/Bool=>-oldMaxLen for next(); arrGeneric=>Lua 5.5 lenhint
	slotsLen    uint8          // 1B: active record slots (0..64)
	slotsCap    uint8          // 1B: record slots capacity (2 when inline, <=64 when external)
	arrKind     arrKind        // 1B: discriminator for arrRef
	tmFlags     uint8          // 1B: negative metamethod cache (bits 0..5 for TMIndex..TMEq)
	inlineSlots [2]Value       // 32B: co-allocates up to 2 record fields inline inside the 80B Table!
}

// Compile-time assertion: sizeof(Table) == 80 bytes (exact Arena 80B slab class, ptrdata == 0).
const (
	_ = uint(80 - unsafe.Sizeof(Table{}))
	_ = uint(unsafe.Sizeof(Table{}) - 80)
)

// SelfRef returns the table's Arena ObjRef handle.
func (t *Table) SelfRef() uint32 { return uint32(t.self) }

func (t *Table) isProto() bool { return t.hdr.Flags&tblFlagIsProto != 0 }

func (t *Table) arrIntSlice(a *arena.Arena) []int64 {
	return arena.SliceFast[int64](a, t.arrRef, 0, int(t.arrLen))
}

func (t *Table) arrIntAt(a *arena.Arena, idx uint64) int64 {
	return *(*int64)(unsafe.Add(a.PtrFast(t.arrRef), uintptr(idx)*8))
}

func (t *Table) setArrIntAt(a *arena.Arena, idx uint64, v int64) {
	*(*int64)(unsafe.Add(a.PtrFast(t.arrRef), uintptr(idx)*8)) = v
}

func (t *Table) arrFloatSlice(a *arena.Arena) []float64 {
	return arena.SliceFast[float64](a, t.arrRef, 0, int(t.arrLen))
}

func (t *Table) arrFloatAt(a *arena.Arena, idx uint64) float64 {
	return *(*float64)(unsafe.Add(a.PtrFast(t.arrRef), uintptr(idx)*8))
}

func (t *Table) setArrFloatAt(a *arena.Arena, idx uint64, v float64) {
	*(*float64)(unsafe.Add(a.PtrFast(t.arrRef), uintptr(idx)*8)) = v
}

func (t *Table) arrBoolSlice(a *arena.Arena) []bool {
	return arena.SliceFast[bool](a, t.arrRef, 0, int(t.arrLen))
}

func (t *Table) arrBoolAt(a *arena.Arena, idx uint64) bool {
	return *(*bool)(unsafe.Add(a.PtrFast(t.arrRef), uintptr(idx)))
}

func (t *Table) setArrBoolAt(a *arena.Arena, idx uint64, v bool) {
	*(*bool)(unsafe.Add(a.PtrFast(t.arrRef), uintptr(idx))) = v
}

func (t *Table) arrValSlice(a *arena.Arena) []Value {
	return arena.SliceFast[Value](a, t.arrRef, 0, int(t.arrLen))
}

func (t *Table) arrValPtr(a *arena.Arena, idx uint64) *Value {
	return (*Value)(unsafe.Add(a.PtrFast(t.arrRef), uintptr(idx)*unsafe.Sizeof(Value{})))
}

func (t *Table) slotsSlice(a *arena.Arena) []Value {
	if t.slotsLen == 0 {
		return nil
	}
	if t.slotsRef == arena.NullRef {
		return t.inlineSlots[:t.slotsLen]
	}
	return arena.SliceFast[Value](a, t.slotsRef, 0, int(t.slotsLen))
}

func (t *Table) slotAt(a *arena.Arena, idx int) Value {
	if t.slotsRef == arena.NullRef {
		return t.inlineSlots[idx]
	}
	return *(*Value)(unsafe.Add(a.PtrSmall(t.slotsRef), uintptr(idx)*unsafe.Sizeof(Value{})))
}

func (t *Table) slotPtr(a *arena.Arena, idx int) *Value {
	if t.slotsRef == arena.NullRef {
		return &t.inlineSlots[idx]
	}
	return (*Value)(unsafe.Add(a.PtrSmall(t.slotsRef), uintptr(idx)*unsafe.Sizeof(Value{})))
}

func (s *State) allocArrBuf(elemSize, capElems int) (arena.ObjRef, error) {
	ref, err := s.arena.Alloc(elemSize * capElems)
	if err != nil {
		return arena.NullRef, err
	}
	s.collector.AddDebt(int64(s.arena.SlotSize(ref)))
	return ref, nil
}

const maxHashSize = 1 << 30 // MAXHSIZE (ltable.c:91,99)

func arenaAllocSize(n int64) int64 {
	if n <= 0 {
		return 0
	}
	if n > int64(math.MaxInt-(arena.Align-1)) {
		return n
	}
	_, sz := arena.SizeClassFor(int(n))
	return int64(sz)
}

// emptyArrHint returns the preallocated sequence hint when t.arrKind == arrEmpty.
// Stored in arrHint as a uint32 bit pattern so MAXASIZE (1<<31) does not overflow int32.
func (t *Table) emptyArrHint() int64 {
	if t.arrKind != arrEmpty {
		return 0
	}
	return int64(uint32(t.arrHint))
}

func (t *Table) consumeArrHint(s *State) {
	if hint := t.emptyArrHint(); hint > 0 {
		s.subExtraMem(hint * 8)
	}
	t.arrHint = 0
}

// tablePreallocBytes returns the exact backing-store bytes allocated by NewTable(nseq, nrec).
func tablePreallocBytes(nseq, nrec int64) int64 {
	structBytes := arenaAllocSize(int64(unsafe.Sizeof(Table{})))
	hashHdrBytes := arenaAllocSize(int64(unsafe.Sizeof(tableHash{})))
	var arrBytes, recBytes int64
	if OptimizeEnabled {
		if nseq > 0 {
			arrBytes = nseq * 8
		}
		if nrec > int64(len(Table{}.inlineSlots)) && nrec <= maxShapeProps {
			recBytes = arenaAllocSize(nrec * 16)
		} else if nrec > maxShapeProps {
			recBytes = hashHdrBytes + arenaAllocSize(int64(hashCapForNew(nrec))*int64(unsafe.Sizeof(hashNode{})))
		}
	} else {
		if nseq > 0 {
			arrBytes = arenaAllocSize(nseq * 16)
		}
		if nrec > 0 {
			recBytes = hashHdrBytes + arenaAllocSize(int64(hashCapForNew(nrec))*int64(unsafe.Sizeof(hashNode{})))
		}
	}
	return structBytes + arrBytes + recBytes
}

func (t *Table) arrGrowthDelta(s *State, nc int, elemSize int64) int64 {
	newBytes := arenaAllocSize(int64(nc) * elemSize)
	var oldBytes int64
	if t.arrRef != arena.NullRef {
		oldBytes = int64(s.arena.SlotSize(t.arrRef))
	}
	if newBytes <= oldBytes {
		return 0
	}
	return newBytes - oldBytes
}

func (t *Table) slotsGrowthDelta(s *State) int64 {
	newCap := min(max(int(t.slotsCap)*2, 4), maxShapeProps)
	newBytes := arenaAllocSize(int64(newCap) * 16)
	var oldBytes int64
	if t.slotsRef != arena.NullRef {
		oldBytes = int64(s.arena.SlotSize(t.slotsRef))
	}
	if newBytes <= oldBytes {
		return 0
	}
	return newBytes - oldBytes
}

func (s *State) freeArenaAux(ref arena.ObjRef) {
	if ref == arena.NullRef {
		return
	}
	if s.collector != nil {
		s.collector.SubDebt(int64(s.arena.SlotSize(ref)))
	}
	s.arena.Free(ref)
}

// TryNewTable allocates a Lua table after enforcing State memory limits and accounting
// the requested backing capacity. Suitable for host embedding APIs and table.create.
func (s *State) TryNewTable(nseq, nrec int) (*Table, error) {
	if nseq < 0 {
		nseq = 0
	}
	if nrec < 0 {
		nrec = 0
	}
	if int64(nrec) > maxHashSize || int64(nseq) > maxArrSize {
		return nil, errTableOverflow
	}
	actualBytes := tablePreallocBytes(int64(nseq), int64(nrec))
	if err := s.checkMem(actualBytes); err != nil {
		return nil, err
	}
	t := s.NewTable(nseq, nrec)
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	if t == nil {
		return nil, s.memError()
	}
	return t, nil
}

// NewTable allocates a noscan Lua table inside State.arena with sequence/record capacity hints.
func (s *State) NewTable(nseq, nrec int) *Table {
	ref, err := s.collector.Alloc(int(unsafe.Sizeof(Table{})), gcKindTable)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	t := arena.AsSmall[Table](s.arena, ref)
	t.self = ref
	t.inlineSlots[0] = NilValue()
	t.inlineSlots[1] = NilValue()
	if OptimizeEnabled {
		t.shapeRef = s.shapes.rootRef
		if nseq > 0 {
			t.arrHint = int32(uint32(nseq))
			hintBytes := int64(nseq) * 8
			s.extraMemBytes += hintBytes
			s.collector.AddDebt(hintBytes)
		}
		if nrec <= len(t.inlineSlots) {
			t.slotsCap = uint8(len(t.inlineSlots))
		} else if nrec <= maxShapeProps {
			sref, serr := s.allocArrBuf(16, nrec)
			if serr != nil {
				s.memExceeded = true
				return t
			}
			fillNil(arena.SliceFast[Value](s.arena, sref, 0, nrec))
			t.slotsRef = sref
			t.slotsCap = uint8(nrec)
		} else {
			t.shapeRef = arena.NullRef
			t.initHash(s, nrec)
		}
		return t
	}
	// Faithful mode (Gate 1): direct Arena []Value + hash table.
	if nseq > 0 {
		aref, aerr := s.allocArrBuf(16, nseq)
		if aerr != nil {
			s.memExceeded = true
			return t
		}
		fillNil(arena.SliceFast[Value](s.arena, aref, 0, nseq))
		t.arrRef = aref
		t.arrLen = uint32(nseq)
		t.arrCap = uint32(nseq)
		t.arrKind = arrGeneric
		t.arrHint = int32(nseq / 2)
	}
	if nrec > 0 {
		t.initHash(s, nrec)
	}
	return t
}

// newSmallRecordTable is the fast inlineable OP_NEWTABLE helper for empty/small record tables (<= 2 fields).
func (s *State) newSmallRecordTable() *Table {
	ref, err := s.collector.Alloc(int(unsafe.Sizeof(Table{})), gcKindTable)
	if err != nil {
		return nil
	}
	t := arena.AsSmall[Table](s.arena, ref)
	t.self = ref
	t.shapeRef = s.shapes.rootRef
	t.slotsCap = 2
	t.inlineSlots[0] = NilValue()
	t.inlineSlots[1] = NilValue()
	return t
}

// NewDictTable allocates a table directly in dict mode (ideal for _ENV / globals).
func (s *State) NewDictTable(nrec int) *Table {
	ref, err := s.collector.Alloc(int(unsafe.Sizeof(Table{})), gcKindTable)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	t := arena.AsSmall[Table](s.arena, ref)
	t.self = ref
	t.inlineSlots[0] = NilValue()
	t.inlineSlots[1] = NilValue()
	if nrec < 16 {
		nrec = 16
	}
	t.initHash(s, nrec)
	return t
}

func fillNil(vs []Value) {
	n := NilValue()
	for i := range vs {
		vs[i] = n
	}
}

func (t *Table) Metatable(s *State) *Table {
	if t == nil || t.metaRef == arena.NullRef {
		return nil
	}
	return arena.AsSmall[Table](s.arena, t.metaRef)
}

func (s *State) tableBarrier(t *Table, v Value) {
	if v.isGCObject() && t.hdr.Mark&arena.MarkBlack != 0 {
		s.barrierBackRef(t.self)
	}
}

// pureIndexProxyProto returns the target prototype table when mt is an unmutated
// single-entry {__index = protoTable} metatable whose prototype is not proxy-poisoned.
// Sharing Shapes on the target prototype prevents per-instance metatable wrappers
// (such as setmetatable(obj, {__index = Class})) from thrashing Shapes and ICs.
func (s *State) pureIndexProxyProto(mt *Table) *Table {
	if mt == nil || mt.metaRef != arena.NullRef || mt.arrLen != 0 || mt.hashRef != arena.NullRef ||
		mt.shapeRef == arena.NullRef || mt.slotsLen != 1 {
		return nil
	}
	sh := arena.AsSmall[Shape](s.arena, mt.shapeRef)
	if sh.length != 1 || sh.keyVal != StringValue(s.intern.tm(TMIndex)) {
		return nil
	}
	v := mt.slotAt(s.arena, 0)
	if !v.IsTable() {
		return nil
	}
	proto := s.asTable(v)
	if proto.hdr.Flags&tblFlagProxyPoisoned != 0 {
		return nil
	}
	return proto
}

// poisonIndexProxy marks mt's target prototype as proxy-poisoned and immediately releases
// metaRef edges on all live proxy Shapes targeting that prototype before mt is mutated.
func (s *State) poisonIndexProxy(mt *Table) {
	mt.hdr.Flags &^= tblFlagIndexProxy
	if mt.shapeRef != arena.NullRef && mt.slotsLen == 1 {
		if v := mt.slotAt(s.arena, 0); v.IsTable() {
			proto := s.asTable(v)
			proto.hdr.Flags |= tblFlagProxyPoisoned
			s.shapes.poisonProxyProto(s.arena, proto.self)
		}
	}
}

// onProtoMutate must be called BEFORE mutating a table with tblFlagIsProto set.
func (s *State) onProtoMutate(t *Table) {
	if t.hdr.Flags&tblFlagIndexProxy != 0 {
		s.poisonIndexProxy(t)
	}
	s.protoEpoch++
}

// SetMetatable sets t's metatable, updating Shape (in opt mode), tmFlags, proto flags,
// write barriers, weak-candidate flag, and Collector finalizer registration.
func (s *State) SetMetatable(t, mt *Table) {
	var mtRef arena.ObjRef
	var shapeMetaRef arena.ObjRef
	var shapeMetaProxy bool
	var proxyProto *Table
	if mt != nil {
		mtRef = mt.self
		if OptimizeEnabled && mt != t {
			proxyProto = s.pureIndexProxyProto(mt)
		}
		if proxyProto != nil {
			shapeMetaRef = proxyProto.self
			shapeMetaProxy = true
		} else {
			shapeMetaRef = mtRef
		}
	}
	var newShapeRef arena.ObjRef
	if OptimizeEnabled && t.shapeRef != arena.NullRef {
		var ok bool
		newShapeRef, ok = s.shapes.WithMeta(s, t.shapeRef, shapeMetaRef, shapeMetaProxy, TableValue(t), tableRefValue(mtRef))
		if !ok {
			s.memExceeded = true
			return
		}
	}
	if t.hdr.Flags&tblFlagIndexProxy != 0 {
		s.poisonIndexProxy(t)
	}
	if mt != nil {
		mt.markProto(s)
		if shapeMetaProxy {
			mt.hdr.Flags |= tblFlagIndexProxy
			proxyProto.markProto(s)
		} else {
			if idx := mt.RawGetStr(s, s.intern.tm(TMIndex)); idx.IsTable() {
				s.asTable(idx).markProto(s)
			}
			if nidx := mt.RawGetStr(s, s.intern.tm(TMNewIndex)); nidx.IsTable() {
				s.asTable(nidx).markProto(s)
			}
			s.registerFinalizable(t.self, mt)
			s.registerWeakCandidate(t, mt)
		}
	}
	t.metaRef = mtRef
	t.tmFlags = 0
	if OptimizeEnabled {
		if newShapeRef != arena.NullRef {
			t.shapeRef = newShapeRef
		}
		if t.isProto() {
			s.protoEpoch++
		}
	}
	if t.hdr.IsBlack() && (mtRef != arena.NullRef || newShapeRef != arena.NullRef) {
		s.collector.BarrierBack(t.self)
	}
}

func (t *Table) markProto(_ *State) {
	if t.hdr.Flags&tblFlagIsProto == 0 {
		t.hdr.Flags |= tblFlagIsProto
	}
}

func (t *Table) initHashCap(s *State, sz int) bool {
	if sz < 4 {
		sz = 4
	}
	nref, err := s.arena.AllocZeroed(sz * int(unsafe.Sizeof(hashNode{})))
	if err != nil {
		s.memExceeded = true
		return false
	}
	var h *tableHash
	if t.hashRef == arena.NullRef {
		href, herr := s.arena.AllocZeroed(int(unsafe.Sizeof(tableHash{})))
		if herr != nil {
			s.arena.Free(nref)
			s.memExceeded = true
			return false
		}
		s.collector.AddDebt(int64(s.arena.SlotSize(href)))
		t.hashRef = href
		h = arena.AsSmall[tableHash](s.arena, href)
	} else {
		h = arena.AsSmall[tableHash](s.arena, t.hashRef)
		if h.nodesRef != arena.NullRef {
			s.arena.Free(h.nodesRef)
		}
	}
	s.collector.AddDebt(int64(s.arena.SlotSize(nref)))
	h.nodesRef = nref
	h.mask = uint32(sz - 1)
	h.count = 0
	h.live = 0
	h.dictGen++
	t.hdr.Flags &^= tblFlagHasDeadKeys
	s.trackHashedTable(t.self)
	return true
}

func (t *Table) initHash(s *State, n int) bool {
	return t.initHashCap(s, hashCapForNew(int64(n)))
}

// hashCapForNew is the node count preallocated for a table created with room
// for nrec hash entries (lua_createtable / table.create). Callers reject
// nrec > maxHashSize as "table overflow" beforehand (matching ltable.c:611).
func hashCapForNew(nrec int64) int {
	if nrec <= 0 {
		return 0
	}
	if nrec >= maxHashSize {
		return maxHashSize
	}
	sz, _ := hashCapForLive(uint32(nrec), false)
	return sz
}

const (
	maxArrBits = 31
	maxArrSize = 1 << maxArrBits // MAXASIZE (ltable.c:70,84-85)
)

type tableCounters struct {
	nums    [maxArrBits + 1]uint32
	total   uint32
	na      uint32
	deleted bool
}

func ceilLog2(x uint32) int {
	if x <= 1 {
		return 0
	}
	return bits.Len32(x - 1)
}

func (ct *tableCounters) countInt(k int64) {
	if k >= 1 && k <= maxArrSize {
		ct.nums[ceilLog2(uint32(k))]++
		ct.na++
	}
}

func (t *Table) numUseArray(s *State, ct *tableCounters) {
	asize := t.arrLen
	if asize == 0 {
		return
	}
	if OptimizeEnabled && t.arrKind != arrGeneric {
		// Specialized homogeneous arrays (arrInt/arrFloat/arrBool) contain zero nils in [0..arrLen-1].
		i := uint32(1)
		for lg, ttlg := 0, uint32(1); lg <= maxArrBits; lg, ttlg = lg+1, ttlg<<1 {
			lim := ttlg
			if lim > asize {
				lim = asize
				if i > lim {
					break
				}
			}
			ct.nums[lg] += lim - i + 1
			i = lim + 1
		}
		ct.total += asize
		ct.na += asize
		return
	}
	var ause uint32
	i := uint32(1)
	arr := t.arrValSlice(s.arena)
	for lg, ttlg := 0, uint32(1); lg <= maxArrBits; lg, ttlg = lg+1, ttlg<<1 {
		lim := ttlg
		if lim > asize {
			lim = asize
			if i > lim {
				break
			}
		}
		var lc uint32
		for ; i <= lim; i++ {
			if !arr[i-1].IsNil() {
				lc++
			}
		}
		ct.nums[lg] += lc
		ause += lc
	}
	ct.total += ause
	ct.na += ause
}

func (t *Table) numUseHash(s *State, ct *tableCounters) {
	if t.hashRef == arena.NullRef {
		return
	}
	h := arena.AsSmall[tableHash](s.arena, t.hashRef)
	if h.nodesRef == arena.NullRef {
		return
	}
	nodes := h.nodesSlice(s.arena)
	var total uint32
	for i := range nodes {
		nd := &nodes[i]
		switch nd.state {
		case nodeLive:
			if !nd.val.IsNil() {
				total++
				if nd.key.isInt() {
					ct.countInt(nd.key.intVal())
				}
			}
		case nodeDead:
			ct.deleted = true
		}
	}
	ct.total += total
}

// computeSizes mirrors PUC-Rio Lua 5.5.1 ltable.c computesizes using arrayXhash(twotoi, a):
// twotoi <= a * 3 (>= 1/3 non-nil occupancy).
func (ct *tableCounters) computeSizes() uint32 {
	var a uint32
	var na uint32
	var optimal uint32
	for i, twotoi := 0, uint32(1); i <= maxArrBits && uint64(twotoi) <= uint64(ct.na)*3; i, twotoi = i+1, twotoi<<1 {
		nums := ct.nums[i]
		if nums > 0 {
			a += nums
			if uint64(twotoi) <= uint64(a)*3 {
				optimal = twotoi
				na = a
			}
		}
	}
	ct.na = na
	return optimal
}

func hashCapForLive(live uint32, deleted bool) (int, bool) {
	if live == 0 {
		return 0, true
	}
	need := uint64(live)
	if deleted {
		// Align with ltable.c:784-788: give hash 25% extra room when tombstones existed
		// so insertion-deletion-insertion workloads avoid immediate thrashing.
		need += need >> 2
	}
	sz := uint64(4)
	for need*10 >= sz*7 {
		if sz >= maxHashSize {
			// At MAXHSIZE nodes the table may fill up (see hashShouldRehash),
			// keeping one empty node so linear probes terminate.
			if uint64(live) >= maxHashSize {
				return 0, false
			}
			return maxHashSize, true
		}
		sz <<= 1
	}
	return int(sz), true
}

func readArrElem(a *arena.Arena, ref arena.ObjRef, kind arrKind, idx int) Value {
	if OptimizeEnabled {
		switch kind {
		case arrInt:
			return IntValue(*(*int64)(unsafe.Add(a.PtrFast(ref), uintptr(idx)*8)))
		case arrFloat:
			return FloatValue(*(*float64)(unsafe.Add(a.PtrFast(ref), uintptr(idx)*8)))
		case arrBool:
			return BoolValue(*(*bool)(unsafe.Add(a.PtrFast(ref), uintptr(idx))))
		case arrGeneric:
			return *(*Value)(unsafe.Add(a.PtrFast(ref), uintptr(idx)*unsafe.Sizeof(Value{})))
		default:
			return NilValue()
		}
	}
	return *(*Value)(unsafe.Add(a.PtrFast(ref), uintptr(idx)*unsafe.Sizeof(Value{})))
}

func (t *Table) putGenericArrAt(a *arena.Arena, idx uint32, val Value) {
	arr := arena.SliceFast[Value](a, t.arrRef, 0, int(t.arrCap))
	if idx >= t.arrLen {
		if idx > t.arrLen {
			fillNil(arr[t.arrLen:idx])
		}
		t.arrLen = idx + 1
	}
	arr[idx] = val
}

// rehash mirrors PUC-Rio ltable.c rehash: recomputes optimal array size (> 50% non-nil
// occupancy) and hash capacity (shrinking when live entries dropped), migrates entries
// across array/shape/hash atomically, and inserts the new non-nil (key, val) entry.
func (t *Table) rehash(s *State, key, val Value) bool {
	var ct tableCounters
	ct.total = 1 // extra key being inserted
	if key.isInt() {
		ct.countInt(key.intVal())
	}
	t.numUseHash(s, &ct)

	var newArrCap uint32
	recomputeArr := ct.na > 0
	if recomputeArr {
		t.numUseArray(s, &ct)
		newArrCap = ct.computeSizes()
	} else {
		newArrCap = t.arrCap
	}

	needHash := ct.total - ct.na
	demoteShape := false
	if needHash > 0 && OptimizeEnabled && t.shapeRef != arena.NullRef {
		demoteShape = true
		slots := t.slotsSlice(s.arena)
		for i := range slots {
			if !slots[i].IsNil() {
				needHash++
			}
		}
	}
	newHashCap, ok := hashCapForLive(needHash, ct.deleted)
	if !ok {
		s.tableOverflow = true
		return false
	}
	return t.resizeTable(s, recomputeArr, newArrCap, newHashCap, demoteShape, key, val)
}

func (t *Table) resizeTable(s *State, recomputeArr bool, newArrCap uint32, newHashCap int, demoteShape bool, key, val Value) bool {
	oldArrRef := t.arrRef
	oldArrKind := t.arrKind
	oldArrLen := t.arrLen
	oldArrCap := t.arrCap
	oldHashRef := t.hashRef
	var oldNodesRef arena.ObjRef
	var oldHashLen int
	if oldHashRef != arena.NullRef {
		h := arena.AsSmall[tableHash](s.arena, oldHashRef)
		oldNodesRef = h.nodesRef
		if oldNodesRef != arena.NullRef {
			oldHashLen = int(h.mask) + 1
		}
	}

	keyInArr := false
	var keyArrIdx uint32
	if recomputeArr && newArrCap > 0 && key.isInt() {
		ki := key.intVal()
		if ki >= 1 && uint64(ki) <= uint64(newArrCap) {
			keyInArr = true
			keyArrIdx = uint32(ki - 1)
		}
	}
	hashHasArrKeys := false
	if recomputeArr && newArrCap > 0 && oldNodesRef != arena.NullRef {
		nodes := arena.SliceFast[hashNode](s.arena, oldNodesRef, 0, oldHashLen)
		for idx := range nodes {
			nd := &nodes[idx]
			if nd.state == nodeLive && !nd.val.IsNil() && nd.key.isInt() {
				ki := nd.key.intVal()
				if ki >= 1 && uint64(ki) <= uint64(newArrCap) {
					hashHasArrKeys = true
					break
				}
			}
		}
	}
	hasIncomingArrKeys := keyInArr || hashHasArrKeys

	const (
		arrActionKeep = iota
		arrActionFree
		arrActionAlloc
	)
	arrAction := arrActionKeep
	newArrKind := oldArrKind
	var arrElemSize int64
	if recomputeArr {
		if newArrCap == 0 {
			if oldArrRef != arena.NullRef || t.emptyArrHint() > 0 {
				arrAction = arrActionFree
			}
			newArrKind = arrEmpty
		} else {
			isTyped := OptimizeEnabled && (oldArrKind == arrInt || oldArrKind == arrFloat || oldArrKind == arrBool)
			canKeepTyped := isTyped && !hasIncomingArrKeys && newArrCap >= oldArrLen
			if oldArrRef != arena.NullRef && newArrCap == oldArrCap && (!isTyped || canKeepTyped) {
				arrAction = arrActionKeep
				newArrKind = oldArrKind
			} else {
				arrAction = arrActionAlloc
				if canKeepTyped {
					newArrKind = oldArrKind
					switch oldArrKind {
					case arrInt, arrFloat:
						arrElemSize = 8
					case arrBool:
						arrElemSize = 1
					}
				} else {
					newArrKind = arrGeneric
					arrElemSize = 16
				}
			}
		}
	}

	if s.memCtrl {
		var newBytes, oldBytes int64
		switch arrAction {
		case arrActionAlloc:
			newBytes += arenaAllocSize(int64(newArrCap) * arrElemSize)
			if oldArrRef != arena.NullRef {
				oldBytes += int64(s.arena.SlotSize(oldArrRef))
			} else if hint := t.emptyArrHint(); hint > 0 {
				oldBytes += hint * 8
			}
		case arrActionFree:
			if oldArrRef != arena.NullRef {
				oldBytes += int64(s.arena.SlotSize(oldArrRef))
			} else if hint := t.emptyArrHint(); hint > 0 {
				oldBytes += hint * 8
			}
		}
		if newHashCap > 0 {
			if oldHashRef == arena.NullRef {
				newBytes += arenaAllocSize(int64(unsafe.Sizeof(tableHash{})))
			}
			newBytes += arenaAllocSize(int64(newHashCap) * int64(unsafe.Sizeof(hashNode{})))
		}
		if oldNodesRef != arena.NullRef {
			oldBytes += int64(s.arena.SlotSize(oldNodesRef))
		}
		if demoteShape && t.slotsRef != arena.NullRef {
			oldBytes += int64(s.arena.SlotSize(t.slotsRef))
		}
		if delta := newBytes - oldBytes; delta > 0 {
			if err := s.checkMemWithRoots(delta, TableValue(t), key, val); err != nil {
				s.memExceeded = true
				return false
			}
		}
	}

	// Atomically allocate all required new buffers before mutating t.
	var newNodesRef arena.ObjRef
	if newHashCap > 0 {
		var err error
		newNodesRef, err = s.arena.AllocZeroed(newHashCap * int(unsafe.Sizeof(hashNode{})))
		if err != nil {
			s.memExceeded = true
			return false
		}
		s.collector.AddDebt(int64(s.arena.SlotSize(newNodesRef)))
	}
	var newArrRef arena.ObjRef
	if arrAction == arrActionAlloc {
		var err error
		newArrRef, err = s.allocArrBuf(int(arrElemSize), int(newArrCap))
		if err != nil {
			if newNodesRef != arena.NullRef {
				s.arena.Free(newNodesRef)
			}
			s.memExceeded = true
			return false
		}
	}
	var newHashHdrRef arena.ObjRef
	if newHashCap > 0 && oldHashRef == arena.NullRef {
		var err error
		newHashHdrRef, err = s.arena.AllocZeroed(int(unsafe.Sizeof(tableHash{})))
		if err != nil {
			if newArrRef != arena.NullRef {
				s.arena.Free(newArrRef)
			}
			if newNodesRef != arena.NullRef {
				s.arena.Free(newNodesRef)
			}
			s.memExceeded = true
			return false
		}
		s.collector.AddDebt(int64(s.arena.SlotSize(newHashHdrRef)))
	}

	// Point of no return: install new hash buffer (keeping oldNodesRef until migrated).
	if newHashHdrRef != arena.NullRef {
		t.hashRef = newHashHdrRef
		s.trackHashedTable(t.self)
	}
	if t.hashRef != arena.NullRef {
		h := arena.AsSmall[tableHash](s.arena, t.hashRef)
		h.nodesRef = newNodesRef
		if newHashCap > 0 {
			h.mask = uint32(newHashCap - 1)
		} else {
			h.mask = 0
		}
		h.count = 0
		h.live = 0
		h.dictGen++
		t.hdr.Flags &^= tblFlagHasDeadKeys
	}

	// Update/migrate array part.
	switch arrAction {
	case arrActionFree:
		if oldArrRef != arena.NullRef {
			for j := uint32(0); j < oldArrLen; j++ {
				if v := readArrElem(s.arena, oldArrRef, oldArrKind, int(j)); !v.IsNil() {
					t.hashPutNoGrow(s, IntValue(int64(j)+1), v)
				}
			}
			s.freeArenaAux(oldArrRef)
		}
		t.consumeArrHint(s)
		t.arrRef = arena.NullRef
		t.arrLen = 0
		t.arrCap = 0
		t.arrKind = arrEmpty
	case arrActionAlloc:
		t.consumeArrHint(s)
		if newArrKind != arrGeneric {
			switch newArrKind {
			case arrInt:
				copy(arena.SliceFast[int64](s.arena, newArrRef, 0, int(newArrCap)),
					arena.SliceFast[int64](s.arena, oldArrRef, 0, int(oldArrLen)))
			case arrFloat:
				copy(arena.SliceFast[float64](s.arena, newArrRef, 0, int(newArrCap)),
					arena.SliceFast[float64](s.arena, oldArrRef, 0, int(oldArrLen)))
			case arrBool:
				copy(arena.SliceFast[bool](s.arena, newArrRef, 0, int(newArrCap)),
					arena.SliceFast[bool](s.arena, oldArrRef, 0, int(oldArrLen)))
			}
			if oldArrRef != arena.NullRef {
				s.freeArenaAux(oldArrRef)
			}
			t.arrRef = newArrRef
			t.arrCap = newArrCap
			t.arrKind = newArrKind
		} else {
			newArr := arena.SliceFast[Value](s.arena, newArrRef, 0, int(newArrCap))
			common := min(oldArrLen, newArrCap)
			if common > 0 {
				if !OptimizeEnabled || oldArrKind == arrGeneric {
					copy(newArr[:common], arena.SliceFast[Value](s.arena, oldArrRef, 0, int(common)))
				} else {
					for j := uint32(0); j < common; j++ {
						newArr[j] = readArrElem(s.arena, oldArrRef, oldArrKind, int(j))
					}
				}
			}
			for j := common; j < oldArrLen; j++ {
				if v := readArrElem(s.arena, oldArrRef, oldArrKind, int(j)); !v.IsNil() {
					t.hashPutNoGrow(s, IntValue(int64(j)+1), v)
				}
			}
			curLen := common
			for curLen > 0 && newArr[curLen-1].IsNil() {
				curLen--
			}
			if oldArrRef != arena.NullRef {
				s.freeArenaAux(oldArrRef)
			}
			t.arrRef = newArrRef
			t.arrLen = curLen
			t.arrCap = newArrCap
			t.arrKind = arrGeneric
			t.arrHint = int32(newArrCap / 2)
		}
	}

	// Demote shape slots into hash when needed.
	if demoteShape {
		sh := arena.AsSmall[Shape](s.arena, t.shapeRef)
		var keysBuf [maxShapeProps]Value
		keys := sh.FillKeys(s.arena, keysBuf[:0])
		slots := t.slotsSlice(s.arena)
		for idx, kv := range keys {
			if idx < len(slots) && !slots[idx].IsNil() {
				t.hashPutNoGrow(s, kv, slots[idx])
			}
		}
		t.shapeRef = arena.NullRef
		if t.slotsRef != arena.NullRef {
			s.freeArenaAux(t.slotsRef)
			t.slotsRef = arena.NullRef
		}
		t.slotsLen = 0
		t.slotsCap = 0
		t.inlineSlots[0] = NilValue()
		t.inlineSlots[1] = NilValue()
	}

	// Reinsert surviving old hash entries into new array/hash parts, then free old nodes.
	if oldNodesRef != arena.NullRef {
		oldNodes := arena.SliceFast[hashNode](s.arena, oldNodesRef, 0, oldHashLen)
		for idx := range oldNodes {
			nd := &oldNodes[idx]
			if nd.state != nodeLive || nd.val.IsNil() {
				continue
			}
			if recomputeArr && newArrCap > 0 && nd.key.isInt() {
				ki := nd.key.intVal()
				if ki >= 1 && uint64(ki) <= uint64(newArrCap) {
					t.putGenericArrAt(s.arena, uint32(ki-1), nd.val)
					continue
				}
			}
			t.hashPutNoGrow(s, nd.key, nd.val)
		}
		s.freeArenaAux(oldNodesRef)
	}

	// Insert the extra (key, val) entry.
	if keyInArr {
		t.putGenericArrAt(s.arena, keyArrIdx, val)
		s.tableBarrier(t, val)
	} else {
		t.hashPutNoGrow(s, key, val)
	}
	return true
}

// hashShouldRehash reports whether inserting one more key needs a rehash: past
// 70% occupancy (live keys plus tombstones), or, once the table has reached
// MAXHSIZE nodes and cannot grow further, only when it is full.
func hashShouldRehash(h *tableHash) bool {
	capN := uint64(h.mask) + 1
	used := uint64(h.count) + 1
	if capN >= maxHashSize {
		if used >= capN {
			return true
		}
	} else if used*10 >= capN*7 {
		return true
	}
	// Shrink/clean oversized sparse hash tables once >= 25% of capacity is tombstones
	// and live occupancy drops below 25%. Strictly O(1) amortized (requires >= cap/4
	// deletes since the last rehash) and guaranteed to shrink capacity by >= 2x.
	return capN >= 16 && uint64(h.count-h.live)*4 >= capN && (uint64(h.live)+1)*4 < capN
}

func (t *Table) insertNewKey(s *State, key, val Value) bool {
	if t.hashRef != arena.NullRef {
		h := arena.AsSmall[tableHash](s.arena, t.hashRef)
		if h.nodesRef != arena.NullRef && !hashShouldRehash(h) {
			t.hashPutNoGrow(s, key, val)
			return true
		}
	}
	return t.rehash(s, key, val)
}

func hashValue(s *State, v Value) uint32 {
	switch {
	case v.isInt():
		x := v.bits
		x ^= x >> 33
		x *= 0xff51afd7ed558ccd
		x ^= x >> 33
		return uint32(x)
	case v.IsString():
		return s.asString(v).hash(s)
	case v.IsFloat():
		f := v.floatVal()
		if f == 0 {
			return 0
		}
		x := math.Float64bits(f)
		x ^= x >> 33
		x *= 0xff51afd7ed558ccd
		return uint32(x ^ (x >> 33))
	case v.IsBool():
		if v.IsTrue() {
			return 1
		}
		return 2
	default:
		p := v.bits ^ (v.tag * 0x9e3779b97f4a7c15)
		p ^= p >> 33
		p *= 0xff51afd7ed558ccd
		return uint32(p ^ (p >> 33))
	}
}

func (t *Table) hashFindSlot(s *State, key Value) (int, bool) {
	if t.hashRef == arena.NullRef {
		return -1, false
	}
	h := arena.AsSmall[tableHash](s.arena, t.hashRef)
	if h.nodesRef == arena.NullRef {
		return -1, false
	}
	nodes := h.nodesSlice(s.arena)
	mask := h.mask
	idx := hashValue(s, key) & mask
	for {
		nd := &nodes[idx]
		if nd.state == nodeEmpty {
			return -1, false
		}
		if nd.state == nodeLive && s.RawEqual(nd.key, key) {
			return int(idx), true
		}
		idx = (idx + 1) & mask
	}
}

func (t *Table) hashFindStrSlot(s *State, k *LuaString) (int, bool) {
	if t.hashRef == arena.NullRef {
		return -1, false
	}
	h := arena.AsSmall[tableHash](s.arena, t.hashRef)
	if h.nodesRef == arena.NullRef {
		return -1, false
	}
	isShort := k.IsShort()
	if !isShort && k.Len <= maxShortStringLen {
		shortK, ok := s.intern.lookupExistingShort(s.StringOf(k))
		if !ok {
			return -1, false
		}
		k = shortK
		isShort = true
	}
	nodes := h.nodesSlice(s.arena)
	mask := h.mask
	idx := k.hash(s) & mask
	hasRef := k.self != arena.NullRef
	var kv Value
	if hasRef {
		kv = StringValue(k)
	}
	for {
		nd := &nodes[idx]
		if nd.state == nodeEmpty {
			return -1, false
		}
		if nd.state == nodeLive {
			if isShort {
				if hasRef && nd.key == kv {
					return int(idx), true
				}
			} else if nd.key.IsString() {
				if hasRef && nd.key == kv {
					return int(idx), true
				}
				other := s.asString(nd.key)
				if !other.IsShort() && other.Len == k.Len && s.StringOf(other) == s.StringOf(k) {
					return int(idx), true
				}
			}
		}
		idx = (idx + 1) & mask
	}
}

func (t *Table) rehashForSeed(s *State) {
	if t.hashRef == arena.NullRef {
		return
	}
	h := arena.AsSmall[tableHash](s.arena, t.hashRef)
	if h.nodesRef == arena.NullRef || h.live == 0 {
		return
	}
	nodes := h.nodesSlice(s.arena)
	hasStr := false
	for i := range nodes {
		if nodes[i].state == nodeLive && nodes[i].key.IsString() {
			hasStr = true
			break
		}
	}
	if !hasStr {
		return
	}
	sz := int(h.mask) + 1
	oldRef := h.nodesRef
	newRef, err := s.arena.AllocZeroed(sz * int(unsafe.Sizeof(hashNode{})))
	if err != nil {
		return
	}
	h.nodesRef = newRef
	h.count = 0
	h.live = 0
	h.dictGen++
	old := arena.SliceFast[hashNode](s.arena, oldRef, 0, sz)
	for i := range old {
		nd := &old[i]
		if nd.state == nodeLive && !nd.val.IsNil() {
			t.hashPutNoGrow(s, nd.key, nd.val)
		}
	}
	s.arena.Free(oldRef)
}

func (t *Table) hashPutNoGrow(s *State, key, val Value) int {
	h := arena.AsSmall[tableHash](s.arena, t.hashRef)
	nodes := h.nodesSlice(s.arena)
	mask := h.mask
	idx := hashValue(s, key) & mask
	firstDead := -1
	for {
		nd := &nodes[idx]
		if nd.state == nodeEmpty {
			target := int(idx)
			if firstDead >= 0 {
				target = firstDead
				h.dictGen++
			} else {
				h.count++
			}
			nodes[target] = hashNode{key: key, val: val, state: nodeLive}
			h.live++
			if t.hdr.IsBlack() && (key.isGCObject() || val.isGCObject()) {
				s.collector.BarrierBack(t.self)
			}
			return target
		}
		if nd.state == nodeDead {
			if firstDead < 0 {
				firstDead = int(idx)
			}
		} else if s.RawEqual(nd.key, key) {
			nd.val = val
			if val.isGCObject() && t.hdr.IsBlack() {
				s.collector.BarrierBack(t.self)
			}
			return int(idx)
		}
		idx = (idx + 1) & mask
	}
}

func (t *Table) hashSetChecked(s *State, key, val Value) (int, error) {
	if val.IsNil() {
		if slot, ok := t.hashFindSlot(s, key); ok {
			arena.AsSmall[tableHash](s.arena, t.hashRef).markDead(s.arena, slot)
			return slot, nil
		}
		return -1, nil
	}
	if slot, ok := t.hashFindSlot(s, key); ok {
		h := arena.AsSmall[tableHash](s.arena, t.hashRef)
		h.nodesSlice(s.arena)[slot].val = val
		if val.isGCObject() && t.hdr.IsBlack() {
			s.collector.BarrierBack(t.self)
		}
		return slot, nil
	}
	if t.hashRef != arena.NullRef {
		h := arena.AsSmall[tableHash](s.arena, t.hashRef)
		if h.nodesRef != arena.NullRef && !hashShouldRehash(h) {
			return t.hashPutNoGrow(s, key, val), nil
		}
	}
	if !t.rehash(s, key, val) {
		if s.tableOverflow {
			s.tableOverflow = false
			return -1, errTableOverflow
		}
		return -1, s.memError()
	}
	return 0, nil
}

// demoteToDict converts a Shape-mode table into a dict-mode hash table.
func (t *Table) demoteToDict(s *State, key, val Value) bool {
	if t.shapeRef == arena.NullRef {
		return true
	}
	sh := arena.AsSmall[Shape](s.arena, t.shapeRef)
	var keysBuf [maxShapeProps]Value
	keys := sh.FillKeys(s.arena, keysBuf[:0])
	slots := t.slotsSlice(s.arena)
	var live uint32
	for i := range slots {
		if !slots[i].IsNil() {
			live++
		}
	}
	sz, ok := hashCapForLive(live+1, false)
	if !ok {
		s.tableOverflow = true
		return false
	}
	if s.memCtrl {
		hashBytes := arenaAllocSize(int64(unsafe.Sizeof(tableHash{}))) +
			arenaAllocSize(int64(sz)*int64(unsafe.Sizeof(hashNode{})))
		var oldSlotBytes int64
		if t.slotsRef != arena.NullRef {
			oldSlotBytes = int64(s.arena.SlotSize(t.slotsRef))
		}
		delta := hashBytes - oldSlotBytes
		if delta > 0 {
			if err := s.checkMemWithRoots(delta, TableValue(t), key, val); err != nil {
				s.memExceeded = true
				return false
			}
		}
	}
	if !t.initHashCap(s, sz) {
		return false
	}
	slots = t.slotsSlice(s.arena)
	for i, kv := range keys {
		if i < len(slots) && !slots[i].IsNil() {
			t.hashPutNoGrow(s, kv, slots[i])
		}
	}
	t.shapeRef = arena.NullRef
	if t.slotsRef != arena.NullRef {
		s.freeArenaAux(t.slotsRef)
		t.slotsRef = arena.NullRef
	}
	t.slotsLen = 0
	t.slotsCap = 0
	t.inlineSlots[0] = NilValue()
	t.inlineSlots[1] = NilValue()
	return true
}

func (t *Table) appendSlot(s *State, val Value) bool {
	idx := int(t.slotsLen)
	if idx < int(t.slotsCap) {
		t.slotsLen = uint8(idx + 1)
		*t.slotPtr(s.arena, idx) = val
		return true
	}
	newCap := int(t.slotsCap) * 2
	if newCap < 4 {
		newCap = 4
	}
	if newCap > maxShapeProps {
		newCap = maxShapeProps
	}
	newRef, err := s.allocArrBuf(16, newCap)
	if err != nil {
		s.memExceeded = true
		return false
	}
	dst := arena.SliceFast[Value](s.arena, newRef, 0, newCap)
	if t.slotsLen > 0 {
		copy(dst, t.slotsSlice(s.arena))
	}
	fillNil(dst[idx+1:])
	dst[idx] = val
	if t.slotsRef != arena.NullRef {
		s.freeArenaAux(t.slotsRef)
	} else {
		t.inlineSlots[0] = NilValue()
		t.inlineSlots[1] = NilValue()
	}
	t.slotsRef = newRef
	t.slotsLen = uint8(idx + 1)
	t.slotsCap = uint8(newCap)
	return true
}

// RawGetStr looks up a LuaString key (fast path for GETFIELD/SELF/GETTABUP).
func (t *Table) RawGetStr(s *State, k *LuaString) Value {
	if !k.IsShort() {
		if k.Len <= maxShortStringLen {
			shortK, ok := s.intern.lookupExistingShort(s.StringOf(k))
			if !ok {
				return NilValue()
			}
			k = shortK
		} else if OptimizeEnabled && t.shapeRef != arena.NullRef {
			return NilValue()
		} else {
			if slot, ok := t.hashFindStrSlot(s, k); ok {
				return arena.AsSmall[tableHash](s.arena, t.hashRef).nodesSlice(s.arena)[slot].val
			}
			return NilValue()
		}
	}
	if OptimizeEnabled && t.shapeRef != arena.NullRef {
		if idx := arena.AsSmall[Shape](s.arena, t.shapeRef).Lookup(s, k); idx >= 0 {
			return t.slotAt(s.arena, int(idx))
		}
		return NilValue()
	}
	if slot, ok := t.hashFindStrSlot(s, k); ok {
		return arena.AsSmall[tableHash](s.arena, t.hashRef).nodesSlice(s.arena)[slot].val
	}
	return NilValue()
}

// RawGetGoString looks up a Go string key without interning unseen short strings or
// allocating Arena/heap objects for long strings.
func (t *Table) RawGetGoString(s *State, key string) Value {
	if len(key) <= maxShortStringLen {
		ls, ok := s.intern.lookupExistingShort(key)
		if !ok {
			return NilValue()
		}
		return t.RawGetStr(s, ls)
	}
	if t.hashRef == arena.NullRef {
		return NilValue()
	}
	h := arena.AsSmall[tableHash](s.arena, t.hashRef)
	if h.nodesRef == arena.NullRef {
		return NilValue()
	}
	nodes := h.nodesSlice(s.arena)
	mask := h.mask
	idx := hashString(key, s.intern.seed) & mask
	for {
		nd := &nodes[idx]
		if nd.state == nodeEmpty {
			return NilValue()
		}
		if nd.state == nodeLive && nd.key.IsString() {
			other := s.asString(nd.key)
			if !other.IsShort() && s.StringOf(other) == key {
				return nd.val
			}
		}
		idx = (idx + 1) & mask
	}
}

// RawDeleteGoString deletes a Go string key (setting it to nil) without allocating.
func (t *Table) RawDeleteGoString(s *State, key string) {
	if len(key) <= maxShortStringLen {
		ls, ok := s.intern.lookupExistingShort(key)
		if !ok {
			return
		}
		t.RawSetStr(s, ls, NilValue())
		return
	}
	if t.hashRef == arena.NullRef {
		return
	}
	h := arena.AsSmall[tableHash](s.arena, t.hashRef)
	if h.nodesRef == arena.NullRef {
		return
	}
	nodes := h.nodesSlice(s.arena)
	mask := h.mask
	idx := hashString(key, s.intern.seed) & mask
	for {
		nd := &nodes[idx]
		if nd.state == nodeEmpty {
			return
		}
		if nd.state == nodeLive && nd.key.IsString() {
			other := s.asString(nd.key)
			if !other.IsShort() && s.StringOf(other) == key {
				if t.isProto() {
					s.onProtoMutate(t)
				}
				h.markDead(s.arena, int(idx))
				t.hdr.Flags |= tblFlagHasDeadKeys
				s.hasDeadHashKeys = true
				return
			}
		}
		idx = (idx + 1) & mask
	}
}

// RawSetStr stores a LuaString key -> val.
func (t *Table) RawSetStr(s *State, k *LuaString, val Value) {
	if val.IsNone() {
		val = NilValue()
	}
	if !k.IsShort() && k.Len <= maxShortStringLen {
		if val.IsNil() {
			shortK, ok := s.intern.lookupExistingShort(s.StringOf(k))
			if !ok {
				return
			}
			k = shortK
		} else {
			shortK, err := s.normalizeShortExtKey(k, TableValue(t), val)
			if err != nil {
				s.memExceeded = true
				return
			}
			k = shortK
		}
	}
	if err := s.ensureWriteStrKeyHash(t, k, val.IsNil()); err != nil {
		return
	}
	if t.isProto() {
		s.onProtoMutate(t)
		if k == s.intern.tm(TMIndex) || k == s.intern.tm(TMNewIndex) {
			if val.IsTable() {
				s.asTable(val).markProto(s)
			}
		}
	}
	if t.tmFlags != 0 && k.IsShort() {
		t.tmFlags = 0
	}
	if OptimizeEnabled && t.shapeRef != arena.NullRef {
		if k.IsShort() {
			sh := arena.AsSmall[Shape](s.arena, t.shapeRef)
			if idx := sh.Lookup(s, k); idx >= 0 {
				*t.slotPtr(s.arena, int(idx)) = val
				s.tableBarrier(t, val)
				return
			}
			if val.IsNil() {
				return
			}
			next, serr := s.shapes.Transition(s, t.shapeRef, k, TableValue(t), val)
			if serr != nil {
				s.memExceeded = true
				return
			}
			if next != nil {
				if s.memCtrl && t.slotsLen == t.slotsCap {
					if delta := t.slotsGrowthDelta(s); delta > 0 {
						prevPinned := s.pinnedShapeRef
						s.pinnedShapeRef = next.self
						err := s.checkMemWithRoots(delta, TableValue(t), StringValue(k), val)
						s.pinnedShapeRef = prevPinned
						if err != nil {
							s.memExceeded = true
							return
						}
					}
				}
				if !t.appendSlot(s, val) {
					return
				}
				t.shapeRef = next.self
				if t.hdr.IsBlack() {
					s.collector.BarrierBack(t.self)
				}
				return
			}
		}
		if val.IsNil() {
			return
		}
		if !t.demoteToDict(s, StringValue(k), val) {
			return
		}
	}
	if val.IsNil() {
		// Delete via hashFindStrSlot directly so transient non-Arena long strings
		// from State.LookupString never enter StringValue(k).
		if slot, ok := t.hashFindStrSlot(s, k); ok {
			h := arena.AsSmall[tableHash](s.arena, t.hashRef)
			h.markDead(s.arena, slot)
			t.hdr.Flags |= tblFlagHasDeadKeys
			s.hasDeadHashKeys = true
		}
		return
	}
	if _, err := t.hashSetChecked(s, StringValue(k), val); err != nil {
		s.memExceeded = true
		return
	}
}

// RawGetInt looks up integer key i (1-based dense array fast path).
func (t *Table) RawGetInt(s *State, i int64) Value {
	if i >= 1 {
		idx := uint64(i - 1)
		if idx < uint64(t.arrLen) {
			if OptimizeEnabled {
				switch t.arrKind {
				case arrInt:
					return IntValue(t.arrIntSlice(s.arena)[idx])
				case arrFloat:
					return FloatValue(t.arrFloatSlice(s.arena)[idx])
				case arrBool:
					return BoolValue(t.arrBoolSlice(s.arena)[idx])
				case arrGeneric:
					return t.arrValSlice(s.arena)[idx]
				}
			} else {
				return t.arrValSlice(s.arena)[idx]
			}
		}
	}
	if t.hashRef == arena.NullRef {
		return NilValue()
	}
	if slot, ok := t.hashFindSlot(s, IntValue(i)); ok {
		return arena.AsSmall[tableHash](s.arena, t.hashRef).nodesSlice(s.arena)[slot].val
	}
	return NilValue()
}

func (t *Table) promoteArrToGeneric(s *State, val Value) bool {
	if s.memCtrl && t.arrKind != arrEmpty {
		capN := max(int(t.arrCap), int(t.arrLen))
		if delta := t.arrGrowthDelta(s, capN, 16); delta > 0 {
			if err := s.checkMemWithRoots(delta, TableValue(t), val, NilValue()); err != nil {
				s.memExceeded = true
				return false
			}
		}
	}
	if t.arrKind == arrEmpty {
		t.arrKind = arrGeneric
		return true
	}
	oldRef := t.arrRef
	oldKind := t.arrKind
	n := int(t.arrLen)
	capN := max(int(t.arrCap), n)
	newRef, err := s.allocArrBuf(16, capN)
	if err != nil {
		s.memExceeded = true
		return false
	}
	g := arena.SliceFast[Value](s.arena, newRef, 0, capN)
	switch oldKind {
	case arrInt:
		src := arena.SliceFast[int64](s.arena, oldRef, 0, n)
		for i, v := range src {
			g[i] = IntValue(v)
		}
	case arrFloat:
		src := arena.SliceFast[float64](s.arena, oldRef, 0, n)
		for i, v := range src {
			g[i] = FloatValue(v)
		}
	case arrBool:
		src := arena.SliceFast[bool](s.arena, oldRef, 0, n)
		for i, v := range src {
			g[i] = BoolValue(v)
		}
	}
	if capN > n {
		fillNil(g[n:])
	}
	if oldRef != arena.NullRef {
		s.freeArenaAux(oldRef)
	}
	if t.arrHint < 0 && -int64(t.arrHint) > int64(n) {
		t.arrLen = uint32(-int64(t.arrHint))
	}
	t.arrRef = newRef
	t.arrCap = uint32(capN)
	t.arrKind = arrGeneric
	t.arrHint = int32(n / 2)
	return true
}

func nextCap(cur, need int) int {
	c := cur * 2
	if c < 8 {
		c = 8
	}
	if c < need {
		c = need
	}
	return c
}

func (t *Table) migrateHashIntRange(s *State, oldLen, newLen int, skipIdx int64) {
	if t.hashRef == arena.NullRef {
		return
	}
	h := arena.AsSmall[tableHash](s.arena, t.hashRef)
	if h.live == 0 || h.nodesRef == arena.NullRef {
		return
	}
	arr := t.arrValSlice(s.arena)
	nodes := h.nodesSlice(s.arena)
	if newLen-oldLen <= len(nodes) {
		for k := oldLen + 1; k <= newLen; k++ {
			if slot, ok := t.hashFindSlot(s, IntValue(int64(k))); ok {
				nd := &nodes[slot]
				oldVal := nd.val
				h.markDead(s.arena, slot)
				if int64(k-1) != skipIdx {
					arr[k-1] = oldVal
				}
			}
		}
		return
	}
	for slot := range nodes {
		nd := &nodes[slot]
		if nd.state == nodeLive && nd.key.isInt() {
			k := nd.key.intVal()
			if k > int64(oldLen) && k <= int64(newLen) {
				oldVal := nd.val
				h.markDead(s.arena, slot)
				if k-1 != skipIdx {
					arr[k-1] = oldVal
				}
			}
		}
	}
}

func (t *Table) writeGenericInCap(s *State, idx int64, val Value) {
	oldLen := int(t.arrLen)
	newLen := int(idx) + 1
	t.arrLen = uint32(newLen)
	arr := t.arrValSlice(s.arena)
	if newLen > oldLen+1 {
		fillNil(arr[oldLen : newLen-1])
	}
	if t.hashRef != arena.NullRef {
		t.migrateHashIntRange(s, oldLen, newLen, idx)
	}
	arr[idx] = val
	s.tableBarrier(t, val)
}

// RawSetInt sets integer key i -> val.
func (t *Table) RawSetInt(s *State, i int64, val Value) {
	if val.IsNone() {
		val = NilValue()
	}
	if t.isProto() {
		s.onProtoMutate(t)
	}
	if t.hashRef != arena.NullRef && (i < 1 || uint64(i-1) >= uint64(t.arrLen)) {
		h := arena.AsSmall[tableHash](s.arena, t.hashRef)
		if h.live > 0 {
			if slot, ok := t.hashFindSlot(s, IntValue(i)); ok {
				if val.IsNil() {
					h.markDead(s.arena, slot)
				} else {
					h.nodesSlice(s.arena)[slot].val = val
					s.tableBarrier(t, val)
				}
				return
			}
		}
	}
	if OptimizeEnabled {
		if i >= 1 {
			idx := i - 1
			switch t.arrKind {
			case arrEmpty:
				if val.IsNil() {
					return
				}
				hint := t.emptyArrHint()
				if idx == 0 {
					c := max(int(hint), 8)
					hintCredit := hint * 8
					if val.isInt() {
						if s.memCtrl {
							if need := arenaAllocSize(int64(c)*8) - hintCredit; need > 0 {
								if err := s.checkMemWithRoots(need, TableValue(t), val, NilValue()); err != nil {
									s.memExceeded = true
									return
								}
							}
						}
						aref, err := s.allocArrBuf(8, c)
						if err != nil {
							s.memExceeded = true
							return
						}
						t.consumeArrHint(s)
						arena.SliceFast[int64](s.arena, aref, 0, c)[0] = val.intVal()
						t.arrRef = aref
						t.arrLen = 1
						t.arrCap = uint32(c)
						t.arrKind = arrInt
						return
					}
					if val.IsFloat() {
						if s.memCtrl {
							if need := arenaAllocSize(int64(c)*8) - hintCredit; need > 0 {
								if err := s.checkMemWithRoots(need, TableValue(t), val, NilValue()); err != nil {
									s.memExceeded = true
									return
								}
							}
						}
						aref, err := s.allocArrBuf(8, c)
						if err != nil {
							s.memExceeded = true
							return
						}
						t.consumeArrHint(s)
						arena.SliceFast[float64](s.arena, aref, 0, c)[0] = val.floatVal()
						t.arrRef = aref
						t.arrLen = 1
						t.arrCap = uint32(c)
						t.arrKind = arrFloat
						return
					}
					if val.IsBool() {
						if s.memCtrl {
							if need := arenaAllocSize(int64(c)) - hintCredit; need > 0 {
								if err := s.checkMemWithRoots(need, TableValue(t), val, NilValue()); err != nil {
									s.memExceeded = true
									return
								}
							}
						}
						aref, err := s.allocArrBuf(1, c)
						if err != nil {
							s.memExceeded = true
							return
						}
						t.consumeArrHint(s)
						arena.SliceFast[bool](s.arena, aref, 0, c)[0] = val.IsTrue()
						t.arrRef = aref
						t.arrLen = 1
						t.arrCap = uint32(c)
						t.arrKind = arrBool
						return
					}
					if s.memCtrl {
						if need := arenaAllocSize(int64(c)*16) - hintCredit; need > 0 {
							if err := s.checkMemWithRoots(need, TableValue(t), val, NilValue()); err != nil {
								s.memExceeded = true
								return
							}
						}
					}
					aref, err := s.allocArrBuf(16, c)
					if err != nil {
						s.memExceeded = true
						return
					}
					t.consumeArrHint(s)
					arr := arena.SliceFast[Value](s.arena, aref, 0, c)
					arr[0] = val
					t.arrRef = aref
					t.arrLen = 1
					t.arrCap = uint32(c)
					t.arrKind = arrGeneric
					t.arrHint = int32(hint / 2)
					s.tableBarrier(t, val)
					return
				}
				if hint > 0 && idx < hint {
					c := int(hint)
					hintCredit := hint * 8
					if s.memCtrl {
						if need := arenaAllocSize(int64(c)*16) - hintCredit; need > 0 {
							if err := s.checkMemWithRoots(need, TableValue(t), val, NilValue()); err != nil {
								s.memExceeded = true
								return
							}
						}
					}
					aref, err := s.allocArrBuf(16, c)
					if err != nil {
						s.memExceeded = true
						return
					}
					t.consumeArrHint(s)
					arr := arena.SliceFast[Value](s.arena, aref, 0, int(idx)+1)
					fillNil(arr)
					t.arrRef = aref
					t.arrLen = uint32(idx + 1)
					t.arrCap = uint32(c)
					t.arrKind = arrGeneric
					t.arrHint = int32(c / 2)
					t.migrateHashIntRange(s, 0, int(idx)+1, idx)
					arr[idx] = val
					s.tableBarrier(t, val)
					return
				}
			case arrInt:
				n := int64(t.arrLen)
				if idx < n {
					if val.isInt() {
						t.arrIntSlice(s.arena)[idx] = val.intVal()
						return
					}
					if val.IsNil() && idx == n-1 {
						if -int64(t.arrHint) < n {
							t.arrHint = -int32(n)
						}
						t.arrLen = uint32(n - 1)
						return
					}
					if !t.promoteArrToGeneric(s, val) {
						return
					}
					t.arrValSlice(s.arena)[idx] = val
					s.tableBarrier(t, val)
					return
				}
				if val.IsNil() {
					return
				}
				if idx == n && val.isInt() {
					if uint32(n) < t.arrCap {
						t.arrLen = uint32(n + 1)
						t.arrIntSlice(s.arena)[idx] = val.intVal()
						return
					}
					if t.hashRef == arena.NullRef {
						nc := nextCap(int(t.arrCap), int(n)+1)
						if s.memCtrl {
							if delta := t.arrGrowthDelta(s, nc, 8); delta > 0 {
								if err := s.checkMemWithRoots(delta, TableValue(t), val, NilValue()); err != nil {
									s.memExceeded = true
									return
								}
							}
						}
						newRef, err := s.allocArrBuf(8, nc)
						if err != nil {
							s.memExceeded = true
							return
						}
						grown := arena.SliceFast[int64](s.arena, newRef, 0, nc)
						copy(grown, t.arrIntSlice(s.arena))
						grown[idx] = val.intVal()
						if t.arrRef != arena.NullRef {
							s.freeArenaAux(t.arrRef)
						}
						t.arrRef = newRef
						t.arrLen = uint32(n + 1)
						t.arrCap = uint32(nc)
						return
					}
				} else if idx < int64(t.arrCap) {
					if !t.promoteArrToGeneric(s, val) {
						return
					}
					t.writeGenericInCap(s, idx, val)
					return
				}
			case arrFloat:
				n := int64(t.arrLen)
				if idx < n {
					if val.IsFloat() {
						t.arrFloatSlice(s.arena)[idx] = val.floatVal()
						return
					}
					if val.IsNil() && idx == n-1 {
						if -int64(t.arrHint) < n {
							t.arrHint = -int32(n)
						}
						t.arrLen = uint32(n - 1)
						return
					}
					if !t.promoteArrToGeneric(s, val) {
						return
					}
					t.arrValSlice(s.arena)[idx] = val
					s.tableBarrier(t, val)
					return
				}
				if val.IsNil() {
					return
				}
				if idx == n && val.IsFloat() {
					if uint32(n) < t.arrCap {
						t.arrLen = uint32(n + 1)
						t.arrFloatSlice(s.arena)[idx] = val.floatVal()
						return
					}
					if t.hashRef == arena.NullRef {
						nc := nextCap(int(t.arrCap), int(n)+1)
						if s.memCtrl {
							if delta := t.arrGrowthDelta(s, nc, 8); delta > 0 {
								if err := s.checkMemWithRoots(delta, TableValue(t), val, NilValue()); err != nil {
									s.memExceeded = true
									return
								}
							}
						}
						newRef, err := s.allocArrBuf(8, nc)
						if err != nil {
							s.memExceeded = true
							return
						}
						grown := arena.SliceFast[float64](s.arena, newRef, 0, nc)
						copy(grown, t.arrFloatSlice(s.arena))
						grown[idx] = val.floatVal()
						if t.arrRef != arena.NullRef {
							s.freeArenaAux(t.arrRef)
						}
						t.arrRef = newRef
						t.arrLen = uint32(n + 1)
						t.arrCap = uint32(nc)
						return
					}
				} else if idx < int64(t.arrCap) {
					if !t.promoteArrToGeneric(s, val) {
						return
					}
					t.writeGenericInCap(s, idx, val)
					return
				}
			case arrBool:
				n := int64(t.arrLen)
				if idx < n {
					if val.IsBool() {
						t.arrBoolSlice(s.arena)[idx] = val.IsTrue()
						return
					}
					if val.IsNil() && idx == n-1 {
						if -int64(t.arrHint) < n {
							t.arrHint = -int32(n)
						}
						t.arrLen = uint32(n - 1)
						return
					}
					if !t.promoteArrToGeneric(s, val) {
						return
					}
					t.arrValSlice(s.arena)[idx] = val
					s.tableBarrier(t, val)
					return
				}
				if val.IsNil() {
					return
				}
				if idx == n && val.IsBool() {
					if uint32(n) < t.arrCap {
						t.arrLen = uint32(n + 1)
						t.arrBoolSlice(s.arena)[idx] = val.IsTrue()
						return
					}
					if t.hashRef == arena.NullRef {
						nc := nextCap(int(t.arrCap), int(n)+1)
						if s.memCtrl {
							if delta := t.arrGrowthDelta(s, nc, 1); delta > 0 {
								if err := s.checkMemWithRoots(delta, TableValue(t), val, NilValue()); err != nil {
									s.memExceeded = true
									return
								}
							}
						}
						newRef, err := s.allocArrBuf(1, nc)
						if err != nil {
							s.memExceeded = true
							return
						}
						grown := arena.SliceFast[bool](s.arena, newRef, 0, nc)
						copy(grown, t.arrBoolSlice(s.arena))
						grown[idx] = val.IsTrue()
						if t.arrRef != arena.NullRef {
							s.freeArenaAux(t.arrRef)
						}
						t.arrRef = newRef
						t.arrLen = uint32(n + 1)
						t.arrCap = uint32(nc)
						return
					}
				} else if idx < int64(t.arrCap) {
					if !t.promoteArrToGeneric(s, val) {
						return
					}
					t.writeGenericInCap(s, idx, val)
					return
				}
			case arrGeneric:
				n := int64(t.arrLen)
				if idx < n {
					t.arrValSlice(s.arena)[idx] = val
					s.tableBarrier(t, val)
					return
				}
				if val.IsNil() {
					return
				}
				if idx < int64(t.arrCap) {
					t.writeGenericInCap(s, idx, val)
					return
				}
			}
		}
		if val.IsNil() {
			return
		}
		t.insertNewKey(s, IntValue(i), val)
		return
	}

	// Faithful mode (Gate 1).
	if i >= 1 {
		idx := i - 1
		if idx < int64(t.arrLen) {
			t.arrValSlice(s.arena)[idx] = val
			s.tableBarrier(t, val)
			return
		}
		if val.IsNil() {
			return
		}
		if idx < int64(t.arrCap) {
			t.writeGenericInCap(s, idx, val)
			return
		}
		if idx == 0 {
			t.rehash(s, IntValue(i), val)
			return
		}
	}
	if val.IsNil() {
		return
	}
	t.insertNewKey(s, IntValue(i), val)
}

// RawGet looks up any Lua Value key.
func (t *Table) RawGet(s *State, key Value) Value {
	switch {
	case key.isInt():
		return t.RawGetInt(s, key.intVal())
	case key.IsString():
		return t.RawGetStr(s, s.asString(key))
	case key.IsFloat():
		f := key.floatVal()
		if math.IsNaN(f) {
			return NilValue()
		}
		if i, ok := FloatToIntExact(f); ok {
			return t.RawGetInt(s, i)
		}
		if slot, ok := t.hashFindSlot(s, key); ok {
			return arena.AsSmall[tableHash](s.arena, t.hashRef).nodesSlice(s.arena)[slot].val
		}
		return NilValue()
	case key.IsNoneOrNil():
		return NilValue()
	default:
		if slot, ok := t.hashFindSlot(s, key); ok {
			return arena.AsSmall[tableHash](s.arena, t.hashRef).nodesSlice(s.arena)[slot].val
		}
		return NilValue()
	}
}

// RawSet sets any Lua Value key -> val (returns error on nil/NaN key or memory limit exceeded).
func (t *Table) RawSet(s *State, key, val Value) error {
	if val.IsNone() {
		val = NilValue()
	}
	switch {
	case key.isInt():
		t.RawSetInt(s, key.intVal(), val)
		return s.ConsumeMemErr()
	case key.IsString():
		ls := s.asString(key)
		if err := s.ensureWriteStrKeyHash(t, ls, val.IsNil()); err != nil {
			return err
		}
		t.RawSetStr(s, ls, val)
		return s.ConsumeMemErr()
	case key.IsFloat():
		f := key.floatVal()
		if math.IsNaN(f) {
			return s.runError("table index is NaN")
		}
		if i, ok := FloatToIntExact(f); ok {
			t.RawSetInt(s, i, val)
			return s.ConsumeMemErr()
		}
		if f == 0 {
			t.RawSetInt(s, 0, val)
			return s.ConsumeMemErr()
		}
		if t.isProto() {
			s.onProtoMutate(t)
		}
		if OptimizeEnabled && t.shapeRef != arena.NullRef {
			if val.IsNil() {
				return nil
			}
			if !t.demoteToDict(s, key, val) {
				return s.ConsumeMemErr()
			}
		}
		if _, err := t.hashSetChecked(s, key, val); err != nil {
			return err
		}
		return nil
	case key.IsNoneOrNil():
		return s.runError("table index is nil")
	default:
		if t.isProto() {
			s.onProtoMutate(t)
		}
		if OptimizeEnabled && t.shapeRef != arena.NullRef {
			if val.IsNil() {
				return nil
			}
			if !t.demoteToDict(s, key, val) {
				return s.ConsumeMemErr()
			}
		}
		slot, err := t.hashSetChecked(s, key, val)
		if err != nil {
			return err
		}
		if val.IsNil() && slot >= 0 && key.isGCObject() {
			t.hdr.Flags |= tblFlagHasDeadKeys
			s.hasDeadHashKeys = true
		}
		return nil
	}
}

// Len computes Lua 5.5's raw #t (ltable.c:luaH_getn with lenhint & maxvicinity = 4).
func (t *Table) Len(s *State) int64 {
	if OptimizeEnabled {
		switch t.arrKind {
		case arrInt, arrFloat, arrBool:
			n := int64(t.arrLen)
			if t.hashRef == arena.NullRef || t.RawGetInt(s, n+1).IsNil() {
				return n
			}
			return t.hashBorder(s, n)
		}
	}
	asize := t.arrLen
	if asize > 0 {
		const maxVicinity = 4
		arr := t.arrValSlice(s.arena)
		limit := uint32(t.arrHint)
		if limit > asize {
			limit = asize
		}
		if limit == 0 {
			limit = 1
		}
		if arr[limit-1].IsNil() {
			for range maxVicinity {
				if limit <= 1 {
					break
				}
				limit--
				if !arr[limit-1].IsNil() {
					t.arrHint = int32(limit)
					return int64(limit)
				}
			}
			lo, hi := uint32(0), limit
			for hi-lo > 1 {
				m := lo + (hi-lo)/2
				if arr[m-1].IsNil() {
					hi = m
				} else {
					lo = m
				}
			}
			t.arrHint = int32(lo)
			return int64(lo)
		}
		for range maxVicinity {
			if limit >= asize {
				break
			}
			limit++
			if arr[limit-1].IsNil() {
				t.arrHint = int32(limit - 1)
				return int64(limit - 1)
			}
		}
		if arr[asize-1].IsNil() {
			lo, hi := limit, asize
			for hi-lo > 1 {
				m := lo + (hi-lo)/2
				if arr[m-1].IsNil() {
					hi = m
				} else {
					lo = m
				}
			}
			t.arrHint = int32(lo)
			return int64(lo)
		}
		t.arrHint = int32(asize)
	}
	if t.hashRef == arena.NullRef || t.RawGetInt(s, int64(asize)+1).IsNil() {
		return int64(asize)
	}
	return t.hashBorder(s, int64(asize))
}

// hashBorder mirrors PUC-Rio Lua 5.5.1 ltable.c hash_search: randomized doubling
// using the state's hash seed plus O(log N) binary search up to math.MaxInt64.
func (t *Table) hashBorder(s *State, asize int64) int64 {
	i := uint64(asize) + 1 // caller ensures t[i] is present
	seed := s.intern.seed
	rnd := uint64(seed) | (uint64(seed*0x9e3779b1^uint32(t.self)) << 32)
	var n int
	if asize > 0 {
		n = ceilLog2(uint32(asize))
	}
	mask := (uint64(1) << n) - 1
	incr := (rnd & mask) + 1
	j := i + 1
	if incr <= uint64(math.MaxInt64)-i {
		j = i + incr
	}
	rnd >>= n
	for !t.RawGetInt(s, int64(j)).IsNil() {
		i = j
		if j <= uint64(math.MaxInt64)/2-1 {
			j = j*2 + (rnd & 1)
			rnd >>= 1
		} else {
			j = uint64(math.MaxInt64)
			if t.RawGetInt(s, int64(j)).IsNil() {
				break
			}
			return int64(j)
		}
	}
	for j-i > 1 {
		m := i + (j-i)/2
		if t.RawGetInt(s, int64(m)).IsNil() {
			j = m
		} else {
			i = m
		}
	}
	return int64(i)
}

// hashFindSlotForNext finds key in t.hash.nodes including dead/tombstoned keys (needed by Lua's next()).
func (t *Table) hashFindSlotForNext(s *State, key Value) (int, bool) {
	if t.hashRef == arena.NullRef {
		return -1, false
	}
	h := arena.AsSmall[tableHash](s.arena, t.hashRef)
	if h.nodesRef == arena.NullRef {
		return -1, false
	}
	if key.IsFloat() {
		if _, ok := FloatToIntExact(key.floatVal()); ok {
			return -1, false
		}
	}
	nodes := h.nodesSlice(s.arena)
	mask := h.mask
	idx := hashValue(s, key) & mask
	for {
		nd := &nodes[idx]
		if nd.state == nodeEmpty {
			return -1, false
		}
		if !nd.key.isDeadKey() && s.RawEqual(nd.key, key) {
			return int(idx), true
		}
		idx = (idx + 1) & mask
	}
}

// Next implements Lua's next(t, key) across array, shape slots, and hash nodes.
func (t *Table) Next(s *State, key Value) (Value, Value, error) {
	arrLen := int(t.arrLen)
	startPhase := 0 // 0=array, 1=shape, 2=hash
	startIdx := 0

	if !key.IsNil() {
		found := false
		if key.isInt() {
			i := key.intVal()
			nextArrBound := int64(arrLen)
			if t.arrRef != arena.NullRef && t.arrHint < 0 && -int64(t.arrHint) > nextArrBound {
				nextArrBound = -int64(t.arrHint)
			}
			if i >= 1 && i <= nextArrBound {
				startPhase = 0
				startIdx = int(i)
				found = true
			}
		}
		if !found && key.IsString() {
			ls := s.asString(key)
			if !ls.IsShort() && ls.Len <= maxShortStringLen {
				shortK, ok := s.intern.lookupExistingShort(s.StringOf(ls))
				if !ok {
					return NilValue(), NilValue(), s.runError("invalid key to 'next'")
				}
				ls = shortK
				key = StringValue(shortK)
			}
			if OptimizeEnabled && t.shapeRef != arena.NullRef && ls.IsShort() {
				if slot := arena.AsSmall[Shape](s.arena, t.shapeRef).Lookup(s, ls); slot >= 0 {
					startPhase = 1
					startIdx = int(slot) + 1
					found = true
				}
			}
		}
		if !found {
			if slot, ok := t.hashFindSlotForNext(s, key); ok {
				startPhase = 2
				startIdx = slot + 1
				found = true
			}
		}
		if !found {
			return NilValue(), NilValue(), s.runError("invalid key to 'next'")
		}
	}

	if startPhase == 0 {
		for idx := startIdx; idx < arrLen; idx++ {
			v := t.arrAt(s.arena, idx)
			if !v.IsNil() {
				return IntValue(int64(idx + 1)), v, nil
			}
		}
		startPhase = 1
		startIdx = 0
	}
	if startPhase == 1 {
		if OptimizeEnabled && t.shapeRef != arena.NullRef {
			sh := arena.AsSmall[Shape](s.arena, t.shapeRef)
			if sh.length > 0 {
				slots := t.slotsSlice(s.arena)
				limit := min(int(sh.length), len(slots))
				for idx := startIdx; idx < limit; idx++ {
					if !slots[idx].IsNil() {
						if kv := sh.KeyAt(s.arena, idx); !kv.IsNil() {
							return kv, slots[idx], nil
						}
					}
				}
			}
		}
		startPhase = 2
		startIdx = 0
	}
	if t.hashRef != arena.NullRef {
		h := arena.AsSmall[tableHash](s.arena, t.hashRef)
		nodes := h.nodesSlice(s.arena)
		for idx := startIdx; idx < len(nodes); idx++ {
			nd := &nodes[idx]
			if nd.state == nodeLive && !nd.val.IsNil() {
				return nd.key, nd.val, nil
			}
		}
	}
	return NilValue(), NilValue(), nil
}

func (t *Table) arrAt(a *arena.Arena, idx int) Value {
	if OptimizeEnabled {
		switch t.arrKind {
		case arrInt:
			return IntValue(t.arrIntSlice(a)[idx])
		case arrFloat:
			return FloatValue(t.arrFloatSlice(a)[idx])
		case arrBool:
			return BoolValue(t.arrBoolSlice(a)[idx])
		case arrGeneric:
			return t.arrValSlice(a)[idx]
		default:
			return NilValue()
		}
	}
	return t.arrValSlice(a)[idx]
}
