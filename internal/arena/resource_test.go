package arena

import (
	"bytes"
	"errors"
	"testing"
	"unsafe"
)

type arenaTestRes struct {
	tail, reallocs, badFrees int
	live                     map[*byte]int
}

func (r *arenaTestRes) Alloc(size int) ([]byte, error) {
	b := make([]byte, size+r.tail)
	r.live[unsafe.SliceData(b)] = len(b)
	return b, nil
}

func (r *arenaTestRes) Realloc(b []byte, newSize int) ([]byte, error) {
	p := unsafe.SliceData(b)
	if old, ok := r.live[p]; !ok || old != len(b) {
		r.badFrees++
		return nil, errors.New("unowned")
	}
	nb := make([]byte, newSize+r.tail)
	copy(nb, b[:min(len(b), newSize)])
	for i := range b {
		b[i] = 0xDD
	}
	delete(r.live, p)
	r.live[unsafe.SliceData(nb)] = len(nb)
	r.reallocs++
	return nb, nil
}

func (r *arenaTestRes) Free(b []byte) {
	p := unsafe.SliceData(b)
	if old, ok := r.live[p]; !ok || old != len(b) {
		r.badFrees++
		return
	}
	for i := range b {
		b[i] = 0xDD
	}
	delete(r.live, p)
}

type badSliceRes struct {
	mode  string
	frees int
}

func (b *badSliceRes) makeBad(n int, m string) ([]byte, error) {
	switch m {
	case "short", "short_realloc":
		return make([]byte, max(n-1, 0)), nil
	case "misaligned", "misaligned_realloc":
		return make([]byte, n+16)[1 : 1+n], nil
	}
	return make([]byte, n), nil
}

func (b *badSliceRes) Alloc(n int) ([]byte, error)             { return b.makeBad(n, b.mode) }
func (b *badSliceRes) Realloc(_ []byte, n int) ([]byte, error) { return b.makeBad(n, b.mode) }
func (b *badSliceRes) Free([]byte)                             { b.frees++ }

func TestArenaMemoryResourceInvariants(t *testing.T) {
	resA := &arenaTestRes{tail: 24, live: make(map[*byte]int)}
	a := New()
	var l Ledger
	l.Init(a.AllocBytes(), a.MetadataBytes())
	a.BindLedger(&l)
	l.SetReady(true)

	// PrepareSetResource exact metadata delta, extraTail pass-back, and ExternalBuf slot refcounting.
	wantDelta, err := a.PrepareSetResource(resA)
	beforeMeta := a.MetadataBytes()
	if err != nil || wantDelta <= 0 {
		t.Fatalf("PrepareSetResource = (%d, %v)", wantDelta, err)
	}
	if _, err := a.SetResource(resA); err != nil || a.MetadataBytes()-beforeMeta != wantDelta || l.Stats().Metadata != a.MetadataBytes() {
		t.Fatalf("SetResource meta drift: err=%v delta=%d want=%d", err, a.MetadataBytes()-beforeMeta, wantDelta)
	}
	largeRef, err := a.Alloc(48 * 1024)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte{0xAB}, 48*1024)
	copy(a.Bytes(largeRef, 48*1024), payload)
	if largeRef, err = a.Realloc(largeRef, 48*1024, 64*1024, true); err != nil || resA.reallocs != 1 || !bytes.Equal(a.Bytes(largeRef, 48*1024), payload) {
		t.Fatalf("Realloc(extraTail): err=%v reallocs=%d", err, resA.reallocs)
	}
	var ext ExternalBuf
	ebuf, err := a.ReallocExternal(&ext, 4096, 0)
	if err != nil || !ext.Active() || len(ebuf) != 4096+24 {
		t.Fatalf("ReallocExternal alloc: len=%d active=%v err=%v", len(ebuf), ext.Active(), err)
	}
	copy(ebuf[:5], "hello")
	if ebuf, err = a.ReallocExternal(&ext, 8192, 5); err != nil || string(ebuf[:5]) != "hello" || resA.reallocs != 2 {
		t.Fatalf("ReallocExternal grow: err=%v reallocs=%d", err, resA.reallocs)
	}

	// 64 replacement cycles recycle retired slots (cap(slots) <= 8); nil-reset drops a.res == nil.
	for i := range 64 {
		tmp := &arenaTestRes{tail: 16, live: make(map[*byte]int)}
		if _, err := a.SetResource(tmp); err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
		ref, err := a.Alloc(40 * 1024)
		if err != nil {
			t.Fatalf("cycle %d Alloc: %v", i, err)
		}
		a.Free(ref)
		if len(tmp.live) != 0 || tmp.badFrees != 0 {
			t.Fatalf("cycle %d leak: live=%d bad=%d", i, len(tmp.live), tmp.badFrees)
		}
	}
	if cap(a.res.slots) > 8 {
		t.Fatalf("slots not recycled: len=%d cap=%d", len(a.res.slots), cap(a.res.slots))
	}
	if _, err := a.SetResource(nil); err != nil {
		t.Fatal(err)
	}
	a.Free(largeRef)
	if a.res == nil {
		t.Fatal("a.res dropped while ExternalBuf still live")
	}
	a.FreeExternal(&ext)
	if a.res != nil || len(resA.live) != 0 || resA.badFrees != 0 || l.Stats().Metadata != a.MetadataBytes() {
		t.Fatalf("nil-reset cleanup failed: res=%v live=%d bad=%d", a.res, len(resA.live), resA.badFrees)
	}
	a.Close()

	// Undersized and misaligned slices are rejected and freed immediately on Alloc and Realloc.
	for _, tc := range []struct {
		mode    string
		realloc bool
	}{{"short", false}, {"misaligned", false}, {"short_realloc", true}, {"misaligned_realloc", true}} {
		bad := &badSliceRes{}
		if !tc.realloc {
			bad.mode = tc.mode
		}
		ba := NewWithResource(bad)
		if !tc.realloc {
			if _, err := ba.Alloc(40 * 1024); !errors.Is(err, ErrOutOfMemory) || bad.frees != 1 {
				t.Fatalf("Alloc %s: err=%v frees=%d", tc.mode, err, bad.frees)
			}
		} else {
			ref, err := ba.Alloc(40 * 1024)
			if err != nil {
				t.Fatal(err)
			}
			bad.mode = tc.mode
			if _, err := ba.Realloc(ref, 40*1024, 64*1024, false); !errors.Is(err, ErrOutOfMemory) || bad.frees != 1 {
				t.Fatalf("Realloc %s: err=%v frees=%d", tc.mode, err, bad.frees)
			}
		}
		ba.Close()
		if tc.realloc && bad.frees != 2 {
			t.Fatalf("Close %s: frees=%d, want 2", tc.mode, bad.frees)
		}
	}
}
