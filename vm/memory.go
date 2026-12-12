package vm

import (
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

// MemoryStats describes the VM storage charged to one State. Slab slack,
// shared frozen strings and host-owned objects are outside this budget.
type MemoryStats struct {
	ArenaBytes     int64 // Live slots, including size-class rounding.
	RetainedBytes  int64 // Bound bytecode and file buffers.
	TemporaryBytes int64 // In-flight reads and compilation.
	MetadataBytes  int64 // VM directories, GC worklists and indexes.
	ReservedBytes  int64 // Lazy table capacity without backing storage.
}

// Used returns the current charge for allocated storage.
func (m MemoryStats) Used() int64 {
	return m.ArenaBytes + m.RetainedBytes + m.TemporaryBytes + m.MetadataBytes
}

// Budget returns the amount charged against the memory limit.
func (m MemoryStats) Budget() int64 { return m.Used() + m.ReservedBytes }

// Go does not expose map capacity. Charge live keys and values, without
// estimating runtime bucket overhead or traversing the map on allocation.
func mapBytes[K comparable, V any](m map[K]V) int64 {
	return int64(len(m)) * mapEntryBytes(m)
}

func mapEntryBytes[K comparable, V any](map[K]V) int64 {
	return int64(unsafe.Sizeof(*new(K)) + unsafe.Sizeof(*new(V)))
}

func (s *State) MemoryStats() MemoryStats {
	if s.collector == nil {
		return MemoryStats{}
	}
	live := s.arena.AllocBytes()
	meta := s.arena.MetadataBytes() + s.goRefs.MetadataBytes() +
		s.collector.MetadataBytes() + s.intern.bucketBytes() +
		arena.SliceBytes(s.protos) + arena.SliceBytes(s.freeProtoIDs) +
		arena.SliceBytes(s.hashedTables) + arena.SliceBytes(s.twups) +
		arena.SliceBytes(s.deferredStackFrees) + arena.SliceBytes(s.openFiles) +
		arena.SliceBytes(s.shapes.transShapes) + arena.SliceBytes(s.shapes.proxyShapes) +
		mapBytes(s.shapes.metaRoots) + mapBytes(s.shapes.metaTrans) + mapBytes(s.pinnedRefs) +
		arena.SliceBytes(s.natives.entries) + mapBytes(s.natives.byFunc) +
		int64(len(s.natives.entries))*int64(unsafe.Sizeof(NativeFunc{})) +
		mapBytes(s.immUpvalTokens) + s.tokenBytes
	if cap(s.tempRoots) > len(s.tempRootsBuf) {
		meta += arena.SliceBytes(s.tempRoots)
	}
	if s.intern.bootstrapping && s.intern.bootArena != nil {
		live += s.intern.bootArena.AllocBytes()
		meta += s.intern.bootArena.MetadataBytes()
	}
	return MemoryStats{
		ArenaBytes:     live,
		RetainedBytes:  s.extraMemBytes,
		TemporaryBytes: s.tempBytes,
		ReservedBytes:  s.reservedBytes,
		MetadataBytes:  meta,
	}
}

// MemoryUsage excludes capacity reservations until they materialize.
func (s *State) MemoryUsage() int64 { return s.MemoryStats().Used() }

// Lua sees the requested array capacity immediately, as with lua_createtable.
// Host bookkeeping is not Lua heap storage.
func (s *State) luaHeapBytes() int64 {
	return s.arena.AllocBytes() + s.extraMemBytes + s.tempBytes + s.reservedBytes + s.intern.bucketBytes()
}

func (s *State) fits(delta int64) bool {
	return delta >= 0 && s.MemoryStats().Budget() <= s.memLimit-delta
}

// A failed allocation gets one emergency collection without finalizers.
// Recalculate growth because collection can free slots or whole pages.
func (s *State) checkGrowth(cost func() int64, roots ...Value) error {
	if s.memLimit <= 0 || s.fits(cost()) {
		return nil
	}
	return s.retryGrowth(func() (int64, error) { return cost(), nil }, roots)
}

func (s *State) retryGrowth(cost func() (int64, error), roots []Value) error {
	saved := s.tempRoots
	for _, v := range roots {
		s.PinTemp(v)
	}
	s.collectEmergency()
	s.tempRoots = saved
	if s.abortErr != nil {
		return s.abortErr
	}
	delta, err := cost()
	if err != nil {
		return err
	}
	if !s.fits(delta) {
		return s.memError()
	}
	return nil
}

func (s *State) checkMem(delta int64, roots ...Value) error {
	if delta < 0 {
		return s.memError()
	}
	return s.checkGrowth(func() int64 { return delta }, roots...)
}

func (s *State) checkResize(old arena.ObjRef, size int, roots ...Value) error {
	return s.checkGrowth(func() int64 {
		return max(0, s.arena.Cost(size)-int64(s.arena.SlotSize(old)))
	}, roots...)
}

// Compilers and undumpers report a cumulative estimate. Charge only growth
// within this operation and release it before Load takes over the result.
type tempCharge struct {
	s     *State
	bytes int64
}

func (c *tempCharge) grow(total int64) error {
	delta := total - c.bytes
	if delta <= 0 {
		return nil
	}
	if err := c.s.checkMem(delta); err != nil {
		return err
	}
	c.s.tempBytes += delta
	c.bytes = total
	return nil
}

func (c *tempCharge) release() {
	c.s.tempBytes -= c.bytes
	c.bytes = 0
}

func (s *State) reserve(bytes int64) {
	s.reservedBytes += bytes
	s.collector.AddDebt(bytes)
}

func (s *State) retain(bytes int64) {
	s.extraMemBytes += bytes
	s.collector.AddDebt(bytes)
}
