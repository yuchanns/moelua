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
	s, err := NewStateWithLibs(0, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.collector.Stop()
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
		child.RawSetInt(s, 1, TableValue(root))
		g.children[i] = child
		root.RawSetInt(s, int64(i+1), TableValue(child))
	}
	if old {
		s.collector.SetParam(arena.ParamMinorMajor, 0, true)
		s.collector.SetMode(arena.ModeGenMinor)
		g.value = TableValue(table(0))
	}
	if err := s.ConsumeMemErr(); err != nil {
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
			run := func() {
				switch name {
				case "Step":
					g.state.collector.StepBytes(0)
				case "Full":
					g.state.CollectFull()
				case "BarrierBack":
					for _, child := range g.children {
						child.RawSetInt(g.state, 1, g.value)
					}
				}
				g = &fresh
			}
			if n := testing.AllocsPerRun(1, run); n != 0 {
				t.Fatalf("first operation at the memory limit allocated %v times", n)
			}
			s := fresh.state
			if err := s.ConsumeMemErr(); err != nil {
				t.Fatal(err)
			}
			if name == "BarrierBack" {
				for _, child := range fresh.children {
					if child.hdr.Age() != arena.AgeTouched1 || child.RawGetInt(s, 1) != fresh.value {
						t.Fatal("missed old-to-young write")
					}
				}
				if n := testing.AllocsPerRun(2, func() { s.collector.StepBytes(0) }); n != 0 {
					t.Fatalf("minor collections allocated %v times", n)
				}
				if !s.arena.IsLive(fresh.value.Ref()) {
					t.Fatal("lost shared child")
				}
			}
			if name == "Full" {
				if n := testing.AllocsPerRun(3, s.CollectFull); n != 0 {
					t.Fatalf("repeated full collections allocated %v times", n)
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
	s, err := NewStateWithLibs(0, true, 0)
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
	s.collector.SetParam(arena.ParamMinorMajor, 0, true)
	s.collector.SetMode(arena.ModeGenMinor)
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
		s.collector.StepBytes(0)
		if !s.IsLive(uv.closed) || child.hdr.Age() != want {
			t.Fatalf("expected a live captured table of age %d", want)
		}
		uv.Set(s, TableValue(child))
		if child.hdr.Age() != want {
			t.Fatalf("reassignment changed table age from %d to %d", want, child.hdr.Age())
		}
	}
}
