package arena_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"math/rand/v2"
	"runtime"
	"testing"
	"time"
	"unsafe"
	"weak"

	"github.com/yuchanns/moelua/internal/arena"
)

type testNode struct {
	hdr   arena.GCHeader
	left  arena.ObjRef
	right arena.ObjRef
	value int64
}

func TestSizeClassesAndAlignment(t *testing.T) {
	a := arena.New()
	defer a.Close()

	testSizes := []int{
		1, 8, 15, 16, 17, 24, 25, 32, 47, 48, 64, 80, 96, 112, 128,
		129, 160, 192, 256, 384, 512, 768, 1024, 1025, 1536, 2048,
		3072, 4096, 6144, 8192, 10920, 16384, 21840, 32768,
		32769, 40000, 65536, 131072,
	}
	refs := make([]arena.ObjRef, 0, len(testSizes))
	for _, sz := range testSizes {
		ref, err := a.AllocZeroed(sz)
		if err != nil {
			t.Fatalf("AllocZeroed(%d) failed: %v", sz, err)
		}
		if ref.IsNull() {
			t.Fatalf("AllocZeroed(%d) returned NullRef", sz)
		}
		if uintptr(a.Ptr(ref))%arena.Align != 0 {
			t.Fatalf("AllocZeroed(%d) ptr %p not %d-byte aligned", sz, a.Ptr(ref), arena.Align)
		}
		gotSlot := a.SlotSize(ref)
		if gotSlot < sz {
			t.Fatalf("AllocZeroed(%d) SlotSize=%d < requested", sz, gotSlot)
		}
		if sz > arena.MaxSmallSize && !ref.IsLarge() {
			t.Fatalf("AllocZeroed(%d) expected large ref", sz)
		}
		if sz <= arena.MaxSmallSize && ref.IsLarge() {
			t.Fatalf("AllocZeroed(%d) expected slab ref", sz)
		}
		b := a.Bytes(ref, sz)
		for i, c := range b {
			if c != 0 {
				t.Fatalf("AllocZeroed(%d) non-zero byte at %d: %d", sz, i, c)
			}
			b[i] = byte((sz + i) & 0xFF)
		}
		refs = append(refs, ref)
	}
	if a.LiveObjects() != int64(len(testSizes)) {
		t.Fatalf("LiveObjects=%d, want %d", a.LiveObjects(), len(testSizes))
	}

	// Verify zero overlap across all simultaneously live allocations.
	for idx, sz := range testSizes {
		b := a.Bytes(refs[idx], sz)
		for i, c := range b {
			want := byte((sz + i) & 0xFF)
			if c != want {
				t.Fatalf("slot %d (sz=%d) byte %d corrupted: got %d want %d", idx, sz, i, c, want)
			}
		}
	}

	// Free everything and verify complete reclamation (double-free must panic loudly).
	for _, ref := range refs {
		if !a.IsLive(ref) {
			t.Fatalf("expected ref %v to be live before Free", ref)
		}
		a.Free(ref)
		if a.IsLive(ref) {
			t.Fatalf("expected ref %v to be dead after Free", ref)
		}
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on double-free")
			}
		}()
		a.Free(refs[0])
	}()
	a.Free(arena.NullRef)
	if a.LiveObjects() != 0 || a.AllocBytes() != 0 {
		t.Fatalf("after freeing all: live=%d allocBytes=%d, want 0/0", a.LiveObjects(), a.AllocBytes())
	}
	if a.ActivePages() != 0 || a.ActiveLargeSpans() != 0 {
		t.Fatalf("after freeing all: pages=%d large=%d, want 0/0", a.ActivePages(), a.ActiveLargeSpans())
	}
	a.ReleaseSpare()
	if a.BackingBytes() != 0 {
		t.Fatalf("after ReleaseSpare: BackingBytes=%d, want 0", a.BackingBytes())
	}
}

func TestGCHeaderAndTypedViews(t *testing.T) {
	a := arena.New()
	defer a.Close()

	ref, err := a.AllocGCInTx(nil, int(unsafe.Sizeof(testNode{})), 7, arena.MarkWhite0)
	if err != nil {
		t.Fatalf("AllocGC failed: %v", err)
	}
	node := arena.As[testNode](a, ref)
	if node.hdr.Kind != 7 || !node.hdr.IsWhite() || node.hdr.IsBlack() || node.hdr.IsGray() {
		t.Fatalf("unexpected initial header: %+v", node.hdr)
	}
	if node.hdr.Age() != arena.AgeNew || node.hdr.IsOld() {
		t.Fatalf("unexpected initial age: %d", node.hdr.Age())
	}

	// Verify mark/age bit independence.
	node.hdr.SetFinalized()
	node.hdr.SetAge(arena.AgeTouched2)
	node.hdr.SetGray()
	if !node.hdr.IsGray() || !node.hdr.IsFinalized() || node.hdr.Age() != arena.AgeTouched2 || !node.hdr.IsOld() {
		t.Fatalf("header gray/age/finalized mismatch: %+v", node.hdr)
	}
	node.hdr.SetBlack()
	if !node.hdr.IsBlack() || !node.hdr.IsFinalized() || node.hdr.Age() != arena.AgeTouched2 {
		t.Fatalf("header black mismatch: %+v", node.hdr)
	}
	node.hdr.SetWhite(arena.MarkWhite1)
	if !node.hdr.IsWhite() || !node.hdr.IsDead(arena.MarkWhite1) || node.hdr.IsDead(arena.MarkWhite0) {
		t.Fatalf("header white1 mismatch: %+v", node.hdr)
	}
	node.hdr.ClearFinalized()
	if node.hdr.IsFinalized() || node.hdr.Age() != arena.AgeTouched2 {
		t.Fatalf("ClearFinalized clobbered age: %+v", node.hdr)
	}

	// Verify arena.Slice view on an array allocation.
	arrRef, err := a.AllocZeroed(8 + 16*8)
	if err != nil {
		t.Fatalf("AllocZeroed array failed: %v", err)
	}
	nums := arena.Slice[int64](a, arrRef, 8, 16)
	for i := range nums {
		nums[i] = int64(i*i + 3)
	}
	nums2 := arena.Slice[int64](a, arrRef, 8, 16)
	for i, v := range nums2 {
		if v != int64(i*i+3) {
			t.Fatalf("nums[%d]=%d, want %d", i, v, i*i+3)
		}
	}
}

func TestMultiPageGrowthFullUnlinkAndWholePageReclamation(t *testing.T) {
	a := arena.New()
	defer a.Close()

	// Progressive 64-byte pages:
	//   2 KiB (32) + 4 KiB (64) + 8 KiB (128) + 8 KiB (128) + 16 KiB (256) + 32 KiB (512) + 64 KiB (1024) + 64 KiB (1024) = 3168 slots across 8 pages.
	const (
		p1Count = 32
		p2Count = 64
		p3Count = 128
		p4Count = 128
		p5Count = 256
		p6Count = 512
		p7Count = 1024
		p8Count = 1024
		total   = p1Count + p2Count + p3Count + p4Count + p5Count + p6Count + p7Count + p8Count
	)
	refs := make([]arena.ObjRef, total)
	for i := range total {
		ref, err := a.Alloc(64)
		if err != nil {
			t.Fatalf("Alloc #%d failed: %v", i, err)
		}
		binary.LittleEndian.PutUint64(a.Bytes(ref, 8), uint64(i+1))
		refs[i] = ref
	}
	if a.ActivePages() != 8 {
		t.Fatalf("ActivePages=%d, want 8", a.ActivePages())
	}
	if a.AllocBytes() != total*64 {
		t.Fatalf("AllocBytes=%d, want %d", a.AllocBytes(), total*64)
	}
	wantBacking := int64(total * 64)
	if a.BackingBytes() != wantBacking {
		t.Fatalf("BackingBytes=%d, want %d", a.BackingBytes(), wantBacking)
	}

	// Free the entire 7th page (full 64 KiB page) -> ActivePages must drop to 7 and sparePage caches the 64 KiB page.
	p7Start := p1Count + p2Count + p3Count + p4Count + p5Count + p6Count
	for i := p7Start; i < p7Start+p7Count; i++ {
		a.Free(refs[i])
	}
	if a.ActivePages() != 7 {
		t.Fatalf("after freeing full 64 KiB page: ActivePages=%d, want 7", a.ActivePages())
	}
	// Free the entire 1st page (2 KiB small page) -> ActivePages drops to 6 without displacing 64 KiB spare.
	for i := range p1Count {
		a.Free(refs[i])
	}
	if a.ActivePages() != 6 {
		t.Fatalf("after freeing small page: ActivePages=%d, want 6", a.ActivePages())
	}

	// Free one slot in page 2 (which was previously full & unlinked from classAvail),
	// then re-allocate and ensure the freed slot is reused without adding a new page.
	targetIdx := p1Count + 10
	a.Free(refs[targetIdx])
	reused, err := a.AllocZeroed(64)
	if err != nil {
		t.Fatalf("re-alloc failed: %v", err)
	}
	if reused != refs[targetIdx] {
		t.Fatalf("expected reused slot %v, got %v", refs[targetIdx], reused)
	}
	if a.ActivePages() != 6 {
		t.Fatalf("reusing freed slot should not allocate new page; ActivePages=%d", a.ActivePages())
	}
	// Verify survivors on pages 2..6 and 8 stayed intact.
	for i := p1Count; i < p7Start; i++ {
		if i == targetIdx {
			continue
		}
		if got := binary.LittleEndian.Uint64(a.Bytes(refs[i], 8)); got != uint64(i+1) {
			t.Fatalf("survivor slot %d corrupted: got %d", i, got)
		}
	}
	for i := p7Start + p7Count; i < total; i++ {
		if got := binary.LittleEndian.Uint64(a.Bytes(refs[i], 8)); got != uint64(i+1) {
			t.Fatalf("page 8 slot %d corrupted: got %d", i, got)
		}
	}
}

func TestProgressiveSlabGrowthAndSpareSafety(t *testing.T) {
	a := arena.New()
	defer a.Close()

	// Single 48-byte allocation opens a compact initial slab page (<= 2048B), not 64 KiB.
	r1, err := a.AllocZeroed(48)
	if err != nil {
		t.Fatal(err)
	}
	if a.BackingBytes() > 2048 || a.BackingBytes() < 48 {
		t.Fatalf("expected compact initial 48B slab page <= 2048B, got BackingBytes=%d", a.BackingBytes())
	}

	// Freeing a small (< PageSize) page must release it immediately and NEVER stash it in sparePage.
	a.Free(r1)
	if a.ActivePages() != 0 || a.BackingBytes() != 0 {
		t.Fatalf("expected small page to release without spare caching, got pages=%d backing=%d",
			a.ActivePages(), a.BackingBytes())
	}

	// Large small-classes (>= 2 KiB) must open exact single-slot pages initially (matching Go's
	// single-slot spans) instead of pre-allocating 4*sz or 64 KiB for a single object.
	for _, sz := range []int{2048, 4096, 6144, 8192, 16384, arena.MaxSmallSize} {
		sa := arena.New()
		r, err := sa.AllocZeroed(sz)
		if err != nil {
			sa.Close()
			t.Fatalf("AllocZeroed(%d) failed: %v", sz, err)
		}
		if sa.ActivePages() != 1 || sa.BackingBytes() != int64(sz) {
			gotPages, gotBacking := sa.ActivePages(), sa.BackingBytes()
			sa.Close()
			t.Fatalf("initial %dB class should allocate exact 1-slot page (%dB), got pages=%d backing=%d",
				sz, sz, gotPages, gotBacking)
		}
		sa.Free(r)
		if sa.ActivePages() != 0 || sa.BackingBytes() != 0 {
			gotPages, gotBacking := sa.ActivePages(), sa.BackingBytes()
			sa.Close()
			t.Fatalf("freeing single-slot %dB page left pages=%d backing=%d", sz, gotPages, gotBacking)
		}
		sa.Close()
	}

	// Ramp the 32 KiB class past its initial single-slot pages (6 x 32 KiB) onto a full 64 KiB
	// slab page (2 x 32 KiB slots) and verify both slots and sparePage reuse remain intact.
	var ramp [6]arena.ObjRef
	for i := range ramp {
		r, err := a.AllocZeroed(arena.MaxSmallSize)
		if err != nil {
			t.Fatal(err)
		}
		ramp[i] = r
	}
	if a.ActivePages() != 6 || a.BackingBytes() != 6*arena.MaxSmallSize {
		t.Fatalf("first 6 32 KiB allocations should use 6 single-slot pages: pages=%d backing=%d",
			a.ActivePages(), a.BackingBytes())
	}
	rBig1, err := a.AllocZeroed(arena.MaxSmallSize)
	if err != nil {
		t.Fatal(err)
	}
	rBig2, err := a.AllocZeroed(arena.MaxSmallSize)
	if err != nil {
		t.Fatal(err)
	}
	if a.ActivePages() != 7 || a.BackingBytes() != 6*arena.MaxSmallSize+arena.PageSize {
		t.Fatalf("7th+8th 32 KiB slots should share 1 full 64 KiB page: pages=%d backing=%d",
			a.ActivePages(), a.BackingBytes())
	}
	a.Bytes(rBig1, arena.MaxSmallSize)[arena.MaxSmallSize-1] = 0xAA
	a.Bytes(rBig2, arena.MaxSmallSize)[arena.MaxSmallSize-1] = 0xBB
	if a.Bytes(rBig1, arena.MaxSmallSize)[arena.MaxSmallSize-1] != 0xAA ||
		a.Bytes(rBig2, arena.MaxSmallSize)[arena.MaxSmallSize-1] != 0xBB {
		t.Fatalf("32 KiB slots corrupted")
	}

	// Freeing the full 64 KiB page caches it in sparePage; TrimIdle releases sparePage and
	// recalibrates classOpened back to the remaining active standalone pages.
	for _, r := range ramp {
		a.Free(r)
	}
	if a.ActivePages() != 1 || a.BackingBytes() != arena.PageSize {
		t.Fatalf("freeing 32 KiB ramp pages must not stash them in smallSpare: pages=%d backing=%d",
			a.ActivePages(), a.BackingBytes())
	}
	a.Free(rBig1)
	a.Free(rBig2)
	if a.ActivePages() != 0 || a.BackingBytes() != arena.PageSize {
		t.Fatalf("expected 1 cached 64 KiB sparePage after freeing full page: pages=%d backing=%d",
			a.ActivePages(), a.BackingBytes())
	}
	a.TrimIdle()
	if a.ActivePages() != 0 || a.BackingBytes() != 0 {
		t.Fatalf("expected TrimIdle to drop sparePage: pages=%d backing=%d", a.ActivePages(), a.BackingBytes())
	}
	// After TrimIdle on an empty Arena, the next 32 KiB allocation must start compact again (32 KiB, not 64 KiB).
	rAfter, err := a.AllocZeroed(arena.MaxSmallSize)
	if err != nil {
		t.Fatal(err)
	}
	if a.ActivePages() != 1 || a.BackingBytes() != arena.MaxSmallSize {
		t.Fatalf("expected compact 32 KiB page after TrimIdle, got pages=%d backing=%d",
			a.ActivePages(), a.BackingBytes())
	}
	a.Free(rAfter)

	// Small-page bitmap accounting & sole-page reclassification invariants:
	// 1) <= 2 KiB 32B page bills 16B (2 words); 16B->32B sole-page reclassify keeps metaDelta == 0.
	allocN := func(ar *arena.Arena, n, sz int) []arena.ObjRef {
		t.Helper()
		refs := make([]arena.ObjRef, n)
		for i := range refs {
			r, err := ar.AllocZeroed(sz)
			if err != nil {
				t.Fatal(err)
			}
			refs[i] = r
		}
		return refs
	}
	freeSlice := func(ar *arena.Arena, refs []arena.ObjRef) {
		for _, r := range refs {
			ar.Free(r)
		}
	}

	ba := arena.New()
	defer ba.Close()
	var bl arena.Ledger
	bl.Init(ba.AllocBytes(), ba.MetadataBytes())
	ba.BindLedger(&bl)
	bl.SetReady(true)

	baseMeta := ba.MetadataBytes()
	_, m32, ok := ba.AllocCost(32)
	r32Init := allocN(ba, 1, 32)[0]
	if !ok || ba.MetadataBytes()-baseMeta != m32 || bl.Stats().Metadata != ba.MetadataBytes() {
		t.Fatalf("initial 32B meta delta=%d want %d (ledger=%d)", ba.MetadataBytes()-baseMeta, m32, bl.Stats().Metadata)
	}
	preFreeMeta := ba.MetadataBytes()
	ba.Free(r32Init)
	if preFreeMeta-ba.MetadataBytes() != 16 {
		t.Fatalf("<= 2 KiB 32B bitmap bytes = %d, want 16", preFreeMeta-ba.MetadataBytes())
	}

	r16 := allocN(ba, 1, 16)[0]
	metaReclass, usedBefore := ba.MetadataBytes(), bl.Used()
	if rl, rm, ok := ba.ReallocCost(r16, 32); !ok || rl != 16 || rm != 0 {
		t.Fatalf("2 KiB 16B->32B ReallocCost = (%d,%d,%v), want (16,0,true)", rl, rm, ok)
	}
	bl.SetLimit(usedBefore + 15)
	if _, err := ba.Realloc(r16, 16, 32, false); !errors.Is(err, arena.ErrOutOfMemory) {
		t.Fatalf("15B-headroom 16B->32B Realloc unexpectedly succeeded: %v", err)
	}
	bl.SetLimit(usedBefore + 16)
	r32, err := ba.Realloc(r16, 16, 32, false)
	if err != nil || ba.ActivePages() != 1 || ba.MetadataBytes() != metaReclass || bl.Used() != usedBefore+16 {
		t.Fatalf("exact-fit 16B->32B reclassify mismatch: err=%v pages=%d meta=%d->%d used=%d->%d",
			err, ba.ActivePages(), metaReclass, ba.MetadataBytes(), usedBefore, bl.Used())
	}
	bl.SetLimit(0)
	ba.Free(r32)

	// 2) >= 4 KiB page (16B 4-word -> 32B 2-word) allocates a fresh page instead of retaining cap=4.
	hold32 := allocN(ba, 64, 32)
	p16 := allocN(ba, 129, 16)
	freeSlice(ba, p16[:128])
	meta4K := ba.MetadataBytes()
	if rl, rm, ok := ba.ReallocCost(p16[128], 32); !ok || rl != 16 || rm != -16 {
		t.Fatalf("4 KiB 16B->32B ReallocCost = (%d,%d,%v), want (16,-16,true)", rl, rm, ok)
	}
	r4k32, err := ba.Realloc(p16[128], 16, 32, false)
	if err != nil || r4k32 == p16[128] || ba.MetadataBytes() != meta4K-16 || bl.Stats().Metadata != ba.MetadataBytes() {
		t.Fatalf("4 KiB 16B->32B Realloc mismatch: err=%v ref=%v->%v meta=%d->%d", err, p16[128], r4k32, meta4K, ba.MetadataBytes())
	}
	ba.Free(r4k32)
	freeSlice(ba, hold32)

	// 3) Single-page CompactSnapshot (1-word liveBits) neither reclassifies into 2-word class nor enters spareSmall.
	ca := arena.New()
	defer ca.Close()
	c32 := allocN(ca, 64, 32)
	ca.CompactSnapshot()
	anchor := allocN(ca, 1, 128)[0]
	freeSlice(ca, c32[1:])
	if _, rm, ok := ca.ReallocCost(c32[0], 16); !ok || rm != 8 {
		t.Fatalf("compacted single-page 32B->16B ReallocCost metaDelta=%d ok=%v, want (8,true)", rm, ok)
	}
	ca.Free(c32[0])
	freeSlice(ca, allocN(ca, 128, 16))
	ca.Free(anchor)
}

func TestCompactSnapshotAndCloneSnapshot(t *testing.T) {
	// Empty and large-only CompactSnapshot must be safe no-ops.
	empty := arena.New()
	empty.CompactSnapshot()
	if empty.BackingBytes() != 0 || empty.ActivePages() != 0 {
		t.Fatalf("empty CompactSnapshot corrupted state: backing=%d pages=%d", empty.BackingBytes(), empty.ActivePages())
	}

	src := arena.New()
	defer src.Close()

	// Populate multiple size classes, leaving one freed slot in class 64B to test freeHead preservation.
	r16, err := src.AllocZeroed(16)
	if err != nil {
		t.Fatal(err)
	}
	copy(src.Bytes(r16, 16), "0123456789abcdef")

	r64a, err := src.AllocZeroed(64)
	if err != nil {
		t.Fatal(err)
	}
	copy(src.Bytes(r64a, 12), "keep-slot-64")
	r64free, err := src.AllocZeroed(64)
	if err != nil {
		t.Fatal(err)
	}
	r64b, err := src.AllocZeroed(64)
	if err != nil {
		t.Fatal(err)
	}
	copy(src.Bytes(r64b, 12), "tail-slot-64")
	src.Free(r64free)

	r512, err := src.AllocZeroed(512)
	if err != nil {
		t.Fatal(err)
	}
	copy(src.Bytes(r512, 10), "slot-512-x")

	rLarge, err := src.AllocZeroed(40000)
	if err != nil {
		t.Fatal(err)
	}
	copy(src.Bytes(rLarge, 10), "large-span")

	beforeBacking := src.BackingBytes()
	src.CompactSnapshot()
	afterBacking := src.BackingBytes()
	// Exact bumped prefix: 16B + 3*64B (192B) + 512B + 40000B large span = 40720B.
	if afterBacking != 16+192+512+40000 {
		t.Fatalf("CompactSnapshot BackingBytes=%d, want %d (before=%d)", afterBacking, 16+192+512+40000, beforeBacking)
	}
	if !bytes.Equal(src.Bytes(r16, 16), []byte("0123456789abcdef")) ||
		!bytes.Equal(src.Bytes(r64a, 12), []byte("keep-slot-64")) ||
		!bytes.Equal(src.Bytes(r64b, 12), []byte("tail-slot-64")) ||
		!bytes.Equal(src.Bytes(r512, 10), []byte("slot-512-x")) ||
		!bytes.Equal(src.Bytes(rLarge, 10), []byte("large-span")) {
		t.Fatalf("CompactSnapshot corrupted live slot contents")
	}

	// Clone compacted snapshot and verify complete isolation, free-list reuse, and fresh runtime page growth.
	clone := src.CloneSnapshot()
	defer clone.Close()
	if clone.BackingBytes() != afterBacking || clone.AllocBytes() != src.AllocBytes() || clone.LiveObjects() != src.LiveObjects() {
		t.Fatalf("clone stats mismatch: got (backing=%d alloc=%d live=%d) want (%d %d %d)",
			clone.BackingBytes(), clone.AllocBytes(), clone.LiveObjects(), afterBacking, src.AllocBytes(), src.LiveObjects())
	}
	if clone.PtrSmall(r16) != clone.Ptr(r16) || clone.PtrFast(r16) != clone.Ptr(r16) || clone.PtrSmall(r16) == src.PtrSmall(r16) {
		t.Fatalf("clone PtrSmall/PtrFast mismatch or aliased src")
	}
	if clone.PtrFast(rLarge) != clone.Ptr(rLarge) || !bytes.Equal(clone.Bytes(rLarge, 10), []byte("large-span")) {
		t.Fatalf("clone large span mismatch: %q", clone.Bytes(rLarge, 10))
	}
	copy(clone.Bytes(rLarge, 10), "MUTATED_LG")
	if !bytes.Equal(src.Bytes(rLarge, 10), []byte("large-span")) {
		t.Fatalf("mutating clone large span affected src: %q", src.Bytes(rLarge, 10))
	}

	// First 64B alloc in clone must reuse preserved r64free slot without opening a new page.
	reused, err := clone.AllocZeroed(64)
	if err != nil {
		t.Fatal(err)
	}
	if reused != r64free {
		t.Fatalf("expected clone to reuse freed slot %v, got %v", r64free, reused)
	}
	if clone.ActivePages() != 3 {
		t.Fatalf("expected 3 active pages after reusing freed slot, got %d", clone.ActivePages())
	}

	// Next 64B alloc has no room in the compacted 64B page -> opens a fresh progressive 2 KiB runtime page.
	fresh64, err := clone.AllocZeroed(64)
	if err != nil {
		t.Fatal(err)
	}
	if clone.ActivePages() != 4 || clone.BackingBytes() != afterBacking+2048 {
		t.Fatalf("expected fresh 2 KiB runtime page: pages=%d backing=%d want %d",
			clone.ActivePages(), clone.BackingBytes(), afterBacking+2048)
	}
	copy(clone.Bytes(fresh64, 9), "fresh-run")
	copy(clone.Bytes(r16, 4), "XXXX")
	if !bytes.Equal(src.Bytes(r16, 16), []byte("0123456789abcdef")) {
		t.Fatalf("mutating compacted clone corrupted template src")
	}

	// Freeing one sub-page of a shared flat slab reduces ActivePages, while BackingBytes
	// continues to account for the full shared flat slab until its final surviving sub-page is freed.
	clone.Free(r16)
	if clone.ActivePages() != 3 || clone.BackingBytes() != afterBacking+2048 {
		t.Fatalf("after freeing 1 of 3 shared sub-pages: pages=%d backing=%d want (3, %d)",
			clone.ActivePages(), clone.BackingBytes(), afterBacking+2048)
	}

	// Free the remaining objects on the other two shared sub-pages -> shared flat slab bytes are now released,
	// leaving only the standalone 2 KiB runtime page holding fresh64 plus the 40000B large span.
	clone.Free(r64a)
	clone.Free(reused)
	clone.Free(r64b)
	if clone.ActivePages() != 2 || clone.BackingBytes() != afterBacking+2048 {
		t.Fatalf("after freeing 2 of 3 shared sub-pages: pages=%d backing=%d want (2, %d)",
			clone.ActivePages(), clone.BackingBytes(), afterBacking+2048)
	}
	clone.Free(r512)
	if clone.ActivePages() != 1 || clone.BackingBytes() != 2048+40000 {
		t.Fatalf("after releasing final shared sub-page: pages=%d backing=%d want (1, %d)",
			clone.ActivePages(), clone.BackingBytes(), 2048+40000)
	}
	clone.Free(rLarge)
	clone.Free(fresh64)
	if clone.ActivePages() != 0 || clone.BackingBytes() != 0 {
		t.Fatalf("after freeing all pages: pages=%d backing=%d want (0, 0)",
			clone.ActivePages(), clone.BackingBytes())
	}
}

func TestFastPtrAccessorsAndWholePageReclamation(t *testing.T) {
	a := arena.New()
	defer a.Close()

	if a.PtrSmall(arena.NullRef) != nil || a.PtrFast(arena.NullRef) != nil {
		t.Fatalf("expected nil for NullRef")
	}
	if arena.SliceFast[uint64](a, arena.NullRef, 0, 0) != nil {
		t.Fatalf("expected nil for zero-length SliceFast")
	}

	rSmall, err := a.AllocGCInTx(nil, int(unsafe.Sizeof(testNode{})), 3, arena.MarkWhite0)
	if err != nil {
		t.Fatal(err)
	}
	rLarge, err := a.AllocZeroed(arena.MaxSmallSize + 1024)
	if err != nil {
		t.Fatal(err)
	}

	if a.PtrSmall(rSmall) != a.Ptr(rSmall) {
		t.Fatalf("PtrSmall != Ptr for slab ref")
	}
	if arena.PtrInPages(a.PagePtrs(), rSmall) != a.Ptr(rSmall) {
		t.Fatalf("PtrInPages != Ptr for slab ref")
	}
	if a.PtrFast(rSmall) != a.Ptr(rSmall) || a.PtrFast(rLarge) != a.Ptr(rLarge) {
		t.Fatalf("PtrFast mismatch for small/large refs")
	}

	node := arena.AsSmall[testNode](a, rSmall)
	node.value = 0x123456789ABCDEF
	if got := arena.AsFast[testNode](a, rSmall).value; got != node.value {
		t.Fatalf("AsFast read %x, want %x", got, node.value)
	}

	arr := arena.SliceFast[uint64](a, rLarge, 8, 128)
	for i := range arr {
		arr[i] = uint64(i*7 + 1)
	}
	checked := arena.Slice[uint64](a, rLarge, 8, 128)
	for i, v := range checked {
		if v != uint64(i*7+1) {
			t.Fatalf("SliceFast mismatch at %d: got %d want %d", i, v, i*7+1)
		}
	}

	// Passing a large ObjRef to PtrSmall must panic via pagePtrs bounds check (never alias a slab page).
	func() {
		defer func() {
			if recover() == nil {
				t.Fatalf("expected PtrSmall(largeRef) to panic")
			}
		}()
		_ = a.PtrSmall(rLarge)
	}()

	// Allocate two full pages of 32 KiB slabs (2 slots per page => 4 slots across 2 pages),
	// free both pages, drop sparePage, and confirm pagePtrs does NOT retain either freed page.
	a.Free(rSmall)
	a.Free(rLarge)
	var wp1, wp2 weak.Pointer[byte]
	func() {
		var refs [4]arena.ObjRef
		for i := range refs {
			r, err := a.AllocZeroed(arena.MaxSmallSize)
			if err != nil {
				t.Fatal(err)
			}
			refs[i] = r
		}
		wp1 = weak.Make((*byte)(a.PtrSmall(refs[0])))
		wp2 = weak.Make((*byte)(a.PtrSmall(refs[2])))
		for _, r := range refs {
			a.Free(r)
		}
	}()
	a.ReleaseSpare()
	if a.ActivePages() != 0 || a.BackingBytes() != 0 {
		t.Fatalf("expected 0 active pages after freeing all slabs, got pages=%d backing=%d",
			a.ActivePages(), a.BackingBytes())
	}
	reclaimed := false
	for range 20 {
		runtime.GC()
		if wp1.Value() == nil && wp2.Value() == nil {
			reclaimed = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !reclaimed {
		t.Fatalf("pagePtrs retained freed slab pages: wp1=%v wp2=%v", wp1.Value() != nil, wp2.Value() != nil)
	}
}

func TestArenaCloseReleasesBackingSlicesWhileReachable(t *testing.T) {
	a := arena.New()

	var wpSlab, wpLarge weak.Pointer[byte]
	func() {
		rSmall, err := a.AllocZeroed(64)
		if err != nil {
			t.Fatal(err)
		}
		rLarge, err := a.AllocZeroed(arena.MaxSmallSize + 4096)
		if err != nil {
			t.Fatal(err)
		}
		wpSlab = weak.Make(&a.Bytes(rSmall, 64)[0])
		wpLarge = weak.Make(&a.Bytes(rLarge, 64)[0])
	}()

	// Close while keeping a reachable; Go GC must reclaim prior slab and large span buffers.
	a.Close()
	if a.BackingBytes() != 0 || a.LiveObjects() != 0 || a.ActivePages() != 0 || a.ActiveLargeSpans() != 0 {
		t.Fatalf("post-Close accounting non-zero: backing=%d live=%d pages=%d large=%d",
			a.BackingBytes(), a.LiveObjects(), a.ActivePages(), a.ActiveLargeSpans())
	}

	reclaimed := false
	for range 20 {
		runtime.GC()
		if wpSlab.Value() == nil && wpLarge.Value() == nil {
			reclaimed = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !reclaimed {
		t.Fatalf("Close retained backing buffers while Arena stayed reachable: slabAlive=%v largeAlive=%v",
			wpSlab.Value() != nil, wpLarge.Value() != nil)
	}

	// Reusing the closed Arena must lazily re-initialize cleanly.
	rReuse, err := a.AllocZeroed(32)
	if err != nil {
		t.Fatalf("Alloc after Close failed: %v", err)
	}
	if !a.IsLive(rReuse) || a.LiveObjects() != 1 {
		t.Fatalf("post-Close reuse invalid: live=%v count=%d", a.IsLive(rReuse), a.LiveObjects())
	}
	a.Close()
	runtime.KeepAlive(a)
}

func TestRandomizedAllocFreeFuzzProperty(t *testing.T) {
	a := arena.New()
	defer a.Close()

	rng := rand.New(rand.NewPCG(42, 99))
	type entry struct {
		ref  arena.ObjRef
		size int
		tag  uint64
	}
	live := make([]entry, 0, 512)
	var expectedBytes int64

	for step := range 20000 {
		if len(live) == 0 || (len(live) < 400 && rng.IntN(100) < 58) {
			var sz int
			switch rng.IntN(10) {
			case 0:
				sz = arena.MaxSmallSize + 1 + rng.IntN(40000)
			case 1, 2:
				sz = 1025 + rng.IntN(arena.MaxSmallSize-1025)
			default:
				sz = 16 + rng.IntN(1024)
			}
			ref, err := a.Alloc(sz)
			if err != nil {
				t.Fatalf("step %d Alloc(%d) failed: %v", step, sz, err)
			}
			tag := uint64(step) + 1
			buf := a.Bytes(ref, sz)
			binary.LittleEndian.PutUint64(buf[0:8], tag)
			binary.LittleEndian.PutUint64(buf[sz-8:sz], ^tag)
			expectedBytes += int64(a.SlotSize(ref))
			live = append(live, entry{ref: ref, size: sz, tag: tag})
		} else {
			idx := rng.IntN(len(live))
			e := live[idx]
			buf := a.Bytes(e.ref, e.size)
			if binary.LittleEndian.Uint64(buf[0:8]) != e.tag || binary.LittleEndian.Uint64(buf[e.size-8:e.size]) != ^e.tag {
				t.Fatalf("step %d memory corruption in ref=%v size=%d", step, e.ref, e.size)
			}
			expectedBytes -= int64(a.SlotSize(e.ref))
			a.Free(e.ref)
			live[idx] = live[len(live)-1]
			live = live[:len(live)-1]
		}
		if a.AllocBytes() != expectedBytes || a.LiveObjects() != int64(len(live)) {
			t.Fatalf("step %d accounting drift: got (%d,%d), want (%d,%d)",
				step, a.AllocBytes(), a.LiveObjects(), expectedBytes, len(live))
		}
	}

	for _, e := range live {
		buf := a.Bytes(e.ref, e.size)
		if binary.LittleEndian.Uint64(buf[0:8]) != e.tag || binary.LittleEndian.Uint64(buf[e.size-8:e.size]) != ^e.tag {
			t.Fatalf("final check memory corruption in ref=%v size=%d", e.ref, e.size)
		}
		a.Free(e.ref)
	}
	if a.AllocBytes() != 0 || a.LiveObjects() != 0 || a.ActivePages() != 0 || a.ActiveLargeSpans() != 0 {
		t.Fatalf("post-drain leak: alloc=%d live=%d pages=%d large=%d",
			a.AllocBytes(), a.LiveObjects(), a.ActivePages(), a.ActiveLargeSpans())
	}
}

func TestGoRefsGenerationalSafetyAndGCReclamation(t *testing.T) {
	g := arena.NewGoRefs()

	type payload struct {
		id   int
		data [64]byte
	}
	p1 := &payload{id: 101}
	wp1 := weak.Make(p1)

	h1, err := g.Alloc(p1)
	if err != nil {
		t.Fatalf("Alloc(p1): %v", err)
	}
	p1 = nil // only GoRefs keeps payload alive now
	if h1.IsNull() || g.LiveCount() != 1 {
		t.Fatalf("unexpected handle %v live=%d", h1, g.LiveCount())
	}

	// Run Go GC: GoRefs MUST keep p1 alive (no dangling pointer!).
	runtime.GC()
	runtime.GC()
	if wp1.Value() == nil {
		t.Fatalf("GoRefs failed to keep payload alive across Go GC")
	}
	got, ok := g.Get(h1)
	if !ok || got.(*payload).id != 101 {
		t.Fatalf("Get(h1) = (%v, %v), want id=101", got, ok)
	}
	got = nil

	// Free h1: double-free must return false, stale handle must fail Get/Set.
	if !g.Free(h1) {
		t.Fatalf("Free(h1) returned false")
	}
	if g.Free(h1) {
		t.Fatalf("double Free(h1) must return false")
	}
	if _, ok := g.Get(h1); ok {
		t.Fatalf("stale Get(h1) succeeded after Free")
	}
	if g.Set(h1, "x") {
		t.Fatalf("stale Set(h1) succeeded after Free")
	}

	// Allocate into the recycled slot: new handle must have a different generation so h1 stays invalid!
	h2, err := g.Alloc("reused")
	if err != nil {
		t.Fatalf("Alloc(reused): %v", err)
	}
	if h2 == h1 {
		t.Fatalf("ABA violation: reused handle %v equals freed handle %v", h2, h1)
	}
	if _, ok := g.Get(h1); ok {
		t.Fatalf("stale handle h1 resolved after slot reuse by h2")
	}
	if v, ok := g.Get(h2); !ok || v != "reused" {
		t.Fatalf("Get(h2) = (%v, %v), want reused", v, ok)
	}

	// Verify Go GC reclaims p1 now that h1 is freed.
	reclaimed := false
	for range 20 {
		runtime.GC()
		if wp1.Value() == nil {
			reclaimed = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !reclaimed {
		t.Fatalf("payload was not reclaimed by Go GC after GoRefs.Free")
	}

	// Nil interface payload is valid and distinguishable from freed handle.
	hNil, err := g.Alloc(nil)
	if err != nil {
		t.Fatalf("Alloc(nil): %v", err)
	}
	if v, ok := g.Get(hNil); !ok || v != nil {
		t.Fatalf("Get(hNil) = (%v, %v), want (nil, true)", v, ok)
	}
	if !g.Set(hNil, 42) {
		t.Fatalf("Set(hNil, 42) returned false")
	}
	if v, ok := g.Get(hNil); !ok || v != 42 {
		t.Fatalf("Get(hNil) after Set = (%v, %v), want (42, true)", v, ok)
	}

	// ClearAll releases all handles and invalidates them.
	p2 := &payload{id: 202}
	wp2 := weak.Make(p2)
	h3, err := g.Alloc(p2)
	if err != nil {
		t.Fatalf("Alloc(p2): %v", err)
	}
	p2 = nil
	g.ClearAll()
	if g.LiveCount() != 0 {
		t.Fatalf("LiveCount after ClearAll = %d, want 0", g.LiveCount())
	}
	if _, ok := g.Get(h2); ok {
		t.Fatalf("h2 still valid after ClearAll")
	}
	if _, ok := g.Get(h3); ok {
		t.Fatalf("h3 still valid after ClearAll")
	}
	reclaimed = false
	for range 20 {
		runtime.GC()
		if wp2.Value() == nil {
			reclaimed = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !reclaimed {
		t.Fatalf("p2 was not reclaimed by Go GC after ClearAll")
	}
}

// BenchmarkMultiVMGoGCScan compares Go runtime.GC() latency across 256 independent VMs
// holding 2,000 linked nodes each (512,000 live objects total):
//   - NoscanArena: 256 independent []byte Arenas (ptrdata == 0 -> Go GC scans O(1) per VM)
//   - GoHeapGraph: 256 Go-pointer-linked graphs (Go GC scans 512,000 pointer-bearing structs)
func BenchmarkMultiVMGoGCScan(b *testing.B) {
	const (
		numVMs        = 256
		nodesPerVM    = 2000
		nodeSizeBytes = int(unsafe.Sizeof(testNode{}))
	)

	b.Run("NoscanArena", func(b *testing.B) {
		arenas := make([]*arena.Arena, numVMs)
		for i := range numVMs {
			a := arena.New()
			var prev arena.ObjRef
			for j := range nodesPerVM {
				ref, err := a.AllocGCInTx(nil, nodeSizeBytes, 1, arena.MarkWhite0)
				if err != nil {
					b.Fatal(err)
				}
				n := arena.As[testNode](a, ref)
				n.left = prev
				n.value = int64(j)
				prev = ref
			}
			arenas[i] = a
		}
		defer func() {
			for _, a := range arenas {
				a.Close()
			}
		}()
		runtime.GC()
		b.ResetTimer()
		for b.Loop() {
			runtime.GC()
		}
		runtime.KeepAlive(arenas)
	})

	type goNode struct {
		left  *goNode
		right *goNode
		value int64
	}
	b.Run("GoHeapGraph", func(b *testing.B) {
		roots := make([]*goNode, numVMs)
		for i := range numVMs {
			var prev *goNode
			for j := range nodesPerVM {
				n := &goNode{left: prev, value: int64(j)}
				prev = n
			}
			roots[i] = prev
		}
		runtime.GC()
		b.ResetTimer()
		for b.Loop() {
			runtime.GC()
		}
		runtime.KeepAlive(roots)
	})
}

func BenchmarkArenaPtrDeref(b *testing.B) {
	a := arena.New()
	defer a.Close()

	const n = 256
	refs := make([]arena.ObjRef, n)
	for i := range n {
		ref, err := a.AllocGCInTx(nil, int(unsafe.Sizeof(testNode{})), 1, arena.MarkWhite0)
		if err != nil {
			b.Fatal(err)
		}
		arena.AsSmall[testNode](a, ref).value = int64(i + 1)
		refs[i] = ref
	}

	b.Run("Ptr", func(b *testing.B) {
		var sum int64
		for i := 0; b.Loop(); i++ {
			sum += (*testNode)(a.Ptr(refs[i&(n-1)])).value
		}
		if sum == 0 {
			b.Fatal(sum)
		}
	})

	b.Run("PtrFast", func(b *testing.B) {
		var sum int64
		for i := 0; b.Loop(); i++ {
			sum += (*testNode)(a.PtrFast(refs[i&(n-1)])).value
		}
		if sum == 0 {
			b.Fatal(sum)
		}
	})

	b.Run("PtrSmall", func(b *testing.B) {
		var sum int64
		for i := 0; b.Loop(); i++ {
			sum += arena.AsSmall[testNode](a, refs[i&(n-1)]).value
		}
		if sum == 0 {
			b.Fatal(sum)
		}
	})

	b.Run("PtrInPages", func(b *testing.B) {
		pagePtrs := a.PagePtrs()
		var sum int64
		for i := 0; b.Loop(); i++ {
			sum += (*testNode)(arena.PtrInPages(pagePtrs, refs[i&(n-1)])).value
		}
		if sum == 0 {
			b.Fatal(sum)
		}
	})
}

func TestArenaAllocBoundsNoArtificial1GiBCap(t *testing.T) {
	a := arena.New()
	defer a.Close()

	// No artificial 1 GiB cap when limit == 0 on 64-bit platforms (preflight via AllocCost without allocating GiB).
	if ^uint(0)>>63 == 1 {
		if _, _, ok := a.AllocCost((1 << 30) + 8); !ok {
			t.Fatal("AllocCost(1GiB+8) should succeed when unlimited on 64-bit")
		}
		if _, _, ok := a.AllocCost(arena.MaxAllocSize); !ok {
			t.Fatal("AllocCost(MaxAllocSize) should succeed when unlimited")
		}
	}

	// Sizes exceeding MaxAllocSize or overflowing alignment must fail with ErrOutOfMemory.
	if _, err := a.Alloc(arena.MaxAllocSize + 1); !errors.Is(err, arena.ErrOutOfMemory) {
		t.Fatalf("Alloc(MaxAllocSize+1) = %v, want ErrOutOfMemory", err)
	}
	if _, err := a.Alloc(math.MaxInt); !errors.Is(err, arena.ErrOutOfMemory) {
		t.Fatalf("Alloc(math.MaxInt) = %v, want ErrOutOfMemory", err)
	}
	if cls, sz := arena.SizeClassFor(arena.MaxAllocSize); cls != arena.LargeClass || sz != arena.MaxAllocSize {
		t.Fatalf("SizeClassFor(MaxAllocSize) = (%d, %d), want (%d, %d)", cls, sz, arena.LargeClass, arena.MaxAllocSize)
	}

	// Explicit memory limit is strictly enforced.
	a.SetLimit(1 << 20)
	if _, err := a.Alloc((1 << 20) + 8); !errors.Is(err, arena.ErrOutOfMemory) {
		t.Fatalf("Alloc(>limit) = %v, want ErrOutOfMemory", err)
	}
}

func TestFreeAtLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
		keep bool
	}{
		{"same-page", 64, true},
		{"last-slot", 64, false},
		{"large", arena.MaxSmallSize + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := arena.New()
			alloc := func(a *arena.Arena) arena.ObjRef {
				r, err := a.Alloc(tc.size)
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			r := alloc(a)
			var live arena.ObjRef
			if tc.keep {
				live = alloc(a)
			}
			a.SetLimit(a.AllocBytes())
			// AllocsPerRun warms up once. Use a separate snapshot for that call.
			current := a.CloneSnapshot()
			if n := testing.AllocsPerRun(1, func() {
				current.Free(r)
				current = a
			}); n != 0 {
				t.Fatalf("first Free allocated %v times", n)
			}
			if a.IsLive(r) || a.IsLive(live) != tc.keep || a.AllocBytes() != int64(a.SlotSize(live)) {
				t.Fatal("incorrect liveness or accounting after Free")
			}
			clone := a.CloneSnapshot()
			if alloc(clone) != r || a.IsLive(r) || alloc(a) != r {
				t.Fatal("snapshot and source must reuse the same ID independently")
			}
		})
	}
}

type testEmergencyGC struct{ fn func() }

func (e *testEmergencyGC) CollectEmergency() {
	if e.fn != nil {
		e.fn()
	}
}

func TestLedgerReallocReplaceAndEmergencyGC(t *testing.T) {
	a := arena.New()
	defer a.Close()
	var l arena.Ledger
	l.Init(a.AllocBytes(), a.MetadataBytes())
	a.BindLedger(&l)

	inGCProbe := false
	var inGCErr error
	c := arena.NewCollector(a, arena.Callbacks{
		MarkRoots: func(_ *arena.Collector) {
			if !inGCProbe {
				return
			}
			inGCProbe = false
			_, inGCErr = a.Alloc(64)
		},
	})
	l.BindCollector(c)
	l.SetReady(true)

	// 1. Realloc: same-class reuse, 1B-short rollback, exact-fit grow, shrink over limit, 0-free.
	r, err := a.AllocZeroed(64)
	if err != nil {
		t.Fatal(err)
	}
	copy(a.Bytes(r, 16), "hello-realloc!!!")
	if same, err := a.Realloc(r, 5, 56, true); err != nil || same != r || string(a.Bytes(same, 6)) != "hello\x00" {
		t.Fatalf("same-class Realloc failed: ref=%v err=%v", same, err)
	}
	growSz := arena.MaxSmallSize + 4096
	liveD, metaD, ok := a.ReallocCost(r, growSz)
	if !ok || liveD <= 0 {
		t.Fatalf("ReallocCost grow = (%d,%d,%v)", liveD, metaD, ok)
	}
	base := l.Used()
	l.SetLimit(base + liveD + metaD - 1)
	if _, err := a.Realloc(r, 5, growSz, true); !errors.Is(err, arena.ErrOutOfMemory) || !a.IsLive(r) || l.Used() != base || l.Stats().Reserved != 0 {
		t.Fatalf("1B-short Realloc rollback failed: err=%v used=%d", err, l.Used())
	}
	l.SetLimit(base + liveD + metaD)
	grown, err := a.Realloc(r, 5, growSz, true)
	if err != nil || a.IsLive(r) || string(a.Bytes(grown, 6)) != "hello\x00" || l.Used() != base+liveD+metaD {
		t.Fatalf("exact-fit Realloc grow mismatch: err=%v used=%d", err, l.Used())
	}
	l.SetLimit(1)
	usedBefore := l.Used()
	sLive, sMeta, _ := a.ReallocCost(grown, 128)
	shrunk, err := a.Realloc(grown, 5, 128, false)
	if err != nil || string(a.Bytes(shrunk, 5)) != "hello" || l.Used()-usedBefore != sLive+sMeta {
		t.Fatalf("Realloc shrink over limit failed: err=%v usedD=%d", err, l.Used()-usedBefore)
	}
	usedBefore = l.Used()
	fLive, fMeta := a.FreeCredit(shrunk)
	if ref, err := a.Realloc(shrunk, 0, 0, false); err != nil || ref != arena.NullRef || l.Used()-usedBefore != -(fLive+fMeta) {
		t.Fatalf("Realloc(0) failed: ref=%v err=%v usedD=%d", ref, err, l.Used()-usedBefore)
	}

	// 2. Temporary, ReserveTx, and ReplaceCost same-page bitmap accuracy.
	l.SetLimit(l.Used() + 1024)
	if !l.AddTemporary(512) || l.Stats().Temporary != 512 {
		t.Fatalf("AddTemporary mismatch: %+v", l.Stats())
	}
	tx, ok := l.BeginReserveNoGC(256, 0)
	if !ok || l.Stats().Reserved != 256 || l.AddTemporary(300) {
		t.Fatalf("ReserveTx mismatch: %+v", l.Stats())
	}
	tx.Release(&l)
	l.SubTemporary(512)
	l.SetLimit(0)
	soleRef, err := a.Alloc(160)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, fl, fm, rok := a.ReplaceCost([]int{160, 16}, []arena.ObjRef{soleRef}); !rok || fl != 160 || fm != 0 {
		t.Fatalf("ReplaceCost same-page credit = (%d,%d,%v), want (160,0,true)", fl, fm, rok)
	}

	// 3. Emergency GC gates: !ready, stopEm, inGC, max-once non-reentrant, and retry success.
	emCalls := 0
	var reenterErr error
	reclaim := arena.NullRef
	l.BindEmergencyGC(&testEmergencyGC{fn: func() {
		emCalls++
		_, reenterErr = a.Alloc(64)
		if reclaim != arena.NullRef {
			a.Free(reclaim)
			reclaim = arena.NullRef
		}
	}})
	l.SetLimit(l.Used())
	l.SetReady(false)
	if _, err := a.Alloc(64); !errors.Is(err, arena.ErrOutOfMemory) || emCalls != 0 {
		t.Fatalf("!ready triggered emergency GC: calls=%d err=%v", emCalls, err)
	}
	l.SetReady(true)
	l.EnterStopEmergency()
	if _, err := a.Alloc(64); !errors.Is(err, arena.ErrOutOfMemory) || emCalls != 0 {
		t.Fatalf("stopEm triggered emergency GC: calls=%d err=%v", emCalls, err)
	}
	l.LeaveStopEmergency()
	inGCProbe = true
	c.Full(false)
	if !errors.Is(inGCErr, arena.ErrOutOfMemory) || emCalls != 0 {
		t.Fatalf("inGC triggered emergency GC: calls=%d err=%v", emCalls, inGCErr)
	}
	if _, err := a.Alloc(64); !errors.Is(err, arena.ErrOutOfMemory) || emCalls != 1 || !errors.Is(reenterErr, arena.ErrOutOfMemory) {
		t.Fatalf("failing retry: calls=%d reenterErr=%v err=%v", emCalls, reenterErr, err)
	}
	reclaim, emCalls, reenterErr = soleRef, 0, nil
	ref, err := a.Alloc(64)
	if err != nil || emCalls != 1 || !errors.Is(reenterErr, arena.ErrOutOfMemory) {
		t.Fatalf("succeeding retry: calls=%d reenterErr=%v err=%v", emCalls, reenterErr, err)
	}
	l.SetLimit(0)
	a.Free(ref)
	if st := l.Stats(); st.Live != a.AllocBytes() || st.Metadata != a.MetadataBytes() || st.Reserved != 0 || l.Used() != st.Used() {
		t.Fatalf("post-free invariants mismatch: %+v", st)
	}
}

func TestArenaIndexShrinkAndPreservation(t *testing.T) {
	a := arena.New()
	defer a.Close()
	var l arena.Ledger
	l.Init(a.AllocBytes(), a.MetadataBytes())
	a.BindLedger(&l)

	allocN := func(n, sz int, base byte) []arena.ObjRef {
		refs := make([]arena.ObjRef, n)
		for i := range refs {
			ref, err := a.AllocZeroed(sz)
			if err != nil {
				t.Fatal(err)
			}
			a.Bytes(ref, 8)[0] = base + byte(i)
			refs[i] = ref
		}
		return refs
	}
	slabs := allocN(36, arena.MaxSmallSize, 1)
	larges := allocN(20, arena.MaxSmallSize+64, 100)
	peakPageCap, peakLargeCap := cap(a.PagePtrs()), cap(a.LargeSpans())
	if peakPageCap <= 8 || peakLargeCap <= 4 || l.Stats().Metadata != a.MetadataBytes() {
		t.Fatalf("expected index growth: pages=%d large=%d meta=%d ledger=%d", peakPageCap, peakLargeCap, a.MetadataBytes(), l.Stats().Metadata)
	}

	// Keep low/high anchors with freed middle holes to exercise freePage and freeLarge rebuild.
	keepSlab0, keepSlab3, keepLarge0, keepLarge2 := slabs[0], slabs[3], larges[0], larges[2]
	a.Free(slabs[1])
	a.Free(slabs[2])
	for _, ref := range slabs[4:] {
		a.Free(ref)
	}
	a.Free(larges[1])
	for _, ref := range larges[3:] {
		a.Free(ref)
	}

	usedBefore, metaBefore := l.Used(), a.MetadataBytes()
	l.SetLimit(usedBefore)
	if a.ShrinkIndex() || a.ShrinkIndex() || a.MetadataBytes() != metaBefore || l.Used() != usedBefore {
		t.Fatalf("arm/0-headroom ShrinkIndex mutated state: meta %d->%d used %d->%d", metaBefore, a.MetadataBytes(), usedBefore, l.Used())
	}
	l.SetLimit(usedBefore + 4096)
	if !a.ShrinkIndex() || cap(a.PagePtrs()) >= peakPageCap || cap(a.LargeSpans()) >= peakLargeCap ||
		a.MetadataBytes() >= metaBefore || l.Stats().Metadata != a.MetadataBytes() || l.Used() != a.AllocBytes()+a.MetadataBytes() {
		t.Fatalf("post-shrink mismatch: pages %d->%d large %d->%d meta %d->%d ledger=%+v",
			peakPageCap, cap(a.PagePtrs()), peakLargeCap, cap(a.LargeSpans()), metaBefore, a.MetadataBytes(), l.Stats())
	}
	if !a.IsLive(keepSlab0) || a.Bytes(keepSlab0, 8)[0] != 1 || !a.IsLive(keepSlab3) || a.Bytes(keepSlab3, 8)[0] != 4 ||
		!a.IsLive(keepLarge0) || a.Bytes(keepLarge0, 8)[0] != 100 || !a.IsLive(keepLarge2) || a.Bytes(keepLarge2, 8)[0] != 102 ||
		a.IsLive(slabs[len(slabs)-1]) || a.IsLive(larges[len(larges)-1]) {
		t.Fatal("live/dead ObjRef invariants violated after ShrinkIndex")
	}

	l.SetLimit(0)
	if reused, err := a.AllocZeroed(arena.MaxSmallSize + 64); err != nil || reused != larges[1] {
		t.Fatalf("freeLarge hole reuse = (%v, %v), want %v", reused, err, larges[1])
	} else {
		a.Free(reused)
	}
	if reused, err := a.AllocZeroed(arena.MaxSmallSize); err != nil || reused != slabs[1] {
		t.Fatalf("freePage hole reuse = (%v, %v), want %v", reused, err, slabs[1])
	}
	a.Free(keepLarge2)
	a.CompactSnapshot()
	if len(a.LargeSpans()) != 2 || l.Stats().Metadata != a.MetadataBytes() {
		t.Fatalf("CompactSnapshot largeSpans len=%d meta=%d ledger=%d", len(a.LargeSpans()), a.MetadataBytes(), l.Stats().Metadata)
	}
}
