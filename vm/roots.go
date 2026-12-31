package vm

import (
	"math"
	"math/bits"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

// PinRef is a generation-tagged 64-bit persistent root handle returned by State.Ref.
// Low 32 bits store a 1-based slot index into State.pins; high 32 bits store a non-zero
// generation counter so double-Unref or stale handles never alias a reused slot.
type PinRef uint64

// NullPinRef represents an empty or invalid persistent root reference.
const NullPinRef PinRef = 0

func makePinRef(idx, gen uint32) PinRef {
	return PinRef((uint64(gen) << 32) | uint64(idx))
}

func splitPinRef(r PinRef) (idx, gen uint32) {
	return uint32(r), uint32(r >> 32)
}

// pinSlot is a 24-byte zero-pointer (noscan) persistent-root slot stored in State.arena.
//   - Live:    nextFree == pinSlotLive, gen >= 1, val holds the anchored Lua Value.
//   - Free:    nextFree != pinSlotLive, gen >= 1, val == NilValue(), chained via freeHead.
//   - Retired: gen == 0 (after freeing generation math.MaxUint32), never reused or trimmed.
type pinSlot struct {
	val      Value
	gen      uint32
	nextFree uint32
}

const (
	pinSlotBytes = int(unsafe.Sizeof(pinSlot{}))
	pinSlotLive  = math.MaxUint32
	initPinCap   = 4 // 4 * 24 = 96 B exact Arena slab class
	maxPinCap    = min(arena.MaxAllocSize/pinSlotBytes, int(math.MaxUint32-1))

	_ = uint(24 - unsafe.Sizeof(pinSlot{}))
	_ = uint(unsafe.Sizeof(pinSlot{}) - 24)
)

// pinTable stores host-pinned Lua Values (State.Ref / moelua.State.Pin) inside State.arena
// with zero Go heap pointers, O(1) alloc/free, generational ABA safety, and high-water shrinking.
type pinTable struct {
	ref       arena.ObjRef
	used      uint32
	cap       uint32
	live      uint32
	freeHead  uint32
	freeCount uint32
	genFloor  uint32
}

func (p *pinTable) effectiveGenFloor() uint32 {
	if p.genFloor == 0 {
		return 1
	}
	return p.genFloor
}

func (p *pinTable) usedSlice(a *arena.Arena) []pinSlot {
	if p.ref == arena.NullRef || p.used == 0 {
		return nil
	}
	return arena.SliceFast[pinSlot](a, p.ref, 0, int(p.used))
}

func (p *pinTable) markRoots(s *State, c *arena.Collector) {
	if p.live == 0 || p.ref == arena.NullRef {
		return
	}
	slots := p.usedSlice(s.arena)
	for i := range slots {
		if slots[i].nextFree == pinSlotLive {
			s.markValue(c, slots[i].val)
		}
	}
}

func (p *pinTable) clear(a *arena.Arena) {
	if p.ref != arena.NullRef && a != nil {
		a.Free(p.ref)
	}
	*p = pinTable{}
}

// shrink reclaims high-water pinTable capacity during non-emergency GC (gcCheckSizes)
// while preserving live PinRef indices and monotonic generations.
func (p *pinTable) shrink(s *State) {
	if p.ref == arena.NullRef {
		return
	}
	if p.live > 0 && (p.cap <= initPinCap || p.live > p.cap>>2) {
		return
	}
	a := s.arena
	slots := p.usedSlice(a)
	floor := p.effectiveGenFloor()
	high := -1
	for i := len(slots) - 1; i >= 0; i-- {
		sl := &slots[i]
		if sl.nextFree == pinSlotLive || sl.gen == 0 {
			high = i
			break
		}
		if sl.gen > floor {
			floor = sl.gen
		}
	}
	if high < 0 {
		a.Free(p.ref)
		p.ref = arena.NullRef
		p.used = 0
		p.cap = 0
		p.freeHead = 0
		p.freeCount = 0
		p.genFloor = floor
		return
	}
	newUsed := high + 1
	if uint32(newUsed) > p.cap>>2 {
		return
	}
	targetCap := max(initPinCap, 1<<bits.Len(uint(2*newUsed-1)))
	if targetCap >= int(p.cap) {
		return
	}
	_, targetSlot := arena.SizeClassFor(targetCap * pinSlotBytes)
	if targetSlot >= a.SlotSize(p.ref) {
		return
	}
	newRef, ok := s.tryReallocArenaNoGC(p.ref, newUsed*pinSlotBytes, targetCap*pinSlotBytes, false)
	if !ok {
		return
	}
	actualCap := uint32(min(a.SlotSize(newRef)/pinSlotBytes, maxPinCap))
	newSlots := arena.SliceFast[pinSlot](a, newRef, 0, newUsed)
	var freeHead, freeCount uint32
	for i := newUsed - 1; i >= 0; i-- {
		sl := &newSlots[i]
		if sl.nextFree != pinSlotLive && sl.gen != 0 {
			sl.nextFree = freeHead
			freeHead = uint32(i + 1)
			freeCount++
		}
	}
	p.ref = newRef
	p.used = uint32(newUsed)
	p.cap = actualCap
	p.freeHead = freeHead
	p.freeCount = freeCount
	p.genFloor = floor
}

func (p *pinTable) allocSlot(slots []pinSlot, v Value) PinRef {
	if p.freeHead != 0 {
		idx := p.freeHead
		sl := &slots[idx-1]
		p.freeHead = sl.nextFree
		p.freeCount--
		sl.val = v
		sl.nextFree = pinSlotLive
		p.live++
		return makePinRef(idx, sl.gen)
	}
	gen := p.effectiveGenFloor()
	k := p.used
	p.used = k + 1
	sl := &slots[k]
	sl.val = v
	sl.gen = gen
	sl.nextFree = pinSlotLive
	p.live++
	return makePinRef(k+1, gen)
}

// Ref pins a Lua Value so Lua's Arena GC keeps it reachable from the Go host (analogous
// to luaL_ref). Returns ErrStateClosed if s is closed, or a memory error if growing the
// State's pin table exceeds its configured memory limit.
func (s *State) Ref(v Value) (PinRef, error) {
	if s.IsClosed() {
		return NullPinRef, ErrStateClosed
	}
	p := &s.pins
	if p.freeHead != 0 || p.used < p.cap {
		return p.allocSlot(arena.SliceFast[pinSlot](s.arena, p.ref, 0, int(p.cap)), v), nil
	}
	return s.refSlow(v)
}

//go:noinline
func (s *State) refSlow(v Value) (PinRef, error) {
	p := &s.pins
	if int(p.used) >= maxPinCap {
		return NullPinRef, s.memError()
	}
	newCap := initPinCap
	if p.cap > 0 {
		if int(p.cap) > maxPinCap/2 {
			newCap = maxPinCap
		} else {
			newCap = int(p.cap) * 2
		}
	}
	newRef, err := s.reallocArenaWithRoots(p.ref, int(p.used)*pinSlotBytes, newCap*pinSlotBytes, false, v, NilValue(), NilValue())
	if err != nil {
		return NullPinRef, err
	}
	p.ref = newRef
	p.cap = uint32(min(s.arena.SlotSize(newRef)/pinSlotBytes, maxPinCap))
	return p.allocSlot(arena.SliceFast[pinSlot](s.arena, p.ref, 0, int(p.cap)), v), nil
}

// RefAll pins every Value in vals atomically so any pin-table growth under SetMemoryLimit
// keeps the entire batch rooted across emergency GC. On failure no slots are modified.
func (s *State) RefAll(vals ...Value) ([]PinRef, error) {
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	if len(vals) == 0 {
		return nil, nil
	}
	p := &s.pins
	avail := int(p.freeCount) + int(p.cap-p.used)
	if len(vals) > avail {
		extra := len(vals) - int(p.freeCount)
		if extra > maxPinCap-int(p.used) {
			return nil, s.memError()
		}
		needCap := int(p.used) + extra
		newCap := max(int(p.cap), initPinCap)
		for newCap < needCap {
			if newCap > maxPinCap/2 {
				newCap = maxPinCap
				break
			}
			newCap *= 2
		}
		newRef, err := s.reallocArenaWithRootSlice(p.ref, int(p.used)*pinSlotBytes, newCap*pinSlotBytes, false, NilValue(), NilValue(), NilValue(), vals)
		if err != nil {
			return nil, err
		}
		p.ref = newRef
		p.cap = uint32(min(s.arena.SlotSize(newRef)/pinSlotBytes, maxPinCap))
	}
	out := make([]PinRef, len(vals))
	slots := arena.SliceFast[pinSlot](s.arena, p.ref, 0, int(p.cap))
	for i, v := range vals {
		out[i] = p.allocSlot(slots, v)
	}
	return out, nil
}

// Unref releases a host-pinned reference created by Ref or RefAll. Stale, null, or
// repeated calls are safe no-ops.
func (s *State) Unref(ref PinRef) {
	if s.IsClosed() || ref == NullPinRef || s.pins.ref == arena.NullRef {
		return
	}
	idx, gen := splitPinRef(ref)
	p := &s.pins
	if idx == 0 || idx > p.used {
		return
	}
	sl := &arena.SliceFast[pinSlot](s.arena, p.ref, 0, int(p.used))[idx-1]
	if sl.nextFree != pinSlotLive || sl.gen != gen {
		return
	}
	sl.val = NilValue()
	p.live--
	if sl.gen == math.MaxUint32 {
		sl.gen = 0
		sl.nextFree = 0
		return
	}
	sl.gen++
	sl.nextFree = p.freeHead
	p.freeHead = idx
	p.freeCount++
}

// --- Budgeted noscan temporary GC root stack ---

const (
	tempRootElemBytes = int(unsafe.Sizeof(arena.ObjRef(0)))
	initTempRootsCap  = 16 // 16 * 4 = 64 B exact Arena slab class
	maxTempRootsCap   = min(arena.MaxAllocSize/tempRootElemBytes, math.MaxInt32)
)

// tempRootStack keeps transient GC roots in an inline 8-slot noscan array on State
// and spills to a budget-controlled raw Arena []arena.ObjRef when depth exceeds 8.
type tempRootStack struct {
	inline [8]arena.ObjRef
	ref    arena.ObjRef
	len    int32
	cap    int32
}

func (t *tempRootStack) markRoots(a *arena.Arena, c *arena.Collector) {
	if t.len <= 0 {
		return
	}
	var roots []arena.ObjRef
	if t.ref != arena.NullRef {
		roots = arena.SliceFast[arena.ObjRef](a, t.ref, 0, int(t.len))
	} else {
		roots = t.inline[:t.len]
	}
	for _, ref := range roots {
		if ref != arena.NullRef {
			c.MarkObject(ref)
		}
	}
}

func (t *tempRootStack) clear(a *arena.Arena) {
	if t.ref != arena.NullRef && a != nil {
		a.Free(t.ref)
	}
	*t = tempRootStack{}
}

func (s *State) tempRootsReserveCap() int {
	if s.tempRootsReservePow == 0 {
		return 0
	}
	if s.tempRootsReservePow >= 31 {
		return maxTempRootsCap
	}
	return min(1<<s.tempRootsReservePow, maxTempRootsCap)
}

func (t *tempRootStack) shrink(s *State) {
	if t.ref == arena.NullRef {
		return
	}
	n := max(int(t.len), s.tempRootsReserveCap())
	if n > int(t.cap)>>2 {
		return
	}
	targetCap := max(initTempRootsCap, 1<<bits.Len(uint(2*n-1)))
	if targetCap >= int(t.cap) {
		return
	}
	_, targetSlot := arena.SizeClassFor(targetCap * tempRootElemBytes)
	if targetSlot >= s.arena.SlotSize(t.ref) {
		return
	}
	newRef, ok := s.tryReallocArenaNoGC(t.ref, int(t.len)*tempRootElemBytes, targetCap*tempRootElemBytes, false)
	if !ok {
		return
	}
	t.ref = newRef
	t.cap = int32(min(s.arena.SlotSize(newRef)/tempRootElemBytes, maxTempRootsCap))
}

func (s *State) pinnedRootCount() int {
	return int(s.pins.live) + int(s.tempRoots.len)
}

// PinTempMark returns the current depth of the transient GC root stack.
// Pair with UnpinTemp(mark) to release any roots pushed via PinTemp.
func (s *State) PinTempMark() int {
	return int(s.tempRoots.len)
}

func appendTempRoots(dst []arena.ObjRef, n int, vals []Value) int {
	for _, v := range vals {
		if ref := gcRefOf(v); ref != arena.NullRef {
			dst[n] = ref
			n++
		}
	}
	return n
}

// PinTemp pushes one or more GC-managed Values onto the linear transient root stack
// atomically so an emergency GC triggered while growing the root stack still traces
// and recounts every operand in vals. Immediate non-GC values (nil, bool, int, float,
// light userdata, frozen strings, static natives) are skipped.
func (s *State) PinTemp(vals ...Value) error {
	t := &s.tempRoots
	if t.ref == arena.NullRef {
		n := int(t.len)
		if n+len(vals) <= len(t.inline) {
			t.len = int32(appendTempRoots(t.inline[:], n, vals))
			return nil
		}
	}
	return s.pinTempSlow(vals)
}

// tryPinCallOperands pushes up to two caller operands (k1, k2) into inline
// s.tempRoots slots without touching transient dispatch targets (fnTM, fnObj).
// Kept within the Go inliner budget so call1Meta2, finishGetStep, and
// finishSetStep pin common depths inline before falling back to pinCallOperandsSlow.
func (s *State) tryPinCallOperands(k1, k2 Value) (int, bool) {
	t := &s.tempRoots
	n := t.len
	if t.ref != arena.NullRef || int(n) > len(t.inline)-2 {
		return 0, false
	}
	mark := int(n)
	if k1.tag-tagFirstGC <= tagLastGC-tagFirstGC {
		t.inline[n] = arena.ObjRef(k1.bits)
		n++
	}
	if k2.tag-tagFirstGC <= tagLastGC-tagFirstGC {
		t.inline[n] = arena.ObjRef(k2.bits)
		n++
	}
	t.len = n
	return mark, true
}

//go:noinline
func (s *State) pinCallOperandsSlow(fnTM, fnObj, k1, k2, k3 Value) (int, error) {
	if mark, ok := s.tryPinTempNoAlloc(gcRefOf(k1), gcRefOf(k2), gcRefOf(k3)); ok {
		return mark, nil
	}
	mark := int(s.tempRoots.len)
	if err := s.PinTemp(k1, k2, k3, fnTM, fnObj); err != nil {
		s.UnpinTemp(mark)
		return 0, err
	}
	drop := 0
	if gcRefOf(fnTM) != arena.NullRef {
		drop++
	}
	if gcRefOf(fnObj) != arena.NullRef {
		drop++
	}
	if drop > 0 {
		s.UnpinTemp(int(s.tempRoots.len) - drop)
	}
	return mark, nil
}

//go:noinline
func (s *State) pinTempSlow(vals []Value) error {
	t := &s.tempRoots
	n := int(t.len)
	if t.ref != arena.NullRef && n+len(vals) <= int(t.cap) {
		if s.IsClosed() {
			return ErrStateClosed
		}
		slots := arena.SliceFast[arena.ObjRef](s.arena, t.ref, 0, int(t.cap))
		t.len = int32(appendTempRoots(slots, n, vals))
		return nil
	}
	need := 0
	for _, v := range vals {
		if gcRefOf(v) != arena.NullRef {
			need++
		}
	}
	if need == 0 {
		return nil
	}
	if t.ref == arena.NullRef && n+need <= len(t.inline) {
		t.len = int32(appendTempRoots(t.inline[:], n, vals))
		return nil
	}
	if s.IsClosed() {
		return ErrStateClosed
	}
	if t.ref != arena.NullRef && n+need <= int(t.cap) {
		slots := arena.SliceFast[arena.ObjRef](s.arena, t.ref, 0, int(t.cap))
		t.len = int32(appendTempRoots(slots, n, vals))
		return nil
	}
	if need > maxTempRootsCap-n {
		return s.memError()
	}
	target := n + need
	newCap := initTempRootsCap
	if t.ref != arena.NullRef {
		newCap = int(t.cap)
	}
	for newCap < target {
		if newCap > maxTempRootsCap/2 {
			newCap = maxTempRootsCap
			break
		}
		newCap *= 2
	}
	var (
		newRef  arena.ObjRef
		err     error
		oldSlot int64
	)
	if t.ref == arena.NullRef {
		newRef, err = s.allocArenaWithRootSlice(newCap*tempRootElemBytes, false, NilValue(), NilValue(), NilValue(), vals)
	} else {
		oldSlot = int64(s.arena.SlotSize(t.ref))
		newRef, err = s.reallocArenaWithRootSlice(t.ref, n*tempRootElemBytes, newCap*tempRootElemBytes, false, NilValue(), NilValue(), NilValue(), vals)
	}
	if err != nil {
		return err
	}
	// Keep Go-internal tempRoots backing pacing-neutral so spilling/growing cannot shift
	// Lua's GC debt relative to PUC-Rio (memory limits still track the live Arena bytes).
	if s.collector != nil {
		if delta := int64(s.arena.SlotSize(newRef)) - oldSlot; delta != 0 {
			s.collector.AdjustDebt(-delta)
		}
	}
	actualCap := int32(min(s.arena.SlotSize(newRef)/tempRootElemBytes, maxTempRootsCap))
	slots := arena.SliceFast[arena.ObjRef](s.arena, newRef, 0, int(actualCap))
	if t.ref == arena.NullRef && n > 0 {
		copy(slots[:n], t.inline[:n])
	}
	t.ref = newRef
	t.cap = actualCap
	t.len = int32(appendTempRoots(slots, n, vals))
	return nil
}

// ReserveTempRoots pre-allocates capacity for at least extra additional transient GC roots
// above the current depth so subsequent PinTemp calls avoid repeated inline/Arena spill churn
// and pre-flight memory checks. Reserved capacity stays warm across nested UnpinTemp calls;
// pass extra <= 0 to release any active reservation and shrink back when depth permits.
func (s *State) ReserveTempRoots(extra int) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	t := &s.tempRoots
	if extra <= 0 {
		s.tempRootsReservePow = 0
		if t.ref != arena.NullRef {
			if int(t.len) <= len(t.inline) {
				s.unpinTempShrinkToInline(int(t.len))
			} else {
				t.shrink(s)
			}
		}
		return nil
	}
	n := int(t.len)
	if extra > maxTempRootsCap-n {
		return s.memError()
	}
	target := n + extra
	if t.ref == arena.NullRef && target <= len(t.inline) {
		return nil
	}
	pow := uint8(bits.Len(uint(target - 1)))
	if t.ref != arena.NullRef && target <= int(t.cap) {
		if pow > s.tempRootsReservePow {
			s.tempRootsReservePow = pow
		}
		return nil
	}
	newCap := initTempRootsCap
	if t.ref != arena.NullRef {
		newCap = int(t.cap)
	}
	for newCap < target {
		if newCap > maxTempRootsCap/2 {
			newCap = maxTempRootsCap
			break
		}
		newCap *= 2
	}
	var (
		newRef  arena.ObjRef
		err     error
		oldSlot int64
	)
	if t.ref == arena.NullRef {
		newRef, err = s.allocArenaWithRootSlice(newCap*tempRootElemBytes, false, NilValue(), NilValue(), NilValue(), nil)
	} else {
		oldSlot = int64(s.arena.SlotSize(t.ref))
		newRef, err = s.reallocArenaWithRootSlice(t.ref, n*tempRootElemBytes, newCap*tempRootElemBytes, false, NilValue(), NilValue(), NilValue(), nil)
	}
	if err != nil {
		return err
	}
	if s.collector != nil {
		if delta := int64(s.arena.SlotSize(newRef)) - oldSlot; delta != 0 {
			s.collector.AdjustDebt(-delta)
		}
	}
	actualCap := int32(min(s.arena.SlotSize(newRef)/tempRootElemBytes, maxTempRootsCap))
	if t.ref == arena.NullRef && n > 0 {
		slots := arena.SliceFast[arena.ObjRef](s.arena, newRef, 0, int(actualCap))
		copy(slots[:n], t.inline[:n])
	}
	t.ref = newRef
	t.cap = actualCap
	if pow > s.tempRootsReservePow {
		s.tempRootsReservePow = pow
	}
	return nil
}

// UnpinTemp restores the transient GC root stack to mark, immediately releasing any
// spilled Arena backing once active depth drops back within the inline fast path
// (unless kept warm by ReserveTempRoots).
func (s *State) UnpinTemp(mark int) {
	if mark < 0 || mark > int(s.tempRoots.len) {
		return
	}
	if s.tempRoots.ref != arena.NullRef && mark <= len(s.tempRoots.inline) && s.tempRootsReservePow == 0 {
		s.unpinTempShrinkToInline(mark)
		return
	}
	s.tempRoots.len = int32(mark)
}

func (s *State) setTempRoot(idx int, v Value) {
	ref := gcRefOf(v)
	t := &s.tempRoots
	if t.ref != arena.NullRef {
		arena.SliceFast[arena.ObjRef](s.arena, t.ref, 0, int(t.cap))[idx] = ref
	} else {
		t.inline[idx] = ref
	}
}

func (s *State) clearTempRoot(idx int) {
	s.setTempRoot(idx, NilValue())
}

//go:noinline
func (s *State) unpinTempShrinkToInline(mark int) {
	t := &s.tempRoots
	if mark > 0 {
		copy(t.inline[:mark], arena.SliceFast[arena.ObjRef](s.arena, t.ref, 0, mark))
	}
	freed := int64(s.arena.SlotSize(t.ref))
	s.arena.Free(t.ref)
	if s.collector != nil && freed != 0 {
		s.collector.AdjustDebt(freed)
	}
	t.ref = arena.NullRef
	t.cap = 0
	t.len = int32(mark)
}

func gcRefOf(v Value) arena.ObjRef {
	if v.IsGCObject() {
		return v.Ref()
	}
	return arena.NullRef
}

func (s *State) tempRootsDstNoAlloc(need int) ([]arena.ObjRef, int, bool) {
	t := &s.tempRoots
	mark := int(t.len)
	if t.ref == arena.NullRef {
		if mark+need > len(t.inline) {
			return nil, 0, false
		}
		return t.inline[:], mark, true
	}
	if mark+need > int(t.cap) {
		return nil, 0, false
	}
	return arena.SliceFast[arena.ObjRef](s.arena, t.ref, 0, int(t.cap)), mark, true
}

// tryPinTempNoAlloc pushes 1..3 non-null GC object refs into existing tempRoots capacity
// (inline slots or already-spilled Arena backing) with zero allocations.
func (s *State) tryPinTempNoAlloc(r1, r2, r3 arena.ObjRef) (int, bool) {
	need := 0
	if r1 != arena.NullRef {
		need++
	}
	if r2 != arena.NullRef {
		need++
	}
	if r3 != arena.NullRef {
		need++
	}
	dst, mark, ok := s.tempRootsDstNoAlloc(need)
	if !ok {
		return 0, false
	}
	n := mark
	if r1 != arena.NullRef {
		dst[n] = r1
		n++
	}
	if r2 != arena.NullRef {
		dst[n] = r2
		n++
	}
	if r3 != arena.NullRef {
		dst[n] = r3
		n++
	}
	s.tempRoots.len = int32(n)
	return mark, true
}

// tryPinTempNoAllocSlice pushes every GC object ref in vals into existing tempRoots capacity
// with zero allocations, using a single write pass whenever len(vals) fits directly.
func (s *State) tryPinTempNoAllocSlice(vals []Value) (int, bool) {
	if dst, mark, ok := s.tempRootsDstNoAlloc(len(vals)); ok {
		s.tempRoots.len = int32(appendTempRoots(dst, mark, vals))
		return mark, true
	}
	need := 0
	for _, v := range vals {
		if gcRefOf(v) != arena.NullRef {
			need++
		}
	}
	if need == 0 {
		return int(s.tempRoots.len), true
	}
	dst, mark, ok := s.tempRootsDstNoAlloc(need)
	if !ok {
		return 0, false
	}
	s.tempRoots.len = int32(appendTempRoots(dst, mark, vals))
	return mark, true
}
