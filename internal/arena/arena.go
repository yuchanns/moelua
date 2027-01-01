package arena

import (
	"errors"
	"math"
	"math/bits"
	"unsafe"
)

// RootOwnerToken restricts one-time vm.State root-wrapper ownership binding to packages
// inside this module. The unexported field prevents external callers from passing struct{}{}.
type RootOwnerToken struct{ internal struct{} }

// ErrOutOfMemory is returned when an allocation would exceed the Arena's configured
// memory limit, hard single-allocation cap, or addressable page/span capacity.
var ErrOutOfMemory = errors.New("not enough memory")

// MaxSmallSize is the largest allocation served from segregated 64 KiB slab pages.
// Allocations strictly larger than MaxSmallSize are backed by dedicated large []byte spans.
const MaxSmallSize = 32768

// MaxAllocSize is the largest size whose 8-byte alignment fits in an int.
// Available memory and an explicit Arena limit determine whether it can be allocated.
const MaxAllocSize = math.MaxInt &^ (Align - 1)

// classSizes defines 26 segregated 8-byte-aligned size classes spanning 16 B .. 32 KiB.
// Every class packs >= 93.75% of each 64 KiB slab page with zero external free-list overhead.
var classSizes = [...]uint32{
	16, 24, 32, 48, 64, 80, 96, 112,
	128, 160, 192, 256, 384, 512, 768, 1024,
	1536, 2048, 3072, 4096, 6144, 8192, 10920, 16384,
	21840, 32768,
}

// NumClasses is the number of small/medium segregated size classes.
const NumClasses = len(classSizes)

var (
	classWords        [NumClasses]uint16
	classWordsInv     [NumClasses]uint32 // ceil(2^32 / classWords[i]): exact slotIndex for wordOff <= PageSize>>AlignShift
	classSlotsPerPg   [NumClasses]uint16
	classPageBytes    [NumClasses][maxClassOpened + 1]int
	classPageBitWords [NumClasses][maxClassOpened + 1]int
	classPageSlots    [NumClasses][maxClassOpened + 1]uint16
	smallSizeToClass  [129]uint8 // O(1) lookup for (size+7)>>3 when size <= 1024
)

func init() {
	for i, sz := range classSizes {
		if sz < 16 || sz%Align != 0 {
			panic("arena: invalid size class alignment")
		}
		cw := uint16(sz >> AlignShift)
		classWords[i] = cw
		classWordsInv[i] = uint32((uint64(1)<<32 + uint64(cw) - 1) / uint64(cw))
		classSlotsPerPg[i] = uint16(PageSize / sz)
		for opened := uint8(0); opened <= maxClassOpened; opened++ {
			pb := computeNextPageBytes(uint8(i), opened)
			classPageBytes[i][opened] = pb
			classPageSlots[i][opened] = uint16(pb / int(sz))
			classPageBitWords[i][opened] = pageBitmapWords(pb, int(sz))
		}
	}
	cls := 0
	for w := 0; w < len(smallSizeToClass); w++ {
		req := uint32(w << AlignShift)
		if req == 0 {
			req = 16
		}
		for uint32(classSizes[cls]) < req {
			cls++
		}
		smallSizeToClass[w] = uint8(cls)
	}
}

// SizeClassFor returns the segregated size class index and exact allocated byte size for size.
// Returns (LargeClass, alignedSize) when size > MaxSmallSize.
func SizeClassFor(size int) (uint8, int) {
	if size <= 1024 {
		if size <= 16 {
			return 0, int(classSizes[0])
		}
		cls := smallSizeToClass[(size+Align-1)>>AlignShift]
		return cls, int(classSizes[cls])
	}
	if size > MaxSmallSize {
		if size > MaxAllocSize {
			return LargeClass, MaxAllocSize
		}
		aligned := (size + Align - 1) &^ (Align - 1)
		return LargeClass, aligned
	}
	// Linear scan over only 10 upper classes (1536..32768).
	u := uint32(size)
	for cls := 16; cls < NumClasses; cls++ {
		if classSizes[cls] >= u {
			return uint8(cls), int(classSizes[cls])
		}
	}
	return uint8(NumClasses - 1), MaxSmallSize
}

// pageMeta tracks per-page allocation state. Inactive pages link through nextAvail.
type pageMeta struct {
	liveBits   []uint64 // 1 bit per slot (noscan []uint64); prevents double-free & free-list cycles
	freeHead   ObjRef   // head of per-page intrusive free list (NullRef if empty)
	prevAvail  uint32   // doubly-linked list of pages in classAvail[class] with free space
	nextAvail  uint32
	bumpOff    uint16 // next unallocated 8-byte word offset in [0..capWords]
	capWords   uint16 // backed page capacity in 8-byte words (<= pageWords)
	liveCount  uint16 // number of live objects in this page
	class      uint8  // size class index (0..NumClasses-1)
	inAvail    bool   // true while linked into classAvail[class]
	active     bool   // true while pages[pid] != nil
	sharedSlab bool   // true while pages[pid] is a sub-slice of a compacted/cloned flat slab
}

// maxClassOpened is the saturating page-open ramp depth at which a size class reaches
// full PageSize (64 KiB) slabs.
const maxClassOpened = 6

// computeNextPageBytes computes the progressive non-moving slab page size for size class cls.
// Modeled after Go's runtime/gc/sizeclasses.go span philosophy for per-VM Arenas:
//   - Large small-classes (>= 2 KiB, e.g. coroutine stacks/frames, proto tables) open
//     exact 1-slot pages initially (matching Go's single-slot 8/16/32 KiB spans) so a
//     VM allocating one 6–32 KiB object never wastes 50–75% of a 24–64 KiB slab.
//   - Small classes (16 B .. 1 KiB) ramp gently (2 -> 4 -> 8 -> 8 -> 16 -> 32 -> 64 KiB),
//     dwelling at Go's 8 KiB span granularity for compact multi-VM services while still
//     reaching full 64 KiB slabs for allocation-heavy single-VM workloads.
func computeNextPageBytes(cls uint8, opened uint8) int {
	sz := int(classSizes[cls])
	var target int
	switch opened {
	case 0:
		target = 2048
	case 1:
		target = 4096
	case 2, 3:
		target = 8192
	case 4:
		target = 16384
	case 5:
		target = 32768
	default:
		return PageSize
	}
	if target >= PageSize {
		return PageSize
	}
	slots := target / sz
	if slots < 1 {
		slots = 1
	}
	if n := slots * sz; n <= PageSize {
		return n
	}
	return PageSize
}

func slotIndex(wordOff uint16, cls uint8) uint16 {
	return uint16((uint64(wordOff) * uint64(classWordsInv[cls])) >> 32)
}

// largeSpan uses the same three words as a slice. Assembly and JIT load the
// first word directly. Free spans link through the otherwise unused third word.
type largeSpan struct {
	base     *byte
	size     int
	nextFree uint32
}

const (
	_ = uint(3*unsafe.Sizeof(uintptr(0)) - unsafe.Sizeof(largeSpan{}))
	_ = uint(unsafe.Sizeof(largeSpan{}) - 3*unsafe.Sizeof(uintptr(0)))
	_ = uint(0 - unsafe.Offsetof(largeSpan{}.base))
)

func (span largeSpan) bytes() []byte {
	return unsafe.Slice(span.base, span.size)
}

const (
	initPageIndexCap    = 8
	initLargeSpanCap    = 4
	pageIndexEntryBytes = int64(unsafe.Sizeof([]byte(nil)) + unsafe.Sizeof(unsafe.Pointer(nil)) + unsafe.Sizeof(pageMeta{}))
	largeSpanEntryBytes = int64(unsafe.Sizeof(largeSpan{}))
)

func nextIndexCap(cur, initCap, maxCap int) int {
	if cur < initCap {
		return initCap
	}
	if cur >= maxCap/2 {
		return maxCap
	}
	return cur * 2
}

type shrinkState uint8

const (
	shrinkInactive   shrinkState = 0 // cap <= initCap or live/active+1 > cap/4
	shrinkWaitIndex  shrinkState = 1 // blocked by cached high anchor > cap/4 (wakes when anchor freed)
	shrinkWaitBudget shrinkState = 2 // blocked by ledger budget for cached target capacity
	shrinkEligible   shrinkState = 3 // low-usage, needs 1 idle confirmation cycle
	shrinkArmed      shrinkState = 4 // idle confirmed, ready to scan/shrink
)

// shrinkHint caches the blocking index and budget target for an index table.
// Its 1-byte shrinkState lives separately on Arena/GoRefs to keep struct padding flat.
type shrinkHint struct {
	block   uint32 // cached blocking index (kept across free-then-reuse as an O(1) candidate)
	needCap uint32 // cached minimum target capacity while state == shrinkWaitBudget
}

type shrinkSpec struct {
	initCap    int
	curCap     int
	minCap     int // minimum transient capacity (> 0 unless an empty table can drop to nil)
	entryBytes int64
	ledger     *Ledger
}

// shrinkIndexCap computes in O(1) the smallest power-of-two capacity >= initCap and >= 2*needLen.
// Callers guarantee curCap > initCap and 1 <= needLen <= curCap/4, so the result is strictly < curCap.
func shrinkIndexCap(needLen, initCap int) int {
	return max(initCap, 1<<bits.Len(uint(2*needLen-1)))
}

// targetCap computes in O(1) the target capacity for sp when the highest live/retired
// entry is at index high, returning:
//   - (0, false) if high+1 > curCap/4 (blocked by high anchor)
//   - (targetCap, false) if ledger cannot fit the transient target slice (blocked by budget)
//   - (targetCap, true) if shrinking to targetCap is permitted
func (sp shrinkSpec) targetCap(high int) (targetCap int, ok bool) {
	needLen := high + 1
	if needLen > sp.curCap/4 {
		return 0, false
	}
	targetCap = shrinkIndexCap(needLen, sp.initCap)
	if sp.ledger != nil && !sp.ledger.CanFit(int64(targetCap)*sp.entryBytes) {
		return targetCap, false
	}
	return targetCap, true
}

// onFree updates state when entry idx is freed. When freeing the cached blocking
// index, h.block is kept as an O(1) candidate hint while waking to shrinkArmed so
// immediate same-index reuse re-blocks without a reverse scan.
func (h *shrinkHint) onFree(state shrinkState, idx uint32, live, curCap, initCap int) shrinkState {
	if state > shrinkWaitBudget {
		return state
	}
	if state == shrinkInactive {
		if curCap > initCap && live+1 <= curCap>>2 {
			return shrinkEligible
		}
		return state
	}
	if idx == h.block {
		h.needCap = 0
		return shrinkArmed
	}
	return state
}

// recordBlock stores the blocking index and budget target returned by shrinkSpec.targetCap.
func (h *shrinkHint) recordBlock(high, needCap int) shrinkState {
	h.block = uint32(high)
	if needCap == 0 {
		h.needCap = 0
		return shrinkWaitIndex
	}
	h.needCap = uint32(needCap)
	return shrinkWaitBudget
}

// checkBlocked validates any cached blocking candidate in O(1) before entering a
// minimum-budget wait or performing a full reverse scan. If the cached candidate is
// no longer occupied, h.block is cleared before checking sp.minCap so a subsequent
// budget wait never retains a stale blocker index.
func (h *shrinkHint) checkBlocked(sp shrinkSpec, blockOccupied bool) (shrinkState, bool) {
	if idx := int(h.block); idx > 0 {
		if blockOccupied {
			if needCap, ok := sp.targetCap(idx); !ok {
				return h.recordBlock(idx, needCap), true
			}
		} else {
			h.block = 0
		}
	}
	if sp.minCap > 0 && sp.ledger != nil && !sp.ledger.CanFit(int64(sp.minCap)*sp.entryBytes) {
		h.block = 0
		h.needCap = uint32(sp.minCap)
		return shrinkWaitBudget, true
	}
	return 0, false
}

// smallSpareMaxBytes caps per-Arena small-page hysteresis caching to compact initial 2 KiB
// slabs (at most 2 pages, <= 4 KiB + <= 32 B bitmaps) while activePages > 0. Larger partial
// slabs (4 KiB..32 KiB) always return to Go immediately on free.
const (
	smallSpareMaxBytes = 2048
	smallSpareBitWords = (smallSpareMaxBytes/16 + 63) >> 6 // max bitmap words across all <= 2 KiB classes (2)
)

// pageBitmapWords returns the exact liveBits length and capacity (in uint64 words)
// allocated and billed for a slab page of pageBytes with slotSize-byte slots.
// Compact <= smallSpareMaxBytes pages uniformly allocate smallSpareBitWords words
// so spareSmall reuse and in-place sole-page reclassification preserve len == cap
// with zero unbilled capacity or metadata drift.
func pageBitmapWords(pageBytes, slotSize int) int {
	bitWords := (pageBytes/slotSize + 63) >> 6
	if pageBytes <= smallSpareMaxBytes && bitWords < smallSpareBitWords {
		return smallSpareBitWords
	}
	return bitWords
}

type smallSpare struct {
	buf  []byte
	bits []uint64
}

// Arena is a per-State noscan []byte memory allocator designed to keep Lua VM heaps
// invisible to Go's GC pointer scanner while returning empty pages and large spans to Go.
//
// An Arena is owned by a single Lua State (single-goroutine execution). Different States
// own completely independent Arenas and may execute concurrently across goroutines.
type Arena struct {
	// 1-based slab page table (pages[0] == nil sentinel so page ObjRefs are always != NullRef).
	// Every element is a noscan []byte of length <= PageSize (64 KiB), aligned to 8 bytes.
	// pagePtrs mirrors pages with cached base pointers for hot-path slab dereferencing.
	pages      [][]byte
	pagePtrs   []unsafe.Pointer
	pageMeta   []pageMeta
	sparePage  []byte         // 1-page hysteresis cache (always PageSize) to avoid thrashing
	spareSmall [2]smallSpare  // compact <= 2 KiB page cache while activePages > 0 (dropped on TrimIdle/ReleaseSpare/empty)
	largeSpans []largeSpan    // 1-based directory of dedicated noscan spans (> MaxSmallSize)
	ledger     *Ledger        // optional per-State accounting & limit ledger
	res        *arenaResState // lazy custom MemoryResource ownership state (nil on Go default heap)

	// --- Scalar / noscan tail (no Go pointers beyond this point) ---
	allocBytes        int64 // exact live bytes currently allocated across slabs and large spans
	backingSlabBytes  int64 // exact bytes currently backed by standalone active slab pages
	sharedSlabBytes   int64 // exact bytes of the shared compacted/cloned flat slab while >= 1 sub-page lives
	bitmapBytes       int64 // exact liveBits bytes of active standalone slab pages
	sharedBitmapBytes int64 // exact flatBits bytes of shared compacted/cloned slab while sharedSlabPages > 0
	limit             int64 // optional standalone hard byte limit (<= 0 disables limit; unused when ledger != nil)
	liveObjects       int64 // exact count of live allocations

	classAvail       [NumClasses]uint32 // head pid of pages with >= 1 free slot per class
	freePage         uint32
	freeLarge        uint32
	sharedSlabPages  int32 // number of active pages currently referencing the shared flat slab
	activePages      int32 // number of non-nil slab pages
	activeLarge      int32 // number of non-nil large spans
	inResCallback    int32 // > 0 while executing a MemoryResource Alloc/Realloc/Free callback
	classOpened      [NumClasses]uint8
	pageShrinkState  shrinkState // shrinkInactive..shrinkArmed state machine for high-water page tables
	largeShrinkState shrinkState // shrinkInactive..shrinkArmed state machine for high-water largeSpans
	pageShrink       shrinkHint  // cached blocking pid & budget target for page tables
	largeShrink      shrinkHint  // cached blocking idx & budget target for large spans
}

// New creates an empty noscan Arena with no memory limit (limit <= 0).
func New() *Arena {
	return &Arena{
		pages:      make([][]byte, 1, initPageIndexCap),
		pagePtrs:   make([]unsafe.Pointer, 1, initPageIndexCap),
		pageMeta:   make([]pageMeta, 1, initPageIndexCap),
		largeSpans: make([]largeSpan, 1, initLargeSpanCap),
	}
}

// BindLedger attaches the owning State's accounting ledger to this Arena.
func (a *Arena) BindLedger(l *Ledger) { a.ledger = l }

// UnbindLedger detaches any owning ledger without releasing Arena memory.
func (a *Arena) UnbindLedger() { a.ledger = nil }

// SetLimit configures a hard byte cap for subsequent allocations (<= 0 disables the cap).
func (a *Arena) SetLimit(limit int64) {
	if limit < 0 {
		limit = 0
	}
	a.limit = limit
}

// AllocBytes returns the exact number of live bytes currently allocated in the Arena.
func (a *Arena) AllocBytes() int64 { return a.allocBytes }

// MetadataBytes returns the exact Arena index, bitmap, and custom-resource metadata bytes in O(1).
func (a *Arena) MetadataBytes() int64 {
	return int64(cap(a.pages))*pageIndexEntryBytes + int64(cap(a.largeSpans))*largeSpanEntryBytes + a.bitmapBytes + a.sharedBitmapBytes + a.resMetaBytes()
}

// CloneSnapshotMetaBytes returns the exact MetadataBytes() of the *Arena produced by CloneSnapshot.
func (a *Arena) CloneSnapshotMetaBytes() int64 {
	return a.CloneSnapshotMetaBytesWithResource(false)
}

// CloneSnapshotMetaBytesWithResource returns the exact MetadataBytes() of the *Arena
// produced by CloneSnapshotWithResource(res) (hasRes == (res != nil)).
func (a *Arena) CloneSnapshotMetaBytesWithResource(hasRes bool) int64 {
	if a == nil {
		return 0
	}
	var pageLen, largeLen int
	var totalBitWords int64
	if len(a.pages) == 0 && len(a.largeSpans) == 0 {
		pageLen = initPageIndexCap
		largeLen = initLargeSpanCap
	} else {
		pageLen = max(len(a.pages), 1)
		largeLen = max(len(a.largeSpans), 1)
		for pid := 1; pid < len(a.pages); pid++ {
			if n := len(a.pageMeta[pid].liveBits); n > 0 {
				totalBitWords += int64(n)
			}
		}
	}
	meta := int64(pageLen)*pageIndexEntryBytes + int64(largeLen)*largeSpanEntryBytes + totalBitWords*8
	if hasRes {
		meta += int64(pageLen+largeLen)*ownedBufBytes + int64(initResSlotsCap)*resSlotBytes
	}
	return meta
}

// LiveObjects returns the exact number of live allocations currently held in the Arena.
func (a *Arena) LiveObjects() int64 { return a.liveObjects }

// ActivePages returns the number of currently backed 64 KiB slab pages.
func (a *Arena) ActivePages() int { return int(a.activePages) }

// ActiveLargeSpans returns the number of currently backed large-object spans.
func (a *Arena) ActiveLargeSpans() int { return int(a.activeLarge) }

// BackingBytes returns the total backing memory currently held by Go for this Arena
// (standalone active slab pages + retained shared flat slab + cached spare pages/bitmaps + active large spans).
func (a *Arena) BackingBytes() int64 {
	total := a.backingSlabBytes + a.sharedSlabBytes
	if a.sparePage != nil {
		total += int64(len(a.sparePage))
	}
	for i := range a.spareSmall {
		total += int64(len(a.spareSmall[i].buf)) + int64(cap(a.spareSmall[i].bits))*8
	}
	for i := 1; i < len(a.largeSpans); i++ {
		total += int64(a.largeSpans[i].size)
	}
	return total
}

// AllocCost returns the exact (liveDelta, metaDelta) bytes that Alloc(size) will add
// given the Arena's current free slots, page tables, and large-span directory.
// Returns ok=false if size is invalid, exceeds MaxAllocSize, or would overflow addressable IDs.
func (a *Arena) AllocCost(size int) (liveDelta, metaDelta int64, ok bool) {
	if size <= 0 || size > MaxAllocSize {
		return 0, 0, false
	}
	cls, need := SizeClassFor(size)
	liveDelta = int64(need)
	if a.allocBytes > math.MaxInt64-liveDelta {
		return 0, 0, false
	}
	if len(a.pages) == 0 {
		metaDelta += int64(initPageIndexCap) * a.pageEntryBytes()
	}
	if len(a.largeSpans) == 0 {
		metaDelta += int64(initLargeSpanCap) * a.largeEntryBytes()
	}
	if cls == LargeClass {
		if a.freeLarge == 0 && len(a.largeSpans) > 0 {
			if uint64(len(a.largeSpans)) > uint64(largeMask) {
				return 0, 0, false
			}
			if len(a.largeSpans) == cap(a.largeSpans) {
				newCap := nextIndexCap(cap(a.largeSpans), initLargeSpanCap, int(largeMask)+1)
				metaDelta += int64(newCap-cap(a.largeSpans)) * a.largeEntryBytes()
			}
		}
		return liveDelta, metaDelta, true
	}
	if a.classAvail[cls] == 0 {
		if a.freePage == 0 && len(a.pages) > 0 {
			if len(a.pages) > maxPageID {
				return 0, 0, false
			}
			if len(a.pages) == cap(a.pages) {
				newCap := nextIndexCap(cap(a.pages), initPageIndexCap, maxPageID+1)
				metaDelta += int64(newCap-cap(a.pages)) * a.pageEntryBytes()
			}
		}
		metaDelta += int64(classPageBitWords[cls][a.classOpened[cls]]) * 8
	}
	return liveDelta, metaDelta, true
}

// AllocBatchCost returns the exact combined (liveDelta, metaDelta) for allocating all
// sizes sequentially without mutating Arena state (zero heap allocations).
func (a *Arena) AllocBatchCost(sizes ...int) (liveDelta, metaDelta int64, ok bool) {
	liveDelta, metaDelta, _, _, ok = a.ReplaceCost(sizes, nil)
	return liveDelta, metaDelta, ok
}

type costPageTrack struct {
	pid     uint32
	delta   int
	emptied bool
}

type costSim struct {
	a             *Arena
	pageLen       int
	pageCap       int
	largeLen      int
	largeCap      int
	freePage      uint32
	freeLarge     uint32
	freedPages    int
	freedLarge    int
	sharedEmptied int
	liveDelta     int64
	classInit     [NumClasses]bool
	curAvailPid   [NumClasses]uint32
	curAvailRem   [NumClasses]uint16
	freedSlots    [NumClasses]uint32
	newPageRem    [NumClasses]uint16
	classOpened   [NumClasses]uint8
	trackedLen    int
	trackedInline [8]costPageTrack
	trackedSpill  []costPageTrack
}

func (sim *costSim) init(a *Arena) {
	sim.a = a
	sim.pageLen = len(a.pages)
	sim.pageCap = cap(a.pages)
	sim.largeLen = len(a.largeSpans)
	sim.largeCap = cap(a.largeSpans)
	sim.freePage = a.freePage
	sim.freeLarge = a.freeLarge
}

func (sim *costSim) trackedEntries() []costPageTrack {
	if sim.trackedSpill != nil {
		return sim.trackedSpill
	}
	return sim.trackedInline[:sim.trackedLen]
}

func (sim *costSim) trackIdx(pid uint32) int {
	entries := sim.trackedEntries()
	for i := range entries {
		if entries[i].pid == pid {
			return i
		}
	}
	return -1
}

func (sim *costSim) pageDelta(pid uint32) int {
	if idx := sim.trackIdx(pid); idx >= 0 {
		return sim.trackedEntries()[idx].delta
	}
	return 0
}

func (sim *costSim) isEmptied(pid uint32) bool {
	if idx := sim.trackIdx(pid); idx >= 0 {
		return sim.trackedEntries()[idx].emptied
	}
	return false
}

func (sim *costSim) watchRef(ref ObjRef) {
	if ref == NullRef || ref.IsLarge() {
		return
	}
	pid, _ := splitPageRef(ref)
	if pid == 0 || int(pid) >= len(sim.a.pages) || !sim.a.pageMeta[pid].active {
		return
	}
	if sim.trackIdx(pid) >= 0 {
		return
	}
	entry := costPageTrack{pid: pid}
	if sim.trackedSpill != nil {
		sim.trackedSpill = append(sim.trackedSpill, entry)
		return
	}
	if sim.trackedLen < len(sim.trackedInline) {
		sim.trackedInline[sim.trackedLen] = entry
		sim.trackedLen++
		return
	}
	sim.trackedSpill = make([]costPageTrack, len(sim.trackedInline)+1, len(sim.trackedInline)*2)
	copy(sim.trackedSpill, sim.trackedInline[:])
	sim.trackedSpill[len(sim.trackedInline)] = entry
}

func (sim *costSim) pageAvailRem(pid uint32) uint16 {
	m := &sim.a.pageMeta[pid]
	return uint16(int(m.capWords/classWords[m.class]) - (int(m.liveCount) + sim.pageDelta(pid)))
}

func (sim *costSim) nextLiveAvail(pid uint32) uint32 {
	next := sim.a.pageMeta[pid].nextAvail
	for next != 0 && sim.isEmptied(next) {
		next = sim.a.pageMeta[next].nextAvail
	}
	return next
}

func (sim *costSim) ensureClass(cls uint8) {
	if sim.classInit[cls] {
		return
	}
	sim.classInit[cls] = true
	sim.classOpened[cls] = sim.a.classOpened[cls]
	pid := sim.a.classAvail[cls]
	for pid != 0 && sim.isEmptied(pid) {
		pid = sim.a.pageMeta[pid].nextAvail
	}
	sim.curAvailPid[cls] = pid
	if pid != 0 {
		sim.curAvailRem[cls] = sim.pageAvailRem(pid)
	}
}

func (sim *costSim) allocBatch(newSizes []int) (allocLive, allocMeta int64, ok bool) {
	if len(newSizes) == 0 {
		return 0, 0, true
	}
	if sim.pageLen == 0 {
		sim.pageLen = 1
		sim.pageCap = initPageIndexCap
		allocMeta += int64(initPageIndexCap) * sim.a.pageEntryBytes()
	}
	if sim.largeLen == 0 {
		sim.largeLen = 1
		sim.largeCap = initLargeSpanCap
		allocMeta += int64(initLargeSpanCap) * sim.a.largeEntryBytes()
	}
	for _, size := range newSizes {
		if size <= 0 || size > MaxAllocSize {
			return 0, 0, false
		}
		cls, need := SizeClassFor(size)
		if allocLive > math.MaxInt64-int64(need) {
			return 0, 0, false
		}
		allocLive += int64(need)
		if cls == LargeClass {
			if sim.freedLarge > 0 {
				sim.freedLarge--
			} else if sim.freeLarge != 0 {
				sim.freeLarge = sim.a.largeSpans[sim.freeLarge].nextFree
			} else {
				if uint64(sim.largeLen) > uint64(largeMask) {
					return 0, 0, false
				}
				if sim.largeLen == sim.largeCap {
					newCap := nextIndexCap(sim.largeCap, initLargeSpanCap, int(largeMask)+1)
					allocMeta += int64(newCap-sim.largeCap) * sim.a.largeEntryBytes()
					sim.largeCap = newCap
				}
				sim.largeLen++
			}
			continue
		}
		sim.ensureClass(cls)
		if pid := sim.curAvailPid[cls]; pid != 0 {
			if idx := sim.trackIdx(pid); idx >= 0 {
				sim.trackedEntries()[idx].delta++
			}
			sim.curAvailRem[cls]--
			if sim.curAvailRem[cls] == 0 {
				next := sim.nextLiveAvail(pid)
				sim.curAvailPid[cls] = next
				if next != 0 {
					sim.curAvailRem[cls] = sim.pageAvailRem(next)
				}
			}
			continue
		}
		if sim.freedSlots[cls] > 0 {
			sim.freedSlots[cls]--
			continue
		}
		if sim.newPageRem[cls] > 0 {
			sim.newPageRem[cls]--
			continue
		}
		if sim.freedPages > 0 {
			sim.freedPages--
		} else if sim.freePage != 0 {
			sim.freePage = sim.a.pageMeta[sim.freePage].nextAvail
		} else {
			if sim.pageLen > maxPageID {
				return 0, 0, false
			}
			if sim.pageLen == sim.pageCap {
				newCap := nextIndexCap(sim.pageCap, initPageIndexCap, maxPageID+1)
				allocMeta += int64(newCap-sim.pageCap) * sim.a.pageEntryBytes()
				sim.pageCap = newCap
			}
			sim.pageLen++
		}
		opened := sim.classOpened[cls]
		if opened < maxClassOpened {
			sim.classOpened[cls] = opened + 1
		}
		allocMeta += int64(classPageBitWords[cls][opened]) * 8
		sim.newPageRem[cls] = classPageSlots[cls][opened] - 1
	}
	curLive := sim.a.allocBytes + sim.liveDelta
	if curLive > math.MaxInt64-allocLive {
		return 0, 0, false
	}
	sim.liveDelta += allocLive
	return allocLive, allocMeta, true
}

func (sim *costSim) freeBatch(oldRefs []ObjRef) (freeLive, freeMeta int64) {
	if len(oldRefs) == 0 {
		return 0, 0
	}
	type freePageCount struct {
		pid   uint32
		count uint16
	}
	var batchBuf [8]freePageCount
	batch := batchBuf[:0]
	for _, ref := range oldRefs {
		if ref == NullRef {
			continue
		}
		freeLive += int64(sim.a.SlotSize(ref))
		if ref.IsLarge() {
			sim.freedLarge++
			continue
		}
		pid, _ := splitPageRef(ref)
		if pid == 0 || int(pid) >= len(sim.a.pages) || !sim.a.pageMeta[pid].active {
			continue
		}
		found := false
		for i := range batch {
			if batch[i].pid == pid {
				batch[i].count++
				found = true
				break
			}
		}
		if !found {
			batch = append(batch, freePageCount{pid: pid, count: 1})
		}
	}
	entries := sim.trackedEntries()
	for _, item := range batch {
		meta := &sim.a.pageMeta[item.pid]
		cls := meta.class
		sim.ensureClass(cls)
		idx := sim.trackIdx(item.pid)
		entries[idx].delta -= int(item.count)
		liveAfter := int(meta.liveCount) + entries[idx].delta
		if liveAfter > 0 {
			if sim.curAvailPid[cls] == item.pid {
				sim.curAvailRem[cls] += item.count
			} else {
				sim.freedSlots[cls] += uint32(item.count)
			}
			continue
		}
		entries[idx].emptied = true
		sim.freedPages++
		if sim.curAvailPid[cls] == item.pid {
			next := sim.nextLiveAvail(item.pid)
			sim.curAvailPid[cls] = next
			if next != 0 {
				sim.curAvailRem[cls] = sim.pageAvailRem(next)
			}
		}
		if meta.sharedSlab {
			sim.sharedEmptied++
			if int32(sim.sharedEmptied) == sim.a.sharedSlabPages {
				freeMeta += sim.a.sharedBitmapBytes
			}
		} else {
			freeMeta += int64(len(meta.liveBits)) * 8
			buf := sim.a.pages[item.pid]
			if len(buf) <= smallSpareMaxBytes && len(buf) == classPageBytes[cls][0] && sim.classOpened[cls] == 1 {
				sim.classOpened[cls] = 0
			}
		}
	}
	sim.liveDelta -= freeLive
	return freeLive, freeMeta
}

func (sim *costSim) canReclassifySolePage(oldRef ObjRef, newCls uint8, newSlot int) bool {
	if oldRef.IsLarge() || newCls == LargeClass {
		return false
	}
	sim.ensureClass(newCls)
	if sim.curAvailPid[newCls] != 0 || sim.newPageRem[newCls] > 0 || sim.freedSlots[newCls] > 0 {
		return false
	}
	pid, _ := splitPageRef(oldRef)
	if pid == 0 || int(pid) >= len(sim.a.pages) || sim.isEmptied(pid) {
		return false
	}
	meta := &sim.a.pageMeta[pid]
	if !meta.active || meta.sharedSlab || int(meta.liveCount)+sim.pageDelta(pid) != 1 || sim.a.pageOwnerID(pid) != sim.a.curOwnerID() {
		return false
	}
	return pageCanReclassify(sim.a.pages[pid], meta.liveBits, newCls, sim.classOpened[newCls])
}

func pageCanReclassify(buf []byte, liveBits []uint64, newCls uint8, opened uint8) bool {
	return len(buf) == classPageBytes[newCls][opened] &&
		len(liveBits) == classPageBitWords[newCls][opened] &&
		len(liveBits) == cap(liveBits)
}

// ReplaceCost returns the exact (allocLive, allocMeta, freeLive, freeMeta) for allocating
// all newSizes sequentially and then freeing all distinct non-null oldRefs without mutating
// Arena state. Batches touching up to 8 distinct old slab pages stay stack-allocated (zero
// heap allocations); larger batches spill cleanly to the heap without truncation. Any new
// allocation that lands on an oldRef's slab page keeps that page alive so its liveBits
// metadata is not erroneously credited as freed.
func (a *Arena) ReplaceCost(newSizes []int, oldRefs []ObjRef) (allocLive, allocMeta, freeLive, freeMeta int64, ok bool) {
	if len(oldRefs) == 0 {
		switch len(newSizes) {
		case 0:
			return 0, 0, 0, 0, true
		case 1:
			l, m, good := a.AllocCost(newSizes[0])
			return l, m, 0, 0, good
		case 2:
			s0, s1 := newSizes[0], newSizes[1]
			if s0 > 0 && s0 <= MaxSmallSize && s1 > 0 && s1 <= MaxSmallSize {
				c0, n0 := SizeClassFor(s0)
				c1, n1 := SizeClassFor(s1)
				if c0 != c1 && a.classAvail[c0] != 0 && a.classAvail[c1] != 0 {
					live := int64(n0) + int64(n1)
					if a.allocBytes <= math.MaxInt64-live {
						return live, 0, 0, 0, true
					}
					return 0, 0, 0, 0, false
				}
			}
		}
	} else if len(oldRefs) == 1 {
		switch len(newSizes) {
		case 1:
			s0 := newSizes[0]
			if s0 > 0 && s0 <= MaxSmallSize {
				c0, n0 := SizeClassFor(s0)
				if pid := a.classAvail[c0]; pid != 0 {
					live := int64(n0)
					if a.allocBytes > math.MaxInt64-live {
						return 0, 0, 0, 0, false
					}
					oldRef := oldRefs[0]
					if oldRef == NullRef {
						return live, 0, 0, 0, true
					}
					fLive := int64(a.SlotSize(oldRef))
					var fMeta int64
					if !oldRef.IsLarge() {
						if oldPid, _ := splitPageRef(oldRef); oldPid != pid {
							fMeta = a.freeMetaDelta(oldRef)
						}
					}
					return live, 0, fLive, fMeta, true
				}
			}
		case 2:
			s0, s1 := newSizes[0], newSizes[1]
			if s0 > 0 && s0 <= MaxSmallSize && s1 > 0 && s1 <= MaxSmallSize {
				c0, n0 := SizeClassFor(s0)
				c1, n1 := SizeClassFor(s1)
				if c0 != c1 {
					if pid0, pid1 := a.classAvail[c0], a.classAvail[c1]; pid0 != 0 && pid1 != 0 {
						live := int64(n0) + int64(n1)
						if a.allocBytes > math.MaxInt64-live {
							return 0, 0, 0, 0, false
						}
						oldRef := oldRefs[0]
						if oldRef == NullRef {
							return live, 0, 0, 0, true
						}
						fLive := int64(a.SlotSize(oldRef))
						var fMeta int64
						if !oldRef.IsLarge() {
							if oldPid, _ := splitPageRef(oldRef); oldPid != pid0 && oldPid != pid1 {
								fMeta = a.freeMetaDelta(oldRef)
							}
						}
						return live, 0, fLive, fMeta, true
					}
				}
			} else if s0 > MaxSmallSize && s0 <= MaxAllocSize && s1 > 0 && s1 <= MaxSmallSize {
				oldRef := oldRefs[0]
				if oldRef != NullRef && oldRef.IsLarge() {
					c1, n1 := SizeClassFor(s1)
					if a.classAvail[c1] != 0 {
						l0, m0, ok0 := a.AllocCost(s0)
						if !ok0 || l0 > math.MaxInt64-int64(n1) {
							return 0, 0, 0, 0, false
						}
						live := l0 + int64(n1)
						if a.allocBytes > math.MaxInt64-live {
							return 0, 0, 0, 0, false
						}
						return live, m0, int64(a.SlotSize(oldRef)), 0, true
					}
				}
			}
		}
	}
	var sim costSim
	sim.init(a)
	for _, ref := range oldRefs {
		sim.watchRef(ref)
	}
	allocLive, allocMeta, ok = sim.allocBatch(newSizes)
	if !ok {
		return 0, 0, 0, 0, false
	}
	freeLive, freeMeta = sim.freeBatch(oldRefs)
	return allocLive, allocMeta, freeLive, freeMeta, true
}

// ReplaceThenReallocCost returns the exact step-1 reservation components (s1Total, s1Credit)
// and combined sequential net delta (totalNet) for committing Replace(step1Sizes, step1OldRefs)
// followed by Realloc(reallocRef, reallocSize) (or no step-2 when reallocSize == 0).
// Step-2 evaluates post-step-1 page availability, freed pages, and sole-page reclassification.
func (a *Arena) ReplaceThenReallocCost(step1Sizes []int, step1OldRefs []ObjRef, reallocRef ObjRef, reallocSize int) (s1Total, s1Credit, totalNet int64, ok bool) {
	if reallocSize < 0 || reallocSize > MaxAllocSize {
		return 0, 0, 0, false
	}
	if reallocSize == 0 {
		aL, aM, fL, fM, good := a.ReplaceCost(step1Sizes, step1OldRefs)
		if !good {
			return 0, 0, 0, false
		}
		s1Total = aL + aM
		s1Credit = fL + fM
		return s1Total, s1Credit, s1Total - s1Credit, true
	}
	if len(step1Sizes) == 0 && len(step1OldRefs) == 0 {
		if reallocRef == NullRef {
			l, m, good := a.AllocCost(reallocSize)
			return 0, 0, l + m, good
		}
		l, m, good := a.ReallocCost(reallocRef, reallocSize)
		return 0, 0, l + m, good
	}
	var sim costSim
	sim.init(a)
	for _, ref := range step1OldRefs {
		sim.watchRef(ref)
	}
	if reallocRef != NullRef {
		sim.watchRef(reallocRef)
	}
	s1ALive, s1AMeta, ok := sim.allocBatch(step1Sizes)
	if !ok {
		return 0, 0, 0, false
	}
	s1FLive, s1FMeta := sim.freeBatch(step1OldRefs)
	s1Total = s1ALive + s1AMeta
	s1Credit = s1FLive + s1FMeta
	step1Net := s1Total - s1Credit
	if reallocRef == NullRef {
		s2Sizes := [1]int{reallocSize}
		s2ALive, s2AMeta, good := sim.allocBatch(s2Sizes[:])
		if !good {
			return 0, 0, 0, false
		}
		return s1Total, s1Credit, step1Net + s2ALive + s2AMeta, true
	}
	oldSlot := a.SlotSize(reallocRef)
	newCls, newSlot := SizeClassFor(reallocSize)
	if newSlot == oldSlot {
		return s1Total, s1Credit, step1Net, true
	}
	if reallocRef.IsLarge() && newCls == LargeClass && a.curOwnerID() != 0 && a.largeOwnerID(reallocRef) == a.curOwnerID() {
		return s1Total, s1Credit, step1Net + int64(newSlot) - int64(oldSlot), true
	}
	if sim.canReclassifySolePage(reallocRef, newCls, newSlot) {
		return s1Total, s1Credit, step1Net + int64(newSlot) - int64(oldSlot), true
	}
	s2Sizes := [1]int{reallocSize}
	s2ALive, s2AMeta, good := sim.allocBatch(s2Sizes[:])
	if !good {
		return 0, 0, 0, false
	}
	s2Old := [1]ObjRef{reallocRef}
	s2FLive, s2FMeta := sim.freeBatch(s2Old[:])
	return s1Total, s1Credit, step1Net + (s2ALive + s2AMeta) - (s2FLive + s2FMeta), true
}

func (a *Arena) freeMetaDelta(ref ObjRef) int64 {
	if ref == NullRef || ref.IsLarge() {
		return 0
	}
	pid, _ := splitPageRef(ref)
	if pid == 0 || int(pid) >= len(a.pages) {
		return 0
	}
	meta := &a.pageMeta[pid]
	if !meta.active || meta.liveCount != 1 {
		return 0
	}
	if meta.sharedSlab {
		if a.sharedSlabPages == 1 {
			return a.sharedBitmapBytes
		}
		return 0
	}
	return int64(len(meta.liveBits)) * 8
}

// FreeCredit returns the exact (liveFreed, metaFreed) bytes released by Free(ref).
func (a *Arena) FreeCredit(ref ObjRef) (liveFreed, metaFreed int64) {
	if ref == NullRef {
		return 0, 0
	}
	return int64(a.SlotSize(ref)), a.freeMetaDelta(ref)
}

// ReallocCost returns the exact net (liveDelta, metaDelta) bytes of replacing oldRef
// with a block of newSize bytes (or freeing oldRef when newSize == 0).
func (a *Arena) ReallocCost(oldRef ObjRef, newSize int) (liveDelta, metaDelta int64, ok bool) {
	if newSize < 0 || newSize > MaxAllocSize {
		return 0, 0, false
	}
	if newSize == 0 {
		if oldRef == NullRef {
			return 0, 0, true
		}
		liveFreed, metaFreed := a.FreeCredit(oldRef)
		return -liveFreed, -metaFreed, true
	}
	if oldRef == NullRef {
		return a.AllocCost(newSize)
	}
	oldSlot := a.SlotSize(oldRef)
	newCls, newSlot := SizeClassFor(newSize)
	if newSlot == oldSlot {
		return 0, 0, true
	}
	if oldRef.IsLarge() && newCls == LargeClass && a.curOwnerID() != 0 && a.largeOwnerID(oldRef) == a.curOwnerID() {
		return int64(newSlot) - int64(oldSlot), 0, true
	}
	if _, _, ok := a.canReclassifySolePage(oldRef, newCls, newSlot); ok {
		return int64(newSlot) - int64(oldSlot), 0, true
	}
	allocLive, allocMeta, ok := a.AllocCost(newSize)
	if !ok {
		return 0, 0, false
	}
	freeMeta := a.freeMetaDelta(oldRef)
	return allocLive - int64(oldSlot), allocMeta - freeMeta, true
}

// CanAllocFast reports in O(1) whether size can be satisfied immediately from an
// existing active slab page within the configured limit without metadata growth or GC.
// Returning false does not mean allocation will fail; callers fall back to AllocCost.
func (a *Arena) CanAllocFast(size int) bool {
	if size <= 0 || size > MaxSmallSize || a.limit > 0 {
		return false
	}
	cls, need := SizeClassFor(size)
	if a.classAvail[cls] == 0 {
		return false
	}
	if l := a.ledger; l != nil && l.limit > 0 {
		return int64(need) <= l.limit && l.Used()+l.reserved <= l.limit-int64(need)
	}
	return true
}

func (a *Arena) ensureInit() {
	if len(a.pages) == 0 {
		a.pages = make([][]byte, 1, initPageIndexCap)
		a.pagePtrs = make([]unsafe.Pointer, 1, initPageIndexCap)
		a.pageMeta = make([]pageMeta, 1, initPageIndexCap)
		if a.res != nil {
			a.res.pageOwned = make([]ownedBuf, 1, initPageIndexCap)
		}
	}
	if len(a.largeSpans) == 0 {
		a.largeSpans = make([]largeSpan, 1, initLargeSpanCap)
		if a.res != nil {
			a.res.largeOwned = make([]ownedBuf, 1, initLargeSpanCap)
		}
	}
}

func (a *Arena) growPageTables() {
	newCap := nextIndexCap(cap(a.pages), initPageIndexCap, maxPageID+1)
	newPages := make([][]byte, len(a.pages), newCap)
	copy(newPages, a.pages)
	newPtrs := make([]unsafe.Pointer, len(a.pagePtrs), newCap)
	copy(newPtrs, a.pagePtrs)
	newMeta := make([]pageMeta, len(a.pageMeta), newCap)
	copy(newMeta, a.pageMeta)
	if a.res != nil {
		newOwned := make([]ownedBuf, len(a.res.pageOwned), newCap)
		copy(newOwned, a.res.pageOwned)
		a.res.pageOwned = newOwned
	}
	a.pages = newPages
	a.pagePtrs = newPtrs
	a.pageMeta = newMeta
	a.pageShrink = shrinkHint{}
	a.pageShrinkState = shrinkInactive
}

func (a *Arena) growLargeSpans() {
	newCap := nextIndexCap(cap(a.largeSpans), initLargeSpanCap, int(largeMask)+1)
	newSpans := make([]largeSpan, len(a.largeSpans), newCap)
	copy(newSpans, a.largeSpans)
	if a.res != nil {
		newOwned := make([]ownedBuf, len(a.res.largeOwned), newCap)
		copy(newOwned, a.res.largeOwned)
		a.res.largeOwned = newOwned
	}
	a.largeSpans = newSpans
	a.largeShrink = shrinkHint{}
	a.largeShrinkState = shrinkInactive
}

func (a *Arena) allocRaw(size int, zero bool) (ObjRef, int64, error) {
	cls, need := SizeClassFor(size)
	return a.allocRawClass(cls, need, zero)
}

func (a *Arena) allocRawClass(cls uint8, need int, zero bool) (ObjRef, int64, error) {
	a.ensureInit()
	if a.allocBytes > math.MaxInt64-int64(need) {
		return NullRef, 0, ErrOutOfMemory
	}
	if cls == LargeClass {
		ref, err := a.allocLarge(need)
		if err != nil {
			return NullRef, 0, err
		}
		if zero {
			clear(a.slotBytes(ref))
		}
		return ref, int64(need), nil
	}
	pid := a.classAvail[cls]
	if pid == 0 {
		var err error
		pid, err = a.allocPage(cls)
		if err != nil {
			return NullRef, 0, err
		}
	}
	return a.allocSmallFromPage(pid, cls, need, zero), int64(need), nil
}

func (a *Arena) allocInternal(size int, zero bool) (ObjRef, error) {
	if size <= 0 || size > MaxAllocSize {
		return NullRef, ErrOutOfMemory
	}
	cls, need := SizeClassFor(size)
	return a.allocClass(size, cls, need, zero)
}

func (a *Arena) allocClass(size int, cls uint8, need int, zero bool) (ObjRef, error) {
	// Fast slab-slot path: an active page for cls already exists, so metadata cannot change
	// and allocation cannot fail.
	if cls != LargeClass && a.limit == 0 {
		if pid := a.classAvail[cls]; pid != 0 && a.allocBytes <= math.MaxInt64-int64(need) {
			if l := a.ledger; l == nil {
				return a.allocSmallFromPage(pid, cls, need, zero), nil
			} else if l.limit <= 0 || (int64(need) <= l.limit && l.Used()+l.reserved <= l.limit-int64(need)) {
				ref := a.allocSmallFromPage(pid, cls, need, zero)
				l.addLiveFast(int64(need))
				return ref, nil
			}
		}
	}
	return a.allocInternalSlow(size, cls, need, zero)
}

//go:noinline
func (a *Arena) allocInternalSlow(size int, cls uint8, need int, zero bool) (ObjRef, error) {
	if a.allocBytes > math.MaxInt64-int64(need) {
		return NullRef, ErrOutOfMemory
	}
	if a.limit > 0 && (int64(need) > a.limit || a.allocBytes > a.limit-int64(need)) {
		return NullRef, ErrOutOfMemory
	}
	l := a.ledger
	if l == nil {
		ref, _, err := a.allocRawClass(cls, need, zero)
		return ref, err
	}
	triedGC := false
	for {
		if l.limit <= 0 {
			beforeMeta := a.MetadataBytes()
			ref, liveDelta, err := a.allocRawClass(cls, need, zero)
			if err != nil {
				if !triedGC && l.TryEmergencyGC() {
					triedGC = true
					continue
				}
				return NullRef, err
			}
			l.applyDelta(liveDelta, a.MetadataBytes()-beforeMeta, true)
			return ref, nil
		}
		liveDelta, metaDelta, ok := a.AllocCost(size)
		if !ok {
			return NullRef, ErrOutOfMemory
		}
		totalDelta := liveDelta + metaDelta
		if !l.reserveNoGC(totalDelta) {
			if !triedGC && l.TryEmergencyGC() {
				triedGC = true
				continue
			}
			return NullRef, ErrOutOfMemory
		}
		beforeMeta := a.MetadataBytes()
		ref, actualLive, err := a.allocRawClass(cls, need, zero)
		if err != nil {
			l.cancelReserved(totalDelta)
			if !triedGC && l.TryEmergencyGC() {
				triedGC = true
				continue
			}
			return NullRef, err
		}
		l.commitReserved(totalDelta, actualLive, a.MetadataBytes()-beforeMeta)
		return ref, nil
	}
}

// Alloc allocates at least size bytes (8-byte aligned) in noscan []byte storage.
// Returned memory may contain stale bytes from prior freed allocations; use AllocZeroed
// or AllocGC when zero-initialized memory is required.
func (a *Arena) Alloc(size int) (ObjRef, error) {
	return a.allocInternal(size, false)
}

// AllocZeroed allocates at least size bytes (8-byte aligned) and zeroes all allocated class bytes.
func (a *Arena) AllocZeroed(size int) (ObjRef, error) {
	return a.allocInternal(size, true)
}

// AllocInTx allocates at least size bytes inside an active ReserveTx, drawing budget
// from the transaction's reservation and replacement credit.
func (a *Arena) AllocInTx(tx *ReserveTx, size int, zero bool) (ObjRef, error) {
	if tx == nil || !tx.active || a.ledger == nil {
		return a.allocInternal(size, zero)
	}
	if size <= 0 || size > MaxAllocSize {
		return NullRef, ErrOutOfMemory
	}
	cls, need := SizeClassFor(size)
	if a.limit > 0 && (int64(need) > a.limit || a.allocBytes > a.limit-int64(need)) {
		return NullRef, ErrOutOfMemory
	}
	l := a.ledger
	if l.limit <= 0 {
		beforeMeta := a.MetadataBytes()
		ref, liveDelta, err := a.allocRawClass(cls, need, zero)
		if err != nil {
			return NullRef, err
		}
		l.applyDelta(liveDelta, a.MetadataBytes()-beforeMeta, true)
		return ref, nil
	}
	// Fast slab-slot path: active page exists so metadata cannot change and budget
	// is already covered by tx.reserved + tx.credit.
	if cls != LargeClass && a.limit == 0 {
		if pid := a.classAvail[cls]; pid != 0 && a.allocBytes <= math.MaxInt64-int64(need) {
			need64 := int64(need)
			if tx.reserved+tx.credit >= need64 {
				l.consumeTxCovered(tx, need64)
				ref := a.allocSmallFromPage(pid, cls, need, zero)
				l.addLiveFast(need64)
				return ref, nil
			}
		}
	}
	liveDelta, metaDelta, ok := a.AllocCost(size)
	if !ok {
		return NullRef, ErrOutOfMemory
	}
	totalDelta := liveDelta + metaDelta
	_, fromExtra, ok := l.consumeTxForAlloc(tx, totalDelta)
	if !ok {
		return NullRef, ErrOutOfMemory
	}
	beforeMeta := a.MetadataBytes()
	ref, actualLive, err := a.allocRawClass(cls, need, zero)
	if err != nil {
		l.cancelReserved(fromExtra)
		return NullRef, err
	}
	l.commitReserved(fromExtra, actualLive, a.MetadataBytes()-beforeMeta)
	return ref, nil
}

// OwnsStringData reports whether s's backing bytes reside within an active slab page or
// large span of this Arena. Called only on the rare allocation-pressure slow path before
// emergency GC so Go-heap strings are never unnecessarily copied.
func (a *Arena) OwnsStringData(s string) bool {
	if len(s) == 0 {
		return false
	}
	p := uintptr(unsafe.Pointer(unsafe.StringData(s)))
	for pid := 1; pid < len(a.pages); pid++ {
		buf := a.pages[pid]
		if len(buf) == 0 {
			continue
		}
		base := uintptr(a.pagePtrs[pid])
		if p >= base && p-base < uintptr(len(buf)) {
			return true
		}
	}
	for idx := 1; idx < len(a.largeSpans); idx++ {
		span := &a.largeSpans[idx]
		if span.base == nil {
			continue
		}
		base := uintptr(unsafe.Pointer(span.base))
		if p >= base && p-base < uintptr(span.size) {
			return true
		}
	}
	return false
}

// Realloc replaces oldRef with a block of at least newSize bytes (matching luaM_realloc_).
// Up to oldUsed bytes (or the full old slot if oldUsed < 0) are copied into the new block;
// when zeroTail is true, bytes past the copied prefix are zeroed.
// On failure, oldRef is untouched, no reservation or metadata is leaked, and ErrOutOfMemory is returned.
// When newSize == 0, oldRef is freed and (NullRef, nil) is returned.
func (a *Arena) Realloc(oldRef ObjRef, oldUsed, newSize int, zeroTail bool) (ObjRef, error) {
	return a.reallocInternal(nil, oldRef, oldUsed, newSize, zeroTail)
}

// ReallocInTx replaces oldRef inside a dedicated pre-verified ReserveTx (credit == 0,
// reserved == max(ReallocCost, 0)), consuming and closing tx without re-running ReallocCost
// or triggering emergency GC. Falls back to Realloc when tx is nil or inactive.
func (a *Arena) ReallocInTx(tx *ReserveTx, oldRef ObjRef, oldUsed, newSize int, zeroTail bool) (ObjRef, error) {
	return a.reallocInternal(tx, oldRef, oldUsed, newSize, zeroTail)
}

func (a *Arena) reallocInternal(tx *ReserveTx, oldRef ObjRef, oldUsed, newSize int, zeroTail bool) (ObjRef, error) {
	if newSize < 0 || newSize > MaxAllocSize {
		return NullRef, ErrOutOfMemory
	}
	if newSize == 0 {
		if oldRef != NullRef {
			a.Free(oldRef)
		}
		return NullRef, nil
	}
	if oldRef == NullRef {
		return a.AllocInTx(tx, newSize, zeroTail)
	}
	oldSlot := a.SlotSize(oldRef)
	newCls, newSlot := SizeClassFor(newSize)
	if newSlot == oldSlot {
		if zeroTail {
			keep := oldSlot
			if oldUsed >= 0 && oldUsed < keep {
				keep = oldUsed
			}
			if keep < oldSlot {
				clear(a.slotBytes(oldRef)[keep:])
			}
		}
		return oldRef, nil
	}
	copyN := min(oldSlot, newSlot)
	if oldUsed >= 0 && oldUsed < copyN {
		copyN = oldUsed
	}
	preReserved := tx != nil && tx.active && tx.credit == 0 && a.ledger != nil
	// Fast slab-to-slab path (unlimited or pre-reserved): newCls already has an active page
	// or oldRef is a sole reclassifiable page, so no GC or ReallocCost recomputation is needed.
	if !oldRef.IsLarge() && newCls != LargeClass && a.limit == 0 && (preReserved || a.ledger == nil || a.ledger.limit <= 0) {
		if newPid := a.classAvail[newCls]; newPid != 0 {
			oldPid, oldWordOff := splitPageRef(oldRef)
			oldMeta := &a.pageMeta[oldPid]
			netLive := int64(newSlot) - int64(oldSlot)
			if netLive <= 0 || a.allocBytes <= math.MaxInt64-netLive {
				var resBytes int64
				if preReserved {
					resBytes = tx.reserved
					tx.reserved = 0
					tx.active = false
				}
				newRef := a.allocSmallFromPage(newPid, newCls, newSlot, false)
				_, newWordOff := splitPageRef(newRef)
				newOff := int(newWordOff) << AlignShift
				dst := a.pages[newPid][newOff : newOff+newSlot]
				if copyN > 0 {
					oldOff := int(oldWordOff) << AlignShift
					copy(dst[:copyN], a.pages[oldPid][oldOff:oldOff+copyN])
				}
				if zeroTail && copyN < newSlot {
					clear(dst[copyN:])
				}
				if oldMeta.liveCount > 1 {
					a.clearSlabSlot(oldWordOff, oldMeta)
					a.pushFreeSlabSlot(oldRef, oldPid, oldWordOff, oldMeta)
					if a.ledger != nil {
						if resBytes > 0 {
							a.ledger.commitReserved(resBytes, netLive, 0)
						} else {
							a.ledger.adjustLiveFast(netLive)
						}
					}
				} else {
					_, metaFreed := a.freeRaw(oldRef)
					if a.ledger != nil {
						if resBytes > 0 {
							a.ledger.commitReserved(resBytes, netLive, -metaFreed)
						} else {
							a.ledger.applyDelta(netLive, -metaFreed, true)
						}
					}
				}
				return newRef, nil
			}
		} else if pid, oldWordOff, ok := a.canReclassifySolePage(oldRef, newCls, newSlot); ok {
			netLive := int64(newSlot) - int64(oldSlot)
			if netLive <= 0 || a.allocBytes <= math.MaxInt64-netLive {
				var resBytes int64
				if preReserved {
					resBytes = tx.reserved
					tx.reserved = 0
					tx.active = false
				}
				newRef := a.reclassifySolePage(pid, oldWordOff, oldSlot, newCls, newSlot, copyN, zeroTail)
				if a.ledger != nil {
					if resBytes > 0 {
						a.ledger.commitReserved(resBytes, netLive, 0)
					} else {
						a.ledger.adjustLiveFast(netLive)
					}
				}
				return newRef, nil
			}
		}
	}
	return a.reallocSlow(tx, oldRef, oldSlot, newCls, newSize, newSlot, copyN, zeroTail)
}

// canReclassifySolePage reports whether oldRef is the sole live slot on a standalone
// slab page that can be reclassified in-place to newCls without allocating a new page
// or changing its liveBits storage or billed metadata size.
func (a *Arena) canReclassifySolePage(oldRef ObjRef, newCls uint8, newSlot int) (uint32, uint16, bool) {
	if oldRef.IsLarge() || newCls == LargeClass || a.classAvail[newCls] != 0 {
		return 0, 0, false
	}
	pid, wordOff := splitPageRef(oldRef)
	if pid == 0 || int(pid) >= len(a.pages) {
		return 0, 0, false
	}
	meta := &a.pageMeta[pid]
	if !meta.active || meta.sharedSlab || meta.liveCount != 1 || a.pageOwnerID(pid) != a.curOwnerID() {
		return 0, 0, false
	}
	if !pageCanReclassify(a.pages[pid], meta.liveBits, newCls, a.classOpened[newCls]) {
		return 0, 0, false
	}
	return pid, wordOff, true
}

func (a *Arena) reclassifySolePage(pid uint32, oldWordOff uint16, oldSlot int, newCls uint8, newSlot, copyN int, zeroTail bool) ObjRef {
	meta := &a.pageMeta[pid]
	buf := a.pages[pid]
	oldCls := meta.class
	if oldWordOff != 0 && copyN > 0 {
		oldOff := int(oldWordOff) << AlignShift
		copy(buf[:copyN], buf[oldOff:oldOff+copyN])
	}
	if zeroTail && copyN < newSlot {
		clear(buf[copyN:newSlot])
	}
	a.unlinkAvail(pid)
	cw := classWords[newCls]
	capWords := uint16(len(buf) >> AlignShift)
	slots := slotIndex(capWords, newCls)
	meta.class = newCls
	meta.bumpOff = cw
	meta.capWords = capWords
	meta.freeHead = 0
	if len(meta.liveBits) == 2 {
		meta.liveBits[0] = 1
		meta.liveBits[1] = 0
	} else {
		clear(meta.liveBits)
		meta.liveBits[0] = 1
	}
	if len(buf) <= smallSpareMaxBytes && len(buf) == classPageBytes[oldCls][0] && a.classOpened[oldCls] == 1 {
		a.classOpened[oldCls] = 0
	}
	if a.classOpened[newCls] < maxClassOpened {
		a.classOpened[newCls]++
	}
	if slots > 1 {
		a.linkAvail(pid)
	}
	a.allocBytes += int64(newSlot) - int64(oldSlot)
	return makePageRef(pid, 0)
}

func (a *Arena) reallocLargeSameResource(oldRef ObjRef, oldSlot, newSlot, copyN int, zeroTail bool) error {
	idx := largeRefIndex(oldRef)
	owned := a.res.largeOwned[idx]
	res := a.res.slots[owned.ownerID].res
	newOrigBuf, err := a.callResRealloc(res, owned.buf, newSlot)
	if err != nil {
		return err
	}
	newBuf := newOrigBuf[:newSlot]
	if zeroTail && copyN < newSlot {
		clear(newBuf[copyN:newSlot])
	}
	a.largeSpans[idx].base = unsafe.SliceData(newBuf)
	a.largeSpans[idx].size = newSlot
	a.res.largeOwned[idx].buf = newOrigBuf
	a.allocBytes += int64(newSlot) - int64(oldSlot)
	return nil
}

//go:noinline
func (a *Arena) reallocSlow(tx *ReserveTx, oldRef ObjRef, oldSlot int, newCls uint8, newSize, newSlot, copyN int, zeroTail bool) (ObjRef, error) {
	netLive := int64(newSlot) - int64(oldSlot)
	if netLive > 0 && a.allocBytes > math.MaxInt64-netLive {
		return NullRef, ErrOutOfMemory
	}
	if a.limit > 0 && netLive > 0 && (netLive > a.limit || a.allocBytes > a.limit-netLive) {
		return NullRef, ErrOutOfMemory
	}
	l := a.ledger
	preReserved := tx != nil && tx.active && tx.credit == 0 && l != nil
	var resBytes int64
	if preReserved {
		resBytes = tx.reserved
		tx.reserved = 0
		tx.active = false
	}
	triedGC := false
	for {
		if !preReserved && l != nil && l.limit > 0 {
			liveDelta, metaDelta, ok := a.ReallocCost(oldRef, newSize)
			if !ok {
				return NullRef, ErrOutOfMemory
			}
			netDelta := liveDelta + metaDelta
			if !l.CanFitRealloc(netDelta) {
				if !triedGC && l.TryEmergencyGC() {
					triedGC = true
					continue
				}
				return NullRef, ErrOutOfMemory
			}
			if netDelta > 0 {
				if !l.reserveNoGC(netDelta) {
					return NullRef, ErrOutOfMemory
				}
				resBytes = netDelta
			}
		}
		if pid, oldWordOff, ok := a.canReclassifySolePage(oldRef, newCls, newSlot); ok {
			newRef := a.reclassifySolePage(pid, oldWordOff, oldSlot, newCls, newSlot, copyN, zeroTail)
			if l != nil {
				if resBytes > 0 {
					l.commitReserved(resBytes, netLive, 0)
				} else {
					l.applyDelta(netLive, 0, true)
				}
			}
			return newRef, nil
		}
		if oldRef.IsLarge() && newCls == LargeClass && a.curOwnerID() != 0 && a.largeOwnerID(oldRef) == a.curOwnerID() {
			if err := a.reallocLargeSameResource(oldRef, oldSlot, newSlot, copyN, zeroTail); err != nil {
				if l != nil && resBytes > 0 {
					l.cancelReserved(resBytes)
					resBytes = 0
				}
				if !preReserved && !triedGC && l != nil && l.TryEmergencyGC() {
					triedGC = true
					continue
				}
				return NullRef, err
			}
			if l != nil {
				if resBytes > 0 {
					l.commitReserved(resBytes, netLive, 0)
				} else {
					l.applyDelta(netLive, 0, true)
				}
			}
			return oldRef, nil
		}
		beforeMeta := a.MetadataBytes()
		newRef, newLive, err := a.allocRawClass(newCls, newSlot, false)
		if err != nil {
			if l != nil && resBytes > 0 {
				l.cancelReserved(resBytes)
				resBytes = 0
			}
			if !preReserved && !triedGC && l != nil && l.TryEmergencyGC() {
				triedGC = true
				continue
			}
			return NullRef, err
		}
		dst := a.slotBytes(newRef)
		if copyN > 0 {
			copy(dst[:copyN], a.slotBytes(oldRef)[:copyN])
		}
		if zeroTail && copyN < len(dst) {
			clear(dst[copyN:])
		}
		oldLive, _ := a.freeRaw(oldRef)
		if l != nil {
			if resBytes > 0 {
				l.commitReserved(resBytes, newLive-oldLive, a.MetadataBytes()-beforeMeta)
			} else {
				l.applyDelta(newLive-oldLive, a.MetadataBytes()-beforeMeta, true)
			}
		}
		return newRef, nil
	}
}

// AllocGCInTx allocates a zeroed GC-managed arena object inside an active ReserveTx
// (falling back to AllocZeroed when tx is nil or inactive) and initializes its GCHeader.
func (a *Arena) AllocGCInTx(tx *ReserveTx, size int, kind uint8, currentWhite uint8) (ObjRef, error) {
	if size < int(unsafe.Sizeof(GCHeader{})) {
		return NullRef, ErrOutOfMemory
	}
	ref, err := a.AllocInTx(tx, size, true)
	if err != nil {
		return NullRef, err
	}
	cls, _ := SizeClassFor(size)
	white := currentWhite & MarkWhiteBits
	if white == 0 {
		white = MarkWhite0
	}
	hdr := a.Header(ref)
	hdr.Kind = kind
	hdr.Class = cls
	hdr.Mark = white | (AgeNew << AgeShift)
	return ref, nil
}

func (a *Arena) allocLarge(alignedSize int) (ObjRef, error) {
	if a.freeLarge == 0 && uint64(len(a.largeSpans)) > uint64(largeMask) {
		return NullRef, ErrOutOfMemory
	}
	origBuf, ownerID, err := a.allocFromCurrentResource(alignedSize)
	if err != nil {
		return NullRef, err
	}
	idx := a.freeLarge
	if idx != 0 {
		a.freeLarge = a.largeSpans[idx].nextFree
	} else {
		if len(a.largeSpans) == cap(a.largeSpans) {
			a.growLargeSpans()
		}
		idx = uint32(len(a.largeSpans))
		a.largeSpans = append(a.largeSpans, largeSpan{})
		if a.res != nil {
			a.res.largeOwned = append(a.res.largeOwned, ownedBuf{})
		}
	}
	a.largeSpans[idx] = largeSpan{base: unsafe.SliceData(origBuf), size: alignedSize}
	a.setLargeOwned(idx, origBuf, ownerID)
	a.allocBytes += int64(alignedSize)
	a.liveObjects++
	a.activeLarge++
	if int(a.activeLarge) == cap(a.largeSpans)>>2 {
		a.largeShrinkState = shrinkInactive
	}
	return makeLargeRef(idx), nil
}

func (a *Arena) allocSmallFromPage(pid uint32, cls uint8, need int, zero bool) ObjRef {
	meta := &a.pageMeta[pid]
	page := a.pages[pid]
	var ref ObjRef
	var wordOff uint16
	var byteOff int
	if meta.freeHead != NullRef {
		ref = meta.freeHead
		_, wordOff = splitPageRef(ref)
		byteOff = int(wordOff) << AlignShift
		meta.freeHead = *(*ObjRef)(unsafe.Add(a.pagePtrs[pid], uintptr(byteOff)))
	} else {
		wordOff = meta.bumpOff
		meta.bumpOff += classWords[cls]
		byteOff = int(wordOff) << AlignShift
		ref = makePageRef(pid, wordOff)
	}
	if zero {
		clear(page[byteOff : byteOff+need])
	}
	slotIdx := uint(slotIndex(wordOff, cls))
	meta.liveBits[slotIdx>>6] |= 1 << (slotIdx & 63)
	meta.liveCount++
	a.allocBytes += int64(need)
	a.liveObjects++

	// Unlink from classAvail once the page has neither free slots nor bump room left.
	if meta.freeHead == NullRef && uint32(meta.bumpOff)+uint32(classWords[cls]) > uint32(meta.capWords) {
		a.unlinkAvail(pid)
	}
	return ref
}

func (a *Arena) allocPage(cls uint8) (uint32, error) {
	pid := a.freePage
	if pid == 0 && len(a.pages) > maxPageID {
		return 0, ErrOutOfMemory
	}
	opened := a.classOpened[cls]
	pageBytes := classPageBytes[cls][opened]
	bitWords := classPageBitWords[cls][opened]
	var origBuf []byte
	var buf []byte
	var liveBits []uint64
	var ownerID uint32
	if a.curOwnerID() == 0 {
		if pageBytes == PageSize && len(a.sparePage) == PageSize {
			buf = a.sparePage
			a.sparePage = nil
		} else if pageBytes <= smallSpareMaxBytes {
			pick := -1
			for i := range a.spareSmall {
				if len(a.spareSmall[i].buf) == pageBytes {
					pick = i
					if len(a.spareSmall[i].bits) == bitWords && cap(a.spareSmall[i].bits) == bitWords {
						break
					}
				}
			}
			if pick >= 0 {
				buf = a.spareSmall[pick].buf
				bits := a.spareSmall[pick].bits
				a.spareSmall[pick] = smallSpare{}
				if len(bits) == bitWords && cap(bits) == bitWords {
					// Bits returned to spareSmall came from liveCount == 0 pages and are already zeroed.
					liveBits = bits
				}
			}
		}
		if buf == nil {
			buf = make([]byte, pageBytes)
			if uintptr(unsafe.Pointer(unsafe.SliceData(buf)))%Align != 0 {
				panic("arena: slab page not 8-byte aligned")
			}
		}
	} else {
		var err error
		origBuf, ownerID, err = a.allocFromCurrentResource(pageBytes)
		if err != nil {
			return 0, err
		}
		buf = origBuf[:pageBytes]
	}
	if liveBits == nil {
		liveBits = make([]uint64, bitWords)
	}
	if opened < maxClassOpened {
		a.classOpened[cls] = opened + 1
	}
	basePtr := unsafe.Pointer(unsafe.SliceData(buf))
	if pid != 0 {
		meta := &a.pageMeta[pid]
		a.freePage = meta.nextAvail
		a.pages[pid] = buf
		a.pagePtrs[pid] = basePtr
		meta.liveBits = liveBits
		meta.freeHead = 0
		meta.prevAvail = 0
		meta.nextAvail = 0
		meta.bumpOff = 0
		meta.capWords = uint16(len(buf) >> AlignShift)
		meta.liveCount = 0
		meta.class = cls
		meta.inAvail = false
		meta.active = true
		meta.sharedSlab = false
	} else {
		if len(a.pages) == cap(a.pages) {
			a.growPageTables()
		}
		pid = uint32(len(a.pages))
		a.pages = append(a.pages, buf)
		a.pagePtrs = append(a.pagePtrs, basePtr)
		a.pageMeta = append(a.pageMeta, pageMeta{
			liveBits: liveBits,
			capWords: uint16(len(buf) >> AlignShift),
			class:    cls,
			active:   true,
		})
		if a.res != nil {
			a.res.pageOwned = append(a.res.pageOwned, ownedBuf{})
		}
	}
	a.setPageOwned(pid, origBuf, ownerID)
	a.activePages++
	if int(a.activePages) == cap(a.pages)>>2 {
		a.pageShrinkState = shrinkInactive
	}
	a.backingSlabBytes += int64(len(buf))
	a.bitmapBytes += int64(bitWords) * 8
	a.linkAvail(pid)
	return pid, nil
}

func (a *Arena) linkAvail(pid uint32) {
	meta := &a.pageMeta[pid]
	if meta.inAvail {
		return
	}
	cls := meta.class
	head := a.classAvail[cls]
	meta.prevAvail = 0
	meta.nextAvail = head
	if head != 0 {
		a.pageMeta[head].prevAvail = pid
	}
	a.classAvail[cls] = pid
	meta.inAvail = true
}

func (a *Arena) unlinkAvail(pid uint32) {
	meta := &a.pageMeta[pid]
	if !meta.inAvail {
		return
	}
	cls := meta.class
	if meta.prevAvail != 0 {
		a.pageMeta[meta.prevAvail].nextAvail = meta.nextAvail
	} else {
		a.classAvail[cls] = meta.nextAvail
	}
	if meta.nextAvail != 0 {
		a.pageMeta[meta.nextAvail].prevAvail = meta.prevAvail
	}
	meta.prevAvail = 0
	meta.nextAvail = 0
	meta.inAvail = false
}

// Free returns ref to the Arena. Freeing NullRef is a no-op.
// When the last live slot in a 64 KiB page is freed, the entire page is reclaimed
// (keeping at most one spare page to avoid boundary thrashing) and its []byte span
// is returned to Go. Freeing a large span immediately releases its []byte back to Go.
func (a *Arena) Free(ref ObjRef) {
	if ref == NullRef {
		return
	}
	liveFreed, metaFreed := a.freeRaw(ref)
	if l := a.ledger; l != nil {
		if metaFreed == 0 {
			l.subLiveFast(liveFreed)
		} else {
			l.applyDelta(-liveFreed, -metaFreed, true)
		}
	}
}

// AllocScratch allocates a transient noscan slab slot (size <= MaxSmallSize) directly
// from the Arena's per-VM slab free lists without modifying live GC bytes in the ledger
// (callers account temporary memory separately and must release via FreeScratch).
func (a *Arena) AllocScratch(size int) (ObjRef, []byte, error) {
	if size <= 0 || size > MaxSmallSize {
		return NullRef, nil, ErrOutOfMemory
	}
	cls, need := SizeClassFor(size)
	if a.limit == 0 {
		if pid := a.classAvail[cls]; pid != 0 && a.allocBytes <= math.MaxInt64-int64(need) {
			ref := a.allocSmallFromPage(pid, cls, need, false)
			return ref, a.Bytes(ref, need), nil
		}
	}
	beforeMeta := a.MetadataBytes()
	ref, _, err := a.allocRawClass(cls, need, false)
	if err != nil {
		return NullRef, nil, err
	}
	if l := a.ledger; l != nil {
		if metaDelta := a.MetadataBytes() - beforeMeta; metaDelta != 0 {
			l.applyDelta(0, metaDelta, false)
		}
	}
	return ref, a.Bytes(ref, need), nil
}

// FreeScratch releases a transient slot obtained from AllocScratch back to its slab
// free list without modifying live GC bytes in the ledger.
func (a *Arena) FreeScratch(ref ObjRef) {
	if ref == NullRef {
		return
	}
	_, metaFreed := a.freeRaw(ref)
	if l := a.ledger; l != nil && metaFreed != 0 {
		l.applyDelta(0, -metaFreed, false)
	}
}

func (a *Arena) freeRaw(ref ObjRef) (liveFreed, metaFreed int64) {
	if ref == NullRef {
		return 0, 0
	}
	if ref.IsLarge() {
		idx := largeRefIndex(ref)
		if idx == 0 || int(idx) >= len(a.largeSpans) {
			panic("arena: Free invalid large ref")
		}
		span := &a.largeSpans[idx]
		if span.base == nil {
			panic("arena: double-free of large span")
		}
		liveFreed = int64(span.size)
		owned := a.takeLargeOwned(idx)
		a.allocBytes -= liveFreed
		*span = largeSpan{nextFree: a.freeLarge}
		a.freeLarge = idx
		a.liveObjects--
		a.activeLarge--
		a.largeShrinkState = a.largeShrink.onFree(a.largeShrinkState, idx, int(a.activeLarge), cap(a.largeSpans), initLargeSpanCap)
		droppedMeta := a.freeOwnedBuf(owned)
		return liveFreed, droppedMeta
	}
	pid, wordOff := splitPageRef(ref)
	if pid == 0 || int(pid) >= len(a.pages) {
		panic("arena: Free invalid page ref")
	}
	meta := &a.pageMeta[pid]
	if !meta.active || meta.liveCount == 0 {
		panic("arena: Free on inactive or empty page")
	}
	liveFreed = a.clearSlabSlot(wordOff, meta)
	if meta.liveCount > 0 {
		a.pushFreeSlabSlot(ref, pid, wordOff, meta)
		return liveFreed, 0
	}

	a.unlinkAvail(pid)
	buf := a.pages[pid]
	shared := meta.sharedSlab
	cls := meta.class
	oldBits := meta.liveBits
	freedBits := int64(len(oldBits)) * 8
	a.pages[pid] = nil
	a.pagePtrs[pid] = nil
	meta.liveBits = nil
	meta.freeHead = 0
	meta.prevAvail = 0
	meta.nextAvail = a.freePage
	meta.bumpOff = 0
	meta.capWords = 0
	meta.liveCount = 0
	meta.class = 0
	meta.inAvail = false
	meta.active = false
	meta.sharedSlab = false
	a.freePage = pid
	a.activePages--
	a.pageShrinkState = a.pageShrink.onFree(a.pageShrinkState, pid, int(a.activePages), cap(a.pages), initPageIndexCap)
	if shared {
		a.sharedSlabPages--
		if a.sharedSlabPages == 0 {
			metaFreed = a.sharedBitmapBytes
			a.sharedSlabBytes = 0
			a.sharedBitmapBytes = 0
			if a.res != nil && a.res.sharedSlabOwned.ownerID != 0 {
				owned := a.res.sharedSlabOwned
				a.res.sharedSlabOwned = ownedBuf{}
				metaFreed += a.freeOwnedBuf(owned)
			}
		}
		if a.activePages == 0 {
			a.spareSmall = [2]smallSpare{}
		}
	} else {
		owned := a.takePageOwned(pid)
		metaFreed = freedBits
		a.bitmapBytes -= freedBits
		a.backingSlabBytes -= int64(len(buf))
		isInitialSmall := len(buf) <= smallSpareMaxBytes && len(buf) == classPageBytes[cls][0]
		if isInitialSmall && a.classOpened[cls] == 1 && owned.ownerID == a.curOwnerID() {
			a.classOpened[cls] = 0
		}
		if owned.ownerID != 0 {
			metaFreed += a.freeOwnedBuf(owned)
		} else if a.curOwnerID() == 0 {
			if a.activePages == 0 {
				a.spareSmall = [2]smallSpare{}
				if a.sparePage == nil && len(buf) == PageSize {
					a.sparePage = buf
				}
			} else if len(buf) == PageSize {
				if a.sparePage == nil {
					a.sparePage = buf
				}
			} else if isInitialSmall {
				var spareBits []uint64
				if len(oldBits) == smallSpareBitWords && cap(oldBits) == smallSpareBitWords {
					spareBits = oldBits
				}
				placed := false
				for i := range a.spareSmall {
					if a.spareSmall[i].buf == nil {
						a.spareSmall[i] = smallSpare{buf: buf, bits: spareBits}
						placed = true
						break
					}
				}
				if !placed {
					a.spareSmall[0] = a.spareSmall[1]
					a.spareSmall[1] = smallSpare{buf: buf, bits: spareBits}
				}
			}
		}
	}
	return liveFreed, metaFreed
}

func (a *Arena) clearSlabSlot(wordOff uint16, meta *pageMeta) int64 {
	cls := meta.class
	cw := classWords[cls]
	slotIdx := slotIndex(wordOff, cls)
	bitMask := uint64(1) << (slotIdx & 63)
	if wordOff >= meta.bumpOff || slotIdx*cw != wordOff || meta.liveBits[slotIdx>>6]&bitMask == 0 {
		panic("arena: invalid or double-free slab slot")
	}
	meta.liveBits[slotIdx>>6] &^= bitMask
	meta.liveCount--
	liveFreed := int64(cw) << AlignShift
	a.allocBytes -= liveFreed
	a.liveObjects--
	return liveFreed
}

func (a *Arena) pushFreeSlabSlot(ref ObjRef, pid uint32, wordOff uint16, meta *pageMeta) {
	*(*ObjRef)(unsafe.Add(a.pagePtrs[pid], uintptr(wordOff)<<AlignShift)) = meta.freeHead
	meta.freeHead = ref
	if !meta.inAvail && a.pageOwnerID(pid) == a.curOwnerID() {
		a.linkAvail(pid)
	}
}

// IsLive reports whether ref currently refers to a live (allocated, not freed) arena slot.
func (a *Arena) IsLive(ref ObjRef) bool {
	if ref == NullRef {
		return false
	}
	if ref.IsLarge() {
		idx := largeRefIndex(ref)
		return idx != 0 && int(idx) < len(a.largeSpans) && a.largeSpans[idx].base != nil
	}
	pid, wordOff := splitPageRef(ref)
	if pid == 0 || int(pid) >= len(a.pages) {
		return false
	}
	meta := &a.pageMeta[pid]
	if !meta.active || wordOff >= meta.bumpOff {
		return false
	}
	cls := meta.class
	slotIdx := slotIndex(wordOff, cls)
	if slotIdx*classWords[cls] != wordOff {
		return false
	}
	return meta.liveBits[slotIdx>>6]&(uint64(1)<<(slotIdx&63)) != 0
}

// SlotSize returns the exact allocated byte capacity of ref (0 if ref is NullRef or inactive).
func (a *Arena) SlotSize(ref ObjRef) int {
	if ref == NullRef {
		return 0
	}
	if ref.IsLarge() {
		idx := largeRefIndex(ref)
		if idx == 0 || int(idx) >= len(a.largeSpans) || a.largeSpans[idx].base == nil {
			return 0
		}
		return a.largeSpans[idx].size
	}
	pid, _ := splitPageRef(ref)
	if pid == 0 || int(pid) >= len(a.pages) || !a.pageMeta[pid].active {
		return 0
	}
	return int(classSizes[a.pageMeta[pid].class])
}

func (a *Arena) slotBytes(ref ObjRef) []byte {
	if ref.IsLarge() {
		return a.largeSpans[largeRefIndex(ref)].bytes()
	}
	pid, wordOff := splitPageRef(ref)
	byteOff := int(wordOff) << AlignShift
	sz := int(classSizes[a.pageMeta[pid].class])
	return a.pages[pid][byteOff : byteOff+sz]
}

// Bytes returns a slice of length n backed directly by ref's noscan []byte storage.
// Panics if ref is invalid or n exceeds the slot size.
func (a *Arena) Bytes(ref ObjRef, n int) []byte {
	if ref == NullRef || n < 0 {
		panic("arena: invalid Bytes access")
	}
	if ref.IsLarge() {
		idx := largeRefIndex(ref)
		if idx == 0 || int(idx) >= len(a.largeSpans) || a.largeSpans[idx].base == nil {
			panic("arena: invalid large Bytes ref")
		}
		buf := a.largeSpans[idx].bytes()
		if n > len(buf) {
			panic("arena: Bytes length exceeds large span size")
		}
		return buf[:n:n]
	}
	pid, wordOff := splitPageRef(ref)
	if pid == 0 || int(pid) >= len(a.pages) || !a.pageMeta[pid].active {
		panic("arena: invalid slab Bytes ref")
	}
	byteOff := int(wordOff) << AlignShift
	if n > int(classSizes[a.pageMeta[pid].class]) || byteOff+n > len(a.pages[pid]) {
		panic("arena: Bytes length exceeds slot size")
	}
	return a.pages[pid][byteOff : byteOff+n : byteOff+n]
}

// Ptr returns an 8-byte-aligned unsafe.Pointer to the start of ref's noscan storage.
// Safe under -d=checkptr=2 when cast to any pointer-free struct T with alignof(T) <= 8
// and sizeof(T) <= SlotSize(ref).
func (a *Arena) Ptr(ref ObjRef) unsafe.Pointer {
	if ref == NullRef {
		return nil
	}
	if ref.IsLarge() {
		idx := largeRefIndex(ref)
		if idx == 0 || int(idx) >= len(a.largeSpans) || a.largeSpans[idx].base == nil {
			panic("arena: invalid large Ptr ref")
		}
		return unsafe.Pointer(a.largeSpans[idx].base)
	}
	pid, wordOff := splitPageRef(ref)
	if pid == 0 || int(pid) >= len(a.pages) || !a.pageMeta[pid].active {
		panic("arena: invalid slab Ptr ref")
	}
	byteOff := uintptr(wordOff) << AlignShift
	return unsafe.Add(a.pagePtrs[pid], byteOff)
}

// PagePtrs returns the backing slab page base pointer table for hot-loop caching.
// Callers caching the returned slice header must reload it after any allocation that may
// append a new slab page, after ShrinkIndex/CompactSnapshot, or after Close.
func (a *Arena) PagePtrs() []unsafe.Pointer {
	return a.pagePtrs
}

// LargeSpans returns the backing large-span table for hot-loop dereferencing.
// Callers caching the returned slice header must reload it after any allocation that may
// append a new large span, after ShrinkIndex/CompactSnapshot, or after Close.
func (a *Arena) LargeSpans() []largeSpan {
	return a.largeSpans
}

// PtrInPages resolves a live non-large slab ObjRef directly against a cached PagePtrs slice.
// Caller must guarantee ref != NullRef, !ref.IsLarge(), and that ref addresses a live slab slot.
func PtrInPages(pagePtrs []unsafe.Pointer, ref ObjRef) unsafe.Pointer {
	return unsafe.Add(pagePtrs[ref>>WordBits], uintptr(ref&WordMask)<<AlignShift)
}

// PtrSmall resolves a live non-large slab ObjRef without large-span branching or pageMeta
// validation. Returns nil for NullRef. Caller must guarantee !ref.IsLarge() and that ref
// addresses a live slab slot; passing a large ref panics on the pagePtrs bounds check.
func (a *Arena) PtrSmall(ref ObjRef) unsafe.Pointer {
	if ref == NullRef {
		return nil
	}
	return unsafe.Add(a.pagePtrs[ref>>WordBits], uintptr(ref&WordMask)<<AlignShift)
}

// PtrFast resolves any live slab or large ObjRef with minimal branching.
// Returns nil for NullRef. Caller must guarantee ref addresses a live allocation.
func (a *Arena) PtrFast(ref ObjRef) unsafe.Pointer {
	if ref == NullRef {
		return nil
	}
	if !ref.IsLarge() {
		return unsafe.Add(a.pagePtrs[ref>>WordBits], uintptr(ref&WordMask)<<AlignShift)
	}
	return unsafe.Pointer(a.largeSpans[largeRefIndex(ref)].base)
}

// Header returns the 8-byte GCHeader located at offset 0 of ref.
func (a *Arena) Header(ref ObjRef) *GCHeader {
	return (*GCHeader)(a.Ptr(ref))
}

// As casts ref's 8-byte-aligned arena slot to *T.
// T must be a pointer-free (noscan) struct with alignof(T) <= 8 and sizeof(T) <= SlotSize(ref).
func As[T any](a *Arena, ref ObjRef) *T {
	return (*T)(a.Ptr(ref))
}

// AsSmall casts a live non-large slab ref to *T using the unchecked PtrSmall fast path.
// T must be a pointer-free (noscan) struct with alignof(T) <= 8 and sizeof(T) <= SlotSize(ref).
func AsSmall[T any](a *Arena, ref ObjRef) *T {
	return (*T)(a.PtrSmall(ref))
}

// AsFast casts a live slab or large ref to *T using the PtrFast fast path.
// T must be a pointer-free (noscan) struct with alignof(T) <= 8 and sizeof(T) <= SlotSize(ref).
func AsFast[T any](a *Arena, ref ObjRef) *T {
	return (*T)(a.PtrFast(ref))
}

// SliceFast returns a Go slice view of length n of pointer-free element type T starting at
// byteOff bytes inside a live slab or large allocation without SlotSize validation.
// Caller must guarantee ref is live, byteOff is aligned to alignof(T), and byteOff + n*sizeof(T) <= SlotSize(ref).
func SliceFast[T any](a *Arena, ref ObjRef, byteOff, n int) []T {
	if n == 0 {
		return nil
	}
	return unsafe.Slice((*T)(unsafe.Add(a.PtrFast(ref), byteOff)), n)
}

// Slice returns a Go slice view of length n of pointer-free element type T starting at byteOff
// bytes inside ref's slot. byteOff must be aligned to alignof(T) and fit within SlotSize(ref).
func Slice[T any](a *Arena, ref ObjRef, byteOff, n int) []T {
	if n == 0 {
		return nil
	}
	slotSz := a.SlotSize(ref)
	if slotSz == 0 {
		panic("arena: Slice on invalid ref")
	}
	var zero T
	elemSize := int(unsafe.Sizeof(zero))
	if align := int(unsafe.Alignof(zero)); align > 1 && byteOff%align != 0 {
		panic("arena: Slice byteOff misaligned")
	}
	if byteOff < 0 || n < 0 || byteOff > slotSz || (elemSize > 0 && n > (slotSz-byteOff)/elemSize) {
		panic("arena: Slice out of slot bounds")
	}
	base := unsafe.Add(a.Ptr(ref), byteOff)
	return unsafe.Slice((*T)(base), n)
}

// ReleaseSpare drops cached empty spare pages back to Go.
func (a *Arena) ReleaseSpare() {
	a.sparePage = nil
	a.spareSmall = [2]smallSpare{}
}

// NeedsShrinkIndex reports in O(1) whether ShrinkIndex may currently advance idle
// state or reclaim page/large-span index capacity.
func (a *Arena) NeedsShrinkIndex() bool {
	m := max(a.pageShrinkState, a.largeShrinkState)
	if m <= shrinkWaitIndex {
		return false
	}
	if m > shrinkWaitBudget {
		return true
	}
	l := a.ledger
	if l == nil || l.limit <= 0 {
		return true
	}
	free := l.limit - l.Used() - l.reserved
	return (a.pageShrinkState == shrinkWaitBudget && int64(a.pageShrink.needCap)*a.pageEntryBytes() <= free) ||
		(a.largeShrinkState == shrinkWaitBudget && int64(a.largeShrink.needCap)*a.largeEntryBytes() <= free)
}

// ShrinkIndex reclaims high-water capacity from trailing inactive slab page index
// entries (pages/pagePtrs/pageMeta) and large-span directory entries (largeSpans)
// after a second consecutive low-usage cycle, rebuilding intrusive free-ID chains
// over the retained prefix without renumbering any live ObjRef.
//
// Hot GC paths guard calls with NeedsShrinkIndex; calling ShrinkIndex directly remains
// safe and always evaluates largeSpans before pages so reclaimed large-span metadata
// headroom is immediately visible to page-table shrinking.
//
// When a Ledger memory limit is active and cannot accommodate the transient smaller
// backing slice, shrinking is skipped without error and existing index slices remain
// intact and usable. Call only in allowed non-emergency GC / idle phases.
//
//go:noinline
func (a *Arena) ShrinkIndex() bool {
	var shrunkLarge, shrunkPages bool
	if a.largeShrinkState > shrinkWaitIndex &&
		(a.largeShrinkState != shrinkWaitBudget || a.ledger == nil || a.ledger.CanFit(int64(a.largeShrink.needCap)*a.largeEntryBytes())) {
		shrunkLarge = a.shrinkLargeSpans()
	}
	if a.pageShrinkState > shrinkWaitIndex &&
		(a.pageShrinkState != shrinkWaitBudget || a.ledger == nil || a.ledger.CanFit(int64(a.pageShrink.needCap)*a.pageEntryBytes())) {
		shrunkPages = a.shrinkPageTables()
	}
	return shrunkLarge || shrunkPages
}

func (a *Arena) activePageHighWater() int {
	for pid := len(a.pages) - 1; pid >= 1; pid-- {
		if a.pageMeta[pid].active && a.pages[pid] != nil {
			return pid
		}
	}
	return 0
}

func (a *Arena) activeLargeHighWater() int {
	for idx := len(a.largeSpans) - 1; idx >= 1; idx-- {
		if a.largeSpans[idx].base != nil {
			return idx
		}
	}
	return 0
}

func (a *Arena) reallocPageTables(newLen, targetCap int) {
	newPages := make([][]byte, newLen, targetCap)
	copy(newPages, a.pages[:newLen])
	newPtrs := make([]unsafe.Pointer, newLen, targetCap)
	copy(newPtrs, a.pagePtrs[:newLen])
	newMeta := make([]pageMeta, newLen, targetCap)
	copy(newMeta, a.pageMeta[:newLen])
	if a.res != nil {
		newOwned := make([]ownedBuf, newLen, targetCap)
		copy(newOwned, a.res.pageOwned[:min(newLen, len(a.res.pageOwned))])
		a.res.pageOwned = newOwned
	}
	var freePage uint32
	for pid := newLen - 1; pid >= 1; pid-- {
		if !newMeta[pid].active {
			newMeta[pid] = pageMeta{nextAvail: freePage}
			freePage = uint32(pid)
		}
	}
	a.pages = newPages
	a.pagePtrs = newPtrs
	a.pageMeta = newMeta
	a.freePage = freePage
	a.pageShrink = shrinkHint{}
	a.pageShrinkState = shrinkInactive
}

func (a *Arena) reallocLargeSpans(newLen, targetCap int) {
	newSpans := make([]largeSpan, newLen, targetCap)
	copy(newSpans, a.largeSpans[:newLen])
	if a.res != nil {
		newOwned := make([]ownedBuf, newLen, targetCap)
		copy(newOwned, a.res.largeOwned[:min(newLen, len(a.res.largeOwned))])
		a.res.largeOwned = newOwned
	}
	var freeLarge uint32
	for idx := newLen - 1; idx >= 1; idx-- {
		if newSpans[idx].base == nil {
			newSpans[idx] = largeSpan{nextFree: freeLarge}
			freeLarge = uint32(idx)
		}
	}
	a.largeSpans = newSpans
	a.freeLarge = freeLarge
	a.largeShrink = shrinkHint{}
	a.largeShrinkState = shrinkInactive
}

func (a *Arena) shrinkPageTables() bool {
	curCap := cap(a.pages)
	if curCap <= initPageIndexCap || len(a.pages) <= 1 || int(a.activePages)+1 > curCap/4 {
		a.pageShrinkState = shrinkInactive
		a.pageShrink = shrinkHint{}
		return false
	}
	if a.pageShrinkState == shrinkEligible {
		a.pageShrinkState = shrinkArmed
		a.pageShrink = shrinkHint{}
		return false
	}
	sp := shrinkSpec{
		initCap:    initPageIndexCap,
		curCap:     curCap,
		minCap:     initPageIndexCap,
		entryBytes: a.pageEntryBytes(),
		ledger:     a.ledger,
	}
	idx := int(a.pageShrink.block)
	occupied := idx > 0 && idx < len(a.pages) && a.pageMeta[idx].active && a.pages[idx] != nil
	if state, blocked := a.pageShrink.checkBlocked(sp, occupied); blocked {
		a.pageShrinkState = state
		return false
	}
	high := 0
	if a.activePages > 0 {
		high = a.activePageHighWater()
	}
	targetCap, ok := sp.targetCap(high)
	if !ok {
		a.pageShrinkState = a.pageShrink.recordBlock(high, targetCap)
		return false
	}
	oldMeta := a.MetadataBytes()
	a.reallocPageTables(high+1, targetCap)
	if a.ledger != nil {
		a.ledger.applyDelta(0, a.MetadataBytes()-oldMeta, false)
	}
	return true
}

func (a *Arena) shrinkLargeSpans() bool {
	curCap := cap(a.largeSpans)
	if curCap <= initLargeSpanCap || len(a.largeSpans) <= 1 || int(a.activeLarge)+1 > curCap/4 {
		a.largeShrinkState = shrinkInactive
		a.largeShrink = shrinkHint{}
		return false
	}
	if a.largeShrinkState == shrinkEligible {
		a.largeShrinkState = shrinkArmed
		a.largeShrink = shrinkHint{}
		return false
	}
	sp := shrinkSpec{
		initCap:    initLargeSpanCap,
		curCap:     curCap,
		minCap:     initLargeSpanCap,
		entryBytes: a.largeEntryBytes(),
		ledger:     a.ledger,
	}
	idx := int(a.largeShrink.block)
	occupied := idx > 0 && idx < len(a.largeSpans) && a.largeSpans[idx].base != nil
	if state, blocked := a.largeShrink.checkBlocked(sp, occupied); blocked {
		a.largeShrinkState = state
		return false
	}
	high := 0
	if a.activeLarge > 0 {
		high = a.activeLargeHighWater()
	}
	targetCap, ok := sp.targetCap(high)
	if !ok {
		a.largeShrinkState = a.largeShrink.recordBlock(high, targetCap)
		return false
	}
	oldMeta := a.MetadataBytes()
	a.reallocLargeSpans(high+1, targetCap)
	if a.ledger != nil {
		a.ledger.applyDelta(0, a.MetadataBytes()-oldMeta, false)
	}
	return true
}

// TrimIdle drops the cached empty spare page back to Go and recalibrates each size
// class's progressive slab ramp to its currently active standalone pages. Invoked
// at the end of an explicit full GC cycle so post-startup or idle VMs return spare
// 64 KiB pages to Go's shared mheap and do not stay latched at 64 KiB slabs after
// transient allocation spikes have been collected.
func (a *Arena) TrimIdle() {
	a.sparePage = nil
	a.spareSmall = [2]smallSpare{}
	var active [NumClasses]uint8
	curOwner := a.curOwnerID()
	for pid := 1; pid < len(a.pages); pid++ {
		meta := &a.pageMeta[pid]
		if !meta.active || meta.sharedSlab || a.pageOwnerID(uint32(pid)) != curOwner {
			continue
		}
		if active[meta.class] < maxClassOpened {
			active[meta.class]++
		}
	}
	a.classOpened = active
}

// releaseAllResourceBlocks frees every backing block owned by any custom MemoryResource
// back to its original owning resource and clears a.res.
func (a *Arena) releaseAllResourceBlocks() {
	r := a.res
	if r == nil {
		return
	}
	a.res = nil
	if r.sharedSlabOwned.ownerID != 0 {
		if res := r.slots[r.sharedSlabOwned.ownerID].res; res != nil {
			a.callResFree(res, r.sharedSlabOwned.buf)
		}
		r.sharedSlabOwned = ownedBuf{}
	}
	for pid := 1; pid < len(r.pageOwned); pid++ {
		owned := r.pageOwned[pid]
		if owned.ownerID != 0 {
			if res := r.slots[owned.ownerID].res; res != nil {
				a.callResFree(res, owned.buf)
			}
			r.pageOwned[pid] = ownedBuf{}
		}
	}
	for idx := 1; idx < len(r.largeOwned); idx++ {
		owned := r.largeOwned[idx]
		if owned.ownerID != 0 {
			if res := r.slots[owned.ownerID].res; res != nil {
				a.callResFree(res, owned.buf)
			}
			r.largeOwned[idx] = ownedBuf{}
		}
	}
	for ext := r.extHead; ext != nil; {
		next := ext.nextExt
		res, buf := ext.res, ext.buf
		*ext = ExternalBuf{}
		if res != nil && buf != nil {
			a.callResFree(res, buf)
		}
		ext = next
	}
	r.extHead = nil
	clear(r.slots)
}

// Close releases all backing slab pages, large spans, and metadata immediately back to
// their owning MemoryResource(s) or Go's default heap.
// After Close, the Arena is empty and ready for reuse or garbage collection.
func (a *Arena) Close() {
	beforeMeta := a.MetadataBytes()
	beforeLive := a.allocBytes
	l := a.ledger
	clear(a.pages)
	clear(a.pagePtrs)
	clear(a.pageMeta)
	clear(a.largeSpans)
	a.pages = nil
	a.pagePtrs = nil
	a.pageMeta = nil
	a.freePage = 0
	a.classAvail = [NumClasses]uint32{}
	a.classOpened = [NumClasses]uint8{}
	a.pageShrink = shrinkHint{}
	a.largeShrink = shrinkHint{}
	a.pageShrinkState = shrinkInactive
	a.largeShrinkState = shrinkInactive
	a.sparePage = nil
	a.spareSmall = [2]smallSpare{}
	a.largeSpans = nil
	a.freeLarge = 0
	a.allocBytes = 0
	a.backingSlabBytes = 0
	a.sharedSlabBytes = 0
	a.sharedSlabPages = 0
	a.bitmapBytes = 0
	a.sharedBitmapBytes = 0
	a.liveObjects = 0
	a.activePages = 0
	a.activeLarge = 0
	a.releaseAllResourceBlocks()
	if l != nil {
		l.applyDelta(-beforeLive, -beforeMeta, false)
		a.ledger = nil
	}
}

// CompactSnapshot shrinks every active slab page to its exact bumped prefix (meta.bumpOff
// words), packs all compacted pages into one contiguous 8-byte-aligned noscan []byte slab
// and all live bitmaps into one contiguous []uint64 slice, releases any spare page, resets
// progressive page-size ramps, and unlinks pages with no remaining free slots from classAvail.
// All live ObjRefs remain bitwise identical (zero pointer relocation).
//
// Calling CompactSnapshot once on a frozen read-only template Arena minimizes both idle
// per-State memory footprint and CloneSnapshot allocation count/latency.
func (a *Arena) CompactSnapshot() {
	beforeMeta := a.MetadataBytes()
	a.ReleaseSpare()
	a.classOpened = [NumClasses]uint8{}
	a.pageShrink = shrinkHint{}
	a.largeShrink = shrinkHint{}
	a.pageShrinkState = shrinkInactive
	a.largeShrinkState = shrinkInactive

	// Trim trailing inactive page and large-span index slots without renumbering live ObjRefs.
	if len(a.pages) > 1 {
		newLen := a.activePageHighWater() + 1
		if newLen < len(a.pages) || cap(a.pages) > newLen {
			a.reallocPageTables(newLen, newLen)
		}
	}
	if len(a.largeSpans) > 1 {
		newLen := a.activeLargeHighWater() + 1
		if newLen < len(a.largeSpans) || cap(a.largeSpans) > newLen {
			a.reallocLargeSpans(newLen, newLen)
		}
	}

	var totalBytes int
	var totalBitWords int
	var packedPages int
	for pid := 1; pid < len(a.pages); pid++ {
		meta := &a.pageMeta[pid]
		if !meta.active || a.pages[pid] == nil {
			continue
		}
		usedBytes := int(meta.bumpOff) << AlignShift
		totalBytes += usedBytes
		slots := int(meta.bumpOff / classWords[meta.class])
		totalBitWords += (slots + 63) >> 6
		packedPages++
	}
	if totalBytes == 0 {
		a.backingSlabBytes = 0
		a.sharedSlabBytes = 0
		a.sharedSlabPages = 0
		a.bitmapBytes = 0
		a.sharedBitmapBytes = 0
		a.detachCustomLargeAndResources()
		if a.ledger != nil {
			a.ledger.applyDelta(0, a.MetadataBytes()-beforeMeta, false)
		}
		return
	}
	flatSlab := make([]byte, totalBytes)
	if uintptr(unsafe.Pointer(unsafe.SliceData(flatSlab)))%Align != 0 {
		panic("arena: compact slab not 8-byte aligned")
	}
	var flatBits []uint64
	if totalBitWords > 0 {
		flatBits = make([]uint64, totalBitWords)
	}
	shared := packedPages > 1
	byteOff := 0
	bitOff := 0
	for pid := 1; pid < len(a.pages); pid++ {
		meta := &a.pageMeta[pid]
		if !meta.active || a.pages[pid] == nil {
			continue
		}
		usedBytes := int(meta.bumpOff) << AlignShift
		sub := flatSlab[byteOff : byteOff+usedBytes : byteOff+usedBytes]
		copy(sub, a.pages[pid][:usedBytes])
		byteOff += usedBytes

		slots := int(meta.bumpOff / classWords[meta.class])
		bitWords := (slots + 63) >> 6
		var subBits []uint64
		if bitWords > 0 {
			subBits = flatBits[bitOff : bitOff+bitWords : bitOff+bitWords]
			copy(subBits, meta.liveBits[:bitWords])
			bitOff += bitWords
		}

		a.pages[pid] = sub
		a.pagePtrs[pid] = unsafe.Pointer(unsafe.SliceData(sub))
		meta.liveBits = subBits
		meta.capWords = meta.bumpOff
		meta.sharedSlab = shared
		if meta.freeHead == NullRef {
			a.unlinkAvail(uint32(pid))
		}
	}
	if shared {
		a.backingSlabBytes = 0
		a.sharedSlabBytes = int64(totalBytes)
		a.sharedSlabPages = int32(packedPages)
		a.bitmapBytes = 0
		a.sharedBitmapBytes = int64(len(flatBits)) * 8
	} else {
		a.backingSlabBytes = int64(totalBytes)
		a.sharedSlabBytes = 0
		a.sharedSlabPages = 0
		a.bitmapBytes = int64(len(flatBits)) * 8
		a.sharedBitmapBytes = 0
	}
	a.detachCustomLargeAndResources()
	if a.ledger != nil {
		a.ledger.applyDelta(0, a.MetadataBytes()-beforeMeta, false)
	}
}

// detachCustomLargeAndResources copies any custom-resource-owned active large spans
// into Go-heap backing slices and returns all custom-resource blocks to their owners so
// compacted Template snapshots hold zero references to caller MemoryResources.
func (a *Arena) detachCustomLargeAndResources() {
	if a.res == nil {
		return
	}
	for idx := 1; idx < len(a.largeSpans) && idx < len(a.res.largeOwned); idx++ {
		if a.res.largeOwned[idx].ownerID != 0 && a.largeSpans[idx].base != nil {
			dst := make([]byte, a.largeSpans[idx].size)
			if uintptr(unsafe.Pointer(unsafe.SliceData(dst)))%Align != 0 {
				panic("arena: compact large span not 8-byte aligned")
			}
			copy(dst, a.largeSpans[idx].bytes())
			a.largeSpans[idx].base = unsafe.SliceData(dst)
		}
	}
	a.releaseAllResourceBlocks()
}

// CloneSnapshot produces a completely independent deep copy of this Arena backed by Go's
// default heap. Because all internal links use ObjRef handles rather than Go pointers,
// every ObjRef remains identical with zero pointer relocation.
func (a *Arena) CloneSnapshot() *Arena {
	cp, err := a.CloneSnapshotWithResource(nil)
	if err != nil {
		panic(err)
	}
	return cp
}

// CloneSnapshotWithResource produces a completely independent deep copy of this Arena,
// allocating the cloned flat slab and any active large spans from res (nil uses Go's
// default heap). On allocation failure, all partially allocated blocks are returned to
// res before returning ErrOutOfMemory.
func (a *Arena) CloneSnapshotWithResource(res MemoryResource) (*Arena, error) {
	if len(a.pages) == 0 && len(a.largeSpans) == 0 {
		cp := NewWithResource(res)
		cp.limit = a.limit
		return cp, nil
	}
	pageLen := max(len(a.pages), 1)
	largeLen := max(len(a.largeSpans), 1)
	cp := &Arena{
		pages:       make([][]byte, pageLen),
		pagePtrs:    make([]unsafe.Pointer, pageLen),
		pageMeta:    make([]pageMeta, max(len(a.pageMeta), 1)),
		classAvail:  a.classAvail,
		classOpened: a.classOpened,
		freePage:    a.freePage,
		largeSpans:  make([]largeSpan, largeLen),
		freeLarge:   a.freeLarge,
		allocBytes:  a.allocBytes,
		limit:       a.limit,
		liveObjects: a.liveObjects,
		activePages: a.activePages,
		activeLarge: a.activeLarge,
	}
	var curID uint32
	if res != nil {
		r := cp.ensureResState()
		curID = r.acquireSlot(res)
		r.curID = curID
	}
	if cap(cp.pages) > initPageIndexCap && int(cp.activePages)+1 <= cap(cp.pages)>>2 {
		cp.pageShrinkState = shrinkEligible
	}
	if cap(cp.largeSpans) > initLargeSpanCap && int(cp.activeLarge)+1 <= cap(cp.largeSpans)>>2 {
		cp.largeShrinkState = shrinkEligible
	}
	copy(cp.pageMeta, a.pageMeta)

	var totalSlabBytes int
	var totalBitWords int
	var packedPages int
	var onlyPid uint32
	for pid := 1; pid < len(a.pages); pid++ {
		if src := a.pages[pid]; src != nil {
			totalSlabBytes += len(src)
			packedPages++
			onlyPid = uint32(pid)
		}
		if srcBits := a.pageMeta[pid].liveBits; len(srcBits) > 0 {
			totalBitWords += len(srcBits)
		}
	}
	var origFlatSlab []byte
	var flatSlab []byte
	if totalSlabBytes > 0 {
		var ownerID uint32
		var err error
		origFlatSlab, ownerID, err = cp.allocFromCurrentResource(totalSlabBytes)
		if err != nil {
			cp.Close()
			return nil, err
		}
		flatSlab = origFlatSlab[:totalSlabBytes]
		if ownerID != 0 {
			if packedPages > 1 {
				cp.setSharedSlabOwned(origFlatSlab, ownerID)
			} else if onlyPid != 0 {
				cp.setPageOwned(onlyPid, origFlatSlab, ownerID)
			}
		}
	}
	var flatBits []uint64
	if totalBitWords > 0 {
		flatBits = make([]uint64, totalBitWords)
	}
	shared := packedPages > 1
	byteOff := 0
	bitOff := 0
	for pid := 1; pid < len(a.pages); pid++ {
		if src := a.pages[pid]; src != nil {
			n := len(src)
			dst := flatSlab[byteOff : byteOff+n : byteOff+n]
			copy(dst, src)
			byteOff += n
			cp.pages[pid] = dst
			cp.pagePtrs[pid] = unsafe.Pointer(unsafe.SliceData(dst))
			cp.pageMeta[pid].sharedSlab = shared
		}
		if srcBits := a.pageMeta[pid].liveBits; len(srcBits) > 0 {
			nb := len(srcBits)
			dstBits := flatBits[bitOff : bitOff+nb : bitOff+nb]
			copy(dstBits, srcBits)
			bitOff += nb
			cp.pageMeta[pid].liveBits = dstBits
		}
	}
	if shared {
		cp.sharedSlabBytes = int64(totalSlabBytes)
		cp.sharedSlabPages = int32(packedPages)
		cp.sharedBitmapBytes = int64(len(flatBits)) * 8
	} else {
		cp.backingSlabBytes = int64(totalSlabBytes)
		cp.bitmapBytes = int64(len(flatBits)) * 8
	}

	for idx := 1; idx < len(a.largeSpans); idx++ {
		span := a.largeSpans[idx]
		if span.base != nil {
			origDst, ownerID, err := cp.allocFromCurrentResource(span.size)
			if err != nil {
				cp.Close()
				return nil, err
			}
			dst := origDst[:span.size]
			copy(dst, span.bytes())
			span.base = unsafe.SliceData(dst)
			cp.setLargeOwned(uint32(idx), origDst, ownerID)
		}
		cp.largeSpans[idx] = span
	}
	return cp, nil
}
