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

	// Free everything (including duplicate Free calls to verify double-free safety) and verify complete reclamation.
	for _, ref := range refs {
		if !a.IsLive(ref) {
			t.Fatalf("expected ref %v to be live before Free", ref)
		}
		a.Free(ref)
		if a.IsLive(ref) {
			t.Fatalf("expected ref %v to be dead after Free", ref)
		}
		a.Free(ref) // idempotent double-free must not corrupt accounting or free list
	}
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

	ref, err := a.AllocGC(int(unsafe.Sizeof(testNode{})), 7, arena.MarkWhite0)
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

	beforeBacking := src.BackingBytes()
	src.CompactSnapshot()
	afterBacking := src.BackingBytes()
	// Exact bumped prefix: 16B + 3*64B (192B) + 512B = 720B.
	if afterBacking != 16+192+512 {
		t.Fatalf("CompactSnapshot BackingBytes=%d, want %d (before=%d)", afterBacking, 16+192+512, beforeBacking)
	}
	if !bytes.Equal(src.Bytes(r16, 16), []byte("0123456789abcdef")) ||
		!bytes.Equal(src.Bytes(r64a, 12), []byte("keep-slot-64")) ||
		!bytes.Equal(src.Bytes(r64b, 12), []byte("tail-slot-64")) ||
		!bytes.Equal(src.Bytes(r512, 10), []byte("slot-512-x")) {
		t.Fatalf("CompactSnapshot corrupted live slot contents")
	}

	// Clone compacted snapshot and verify complete isolation, free-list reuse, and fresh runtime page growth.
	clone := src.CloneSnapshot()
	defer clone.Close()
	if clone.BackingBytes() != afterBacking || clone.AllocBytes() != src.AllocBytes() || clone.LiveObjects() != src.LiveObjects() {
		t.Fatalf("clone stats mismatch: got (backing=%d alloc=%d live=%d) want (%d %d %d)",
			clone.BackingBytes(), clone.AllocBytes(), clone.LiveObjects(), afterBacking, src.AllocBytes(), src.LiveObjects())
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
	// leaving only the standalone 2 KiB runtime page holding fresh64.
	clone.Free(r64a)
	clone.Free(reused)
	clone.Free(r64b)
	if clone.ActivePages() != 2 || clone.BackingBytes() != afterBacking+2048 {
		t.Fatalf("after freeing 2 of 3 shared sub-pages: pages=%d backing=%d want (2, %d)",
			clone.ActivePages(), clone.BackingBytes(), afterBacking+2048)
	}
	clone.Free(r512)
	if clone.ActivePages() != 1 || clone.BackingBytes() != 2048 {
		t.Fatalf("after releasing final shared sub-page: pages=%d backing=%d want (1, 2048)",
			clone.ActivePages(), clone.BackingBytes())
	}
	clone.Free(fresh64)
	if clone.ActivePages() != 0 || clone.BackingBytes() != 0 {
		t.Fatalf("after freeing all pages: pages=%d backing=%d want (0, 0)",
			clone.ActivePages(), clone.BackingBytes())
	}
}

func TestMemoryLimitEnforcement(t *testing.T) {
	a := arena.New()
	defer a.Close()

	a.SetLimit(256)
	var refs []arena.ObjRef
	for range 4 {
		ref, err := a.Alloc(64)
		if err != nil {
			t.Fatalf("expected allocation within 256B limit, got %v", err)
		}
		refs = append(refs, ref)
	}
	if _, err := a.Alloc(16); !errors.Is(err, arena.ErrOutOfMemory) {
		t.Fatalf("expected ErrOutOfMemory above limit, got %v", err)
	}
	if _, err := a.Alloc(40000); !errors.Is(err, arena.ErrOutOfMemory) {
		t.Fatalf("expected ErrOutOfMemory for oversized large span, got %v", err)
	}
	if _, err := a.Alloc(0); !errors.Is(err, arena.ErrOutOfMemory) {
		t.Fatalf("expected ErrOutOfMemory for zero size, got %v", err)
	}
	if _, err := a.Alloc(-8); !errors.Is(err, arena.ErrOutOfMemory) {
		t.Fatalf("expected ErrOutOfMemory for negative size, got %v", err)
	}

	// Free one 64B slot -> allocating a 64B slot must succeed again.
	a.Free(refs[0])
	if _, err := a.Alloc(64); err != nil {
		t.Fatalf("expected allocation after Free to succeed, got %v", err)
	}
}

func TestCloneSnapshotIndependence(t *testing.T) {
	src := arena.New()
	defer src.Close()

	r1, err := src.AllocZeroed(64)
	if err != nil {
		t.Fatal(err)
	}
	copy(src.Bytes(r1, 12), "hello moelua")

	rLarge, err := src.AllocZeroed(40000)
	if err != nil {
		t.Fatal(err)
	}
	copy(src.Bytes(rLarge, 10), "large-span")

	// Also exercise cloning a non-empty free list inside a slab page.
	rTemp, err := src.AllocZeroed(64)
	if err != nil {
		t.Fatal(err)
	}
	src.Free(rTemp)

	clone := src.CloneSnapshot()
	defer clone.Close()

	if clone.AllocBytes() != src.AllocBytes() || clone.LiveObjects() != src.LiveObjects() {
		t.Fatalf("clone accounting mismatch: (%d,%d) vs (%d,%d)",
			clone.AllocBytes(), clone.LiveObjects(), src.AllocBytes(), src.LiveObjects())
	}
	if !bytes.Equal(clone.Bytes(r1, 12), []byte("hello moelua")) {
		t.Fatalf("clone small bytes mismatch: %q", clone.Bytes(r1, 12))
	}
	if !bytes.Equal(clone.Bytes(rLarge, 10), []byte("large-span")) {
		t.Fatalf("clone large bytes mismatch: %q", clone.Bytes(rLarge, 10))
	}

	// Mutating clone must not affect src (and vice versa).
	copy(clone.Bytes(r1, 12), "MUTATED_CLON")
	copy(clone.Bytes(rLarge, 10), "MUTATED_LG")
	if !bytes.Equal(src.Bytes(r1, 12), []byte("hello moelua")) {
		t.Fatalf("mutating clone small slot affected src: %q", src.Bytes(r1, 12))
	}
	if !bytes.Equal(src.Bytes(rLarge, 10), []byte("large-span")) {
		t.Fatalf("mutating clone large span affected src: %q", src.Bytes(rLarge, 10))
	}

	// Reusing freed slot in clone must work independently.
	rReused, err := clone.AllocZeroed(64)
	if err != nil {
		t.Fatal(err)
	}
	if rReused != rTemp {
		t.Fatalf("expected clone free-list reuse of %v, got %v", rTemp, rReused)
	}

	// Verify fast pointer accessors on cloned Arena match Ptr() and stay isolated from src.
	if clone.PtrSmall(r1) != clone.Ptr(r1) || clone.PtrFast(r1) != clone.Ptr(r1) {
		t.Fatalf("clone PtrSmall/PtrFast mismatch on small ref")
	}
	if clone.PtrFast(rLarge) != clone.Ptr(rLarge) {
		t.Fatalf("clone PtrFast mismatch on large ref")
	}
	if clone.PtrSmall(r1) == src.PtrSmall(r1) {
		t.Fatalf("clone PtrSmall aliased src backing page")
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

	rSmall, err := a.AllocGC(int(unsafe.Sizeof(testNode{})), 3, arena.MarkWhite0)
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

	h1 := g.Alloc(p1)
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
	h2 := g.Alloc("reused")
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
	hNil := g.Alloc(nil)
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
	h3 := g.Alloc(p2)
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
				ref, err := a.AllocGC(nodeSizeBytes, 1, arena.MarkWhite0)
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
		ref, err := a.AllocGC(int(unsafe.Sizeof(testNode{})), 1, arena.MarkWhite0)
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

	// No artificial 1 GiB cap when limit == 0 on 64-bit platforms.
	if ^uint(0)>>63 == 1 {
		if !a.CanAlloc((1 << 30) + 8) {
			t.Fatal("CanAlloc(1GiB+8) should be true when unlimited on 64-bit")
		}
		if !a.CanAlloc(arena.MaxAllocSize) {
			t.Fatal("CanAlloc(MaxAllocSize) should be true when unlimited")
		}
	}

	// Sizes exceeding MaxAllocSize or overflowing alignment must fail with ErrOutOfMemory.
	if a.CanAlloc(arena.MaxAllocSize + 1) {
		t.Fatal("CanAlloc(MaxAllocSize+1) must be false")
	}
	if _, err := a.Alloc(arena.MaxAllocSize + 1); !errors.Is(err, arena.ErrOutOfMemory) {
		t.Fatalf("Alloc(MaxAllocSize+1) = %v, want ErrOutOfMemory", err)
	}
	if a.CanAlloc(math.MaxInt) {
		t.Fatal("CanAlloc(math.MaxInt) must be false")
	}
	if _, err := a.Alloc(math.MaxInt); !errors.Is(err, arena.ErrOutOfMemory) {
		t.Fatalf("Alloc(math.MaxInt) = %v, want ErrOutOfMemory", err)
	}
	if cls, sz := arena.SizeClassFor(arena.MaxAllocSize); cls != arena.LargeClass || sz != arena.MaxAllocSize {
		t.Fatalf("SizeClassFor(MaxAllocSize) = (%d, %d), want (%d, %d)", cls, sz, arena.LargeClass, arena.MaxAllocSize)
	}

	// Explicit memory limit is strictly enforced.
	a.SetLimit(1 << 20)
	if a.CanAlloc((1 << 20) + 8) {
		t.Fatal("CanAlloc(>limit) must be false")
	}
	if _, err := a.Alloc((1 << 20) + 8); !errors.Is(err, arena.ErrOutOfMemory) {
		t.Fatalf("Alloc(>limit) = %v, want ErrOutOfMemory", err)
	}
}

func TestArenaMetaBytesAndNextAllocMetaDelta(t *testing.T) {
	a := arena.New()
	defer a.Close()

	// Empty arena starts with non-negative metadata bytes.
	if got := a.MetaBytes(); got < 0 {
		t.Fatalf("initial MetaBytes = %d, want >= 0", got)
	}

	// Single small allocation: MetaBytes delta must match NextAllocMetaDelta exactly.
	before := a.MetaBytes()
	wantDelta := a.NextAllocMetaDelta(64)
	ref, err := a.Alloc(64)
	if err != nil {
		t.Fatalf("Alloc(64): %v", err)
	}
	after := a.MetaBytes()
	if gotDelta := after - before; gotDelta != wantDelta {
		t.Fatalf("small Alloc(64) MetaBytes delta = %d, want NextAllocMetaDelta = %d (before=%d after=%d)",
			gotDelta, wantDelta, before, after)
	}

	// Second allocation in the same slab page should have zero metadata delta.
	before2 := a.MetaBytes()
	wantDelta2 := a.NextAllocMetaDelta(64)
	ref2, err := a.Alloc(64)
	if err != nil {
		t.Fatalf("second Alloc(64): %v", err)
	}
	if gotDelta2 := a.MetaBytes() - before2; gotDelta2 != wantDelta2 {
		t.Fatalf("second Alloc(64) MetaBytes delta = %d, want %d", gotDelta2, wantDelta2)
	}

	// Large allocation: MetaBytes delta must match NextAllocMetaDelta exactly.
	beforeLarge := a.MetaBytes()
	wantLargeDelta := a.NextAllocMetaDelta(arena.MaxSmallSize + 128)
	lref, err := a.Alloc(arena.MaxSmallSize + 128)
	if err != nil {
		t.Fatalf("large Alloc: %v", err)
	}
	if gotLargeDelta := a.MetaBytes() - beforeLarge; gotLargeDelta != wantLargeDelta {
		t.Fatalf("large Alloc MetaBytes delta = %d, want %d", gotLargeDelta, wantLargeDelta)
	}

	// Batch delta across mixed small + large sizes.
	beforeBatch := a.MetaBytes()
	sizes := []int{32, 256, arena.MaxSmallSize + 64}
	wantBatchDelta := a.NextBatchMetaDelta(sizes...)
	refs := make([]arena.ObjRef, 0, len(sizes))
	for _, sz := range sizes {
		r, err := a.Alloc(sz)
		if err != nil {
			t.Fatalf("batch Alloc(%d): %v", sz, err)
		}
		refs = append(refs, r)
	}
	if gotBatchDelta := a.MetaBytes() - beforeBatch; gotBatchDelta != wantBatchDelta {
		t.Fatalf("batch MetaBytes delta = %d, want %d", gotBatchDelta, wantBatchDelta)
	}

	// Freeing everything + Close must bring MetaBytes to 0.
	a.Free(ref)
	a.Free(ref2)
	a.Free(lref)
	for _, r := range refs {
		a.Free(r)
	}
	a.Close()
	if got := a.MetaBytes(); got != 0 {
		t.Fatalf("MetaBytes after Close = %d, want 0", got)
	}
}

func TestArenaNextBatchMetaDeltaFragmentedPages(t *testing.T) {
	a := arena.New()
	defer a.Close()

	// Fill 3 pages of 64-byte slots: 32 + 64 + 128 = 224 slots.
	refs := make([]arena.ObjRef, 224)
	for i := range refs {
		r, err := a.Alloc(64)
		if err != nil {
			t.Fatalf("Alloc #%d: %v", i, err)
		}
		refs[i] = r
	}
	// Free 1 slot on page 0 and 1 slot on page 1 so the classAvail chain has 2 pages
	// with 1 free slot each (total 2 free slots across 2 fragmented pages).
	a.Free(refs[0])
	a.Free(refs[40])

	// Allocating 2 slots of 64B must reuse the 2 fragmented slots across the chain
	// without allocating a new page, so NextBatchMetaDelta(64, 64) must be 0.
	before := a.MetaBytes()
	wantDelta := a.NextBatchMetaDelta(64, 64)
	if wantDelta != 0 {
		t.Fatalf("NextBatchMetaDelta(64, 64) with 2 fragmented free slots = %d, want 0", wantDelta)
	}
	r1, err := a.Alloc(64)
	if err != nil {
		t.Fatalf("Alloc r1: %v", err)
	}
	r2, err := a.Alloc(64)
	if err != nil {
		t.Fatalf("Alloc r2: %v", err)
	}
	if gotDelta := a.MetaBytes() - before; gotDelta != wantDelta {
		t.Fatalf("actual MetaBytes delta = %d, want %d", gotDelta, wantDelta)
	}
	a.Free(r1)
	a.Free(r2)

	// Re-verify after TrimIdle on an empty arena: small-only batch must NOT charge largeSpans init.
	for i := range refs {
		if i == 0 || i == 40 {
			continue
		}
		a.Free(refs[i])
	}
	a.TrimIdle()
	beforeSmall := a.MetaBytes()
	wantSmallDelta := a.NextBatchMetaDelta(64, 64)
	s1, err := a.Alloc(64)
	if err != nil {
		t.Fatalf("post-TrimIdle Alloc(64) #1: %v", err)
	}
	s2, err := a.Alloc(64)
	if err != nil {
		t.Fatalf("post-TrimIdle Alloc(64) #2: %v", err)
	}
	if gotSmallDelta := a.MetaBytes() - beforeSmall; gotSmallDelta != wantSmallDelta {
		t.Fatalf("post-TrimIdle small batch MetaBytes delta = %d, want %d", gotSmallDelta, wantSmallDelta)
	}
	a.Free(s1)
	a.Free(s2)

	// Large-only batch on a fresh arena must NOT charge pages init.
	fresh := arena.New()
	defer fresh.Close()
	beforeFreshLarge := fresh.MetaBytes()
	wantFreshLargeDelta := fresh.NextBatchMetaDelta(arena.MaxSmallSize + 64)
	lr, err := fresh.Alloc(arena.MaxSmallSize + 64)
	if err != nil {
		t.Fatalf("fresh large Alloc: %v", err)
	}
	if gotFreshLargeDelta := fresh.MetaBytes() - beforeFreshLarge; gotFreshLargeDelta != wantFreshLargeDelta {
		t.Fatalf("fresh large MetaBytes delta = %d, want %d", gotFreshLargeDelta, wantFreshLargeDelta)
	}
	fresh.Free(lr)
}

func TestGoRefsNextAllocMetaDeltaAndClose(t *testing.T) {
	g := arena.NewGoRefs()

	handles := make([]arena.GoHandle, 0, 80)
	for i := range 80 {
		before := g.MetaBytes()
		want := g.NextAllocMetaDelta()
		h := g.Alloc(i)
		after := g.MetaBytes()
		if got := after - before; got != want {
			t.Fatalf("GoRefs.Alloc #%d MetaBytes delta = %d, want NextAllocMetaDelta = %d (before=%d after=%d)",
				i, got, want, before, after)
		}
		handles = append(handles, h)
	}

	// Free one handle and re-alloc: must reuse free slot with 0 delta.
	g.Free(handles[10])
	if want := g.NextAllocMetaDelta(); want != 0 {
		t.Fatalf("GoRefs.NextAllocMetaDelta with free slot = %d, want 0", want)
	}
	beforeReuse := g.MetaBytes()
	_ = g.Alloc("reuse")
	if got := g.MetaBytes() - beforeReuse; got != 0 {
		t.Fatalf("GoRefs.Alloc reuse delta = %d, want 0", got)
	}

	// Close must drop all backing slices and zero MetaBytes and LiveCount.
	g.Close()
	if g.MetaBytes() != 0 || g.LiveCount() != 0 {
		t.Fatalf("after GoRefs.Close: MetaBytes=%d LiveCount=%d, want 0/0", g.MetaBytes(), g.LiveCount())
	}
}

func BenchmarkArenaNextAllocMetaDeltaFragmented(b *testing.B) {
	a := arena.New()
	defer a.Close()

	// Create 1,000 partially occupied 4 KiB pages (unrelated size class).
	// Each 64 KiB page holds 16 x 4 KiB slots; allocate 16,000 slots and free 1 per page.
	refs := make([]arena.ObjRef, 16000)
	for i := range refs {
		r, err := a.Alloc(4096)
		if err != nil {
			b.Fatal(err)
		}
		refs[i] = r
	}
	for i := 0; i < len(refs); i += 16 {
		a.Free(refs[i])
	}
	// Seed one 128-byte page so the 128-byte class has an available slot.
	r128, err := a.Alloc(128)
	if err != nil {
		b.Fatal(err)
	}
	defer a.Free(r128)

	b.ResetTimer()
	var sink int64
	for b.Loop() {
		sink += a.NextAllocMetaDelta(128)
	}
	if sink != 0 {
		b.Fatalf("expected 0 delta with free 128B slot, got %d", sink)
	}
}
