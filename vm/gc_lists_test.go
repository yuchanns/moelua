package vm

import (
	"testing"

	"github.com/yuchanns/moelua/internal/arena"
)

type gcGraph struct {
	state    *State
	children []*Table
	value    Value
}

func newGCGraph(t *testing.T, width int, old bool) gcGraph {
	t.Helper()
	s, err := NewStateWithLibs(0, true, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.StopGC(); err != nil {
		t.Fatal(err)
	}
	table := func(n int) *Table {
		tab, err := s.NewTable(n, 0)
		if err != nil {
			t.Fatal(err)
		}
		return tab
	}
	root := table(width)
	if _, err := s.Ref(TableValue(root)); err != nil {
		t.Fatal(err)
	}
	g := gcGraph{state: s, children: make([]*Table, width)}
	for i := range g.children {
		child := table(1)
		MustNoErr(t, child.RawSetInt(s, 1, TableValue(root)))
		g.children[i] = child
		MustNoErr(t, root.RawSetInt(s, int64(i+1), TableValue(child)))
	}
	if old {
		if _, err := s.SetGCParam(GCParamMinorMajor, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetGCMode(GCGenerational); err != nil {
			t.Fatal(err)
		}
		g.value = TableValue(table(0))
	}
	if err := s.consumeMemErr(); err != nil {
		t.Fatal(err)
	}
	s.SetMemoryLimit(s.MemoryUsage())
	return g
}

func TestGCWorkAtLimit(t *testing.T) {
	for _, name := range []string{"Step", "Full", "BarrierBack"} {
		t.Run(name, func(t *testing.T) {
			width := 1000
			if name == "BarrierBack" {
				width = 128
			}
			// Measure the first operation on a different State from the warm-up.
			warm := newGCGraph(t, width, name == "BarrierBack")
			fresh := newGCGraph(t, width, name == "BarrierBack")
			g := &warm
			var runErr error
			run := func() {
				switch name {
				case "Step":
					if _, err := g.state.StepGC(0); err != nil {
						runErr = err
					}
				case "Full":
					if err := g.state.CollectFull(); err != nil {
						runErr = err
					}
				case "BarrierBack":
					for _, child := range g.children {
						if err := child.RawSetInt(g.state, 1, g.value); err != nil {
							runErr = err
						}
					}
				}
				g = &fresh
			}
			if n := testing.AllocsPerRun(1, run); n != 0 {
				t.Fatalf("first operation at the memory limit allocated %v times", n)
			}
			if runErr != nil {
				t.Fatalf("%s failed: %v", name, runErr)
			}
			s := fresh.state
			if err := s.consumeMemErr(); err != nil {
				t.Fatal(err)
			}
			if name == "BarrierBack" {
				for _, child := range fresh.children {
					if child.hdr.Age() != arena.AgeTouched1 || child.RawGetInt(s, 1) != fresh.value {
						t.Fatal("missed old-to-young write")
					}
				}
				if n := testing.AllocsPerRun(2, func() {
					if _, err := s.StepGC(0); err != nil {
						runErr = err
					}
				}); n != 0 {
					t.Fatalf("minor collections allocated %v times", n)
				}
				if runErr != nil {
					t.Fatalf("minor collections failed: %v", runErr)
				}
				if !s.arena.IsLive(fresh.value.Ref()) {
					t.Fatal("lost shared child")
				}
			}
			if name == "Full" {
				if n := testing.AllocsPerRun(3, func() {
					if err := s.CollectFull(); err != nil {
						runErr = err
					}
				}); n != 0 {
					t.Fatalf("repeated full collections allocated %v times", n)
				}
				if runErr != nil {
					t.Fatalf("repeated full collections failed: %v", runErr)
				}
			}
			if name == "Step" && s.collector.State() == arena.GCSPause {
				t.Fatal("no incremental work")
			}
			for _, child := range fresh.children {
				if !s.arena.IsLive(child.self) {
					t.Fatal("lost child")
				}
			}
		})
	}
}

func TestCloseMarkedUpvalue(t *testing.T) {
	s, err := NewStateWithLibs(0, true, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	th := s.mainThread()
	th.top = 1
	uv := th.findOrCreateUpval(s, 0)
	ref := uv.self
	s.tempRoots.inline[0] = ref
	s.tempRoots.len = 1
	if _, err := s.SetGCParam(GCParamMinorMajor, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetGCMode(GCGenerational); err != nil {
		t.Fatal(err)
	}
	child, err := s.NewTable(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	th.stackSlice(s.arena)[0] = TableValue(child)
	th.closeUpvals(s, 0)
	if uv.self != ref || !uv.hdr.IsBlack() || child.hdr.IsWhite() || uv.closed != TableValue(child) {
		t.Fatal("close did not preserve the marked upvalue and its captured table")
	}
	th.stackSlice(s.arena)[0] = NilValue()
	th.top = 0
	for _, want := range []uint8{arena.AgeOld1, arena.AgeOld} {
		if _, err := s.StepGC(0); err != nil {
			t.Fatal(err)
		}
		if !s.IsLive(uv.closed) || child.hdr.Age() != want {
			t.Fatalf("expected a live captured table of age %d", want)
		}
		uv.set(s, TableValue(child))
		if child.hdr.Age() != want {
			t.Fatalf("reassignment changed table age from %d to %d", want, child.hdr.Age())
		}
	}
}
