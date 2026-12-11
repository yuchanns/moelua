package vm

import (
	"fmt"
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

func TestTemplateUpvalueIdentityWatermark(t *testing.T) {
	tmpl, err := BuildTemplate(LibAll, func(s *State) error {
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
	s := tmpl.Clone(true)
	defer s.Close()
	_, err = identityRun(s, `
        assert(debug.upvalueid(captured, 1) == saved_id)
        assert(debug.upvalueid(saved_iter, 1) == saved_iter_id)
        local x = 2
        local function f() return x end
        local function g() return x end
        local fresh = debug.upvalueid(f, 1)
        assert(fresh == debug.upvalueid(g, 1))
        assert(fresh ~= saved_id and fresh ~= saved_iter_id)
        local iter = string.gmatch("cd", ".")
        assert(debug.upvalueid(iter, 1) ~= fresh)
        assert(debug.upvalueid(iter, 1) ~= saved_iter_id)
        debug.upvaluejoin(f, 1, captured, 1)
        assert(debug.upvalueid(f, 1) == saved_id)
    `)
	if err != nil {
		t.Fatal(err)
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
