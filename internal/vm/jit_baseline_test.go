package vm_test

import (
	"bytes"
	"fmt"
	"math/rand"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yuchanns/moelua/internal/compiler"
	"github.com/yuchanns/moelua/internal/vm"
)

func runLuaProgram(t *testing.T, src string, useJIT bool) (string, error) {
	t.Helper()
	proto, err := compiler.Compile("=jit_test", src)
	if err != nil {
		t.Fatalf("compile failed: %v\nsource:\n%s", err, src)
	}
	s := vm.NewTestState()
	defer s.Close()
	if useJIT {
		s.SetJITEnabled(true)
	}
	var out bytes.Buffer
	s.SetOutput(&out)
	s.SetErrOutput(&out)
	cl, err := s.Load(proto)
	if err != nil {
		return out.String(), err
	}
	res, err := s.Call(vm.ClosureValue(cl))
	if err != nil {
		return out.String(), err
	}
	for i, v := range res {
		if i > 0 {
			out.WriteByte('\t')
		}
		out.WriteString(s.FormatValue(v))
	}
	return out.String(), nil
}

func TestJITDifferentialFuzz(t *testing.T) {
	if !vm.JITSupported() {
		t.Skip("JIT unsupported in this build configuration")
	}
	rng := rand.New(rand.NewSource(20261127))
	ops := []string{"+", "-", "*", "//", "%", "&", "|", "~", "<<", ">>"}
	cmps := []string{"==", "~=", "<", "<=", ">", ">="}

	for trial := range 25 {
		var sb strings.Builder
		sb.WriteString("local function kernel(a, b, c)\n")
		sb.WriteString("  local x, y, z = a, b, c\n")
		sb.WriteString("  for i = 1, 15 do\n")
		for range 8 {
			op := ops[rng.Intn(len(ops))]
			dst := []string{"x", "y", "z"}[rng.Intn(3)]
			lhs := []string{"x", "y", "z", "i"}[rng.Intn(4)]
			rhs := []string{"x", "y", "z", "i", fmt.Sprintf("%d", rng.Intn(17)-8)}[rng.Intn(5)]
			if op == "//" || op == "%" {
				fmt.Fprintf(&sb, "    if %s ~= 0 then %s = (%s %s %s) end\n", rhs, dst, lhs, op, rhs)
			} else if op == "<<" || op == ">>" {
				fmt.Fprintf(&sb, "    %s = (%s %s (%s %% 67 - 33))\n", dst, lhs, op, rhs)
			} else {
				fmt.Fprintf(&sb, "    %s = (%s %s %s)\n", dst, lhs, op, rhs)
			}
		}
		cmp := cmps[rng.Intn(len(cmps))]
		fmt.Fprintf(&sb, "    if x %s y then z = z ~ x else z = z + y end\n", cmp)
		sb.WriteString("  end\n")
		sb.WriteString("  return x, y, z\n")
		sb.WriteString("end\n")
		sb.WriteString("local out = {}\n")
		sb.WriteString("for k = 1, 10 do\n")
		fmt.Fprintf(&sb, "  local a, b, c = kernel(k * %d, k - %d, %d)\n", rng.Intn(11)-5, rng.Intn(9)-4, rng.Intn(100)-50)
		sb.WriteString("  out[#out+1] = tostring(a) .. ':' .. tostring(b) .. ':' .. tostring(c)\n")
		sb.WriteString("end\nreturn table.concat(out, ';')\n")

		src := sb.String()
		want, wantErr := runLuaProgram(t, src, false)
		got, gotErr := runLuaProgram(t, src, true)
		if (wantErr == nil) != (gotErr == nil) || want != got {
			t.Fatalf("trial %d mismatch:\ninterp=(%q, %v)\njit=(%q, %v)\nsrc:\n%s", trial, want, wantErr, got, gotErr, src)
		}
	}
}

func TestJITInterruptsAndProtoGCChurn(t *testing.T) {
	if !vm.JITSupported() {
		t.Skip("JIT unsupported in this build configuration")
	}

	// load() + collectgarbage() proto churn must invalidate and free old JIT regions cleanly.
	t.Run("proto_gc_churn", func(t *testing.T) {
		src := `
local total = 0
for i = 1, 80 do
  local fn = assert(load("local s = 0; for k = 1, 10 do s = s + k + " .. i .. " end; return s"))
  total = total + fn()
  if i % 10 == 0 then collectgarbage("collect") end
end
return total
`
		want, err := runLuaProgram(t, src, false)
		if err != nil {
			t.Fatal(err)
		}
		got, err := runLuaProgram(t, src, true)
		if err != nil {
			t.Fatal(err)
		}
		if want != got {
			t.Fatalf("proto GC churn mismatch: want %s, got %s", want, got)
		}
	})

	for _, useJIT := range []bool{false, true} {
		mode := "noJIT"
		if useJIT {
			mode = "JIT"
		}
		t.Run("live_intr_flag_pcall_"+mode, func(t *testing.T) {
			var flag atomic.Bool
			s := vm.NewTestState()
			defer s.Close()
			if useJIT {
				s.SetJITEnabled(true)
			}
			s.SetInterruptFlag(&flag)
			go func() {
				time.Sleep(15 * time.Millisecond)
				flag.Store(true)
			}()
			proto, err := compiler.Compile("=live_intr", `
local ok, err = pcall(function()
  local x = 0
  while true do x = x + 1 end
end)
return ok, err
`)
			if err != nil {
				t.Fatal(err)
			}
			cl, err := s.Load(proto)
			if err != nil {
				t.Fatal(err)
			}
			res, err := s.Call(vm.ClosureValue(cl))
			if err != nil {
				t.Fatalf("%s: unexpected uncaught error: %v", mode, err)
			}
			if len(res) < 2 || !res[0].IsFalsy() || !strings.Contains(s.FormatValue(res[1]), "interrupted!") {
				t.Fatalf("%s: expected (false, 'interrupted!'), got %v", mode, res)
			}
		})
	}
}

func TestOfficialLua55TestesJIT(t *testing.T) {
	if !vm.JITSupported() {
		t.Skip("JIT unsupported in this build configuration")
	}
	runOfficialTestSuite(t, officialTestOpts{jit: true, soft: true})
}

func TestOfficialLua55TestesJITGenerational(t *testing.T) {
	if !vm.JITSupported() {
		t.Skip("JIT unsupported in this build configuration")
	}
	runOfficialTestSuite(t, officialTestOpts{jit: true, generational: true, soft: true})
}
