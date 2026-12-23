package vm

import (
	"bufio"
	"errors"
	"io"

	"github.com/yuchanns/moelua/internal/arena"
)

var (
	errReserveNeedGC  = errors.New("reserve needs emergency GC")
	errReserveInvalid = errors.New("reserve size invalid")
)

// MemoryStats reports a State's O(1) incremental memory accounting breakdown.
type MemoryStats = arena.MemoryStats

// MemoryResource supplies, resizes, and reclaims 8-byte-aligned backing byte blocks for a
// State's noscan Arena (slab pages, large spans, and per-State template clones) and
// external Lua byte buffers. A nil MemoryResource uses Go's default heap allocator.
type MemoryResource = arena.MemoryResource

// ErrMemoryResourceBusy is returned when replacing a State's MemoryResource is attempted
// from inside a MemoryResource callback, during active GC mark/sweep or emergency GC, or
// during State.Close teardown.
var ErrMemoryResourceBusy = arena.ErrMemoryResourceBusy

func (s *State) allocCanFail() bool {
	return s.allocGuarded
}

// MemoryResource returns the State's currently active MemoryResource (nil for Go's default
// heap allocator or a closed State).
func (s *State) MemoryResource() MemoryResource {
	if s.IsClosed() {
		return nil
	}
	return s.arena.Resource()
}

// SetMemoryResource replaces the State's active MemoryResource and returns the previous one.
// Passing nil restores Go's default heap allocator. Existing live blocks stay valid and are
// released back to their original owning MemoryResource on free, cross-resource realloc, or
// State.Close; all subsequent allocations route to res.
//
// Replacement is rejected with ErrStateClosed on a closed State, or ErrMemoryResourceBusy
// while executing inside a MemoryResource callback, during active GC mark/sweep or
// emergency GC, or during State.Close teardown. Replacement is allowed during normal Go
// callbacks and normal (non-closing) __gc finalizers.
func (s *State) SetMemoryResource(res MemoryResource) (MemoryResource, error) {
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	if s.collector.InGC() || s.collector.IsEmergency() || s.collector.IsClosing() {
		return nil, ErrMemoryResourceBusy
	}
	delta, err := s.arena.PrepareSetResource(res)
	if err != nil {
		return nil, err
	}
	if s.intern.bootArena != nil {
		bdelta, berr := s.intern.bootArena.PrepareSetResource(res)
		if berr != nil {
			return nil, berr
		}
		delta += bdelta
	}
	if s.memLimit > 0 && delta > 0 && !s.mem.CanFit(delta) {
		if !s.mem.TryEmergencyGC() {
			return nil, s.memError()
		}
		delta, err = s.arena.PrepareSetResource(res)
		if err != nil {
			return nil, err
		}
		if s.intern.bootArena != nil {
			bdelta, berr := s.intern.bootArena.PrepareSetResource(res)
			if berr != nil {
				return nil, berr
			}
			delta += bdelta
		}
		if delta > 0 && !s.mem.CanFit(delta) {
			return nil, s.memError()
		}
	}
	prev, err := s.arena.SetResource(res)
	if err != nil {
		return nil, err
	}
	if s.intern.bootArena != nil {
		if _, berr := s.intern.bootArena.SetResource(res); berr != nil {
			_, _ = s.arena.SetResource(prev)
			return nil, berr
		}
	}
	s.hasMemResource = res != nil
	s.allocGuarded = s.memLimit > 0 || s.hasMemResource
	return prev, nil
}

// SetMemoryLimit sets a per-State VM memory limit in bytes (<= 0 disables the limit).
// Enforcement checks MemoryStats.Budget() (Live + Metadata + Reserved + Temporary);
// allocations exceeding the limit trigger at most one emergency GC cycle (without
// running __gc finalizers) before raising a recoverable Lua "not enough memory" error.
// Lowering the limit below current MemoryUsage() takes effect on subsequent allocations
// without immediately failing or forcing a collection.
func (s *State) SetMemoryLimit(limit int64) {
	if s.IsClosed() {
		return
	}
	s.setMemoryLimit(limit)
}

func (s *State) setMemoryLimit(limit int64) {
	if limit < 0 {
		limit = 0
	}
	s.memLimit = limit
	s.allocGuarded = limit > 0 || s.hasMemResource
	s.mem.SetLimit(limit)
	s.memExceeded = false
}

// MemoryLimit returns the configured per-State VM memory limit in bytes (0 if unlimited or closed).
func (s *State) MemoryLimit() int64 {
	if s.IsClosed() {
		return 0
	}
	return s.mem.Limit()
}

// MemoryUsage returns the current VM-accounted occupied memory in bytes in O(1)
// (Live + Metadata + Temporary, excluding unmaterialized Reserved bytes).
// Compare with GCCount / collectgarbage("count"), which report LuaBytes (Live + Temporary)
// without internal Arena/VM metadata, and MemoryLimit, which bounds MemoryStats.Budget().
func (s *State) MemoryUsage() int64 {
	if s.IsClosed() {
		return 0
	}
	return s.mem.Used()
}

// MemoryStats returns the O(1) four-category memory accounting breakdown for this State.
func (s *State) MemoryStats() MemoryStats {
	if s.IsClosed() {
		return MemoryStats{}
	}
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

func (s *State) subTempMem(delta int64) {
	s.mem.SubTemporary(delta)
}

// tempMemTracker accounts transient Go scratch buffers (compile/undump/dump/load/file-read)
// against State.mem.Temporary and releases them deterministically via defer.
// When external is true (luaL_Buffer scratch boxes), allocations are budgeted against
// MemoryLimit and Temporary without advancing Collector GC debt (matching lauxlib.c:resizebox).
type tempMemTracker struct {
	held     int64
	external bool
}

func (t *tempMemTracker) addAccount(s *State, delta int64) {
	if t.external {
		s.mem.AddExternalTemporaryUnchecked(delta)
	} else {
		s.mem.AddTemporaryUnchecked(delta)
	}
}

func (t *tempMemTracker) subAccount(s *State, delta int64) {
	if t.external {
		s.mem.SubExternalTemporary(delta)
	} else {
		s.subTempMem(delta)
	}
}

func (t *tempMemTracker) set(s *State, total int64) error {
	return t.setWithRoots(s, total, nil)
}

func (t *tempMemTracker) setWithRoots(s *State, total int64, roots []Value) error {
	if total < 0 {
		return s.memError()
	}
	delta := total - t.held
	if delta == 0 {
		return nil
	}
	if delta > 0 {
		if err := s.checkMemWithRoots(delta, roots); err != nil {
			return err
		}
		t.addAccount(s, delta)
	} else {
		t.subAccount(s, -delta)
	}
	t.held = total
	return nil
}

func (t *tempMemTracker) setNoGC(s *State, total int64) bool {
	if total < 0 {
		return false
	}
	delta := total - t.held
	if delta == 0 {
		return true
	}
	if delta > 0 {
		if s.memLimit > 0 && !s.mem.CanFit(delta) {
			return false
		}
		t.addAccount(s, delta)
	} else {
		t.subAccount(s, -delta)
	}
	t.held = total
	return true
}

func (t *tempMemTracker) add(s *State, delta int64) error {
	return t.addWithRoots(s, delta, nil)
}

func (t *tempMemTracker) addWithRoots(s *State, delta int64, roots []Value) error {
	if delta < 0 {
		return s.memError()
	}
	if delta == 0 {
		return nil
	}
	if err := s.checkMemWithRoots(delta, roots); err != nil {
		return err
	}
	t.addAccount(s, delta)
	t.held += delta
	return nil
}

func (t *tempMemTracker) addUnchecked(s *State, delta int64) {
	if delta <= 0 {
		return
	}
	t.addAccount(s, delta)
	t.held += delta
}

func (t *tempMemTracker) sub(s *State, delta int64) {
	if delta <= 0 || t.held == 0 {
		return
	}
	if delta > t.held {
		delta = t.held
	}
	t.subAccount(s, delta)
	t.held -= delta
}

func (t *tempMemTracker) release(s *State) {
	if t.held > 0 {
		t.subAccount(s, t.held)
		t.held = 0
	}
}

// tempByteBuf manages a byte staging buffer whose exact backing capacity is budgeted in
// State.mem.Temporary before each growth (shared by I/O reads, stream loading, and dump).
// When a custom MemoryResource is active, backing blocks are allocated/resized/freed through
// the State's Arena external-buffer hooks with per-block owner tracking across replacement.
type tempByteBuf struct {
	buf       []byte
	ext       arena.ExternalBuf
	temp      *tempMemTracker
	roots     []Value
	baseBytes int64
	maxLen    int
}

func (b *tempByteBuf) syncTemp(s *State) error {
	return b.temp.setWithRoots(s, b.baseBytes+int64(cap(b.buf)), b.roots)
}

func (b *tempByteBuf) freeResBuf(s *State) {
	if !b.ext.Active() {
		return
	}
	if s.arena != nil {
		s.arena.FreeExternal(&b.ext)
	} else {
		b.ext.FreeDirect()
	}
}

func (b *tempByteBuf) release(s *State) {
	b.freeResBuf(s)
	b.buf = nil
	if b.temp != nil {
		b.temp.release(s)
	}
}

func (b *tempByteBuf) grow(s *State, extra, minCap int) error {
	if extra <= 0 {
		return nil
	}
	if b.maxLen > 0 && int64(extra) > int64(b.maxLen)-int64(len(b.buf)) {
		return s.memError()
	}
	need := len(b.buf) + extra
	if need <= cap(b.buf) {
		return nil
	}
	newCap := max(cap(b.buf)*2, need, minCap)
	if b.maxLen > 0 && newCap > b.maxLen {
		newCap = b.maxLen
	}
	prevHeld := b.temp.held
	if err := b.temp.setWithRoots(s, b.baseBytes+int64(newCap), b.roots); err != nil {
		return err
	}
	if !s.hasMemResource && !b.ext.Active() {
		next := make([]byte, len(b.buf), newCap)
		copy(next, b.buf)
		b.buf = next
		return nil
	}
	wasActive := b.ext.Active()
	curLen := len(b.buf)
	nextRaw, err := s.arena.ReallocExternal(&b.ext, newCap, curLen)
	if err != nil {
		if s.tryEmergencyGCWithRoots(NilValue(), NilValue(), NilValue(), b.roots) {
			nextRaw, err = s.arena.ReallocExternal(&b.ext, newCap, curLen)
		}
		if err != nil {
			b.temp.setNoGC(s, prevHeld)
			return s.memError()
		}
	}
	if !wasActive && curLen > 0 {
		copy(nextRaw[:curLen], b.buf)
	}
	b.buf = nextRaw[:curLen:newCap]
	return nil
}

func (b *tempByteBuf) appendBytes(s *State, p []byte, minCap int) error {
	if len(p) == 0 {
		return nil
	}
	if err := b.grow(s, len(p), minCap); err != nil {
		return err
	}
	b.buf = append(b.buf, p...)
	return nil
}

func (b *tempByteBuf) appendString(s *State, str string, minCap int) error {
	if len(str) == 0 {
		return nil
	}
	if err := b.grow(s, len(str), minCap); err != nil {
		return err
	}
	b.buf = append(b.buf, str...)
	return nil
}

type bytePeeker interface {
	Peek(int) ([]byte, error)
}

var _ bytePeeker = (*bufio.Reader)(nil)

// readFrom streams directly into b.buf[len:cap] until EOF or limit bytes (limit < 0 reads all),
// bounding each growth step so large fixed reads against short/truncated streams never over-allocate.
func (b *tempByteBuf) readFrom(s *State, r io.Reader, limit int64, initCap int) error {
	const maxStep = 32768
	rem := limit
	for limit < 0 || rem > 0 {
		if b.maxLen > 0 && len(b.buf) >= b.maxLen {
			var probe [1]byte
			n, err := r.Read(probe[:])
			if n > 0 {
				return s.memError()
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			continue
		}
		avail := cap(b.buf) - len(b.buf)
		if avail == 0 {
			if bp, ok := r.(bytePeeker); ok {
				if peek, perr := bp.Peek(1); len(peek) == 0 && perr != nil {
					if errors.Is(perr, io.EOF) {
						return nil
					}
					return perr
				}
			}
			step := maxStep
			if limit < 0 && cap(b.buf) > 0 {
				// Double buffer capacity up to maxStep (4K -> 8K -> 16K -> 32K -> 64K...)
				// instead of jumping +32 KiB immediately on small boundary reads.
				step = min(cap(b.buf), maxStep)
			}
			if limit >= 0 && rem < int64(step) {
				step = int(rem)
			}
			if cap(b.buf) == 0 && initCap > 0 && initCap < step {
				step = initCap
			}
			if b.maxLen > 0 && step > b.maxLen-len(b.buf) {
				step = b.maxLen - len(b.buf)
			}
			if err := b.grow(s, step, initCap); err != nil {
				return err
			}
			avail = cap(b.buf) - len(b.buf)
		}
		want := min(avail, maxStep)
		if limit >= 0 && int64(want) > rem {
			want = int(rem)
		}
		cur := len(b.buf)
		n, err := r.Read(b.buf[cur : cur+want])
		if n > 0 {
			b.buf = b.buf[:cur+n]
			if limit >= 0 {
				rem -= int64(n)
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *State) commitMetadataInTx(tx *arena.ReserveTx, delta int64) error {
	if delta <= 0 {
		s.mem.AdjustMetadata(delta)
		return nil
	}
	if tx != nil && tx.Active() {
		if !s.mem.CommitTxMetadata(tx, delta) {
			return s.memError()
		}
		return nil
	}
	if err := s.checkMem(delta); err != nil {
		return err
	}
	s.mem.AdjustMetadata(delta)
	return nil
}

func (s *State) commitMetadataWithRoots(delta int64, r1, r2 Value, extra []Value) error {
	if delta <= 0 {
		s.mem.AdjustMetadata(delta)
		return nil
	}
	if s.memLimit > 0 && !s.mem.CanFit(delta) {
		if !s.tryEmergencyGCWithRoots(r1, r2, NilValue(), extra) || !s.mem.CanFit(delta) {
			return s.memError()
		}
	}
	s.mem.AdjustMetadata(delta)
	return nil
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
	if s.allocCanFail() {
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
	if !s.allocCanFail() {
		return s.allocArena(size, zero)
	}
	return s.allocArenaRootedSlow(size, zero, r1, r2, r3, nil)
}

func (s *State) allocArenaWithRootSlice(size int, zero bool, r1, r2, r3 Value, extra []Value) (arena.ObjRef, error) {
	if !s.allocCanFail() {
		return s.allocArena(size, zero)
	}
	return s.allocArenaRootedSlow(size, zero, r1, r2, r3, extra)
}

func (s *State) preCheckAllocRooted(size int, r1, r2, r3 Value, extra []Value) (triedGC bool, ok bool) {
	if s.memLimit <= 0 {
		return false, true
	}
	liveDelta, metaDelta, costOK := s.arena.AllocCost(size)
	if !costOK {
		return false, false
	}
	if s.mem.CanFit(liveDelta + metaDelta) {
		return false, true
	}
	return true, s.tryEmergencyGCWithRoots(r1, r2, r3, extra)
}

//go:noinline
func (s *State) allocArenaRootedSlow(size int, zero bool, r1, r2, r3 Value, extra []Value) (arena.ObjRef, error) {
	triedGC, ok := s.preCheckAllocRooted(size, r1, r2, r3, extra)
	if !ok {
		return arena.NullRef, s.memError()
	}
	if ref, allocOK := s.tryAllocArenaNoGC(size, zero); allocOK {
		return ref, nil
	}
	if !triedGC && s.hasMemResource && s.tryEmergencyGCWithRoots(r1, r2, r3, extra) {
		if ref, allocOK := s.tryAllocArenaNoGC(size, zero); allocOK {
			return ref, nil
		}
	}
	return arena.NullRef, s.memError()
}

func (s *State) reallocArena(oldRef arena.ObjRef, oldUsed, newSize int, zeroTail bool) (arena.ObjRef, error) {
	ref, err := s.arena.Realloc(oldRef, oldUsed, newSize, zeroTail)
	if err != nil {
		return arena.NullRef, s.memError()
	}
	return ref, nil
}

func (s *State) tryReallocArenaNoGC(oldRef arena.ObjRef, oldUsed, newSize int, zeroTail bool) (arena.ObjRef, bool) {
	if s.allocCanFail() {
		s.mem.EnterStopEmergency()
		defer s.mem.LeaveStopEmergency()
	}
	ref, err := s.arena.Realloc(oldRef, oldUsed, newSize, zeroTail)
	return ref, err == nil
}

func (s *State) reallocArenaWithRoots(oldRef arena.ObjRef, oldUsed, newSize int, zeroTail bool, r1, r2, r3 Value) (arena.ObjRef, error) {
	if !s.allocCanFail() {
		ref, err := s.arena.Realloc(oldRef, oldUsed, newSize, zeroTail)
		if err != nil {
			return arena.NullRef, s.memError()
		}
		return ref, nil
	}
	return s.reallocArenaRootedSlow(oldRef, oldUsed, newSize, zeroTail, r1, r2, r3, nil)
}

func (s *State) reallocArenaWithRootSlice(oldRef arena.ObjRef, oldUsed, newSize int, zeroTail bool, r1, r2, r3 Value, extra []Value) (arena.ObjRef, error) {
	if !s.allocCanFail() {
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
	triedGC := false
	if s.memLimit > 0 {
		liveDelta, metaDelta, ok := s.arena.ReallocCost(oldRef, newSize)
		if !ok {
			return arena.NullRef, s.memError()
		}
		if !s.mem.CanFitRealloc(liveDelta + metaDelta) {
			if !s.tryEmergencyGCWithRoots(r1, r2, r3, extra) {
				return arena.NullRef, s.memError()
			}
			triedGC = true
		}
	}
	ref, ok := s.tryReallocArenaNoGC(oldRef, oldUsed, newSize, zeroTail)
	if ok {
		return ref, nil
	}
	if !triedGC && s.hasMemResource {
		if s.tryEmergencyGCWithRoots(r1, r2, r3, extra) {
			if ref, ok = s.tryReallocArenaNoGC(oldRef, oldUsed, newSize, zeroTail); ok {
				return ref, nil
			}
		}
	}
	return arena.NullRef, s.memError()
}

func (s *State) allocGC(size int, kind uint8) (arena.ObjRef, error) {
	ref, err := s.collector.Alloc(size, kind)
	if err != nil {
		return arena.NullRef, s.memError()
	}
	return ref, nil
}

func (s *State) tryAllocGCNoGC(size int, kind uint8) (arena.ObjRef, bool) {
	if s.allocCanFail() {
		s.mem.EnterStopEmergency()
		defer s.mem.LeaveStopEmergency()
	}
	ref, err := s.collector.Alloc(size, kind)
	return ref, err == nil
}

func (s *State) allocGCWithRoots(size int, kind uint8, r1, r2, r3 Value) (arena.ObjRef, error) {
	if !s.allocCanFail() {
		return s.allocGC(size, kind)
	}
	return s.allocGCRootedSlow(size, kind, r1, r2, r3)
}

//go:noinline
func (s *State) allocGCRootedSlow(size int, kind uint8, r1, r2, r3 Value) (arena.ObjRef, error) {
	triedGC, ok := s.preCheckAllocRooted(size, r1, r2, r3, nil)
	if !ok {
		return arena.NullRef, s.memError()
	}
	if ref, allocOK := s.tryAllocGCNoGC(size, kind); allocOK {
		return ref, nil
	}
	if !triedGC && s.hasMemResource && s.tryEmergencyGCWithRoots(r1, r2, r3, nil) {
		if ref, allocOK := s.tryAllocGCNoGC(size, kind); allocOK {
			return ref, nil
		}
	}
	return arena.NullRef, s.memError()
}

// retryMemResourceTx releases tx after a failed in-transaction allocation and runs at most
// one emergency GC cycle when a custom MemoryResource is active and tx did not already
// trigger emergency GC. Returns true if the caller should retry once.
func (s *State) retryMemResourceTx(attempt int, tx *arena.ReserveTx, r1, r2, r3 Value, extra []Value) bool {
	gcTried := tx.GCTried()
	tx.Release(&s.mem)
	if attempt != 0 || !s.hasMemResource || gcTried {
		return false
	}
	if r1.IsGCObject() || r2.IsGCObject() || r3.IsGCObject() || len(extra) > 0 {
		return s.tryEmergencyGCWithRoots(r1, r2, r3, extra)
	}
	return s.mem.TryEmergencyGC()
}

func (s *State) retryMemResourceTxRef(attempt int, tx *arena.ReserveTx, ref arena.ObjRef) bool {
	gcTried := tx.GCTried()
	tx.Release(&s.mem)
	return attempt == 0 && s.hasMemResource && !gcTried &&
		s.tryEmergencyGCWithRefs(ref, arena.NullRef, arena.NullRef, arena.NullRef, arena.NullRef)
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
	if !s.allocCanFail() {
		return arena.ReserveTx{}, nil
	}
	if s.memLimit <= 0 {
		tx, _ := s.mem.BeginReserveNoGC(0, 0)
		return tx, nil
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
	tx.MarkGCTried()
	return tx, nil
}

func (s *State) allocGoRefWithRoot(v any, root Value) (arena.GoHandle, error) {
	return s.allocGoRefWithRoots(v, root, NilValue(), nil)
}

func (s *State) allocGoRefWithRoots(v any, r1, r2 Value, roots []Value) (arena.GoHandle, error) {
	if s.memLimit > 0 && !s.goRefs.CanAllocFast() {
		metaDelta, ok := s.goRefs.AllocCost()
		if !ok {
			return arena.NullGoHandle, s.memError()
		}
		if metaDelta > 0 && !s.mem.CanFit(metaDelta) {
			if !s.tryEmergencyGCWithRoots(r1, r2, NilValue(), roots) {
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
// key allocation when allocation can trigger emergency GC so GC cannot sweep them.
func (s *State) rawSetStrVal(t *Table, key string, val Value) error {
	pinned := s.allocCanFail()
	var mark int
	if pinned {
		mark = s.PinTempMark()
		if err := s.PinTemp(TableValue(t), val); err != nil {
			s.UnpinTemp(mark)
			return err
		}
	}
	k, err := s.InternKey(key)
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
// the interned key across the second string allocation when allocation can trigger emergency GC.
func (s *State) rawSetStrStr(t *Table, key, val string) error {
	pinned := s.allocCanFail()
	var mark int
	if pinned {
		mark = s.PinTempMark()
		if err := s.PinTemp(TableValue(t)); err != nil {
			s.UnpinTemp(mark)
			return err
		}
	}
	k, err := s.InternKey(key)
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
