package vm

import (
	"testing"

	"github.com/yuchanns/moelua/compiler"
)

func TestProtoFreeAtLimit(t *testing.T) {
	p, err := compiler.Compile("=recycle", "return 42")
	if err != nil {
		t.Fatal(err)
	}
	newState := func() *State {
		s := NewStateWithLibs(0, true)
		t.Cleanup(s.Close)
		if _, err := s.Load(p); err != nil {
			t.Fatal(err)
		}
		s.SetMemoryLimit(s.MemoryUsage())
		return s
	}
	// FreeAll sweeps without a marking phase. Measure a fresh State after warm-up.
	warm, fresh := newState(), newState()
	s := warm
	if n := testing.AllocsPerRun(1, func() {
		s.collector.FreeAll()
		s = fresh
	}); n != 0 {
		t.Fatalf("first sweep allocated %v times", n)
	}
	if fresh.protos[1] != nil || fresh.extraMemBytes != 0 {
		t.Fatal("sweep retained a bound prototype")
	}
}

func TestTemplateProtoReuse(t *testing.T) {
	p, err := compiler.Compile("=reuse", "return 42")
	if err != nil {
		t.Fatal(err)
	}
	var free, live uint32
	tmpl, err := BuildTemplate(0, func(s *State) error {
		a, err := s.Load(p)
		if err != nil {
			return err
		}
		free = a.protoIdx
		b, err := s.Load(p)
		if err != nil {
			return err
		}
		live = b.protoIdx
		s.SetGlobal("keep", ClosureValue(b))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s := tmpl.Clone(true)
		defer s.Close()
		for range 2 {
			cl, err := s.Load(p)
			if err != nil {
				t.Fatal(err)
			}
			if cl.protoIdx != free || s.asClosure(s.GetGlobal("keep")).protoIdx != live {
				t.Fatal("reused the wrong prototype slot")
			}
			s.CollectFull()
		}
	}
}
