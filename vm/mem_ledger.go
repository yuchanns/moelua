package vm

import (
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

// MemoryStats breaks down VM-accounted memory usage into actual allocated memory
// (ActualBytes) and unmaterialized capacity reservations (ReservedBytes).
//
//   - ActualBytes() = ArenaBytes + ExtraBytes + TempBytes + MetaBytes (reported by
//     MemoryUsage()).
//   - BudgetBytes() = ActualBytes() + ReservedBytes (enforced against SetMemoryLimit).
//   - Lua collectgarbage("count") reports (ArenaBytes + ExtraBytes + TempBytes + ReservedBytes) / 1024
//     so Lua-visible memory matches PUC-Rio 5.5.1 semantics without Go-side slice capacity jitter.
//   - Go map metadata (metaRoots, metaTrans, immUpvalTokens) is modeled by monotonic retained
//     backing capacity derived from each map's peak occupancy (never shrinking on delete),
//     releasing back to 0 only when the map is nil'd/cleared after becoming empty or on Close().
type MemoryStats struct {
	ArenaBytes    int64 // live Arena slab & large-span bytes
	ExtraBytes    int64 // Go-side retained payloads (bytecode.Proto, open file buffers, etc.)
	TempBytes     int64 // transient active compile / undump / stream-read buffers
	MetaBytes     int64 // VM-owned Go-side metadata (Arena tables/bitmaps, GoRefs, GC worklists, string buckets, State slices/maps)
	ReservedBytes int64 // unmaterialized lazy capacity reservations (e.g. Table.arrHint)
}

// ActualBytes returns the total actually allocated VM memory (excluding unmaterialized reservations).
func (m MemoryStats) ActualBytes() int64 {
	return m.ArenaBytes + m.ExtraBytes + m.TempBytes + m.MetaBytes
}

// BudgetBytes returns the total memory counted against SetMemoryLimit (ActualBytes + ReservedBytes).
func (m MemoryStats) BudgetBytes() int64 {
	return m.ActualBytes() + m.ReservedBytes
}

// mapBackingBytes estimates the retained backing-table memory of a Go map that has
// reached peak occupancy without being reallocated/nil'd. Go maps allocate power-of-2
// slot tables (minimum 8 slots, ~6.5/8 load factor) plus 1 control byte per slot and
// do not shrink on delete until the map reference itself is dropped.
func mapBackingBytes(peak int, keySize, valSize uintptr) int64 {
	if peak <= 0 {
		return 0
	}
	slots := 8
	for peak > (slots*13)/16 {
		slots <<= 1
	}
	return int64(slots) * int64(keySize+valSize+1)
}

func nextMapMetaDelta(curLen, curPeak int, keySize, valSize uintptr) int64 {
	nextPeak := curPeak
	if curLen+1 > nextPeak {
		nextPeak = curLen + 1
	}
	return mapBackingBytes(nextPeak, keySize, valSize) - mapBackingBytes(curPeak, keySize, valSize)
}

func nextSliceCap(curCap, minCap int) int {
	if curCap >= minCap {
		return curCap
	}
	newCap := max(curCap*2, 8)
	for newCap < minCap {
		newCap *= 2
	}
	return newCap
}

func appendExact[T any](s []T, v T) []T {
	if len(s) < cap(s) {
		return append(s, v)
	}
	newCap := nextSliceCap(cap(s), len(s)+1)
	ns := make([]T, len(s)+1, newCap)
	copy(ns, s)
	ns[len(s)] = v
	return ns
}

func nextSliceMetaDelta(curLen, curCap int, elemSize uintptr) int64 {
	if curLen < curCap {
		return 0
	}
	newCap := nextSliceCap(curCap, curLen+1)
	return int64(newCap-curCap) * int64(elemSize)
}

// stateMetaBytes returns the Go-side metadata bytes owned directly by State and its
// Arena, GoRefs, Collector, and stringInterner.
func (s *State) stateMetaBytes() int64 {
	var total int64
	if s.arena != nil {
		total += s.arena.MetaBytes()
	}
	if s.intern.bootstrapping && s.intern.bootArena != nil {
		total += s.intern.bootArena.MetaBytes()
	}
	if s.goRefs != nil {
		total += s.goRefs.MetaBytes()
	}
	if s.collector != nil {
		total += s.collector.MetaBytes()
	}
	total += s.intern.bucketBytes()
	total += int64(cap(s.protos)) * int64(unsafe.Sizeof((*boundProto)(nil)))
	total += int64(cap(s.freeProtoIDs)) * int64(unsafe.Sizeof(uint32(0)))
	total += int64(cap(s.hashedTables)) * int64(unsafe.Sizeof(arena.ObjRef(0)))
	total += int64(cap(s.twups)) * int64(unsafe.Sizeof(arena.ObjRef(0)))
	total += int64(cap(s.deferredStackFrees)) * int64(unsafe.Sizeof(deferredStackFree{}))
	total += int64(cap(s.openFiles)) * int64(unsafe.Sizeof((*fileInner)(nil)))
	total += int64(cap(s.shapes.transShapes)) * int64(unsafe.Sizeof(arena.ObjRef(0)))
	total += int64(cap(s.shapes.proxyShapes)) * int64(unsafe.Sizeof(arena.ObjRef(0)))
	total += mapBackingBytes(s.shapes.metaRootsPeak, unsafe.Sizeof(metaRootKey{}), unsafe.Sizeof(arena.ObjRef(0)))
	total += mapBackingBytes(s.shapes.metaTransPeak, unsafe.Sizeof(metaTransKey{}), unsafe.Sizeof(arena.ObjRef(0)))
	total += int64(cap(s.pinnedOverflow)) * int64(unsafe.Sizeof(pinnedSlot{}))
	if cap(s.tempRoots) > len(s.tempRootsBuf) {
		total += int64(cap(s.tempRoots)) * int64(unsafe.Sizeof(arena.ObjRef(0)))
	}
	total += mapBackingBytes(s.immUpvalTokensPeak, unsafe.Sizeof(uint32(0)), unsafe.Sizeof([]uint64(nil))) + s.immUpvalTokenSliceBytes
	return total
}

// MemoryStats returns a structured breakdown of the State's VM-accounted memory.
func (s *State) MemoryStats() MemoryStats {
	var st MemoryStats
	if s.arena != nil {
		st.ArenaBytes = s.arena.AllocBytes()
	}
	if s.intern.bootstrapping && s.intern.bootArena != nil {
		st.ArenaBytes += s.intern.bootArena.AllocBytes()
	}
	st.ExtraBytes = max(s.extraMemBytes, 0)
	st.TempBytes = max(s.tempBytes, 0)
	st.MetaBytes = max(s.stateMetaBytes(), 0)
	st.ReservedBytes = max(s.reservedMemBytes, 0)
	return st
}

// MemoryUsage returns the current actual VM-accounted memory usage in bytes
// (excluding unmaterialized capacity reservations).
func (s *State) MemoryUsage() int64 {
	return s.MemoryStats().ActualBytes()
}

// ReservedMemory returns the bytes currently held in unmaterialized capacity reservations
// (such as lazy Table.arrHint preallocations).
func (s *State) ReservedMemory() int64 {
	if s.reservedMemBytes < 0 {
		return 0
	}
	return s.reservedMemBytes
}

// BudgetUsage returns ActualBytes + ReservedBytes, the value enforced against SetMemoryLimit.
func (s *State) BudgetUsage() int64 {
	return s.MemoryStats().BudgetBytes()
}

func (s *State) wouldExceedMem(delta int64) bool {
	if s.memLimit <= 0 {
		return false
	}
	if delta < 0 || delta > s.memLimit {
		return true
	}
	return s.BudgetUsage() > s.memLimit-delta
}

func (s *State) accountExtra(delta int64, chargeDebt bool) {
	if delta <= 0 {
		return
	}
	s.extraMemBytes += delta
	if chargeDebt && s.collector != nil {
		s.collector.AddDebt(delta)
	}
}

func (s *State) releaseExtra(delta int64) {
	if delta <= 0 {
		return
	}
	if s.extraMemBytes > delta {
		s.extraMemBytes -= delta
	} else {
		s.extraMemBytes = 0
	}
}

func (s *State) accountTemp(delta int64) {
	if delta <= 0 {
		return
	}
	s.tempBytes += delta
}

func (s *State) releaseTemp(delta int64) {
	if delta <= 0 {
		return
	}
	if s.tempBytes > delta {
		s.tempBytes -= delta
	} else {
		s.tempBytes = 0
	}
}

func (s *State) reserveMem(delta int64) {
	if delta <= 0 {
		return
	}
	s.reservedMemBytes += delta
	if s.collector != nil {
		s.collector.AddDebt(delta)
	}
}

func (s *State) releaseReservedMem(delta int64) {
	if delta <= 0 {
		return
	}
	if s.reservedMemBytes > delta {
		s.reservedMemBytes -= delta
	} else {
		s.reservedMemBytes = 0
	}
}

// checkMem verifies that allocating delta bytes stays within s.memLimit (against BudgetUsage).
// On limit pressure it runs one emergency GC cycle (without invoking __gc finalizers,
// matching PUC-Rio Lua's emergency collector).
func (s *State) checkMem(delta int64) error {
	if delta < 0 {
		return s.memError()
	}
	if s.wouldExceedMem(delta) {
		if delta > s.memLimit {
			return s.memError()
		}
		s.collectEmergency()
		if s.abortErr != nil {
			return s.abortErr
		}
		if s.wouldExceedMem(delta) {
			return s.memError()
		}
	}
	return nil
}

// collectEmergencyWithRoots runs one emergency GC cycle while rooting r1..r3
// and refs, then restores s.tempRoots to its exact prior slice header so any
// temporary heap growth of s.tempRoots is dropped immediately (even under
// nested outer spills).
//
//go:noinline
func (s *State) collectEmergencyWithRoots(r1, r2, r3 Value, refs []Value) error {
	saved := s.tempRoots
	s.PinTemp(r1)
	s.PinTemp(r2)
	s.PinTemp(r3)
	for _, rv := range refs {
		s.PinTemp(rv)
	}
	s.collectEmergency()
	s.tempRoots = saved
	return s.abortErr
}

// checkMemWithRoots behaves like checkMem, temporarily rooting up to three live Values
// across emergency GC when allocation pressure triggers a collection.
func (s *State) checkMemWithRoots(delta int64, r1, r2, r3 Value) error {
	if delta < 0 {
		return s.memError()
	}
	if s.wouldExceedMem(delta) {
		if delta > s.memLimit {
			return s.memError()
		}
		if err := s.collectEmergencyWithRoots(r1, r2, r3, nil); err != nil {
			return err
		}
		if s.wouldExceedMem(delta) {
			return s.memError()
		}
	}
	return nil
}

// checkMemDynamic behaves like checkMem, recomputing the allocator-dependent byte
// delta after emergency GC so pages returned or buckets shrunk during GC are
// accurately priced on the retry.
func (s *State) checkMemDynamic(calc func() int64) error {
	if s.memLimit <= 0 {
		return nil
	}
	delta := calc()
	if delta < 0 {
		return s.memError()
	}
	if s.wouldExceedMem(delta) {
		if delta > s.memLimit && delta > 1<<20 {
			return s.memError()
		}
		s.collectEmergency()
		if s.abortErr != nil {
			return s.abortErr
		}
		delta = calc()
		if delta < 0 || s.wouldExceedMem(delta) {
			return s.memError()
		}
	}
	return nil
}

// checkMemDynamicWithRoots behaves like checkMemWithRoots, recomputing the
// allocator-dependent byte delta after emergency GC while rooting r1..r3.
func (s *State) checkMemDynamicWithRoots(calc func() int64, r1, r2, r3 Value) error {
	if s.memLimit <= 0 {
		return nil
	}
	delta := calc()
	if delta < 0 {
		return s.memError()
	}
	if s.wouldExceedMem(delta) {
		if delta > s.memLimit && delta > 1<<20 {
			return s.memError()
		}
		if err := s.collectEmergencyWithRoots(r1, r2, r3, nil); err != nil {
			return err
		}
		delta = calc()
		if delta < 0 || s.wouldExceedMem(delta) {
			return s.memError()
		}
	}
	return nil
}

func (s *State) arenaAllocCost(size int) int64 {
	if size <= 0 {
		return 0
	}
	cost := arenaRoundedBytes(size)
	if s.arena != nil {
		cost += s.arena.NextAllocMetaDelta(size)
	}
	return cost
}

func (s *State) arenaReplaceCost(oldRef arena.ObjRef, newSize int) int64 {
	if newSize <= 0 {
		return 0
	}
	cost := arenaRoundedBytes(newSize)
	if s.arena != nil {
		if oldRef != arena.NullRef {
			cost -= int64(s.arena.SlotSize(oldRef))
		}
		cost += s.arena.NextReplaceMetaDelta(oldRef, newSize)
	}
	if cost < 0 {
		return 0
	}
	return cost
}

func (s *State) arenaBatchReplaceCost(freeRefs []arena.ObjRef, allocSizes ...int) int64 {
	var cost int64
	for _, sz := range allocSizes {
		if sz > 0 {
			cost += arenaRoundedBytes(sz)
		}
	}
	if s.arena != nil {
		for _, ref := range freeRefs {
			if ref != arena.NullRef {
				cost -= int64(s.arena.SlotSize(ref))
			}
		}
		cost += s.arena.NextBatchReplaceMetaDelta(freeRefs, allocSizes...)
	}
	if cost < 0 {
		return 0
	}
	return cost
}

func (s *State) nextProtoMetaDelta(newProtos int) int64 {
	if newProtos <= 0 {
		return 0
	}
	free := len(s.freeProtoIDs)
	if newProtos <= free {
		return 0
	}
	needAppend := newProtos - free
	curLen := len(s.protos)
	if curLen == 0 {
		curLen = 1
	}
	curCap := cap(s.protos)
	if curLen+needAppend <= curCap {
		return 0
	}
	newCap := nextSliceCap(curCap, curLen+needAppend)
	return int64(newCap-curCap) * int64(unsafe.Sizeof((*boundProto)(nil)))
}
