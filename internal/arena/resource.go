package arena

import (
	"errors"
	"reflect"
	"unsafe"
)

// ErrMemoryResourceBusy is returned when replacing a State's MemoryResource is attempted
// from inside a MemoryResource callback, during active GC mark/sweep or emergency GC, or
// during State.Close teardown.
var ErrMemoryResourceBusy = errors.New("moelua: cannot replace memory resource during resource callback, active GC, or close")

// MemoryResource supplies, resizes, and reclaims 8-byte-aligned backing byte blocks for a
// State's noscan Arena (slab pages, large spans, and per-State template clones) and
// external Lua byte buffers. A nil MemoryResource uses Go's default heap allocator.
//
// Ownership and replacement contract:
//   - Every backing block remains owned by the MemoryResource that allocated it until
//     freed or replaced.
//   - Replacing a State's MemoryResource flushes empty cached spare pages, detaches
//     existing slab pages from subsequent allocations, and routes all future allocations
//     to the new MemoryResource. Existing live blocks stay valid and are released back to
//     their original owning MemoryResource on free, cross-resource realloc, or State.Close.
//   - Reallocating a block while its owning MemoryResource is still active calls Realloc
//     on that resource. Reallocating a block allocated by a different MemoryResource (or
//     Go's default heap) allocates the replacement via the current resource's Alloc, copies
//     preserved bytes, and releases the old block via its original owner's Free; on failure
//     the old block stays untouched under its original owner.
//   - Alloc and Realloc must return an 8-byte-aligned byte slice of length >= requested
//     size on success, or return a non-nil error (or nil slice) to reject the request and
//     trigger Lua's emergency-GC retry and recoverable ErrorMemory handling. On Realloc
//     failure, buf must remain valid and owned by this MemoryResource.
//   - Free receives the exact slice returned by a prior Alloc or Realloc on the same
//     MemoryResource and must never fail.
//   - Implementations must not reentrantly allocate on or replace the MemoryResource of
//     the owning State from inside Alloc, Realloc, or Free.
type MemoryResource interface {
	Alloc(size int) ([]byte, error)
	Realloc(buf []byte, newSize int) ([]byte, error)
	Free(buf []byte)
}

type ownedBuf struct {
	buf     []byte
	ownerID uint32
}

type resSlot struct {
	res      MemoryResource
	liveCnt  uint32
	nextFree uint32
}

const (
	initResSlotsCap = 4
	ownedBufBytes   = int64(unsafe.Sizeof(ownedBuf{}))
	resSlotBytes    = int64(unsafe.Sizeof(resSlot{}))
)

type arenaResState struct {
	slots           []resSlot    // 1-based (slots[0] unused sentinel for Go default heap)
	pageOwned       []ownedBuf   // mirrors len/cap of Arena.pages
	largeOwned      []ownedBuf   // mirrors len/cap of Arena.largeSpans
	sharedSlabOwned ownedBuf     // active cloned flatSlab while sharedSlabPages > 0
	extHead         *ExternalBuf // intrusive list of live custom-resource ExternalBufs
	curID           uint32       // 0 = Go default heap; >= 1 = active custom MemoryResource
	freeHead        uint32       // head of retired/reusable resSlot free list
	totalOwned      uint32       // total live blocks across all custom resource slots
}

func (r *arenaResState) linkExternal(ext *ExternalBuf) {
	ext.prevExt = nil
	ext.nextExt = r.extHead
	if r.extHead != nil {
		r.extHead.prevExt = ext
	}
	r.extHead = ext
}

func (r *arenaResState) unlinkExternal(ext *ExternalBuf) {
	if ext.prevExt != nil {
		ext.prevExt.nextExt = ext.nextExt
	} else if r.extHead == ext {
		r.extHead = ext.nextExt
	}
	if ext.nextExt != nil {
		ext.nextExt.prevExt = ext.prevExt
	}
	ext.prevExt = nil
	ext.nextExt = nil
}

func (r *arenaResState) metaBytes() int64 {
	if r == nil {
		return 0
	}
	return int64(cap(r.pageOwned)+cap(r.largeOwned))*ownedBufBytes + int64(cap(r.slots))*resSlotBytes
}

func (r *arenaResState) slotsGrowthDelta(res MemoryResource) int64 {
	for i := 1; i < len(r.slots); i++ {
		if r.slots[i].res != nil && sameMemoryResource(r.slots[i].res, res) {
			return 0
		}
	}
	if r.freeHead != 0 || len(r.slots) < cap(r.slots) {
		return 0
	}
	newCap := max(cap(r.slots)*2, initResSlotsCap)
	return int64(newCap-cap(r.slots)) * resSlotBytes
}

func (r *arenaResState) acquireSlot(res MemoryResource) uint32 {
	for i := 1; i < len(r.slots); i++ {
		if r.slots[i].res != nil && sameMemoryResource(r.slots[i].res, res) {
			return uint32(i)
		}
	}
	if id := r.freeHead; id != 0 {
		slot := &r.slots[id]
		r.freeHead = slot.nextFree
		slot.nextFree = 0
		slot.res = res
		slot.liveCnt = 0
		return id
	}
	if len(r.slots) == cap(r.slots) {
		newCap := max(cap(r.slots)*2, initResSlotsCap)
		next := make([]resSlot, len(r.slots), newCap)
		copy(next, r.slots)
		r.slots = next
	}
	id := uint32(len(r.slots))
	r.slots = append(r.slots, resSlot{res: res})
	return id
}

func (r *arenaResState) recycleSlot(id uint32) {
	if id == 0 || int(id) >= len(r.slots) {
		return
	}
	slot := &r.slots[id]
	if slot.liveCnt != 0 || id == r.curID || slot.res == nil {
		return
	}
	slot.res = nil
	slot.nextFree = r.freeHead
	r.freeHead = id
}

func sameMemoryResource(a, b MemoryResource) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.Type() != vb.Type() || !va.Comparable() || !vb.Comparable() {
		return false
	}
	return a == b
}

// NewWithResource creates an empty noscan Arena configured to obtain backing byte blocks
// from res (nil uses Go's default heap allocator).
func NewWithResource(res MemoryResource) *Arena {
	a := New()
	if res != nil {
		_, _ = a.SetResource(res)
	}
	return a
}

// Resource returns the Arena's currently active MemoryResource (nil for Go's default heap).
func (a *Arena) Resource() MemoryResource {
	if a == nil || a.res == nil || a.res.curID == 0 {
		return nil
	}
	return a.res.slots[a.res.curID].res
}

// HasResource reports whether a custom (non-nil) MemoryResource is currently active on a.
func (a *Arena) HasResource() bool {
	return a != nil && a.res != nil && a.res.curID != 0
}

// PrepareSetResource validates that a can currently replace its MemoryResource and
// returns the exact signed change in a.MetadataBytes() that SetResource(res) will incur.
func (a *Arena) PrepareSetResource(res MemoryResource) (int64, error) {
	if a == nil || a.inResCallback > 0 {
		return 0, ErrMemoryResourceBusy
	}
	if sameMemoryResource(a.Resource(), res) {
		return 0, nil
	}
	if res == nil {
		if a.res != nil && a.res.totalOwned == 0 {
			return -a.res.metaBytes(), nil
		}
		return 0, nil
	}
	if a.res == nil {
		return int64(cap(a.pages)+cap(a.largeSpans))*ownedBufBytes + int64(initResSlotsCap)*resSlotBytes, nil
	}
	return a.res.slotsGrowthDelta(res), nil
}

func (a *Arena) curOwnerID() uint32 {
	if a.res == nil {
		return 0
	}
	return a.res.curID
}

func (a *Arena) pageEntryBytes() int64 {
	if a.res != nil {
		return pageIndexEntryBytes + ownedBufBytes
	}
	return pageIndexEntryBytes
}

func (a *Arena) largeEntryBytes() int64 {
	if a.res != nil {
		return largeSpanEntryBytes + ownedBufBytes
	}
	return largeSpanEntryBytes
}

func (a *Arena) resMetaBytes() int64 {
	if a.res == nil {
		return 0
	}
	return a.res.metaBytes()
}

func (a *Arena) pageOwnerID(pid uint32) uint32 {
	if a.res == nil {
		return 0
	}
	if int(pid) < len(a.pageMeta) && a.pageMeta[pid].sharedSlab {
		return a.res.sharedSlabOwned.ownerID
	}
	if int(pid) < len(a.res.pageOwned) {
		return a.res.pageOwned[pid].ownerID
	}
	return 0
}

func (a *Arena) largeOwnerID(ref ObjRef) uint32 {
	if a.res == nil || !ref.IsLarge() {
		return 0
	}
	idx := largeRefIndex(ref)
	if int(idx) >= len(a.res.largeOwned) {
		return 0
	}
	return a.res.largeOwned[idx].ownerID
}

func (a *Arena) ensureResState() *arenaResState {
	if a.res != nil {
		return a.res
	}
	pageLen, pageCap := len(a.pages), cap(a.pages)
	largeLen, largeCap := len(a.largeSpans), cap(a.largeSpans)
	r := &arenaResState{
		slots: make([]resSlot, 1, initResSlotsCap),
	}
	if pageCap > 0 {
		r.pageOwned = make([]ownedBuf, pageLen, pageCap)
	}
	if largeCap > 0 {
		r.largeOwned = make([]ownedBuf, largeLen, largeCap)
	}
	a.res = r
	return r
}

func (a *Arena) detachAllAvail() {
	for cls := range NumClasses {
		for pid := a.classAvail[cls]; pid != 0; {
			meta := &a.pageMeta[pid]
			next := meta.nextAvail
			meta.prevAvail = 0
			meta.nextAvail = 0
			meta.inAvail = false
			pid = next
		}
		a.classAvail[cls] = 0
	}
}

// SetResource replaces the Arena's active MemoryResource and returns the previous one.
// Passing nil restores Go's default heap allocator. Cached empty spare pages are released
// immediately and existing slab pages are detached from future allocations while retaining
// their original block ownership until freed or closed.
func (a *Arena) SetResource(res MemoryResource) (MemoryResource, error) {
	if a == nil {
		return nil, ErrMemoryResourceBusy
	}
	if a.inResCallback > 0 {
		return nil, ErrMemoryResourceBusy
	}
	prev := a.Resource()
	if sameMemoryResource(prev, res) {
		return prev, nil
	}
	beforeMeta := a.MetadataBytes()
	a.ReleaseSpare()
	a.detachAllAvail()
	a.classOpened = [NumClasses]uint8{}

	if res == nil {
		if r := a.res; r != nil {
			oldID := r.curID
			r.curID = 0
			r.recycleSlot(oldID)
			if r.totalOwned == 0 {
				a.res = nil
			}
		}
	} else {
		r := a.ensureResState()
		oldID := r.curID
		newID := r.acquireSlot(res)
		r.curID = newID
		if oldID != 0 && oldID != newID {
			r.recycleSlot(oldID)
		}
	}
	if a.ledger != nil {
		if delta := a.MetadataBytes() - beforeMeta; delta != 0 {
			a.ledger.AdjustMetadata(delta)
		}
	}
	return prev, nil
}

func (a *Arena) setPageOwned(pid uint32, buf []byte, ownerID uint32) {
	if a.res == nil || ownerID == 0 {
		return
	}
	r := a.res
	r.pageOwned[pid] = ownedBuf{buf: buf, ownerID: ownerID}
	r.slots[ownerID].liveCnt++
	r.totalOwned++
}

func (a *Arena) setSharedSlabOwned(buf []byte, ownerID uint32) {
	if a.res == nil || ownerID == 0 {
		return
	}
	r := a.res
	r.sharedSlabOwned = ownedBuf{buf: buf, ownerID: ownerID}
	r.slots[ownerID].liveCnt++
	r.totalOwned++
}

func (a *Arena) setLargeOwned(idx uint32, buf []byte, ownerID uint32) {
	if a.res == nil || ownerID == 0 {
		return
	}
	r := a.res
	r.largeOwned[idx] = ownedBuf{buf: buf, ownerID: ownerID}
	r.slots[ownerID].liveCnt++
	r.totalOwned++
}

func (a *Arena) takePageOwned(pid uint32) ownedBuf {
	if a.res == nil || int(pid) >= len(a.res.pageOwned) {
		return ownedBuf{}
	}
	owned := a.res.pageOwned[pid]
	a.res.pageOwned[pid] = ownedBuf{}
	return owned
}

func (a *Arena) takeLargeOwned(idx uint32) ownedBuf {
	if a.res == nil || int(idx) >= len(a.res.largeOwned) {
		return ownedBuf{}
	}
	owned := a.res.largeOwned[idx]
	a.res.largeOwned[idx] = ownedBuf{}
	return owned
}

func (a *Arena) callResAlloc(res MemoryResource, size int) ([]byte, error) {
	if a.inResCallback > 0 {
		return nil, ErrOutOfMemory
	}
	a.inResCallback++
	defer func() { a.inResCallback-- }()
	if a.ledger != nil {
		a.ledger.EnterStopEmergency()
		defer a.ledger.LeaveStopEmergency()
	}
	buf, err := res.Alloc(size)
	if err != nil || len(buf) < size {
		if err == nil && buf != nil {
			res.Free(buf)
		}
		return nil, ErrOutOfMemory
	}
	if uintptr(unsafe.Pointer(unsafe.SliceData(buf)))%Align != 0 {
		res.Free(buf)
		return nil, ErrOutOfMemory
	}
	return buf, nil
}

func (a *Arena) callResRealloc(res MemoryResource, oldBuf []byte, newSize int) ([]byte, error) {
	if a.inResCallback > 0 {
		return nil, ErrOutOfMemory
	}
	a.inResCallback++
	defer func() { a.inResCallback-- }()
	if a.ledger != nil {
		a.ledger.EnterStopEmergency()
		defer a.ledger.LeaveStopEmergency()
	}
	buf, err := res.Realloc(oldBuf, newSize)
	if err != nil || len(buf) < newSize {
		if err == nil && buf != nil && unsafe.SliceData(buf) != unsafe.SliceData(oldBuf) {
			res.Free(buf)
		}
		return nil, ErrOutOfMemory
	}
	if uintptr(unsafe.Pointer(unsafe.SliceData(buf)))%Align != 0 {
		if unsafe.SliceData(buf) != unsafe.SliceData(oldBuf) {
			res.Free(buf)
		}
		return nil, ErrOutOfMemory
	}
	return buf, nil
}

func (a *Arena) callResFree(res MemoryResource, buf []byte) {
	if res == nil || buf == nil {
		return
	}
	a.inResCallback++
	defer func() { a.inResCallback-- }()
	if a.ledger != nil {
		a.ledger.EnterStopEmergency()
		defer a.ledger.LeaveStopEmergency()
	}
	res.Free(buf)
}

func (a *Arena) allocFromCurrentResource(size int) ([]byte, uint32, error) {
	id := a.curOwnerID()
	if id == 0 {
		buf := make([]byte, size)
		if uintptr(unsafe.Pointer(unsafe.SliceData(buf)))%Align != 0 {
			panic("arena: backing slice not 8-byte aligned")
		}
		return buf, 0, nil
	}
	res := a.res.slots[id].res
	buf, err := a.callResAlloc(res, size)
	if err != nil {
		return nil, 0, err
	}
	return buf, id, nil
}

// freeOwnedBuf releases a backing block owned by a custom MemoryResource and returns
// any arenaResState metadata bytes reclaimed if the retired resource state dropped to nil.
// Callers account droppedMeta into Ledger so no double-adjustment occurs.
func (a *Arena) freeOwnedBuf(owned ownedBuf) int64 {
	if owned.ownerID == 0 || a.res == nil {
		return 0
	}
	r := a.res
	slot := &r.slots[owned.ownerID]
	res := slot.res
	if slot.liveCnt > 0 {
		slot.liveCnt--
	}
	if r.totalOwned > 0 {
		r.totalOwned--
	}
	a.callResFree(res, owned.buf)
	if owned.ownerID != r.curID && slot.liveCnt == 0 {
		r.recycleSlot(owned.ownerID)
	}
	if r.curID == 0 && r.totalOwned == 0 && a.inResCallback == 0 {
		dropped := r.metaBytes()
		a.res = nil
		return dropped
	}
	return 0
}

// ExternalBuf holds an Arena-tracked external byte block allocated from a custom
// MemoryResource (used by vm's tempByteBuf and luaBufBox). Ownership is tracked via
// Arena's resource slot ID so same-resource Realloc is O(1) even for non-comparable
// MemoryResource implementations and retired slots stay pinned until FreeExternal.
type ExternalBuf struct {
	buf     []byte
	res     MemoryResource // fallback owner if Arena.Close() ran before FreeExternal
	prevExt *ExternalBuf
	nextExt *ExternalBuf
	ownerID uint32 // Arena.res slot ID (0 = inactive / Go default heap)
}

// Active reports whether e currently owns a live custom-MemoryResource block.
func (e *ExternalBuf) Active() bool { return e.ownerID != 0 }

// FreeDirect releases e directly when its owning Arena has already been detached/closed.
func (e *ExternalBuf) FreeDirect() {
	if e.ownerID == 0 {
		return
	}
	res, buf := e.res, e.buf
	*e = ExternalBuf{}
	if res != nil && buf != nil {
		res.Free(buf)
	}
}

// ReallocExternal allocates or resizes ext to newSize bytes under a's currently active
// MemoryResource, preserving up to copyLen bytes from ext when migrating across resources
// or back to Go's default heap. When ext's owning slot matches a's active resource,
// Realloc is called directly on that resource; on failure ext stays valid under its
// original owner. Returns the backing slice of length >= newSize.
func (a *Arena) ReallocExternal(ext *ExternalBuf, newSize, copyLen int) ([]byte, error) {
	if ext == nil || newSize <= 0 || newSize > MaxAllocSize {
		return nil, ErrOutOfMemory
	}
	curID := a.curOwnerID()
	if ext.ownerID == 0 {
		if curID == 0 {
			return make([]byte, newSize), nil
		}
		res := a.res.slots[curID].res
		buf, err := a.callResAlloc(res, newSize)
		if err != nil {
			return nil, err
		}
		a.res.slots[curID].liveCnt++
		a.res.totalOwned++
		*ext = ExternalBuf{buf: buf, res: res, ownerID: curID}
		a.res.linkExternal(ext)
		return buf, nil
	}
	if ext.ownerID == curID {
		next, err := a.callResRealloc(ext.res, ext.buf, newSize)
		if err != nil {
			return nil, err
		}
		ext.buf = next
		return next, nil
	}
	var (
		next   []byte
		curRes MemoryResource
	)
	if curID == 0 {
		next = make([]byte, newSize)
	} else {
		curRes = a.res.slots[curID].res
		var err error
		next, err = a.callResAlloc(curRes, newSize)
		if err != nil {
			return nil, err
		}
	}
	if n := min(copyLen, len(ext.buf), newSize); n > 0 {
		copy(next[:n], ext.buf[:n])
	}
	old := *ext
	if curID != 0 {
		a.res.slots[curID].liveCnt++
		a.res.totalOwned++
		ext.buf = next
		ext.res = curRes
		ext.ownerID = curID
	} else {
		if a.res != nil {
			a.res.unlinkExternal(ext)
		}
		*ext = ExternalBuf{}
	}
	if dropped := a.freeOwnedBuf(ownedBuf{buf: old.buf, ownerID: old.ownerID}); dropped > 0 && a.ledger != nil {
		a.ledger.AdjustMetadata(-dropped)
	}
	return next, nil
}

// FreeExternal releases ext back to its owning MemoryResource (no-op when inactive).
func (a *Arena) FreeExternal(ext *ExternalBuf) {
	if ext == nil || ext.ownerID == 0 {
		return
	}
	if a != nil && a.res != nil {
		a.res.unlinkExternal(ext)
	}
	old := *ext
	*ext = ExternalBuf{}
	if a == nil || a.res == nil {
		if old.res != nil && old.buf != nil {
			old.res.Free(old.buf)
		}
		return
	}
	if dropped := a.freeOwnedBuf(ownedBuf{buf: old.buf, ownerID: old.ownerID}); dropped > 0 && a.ledger != nil {
		a.ledger.AdjustMetadata(-dropped)
	}
}
