package arena

import (
	"math"
	"testing"
)

func TestGoRefsCloneIsolation(t *testing.T) {
	if empty := (*GoRefs)(nil).Clone(); empty == nil || empty.LiveCount() != 0 {
		t.Fatalf("nil Clone = %v (live=%d), want non-nil empty", empty, empty.LiveCount())
	}

	orig := NewGoRefs()
	h1, err := orig.Alloc("alpha")
	if err != nil {
		t.Fatal(err)
	}
	h2, err := orig.Alloc("beta")
	if err != nil {
		t.Fatal(err)
	}
	h3, err := orig.Alloc("gamma")
	if err != nil {
		t.Fatal(err)
	}
	orig.Free(h2) // creates a free-list hole with bumped generation

	c1 := orig.Clone()
	c2 := orig.Clone()

	for name, g := range map[string]*GoRefs{"orig": orig, "c1": c1, "c2": c2} {
		if g.LiveCount() != 2 {
			t.Fatalf("%s LiveCount = %d, want 2", name, g.LiveCount())
		}
		if v, ok := g.Get(h1); !ok || v != "alpha" {
			t.Fatalf("%s Get(h1) = (%v, %v), want (alpha, true)", name, v, ok)
		}
		if v, ok := g.Get(h2); ok || v != nil {
			t.Fatalf("%s Get(freed h2) = (%v, %v), want (nil, false)", name, v, ok)
		}
		if v, ok := g.Get(h3); !ok || v != "gamma" {
			t.Fatalf("%s Get(h3) = (%v, %v), want (gamma, true)", name, v, ok)
		}
	}

	// Mutating c1 (freeing h1 and allocating into the recycled slot) must not affect orig or c2.
	c1.Free(h1)
	h4, err := c1.Alloc("delta")
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := c1.Get(h4); !ok || v != "delta" {
		t.Fatalf("c1 Get(h4) = (%v, %v), want (delta, true)", v, ok)
	}
	if _, ok := c1.Get(h1); ok {
		t.Fatalf("c1 Get(freed h1) unexpectedly succeeded")
	}

	for name, g := range map[string]*GoRefs{"orig": orig, "c2": c2} {
		if g.LiveCount() != 2 {
			t.Fatalf("%s LiveCount after c1 mutation = %d, want 2", name, g.LiveCount())
		}
		if v, ok := g.Get(h1); !ok || v != "alpha" {
			t.Fatalf("%s Get(h1) after c1 mutation = (%v, %v), want (alpha, true)", name, v, ok)
		}
		if _, ok := g.Get(h4); ok {
			t.Fatalf("%s Get(c1's h4) unexpectedly succeeded", name)
		}
	}
}

func TestGoRefsGetAs(t *testing.T) {
	type payload struct{ id int }

	var nilRefs *GoRefs
	if _, ok := nilRefs.GetAs[string](NullGoHandle); ok {
		t.Fatalf("nil GoRefs.GetAs returned ok=true")
	}

	g := NewGoRefs()
	p := &payload{id: 7}
	hp, err := g.Alloc(p)
	if err != nil {
		t.Fatal(err)
	}
	hNil, err := g.Alloc(nil)
	if err != nil {
		t.Fatal(err)
	}

	if got, ok := g.GetAs[*payload](hp); !ok || got != p {
		t.Fatalf("GetAs[*payload](hp) = (%v, %v), want (%v, true)", got, ok, p)
	}
	if got, ok := g.GetAs[any](hp); !ok || got != p {
		t.Fatalf("GetAs[any](hp) = (%v, %v), want (%v, true)", got, ok, p)
	}
	if _, ok := g.GetAs[string](hp); ok {
		t.Fatalf("GetAs[string](hp) unexpectedly succeeded")
	}
	if _, ok := g.GetAs[*payload](hNil); ok {
		t.Fatalf("GetAs[*payload](hNil) unexpectedly succeeded")
	}
	if _, ok := g.GetAs[any](hNil); ok {
		t.Fatalf("GetAs[any](hNil) unexpectedly succeeded")
	}
	if _, ok := g.GetAs[*payload](NullGoHandle); ok {
		t.Fatalf("GetAs(NullGoHandle) unexpectedly succeeded")
	}

	g.Free(hp)
	if _, ok := g.GetAs[*payload](hp); ok {
		t.Fatalf("GetAs(freed hp) unexpectedly succeeded")
	}
}

func TestGoRefsAccountingShrinkAndGenerationOverflow(t *testing.T) {
	g := NewGoRefs()
	var l Ledger
	l.Init(0, g.MetadataBytes(), 0)
	g.BindLedger(&l)

	allocN := func(n int, v any) []GoHandle {
		hs := make([]GoHandle, n)
		for i := range hs {
			h, err := g.Alloc(v)
			if err != nil {
				t.Fatal(err)
			}
			hs[i] = h
		}
		return hs
	}

	// 1. Lazy init, exact-fit & 1B-short rollback on initial and growth boundaries.
	initD, ok := g.AllocCost()
	if !ok || initD != int64(initGoRefsCap)*goRefSlotBytes || g.MetadataBytes() != 0 {
		t.Fatalf("initial AllocCost = (%d, %v) meta=%d", initD, ok, g.MetadataBytes())
	}
	l.SetLimit(initD - 1)
	if h, err := g.Alloc("oom"); err != ErrOutOfMemory || !h.IsNull() || g.MetadataBytes() != 0 || l.Used() != 0 {
		t.Fatalf("1B-short init: h=%v err=%v meta=%d used=%d", h, err, g.MetadataBytes(), l.Used())
	}
	l.SetLimit(initD)
	h0, err := g.Alloc(0)
	if err != nil || g.MetadataBytes() != initD || l.Used() != initD {
		t.Fatalf("exact-fit init: err=%v meta=%d used=%d", err, g.MetadataBytes(), l.Used())
	}
	l.SetLimit(0)
	handles := append([]GoHandle{h0}, allocN(cap(g.slots)-len(g.slots), "fill")...)
	metaD, ok := g.AllocCost()
	if batchD, bok := g.AllocBatchCost(2); !ok || !bok || metaD <= 0 || batchD != metaD {
		t.Fatalf("boundary cost = (%d,%v) batch=(%d,%v)", metaD, ok, batchD, bok)
	}
	base := l.Used()
	l.SetLimit(base + metaD - 1)
	if h, err := g.Alloc("oom"); err != ErrOutOfMemory || !h.IsNull() || l.Used() != base || l.Stats().Reserved != 0 {
		t.Fatalf("1B-short grow: h=%v err=%v used=%d stats=%+v", h, err, l.Used(), l.Stats())
	}
	l.SetLimit(base + metaD)
	if hGrow, err := g.Alloc("grown"); err != nil || l.Used() != base+metaD || l.Stats().Metadata != g.MetadataBytes() {
		t.Fatalf("exact-fit grow: err=%v used=%d meta=%d", err, l.Used(), g.MetadataBytes())
	} else {
		handles = append(handles, hGrow)
	}
	l.SetLimit(0)

	// 2. Churn slot 40, verify 1-cycle idle confirmation, CanFit refusal, and monotonic ABA floor.
	handles = append(handles, allocN(70-len(handles), "hi")...)
	stale40 := []GoHandle{handles[39]}
	for range 4 {
		g.Free(stale40[len(stale40)-1])
		stale40 = append(stale40, allocN(1, "churn")[0])
	}
	handles[39] = stale40[len(stale40)-1]
	keepH := handles[0]
	for _, h := range handles[1:] {
		g.Free(h)
	}
	peakCap, peakMeta := cap(g.slots), g.MetadataBytes()

	// 1st Shrink arms idle; active burst (>25%) resets it (no thrashing); 0-headroom CanFit keeps armed.
	if g.Shrink() || cap(g.slots) != peakCap {
		t.Fatal("Shrink shrank on first low-usage cycle")
	}
	for _, h := range allocN(40, "burst") {
		g.Free(h)
	}
	if g.Shrink() || cap(g.slots) != peakCap {
		t.Fatal("active batch did not reset idle confirmation")
	}
	l.SetLimit(l.Used())
	if g.Shrink() || cap(g.slots) != peakCap || l.Stats().Metadata != peakMeta {
		t.Fatalf("declined Shrink mutated GoRefs: cap=%d meta=%d", cap(g.slots), g.MetadataBytes())
	}
	l.SetLimit(l.Used() + 1024)
	if !g.Shrink() || cap(g.slots) != initGoRefsCap || g.MetadataBytes() >= peakMeta || l.Stats().Metadata != g.MetadataBytes() {
		t.Fatalf("post-shrink mismatch: cap=%d meta=%d ledger=%+v", cap(g.slots), g.MetadataBytes(), l.Stats())
	}
	if v, ok := g.Get(keepH); !ok || v != 0 {
		t.Fatalf("keepH corrupted: (%v, %v)", v, ok)
	}
	l.SetLimit(0)

	regrown := allocN(45, "fresh")
	for _, old := range stale40 {
		if _, ok := g.Get(old); ok {
			t.Fatalf("stale handle %#x resurrected after tail-shrink", old)
		}
	}
	if idx, gen := splitGoHandle(regrown[38]); idx != 40 || gen < 6 {
		t.Fatalf("re-minted slot 40 = (%d, %d), want (40, >=6)", idx, gen)
	}
	for _, h := range regrown {
		g.Free(h)
	}
	if g.Shrink() || !g.Shrink() {
		t.Fatal("expected 2-cycle idle shrink after regrow")
	}

	// 3. 32-bit generation overflow retires slot without wrapping and survives Shrink/ClearAll.
	ovfIdx, _ := splitGoHandle(allocN(1, "near-max")[0])
	g.slots[ovfIdx].gen = math.MaxUint32 - 1
	hPrev := makeGoHandle(ovfIdx, math.MaxUint32-1)
	if !g.Free(hPrev) {
		t.Fatal("Free(MaxUint32-1) failed")
	}
	hMax := allocN(1, "at-max")[0]
	if idx, gen := splitGoHandle(hMax); idx != ovfIdx || gen != math.MaxUint32 || !g.Free(hMax) || g.slots[ovfIdx].gen != 0 {
		t.Fatalf("MaxUint32 retirement failed: h=%#x gen=%d", hMax, g.slots[ovfIdx].gen)
	}
	if _, ok := g.Get(hPrev); ok {
		t.Fatal("stale MaxUint32-1 resolved")
	}
	if _, ok := g.Get(hMax); ok {
		t.Fatal("retired hMax resolved")
	}
	if _, ok := g.Get(makeGoHandle(ovfIdx, 0)); ok {
		t.Fatal("gen=0 handle resolved on retired slot")
	}
	for _, h := range allocN(80, "tail") {
		if idx, _ := splitGoHandle(h); idx == ovfIdx {
			t.Fatalf("retired slot %d reused", ovfIdx)
		}
		g.Free(h)
	}
	if g.Shrink() || !g.Shrink() || int(ovfIdx) >= len(g.slots) || g.slots[ovfIdx].gen != 0 {
		t.Fatalf("Shrink broke retired barrier %d (len=%d)", ovfIdx, len(g.slots))
	}
	g.ClearAll()
	if g.MetadataBytes() != 0 || l.Stats().Metadata != 0 || g.LiveCount() != 0 {
		t.Fatalf("ClearAll metadata mismatch: meta=%d ledger=%+v live=%d", g.MetadataBytes(), l.Stats(), g.LiveCount())
	}
	if _, err := g.Alloc("after-exhausted-clear"); err != ErrOutOfMemory {
		t.Fatalf("Alloc after exhausted ClearAll = %v, want ErrOutOfMemory", err)
	}
}
