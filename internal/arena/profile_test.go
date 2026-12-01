package arena

import (
	"testing"

	"github.com/yuchanns/moelua/internal/profiling"
)

func memoryTotals(s profiling.Snapshot) (out [4]int64) {
	for _, sample := range s.Samples {
		for i, v := range sample.Values {
			out[i] += v
		}
	}
	return
}
func TestProfileWindowFreeCloneAndClose(t *testing.T) {
	a := New()
	defer a.Close()
	old, err := a.Alloc(64)
	if err != nil {
		t.Fatal(err)
	}
	p, err := profiling.StartMemory(1)
	if err != nil {
		t.Fatal(err)
	}
	small, err := a.Alloc(80)
	if err != nil {
		t.Fatal(err)
	}
	large, err := a.Alloc(MaxSmallSize + 64)
	if err != nil {
		t.Fatal(err)
	}
	a.Free(old)
	a.Free(small)
	got := memoryTotals(p.Stop())
	if got[0] != 2 || got[2] != 1 || got[3] != int64(MaxSmallSize+64) {
		t.Fatal(got)
	}
	// A subsequent capture ignores the old retained object, even when it is freed.
	p, err = profiling.StartMemory(1)
	if err != nil {
		t.Fatal(err)
	}
	a.Free(large)
	if _, err = a.Alloc(64); err != nil {
		t.Fatal(err)
	}
	clone := a.CloneSnapshot()
	clone.ProfileClone()
	clone.Close()
	a.Close()
	got = memoryTotals(p.Stop())
	if got[0] != 2 || got[2] != 0 || got[3] != 0 {
		t.Fatal(got)
	}
}
