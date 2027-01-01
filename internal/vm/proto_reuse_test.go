package vm

import (
	"strings"
	"testing"
	"unsafe"

	"github.com/yuchanns/moelua/internal/bytecode"
	"github.com/yuchanns/moelua/internal/compiler"
)

func TestProtoFreeAtLimit(t *testing.T) {
	p, err := compiler.Compile("=recycle", "return 42")
	if err != nil {
		t.Fatal(err)
	}
	newState := func() *State {
		s, err := NewStateWithLibs(0, true, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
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
	tmpl, err := BuildTemplate(0, 0, nil, func(s *State) error {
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
		MustNoErr(t, s.SetGlobalMM("keep", ClosureValue(b)))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s, err := tmpl.Clone(true, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		for range 2 {
			cl, err := s.Load(p)
			if err != nil {
				t.Fatal(err)
			}
			if cl.protoIdx != free || s.asClosure(GetGlobalRaw(s, "keep")).protoIdx != live {
				t.Fatal("reused the wrong prototype slot")
			}
			s.CollectFull()
		}
	}
}

func TestProtoOwnershipSharedStringsAndShrink(t *testing.T) {
	if sz := unsafe.Sizeof(State{}); sz > 880 {
		t.Fatalf("sizeof(vm.State) = %d, want <= 880", sz)
	}
	payload := strings.Repeat("P", 64*1024)
	p, err := compiler.Compile("=borrowed", `local s = "`+payload+`"; return function() return #s end`)
	if err != nil {
		t.Fatal(err)
	}
	// 1. Borrowed Load & Template.Clone bill only boundProtoStructBytes; 2 idle GCs reclaim s.protos.
	s := NewTestState()
	defer s.Close()
	s.CollectFull()
	baseExtra := s.extraMemBytes
	pins := make([]PinRef, 0, 20)
	for range 20 {
		cl, err := s.Load(p)
		if err != nil {
			t.Fatal(err)
		}
		pin, err := s.Ref(ClosureValue(cl))
		if err != nil {
			t.Fatal(err)
		}
		pins = append(pins, pin)
	}
	if want := baseExtra + 20*2*boundProtoStructBytes; s.extraMemBytes != want {
		t.Fatalf("borrowed extraMem=%d, want %d", s.extraMemBytes, want)
	}
	for _, pin := range pins {
		s.Unref(pin)
	}
	s.CollectFull()
	s.CollectFull()
	if s.extraMemBytes != baseExtra || s.protos != nil || s.freeProtoIDs != nil {
		t.Fatalf("borrowed release leaked: extra=%d protos=%d free=%d", s.extraMemBytes, len(s.protos), len(s.freeProtoIDs))
	}
	tmpl, err := BuildTemplate(LibBase, 0, nil, func(bs *State) error {
		cl, err := bs.loadProto(p, true, NilValue(), false)
		if err != nil {
			return err
		}
		MustNoErr(t, bs.SetGlobalMM("f", ClosureValue(cl)))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := tmpl.Clone(true, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if cs.extraMemBytes != 2*boundProtoStructBytes {
		t.Fatalf("Template.Clone extraMem=%d, want %d", cs.extraMemBytes, 2*boundProtoStructBytes)
	}
	// 2. Shared Source survives parent GC while child lives; released only when child dies.
	bigName := "=" + strings.Repeat("S", 64*1024)
	clVal, err := s.loadChunkString("return function() return 1 end", bigName, "t", NilValue(), false, false)
	if err != nil {
		t.Fatal(err)
	}
	child, err := s.Call1(clVal)
	if err != nil {
		t.Fatal(err)
	}
	childPin, err := s.Ref(child)
	if err != nil {
		t.Fatal(err)
	}
	clVal = NilValue()
	s.CollectFull()
	if s.extraMemBytes < baseExtra+int64(len(bigName)) {
		t.Fatalf("shared Source under-billed after parent GC: extra=%d base=%d", s.extraMemBytes, baseExtra)
	}
	s.Unref(childPin)
	s.CollectFull()
	if s.extraMemBytes != baseExtra {
		t.Fatalf("shared Source leaked after child GC: extra=%d want %d", s.extraMemBytes, baseExtra)
	}
	// 3. Undump deduplicated ConstString shared across 12 children is billed once (not 12x).
	mp, err := compiler.Compile("=multi", "return {"+strings.Repeat("function() return '"+payload+"' end,", 12)+"}")
	if err != nil {
		t.Fatal(err)
	}
	bin, err := bytecode.Dump(mp, false)
	if err != nil {
		t.Fatal(err)
	}
	s.CollectFull()
	s.SetMemoryLimit(s.MemoryUsage() + 384*1024)
	if _, err := s.LoadChunk(bin, "\x1b", LoadOptions{HasMode: true, Mode: "b"}); err != nil {
		t.Fatalf("LoadChunk(mode=b) shared 64KiB const rejected under 384KiB headroom: %v", err)
	}
	s.SetMemoryLimit(0)
	s.CollectFull()
	if s.extraMemBytes != baseExtra {
		t.Fatalf("LoadChunk(mode=b) extraMem leaked: %d != %d", s.extraMemBytes, baseExtra)
	}
}
