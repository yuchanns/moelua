package vm

import (
	"fmt"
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
	tblFlagIsProtoBit          = 0
	tblFlagIsProto       uint8 = 1 << tblFlagIsProtoBit
	tblFlagGCWeakCand    uint8 = 1 << 1
	tblFlagHasDeadKeys   uint8 = 1 << 2
	tblFlagHasHashBit          = 3
	tblFlagHasHash       uint8 = 1 << tblFlagHasHashBit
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
	hdr      arena.WorkHeader // 12B: Next, Kind=gcKindTable, Mark, Class, Flags(tblFlag*)
	self     arena.ObjRef     // 4B: own ObjRef inside State.arena
	shapeRef arena.ObjRef     // 4B: Shape ObjRef (NullRef in dict/faithful mode)
	metaRef  arena.ObjRef     // 4B: metatable Table ObjRef (NullRef if none)
	arrRef   arena.ObjRef     // 4B: raw Arena backing array ObjRef (NullRef if arrEmpty)
	// A record owns external slots or uses inlineSlots. Demotion replaces
	// external slots with a tableHash and sets tblFlagHasHash.
	storageRef  arena.ObjRef
	arrLen      uint32   // 4B: active length of array part
	arrCap      uint32   // 4B: element capacity of arrRef
	arrHint     int32    // 4B: preallocated capacity hint (>0 when arrRef==0) or -highWater (<0 when arrRef!=0)
	slotsLen    uint8    // 1B: active record slots (0..64)
	slotsCap    uint8    // 1B: record slots capacity (2 when inline, <=64 when external)
	arrKind     arrKind  // 1B: discriminator for arrRef
	tmFlags     uint8    // 1B: negative metamethod cache (bits 0..5 for TMIndex..TMEq)
	inlineSlots [2]Value // 32B: co-allocates up to 2 record fields inline inside the 80B Table!
}

// Compile-time assertion: sizeof(Table) == 80 bytes (exact Arena 80B slab class, ptrdata == 0).
const (
	_ = uint(80 - unsafe.Sizeof(Table{}))
	_ = uint(unsafe.Sizeof(Table{}) - 80)
)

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
	if t.storageRef == arena.NullRef {
		return t.inlineSlots[:t.slotsLen]
	}
	return arena.SliceFast[Value](a, t.storageRef, 0, int(t.slotsLen))
}

func (t *Table) slotAt(a *arena.Arena, idx int) Value {
	if t.storageRef == arena.NullRef {
		return t.inlineSlots[idx]
	}
	return *(*Value)(unsafe.Add(a.PtrSmall(t.storageRef), uintptr(idx)*unsafe.Sizeof(Value{})))
}

func (t *Table) slotPtr(a *arena.Arena, idx int) *Value {
	if t.storageRef == arena.NullRef {
		return &t.inlineSlots[idx]
	}
	return (*Value)(unsafe.Add(a.PtrSmall(t.storageRef), uintptr(idx)*unsafe.Sizeof(Value{})))
}

func safeAddInt64(a, b int64) int64 {
	if a < 0 || b < 0 || a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func (s *State) allocArrBufInTx(tx *arena.ReserveTx, elemSize, capElems int) (arena.ObjRef, error) {
	if elemSize <= 0 || capElems <= 0 || capElems > arena.MaxAllocSize/elemSize {
		return arena.NullRef, s.memError()
	}
	ref, err := s.arena.AllocInTx(tx, elemSize*capElems, false)
	if err != nil {
		return arena.NullRef, s.memError()
	}
	return ref, nil
}

func hashCapFor(nrec int64) int64 {
	if nrec <= 0 {
		return 0
	}
	if nrec >= maxHashSize/2 {
		return maxHashSize
	}
	sz := int64(4)
	need := nrec * 2
	for sz < need {
		if sz >= maxHashSize {
			return maxHashSize
		}
		sz <<= 1
	}
	return sz
}

func (t *Table) consumeArrHint(s *State) {
	if t.arrHint > 0 {
		s.subExtraMem(int64(t.arrHint) * 8)
	}
	t.arrHint = 0
}

func (t *Table) materializeArr(s *State, elemSize, c int, val Value) (arena.ObjRef, bool) {
	if s.memLimit > 0 {
		return t.materializeArrLimited(s, elemSize, c, val)
	}
	if c <= 0 || c > arena.MaxAllocSize/elemSize {
		s.memExceeded = true
		return arena.NullRef, false
	}
	aref, err := s.arena.Alloc(elemSize * c)
	if err != nil {
		s.memExceeded = true
		return arena.NullRef, false
	}
	if t.arrHint > 0 {
		t.consumeArrHint(s)
	}
	return aref, true
}

//go:noinline
func (t *Table) materializeArrLimited(s *State, elemSize, c int, val Value) (arena.ObjRef, bool) {
	if elemSize <= 0 || c <= 0 || c > arena.MaxAllocSize/elemSize {
		s.memExceeded = true
		return arena.NullRef, false
	}
	var sizes [1]int
	sizes[0] = elemSize * c
	var hintCredit int64
	if t.arrHint > 0 {
		hintCredit = int64(t.arrHint) * 8
	}
	tx, err := s.beginReplaceTxWithRoots(sizes[:], nil, 0, hintCredit, TableValue(t), val, NilValue())
	if err != nil {
		s.memExceeded = true
		return arena.NullRef, false
	}
	defer tx.Release(&s.mem)
	aref, err := s.allocArrBufInTx(&tx, elemSize, c)
	if err != nil {
		s.memExceeded = true
		return arena.NullRef, false
	}
	t.consumeArrHint(s)
	return aref, true
}

// NewTable allocates a Lua table after checking its capacity and State memory budget.
func (s *State) NewTable(nseq, nrec int) (*Table, error) {
	if nseq < 0 {
		nseq = 0
	}
	if nrec < 0 {
		nrec = 0
	}
	if int64(nrec) > maxHashSize || int64(nseq) > maxArrSize {
		return nil, fmt.Errorf("table overflow")
	}
	if s.memLimit > 0 {
		return s.newTableLimited(nseq, nrec)
	}
	return s.newTableInTx(nil, nseq, nrec)
}

//go:noinline
func (s *State) newTableLimited(nseq, nrec int) (*Table, error) {
	var sizesBuf [4]int
	sizes := sizesBuf[:0]
	sizes = append(sizes, int(unsafe.Sizeof(Table{})))
	var hintBytes, extraCheck int64
	if OptimizeEnabled {
		if nseq > 0 && nseq <= math.MaxInt32 {
			hintBytes = int64(nseq) * 8
			extraCheck = hintBytes // enforce worst-case 16B/elem sequence cap up front
		} else if nseq > math.MaxInt32 {
			if nseq > arena.MaxAllocSize/16 {
				return nil, s.memError()
			}
			sizes = append(sizes, nseq*16)
		}
		if nrec > len(Table{}.inlineSlots) && nrec <= maxShapeProps {
			sizes = append(sizes, nrec*16)
		} else if nrec > maxShapeProps {
			sz := int(hashCapFor(int64(nrec)))
			if sz > arena.MaxAllocSize/int(unsafe.Sizeof(hashNode{})) {
				return nil, s.memError()
			}
			sizes = append(sizes, int(unsafe.Sizeof(tableHash{})), sz*int(unsafe.Sizeof(hashNode{})))
		}
	} else {
		if nseq > 0 {
			if nseq > arena.MaxAllocSize/16 {
				return nil, s.memError()
			}
			sizes = append(sizes, nseq*16)
		}
		if nrec > 0 {
			sz := int(hashCapFor(int64(nrec)))
			if sz > arena.MaxAllocSize/int(unsafe.Sizeof(hashNode{})) {
				return nil, s.memError()
			}
			sizes = append(sizes, int(unsafe.Sizeof(tableHash{})), sz*int(unsafe.Sizeof(hashNode{})))
		}
	}
	tx, err := s.beginReplaceTxWithRoots(sizes, nil, safeAddInt64(hintBytes, extraCheck), 0, NilValue(), NilValue(), NilValue())
	if err != nil {
		return nil, err
	}
	defer tx.Release(&s.mem)
	return s.newTableInTx(&tx, nseq, nrec)
}

func (s *State) newTableInTx(tx *arena.ReserveTx, nseq, nrec int) (*Table, error) {
	var (
		ref arena.ObjRef
		err error
	)
	if tx != nil {
		ref, err = s.collector.AllocInTx(tx, int(unsafe.Sizeof(Table{})), gcKindTable)
	} else {
		ref, err = s.collector.Alloc(int(unsafe.Sizeof(Table{})), gcKindTable)
	}
	if err != nil {
		return nil, s.memError()
	}
	t := arena.AsSmall[Table](s.arena, ref)
	t.self = ref
	t.inlineSlots[0] = NilValue()
	t.inlineSlots[1] = NilValue()
	if OptimizeEnabled {
		t.shapeRef = s.shapes.rootRef
		if nseq > 0 && nseq <= math.MaxInt32 {
			if err := s.addExtraMemInTx(tx, int64(nseq)*8, true); err != nil {
				return nil, err
			}
			t.arrHint = int32(nseq)
		} else if nseq > math.MaxInt32 {
			aref, aerr := s.allocArrBufInTx(tx, 16, nseq)
			if aerr != nil {
				return nil, s.memError()
			}
			fillNil(arena.SliceFast[Value](s.arena, aref, 0, nseq))
			t.arrRef = aref
			t.arrLen = uint32(nseq)
			t.arrCap = uint32(nseq)
			t.arrKind = arrGeneric
		}
		if nrec <= len(t.inlineSlots) {
			t.slotsCap = uint8(len(t.inlineSlots))
		} else if nrec <= maxShapeProps {
			sref, serr := s.allocArrBufInTx(tx, 16, nrec)
			if serr != nil {
				return nil, s.memError()
			}
			fillNil(arena.SliceFast[Value](s.arena, sref, 0, nrec))
			t.storageRef = sref
			t.slotsCap = uint8(nrec)
		} else {
			t.shapeRef = arena.NullRef
			t.initHashInTx(s, tx, nrec)
		}
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
		return t, nil
	}
	// Faithful mode (Gate 1): direct Arena []Value + hash table.
	if nseq > 0 {
		aref, aerr := s.allocArrBufInTx(tx, 16, nseq)
		if aerr != nil {
			return nil, s.memError()
		}
		fillNil(arena.SliceFast[Value](s.arena, aref, 0, nseq))
		t.arrRef = aref
		t.arrLen = uint32(nseq)
		t.arrCap = uint32(nseq)
		t.arrKind = arrGeneric
	}
	if nrec > 0 {
		t.initHashInTx(s, tx, nrec)
	}
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return t, nil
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
	if nrec < 16 {
		nrec = 16
	}
	sz := int(hashCapFor(int64(nrec)))
	var tx arena.ReserveTx
	if s.memLimit > 0 {
		if sz > arena.MaxAllocSize/int(unsafe.Sizeof(hashNode{})) {
			s.memExceeded = true
			return nil
		}
		var sizes [3]int
		sizes[0] = int(unsafe.Sizeof(Table{}))
		sizes[1] = int(unsafe.Sizeof(tableHash{}))
		sizes[2] = sz * int(unsafe.Sizeof(hashNode{}))
		var err error
		tx, err = s.beginReplaceTxWithRoots(sizes[:], nil, 0, 0, NilValue(), NilValue(), NilValue())
		if err != nil {
			s.memExceeded = true
			return nil
		}
		defer tx.Release(&s.mem)
	}
	ref, err := s.collector.AllocInTx(&tx, int(unsafe.Sizeof(Table{})), gcKindTable)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	t := arena.AsSmall[Table](s.arena, ref)
	t.self = ref
	t.inlineSlots[0] = NilValue()
	t.inlineSlots[1] = NilValue()
	t.initHashCapInTx(s, &tx, sz)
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
	if v.tag >= tagFirstGC && t.hdr.Mark&arena.MarkBlack != 0 {
		s.barrierBackRef(t.self)
	}
}

func (s *State) tableBarrierRef(t *Table, ref arena.ObjRef) {
	if ref != arena.NullRef && t.hdr.IsBlack() {
		s.barrierBackRef(t.self)
	}
}

// pureIndexProxyProto returns the target prototype table when mt is an unmutated
// single-entry {__index = protoTable} metatable whose prototype is not proxy-poisoned.
// Sharing Shapes on the target prototype prevents per-instance metatable wrappers
// (such as setmetatable(obj, {__index = Class})) from thrashing Shapes and ICs.
func (s *State) pureIndexProxyProto(mt *Table) *Table {
	if mt == nil || mt.metaRef != arena.NullRef || mt.arrLen != 0 || mt.hasHash() ||
		mt.shapeRef == arena.NullRef || mt.slotsLen != 1 {
		return nil
	}
	sh := arena.AsSmall[Shape](s.arena, mt.shapeRef)
	if sh.length != 1 || sh.keyVal != StringValue(s.intern.tms[TMIndex]) {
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
			if idx := mt.RawGetStr(s, s.intern.tms[TMIndex]); idx.IsTable() {
				s.asTable(idx).markProto(s)
			}
			if nidx := mt.RawGetStr(s, s.intern.tms[TMNewIndex]); nidx.IsTable() {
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

func (t *Table) installHash(s *State, ref arena.ObjRef) {
	t.storageRef = ref
	t.hdr.Flags |= tblFlagHasHash
	s.hashedTables = append(s.hashedTables, t.self)
}

func (t *Table) initHashCapInTx(s *State, tx *arena.ReserveTx, sz int) bool {
	if sz < 4 {
		sz = 4
	}
	if sz > arena.MaxAllocSize/int(unsafe.Sizeof(hashNode{})) {
		s.memExceeded = true
		return false
	}
	nref, err := s.arena.AllocInTx(tx, sz*int(unsafe.Sizeof(hashNode{})), true)
	if err != nil {
		s.memExceeded = true
		return false
	}
	var h *tableHash
	if !t.hasHash() {
		href, herr := s.arena.AllocInTx(tx, int(unsafe.Sizeof(tableHash{})), true)
		if herr != nil {
			s.arena.Free(nref)
			s.memExceeded = true
			return false
		}
		t.installHash(s, href)
		h = arena.AsSmall[tableHash](s.arena, href)
	} else {
		h = arena.AsSmall[tableHash](s.arena, t.storageRef)
		if h.nodesRef != arena.NullRef {
			s.arena.Free(h.nodesRef)
		}
	}
	h.nodesRef = nref
	h.mask = uint32(sz - 1)
	h.count = 0
	h.live = 0
	h.dictGen++
	t.hdr.Flags &^= tblFlagHasDeadKeys
	return true
}

func (t *Table) initHashInTx(s *State, tx *arena.ReserveTx, n int) bool {
	return t.initHashCapInTx(s, tx, int(hashCapFor(int64(n))))
}

const (
	// Aligned to 64-bit PUC-Rio Lua 5.5.1 ltable.c:
	// MAXABITS = sizeof(int)*8 - 1 = 31 => MAXASIZE = 1 << 31
	// MAXHBITS = MAXABITS - 1 = 30      => MAXHSIZE = 1 << 30
	maxArrBits  = 31
	maxArrSize  = 1 << maxArrBits
	maxHashBits = maxArrBits - 1
	maxHashSize = 1 << maxHashBits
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
	asize := uint64(t.arrLen)
	if asize == 0 {
		return
	}
	if OptimizeEnabled && t.arrKind != arrGeneric {
		// Specialized homogeneous arrays (arrInt/arrFloat/arrBool) contain zero nils in [0..arrLen-1].
		i := uint64(1)
		for lg, ttlg := 0, uint64(1); lg <= maxArrBits; lg, ttlg = lg+1, ttlg<<1 {
			lim := ttlg
			if lim > asize {
				lim = asize
				if i > lim {
					break
				}
			}
			ct.nums[lg] += uint32(lim - i + 1)
			i = lim + 1
		}
		ct.total += t.arrLen
		ct.na += t.arrLen
		return
	}
	var ause uint32
	i := uint64(1)
	arr := t.arrValSlice(s.arena)
	for lg, ttlg := 0, uint64(1); lg <= maxArrBits; lg, ttlg = lg+1, ttlg<<1 {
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
	if !t.hasHash() {
		return
	}
	h := arena.AsSmall[tableHash](s.arena, t.storageRef)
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
				if nd.key.IsInt() {
					ct.countInt(nd.key.Int())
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
	for i, twotoi := 0, uint64(1); i <= maxArrBits && twotoi <= uint64(ct.na)*3; i, twotoi = i+1, twotoi<<1 {
		nums := ct.nums[i]
		if nums > 0 {
			a += nums
			if twotoi <= uint64(a)*3 {
				optimal = uint32(twotoi)
				na = a
			}
		}
	}
	ct.na = na
	return optimal
}

func hashCapForLive(live uint32, deleted bool) int {
	if live == 0 {
		return 0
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
			return maxHashSize
		}
		sz <<= 1
	}
	return int(sz)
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
	if key.IsInt() {
		ct.countInt(key.Int())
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
	if needHash > maxHashSize {
		s.memExceeded = true
		return false
	}
	newHashCap := hashCapForLive(needHash, ct.deleted)
	return t.resizeTable(s, recomputeArr, newArrCap, newHashCap, demoteShape, key, val)
}

func (t *Table) resizeTable(s *State, recomputeArr bool, newArrCap uint32, newHashCap int, demoteShape bool, key, val Value) bool {
	oldArrRef := t.arrRef
	oldArrKind := t.arrKind
	oldArrLen := t.arrLen
	oldArrCap := t.arrCap
	oldStorage := t.storageRef
	var oldNodesRef arena.ObjRef
	var oldHashLen int
	if t.hasHash() {
		h := arena.AsSmall[tableHash](s.arena, oldStorage)
		oldNodesRef = h.nodesRef
		if oldNodesRef != arena.NullRef {
			oldHashLen = int(h.mask) + 1
		}
	}

	keyInArr := false
	var keyArrIdx uint32
	if recomputeArr && newArrCap > 0 && key.IsInt() {
		ki := key.Int()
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
			if nd.state == nodeLive && !nd.val.IsNil() && nd.key.IsInt() {
				ki := nd.key.Int()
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
			if oldArrRef != arena.NullRef || t.arrHint > 0 {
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

	var tx arena.ReserveTx
	if s.memLimit > 0 {
		var newSizesBuf [3]int
		newSizes := newSizesBuf[:0]
		var oldRefsBuf [3]arena.ObjRef
		oldRefs := oldRefsBuf[:0]
		var extraCredit int64
		if newHashCap > 0 {
			if newHashCap > arena.MaxAllocSize/int(unsafe.Sizeof(hashNode{})) {
				s.memExceeded = true
				return false
			}
			newSizes = append(newSizes, newHashCap*int(unsafe.Sizeof(hashNode{})))
			if !t.hasHash() {
				newSizes = append(newSizes, int(unsafe.Sizeof(tableHash{})))
			}
		}
		switch arrAction {
		case arrActionAlloc:
			if int(newArrCap) > arena.MaxAllocSize/int(arrElemSize) {
				s.memExceeded = true
				return false
			}
			newSizes = append(newSizes, int(newArrCap)*int(arrElemSize))
			if oldArrRef != arena.NullRef {
				oldRefs = append(oldRefs, oldArrRef)
			} else if t.arrHint > 0 {
				extraCredit = int64(t.arrHint) * 8
			}
		case arrActionFree:
			if oldArrRef != arena.NullRef {
				oldRefs = append(oldRefs, oldArrRef)
			} else if t.arrHint > 0 {
				extraCredit = int64(t.arrHint) * 8
			}
		}
		if oldNodesRef != arena.NullRef {
			oldRefs = append(oldRefs, oldNodesRef)
		}
		if demoteShape && t.storageRef != arena.NullRef {
			oldRefs = append(oldRefs, t.storageRef)
		}
		var err error
		tx, err = s.beginReplaceTxWithRoots(newSizes, oldRefs, 0, extraCredit, TableValue(t), key, val)
		if err != nil {
			s.memExceeded = true
			return false
		}
		defer tx.Release(&s.mem)
	}

	// Atomically allocate all required new buffers before mutating t.
	var newNodesRef arena.ObjRef
	if newHashCap > 0 {
		if newHashCap > arena.MaxAllocSize/int(unsafe.Sizeof(hashNode{})) {
			s.memExceeded = true
			return false
		}
		var err error
		newNodesRef, err = s.arena.AllocInTx(&tx, newHashCap*int(unsafe.Sizeof(hashNode{})), true)
		if err != nil {
			s.memExceeded = true
			return false
		}
	}
	var newArrRef arena.ObjRef
	if arrAction == arrActionAlloc {
		var err error
		newArrRef, err = s.allocArrBufInTx(&tx, int(arrElemSize), int(newArrCap))
		if err != nil {
			if newNodesRef != arena.NullRef {
				s.arena.Free(newNodesRef)
			}
			s.memExceeded = true
			return false
		}
	}
	var newHashHdrRef arena.ObjRef
	if newHashCap > 0 && !t.hasHash() {
		var err error
		newHashHdrRef, err = s.arena.AllocInTx(&tx, int(unsafe.Sizeof(tableHash{})), true)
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
	}

	// Point of no return: install new hash buffer (keeping oldNodesRef until migrated).
	if newHashHdrRef != arena.NullRef {
		t.installHash(s, newHashHdrRef)
	}
	if t.hasHash() {
		h := arena.AsSmall[tableHash](s.arena, t.storageRef)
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
			s.arena.Free(oldArrRef)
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
				s.arena.Free(oldArrRef)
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
				s.arena.Free(oldArrRef)
			}
			t.arrRef = newArrRef
			t.arrLen = curLen
			t.arrCap = newArrCap
			t.arrKind = arrGeneric
		}
	}

	if demoteShape {
		t.moveSlotsToHash(s, oldStorage)
	}

	// Reinsert surviving old hash entries into new array/hash parts, then free old nodes.
	if oldNodesRef != arena.NullRef {
		oldNodes := arena.SliceFast[hashNode](s.arena, oldNodesRef, 0, oldHashLen)
		for idx := range oldNodes {
			nd := &oldNodes[idx]
			if nd.state != nodeLive || nd.val.IsNil() {
				continue
			}
			if recomputeArr && newArrCap > 0 && nd.key.IsInt() {
				ki := nd.key.Int()
				if ki >= 1 && uint64(ki) <= uint64(newArrCap) {
					t.putGenericArrAt(s.arena, uint32(ki-1), nd.val)
					continue
				}
			}
			t.hashPutNoGrow(s, nd.key, nd.val)
		}
		s.arena.Free(oldNodesRef)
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

func hashShouldRehash(h *tableHash) bool {
	capN := int(h.mask) + 1
	if int(h.count+1)*10 >= capN*7 {
		return true
	}
	// Shrink/clean oversized sparse hash tables once >= 25% of capacity is tombstones
	// and live occupancy drops below 25%. Strictly O(1) amortized (requires >= cap/4
	// deletes since the last rehash) and guaranteed to shrink capacity by >= 2x.
	return capN >= 16 && int(h.count-h.live)*4 >= capN && int(h.live+1)*4 < capN
}

func (t *Table) insertNewKey(s *State, key, val Value) bool {
	if t.hasHash() {
		h := arena.AsSmall[tableHash](s.arena, t.storageRef)
		if h.nodesRef != arena.NullRef && !hashShouldRehash(h) {
			t.hashPutNoGrow(s, key, val)
			return true
		}
	}
	return t.rehash(s, key, val)
}

func (s *State) hashValue(v Value) uint32 {
	switch {
	case v.IsInt():
		x := v.bits
		x ^= x >> 33
		x *= 0xff51afd7ed558ccd
		x ^= x >> 33
		return uint32(x)
	case v.IsString():
		return s.hashStr(s.asString(v))
	case v.IsFloat():
		f := v.Float()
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
	if !t.hasHash() {
		return -1, false
	}
	h := arena.AsSmall[tableHash](s.arena, t.storageRef)
	if h.nodesRef == arena.NullRef {
		return -1, false
	}
	nodes := h.nodesSlice(s.arena)
	mask := h.mask
	idx := s.hashValue(key) & mask
	for range len(nodes) {
		nd := &nodes[idx]
		if nd.state == nodeEmpty {
			return -1, false
		}
		if nd.state == nodeLive && s.RawEqual(nd.key, key) {
			return int(idx), true
		}
		idx = (idx + 1) & mask
	}
	return -1, false
}

func (t *Table) hashFindStrSlot(s *State, k *LuaString) (int, bool) {
	if !t.hasHash() {
		return -1, false
	}
	h := arena.AsSmall[tableHash](s.arena, t.storageRef)
	if h.nodesRef == arena.NullRef {
		return -1, false
	}
	nodes := h.nodesSlice(s.arena)
	mask := h.mask
	idx := s.hashStr(k) & mask
	isShort := k.IsShort()
	hasRef := k.self != arena.NullRef
	var kv Value
	if hasRef {
		kv = StringValue(k)
	}
	for range len(nodes) {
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
				if !other.IsShort() && other.Len == k.Len && other.Str() == k.Str() {
					return int(idx), true
				}
			}
		}
		idx = (idx + 1) & mask
	}
	return -1, false
}

func (t *Table) hashPutNoGrow(s *State, key, val Value) int {
	h := arena.AsSmall[tableHash](s.arena, t.storageRef)
	nodes := h.nodesSlice(s.arena)
	mask := h.mask
	idx := s.hashValue(key) & mask
	firstDead := -1
	for range len(nodes) {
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
			if t.hdr.IsBlack() && (key.IsGCObject() || val.IsGCObject()) {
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
			if val.IsGCObject() && t.hdr.IsBlack() {
				s.collector.BarrierBack(t.self)
			}
			return int(idx)
		}
		idx = (idx + 1) & mask
	}
	// At maximum capacity, every bucket can be occupied or dead.
	// A rehash reserves space for each insertion, so a full probe must find a tombstone.
	if firstDead >= 0 {
		nodes[firstDead] = hashNode{key: key, val: val, state: nodeLive}
		h.dictGen++
		h.live++
		if t.hdr.IsBlack() && (key.IsGCObject() || val.IsGCObject()) {
			s.collector.BarrierBack(t.self)
		}
		return firstDead
	}
	panic("hash insertion without reserved capacity")
}

func (t *Table) hashSetChecked(s *State, key, val Value) (int, error) {
	if val.IsNil() {
		if slot, ok := t.hashFindSlot(s, key); ok {
			arena.AsSmall[tableHash](s.arena, t.storageRef).markDead(s.arena, slot)
			return slot, nil
		}
		return -1, nil
	}
	if slot, ok := t.hashFindSlot(s, key); ok {
		h := arena.AsSmall[tableHash](s.arena, t.storageRef)
		h.nodesSlice(s.arena)[slot].val = val
		if val.IsGCObject() && t.hdr.IsBlack() {
			s.collector.BarrierBack(t.self)
		}
		return slot, nil
	}
	if t.hasHash() {
		h := arena.AsSmall[tableHash](s.arena, t.storageRef)
		if h.nodesRef != arena.NullRef && !hashShouldRehash(h) {
			return t.hashPutNoGrow(s, key, val), nil
		}
	}
	if !t.rehash(s, key, val) {
		return -1, s.memError()
	}
	return 0, nil
}

// moveSlotsToHash is called after the new hash has been installed. The
// previous slot storage remains valid until its last value is migrated.
func (t *Table) moveSlotsToHash(s *State, oldSlots arena.ObjRef) {
	sh := arena.AsSmall[Shape](s.arena, t.shapeRef)
	var buf [maxShapeProps]Value
	keys := sh.FillKeys(s.arena, buf[:0])
	slots := t.inlineSlots[:]
	if oldSlots != arena.NullRef {
		slots = arena.SliceFast[Value](s.arena, oldSlots, 0, int(t.slotsLen))
	}
	for i, v := range slots[:t.slotsLen] {
		if !v.IsNil() {
			t.hashPutNoGrow(s, keys[i], v)
		}
	}
	if oldSlots != arena.NullRef {
		s.arena.Free(oldSlots)
	} else {
		t.inlineSlots = [2]Value{NilValue(), NilValue()}
	}
	t.shapeRef = arena.NullRef
	t.slotsLen, t.slotsCap = 0, 0
}

// demoteToDict converts a Shape-mode table into a dict-mode hash table.
func (t *Table) demoteToDict(s *State, key, val Value) bool {
	if t.shapeRef == arena.NullRef {
		return true
	}
	oldSlots := t.storageRef
	slots := t.slotsSlice(s.arena)
	var live uint32
	for i := range slots {
		if !slots[i].IsNil() {
			live++
		}
	}
	sz := hashCapForLive(live+1, false)
	var tx arena.ReserveTx
	if s.memLimit > 0 {
		if sz > arena.MaxAllocSize/int(unsafe.Sizeof(hashNode{})) {
			s.memExceeded = true
			return false
		}
		var sizes [2]int
		sizes[0] = sz * int(unsafe.Sizeof(hashNode{}))
		sizes[1] = int(unsafe.Sizeof(tableHash{}))
		var oldBuf [1]arena.ObjRef
		var oldRefs []arena.ObjRef
		if oldSlots != arena.NullRef {
			oldBuf[0] = oldSlots
			oldRefs = oldBuf[:]
		}
		var err error
		tx, err = s.beginReplaceTxWithRoots(sizes[:], oldRefs, 0, 0, TableValue(t), key, val)
		if err != nil {
			s.memExceeded = true
			return false
		}
		defer tx.Release(&s.mem)
	}
	if !t.initHashCapInTx(s, &tx, sz) {
		return false
	}
	t.moveSlotsToHash(s, oldSlots)
	return true
}

func (t *Table) appendSlot(s *State, k *LuaString, val Value) bool {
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
	if t.storageRef == arena.NullRef {
		newRef, err := s.allocArenaWithRoots(newCap*16, false, TableValue(t), StringValue(k), val)
		if err != nil {
			s.memExceeded = true
			return false
		}
		dst := arena.SliceFast[Value](s.arena, newRef, 0, newCap)
		if t.slotsLen > 0 {
			copy(dst, t.inlineSlots[:t.slotsLen])
		}
		fillNil(dst[idx+1:])
		dst[idx] = val
		t.inlineSlots[0] = NilValue()
		t.inlineSlots[1] = NilValue()
		t.storageRef = newRef
		t.slotsLen = uint8(idx + 1)
		t.slotsCap = uint8(newCap)
		return true
	}
	newRef, err := s.reallocArenaWithRoots(t.storageRef, int(t.slotsLen)*16, newCap*16, false, TableValue(t), StringValue(k), val)
	if err != nil {
		s.memExceeded = true
		return false
	}
	dst := arena.SliceFast[Value](s.arena, newRef, 0, newCap)
	fillNil(dst[idx+1:])
	dst[idx] = val
	t.storageRef = newRef
	t.slotsLen = uint8(idx + 1)
	t.slotsCap = uint8(newCap)
	return true
}

// RawGetStr looks up a LuaString key (fast path for GETFIELD/SELF/GETTABUP).
func (t *Table) RawGetStr(s *State, k *LuaString) Value {
	if OptimizeEnabled && t.shapeRef != arena.NullRef {
		if k.IsShort() {
			if idx := arena.AsSmall[Shape](s.arena, t.shapeRef).Lookup(s, k); idx >= 0 {
				return t.slotAt(s.arena, int(idx))
			}
		}
		return NilValue()
	}
	if slot, ok := t.hashFindStrSlot(s, k); ok {
		return arena.AsSmall[tableHash](s.arena, t.storageRef).nodesSlice(s.arena)[slot].val
	}
	return NilValue()
}

// RawSetStr stores a LuaString key -> val.
func (t *Table) RawSetStr(s *State, k *LuaString, val Value) {
	if t.isProto() {
		s.onProtoMutate(t)
		if k == s.intern.tms[TMIndex] || k == s.intern.tms[TMNewIndex] {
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
				if !t.appendSlotFor(s, next, k, val) {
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
			h := arena.AsSmall[tableHash](s.arena, t.storageRef)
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
	if !t.hasHash() {
		return NilValue()
	}
	if slot, ok := t.hashFindSlot(s, IntValue(i)); ok {
		return arena.AsSmall[tableHash](s.arena, t.storageRef).nodesSlice(s.arena)[slot].val
	}
	return NilValue()
}

func (t *Table) promoteArrToGeneric(s *State, val Value) bool {
	if t.arrKind == arrEmpty {
		t.arrKind = arrGeneric
		return true
	}
	oldRef := t.arrRef
	oldKind := t.arrKind
	n := int(t.arrLen)
	capN := max(int(t.arrCap), n)
	if capN > arena.MaxAllocSize/16 {
		s.memExceeded = true
		return false
	}
	var tx arena.ReserveTx
	if s.memLimit > 0 {
		var sizes [1]int
		sizes[0] = capN * 16
		var oldBuf [1]arena.ObjRef
		var oldRefs []arena.ObjRef
		if oldRef != arena.NullRef {
			oldBuf[0] = oldRef
			oldRefs = oldBuf[:]
		}
		var err error
		tx, err = s.beginReplaceTxWithRoots(sizes[:], oldRefs, 0, 0, TableValue(t), val, NilValue())
		if err != nil {
			s.memExceeded = true
			return false
		}
		defer tx.Release(&s.mem)
	}
	newRef, err := s.allocArrBufInTx(&tx, 16, capN)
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
		s.arena.Free(oldRef)
	}
	t.arrRef = newRef
	t.arrCap = uint32(capN)
	t.arrKind = arrGeneric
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
	if c > maxArrSize {
		c = maxArrSize
	}
	return c
}

func (t *Table) migrateHashIntRange(s *State, oldLen, newLen int, skipIdx int64) {
	if !t.hasHash() {
		return
	}
	h := arena.AsSmall[tableHash](s.arena, t.storageRef)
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
		if nd.state == nodeLive && nd.key.IsInt() {
			k := nd.key.Int()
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
	if t.hasHash() {
		t.migrateHashIntRange(s, oldLen, newLen, idx)
	}
	arr[idx] = val
	s.tableBarrier(t, val)
}

// RawSetInt sets integer key i -> val.
func (t *Table) RawSetInt(s *State, i int64, val Value) {
	if t.isProto() {
		s.onProtoMutate(t)
	}
	if t.hasHash() && (i < 1 || uint64(i-1) >= uint64(t.arrLen)) {
		h := arena.AsSmall[tableHash](s.arena, t.storageRef)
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
		if i >= 1 && i <= maxArrSize {
			idx := i - 1
			switch t.arrKind {
			case arrEmpty:
				if val.IsNil() {
					return
				}
				if idx == 0 {
					c := max(int(t.arrHint), 8)
					if val.IsInt() {
						aref, ok := t.materializeArr(s, 8, c, val)
						if !ok {
							return
						}
						arena.SliceFast[int64](s.arena, aref, 0, c)[0] = val.Int()
						t.arrRef = aref
						t.arrLen = 1
						t.arrCap = uint32(c)
						t.arrKind = arrInt
						return
					}
					if val.IsFloat() {
						aref, ok := t.materializeArr(s, 8, c, val)
						if !ok {
							return
						}
						arena.SliceFast[float64](s.arena, aref, 0, c)[0] = val.Float()
						t.arrRef = aref
						t.arrLen = 1
						t.arrCap = uint32(c)
						t.arrKind = arrFloat
						return
					}
					if val.IsBool() {
						aref, ok := t.materializeArr(s, 1, c, val)
						if !ok {
							return
						}
						arena.SliceFast[bool](s.arena, aref, 0, c)[0] = val.IsTrue()
						t.arrRef = aref
						t.arrLen = 1
						t.arrCap = uint32(c)
						t.arrKind = arrBool
						return
					}
					aref, ok := t.materializeArr(s, 16, c, val)
					if !ok {
						return
					}
					arr := arena.SliceFast[Value](s.arena, aref, 0, c)
					arr[0] = val
					t.arrRef = aref
					t.arrLen = 1
					t.arrCap = uint32(c)
					t.arrKind = arrGeneric
					s.tableBarrier(t, val)
					return
				}
				if t.arrHint > 0 && idx < int64(t.arrHint) {
					c := int(t.arrHint)
					aref, ok := t.materializeArr(s, 16, c, val)
					if !ok {
						return
					}
					arr := arena.SliceFast[Value](s.arena, aref, 0, int(idx)+1)
					fillNil(arr)
					t.arrRef = aref
					t.arrLen = uint32(idx + 1)
					t.arrCap = uint32(c)
					t.arrKind = arrGeneric
					t.migrateHashIntRange(s, 0, int(idx)+1, idx)
					arr[idx] = val
					s.tableBarrier(t, val)
					return
				}
			case arrInt:
				n := int64(t.arrLen)
				if idx < n {
					if val.IsInt() {
						t.arrIntSlice(s.arena)[idx] = val.Int()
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
				if idx == n && val.IsInt() {
					if uint32(n) < t.arrCap {
						t.arrLen = uint32(n + 1)
						t.arrIntSlice(s.arena)[idx] = val.Int()
						return
					}
					if !t.hasHash() {
						nc := nextCap(int(t.arrCap), int(n)+1)
						if nc > arena.MaxAllocSize/8 {
							s.memExceeded = true
							return
						}
						newRef, err := s.reallocArenaWithRoots(t.arrRef, int(n)*8, nc*8, false, TableValue(t), val, NilValue())
						if err != nil {
							s.memExceeded = true
							return
						}
						arena.SliceFast[int64](s.arena, newRef, 0, nc)[idx] = val.Int()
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
						t.arrFloatSlice(s.arena)[idx] = val.Float()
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
						t.arrFloatSlice(s.arena)[idx] = val.Float()
						return
					}
					if !t.hasHash() {
						nc := nextCap(int(t.arrCap), int(n)+1)
						if nc > arena.MaxAllocSize/8 {
							s.memExceeded = true
							return
						}
						newRef, err := s.reallocArenaWithRoots(t.arrRef, int(n)*8, nc*8, false, TableValue(t), val, NilValue())
						if err != nil {
							s.memExceeded = true
							return
						}
						arena.SliceFast[float64](s.arena, newRef, 0, nc)[idx] = val.Float()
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
					if !t.hasHash() {
						nc := nextCap(int(t.arrCap), int(n)+1)
						if nc > arena.MaxAllocSize {
							s.memExceeded = true
							return
						}
						newRef, err := s.reallocArenaWithRoots(t.arrRef, int(n), nc, false, TableValue(t), val, NilValue())
						if err != nil {
							s.memExceeded = true
							return
						}
						arena.SliceFast[bool](s.arena, newRef, 0, nc)[idx] = val.IsTrue()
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
	case key.IsInt():
		return t.RawGetInt(s, key.Int())
	case key.IsString():
		return t.RawGetStr(s, s.asString(key))
	case key.IsFloat():
		f := key.Float()
		if math.IsNaN(f) {
			return NilValue()
		}
		if i, ok := FloatToIntExact(f); ok {
			return t.RawGetInt(s, i)
		}
		if slot, ok := t.hashFindSlot(s, key); ok {
			return arena.AsSmall[tableHash](s.arena, t.storageRef).nodesSlice(s.arena)[slot].val
		}
		return NilValue()
	case key.IsNil():
		return NilValue()
	default:
		if slot, ok := t.hashFindSlot(s, key); ok {
			return arena.AsSmall[tableHash](s.arena, t.storageRef).nodesSlice(s.arena)[slot].val
		}
		return NilValue()
	}
}

// RawSet sets any Lua Value key -> val (returns error on nil/NaN key or memory limit exceeded).
func (t *Table) RawSet(s *State, key, val Value) error {
	switch {
	case key.IsInt():
		t.RawSetInt(s, key.Int(), val)
		return s.ConsumeMemErr()
	case key.IsString():
		ls := s.asString(key)
		t.RawSetStr(s, ls, val)
		return s.ConsumeMemErr()
	case key.IsFloat():
		f := key.Float()
		if math.IsNaN(f) {
			return fmt.Errorf("table index is NaN")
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
	case key.IsNil():
		return fmt.Errorf("table index is nil")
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
		if val.IsNil() && slot >= 0 && key.IsGCObject() {
			t.hdr.Flags |= tblFlagHasDeadKeys
			s.hasDeadHashKeys = true
		}
		return nil
	}
}

// Len computes Lua's raw #t (border search across dense array + hash part).
func (t *Table) Len(s *State) int64 {
	if OptimizeEnabled {
		switch t.arrKind {
		case arrInt, arrFloat, arrBool:
			n := int64(t.arrLen)
			if !t.hasHash() || t.RawGetInt(s, n+1).IsNil() {
				return n
			}
			return t.hashBorder(s, n)
		}
	}
	n := int(t.arrLen)
	if n > 0 {
		arr := t.arrValSlice(s.arena)
		if arr[n-1].IsNil() {
			lo, hi := 0, n
			for hi-lo > 1 {
				mid := (lo + hi) / 2
				if arr[mid-1].IsNil() {
					hi = mid
				} else {
					lo = mid
				}
			}
			return int64(lo)
		}
	}
	if !t.hasHash() || t.RawGetInt(s, int64(n)+1).IsNil() {
		return int64(n)
	}
	return t.hashBorder(s, int64(n))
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
	if !t.hasHash() {
		return -1, false
	}
	h := arena.AsSmall[tableHash](s.arena, t.storageRef)
	if h.nodesRef == arena.NullRef {
		return -1, false
	}
	if key.IsFloat() {
		if _, ok := FloatToIntExact(key.Float()); ok {
			return -1, false
		}
	}
	nodes := h.nodesSlice(s.arena)
	mask := h.mask
	idx := s.hashValue(key) & mask
	for range len(nodes) {
		nd := &nodes[idx]
		if nd.state == nodeEmpty {
			return -1, false
		}
		if !nd.key.IsDeadKey() && s.RawEqual(nd.key, key) {
			return int(idx), true
		}
		idx = (idx + 1) & mask
	}
	return -1, false
}

// Next implements Lua's next(t, key) across array, shape slots, and hash nodes.
func (t *Table) Next(s *State, key Value) (Value, Value, error) {
	arrLen := int(t.arrLen)
	startPhase := 0 // 0=array, 1=shape, 2=hash
	startIdx := 0

	if !key.IsNil() {
		found := false
		if key.IsInt() {
			i := key.Int()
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
		if !found && OptimizeEnabled && t.shapeRef != arena.NullRef && key.IsString() {
			ls := s.asString(key)
			if ls.IsShort() {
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
			return NilValue(), NilValue(), fmt.Errorf("invalid key to 'next'")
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
	if t.hasHash() {
		h := arena.AsSmall[tableHash](s.arena, t.storageRef)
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
