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
	tblFlagPkgUpgrading  uint8 = 1 << 2 // LibPackageSafe -> LibPackage upgrade in progress on this table
	tblFlagHasHashBit          = 3
	tblFlagHasHash       uint8 = 1 << tblFlagHasHashBit
	tblFlagIndexProxy    uint8 = 1 << 4 // unmutated single-entry {__index = protoTable} proxy metatable
	tblFlagProxyPoisoned uint8 = 1 << 5 // proto table had one of its proxy metatables mutated in place
	tblFlagPkgSafe       uint8 = 1 << 6 // sandboxed package table created by openPackageLib(false)
	tblFlagPkgFull       uint8 = 1 << 7 // full OS-enabled package table created/upgraded by openPackageLib(true)
)

// hashNode is a 40-byte noscan Brent chained hash slot stored inside State.arena.
// Node states mirror PUC-Rio Lua 5.5.1 lobject.h:Node:
//   - Virgin free slot: key.IsNil() && val.IsNil() && next == 0
//   - Live entry:       !key.IsNil() && key.tag != tagDeadKey && !val.IsNil()
//   - Deleted tombstone:!key.IsNil() && key.tag != tagDeadKey && val.IsNil()
//   - Dead GC key:      key.tag == tagDeadKey && val.IsNil() (key.bits preserves original ObjRef)
type hashNode struct {
	key  Value // 16B
	val  Value // 16B
	next int32 // 4B: signed offset in hashNode units to next node in collision chain (0 = end)
	_    int32 // 4B pad -> 40B exact
}

const (
	_ = uint(40 - unsafe.Sizeof(hashNode{}))
	_ = uint(unsafe.Sizeof(hashNode{}) - 40)
)

// tableHash is a 32-byte noscan hash/dict header stored inside State.arena.
// Pure record tables (Shape/slots) and pure dense arrays never allocate a tableHash.
type tableHash struct {
	nodesRef  arena.ObjRef // 4B: raw Arena []hashNode (length == 1 << lsize when != NullRef)
	lastfree  uint32       // 4B: next candidate index to scan backward for a virgin key.IsNil() slot
	dictGen   uint64       // 8B: bumped on structural/slot changes for _ENV IC
	lsize     uint8        // 1B: log2(sizenode) (0..maxHashBits)
	_         [3]byte      // 3B alignment pad
	shapeLive uint32       // 4B: live entry count maintained on Shape cache hashes
	_         [8]byte      // 8B pad -> 32B exact
}

const (
	_ = uint(32 - unsafe.Sizeof(tableHash{}))
	_ = uint(unsafe.Sizeof(tableHash{}) - 32)
)

func (h *tableHash) size() int {
	if h.nodesRef == arena.NullRef {
		return 0
	}
	return 1 << h.lsize
}

func (h *tableHash) mask() uint32 {
	return (uint32(1) << h.lsize) - 1
}

func (h *tableHash) nodesSlice(a *arena.Arena) []hashNode {
	if h.nodesRef == arena.NullRef {
		return nil
	}
	return arena.SliceFast[hashNode](a, h.nodesRef, 0, 1<<h.lsize)
}

func (h *tableHash) getFreePos(nodes []hashNode) int {
	for h.lastfree > 0 {
		h.lastfree--
		if nodes[h.lastfree].key.IsNil() {
			return int(h.lastfree)
		}
	}
	return -1
}

func initHashNodes(nodes []hashNode) {
	empty := hashNode{key: NilValue(), val: NilValue()}
	for i := range nodes {
		nodes[i] = empty
	}
}

// Table is an 80-byte zero-pointer (noscan, ptrdata == 0) Lua 5.5 table stored in State.arena.
// Supports both:
//   - Gate 1 (-tags moeluafaithful): hybrid Arena []Value array + Brent chained hash map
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
	_           uint32   // 4B: pad (keeps 80B Table layout and ASM/JIT offsets intact)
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

func (t *Table) isProto() bool        { return t.hdr.Flags&tblFlagIsProto != 0 }
func (t *Table) isSafePkg() bool      { return t.hdr.Flags&tblFlagPkgSafe != 0 }
func (t *Table) isUpgradingPkg() bool { return t.hdr.Flags&tblFlagPkgUpgrading != 0 }
func (t *Table) isFullPkg() bool      { return t.hdr.Flags&tblFlagPkgFull != 0 }
func (t *Table) isStdPkg() bool       { return t.hdr.Flags&(tblFlagPkgSafe|tblFlagPkgFull) != 0 }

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
	return unsafe.Slice((*Value)(a.PtrSmall(t.storageRef)), int(t.slotsLen))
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

// hashSizeFor returns the exact power-of-two hash node capacity for nrec entries
// (mirroring PUC-Rio Lua 5.5.1 ltable.c:setnodevector: 0 if nrec <= 0, else 1 << ceilLog2(nrec)).
func hashSizeFor(nrec int64) int {
	if nrec <= 0 {
		return 0
	}
	if nrec >= maxHashSize {
		return maxHashSize
	}
	return 1 << ceilLog2(uint32(nrec))
}

// NewTable allocates a Lua table after checking its capacity and State memory budget.
func (s *State) NewTable(nseq, nrec int) (*Table, error) {
	if nseq < 0 {
		nseq = 0
	}
	if nrec < 0 {
		nrec = 0
	}
	if OptimizeEnabled && nseq == 0 && nrec <= len(Table{}.inlineSlots) && !s.allocCanFail() {
		t := s.newSmallRecordTable()
		if t == nil {
			return nil, s.memError()
		}
		s.armGCCheck()
		return t, nil
	}
	if int64(nrec) > maxHashSize || int64(nseq) > maxArrSize {
		return nil, fmt.Errorf("table overflow")
	}
	var (
		t   *Table
		err error
	)
	if s.allocCanFail() {
		t, err = s.newTableLimited(nseq, nrec)
	} else {
		t, err = s.newTableInTx(nil, nseq, nrec)
	}
	if err == nil {
		s.armGCCheck()
	}
	return t, err
}

// newEmptyDictTable allocates an empty dict-mode table (no Shape) for internal maps
// with non-string keys and self-metatables (such as registry._HOOKKEY).
func (s *State) newEmptyDictTable() (*Table, error) {
	t, err := s.NewTable(0, 0)
	if err != nil {
		return nil, err
	}
	if OptimizeEnabled {
		t.shapeRef = arena.NullRef
		t.slotsCap = 0
	}
	return t, nil
}

//go:noinline
func (s *State) newTableLimited(nseq, nrec int) (*Table, error) {
	var sizesBuf [4]int
	sizes := sizesBuf[:0]
	sizes = append(sizes, int(unsafe.Sizeof(Table{})))
	if nseq > 0 {
		if nseq > arena.MaxAllocSize/16 {
			return nil, s.memError()
		}
		sizes = append(sizes, nseq*16)
	}
	var hashN int
	if OptimizeEnabled {
		if nrec > len(Table{}.inlineSlots) && nrec <= maxShapeProps {
			sizes = append(sizes, nrec*16)
		} else if nrec > maxShapeProps {
			hashN = nrec
		}
	} else if nrec > 0 {
		hashN = nrec
	}
	if hashN > 0 {
		sz := hashSizeFor(int64(hashN))
		if sz > arena.MaxAllocSize/int(unsafe.Sizeof(hashNode{})) {
			return nil, s.memError()
		}
		sizes = append(sizes, sz*int(unsafe.Sizeof(hashNode{})), int(unsafe.Sizeof(tableHash{})))
	}
	for attempt := 0; ; attempt++ {
		tx, err := s.beginReplaceTxWithRoots(sizes, nil, 0, 0, NilValue(), NilValue(), NilValue())
		if err != nil {
			return nil, err
		}
		t, err := s.newTableInTx(&tx, nseq, nrec)
		if err == nil {
			tx.Release(&s.mem)
			return t, nil
		}
		if s.retryMemResourceTx(attempt, &tx, NilValue(), NilValue(), NilValue(), nil) {
			continue
		}
		return nil, err
	}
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
	if nseq > 0 {
		aref, aerr := s.allocArrBufInTx(tx, 16, nseq)
		if aerr != nil {
			return nil, s.memError()
		}
		t.arrRef = aref
		t.arrCap = uint32(nseq)
		t.arrKind = arrGeneric
	}
	if OptimizeEnabled {
		t.shapeRef = s.shapes.rootRef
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
			if !t.setNodeVectorInTx(s, tx, hashSizeFor(int64(nrec))) {
				return nil, s.consumeMemErr()
			}
		}
		return t, nil
	}
	if nrec > 0 {
		if !t.setNodeVectorInTx(s, tx, hashSizeFor(int64(nrec))) {
			return nil, s.consumeMemErr()
		}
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

// newDictTable allocates a table directly in dict mode (ideal for _ENV / globals).
func (s *State) newDictTable(nrec int) *Table {
	if nrec < 16 {
		nrec = 16
	}
	sz := hashSizeFor(int64(nrec))
	for attempt := 0; ; attempt++ {
		var tx arena.ReserveTx
		if s.allocCanFail() {
			if sz > arena.MaxAllocSize/int(unsafe.Sizeof(hashNode{})) {
				s.memExceeded = true
				return nil
			}
			var sizes [3]int
			sizes[0] = int(unsafe.Sizeof(Table{}))
			sizes[1] = sz * int(unsafe.Sizeof(hashNode{}))
			sizes[2] = int(unsafe.Sizeof(tableHash{}))
			var err error
			tx, err = s.beginReplaceTxWithRoots(sizes[:], nil, 0, 0, NilValue(), NilValue(), NilValue())
			if err != nil {
				s.memExceeded = true
				return nil
			}
		}
		ref, err := s.collector.AllocInTx(&tx, int(unsafe.Sizeof(Table{})), gcKindTable)
		if err == nil {
			t := arena.AsSmall[Table](s.arena, ref)
			t.self = ref
			t.inlineSlots[0] = NilValue()
			t.inlineSlots[1] = NilValue()
			if t.setNodeVectorInTx(s, &tx, sz) {
				tx.Release(&s.mem)
				return t
			}
		}
		s.memExceeded = false
		if s.retryMemResourceTx(attempt, &tx, NilValue(), NilValue(), NilValue(), nil) {
			continue
		}
		s.memExceeded = true
		return nil
	}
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

// setMetatable sets t's metatable, updating Shape (in opt mode), tmFlags, proto flags,
// write barriers, and Collector finalizer registration.
func (s *State) setMetatable(t, mt *Table) {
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

func (s *State) bumpDictGen(h *tableHash) {
	s.nextDictGen++
	h.dictGen = s.nextDictGen
}

func (t *Table) installHash(ref arena.ObjRef) {
	t.storageRef = ref
	t.hdr.Flags |= tblFlagHasHash
}

func (t *Table) setNodeVectorInTx(s *State, tx *arena.ReserveTx, sz int) bool {
	if sz <= 0 {
		return true
	}
	if sz > arena.MaxAllocSize/int(unsafe.Sizeof(hashNode{})) {
		s.memExceeded = true
		return false
	}
	nref, err := s.arena.AllocInTx(tx, sz*int(unsafe.Sizeof(hashNode{})), false)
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
		t.installHash(href)
		h = arena.AsSmall[tableHash](s.arena, href)
	} else {
		h = arena.AsSmall[tableHash](s.arena, t.storageRef)
		if h.nodesRef != arena.NullRef {
			s.arena.Free(h.nodesRef)
		}
	}
	h.nodesRef = nref
	h.lsize = uint8(ceilLog2(uint32(sz)))
	h.lastfree = uint32(sz)
	s.bumpDictGen(h)
	initHashNodes(h.nodesSlice(s.arena))
	return true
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
		if nd.val.IsNil() {
			if !nd.key.IsNil() {
				ct.deleted = true
			}
		} else {
			total++
			if nd.key.IsInt() {
				ct.countInt(nd.key.Int())
			}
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

// rehash mirrors PUC-Rio Lua 5.5.1 ltable.c rehash: recomputes optimal array size (>= 1/3
// non-nil occupancy via arrayXhash) and hash capacity (1 << ceilLog2 with +25% deleted slack),
// migrates entries across array/shape/hash atomically, and inserts the new non-nil (key, val) entry.
func (t *Table) rehash(s *State, key, val Value) {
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

	needHash := uint64(ct.total - ct.na)
	demoteShape := false
	if needHash > 0 && OptimizeEnabled && t.shapeRef != arena.NullRef {
		demoteShape = true
		live, deleted := t.countShapeSlots(s.arena)
		needHash += uint64(live)
		if deleted {
			ct.deleted = true
		}
	}
	newHashCap, ok := hashCapWithSlack(needHash, ct.deleted)
	if !ok {
		s.memExceeded = true
		return
	}
	_ = t.resizeTable(s, recomputeArr, newArrCap, newHashCap, demoteShape, key, val)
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
		oldHashLen = h.size()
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
			if !nd.val.IsNil() && nd.key.IsInt() {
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
			if oldArrRef != arena.NullRef {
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
	var newNodesRef arena.ObjRef
	var newArrRef arena.ObjRef
	var newHashHdrRef arena.ObjRef
	for attempt := 0; ; attempt++ {
		tx = arena.ReserveTx{}
		if s.allocCanFail() {
			var newSizesBuf [3]int
			newSizes := newSizesBuf[:0]
			var oldRefsBuf [3]arena.ObjRef
			oldRefs := oldRefsBuf[:0]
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
				if uint64(newArrCap) > uint64(arena.MaxAllocSize/int(arrElemSize)) {
					s.memExceeded = true
					return false
				}
				newSizes = append(newSizes, int(newArrCap)*int(arrElemSize))
				if oldArrRef != arena.NullRef {
					oldRefs = append(oldRefs, oldArrRef)
				}
			case arrActionFree:
				if oldArrRef != arena.NullRef {
					oldRefs = append(oldRefs, oldArrRef)
				}
			}
			if oldNodesRef != arena.NullRef {
				oldRefs = append(oldRefs, oldNodesRef)
			}
			if newHashCap == 0 && t.hasHash() {
				oldRefs = append(oldRefs, oldStorage)
			} else if demoteShape && t.storageRef != arena.NullRef {
				oldRefs = append(oldRefs, t.storageRef)
			}
			var err error
			tx, err = s.beginReplaceTxWithRoots(newSizes, oldRefs, 0, 0, TableValue(t), key, val)
			if err != nil {
				s.memExceeded = true
				return false
			}
		}

		// Atomically allocate all required new buffers before mutating t.
		newNodesRef = arena.NullRef
		newArrRef = arena.NullRef
		newHashHdrRef = arena.NullRef
		allocOK := true
		if newHashCap > 0 {
			if newHashCap > arena.MaxAllocSize/int(unsafe.Sizeof(hashNode{})) {
				tx.Release(&s.mem)
				s.memExceeded = true
				return false
			}
			var err error
			newNodesRef, err = s.arena.AllocInTx(&tx, newHashCap*int(unsafe.Sizeof(hashNode{})), false)
			if err != nil {
				allocOK = false
			}
		}
		if allocOK && arrAction == arrActionAlloc {
			var err error
			newArrRef, err = s.allocArrBufInTx(&tx, int(arrElemSize), int(newArrCap))
			if err != nil {
				allocOK = false
			}
		}
		if allocOK && newHashCap > 0 && !t.hasHash() {
			var err error
			newHashHdrRef, err = s.arena.AllocInTx(&tx, int(unsafe.Sizeof(tableHash{})), true)
			if err != nil {
				allocOK = false
			}
		}
		if allocOK {
			break
		}
		if newArrRef != arena.NullRef {
			s.arena.Free(newArrRef)
		}
		if newNodesRef != arena.NullRef {
			s.arena.Free(newNodesRef)
		}
		if s.retryMemResourceTx(attempt, &tx, TableValue(t), key, val, nil) {
			continue
		}
		s.memExceeded = true
		return false
	}
	defer tx.Release(&s.mem)

	// Point of no return: install or release hash header (keeping oldNodesRef until migrated).
	if newHashHdrRef != arena.NullRef {
		t.installHash(newHashHdrRef)
	}
	if newHashCap > 0 {
		h := arena.AsSmall[tableHash](s.arena, t.storageRef)
		h.nodesRef = newNodesRef
		h.lsize = uint8(ceilLog2(uint32(newHashCap)))
		h.lastfree = uint32(newHashCap)
		initHashNodes(h.nodesSlice(s.arena))
		s.bumpDictGen(h)
	} else if t.hasHash() {
		t.storageRef = arena.NullRef
		t.hdr.Flags &^= tblFlagHasHash
		s.arena.Free(oldStorage)
	}

	// Update/migrate array part.
	switch arrAction {
	case arrActionFree:
		if oldArrRef != arena.NullRef {
			for j := uint32(0); j < oldArrLen; j++ {
				if v := rawGetIntDense(oldArrKind, s.arena.PtrFast(oldArrRef), uintptr(j)); !v.IsNil() {
					t.insertKeyChecked(s, IntValue(int64(j)+1), v)
				}
			}
			s.arena.Free(oldArrRef)
		}
		t.arrRef = arena.NullRef
		t.arrLen = 0
		t.arrCap = 0
		t.arrKind = arrEmpty
	case arrActionAlloc:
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
						newArr[j] = rawGetIntDense(oldArrKind, s.arena.PtrFast(oldArrRef), uintptr(j))
					}
				}
			}
			for j := common; j < oldArrLen; j++ {
				if v := rawGetIntDense(oldArrKind, s.arena.PtrFast(oldArrRef), uintptr(j)); !v.IsNil() {
					t.insertKeyChecked(s, IntValue(int64(j)+1), v)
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
			if nd.val.IsNil() {
				continue
			}
			if recomputeArr && newArrCap > 0 && nd.key.IsInt() {
				ki := nd.key.Int()
				if ki >= 1 && uint64(ki) <= uint64(newArrCap) {
					t.putGenericArrAt(s.arena, uint32(ki-1), nd.val)
					s.tableBarrier(t, nd.val)
					continue
				}
			}
			t.insertKeyChecked(s, nd.key, nd.val)
		}
		s.arena.Free(oldNodesRef)
	}

	// Insert the extra (key, val) entry when called from rehash (key is nil for pure resizeArray).
	if !key.IsNil() {
		if keyInArr {
			t.putGenericArrAt(s.arena, keyArrIdx, val)
			s.tableBarrier(t, val)
		} else {
			t.insertKeyChecked(s, key, val)
		}
	}
	return true
}

// resizeArray grows t's array part to exact capacity newArrCap while keeping its hash part
// size unchanged, mirroring PUC-Rio Lua 5.5.1 ltable.c:luaH_resizearray (used by variadic OP_SETLIST).
func (t *Table) resizeArray(s *State, newArrCap uint32) error {
	if newArrCap <= t.arrCap {
		return nil
	}
	if newArrCap > maxArrSize {
		return fmt.Errorf("table overflow")
	}
	oldHashLen := 0
	if t.hasHash() {
		oldHashLen = arena.AsSmall[tableHash](s.arena, t.storageRef).size()
	}
	if !t.resizeTable(s, true, newArrCap, oldHashLen, false, NilValue(), NilValue()) {
		return s.consumeMemErr()
	}
	return nil
}

func (t *Table) insertNewKey(s *State, key, val Value) {
	if t.hasHash() {
		if _, ok := arena.AsSmall[tableHash](s.arena, t.storageRef).insertKey(s, t, key, val); ok {
			return
		}
	}
	t.rehash(s, key, val)
}

// hashFloat mirrors PUC-Rio Lua 5.5.1 ltable.c:l_hashfloat.
func hashFloat(n float64) uint32 {
	frac, exp := math.Frexp(n)
	scaled := frac * float64(1<<31)
	if math.IsNaN(scaled) || math.IsInf(scaled, 0) {
		return 0
	}
	u := uint32(exp) + uint32(int64(scaled))
	if u <= math.MaxInt32 {
		return u
	}
	return ^u
}

func hashIntPos(k int64, mod uint32) int {
	ui := uint64(k)
	if ui <= math.MaxInt32 {
		return int(uint32(ui) % mod)
	}
	return int(ui % uint64(mod))
}

// mainPosition mirrors PUC-Rio Lua 5.5.1 ltable.c:mainpositionTV for every Lua value type.
func (s *State) mainPosition(h *tableHash, key Value) int {
	mask := h.mask()
	mod := mask | 1
	switch {
	case key.IsInt():
		return hashIntPos(key.Int(), mod)
	case key.IsFloat():
		return int(hashFloat(key.Float()) % mod)
	case key.IsString():
		return int(s.hashStr(s.asString(key)) & mask)
	case key.IsFalse():
		return 0
	case key.IsTrue():
		return int(1 & mask)
	default:
		// LightUD, TokenLightUD, StaticNative, and GC object refs (ltable.c:hashpointer / point2uint).
		return int(uint32(key.bits) % mod)
	}
}

// equalKeySlow handles the two cases where equal Lua keys differ in raw (bits, tag):
//   - two distinct long-string allocations (dynamic/dynamic or dynamic/frozen) with identical bytes;
//   - dead GC keys (tagDeadKey) during next() traversal (deadOK == true), matching by ObjRef bits.
func (s *State) equalKeySlow(k1 Value, nd *hashNode, deadOK bool) bool {
	k2 := nd.key
	if k1.IsString() && k2.IsString() {
		s1, s2 := s.asString(k1), s.asString(k2)
		if s1.IsShort() && s2.IsShort() {
			return false
		}
		return s.strEq(s1, s2)
	}
	return deadOK && k2.tag == tagDeadKey && k1.IsGCObject() && k1.bits == k2.bits
}

// findIntSlot looks up an integer key in h using the exact mainPosition integer hash.
func (h *tableHash) findIntSlot(a *arena.Arena, k int64) (int, bool) {
	if h.nodesRef == arena.NullRef {
		return -1, false
	}
	nodes := h.nodesSlice(a)
	kv := IntValue(k)
	idx := hashIntPos(k, h.mask()|1)
	for {
		nd := &nodes[idx]
		if nd.key == kv {
			return idx, true
		}
		nx := nd.next
		if nx == 0 {
			return -1, false
		}
		idx += int(nx)
	}
}

// findSlot mirrors PUC-Rio Lua 5.5.1 ltable.c:getgeneric on a standalone tableHash.
func (h *tableHash) findSlot(s *State, key Value, deadOK bool) (int, bool) {
	if h.nodesRef == arena.NullRef {
		return -1, false
	}
	nodes := h.nodesSlice(s.arena)
	idx := s.mainPosition(h, key)
	for {
		nd := &nodes[idx]
		if nd.key == key || ((deadOK || key.IsString()) && s.equalKeySlow(key, nd, deadOK)) {
			return idx, true
		}
		nx := nd.next
		if nx == 0 {
			return -1, false
		}
		idx += int(nx)
	}
}

// canInsertAbsentInt reports whether inserting an integer key known to be absent from h
// can succeed without rehashing (empty/tombstone main position or a virgin free slot).
func (h *tableHash) canInsertAbsentInt(a *arena.Arena, ikey int64) bool {
	if h.nodesRef == arena.NullRef {
		return false
	}
	nodes := h.nodesSlice(a)
	if nodes[hashIntPos(ikey, h.mask()|1)].val.IsNil() {
		return true
	}
	for h.lastfree > 0 {
		if nodes[h.lastfree-1].key.IsNil() {
			return true
		}
		h.lastfree--
	}
	return false
}

// hashFindSlot mirrors PUC-Rio Lua 5.5.1 ltable.c:getgeneric.
func (t *Table) hashFindSlot(s *State, key Value, deadOK bool) (int, bool) {
	if !t.hasHash() {
		return -1, false
	}
	return arena.AsSmall[tableHash](s.arena, t.storageRef).findSlot(s, key, deadOK)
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
	idx := int(s.hashStr(k) & h.mask())
	if k.IsShort() {
		if k.self == arena.NullRef {
			return -1, false
		}
		kv := StringValue(k)
		for {
			nd := &nodes[idx]
			if nd.key == kv {
				return idx, true
			}
			nx := nd.next
			if nx == 0 {
				return -1, false
			}
			idx += int(nx)
		}
	}
	hasRef := k.self != arena.NullRef
	var kv Value
	if hasRef {
		kv = StringValue(k)
	}
	for {
		nd := &nodes[idx]
		if nd.key.IsString() {
			if hasRef && nd.key == kv {
				return idx, true
			}
			other := s.asString(nd.key)
			if s.strEq(other, k) {
				return idx, true
			}
		}
		nx := nd.next
		if nx == 0 {
			return -1, false
		}
		idx += int(nx)
	}
}

// insertKey mirrors PUC-Rio Lua 5.5.1 ltable.c:insertkey (Brent chained hashing) on a tableHash.
// Caller guarantees key is absent from h and val is non-nil. When owner != nil, bumps dictGen
// and maintains the Table write barrier. Returns (slot, true) on success, or (-1, false) if full.
func (h *tableHash) insertKey(s *State, owner *Table, key, val Value) (int, bool) {
	if h.nodesRef == arena.NullRef {
		return -1, false
	}
	nodes := h.nodesSlice(s.arena)
	mp := s.mainPosition(h, key)
	genChanged := false
	if !nodes[mp].val.IsNil() {
		f := h.getFreePos(nodes)
		if f < 0 {
			return -1, false
		}
		othern := s.mainPosition(h, nodes[mp].key)
		if othern != mp {
			// Colliding node is out of its main position: relocate it to f so key takes mp.
			for othern+int(nodes[othern].next) != mp {
				othern += int(nodes[othern].next)
			}
			nodes[othern].next = int32(f - othern)
			nodes[f] = nodes[mp]
			if nodes[mp].next != 0 {
				nodes[f].next += int32(mp - f)
				nodes[mp].next = 0
			}
			nodes[mp].val = NilValue()
			genChanged = true
		} else {
			// Colliding node is in its main position: chain new node f right after mp.
			if nodes[mp].next != 0 {
				nodes[f].next = int32((mp + int(nodes[mp].next)) - f)
			}
			nodes[mp].next = int32(f - mp)
			mp = f
		}
	} else if !nodes[mp].key.IsNil() {
		// Reusing a deleted tombstone or dead-key slot at mp: preserve nodes[mp].next.
		genChanged = true
	}
	nodes[mp].key = key
	nodes[mp].val = val
	if owner != nil {
		if genChanged {
			s.bumpDictGen(h)
		}
		if owner.hdr.IsBlack() && (key.IsGCObject() || val.IsGCObject()) {
			s.collector.BarrierBack(owner.self)
		}
	}
	return mp, true
}

func (t *Table) insertKeyChecked(s *State, key, val Value) {
	if _, ok := arena.AsSmall[tableHash](s.arena, t.storageRef).insertKey(s, t, key, val); !ok {
		panic("hash insertion without reserved capacity")
	}
}

//go:noinline
func (t *Table) storeNodeSlow(s *State, nd *hashNode, val Value) {
	if val.tag == tagNil {
		if nd.val.tag != tagNil {
			nd.val = NilValue()
			s.bumpDictGen(arena.AsSmall[tableHash](s.arena, t.storageRef))
		}
		return
	}
	wasNil := nd.val.tag == tagNil
	nd.val = val
	if val.tag >= tagFirstGC || (wasNil && nd.key.tag >= tagFirstGC) {
		s.barrierBackRef(t.self)
	}
}

func (t *Table) storeNode(s *State, nd *hashNode, val Value) {
	if val.tag != tagNil && t.hdr.Mark&arena.MarkBlack == 0 {
		nd.val = val
	} else {
		t.storeNodeSlow(s, nd, val)
	}
}

func (t *Table) hashSetChecked(s *State, key, val Value) error {
	if t.isProto() {
		s.onProtoMutate(t)
	}
	if t.hasHash() {
		h := arena.AsSmall[tableHash](s.arena, t.storageRef)
		if slot, ok := h.findSlot(s, key, false); ok {
			t.storeNode(s, &h.nodesSlice(s.arena)[slot], val)
			return s.consumeMemErr()
		}
	}
	if val.IsNil() {
		return s.consumeMemErr()
	}
	if OptimizeEnabled && t.shapeRef != arena.NullRef {
		if !t.demoteToDict(s, key, val) {
			return s.consumeMemErr()
		}
		t.insertKeyChecked(s, key, val)
		return s.consumeMemErr()
	}
	t.insertNewKey(s, key, val)
	return s.consumeMemErr()
}

// moveSlotsToHash is called after the new hash has been installed. The
// previous slot storage remains valid until its last value is migrated.
func (t *Table) moveSlotsToHash(s *State, oldSlots arena.ObjRef) {
	a := s.arena
	sh := arena.AsSmall[Shape](a, t.shapeRef)
	slots := t.inlineSlots[:]
	if oldSlots != arena.NullRef {
		slots = unsafe.Slice((*Value)(a.PtrSmall(oldSlots)), int(t.slotsLen))
	}
	h := arena.AsSmall[tableHash](a, t.storageRef)
	for cur := sh; cur != nil && !cur.keyVal.IsNil(); {
		if v := slots[cur.slot]; !v.IsNil() {
			if _, ok := h.insertKey(s, t, cur.keyVal, v); !ok {
				panic("hash insertion without reserved capacity")
			}
		}
		if cur.parentRef == arena.NullRef {
			break
		}
		cur = arena.AsSmall[Shape](a, cur.parentRef)
	}
	if oldSlots != arena.NullRef {
		a.Free(oldSlots)
	} else {
		t.inlineSlots = [2]Value{NilValue(), NilValue()}
	}
	t.shapeRef = arena.NullRef
	t.slotsLen, t.slotsCap = 0, 0
}

// countShapeSlots counts live Shape slots and reports whether any slot was deleted.
func (t *Table) countShapeSlots(a *arena.Arena) (live int, deleted bool) {
	slots := t.slotsSlice(a)
	for i := range slots {
		if !slots[i].IsNil() {
			live++
		}
	}
	return live, live < len(slots)
}

// hashCapWithSlack mirrors PUC-Rio Lua 5.5.1 ltable.c:784-788: rounds need up to a power
// of two, adding +25% slack when deleted entries existed.
func hashCapWithSlack(need uint64, deleted bool) (int, bool) {
	if need == 0 {
		return 0, true
	}
	if deleted {
		need += need >> 2
	}
	if need > maxHashSize {
		return 0, false
	}
	return hashSizeFor(int64(need)), true
}

// shapeDemoteCap counts live/deleted Shape slots once and returns the ltable.c:784-788
// dict hash capacity for migrating those slots plus one incoming key.
func (t *Table) shapeDemoteCap(a *arena.Arena) int {
	live, deleted := t.countShapeSlots(a)
	sz, _ := hashCapWithSlack(uint64(live+1), deleted)
	return sz
}

func (t *Table) demoteSlotsInTx(s *State, tx *arena.ReserveTx, sz int) bool {
	oldSlots := t.storageRef
	if !t.setNodeVectorInTx(s, tx, sz) {
		return false
	}
	t.moveSlotsToHash(s, oldSlots)
	return true
}

// demoteToDict converts a Shape-mode table (t.shapeRef != arena.NullRef) into a dict-mode hash table.
func (t *Table) demoteToDict(s *State, key, val Value) bool {
	sz := t.shapeDemoteCap(s.arena)
	for attempt := 0; ; attempt++ {
		var tx arena.ReserveTx
		if s.allocCanFail() {
			if sz > arena.MaxAllocSize/int(unsafe.Sizeof(hashNode{})) {
				s.memExceeded = true
				return false
			}
			var sizes [2]int
			sizes[0] = sz * int(unsafe.Sizeof(hashNode{}))
			sizes[1] = int(unsafe.Sizeof(tableHash{}))
			var oldBuf [1]arena.ObjRef
			var oldRefs []arena.ObjRef
			if t.storageRef != arena.NullRef {
				oldBuf[0] = t.storageRef
				oldRefs = oldBuf[:]
			}
			var err error
			tx, err = s.beginReplaceTxWithRoots(sizes[:], oldRefs, 0, 0, TableValue(t), key, val)
			if err != nil {
				s.memExceeded = true
				return false
			}
		}
		ok := t.demoteSlotsInTx(s, &tx, sz)
		if ok {
			tx.Release(&s.mem)
			return true
		}
		s.memExceeded = false
		if s.retryMemResourceTx(attempt, &tx, TableValue(t), key, val, nil) {
			continue
		}
		s.memExceeded = true
		return false
	}
}

// tryDemoteFullShapeUnlimited demotes a full external-slot Shape table with deleted slots
// on the unlimited fast path when the compact dict uses strictly fewer Arena slot bytes
// than growing the slot buffer to nextSlotSize.
//
//go:noinline
func (t *Table) tryDemoteFullShapeUnlimited(s *State, k *LuaString, val Value, sz, nextSlotSize int) bool {
	_, shapeBytes := arena.SizeClassFor(nextSlotSize)
	_, hdrBytes := arena.SizeClassFor(int(unsafe.Sizeof(tableHash{})))
	_, nodeBytes := arena.SizeClassFor(sz * int(unsafe.Sizeof(hashNode{})))
	if hdrBytes+nodeBytes >= shapeBytes {
		return false
	}
	var tx arena.ReserveTx
	if t.demoteSlotsInTx(s, &tx, sz) {
		t.insertKeyChecked(s, StringValue(k), val)
	}
	return true
}

func (t *Table) appendShapeSlot(a *arena.Arena, val Value) {
	idx := int(t.slotsLen)
	t.slotsLen = uint8(idx + 1)
	*t.slotPtr(a, idx) = val
}

func (t *Table) commitShape(s *State, nextRef arena.ObjRef) arena.ObjRef {
	t.shapeRef = nextRef
	if t.hdr.Mark&arena.MarkBlack != 0 {
		s.barrierBackRef(t.self)
	}
	return nextRef
}

// shapeColdTailFits reports whether committing a cold transition-hash creation/expansion
// still leaves enough budget to materialize Shapes for all remaining pre-allocated slots
// on the table without OOM, using exact Arena ReplaceCost simulation.
// Caller guarantees remSlots > 0, so the table is not full and needs no slot reallocation.
//
//go:noinline
func shapeColdTailFits(s *State, step1Sizes []int, step1Old []arena.ObjRef, remSlots int) bool {
	var sizesBuf [maxShapeProps + 3]int
	sizes := append(sizesBuf[:0], step1Sizes...)
	for range remSlots {
		sizes = append(sizes, int(unsafe.Sizeof(Shape{})))
	}
	aLive, aMeta, fLive, fMeta, ok := s.arena.ReplaceCost(sizes, step1Old)
	if !ok {
		return false
	}
	return s.mem.CanFitRealloc(safeAddInt64(aLive, aMeta) - safeAddInt64(fLive, fMeta))
}

// setAbsentShortStrLimited handles allocating short-string writes on Shape-mode tables
// under a memory limit (s.memLimit > 0). It takes a fast cached-transition path when no
// deleted-slot compaction is needed, otherwise compares the exact sequential Arena cost of
// staying in Shape mode (ReplaceThenReallocCost, including transition-hash growth and
// post-transition sole-page reclassification) against dict demotion, triggers at most one
// rooted emergency GC + re-plan when neither path fits, and commits the chosen path using
// the already computed plan and cost components.
//
//go:noinline
func (t *Table) setAbsentShortStrLimited(s *State, sh *Shape, k *LuaString, val Value, nextRef arena.ObjRef, knownSlot int) arena.ObjRef {
	live, deleted, counted := 0, false, false
	if nextRef != arena.NullRef {
		nextSlotSize := min(max(int(t.slotsCap)*2, 4), maxShapeProps) * int(unsafe.Sizeof(Value{}))
		if t.storageRef == arena.NullRef {
			if l, m, ok := s.arena.AllocCost(nextSlotSize); ok {
				need := safeAddInt64(l, m)
				if s.mem.CanFit(need) {
					tx := s.reserveVerifiedNoGC(need, 0)
					res := t.growShapeSlots(s, nextRef, val, &tx)
					tx.Release(&s.mem)
					if res != arena.NullRef || !s.hasMemResource {
						return res
					}
					s.memExceeded = false
				}
			}
		} else {
			live, deleted = t.countShapeSlots(s.arena)
			counted = true
			if !deleted {
				if reLive, reMeta, ok := s.arena.ReallocCost(t.storageRef, nextSlotSize); ok {
					reNet := reLive + reMeta
					if s.mem.CanFitRealloc(reNet) {
						tx := s.reserveVerifiedNoGC(max(reNet, 0), 0)
						res := t.growShapeSlots(s, nextRef, val, &tx)
						tx.Release(&s.mem)
						if res != arena.NullRef || !s.hasMemResource {
							return res
						}
						s.memExceeded = false
					}
				}
			}
		}
	}
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			sh = arena.AsSmall[Shape](s.arena, t.shapeRef)
			nextRef, knownSlot = lookupTransitionRef(s.arena, sh, k.ID)
			counted = false
		}
		if !counted {
			live, deleted = t.countShapeSlots(s.arena)
		}
		sz, _ := hashCapWithSlack(uint64(live+1), deleted)
		dictSizes := [2]int{sz * int(unsafe.Sizeof(hashNode{})), int(unsafe.Sizeof(tableHash{}))}
		var dictOldBuf [1]arena.ObjRef
		var dictOldRefs []arena.ObjRef
		if t.storageRef != arena.NullRef {
			dictOldBuf[0] = t.storageRef
			dictOldRefs = dictOldBuf[:]
		}
		dALive, dAMeta, dFLive, dFMeta, okDict := s.arena.ReplaceCost(dictSizes[:], dictOldRefs)
		dictTotal := safeAddInt64(dALive, dAMeta)
		dictCredit := safeAddInt64(dFLive, dFMeta)
		dictNet := dictTotal - dictCredit
		dictFits := okDict && s.mem.CanFitRealloc(dictNet)

		var plan shapeHashPlan
		var step1SizesBuf [3]int
		var step1OldBuf [1]arena.ObjRef
		step1Sizes := step1SizesBuf[:0]
		step1Old := step1OldBuf[:0]
		okShape := true
		coldHashGrow := false
		if nextRef == arena.NullRef {
			plan, okShape = planTransition(s.arena, sh, k.ID, knownSlot)
			if okShape {
				step1Sizes, step1Old = appendShapeHashPlan(step1Sizes, step1Old, plan, true)
				if plan.mode == shapeHashCreate {
					coldHashGrow = true
				} else if plan.mode == shapeHashRehash {
					coldHashGrow = plan.newCap > arena.AsSmall[tableHash](s.arena, sh.transRef).size()
				}
			}
		}
		nextSlotSize := 0
		if t.slotsLen == t.slotsCap {
			nextSlotSize = min(max(int(t.slotsCap)*2, 4), maxShapeProps) * int(unsafe.Sizeof(Value{}))
		}
		var s1Total, s1Credit, shapeNet int64
		if okShape {
			s1Total, s1Credit, shapeNet, okShape = s.arena.ReplaceThenReallocCost(step1Sizes, step1Old, t.storageRef, nextSlotSize)
		}
		s1Net := s1Total - s1Credit
		s2Net := shapeNet - s1Net
		shapeFits := okShape && s.mem.CanFitTwoStep(nextRef == arena.NullRef, s1Net, nextSlotSize > 0, s2Net)

		remSlots := max(int(t.slotsCap)-int(t.slotsLen)-1, 0)
		coldTailMiss := coldHashGrow && shapeFits && dictNet < shapeNet && remSlots > 0 &&
			!shapeColdTailFits(s, step1Sizes, step1Old, remSlots)
		if nextRef == arena.NullRef && plan.mode == shapeHashRehash && sh.nTrans() < len(sh.transKeys) && (!shapeFits || coldTailMiss) {
			plan = shapeHashPlan{mode: shapeHashInlineOverflow, slot: shapeSlotAbsent}
			step1Sizes = append(step1SizesBuf[:0], int(unsafe.Sizeof(Shape{})))
			step1Old = step1OldBuf[:0]
			coldHashGrow = false
			coldTailMiss = false
			s1Total, s1Credit, shapeNet, okShape = s.arena.ReplaceThenReallocCost(step1Sizes, step1Old, t.storageRef, nextSlotSize)
			s1Net = s1Total - s1Credit
			s2Net = shapeNet - s1Net
			shapeFits = okShape && s.mem.CanFitTwoStep(true, s1Net, nextSlotSize > 0, s2Net)
			if shapeFits && dictNet < shapeNet && remSlots > 0 && !shapeColdTailFits(s, step1Sizes, step1Old, remSlots) {
				coldTailMiss = true
			}
		}

		fullExtDeleted := t.slotsLen == t.slotsCap && t.storageRef != arena.NullRef && deleted
		preferDict := (fullExtDeleted && dictNet < shapeNet) || coldTailMiss
		if dictFits && (!shapeFits || preferDict) {
			tx := s.reserveVerifiedNoGC(dictTotal, dictCredit)
			ok := t.demoteSlotsInTx(s, &tx, sz)
			if ok {
				t.insertKeyChecked(s, StringValue(k), val)
				tx.Release(&s.mem)
				return arena.NullRef
			}
			tx.Release(&s.mem)
			if attempt == 0 && s.hasMemResource {
				s.memExceeded = false
				var metaRef arena.ObjRef
				if sh.isMetaProxy() {
					metaRef = sh.metaRef
				}
				if s.tryEmergencyGCWithRefs(t.self, gcRefOf(StringValue(k)), gcRefOf(val), sh.self, metaRef) {
					continue
				}
			}
			s.memExceeded = true
			return arena.NullRef
		}
		if shapeFits {
			if nextRef == arena.NullRef {
				tx := s.reserveVerifiedNoGC(s1Total, s1Credit)
				next, serr := s.shapes.commitTransitionInTx(s, &tx, sh.self, k, k.ID, plan)
				tx.Release(&s.mem)
				if serr != nil {
					if attempt == 0 && s.hasMemResource {
						var metaRef arena.ObjRef
						if sh.isMetaProxy() {
							metaRef = sh.metaRef
						}
						if s.tryEmergencyGCWithRefs(t.self, gcRefOf(StringValue(k)), gcRefOf(val), sh.self, metaRef) {
							continue
						}
					}
					s.memExceeded = true
					return arena.NullRef
				}
				nextRef = next.self
			}
			if t.slotsLen < t.slotsCap {
				t.appendShapeSlot(s.arena, val)
				return t.commitShape(s, nextRef)
			}
			tx2 := s.reserveVerifiedNoGC(max(s2Net, 0), 0)
			res := t.growShapeSlots(s, nextRef, val, &tx2)
			tx2.Release(&s.mem)
			if res == arena.NullRef && attempt == 0 && s.hasMemResource {
				s.memExceeded = false
				var metaRef arena.ObjRef
				if sh.isMetaProxy() {
					metaRef = sh.metaRef
				}
				if s.tryEmergencyGCWithRefs(t.self, gcRefOf(StringValue(k)), gcRefOf(val), sh.self, metaRef) {
					continue
				}
				s.memExceeded = true
			}
			return res
		}
		if attempt > 0 || (!okDict && !okShape) {
			s.memExceeded = true
			return arena.NullRef
		}
		var metaRef arena.ObjRef
		if sh.isMetaProxy() {
			metaRef = sh.metaRef
		}
		if !s.tryEmergencyGCWithRefs(t.self, gcRefOf(StringValue(k)), gcRefOf(val), sh.self, metaRef) {
			s.memExceeded = true
			return arena.NullRef
		}
	}
}

// setAbsentShortStr inserts a non-nil val for a short LuaString key k known to be absent
// from Shape-mode table t (t.shapeRef != arena.NullRef). Returns the new Shape ObjRef
// when t stays in Shape mode, or arena.NullRef after dict demotion or OOM (check s.memExceeded).
func (t *Table) setAbsentShortStr(s *State, sh *Shape, k *LuaString, val Value) arena.ObjRef {
	if sh.length >= maxShapeProps {
		if t.demoteToDict(s, StringValue(k), val) {
			t.insertKeyChecked(s, StringValue(k), val)
		}
		return arena.NullRef
	}
	nextRef, knownSlot := lookupTransitionRef(s.arena, sh, k.ID)
	if nextRef != arena.NullRef && t.slotsLen < t.slotsCap {
		t.appendShapeSlot(s.arena, val)
		return t.commitShape(s, nextRef)
	}
	if s.allocCanFail() {
		return t.setAbsentShortStrLimited(s, sh, k, val, nextRef, knownSlot)
	}
	if t.slotsLen == t.slotsCap && t.storageRef != arena.NullRef {
		if live, deleted := t.countShapeSlots(s.arena); deleted {
			nextSlotSize := min(int(t.slotsCap)*2, maxShapeProps) * int(unsafe.Sizeof(Value{}))
			if sz, ok := hashCapWithSlack(uint64(live+1), true); ok &&
				int(unsafe.Sizeof(tableHash{}))+sz*int(unsafe.Sizeof(hashNode{})) < nextSlotSize &&
				t.tryDemoteFullShapeUnlimited(s, k, val, sz, nextSlotSize) {
				return arena.NullRef
			}
		}
	}
	if nextRef == arena.NullRef {
		next, serr := s.shapes.transitionUnlimited(s, sh.self, k, k.ID, knownSlot)
		if serr != nil {
			s.memExceeded = true
			return arena.NullRef
		}
		nextRef = next.self
	}
	if t.slotsLen < t.slotsCap {
		t.appendShapeSlot(s.arena, val)
		return t.commitShape(s, nextRef)
	}
	return t.growShapeSlots(s, nextRef, val, nil)
}

// growShapeSlots grows a full Shape table's slot storage (t.slotsLen == t.slotsCap),
// writes val into the newly appended slot, and commits nextRef. Callers under memLimit > 0
// always pass an active pre-verified ReserveTx; unlimited callers pass nil.
func (t *Table) growShapeSlots(s *State, nextRef arena.ObjRef, val Value, tx *arena.ReserveTx) arena.ObjRef {
	idx := int(t.slotsLen)
	newCap := min(max(int(t.slotsCap)*2, 4), maxShapeProps)
	var newRef arena.ObjRef
	var err error
	if t.storageRef == arena.NullRef {
		if tx != nil && tx.Active() {
			newRef, err = s.arena.AllocInTx(tx, newCap*16, false)
		} else {
			newRef, err = s.arena.Alloc(newCap * 16)
		}
	} else {
		newRef, err = s.arena.ReallocInTx(tx, t.storageRef, idx*16, newCap*16, false)
	}
	if err != nil {
		s.memExceeded = true
		return arena.NullRef
	}
	dst := arena.SliceFast[Value](s.arena, newRef, 0, newCap)
	if t.storageRef == arena.NullRef {
		if t.slotsLen > 0 {
			copy(dst, t.inlineSlots[:t.slotsLen])
		}
		t.inlineSlots[0] = NilValue()
		t.inlineSlots[1] = NilValue()
	}
	fillNil(dst[idx+1:])
	dst[idx] = val
	t.storageRef = newRef
	t.slotsLen = uint8(idx + 1)
	t.slotsCap = uint8(newCap)
	return t.commitShape(s, nextRef)
}

// lookupExistingShortExt resolves a short external LuaString (Len <= maxShortStringLen)
// to an already-interned short *LuaString without allocating or mutating GC headers.
//
//go:noinline
func (s *State) lookupExistingShortExt(k *LuaString) *LuaString {
	if k.Len > maxShortStringLen {
		return nil
	}
	shortK, _ := s.intern.lookupExistingShort(s.strOf(k))
	return shortK
}

// RawGetStr looks up a LuaString key (fast path for GETFIELD/SELF/GETTABUP).
func (t *Table) RawGetStr(s *State, k *LuaString) Value {
	if ref := t.shapeRef; OptimizeEnabled && ref != arena.NullRef {
		if !k.IsShort() {
			k = s.lookupExistingShortExt(k)
			if k == nil {
				return NilValue()
			}
		}
		if idx := arena.AsSmall[Shape](s.arena, ref).lookup(s, k); idx >= 0 {
			return t.slotAt(s.arena, int(idx))
		}
		return NilValue()
	}
	if slot, ok := t.hashFindStrSlot(s, k); ok {
		return arena.AsSmall[tableHash](s.arena, t.storageRef).nodesSlice(s.arena)[slot].val
	}
	return NilValue()
}

//go:noinline
func (t *Table) beforeSetStrSlow(s *State, k *LuaString, val Value) {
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
}

func (t *Table) beforeSetStr(s *State, k *LuaString, val Value) {
	if t.hdr.Flags&tblFlagIsProto != 0 || t.tmFlags != 0 {
		t.beforeSetStrSlow(s, k, val)
	}
}

// normalizeShortStrForSet mirrors PUC-Rio ltable.c:1171-1178 + lstring.c:344-352 (luaS_normstr):
// short external strings (Len <= maxShortStringLen) are normalized to canonical interned short
// strings on write before luaH_newkey checks for nil value. Already-interned short keys reuse
// the existing string with zero allocation.
//
//go:noinline
func (s *State) normalizeShortStrForSet(t *Table, k *LuaString, val Value) (*LuaString, bool) {
	str := s.strOf(k)
	existing, h := s.intern.findShort(str, true)
	if existing != nil {
		return existing, true
	}
	var (
		shortK *LuaString
		err    error
	)
	if s.allocCanFail() {
		pin := s.pinTempValues(TableValue(t), StringValue(k), val)
		shortK, err = s.intern.internMiss(nil, str, h)
		pin.unpin(s)
	} else {
		shortK, err = s.intern.internMiss(nil, str, h)
	}
	if err != nil {
		s.memExceeded = true
		return nil, false
	}
	return shortK, true
}

func (t *Table) rawSetHashStr(s *State, k *LuaString, val Value) {
	// Look up via hashFindStrSlot directly so transient non-Arena long strings
	// from State.LookupString never enter StringValue(k) on update/delete.
	if slot, ok := t.hashFindStrSlot(s, k); ok {
		h := arena.AsSmall[tableHash](s.arena, t.storageRef)
		t.storeNode(s, &h.nodesSlice(s.arena)[slot], val)
		return
	}
	if val.IsNil() {
		return
	}
	t.insertNewKey(s, StringValue(k), val)
}

// RawSetStr stores a LuaString key -> val and returns any memory/close error directly.
func (t *Table) RawSetStr(s *State, k *LuaString, val Value) error {
	if !k.IsShort() {
		return t.rawSetNonShortStr(s, k, val)
	}
	t.beforeSetStr(s, k, val)
	if OptimizeEnabled && t.shapeRef != arena.NullRef {
		sh := arena.AsSmall[Shape](s.arena, t.shapeRef)
		if idx := sh.lookup(s, k); idx >= 0 {
			*t.slotPtr(s.arena, int(idx)) = val
			s.tableBarrier(t, val)
			return s.consumeMemErr()
		}
		if val.IsNil() {
			return s.consumeMemErr()
		}
		t.setAbsentShortStr(s, sh, k, val)
		return s.consumeMemErr()
	}
	t.rawSetHashStr(s, k, val)
	return s.consumeMemErr()
}

//go:noinline
func (t *Table) rawSetNonShortStr(s *State, k *LuaString, val Value) error {
	if k.Len <= maxShortStringLen {
		var ok bool
		k, ok = s.normalizeShortStrForSet(t, k, val)
		if !ok {
			return s.consumeMemErr()
		}
		return t.RawSetStr(s, k, val)
	}
	t.beforeSetStr(s, k, val)
	if OptimizeEnabled && t.shapeRef != arena.NullRef {
		if val.IsNil() {
			return s.consumeMemErr()
		}
		if t.demoteToDict(s, StringValue(k), val) {
			t.insertKeyChecked(s, StringValue(k), val)
		}
		return s.consumeMemErr()
	}
	t.rawSetHashStr(s, k, val)
	return s.consumeMemErr()
}

// rawGetIntDense reads 0-based dense array element off of kind from base = a.PtrFast(ref)
// (caller guarantees off < uintptr(arrLen)).
func rawGetIntDense(kind arrKind, base unsafe.Pointer, off uintptr) Value {
	if OptimizeEnabled {
		switch kind {
		case arrInt:
			return Value{bits: *(*uint64)(unsafe.Add(base, off*8)), tag: tagInt}
		case arrFloat:
			return Value{bits: *(*uint64)(unsafe.Add(base, off*8)), tag: tagFloat}
		case arrGeneric:
			return *(*Value)(unsafe.Add(base, off*unsafe.Sizeof(Value{})))
		case arrBool:
			return BoolValue(*(*bool)(unsafe.Add(base, off)))
		default:
			return NilValue()
		}
	}
	return *(*Value)(unsafe.Add(base, off*unsafe.Sizeof(Value{})))
}

// RawGetInt looks up integer key i (1-based dense array fast path).
func (t *Table) RawGetInt(s *State, i int64) Value {
	if i >= 1 {
		idx := uint64(i - 1)
		if idx < uint64(t.arrLen) {
			return rawGetIntDense(t.arrKind, s.arena.PtrFast(t.arrRef), uintptr(idx))
		}
		if idx < uint64(t.arrCap) {
			return NilValue()
		}
	}
	if !t.hasHash() {
		return NilValue()
	}
	h := arena.AsSmall[tableHash](s.arena, t.storageRef)
	if slot, ok := h.findIntSlot(s.arena, i); ok {
		return h.nodesSlice(s.arena)[slot].val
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
	var newRef arena.ObjRef
	var tx arena.ReserveTx
	for attempt := 0; ; attempt++ {
		tx = arena.ReserveTx{}
		if s.allocCanFail() {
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
		}
		var err error
		newRef, err = s.allocArrBufInTx(&tx, 16, capN)
		if err == nil {
			break
		}
		if s.retryMemResourceTx(attempt, &tx, TableValue(t), val, NilValue(), nil) {
			continue
		}
		s.memExceeded = true
		return false
	}
	defer tx.Release(&s.mem)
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

func nextPow2ArrCap(need uint32) uint64 {
	return uint64(1) << ceilLog2(need)
}

func (t *Table) arrGenericAllNonNil(a *arena.Arena) bool {
	arr := t.arrValSlice(a)
	for i := range arr {
		if arr[i].IsNil() {
			return false
		}
	}
	return true
}

func (t *Table) writeGenericInCap(s *State, idx int64, val Value) {
	oldLen := int(t.arrLen)
	newLen := int(idx) + 1
	t.arrLen = uint32(newLen)
	arr := t.arrValSlice(s.arena)
	if newLen > oldLen+1 {
		fillNil(arr[oldLen : newLen-1])
	}
	arr[idx] = val
	s.tableBarrier(t, val)
}

func (t *Table) rawSetTypedInBounds(base unsafe.Pointer, idx uint64, val Value) bool {
	switch t.arrKind {
	case arrInt:
		if val.tag == tagInt {
			*(*uint64)(unsafe.Add(base, uintptr(idx)*8)) = val.bits
			return true
		}
	case arrFloat:
		if val.tag == tagFloat {
			*(*uint64)(unsafe.Add(base, uintptr(idx)*8)) = val.bits
			return true
		}
	case arrBool:
		if val.IsBool() {
			*(*bool)(unsafe.Add(base, uintptr(idx))) = val.IsTrue()
			return true
		}
	}
	return false
}

// RawSetInt sets integer key i -> val and returns any memory/close error directly.
func (t *Table) RawSetInt(s *State, i int64, val Value) error {
	if t.isProto() {
		s.onProtoMutate(t)
	}
	if OptimizeEnabled && i >= 1 {
		idx := uint64(i - 1)
		n := uint64(t.arrLen)
		if idx < n {
			base := s.arena.PtrFast(t.arrRef)
			if t.arrKind == arrGeneric {
				*(*Value)(unsafe.Add(base, uintptr(idx)*unsafe.Sizeof(Value{}))) = val
				s.tableBarrier(t, val)
				return s.consumeMemErr()
			}
			if t.rawSetTypedInBounds(base, idx, val) {
				return s.consumeMemErr()
			}
		} else if idx == n && !val.IsNil() {
			if idx < uint64(t.arrCap) {
				switch t.arrKind {
				case arrInt:
					if val.IsInt() {
						t.arrLen = uint32(n + 1)
						t.setArrIntAt(s.arena, idx, val.Int())
						return s.consumeMemErr()
					}
				case arrGeneric:
					t.arrLen = uint32(n + 1)
					*t.arrValPtr(s.arena, idx) = val
					s.tableBarrier(t, val)
					return s.consumeMemErr()
				}
			} else if n == 1 && t.arrKind == arrInt && val.IsInt() && !t.hasHash() {
				// Arena's minimum 16-byte slab slot already holds 2 int64s.
				t.arrLen = 2
				t.arrCap = 2
				t.setArrIntAt(s.arena, 1, val.Int())
				return s.consumeMemErr()
			}
		}
	}
	t.rawSetIntSlow(s, i, val)
	return s.consumeMemErr()
}

//go:noinline
func (s *State) allocTableArrSlow(t *Table, size int, val Value) (arena.ObjRef, error) {
	return s.allocArenaRootedSlow(size, false, TableValue(t), val, NilValue(), nil)
}

//go:noinline
func (s *State) reallocTableArrSlow(t *Table, oldUsed, newSize int, val Value) (arena.ObjRef, error) {
	return s.reallocArenaRootedSlow(t.arrRef, oldUsed, newSize, false, TableValue(t), val, NilValue(), nil)
}

//go:noinline
func (t *Table) rawSetIntSlow(s *State, i int64, val Value) {
	if t.hasHash() && (i < 1 || uint64(i-1) >= uint64(t.arrCap)) {
		h := arena.AsSmall[tableHash](s.arena, t.storageRef)
		if slot, ok := h.findIntSlot(s.arena, i); ok {
			t.storeNode(s, &h.nodesSlice(s.arena)[slot], val)
			return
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
				if idx == 0 && !t.hasHash() {
					var (
						elemSize int
						kind     arrKind
					)
					switch {
					case val.IsInt():
						elemSize, kind = 8, arrInt
					case val.IsFloat():
						elemSize, kind = 8, arrFloat
					case val.IsBool():
						elemSize, kind = 1, arrBool
					default:
						elemSize, kind = 16, arrGeneric
					}
					var (
						aref arena.ObjRef
						err  error
					)
					if !s.allocCanFail() {
						aref, err = s.arena.Alloc(elemSize)
					} else {
						aref, err = s.allocTableArrSlow(t, elemSize, val)
					}
					if err != nil {
						s.memExceeded = true
						return
					}
					t.arrRef = aref
					t.arrLen = 1
					t.arrCap = 1
					t.arrKind = kind
					switch kind {
					case arrInt:
						t.setArrIntAt(s.arena, 0, val.Int())
					case arrFloat:
						t.setArrFloatAt(s.arena, 0, val.Float())
					case arrBool:
						t.setArrBoolAt(s.arena, 0, val.IsTrue())
					default:
						*t.arrValPtr(s.arena, 0) = val
						s.tableBarrier(t, val)
					}
					return
				}
			case arrInt:
				n := int64(t.arrLen)
				if idx < n {
					if val.IsNil() && idx == n-1 {
						t.arrLen = uint32(n - 1)
						return
					}
					if !t.promoteArrToGeneric(s, val) {
						return
					}
					*t.arrValPtr(s.arena, uint64(idx)) = val
					s.tableBarrier(t, val)
					return
				}
				if val.IsNil() {
					return
				}
				if idx == n && val.IsInt() {
					if !t.hasHash() {
						ncU64 := nextPow2ArrCap(uint32(n + 1))
						if ncU64 > uint64(arena.MaxAllocSize/8) {
							s.memExceeded = true
							return
						}
						nc := int(ncU64)
						var (
							newRef arena.ObjRef
							err    error
						)
						if !s.allocCanFail() {
							newRef, err = s.arena.Realloc(t.arrRef, int(n)*8, nc*8, false)
						} else {
							newRef, err = s.reallocTableArrSlow(t, int(n)*8, nc*8, val)
						}
						if err != nil {
							s.memExceeded = true
							return
						}
						t.arrRef = newRef
						t.arrLen = uint32(n + 1)
						t.arrCap = uint32(nc)
						t.setArrIntAt(s.arena, uint64(idx), val.Int())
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
					if val.IsNil() && idx == n-1 {
						t.arrLen = uint32(n - 1)
						return
					}
					if !t.promoteArrToGeneric(s, val) {
						return
					}
					*t.arrValPtr(s.arena, uint64(idx)) = val
					s.tableBarrier(t, val)
					return
				}
				if val.IsNil() {
					return
				}
				if idx == n && val.IsFloat() {
					if uint32(n) < t.arrCap {
						t.arrLen = uint32(n + 1)
						t.setArrFloatAt(s.arena, uint64(idx), val.Float())
						return
					}
					if !t.hasHash() {
						ncU64 := nextPow2ArrCap(uint32(n + 1))
						if ncU64 == 2 {
							// Arena's minimum 16-byte slab slot already holds 2 float64s.
							t.arrLen = 2
							t.arrCap = 2
							t.setArrFloatAt(s.arena, 1, val.Float())
							return
						}
						if ncU64 > uint64(arena.MaxAllocSize/8) {
							s.memExceeded = true
							return
						}
						nc := int(ncU64)
						var (
							newRef arena.ObjRef
							err    error
						)
						if !s.allocCanFail() {
							newRef, err = s.arena.Realloc(t.arrRef, int(n)*8, nc*8, false)
						} else {
							newRef, err = s.reallocTableArrSlow(t, int(n)*8, nc*8, val)
						}
						if err != nil {
							s.memExceeded = true
							return
						}
						t.arrRef = newRef
						t.arrLen = uint32(n + 1)
						t.arrCap = uint32(nc)
						t.setArrFloatAt(s.arena, uint64(idx), val.Float())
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
					if val.IsNil() && idx == n-1 {
						t.arrLen = uint32(n - 1)
						return
					}
					if !t.promoteArrToGeneric(s, val) {
						return
					}
					*t.arrValPtr(s.arena, uint64(idx)) = val
					s.tableBarrier(t, val)
					return
				}
				if val.IsNil() {
					return
				}
				if idx == n && val.IsBool() {
					if uint32(n) < t.arrCap {
						t.arrLen = uint32(n + 1)
						t.setArrBoolAt(s.arena, uint64(idx), val.IsTrue())
						return
					}
					if !t.hasHash() {
						ncU64 := nextPow2ArrCap(uint32(n + 1))
						if ncU64 <= 16 {
							// Arena's minimum 16-byte slab slot already holds up to 16 bools.
							t.arrLen = uint32(n + 1)
							t.arrCap = uint32(ncU64)
							t.setArrBoolAt(s.arena, uint64(idx), val.IsTrue())
							return
						}
						if ncU64 > uint64(arena.MaxAllocSize) {
							s.memExceeded = true
							return
						}
						nc := int(ncU64)
						var (
							newRef arena.ObjRef
							err    error
						)
						if !s.allocCanFail() {
							newRef, err = s.arena.Realloc(t.arrRef, int(n), nc, false)
						} else {
							newRef, err = s.reallocTableArrSlow(t, int(n), nc, val)
						}
						if err != nil {
							s.memExceeded = true
							return
						}
						t.arrRef = newRef
						t.arrLen = uint32(n + 1)
						t.arrCap = uint32(nc)
						t.setArrBoolAt(s.arena, uint64(idx), val.IsTrue())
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
				if val.IsNil() {
					return
				}
				n := int64(t.arrLen)
				if idx == n && !t.hasHash() && n > 0 && t.arrGenericAllNonNil(s.arena) {
					ncU64 := nextPow2ArrCap(uint32(n + 1))
					if ncU64 > uint64(arena.MaxAllocSize/int(unsafe.Sizeof(Value{}))) {
						s.memExceeded = true
						return
					}
					nc := int(ncU64)
					var (
						newRef arena.ObjRef
						err    error
					)
					if !s.allocCanFail() {
						newRef, err = s.arena.Realloc(t.arrRef, int(n)*int(unsafe.Sizeof(Value{})), nc*int(unsafe.Sizeof(Value{})), false)
					} else {
						newRef, err = s.reallocTableArrSlow(t, int(n)*int(unsafe.Sizeof(Value{})), nc*int(unsafe.Sizeof(Value{})), val)
					}
					if err != nil {
						s.memExceeded = true
						return
					}
					t.arrRef = newRef
					t.arrLen = uint32(n + 1)
					t.arrCap = uint32(nc)
					*t.arrValPtr(s.arena, uint64(idx)) = val
					s.tableBarrier(t, val)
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
		if i, ok := floatToIntExact(f); ok {
			return t.RawGetInt(s, i)
		}
		if t.hasHash() {
			h := arena.AsSmall[tableHash](s.arena, t.storageRef)
			if slot, ok := h.findSlot(s, key, false); ok {
				return h.nodesSlice(s.arena)[slot].val
			}
		}
		return NilValue()
	case key.IsNil():
		return NilValue()
	default:
		if t.hasHash() {
			h := arena.AsSmall[tableHash](s.arena, t.storageRef)
			if slot, ok := h.findSlot(s, key, false); ok {
				return h.nodesSlice(s.arena)[slot].val
			}
		}
		return NilValue()
	}
}

// trySetExistingStr updates an existing non-nil string key in place in a single lookup.
// It returns (dictSlot, true) on hit (dictSlot >= 0 for hash hits, -1 for shape hits),
// or (-1, false) when the key is absent or currently nil.
func (t *Table) trySetExistingStr(s *State, k *LuaString, val Value) (int, bool) {
	if OptimizeEnabled && t.shapeRef != arena.NullRef {
		if !k.IsShort() {
			k = s.lookupExistingShortExt(k)
			if k == nil {
				return -1, false
			}
		}
		sh := arena.AsSmall[Shape](s.arena, t.shapeRef)
		idx := sh.lookup(s, k)
		if idx < 0 {
			return -1, false
		}
		sp := t.slotPtr(s.arena, int(idx))
		if sp.IsNil() {
			return -1, false
		}
		t.beforeSetStr(s, k, val)
		*sp = val
		s.tableBarrier(t, val)
		return -1, true
	}
	slot, ok := t.hashFindStrSlot(s, k)
	if !ok {
		return -1, false
	}
	h := arena.AsSmall[tableHash](s.arena, t.storageRef)
	nd := &h.nodesSlice(s.arena)[slot]
	if nd.val.IsNil() {
		return -1, false
	}
	t.beforeSetStr(s, s.asString(nd.key), val)
	t.storeNode(s, nd, val)
	return slot, true
}

// trySetExistingInt updates an existing non-nil integer key in place in a single lookup.
// On hit with an array promotion OOM or pending coroutine close, it leaves the deferred
// error state on s so callers report it via s.consumeMemErr().
func (t *Table) trySetExistingInt(s *State, i int64, val Value) bool {
	if i >= 1 {
		idx := uint64(i - 1)
		if idx < uint64(t.arrLen) {
			if !OptimizeEnabled || t.arrKind == arrGeneric {
				p := t.arrValPtr(s.arena, idx)
				if p.IsNil() {
					return false
				}
				if t.isProto() {
					s.onProtoMutate(t)
				}
				*p = val
				s.tableBarrier(t, val)
				return true
			}
			if t.isProto() {
				s.onProtoMutate(t)
			}
			if !t.rawSetTypedInBounds(s.arena.PtrFast(t.arrRef), idx, val) {
				t.rawSetIntSlow(s, i, val)
			}
			return true
		}
		if idx < uint64(t.arrCap) {
			return false
		}
	}
	if !t.hasHash() {
		return false
	}
	h := arena.AsSmall[tableHash](s.arena, t.storageRef)
	slot, ok := h.findIntSlot(s.arena, i)
	if !ok {
		return false
	}
	nd := &h.nodesSlice(s.arena)[slot]
	if nd.val.IsNil() {
		return false
	}
	if t.isProto() {
		s.onProtoMutate(t)
	}
	t.storeNode(s, nd, val)
	return true
}

func (t *Table) trySetExistingHash(s *State, key, val Value) bool {
	if !t.hasHash() {
		return false
	}
	h := arena.AsSmall[tableHash](s.arena, t.storageRef)
	slot, ok := h.findSlot(s, key, false)
	if !ok {
		return false
	}
	nd := &h.nodesSlice(s.arena)[slot]
	if nd.val.IsNil() {
		return false
	}
	if t.isProto() {
		s.onProtoMutate(t)
	}
	t.storeNode(s, nd, val)
	return true
}

// trySetExisting mirrors PUC-Rio luaV_fastset (hres == HOK): in a single lookup,
// updates key in place if it already exists with a non-nil value and returns true.
// Returns false when the key is absent, currently nil, or invalid (nil/NaN).
// Callers check s.consumeMemErr() on true to report any deferred allocation or close error.
func (t *Table) trySetExisting(s *State, key, val Value) bool {
	switch {
	case key.IsInt():
		return t.trySetExistingInt(s, key.Int(), val)
	case key.IsString():
		_, ok := t.trySetExistingStr(s, s.asString(key), val)
		return ok
	case key.IsFloat():
		f := key.Float()
		if math.IsNaN(f) {
			return false
		}
		if i, ok := floatToIntExact(f); ok {
			return t.trySetExistingInt(s, i, val)
		}
	case key.IsNil():
		return false
	}
	return t.trySetExistingHash(s, key, val)
}

// RawSet sets any Lua Value key -> val (returns error on nil/NaN key or memory limit exceeded).
func (t *Table) RawSet(s *State, key, val Value) error {
	switch {
	case key.IsInt():
		return t.RawSetInt(s, key.Int(), val)
	case key.IsString():
		return t.RawSetStr(s, s.asString(key), val)
	case key.IsFloat():
		f := key.Float()
		if math.IsNaN(f) {
			return fmt.Errorf("table index is NaN")
		}
		if i, ok := floatToIntExact(f); ok {
			return t.RawSetInt(s, i, val)
		}
	case key.IsNil():
		return fmt.Errorf("table index is nil")
	}
	return t.hashSetChecked(s, key, val)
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

// Next implements Lua's next(t, key) across array, shape slots, and hash nodes.
func (t *Table) Next(s *State, key Value) (Value, Value, error) {
	arrLen := int(t.arrLen)
	startPhase := 0 // 0=array, 1=shape, 2=hash
	startIdx := 0

	if !key.IsNil() {
		found := false
		if key.IsInt() {
			if i := key.Int(); i >= 1 && uint64(i) <= uint64(t.arrCap) {
				startPhase = 0
				startIdx = int(i)
				found = true
			}
		}
		if !found && OptimizeEnabled && t.shapeRef != arena.NullRef && key.IsString() {
			ls := s.asString(key)
			if !ls.IsShort() {
				ls = s.lookupExistingShortExt(ls)
				if ls == nil {
					goto hashNext
				}
			}
			if slot := arena.AsSmall[Shape](s.arena, t.shapeRef).lookup(s, ls); slot >= 0 {
				startPhase = 1
				startIdx = int(slot) + 1
				found = true
			}
		}
	hashNext:
		if !found {
			if slot, ok := t.hashFindSlot(s, key, true); ok {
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
						if kv := sh.keyAt(s.arena, idx); !kv.IsNil() {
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
			if !nd.val.IsNil() {
				return nd.key, nd.val, nil
			}
		}
	}
	return NilValue(), NilValue(), nil
}

func (t *Table) arrAt(a *arena.Arena, idx int) Value {
	return rawGetIntDense(t.arrKind, a.PtrFast(t.arrRef), uintptr(idx))
}
