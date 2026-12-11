package vm

import (
	"fmt"
	"sync"
	"testing"

	"github.com/yuchanns/moelua/compiler"
)

func identityRun(s *State, source string) ([]Value, error) {
	p, err := compiler.Compile("=state_identity", source)
	if err != nil {
		return nil, err
	}
	cl, err := s.Load(p)
	if err != nil {
		return nil, err
	}
	return s.Call(ClosureValue(cl))
}

func TestStateNativeDescriptorIsolation(t *testing.T) {
	a, b := NewState(), NewState()
	defer a.Close()
	defer b.Close()
	av, bv := a.GetGlobal("type"), b.GetGlobal("type")
	af, bf := a.AsNative(av), b.AsNative(bv)
	if af == bf {
		t.Fatal("States share a mutable native descriptor")
	}
	name := bf.Name
	af.Name = "state_a_type"
	if bf.Name != name {
		t.Fatal("descriptor mutation escaped its State")
	}
	for _, s := range []*State{a, b} {
		v := s.GetGlobal("type")
		got, err := s.NewNative(s.AsNative(v))
		if err != nil || got != v {
			t.Fatalf("native identity changed: got=%v err=%v want=%v", got, err, v)
		}
		if s.builtinNext != s.AsNative(s.GetGlobal("next")) {
			t.Fatal("cached builtin refers to another registry")
		}
	}
	before := len(b.natives.entries)
	a.allocStaticNative(&NativeFunc{Name: "a_only", Fn: func(*State, []Value) ([]Value, error) { return nil, nil }})
	if len(b.natives.entries) != before {
		t.Fatal("registration changed another State")
	}
	a.Close()
	if len(a.natives.entries) != 0 {
		t.Fatal("closed State retains native registry")
	}
	got, err := b.Call(bv, IntValue(7))
	if err != nil || len(got) != 1 || b.AsString(got[0]).Str() != "number" {
		t.Fatalf("closing another State affected call: %v, %v", got, err)
	}
}

func TestUpvalueIdentityAllocationIsPerState(t *testing.T) {
	a, b := NewState(), NewState()
	defer a.Close()
	defer b.Close()
	const source = `
 local x = 1
 local function f() return x end
 local function g() return x end
 local iter = string.gmatch("ab", ".")
 local id = debug.upvalueid(f, 1)
 assert(id == debug.upvalueid(g, 1))
 assert(id ~= debug.upvalueid(iter, 1))
 assert(debug.upvalueid(iter, 1) ~= debug.upvalueid(iter, 2))
 local y = 2
 local function h() return y end
 assert(debug.upvalueid(h, 1) ~= id)
 debug.upvaluejoin(h, 1, f, 1)
 assert(debug.upvalueid(h, 1) == id)
 return id
 `
	first, err := identityRun(a, source)
	if err != nil {
		t.Fatal(err)
	}
	if b.lastUpvalTokenID != 0 {
		t.Fatal("another State advanced the identity allocator")
	}
	watermark := a.lastUpvalTokenID
	second, err := identityRun(b, source)
	if err != nil {
		t.Fatal(err)
	}
	if first[0] != second[0] {
		t.Fatal("fresh States did not allocate identities independently from the same starting point")
	}
	if b.lastUpvalTokenID != watermark || a.lastUpvalTokenID != watermark {
		t.Fatal("State identity counters are coupled")
	}
}

func TestTemplateClonesPreserveLocalIdentityAllocation(t *testing.T) {
	var setupDescriptor *NativeFunc
	tmpl, err := BuildTemplate(LibAll, func(s *State) error {
		setupDescriptor = s.AsNative(s.GetGlobal("type"))
		_, err := identityRun(s, `
   local x = 1
   function captured() return x end
   saved_id = debug.upvalueid(captured, 1)
   saved_iter = string.gmatch("ab", ".")
   saved_iter_id = debug.upvalueid(saved_iter, 1)
  `)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	watermark := tmpl.lastUpvalTokenID
	if watermark == 0 {
		t.Fatal("template must contain allocated identities")
	}
	setupDescriptor.Name = "after_snapshot"
	const count = 8
	var wg sync.WaitGroup
	errs := make(chan error, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := tmpl.Clone(true)
			defer s.Close()
			fn := s.AsNative(s.GetGlobal("type"))
			if fn.Name != "type" {
				errs <- fmt.Errorf("clone inherited mutable setup descriptor: %q", fn.Name)
				return
			}
			fn.Name = fmt.Sprintf("clone_%d", i)
			_, err := identityRun(s, `
    assert(debug.upvalueid(captured, 1) == saved_id)
    assert(debug.upvalueid(saved_iter, 1) == saved_iter_id)
    local x = 2
    local function f() return x end
    local fresh = debug.upvalueid(f, 1)
    assert(fresh ~= saved_id and fresh ~= saved_iter_id)
    local iter = string.gmatch("cd", ".")
    assert(debug.upvalueid(iter, 1) ~= fresh)
    assert(debug.upvalueid(iter, 1) ~= saved_iter_id)
   `)
			if err != nil {
				errs <- err
				return
			}
			if s.lastUpvalTokenID != watermark+2 {
				errs <- fmt.Errorf("clone counter = %d, want %d", s.lastUpvalTokenID, watermark+2)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	later := tmpl.Clone(true)
	defer later.Close()
	if later.lastUpvalTokenID != watermark || later.AsNative(later.GetGlobal("type")).Name != "type" {
		t.Fatal("clone changed the template")
	}
}

func TestStateNativeMathIndices(t *testing.T) {
	p, err := compiler.Compile("=native_indices", `local x = 0; for i = 1, 8 do x = x + math.sqrt(81) + math.abs(-7) end; return x`)
	if err != nil {
		t.Fatal(err)
	}
	for _, jit := range []bool{false, true} {
		t.Run(fmt.Sprintf("jit_%t", jit), func(t *testing.T) {
			states := []*State{NewStateWithLibs(LibMath, true), NewStateWithLibs(LibBase|LibString, true)}
			for _, s := range states {
				defer s.Close()
			}
			states[1].OpenLibs(LibMath)
			if states[0].natives.sqrtIdx == states[1].natives.sqrtIdx {
				t.Fatal("test requires distinct local intrinsic indices")
			}
			for _, s := range states {
				s.SetJITEnabled(jit)
				cl, err := s.Load(p)
				if err != nil {
					t.Fatal(err)
				}
				for i := 0; i < 6; i++ {
					got, err := s.Call(ClosureValue(cl))
					if err != nil || len(got) != 1 {
						t.Fatalf("call: %v, %v", got, err)
					}
					value, ok := got[0].ToFloat()
					if !ok || value != 128 {
						t.Fatalf("wrong intrinsic result: %v", got[0])
					}
				}
			}
		})
	}
}
