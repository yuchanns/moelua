package vm

import (
	"errors"

	"github.com/yuchanns/moelua/internal/arena"
)

var (
	errReserveNeedGC  = errors.New("reserve needs emergency GC")
	errReserveInvalid = errors.New("reserve size invalid")
)

// MemoryStats reports a State's O(1) incremental memory accounting breakdown.
type MemoryStats = arena.MemoryStats

// SetMemoryLimit sets a per-State VM memory limit in bytes (<= 0 disables the limit).
// Allocations exceeding the limit trigger at most one emergency GC cycle (without
// running __gc finalizers) before raising a recoverable Lua "not enough memory" error.
func (s *State) SetMemoryLimit(limit int64) {
	if limit < 0 {
		limit = 0
	}
	s.memLimit = limit
	s.mem.SetLimit(limit)
	s.memExceeded = false
}

// MemoryUsage returns the current VM-accounted occupied memory in bytes in O(1)
// (Live + Metadata + Temporary, excluding unmaterialized Reserved bytes).
func (s *State) MemoryUsage() int64 {
	return s.mem.Used()
}

// MemoryStats returns the O(1) four-category memory accounting breakdown for this State.
func (s *State) MemoryStats() MemoryStats {
	return s.mem.Stats()
}

// CollectEmergency implements arena.EmergencyCollector with zero heap allocations.
func (s *State) CollectEmergency() {
	s.collectEmergency()
}

func (s *State) addExtraMem(delta int64, adjustDebt bool) {
	if delta <= 0 {
		return
	}
	s.extraMemBytes += delta
	s.mem.AdjustLive(delta, adjustDebt)
}

func (s *State) addExtraMemInTx(tx *arena.ReserveTx, delta int64, adjustDebt bool) error {
	if delta <= 0 {
		return nil
	}
	if tx != nil && tx.Active() {
		if !s.mem.CommitTxDelta(tx, delta, adjustDebt) {
			return s.memError()
		}
		s.extraMemBytes += delta
		return nil
	}
	s.extraMemBytes += delta
	s.mem.AdjustLive(delta, adjustDebt)
	return nil
}

func (s *State) subExtraMem(delta int64) {
	if delta <= 0 {
		return
	}
	if delta > s.extraMemBytes {
		delta = s.extraMemBytes
	}
	s.extraMemBytes -= delta
	if delta > 0 {
		s.mem.AdjustLive(-delta, true)
	}
}

func (s *State) addTempMem(delta int64) error {
	if delta <= 0 {
		return nil
	}
	if !s.mem.AddTemporary(delta) {
		return s.memError()
	}
	return nil
}

func (s *State) subTempMem(delta int64) {
	s.mem.SubTemporary(delta)
}

// checkMem verifies that allocating delta bytes stays within s.memLimit, running at
// most one emergency GC cycle on pressure if permitted.
func (s *State) checkMem(delta int64) error {
	if delta < 0 {
		return s.memError()
	}
	if !s.mem.Check(delta) {
		return s.memError()
	}
	return nil
}

// checkMemWithRoots behaves like checkMem, temporarily rooting live Values
// across emergency GC only when allocation pressure triggers collection.
func (s *State) checkMemWithRoots(delta int64, roots []Value) error {
	if delta < 0 {
		return s.memError()
	}
	if s.memLimit <= 0 || s.mem.CanFit(delta) {
		return nil
	}
	return s.checkMemRootedSlow(delta, roots)
}

//go:noinline
func (s *State) checkMemRootedSlow(delta int64, roots []Value) error {
	if !s.tryEmergencyGCWithRoots(NilValue(), NilValue(), NilValue(), roots) || !s.mem.CanFit(delta) {
		return s.memError()
	}
	return nil
}

func (s *State) allocArena(size int, zero bool) (arena.ObjRef, error) {
	var (
		ref arena.ObjRef
		err error
	)
	if zero {
		ref, err = s.arena.AllocZeroed(size)
	} else {
		ref, err = s.arena.Alloc(size)
	}
	if err != nil {
		return arena.NullRef, s.memError()
	}
	return ref, nil
}

func (s *State) tryAllocArenaNoGC(size int, zero bool) (arena.ObjRef, bool) {
	if s.memLimit > 0 {
		s.mem.EnterStopEmergency()
		defer s.mem.LeaveStopEmergency()
	}
	var (
		ref arena.ObjRef
		err error
	)
	if zero {
		ref, err = s.arena.AllocZeroed(size)
	} else {
		ref, err = s.arena.Alloc(size)
	}
	return ref, err == nil
}

func (s *State) allocArenaWithRoots(size int, zero bool, r1, r2, r3 Value) (arena.ObjRef, error) {
	if s.memLimit <= 0 {
		return s.allocArena(size, zero)
	}
	return s.allocArenaRootedSlow(size, zero, r1, r2, r3, nil)
}

func (s *State) allocArenaWithRootSlice(size int, zero bool, r1, r2, r3 Value, extra []Value) (arena.ObjRef, error) {
	if s.memLimit <= 0 {
		return s.allocArena(size, zero)
	}
	return s.allocArenaRootedSlow(size, zero, r1, r2, r3, extra)
}

//go:noinline
func (s *State) allocArenaRootedSlow(size int, zero bool, r1, r2, r3 Value, extra []Value) (arena.ObjRef, error) {
	liveDelta, metaDelta, ok := s.arena.AllocCost(size)
	if !ok {
		return arena.NullRef, s.memError()
	}
	if !s.mem.CanFit(liveDelta + metaDelta) {
		if !s.tryEmergencyGCWithRoots(r1, r2, r3, extra) {
			return arena.NullRef, s.memError()
		}
	}
	ref, ok := s.tryAllocArenaNoGC(size, zero)
	if !ok {
		return arena.NullRef, s.memError()
	}
	return ref, nil
}

func (s *State) reallocArena(oldRef arena.ObjRef, oldUsed, newSize int, zeroTail bool) (arena.ObjRef, error) {
	ref, err := s.arena.Realloc(oldRef, oldUsed, newSize, zeroTail)
	if err != nil {
		return arena.NullRef, s.memError()
	}
	return ref, nil
}

func (s *State) tryReallocArenaNoGC(oldRef arena.ObjRef, oldUsed, newSize int, zeroTail bool) (arena.ObjRef, bool) {
	if s.memLimit > 0 {
		s.mem.EnterStopEmergency()
		defer s.mem.LeaveStopEmergency()
	}
	ref, err := s.arena.Realloc(oldRef, oldUsed, newSize, zeroTail)
	return ref, err == nil
}

func (s *State) reallocArenaWithRoots(oldRef arena.ObjRef, oldUsed, newSize int, zeroTail bool, r1, r2, r3 Value) (arena.ObjRef, error) {
	if s.memLimit <= 0 {
		ref, err := s.arena.Realloc(oldRef, oldUsed, newSize, zeroTail)
		if err != nil {
			return arena.NullRef, s.memError()
		}
		return ref, nil
	}
	return s.reallocArenaRootedSlow(oldRef, oldUsed, newSize, zeroTail, r1, r2, r3, nil)
}

func (s *State) reallocArenaWithRootSlice(oldRef arena.ObjRef, oldUsed, newSize int, zeroTail bool, r1, r2, r3 Value, extra []Value) (arena.ObjRef, error) {
	if s.memLimit <= 0 {
		ref, err := s.arena.Realloc(oldRef, oldUsed, newSize, zeroTail)
		if err != nil {
			return arena.NullRef, s.memError()
		}
		return ref, nil
	}
	return s.reallocArenaRootedSlow(oldRef, oldUsed, newSize, zeroTail, r1, r2, r3, extra)
}

//go:noinline
func (s *State) reallocArenaRootedSlow(oldRef arena.ObjRef, oldUsed, newSize int, zeroTail bool, r1, r2, r3 Value, extra []Value) (arena.ObjRef, error) {
	liveDelta, metaDelta, ok := s.arena.ReallocCost(oldRef, newSize)
	if !ok {
		return arena.NullRef, s.memError()
	}
	if !s.mem.CanFitRealloc(liveDelta + metaDelta) {
		if !s.tryEmergencyGCWithRoots(r1, r2, r3, extra) {
			return arena.NullRef, s.memError()
		}
	}
	ref, ok := s.tryReallocArenaNoGC(oldRef, oldUsed, newSize, zeroTail)
	if !ok {
		return arena.NullRef, s.memError()
	}
	return ref, nil
}

func (s *State) allocGC(size int, kind uint8) (arena.ObjRef, error) {
	ref, err := s.collector.Alloc(size, kind)
	if err != nil {
		return arena.NullRef, s.memError()
	}
	return ref, nil
}

func (s *State) tryAllocGCNoGC(size int, kind uint8) (arena.ObjRef, bool) {
	if s.memLimit > 0 {
		s.mem.EnterStopEmergency()
		defer s.mem.LeaveStopEmergency()
	}
	ref, err := s.collector.Alloc(size, kind)
	return ref, err == nil
}

func (s *State) allocGCWithRoots(size int, kind uint8, r1, r2, r3 Value) (arena.ObjRef, error) {
	if s.memLimit > 0 {
		liveDelta, metaDelta, ok := s.arena.AllocCost(size)
		if !ok {
			return arena.NullRef, s.memError()
		}
		if !s.mem.CanFit(liveDelta + metaDelta) {
			if !s.tryEmergencyGCWithRoots(r1, r2, r3, nil) {
				return arena.NullRef, s.memError()
			}
		}
		ref, ok := s.tryAllocGCNoGC(size, kind)
		if !ok {
			return arena.NullRef, s.memError()
		}
		return ref, nil
	}
	return s.allocGC(size, kind)
}

// reserveVerifiedNoGC reserves a pre-checked (totalNeed, credit) pair that the caller
// already verified fits without emergency GC.
func (s *State) reserveVerifiedNoGC(totalNeed, credit int64) arena.ReserveTx {
	tx, err := s.beginReserveNoGC(totalNeed, credit)
	if err != nil {
		panic("verified arena reservation failed")
	}
	return tx
}

// beginReserveNoGC reserves exact net budget for precomputed (totalNeed, credit)
// without invoking emergency GC.
func (s *State) beginReserveNoGC(totalNeed, credit int64) (arena.ReserveTx, error) {
	need := totalNeed - credit
	if totalNeed == 0 || (need <= 0 && s.mem.CanFitRealloc(need)) {
		tx, _ := s.mem.BeginReserveNoGC(0, credit)
		return tx, nil
	}
	if need > 0 {
		if tx, ok := s.mem.BeginReserveNoGC(need, credit); ok {
			return tx, nil
		}
	}
	return arena.ReserveTx{}, errReserveNeedGC
}

// tryBeginReplaceNoGC reserves exact net budget (via Arena.ReplaceCost plus optional
// extra/GoRefs costs) without invoking emergency GC. Returns nil on success,
// errReserveNeedGC when budget requires emergency GC retry, or errReserveInvalid on overflow.
func (s *State) tryBeginReplaceNoGC(newSizes []int, oldRefs []arena.ObjRef, extraNeed, extraCredit int64, goRefsCount int) (arena.ReserveTx, error) {
	allocLive, allocMeta, freeLive, freeMeta, ok := s.arena.ReplaceCost(newSizes, oldRefs)
	if !ok {
		return arena.ReserveTx{}, errReserveInvalid
	}
	if goRefsCount > 0 && (goRefsCount > 1 || !s.goRefs.CanAllocFast()) {
		goRefsMeta, gok := s.goRefs.AllocBatchCost(goRefsCount)
		if !gok {
			return arena.ReserveTx{}, errReserveInvalid
		}
		allocMeta = safeAddInt64(allocMeta, goRefsMeta)
	}
	credit := safeAddInt64(safeAddInt64(freeLive, freeMeta), extraCredit)
	totalNeed := safeAddInt64(safeAddInt64(allocLive, allocMeta), extraNeed)
	return s.beginReserveNoGC(totalNeed, credit)
}

// beginReplaceTxWithRoots reserves exact net budget (via Arena.ReplaceCost) for a
// multi-block allocation or block replacement. On the unlimited fast path (s.memLimit <= 0),
// returns an inactive zero-cost ReserveTx immediately. Always pair with defer tx.Release(&s.mem).
func (s *State) beginReplaceTxWithRoots(newSizes []int, oldRefs []arena.ObjRef, extraNeed, extraCredit int64, r1, r2, r3 Value) (arena.ReserveTx, error) {
	return s.beginReplaceTx(newSizes, oldRefs, extraNeed, extraCredit, 0, r1, r2, r3, nil)
}

func (s *State) beginReplaceTx(newSizes []int, oldRefs []arena.ObjRef, extraNeed, extraCredit int64, goRefsCount int, r1, r2, r3 Value, extra []Value) (arena.ReserveTx, error) {
	if s.memLimit <= 0 {
		return arena.ReserveTx{}, nil
	}
	tx, err := s.tryBeginReplaceNoGC(newSizes, oldRefs, extraNeed, extraCredit, goRefsCount)
	if err == nil {
		return tx, nil
	}
	if err != errReserveNeedGC {
		return arena.ReserveTx{}, s.memError()
	}
	if !s.tryEmergencyGCWithRoots(r1, r2, r3, extra) {
		return arena.ReserveTx{}, s.memError()
	}
	tx, err = s.tryBeginReplaceNoGC(newSizes, oldRefs, extraNeed, extraCredit, goRefsCount)
	if err != nil {
		return arena.ReserveTx{}, s.memError()
	}
	return tx, nil
}

func (s *State) allocGoRefWithRoot(v any, root Value) (arena.GoHandle, error) {
	if s.memLimit > 0 && !s.goRefs.CanAllocFast() {
		metaDelta, ok := s.goRefs.AllocCost()
		if !ok {
			return arena.NullGoHandle, s.memError()
		}
		if metaDelta > 0 && !s.mem.CanFit(metaDelta) {
			if !s.tryEmergencyGCWithRoots(root, NilValue(), NilValue(), nil) {
				return arena.NullGoHandle, s.memError()
			}
			s.mem.EnterStopEmergency()
			h, err := s.goRefs.Alloc(v)
			s.mem.LeaveStopEmergency()
			if err != nil {
				return arena.NullGoHandle, s.memError()
			}
			return h, nil
		}
	}
	h, err := s.goRefs.Alloc(v)
	if err != nil {
		return arena.NullGoHandle, s.memError()
	}
	return h, nil
}

// rawSetStrVal interns key and stores val on t, pinning t and val across the
// key allocation when a memory limit is active so emergency GC cannot sweep them.
func (s *State) rawSetStrVal(t *Table, key string, val Value) error {
	pinned := s.memLimit > 0
	var mark int
	if pinned {
		mark = s.PinTempMark()
		if err := s.PinTemp(TableValue(t), val); err != nil {
			s.UnpinTemp(mark)
			return err
		}
	}
	k, err := s.Intern(key)
	if pinned {
		s.UnpinTemp(mark)
	}
	if err != nil {
		return err
	}
	t.RawSetStr(s, k, val)
	return s.ConsumeMemErr()
}

// rawSetStrStr interns key and val and stores key -> val on t, pinning t and
// the interned key across the second string allocation under memory limits.
func (s *State) rawSetStrStr(t *Table, key, val string) error {
	pinned := s.memLimit > 0
	var mark int
	if pinned {
		mark = s.PinTempMark()
		if err := s.PinTemp(TableValue(t)); err != nil {
			s.UnpinTemp(mark)
			return err
		}
	}
	k, err := s.Intern(key)
	if err != nil {
		if pinned {
			s.UnpinTemp(mark)
		}
		return err
	}
	if pinned {
		if err := s.PinTemp(StringValue(k)); err != nil {
			s.UnpinTemp(mark)
			return err
		}
	}
	v, err := s.Intern(val)
	if pinned {
		s.UnpinTemp(mark)
	}
	if err != nil {
		return err
	}
	t.RawSetStr(s, k, StringValue(v))
	return s.ConsumeMemErr()
}
