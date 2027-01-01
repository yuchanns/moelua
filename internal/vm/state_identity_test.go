package vm

import (
	"fmt"
	"sync"
	"testing"

	"github.com/yuchanns/moelua/internal/compiler"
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
	tmpl, err := BuildTemplate(LibAll, 0, nil, func(s *State) error {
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
	s, err := tmpl.Clone(true, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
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
			s0, err := NewStateWithLibs(LibMath, true, 0, nil)
			if err != nil {
				t.Fatal(err)
			}
			s1, err := NewStateWithLibs(LibBase|LibString, true, 0, nil)
			if err != nil {
				s0.Close()
				t.Fatal(err)
			}
			states := []*State{s0, s1}
			for _, s := range states {
				defer s.Close()
			}
			if err := states[1].OpenSelectedLibs(LibMath, 0); err != nil {
				t.Fatal(err)
			}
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

func TestNativeRegistryCopyOnWrite(t *testing.T) {
	tmpl, err := BuildTemplate(LibBase, 0, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := range 8 {
		wg.Go(func() {
			s, err := tmpl.Clone(true, 0, nil)
			if err != nil {
				errCh <- err
				return
			}
			defer s.Close()
			var runErr error
			switch i % 4 {
			case 0:
				if err := s.OpenSelectedLibs(LibMath|LibUTF8, 0); err != nil {
					errCh <- err
					return
				}
				_, runErr = identityRun(s, `local n = 0; for _, cp in utf8.codes("hi") do n = n + cp end; assert(math.sqrt(81) == 9 and n == 209)`)
			case 1:
				if err := s.OpenSelectedLibs(LibUTF8, 0); err != nil {
					errCh <- err
					return
				}
				_, runErr = identityRun(s, `local n = 0; for _, cp in utf8.codes("ab") do n = n + cp end; assert(n == 195)`)
			case 2:
				if err := s.OpenSelectedLibs(LibTable, 0); err != nil {
					errCh <- err
					return
				}
				_, runErr = identityRun(s, `assert(table.concat({"x", "y"}) == "xy")`)
			default:
				tv := GetGlobalRaw(s, "type")
				if got, nerr := s.NewNative(s.asNative(tv)); nerr != nil || got != tv {
					errCh <- fmt.Errorf("NewNative(type) = (%v, %v), want %v", got, nerr, tv)
					return
				}
				_, runErr = identityRun(s, `local n = 0; for _, v in pairs({a = 1, b = 2}) do n = n + v end; for _, v in ipairs({3, 4}) do n = n + v end; assert(n == 10)`)
			}
			if runErr != nil {
				errCh <- runErr
			}
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
