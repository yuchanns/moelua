package arena

import (
	"math"
	"unsafe"
)

// GoHandle is a generation-tagged 64-bit handle stored inside noscan Arena objects
// to reference Go heap values (userdata payloads, Go native callbacks, open file handles)
// without placing any Go pointers inside the noscan []byte Arena.
//
// Encoding:
//   - NullGoHandle (0): invalid/empty handle.
//   - Low 32 bits:  1-based slot index inside GoRefs.slots.
//   - High 32 bits: non-zero generation counter preventing ABA / stale-handle access after Free.
//
// Tail-shrinking & generation contract:
//   - Trimming trailing free slots advances a monotonic genFloor so re-appending
//     into a previously trimmed index never resets back to an earlier generation.
//   - When a slot frees generation math.MaxUint32, it is permanently retired (gen=0,
//     never pushed to freeHead and never trimmed by Shrink) so generations never wrap
//     back into a retired or live handle.
type GoHandle uint64

// NullGoHandle represents the absence of a Go host reference.
const NullGoHandle GoHandle = 0

// IsNull reports whether h is NullGoHandle.
func (h GoHandle) IsNull() bool { return h == NullGoHandle }

func makeGoHandle(idx, gen uint32) GoHandle {
	return GoHandle((uint64(gen) << 32) | uint64(idx))
}

func splitGoHandle(h GoHandle) (idx, gen uint32) {
	return uint32(h), uint32(h >> 32)
}

type goRefSlot struct {
	val      any
	gen      uint32
	nextFree uint32
	live     bool
}

const (
	initGoRefsCap  = 16
	goRefSlotBytes = int64(unsafe.Sizeof(goRefSlot{}))
)

func maxGoRefsLen() int {
	maxBySize := MaxAllocSize / int(goRefSlotBytes)
	if uint64(maxBySize) > uint64(math.MaxUint32)+1 {
		return int(uint64(math.MaxUint32) + 1)
	}
	return maxBySize
}

// GoRefs is the per-State boundary table keeping Go values strongly reachable from Go's GC
// for exactly as long as the Lua State's Arena GC considers their owning Lua objects live.
//
// When Lua's Arena GC sweeps a userdata or native closure (or when State.Close() calls
// ClearAll), Free clears slot.val = nil so Go's GC can reclaim the Go value immediately,
// and advances slot.gen so any stale GoHandle fails lookup deterministically.
type GoRefs struct {
	slots  []goRefSlot // 1-based (slots[0] unused sentinel)
	ledger *Ledger     // optional per-State accounting & limit ledger

	liveCount      uint32
	freeHead       uint32
	genFloor       uint32      // monotonic minimum generation (>= 1) for freshly appended slots
	shrink         shrinkHint  // cached blocking slot & budget target
	floorExhausted bool        // true after ClearAll observed an exhausted MaxUint32 slot
	shrinkState    shrinkState // shrinkInactive..shrinkArmed state machine for high-water slots
}

// NewGoRefs creates an empty generational Go handle table (backing slots allocate lazily).
func NewGoRefs() *GoRefs {
	return &GoRefs{
		genFloor: 1,
	}
}

// BindLedger attaches the owning State's accounting ledger to this GoRefs table.
func (g *GoRefs) BindLedger(l *Ledger) { g.ledger = l }

// UnbindLedger detaches any owning ledger without releasing GoRefs slots.
func (g *GoRefs) UnbindLedger() { g.ledger = nil }

// MetadataBytes returns the exact backing slot-table metadata bytes in O(1).
func (g *GoRefs) MetadataBytes() int64 {
	if g == nil {
		return 0
	}
	return int64(cap(g.slots)) * goRefSlotBytes
}

// CloneMetadataBytes returns the exact MetadataBytes() of the *GoRefs produced by Clone / CloneWith.
func (g *GoRefs) CloneMetadataBytes() int64 {
	if g == nil || g.floorExhausted || len(g.slots) <= 1 {
		return 0
	}
	return int64(len(g.slots)) * goRefSlotBytes
}

func (g *GoRefs) effectiveGenFloor() uint32 {
	if g.genFloor == 0 {
		return 1
	}
	return g.genFloor
}

// CanAllocFast reports in O(1) whether a single Alloc can reuse a free slot
// with zero metadata growth.
func (g *GoRefs) CanAllocFast() bool {
	return g != nil && g.freeHead != 0
}

// AllocCost returns the exact metadata byte delta that a single Alloc will add
// to the Ledger (0 when a free slot or spare slice capacity is available).
// Returns ok=false if no further handle can be allocated without index or generation overflow.
func (g *GoRefs) AllocCost() (metaDelta int64, ok bool) {
	if g == nil {
		return 0, false
	}
	if g.freeHead != 0 {
		return 0, true
	}
	if g.floorExhausted {
		return 0, false
	}
	maxLen := maxGoRefsLen()
	if len(g.slots) >= maxLen {
		return 0, false
	}
	if len(g.slots) == 0 {
		return int64(initGoRefsCap) * goRefSlotBytes, true
	}
	if len(g.slots) < cap(g.slots) {
		return 0, true
	}
	newCap := nextIndexCap(cap(g.slots), initGoRefsCap, maxLen)
	if newCap <= cap(g.slots) {
		return 0, false
	}
	return int64(newCap-cap(g.slots)) * goRefSlotBytes, true
}

// AllocBatchCost returns the exact metadata byte delta for allocating n handles
// sequentially without mutating GoRefs state (zero heap allocations).
func (g *GoRefs) AllocBatchCost(n int) (metaDelta int64, ok bool) {
	if n <= 0 {
		return 0, true
	}
	if g == nil {
		return 0, false
	}
	if n == 1 {
		return g.AllocCost()
	}
	rem := n
	for idx := g.freeHead; idx != 0 && rem > 0; idx = g.slots[idx].nextFree {
		rem--
	}
	if rem == 0 {
		return 0, true
	}
	if g.floorExhausted {
		return 0, false
	}
	maxLen := maxGoRefsLen()
	curLen := len(g.slots)
	curCap := cap(g.slots)
	if curLen == 0 {
		curLen = 1
		curCap = initGoRefsCap
	}
	if curLen > maxLen-rem {
		return 0, false
	}
	needLen := curLen + rem
	for curCap < needLen {
		next := nextIndexCap(curCap, initGoRefsCap, maxLen)
		if next <= curCap {
			return 0, false
		}
		curCap = next
	}
	return int64(curCap-cap(g.slots)) * goRefSlotBytes, true
}

func (g *GoRefs) allocFromFree(v any) GoHandle {
	idx := g.freeHead
	slot := &g.slots[idx]
	g.freeHead = slot.nextFree
	slot.nextFree = 0
	slot.val = v
	slot.live = true
	g.liveCount++
	if int(g.liveCount) == cap(g.slots)>>2 {
		g.shrinkState = shrinkInactive
	}
	return makeGoHandle(idx, slot.gen)
}

func (g *GoRefs) appendInCap(v any) GoHandle {
	gen := g.effectiveGenFloor()
	idx := uint32(len(g.slots))
	g.slots = append(g.slots, goRefSlot{
		val:  v,
		gen:  gen,
		live: true,
	})
	g.liveCount++
	if int(g.liveCount) == cap(g.slots)>>2 {
		g.shrinkState = shrinkInactive
	}
	return makeGoHandle(idx, gen)
}

func (g *GoRefs) growSlots() error {
	if g.floorExhausted {
		return ErrOutOfMemory
	}
	maxLen := maxGoRefsLen()
	if len(g.slots) == 0 {
		g.slots = make([]goRefSlot, 1, initGoRefsCap)
		if g.genFloor == 0 {
			g.genFloor = 1
		}
		g.shrink = shrinkHint{}
		g.shrinkState = shrinkInactive
		return nil
	}
	if len(g.slots) >= maxLen {
		return ErrOutOfMemory
	}
	newCap := nextIndexCap(cap(g.slots), initGoRefsCap, maxLen)
	if newCap <= cap(g.slots) {
		return ErrOutOfMemory
	}
	newSlots := make([]goRefSlot, len(g.slots), newCap)
	copy(newSlots, g.slots)
	g.slots = newSlots
	g.shrink = shrinkHint{}
	g.shrinkState = shrinkInactive
	return nil
}

// Alloc pins v in the handle table and returns a unique generation-tagged GoHandle.
// Even a nil interface value is permitted (for userdata with nil Go payload) and remains
// distinguishable from a freed/invalid handle until Free is called.
// When bound to a Ledger, backing slice growth is accounted in Metadata and enforced
// against the configured memory limit (triggering at most one emergency GC on pressure).
func (g *GoRefs) Alloc(v any) (GoHandle, error) {
	return g.AllocInTx(nil, v)
}

// AllocInTx pins v inside an active ReserveTx, drawing any backing-slice growth budget
// from the transaction's reservation and replacement credit.
func (g *GoRefs) AllocInTx(tx *ReserveTx, v any) (GoHandle, error) {
	if g == nil {
		return NullGoHandle, ErrOutOfMemory
	}
	if g.freeHead != 0 {
		return g.allocFromFree(v), nil
	}
	return g.allocSlow(tx, v)
}

//go:noinline
func (g *GoRefs) allocSlow(tx *ReserveTx, v any) (GoHandle, error) {
	if !g.floorExhausted && len(g.slots) > 0 && len(g.slots) < cap(g.slots) {
		return g.appendInCap(v), nil
	}
	l := g.ledger
	if l == nil {
		if err := g.growSlots(); err != nil {
			return NullGoHandle, err
		}
		return g.appendInCap(v), nil
	}
	if l.limit <= 0 {
		beforeMeta := g.MetadataBytes()
		if err := g.growSlots(); err != nil {
			return NullGoHandle, err
		}
		l.applyDelta(0, g.MetadataBytes()-beforeMeta, false)
		return g.appendInCap(v), nil
	}
	metaDelta, ok := g.AllocCost()
	if !ok {
		return NullGoHandle, ErrOutOfMemory
	}
	var reserved int64
	if tx != nil && tx.active {
		_, fromExtra, tok := l.consumeTxForAlloc(tx, metaDelta)
		if !tok {
			return NullGoHandle, ErrOutOfMemory
		}
		reserved = fromExtra
	} else {
		if !l.reserveNoGC(metaDelta) {
			if !l.TryEmergencyGC() {
				return NullGoHandle, ErrOutOfMemory
			}
			if g.freeHead != 0 {
				return g.allocFromFree(v), nil
			}
			if !g.floorExhausted && len(g.slots) > 0 && len(g.slots) < cap(g.slots) {
				return g.appendInCap(v), nil
			}
			metaDelta, ok = g.AllocCost()
			if !ok || !l.reserveNoGC(metaDelta) {
				return NullGoHandle, ErrOutOfMemory
			}
		}
		reserved = metaDelta
	}
	beforeMeta := g.MetadataBytes()
	if err := g.growSlots(); err != nil {
		l.cancelReserved(reserved)
		return NullGoHandle, err
	}
	l.commitReserved(reserved, 0, g.MetadataBytes()-beforeMeta)
	return g.appendInCap(v), nil
}

// Get retrieves the Go value pinned under h, or (nil, false) if h is null, stale, or freed.
func (g *GoRefs) Get(h GoHandle) (any, bool) {
	if g == nil || h == NullGoHandle {
		return nil, false
	}
	idx, gen := splitGoHandle(h)
	if idx == 0 || int(idx) >= len(g.slots) {
		return nil, false
	}
	slot := &g.slots[idx]
	if !slot.live || slot.gen != gen {
		return nil, false
	}
	return slot.val, true
}

// GetAs retrieves the Go value pinned under h if h is live and its stored value
// is non-nil and assignable to T.
func (g *GoRefs) GetAs[T any](h GoHandle) (T, bool) {
	var zero T
	raw, ok := g.Get(h)
	if !ok {
		return zero, false
	}
	v, ok := raw.(T)
	return v, ok
}

// Set replaces the Go value pinned under an active handle h.
// Returns false if h is null, stale, or freed.
func (g *GoRefs) Set(h GoHandle, v any) bool {
	if g == nil || h == NullGoHandle {
		return false
	}
	idx, gen := splitGoHandle(h)
	if idx == 0 || int(idx) >= len(g.slots) {
		return false
	}
	slot := &g.slots[idx]
	if !slot.live || slot.gen != gen {
		return false
	}
	slot.val = v
	return true
}

// Free releases h, clearing its Go reference immediately so Go's GC can reclaim the value,
// and advances the slot generation to invalidate any stale copy of h.
// When a slot frees generation math.MaxUint32, it is permanently retired (gen=0, unlinked
// from freeHead) so it can never wrap back into an earlier generation.
// Returns false if h is null, stale, or already freed (safe against double-free).
func (g *GoRefs) Free(h GoHandle) bool {
	if g == nil || h == NullGoHandle {
		return false
	}
	idx, gen := splitGoHandle(h)
	if idx == 0 || int(idx) >= len(g.slots) {
		return false
	}
	slot := &g.slots[idx]
	if !slot.live || slot.gen != gen {
		return false
	}
	slot.val = nil
	slot.live = false
	g.liveCount--
	if slot.gen == math.MaxUint32 {
		slot.gen = 0
		slot.nextFree = 0
		if g.shrinkState == shrinkInactive && cap(g.slots) > initGoRefsCap && int(g.liveCount)+1 <= cap(g.slots)>>2 {
			g.shrinkState = shrinkEligible
		}
		return true
	}
	slot.gen++
	slot.nextFree = g.freeHead
	g.freeHead = idx
	g.shrinkState = g.shrink.onFree(g.shrinkState, idx, int(g.liveCount), cap(g.slots), initGoRefsCap)
	if g.shrinkState == shrinkWaitBudget && g.liveCount == 0 && g.shrink.block == 0 {
		g.shrink.needCap = 0
		g.shrinkState = shrinkArmed
	}
	return true
}

// NeedsShrink reports in O(1) whether Shrink may currently advance idle state or
// reclaim slot capacity.
func (g *GoRefs) NeedsShrink() bool {
	if g == nil || g.shrinkState <= shrinkWaitIndex {
		return false
	}
	if g.shrinkState == shrinkWaitBudget && g.ledger != nil && g.ledger.limit > 0 {
		return int64(g.shrink.needCap)*goRefSlotBytes <= g.ledger.limit-(g.ledger.Used()+g.ledger.reserved)
	}
	return true
}

// Shrink reclaims high-water capacity from trailing free slots after a second
// consecutive low-usage cycle without invalidating any live GoHandle or resetting
// previously used indices to an earlier generation.
// Retired slots (gen == 0 after math.MaxUint32 exhaustion) are preserved as a tail barrier
// so their indices are never re-minted.
//
// When a Ledger memory limit is active and cannot accommodate the transient smaller
// backing slice, Shrink skips shrinking and leaves the existing table intact and usable.
// Call only in allowed non-emergency GC / idle phases.
func (g *GoRefs) Shrink() bool {
	if !g.NeedsShrink() {
		return false
	}
	return g.ShrinkSlow()
}

// ShrinkSlow executes the slot-table shrink slow path after NeedsShrink reported true.
//
//go:noinline
func (g *GoRefs) ShrinkSlow() bool {
	curCap := cap(g.slots)
	if curCap <= initGoRefsCap || len(g.slots) <= 1 || int(g.liveCount)+1 > curCap/4 {
		g.shrinkState = shrinkInactive
		g.shrink = shrinkHint{}
		return false
	}
	if g.shrinkState == shrinkEligible {
		g.shrinkState = shrinkArmed
		g.shrink = shrinkHint{}
		return false
	}
	minCap := 0
	if g.liveCount > 0 {
		minCap = initGoRefsCap
	}
	sp := shrinkSpec{
		initCap:    initGoRefsCap,
		curCap:     curCap,
		minCap:     minCap,
		entryBytes: goRefSlotBytes,
		ledger:     g.ledger,
	}
	idx := int(g.shrink.block)
	occupied := idx > 0 && idx < len(g.slots) && (g.slots[idx].live || g.slots[idx].gen == 0)
	if state, blocked := g.shrink.checkBlocked(sp, occupied); blocked {
		g.shrinkState = state
		return false
	}
	high := 0
	floor := g.effectiveGenFloor()
	for i := len(g.slots) - 1; i >= 1; i-- {
		slot := &g.slots[i]
		if slot.live || slot.gen == 0 {
			high = i
			break
		}
		if slot.gen > floor {
			floor = slot.gen
		}
	}
	if high == 0 {
		oldMeta := g.MetadataBytes()
		g.slots = nil
		g.freeHead = 0
		g.genFloor = floor
		g.shrink = shrinkHint{}
		g.shrinkState = shrinkInactive
		if g.ledger != nil && oldMeta > 0 {
			g.ledger.applyDelta(0, -oldMeta, false)
		}
		return true
	}
	targetCap, ok := sp.targetCap(high)
	if !ok {
		g.shrinkState = g.shrink.recordBlock(high, targetCap)
		return false
	}
	newLen := high + 1
	newSlots := make([]goRefSlot, newLen, targetCap)
	copy(newSlots, g.slots[:newLen])
	var freeHead uint32
	for i := newLen - 1; i >= 1; i-- {
		slot := &newSlots[i]
		if !slot.live && slot.gen != 0 {
			slot.nextFree = freeHead
			freeHead = uint32(i)
		} else {
			slot.nextFree = 0
		}
	}
	oldMeta := g.MetadataBytes()
	g.slots = newSlots
	g.freeHead = freeHead
	g.genFloor = floor
	g.shrink = shrinkHint{}
	g.shrinkState = shrinkInactive
	if g.ledger != nil {
		g.ledger.applyDelta(0, g.MetadataBytes()-oldMeta, false)
	}
	return true
}

// LiveCount returns the number of currently pinned Go handles.
func (g *GoRefs) LiveCount() int {
	if g == nil {
		return 0
	}
	return int(g.liveCount)
}

// Clone returns an independent copy of g preserving all active GoHandle indices and
// generations (used by Template.Clone so cloned States share immutable Go callbacks
// without sharing mutable handle-table state).
func (g *GoRefs) Clone() *GoRefs {
	return g.CloneWith(nil)
}

// CloneWith returns an independent copy of g preserving all active GoHandle indices,
// generations, and monotonic generation floor. When cloneVal is non-nil, it is invoked
// on each live slot's Go value to independently clone mutable built-in payloads.
func (g *GoRefs) CloneWith(cloneVal func(any) any) *GoRefs {
	if g == nil {
		return NewGoRefs()
	}
	floor := g.effectiveGenFloor()
	if g.floorExhausted {
		return &GoRefs{
			genFloor:       floor,
			floorExhausted: true,
		}
	}
	if len(g.slots) <= 1 {
		return &GoRefs{
			genFloor: floor,
		}
	}
	slots := make([]goRefSlot, len(g.slots))
	copy(slots, g.slots)
	if cloneVal != nil {
		for i := 1; i < len(slots); i++ {
			if slots[i].live {
				slots[i].val = cloneVal(slots[i].val)
			}
		}
	}
	state := shrinkInactive
	if cap(slots) > initGoRefsCap && int(g.liveCount)+1 <= cap(slots)>>2 {
		state = shrinkEligible
	}
	return &GoRefs{
		slots:       slots,
		liveCount:   g.liveCount,
		freeHead:    g.freeHead,
		genFloor:    floor,
		shrinkState: state,
	}
}

// ClearAll releases every pinned Go value and drops the backing slot slice immediately
// (used on State.Close), preserving the monotonic generation floor so old handles stay
// invalid even if this GoRefs instance is queried or reused later.
func (g *GoRefs) ClearAll() {
	if g == nil || (len(g.slots) == 0 && cap(g.slots) == 0) {
		return
	}
	oldMeta := g.MetadataBytes()
	floor := g.effectiveGenFloor()
	exhausted := g.floorExhausted
	for i := 1; i < len(g.slots); i++ {
		slot := &g.slots[i]
		if slot.live {
			if slot.gen == math.MaxUint32 {
				exhausted = true
			} else if next := slot.gen + 1; next > floor {
				floor = next
			}
		} else if slot.gen == 0 {
			exhausted = true
		} else if slot.gen > floor {
			floor = slot.gen
		}
		slot.val = nil
	}
	g.slots = nil
	g.freeHead = 0
	g.liveCount = 0
	g.genFloor = floor
	g.floorExhausted = exhausted
	g.shrink = shrinkHint{}
	g.shrinkState = shrinkInactive
	if g.ledger != nil && oldMeta > 0 {
		g.ledger.applyDelta(0, -oldMeta, false)
	}
}
