package moelua_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/yuchanns/moelua"
)

func TestCAPIGCControlsModesAndParams(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	if !s.GCIsRunning() {
		t.Fatalf("GCIsRunning initially false")
	}
	s.GCStop()
	if s.GCIsRunning() {
		t.Fatalf("GCIsRunning after GCStop still true")
	}
	s.GCRestart()
	if !s.GCIsRunning() {
		t.Fatalf("GCIsRunning after GCRestart still false")
	}

	kb, rem := s.GCCount()
	usage := s.MemoryUsage()
	if rem < 0 || rem >= 1024 {
		t.Fatalf("GCCount remainder out of range: %d", rem)
	}
	if int64(kb)*1024+int64(rem) != usage {
		t.Fatalf("GCCount (%d KiB + %d B) != MemoryUsage (%d)", kb, rem, usage)
	}

	prevMode := s.SetGCMode(moelua.GCGenerational)
	if prevMode != moelua.GCIncremental || s.GCMode() != moelua.GCGenerational {
		t.Fatalf("SetGCMode(gen): prev=%v cur=%v", prevMode, s.GCMode())
	}
	if prev2 := s.SetGCMode(moelua.GCIncremental); prev2 != moelua.GCGenerational || s.GCMode() != moelua.GCIncremental {
		t.Fatalf("SetGCMode(inc): prev=%v cur=%v", prev2, s.GCMode())
	}

	// All 6 Lua 5.5 GC parameters readable and updatable; invalid param returns -1.
	params := []moelua.GCParam{
		moelua.GCMinorMul, moelua.GCMajorMinor, moelua.GCMinorMajor,
		moelua.GCPause, moelua.GCStepMul, moelua.GCStepSize,
	}
	for _, p := range params {
		cur := s.GCParam(p)
		if cur < 0 {
			t.Fatalf("GCParam(%v) = %d, want >= 0", p, cur)
		}
		prev := s.SetGCParam(p, cur+1)
		if prev != cur {
			t.Fatalf("SetGCParam(%v) prev = %d, want %d", p, prev, cur)
		}
		s.SetGCParam(p, cur)
	}
	if s.GCParam(moelua.GCParam(99)) != -1 || s.SetGCParam(moelua.GCParam(99), 10) != -1 {
		t.Fatalf("invalid GCParam should return -1")
	}

	// GCStep completes a cycle when stepped repeatedly.
	if _, err := s.DoString(`for i = 1, 200 do local t = {i, i+1} end`); err != nil {
		t.Fatal(err)
	}
	finished := false
	for range 64 {
		done, err := s.GCStep(4096)
		if err != nil {
			t.Fatalf("GCStep: %v", err)
		}
		if done {
			finished = true
			break
		}
	}
	if !finished {
		t.Fatalf("GCStep did not finish a cycle within 64 steps")
	}

	// SetGCParam inside __gc finalizer returns -1 per Lua 5.5 spec.
	var inFinalizer int
	if err := s.RegisterFunc1("probe_gcparam", func(st *moelua.State, _ []moelua.Value) (moelua.Value, error) {
		inFinalizer = st.SetGCParam(moelua.GCPause, 150)
		return moelua.Nil(), nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DoString(`do local _ = setmetatable({}, { __gc = probe_gcparam }) end`); err != nil {
		t.Fatal(err)
	}
	if err := s.CollectGarbage(); err != nil {
		t.Fatal(err)
	}
	if inFinalizer != -1 {
		t.Fatalf("SetGCParam inside __gc returned %d, want -1", inFinalizer)
	}
}

func TestCAPIAllocHookAndCoreRegressions(t *testing.T) {
	// 1. AllocHook observes allocations, rejects with ErrMem, and recovers cleanly.
	var allow = true
	var calls int
	s := moelua.New(moelua.WithAllocHook(func(oldSize, newSize int64) bool {
		calls++
		if !allow && newSize > oldSize {
			return false
		}
		return true
	}))
	defer s.Close()

	if s.AllocHook() == nil {
		t.Fatalf("AllocHook() should be non-nil")
	}
	if _, err := s.DoString(`x = string.rep("a", 500)`); err != nil {
		t.Fatalf("initial alloc failed: %v", err)
	}
	if calls == 0 {
		t.Fatalf("AllocHook was never invoked")
	}

	allow = false
	_, err := s.String(strings.Repeat("b", 4096))
	if err == nil {
		t.Fatalf("expected OOM when AllocHook returns false")
	}
	le, ok := errors.AsType[*moelua.LuaError](err)
	if !ok || le.Kind != moelua.ErrMem {
		t.Fatalf("AllocHook rejection error = %#v, want *LuaError with Kind=ErrMem", err)
	}

	// RaiseError must allocate zero Lua strings and succeed even while AllocHook rejects allocations!
	raiseErr := s.RaiseError(moelua.Int(404))
	le, ok = errors.AsType[*moelua.LuaError](raiseErr)
	if !ok || le.Kind != moelua.ErrRun {
		t.Fatalf("RaiseError under OOM = %#v", raiseErr)
	}
	if v, ok := le.Val.Int(); !ok || v != 404 {
		t.Fatalf("RaiseError Val = %v, want 404", le.Val)
	}

	allow = true
	s.SetAllocHook(nil)
	if s.AllocHook() != nil {
		t.Fatalf("AllocHook() should be nil after clearing")
	}
	res, err := s.DoString(`return 20 + 22`)
	if err != nil {
		t.Fatalf("recovery after AllocHook OOM failed: %v", err)
	}
	if n, _ := res[0].Int(); n != 42 {
		t.Fatalf("recovery result = %d, want 42", n)
	}

	// 2. Regression: NewTemplate + WithSeed preserves seed and rehashes properly.
	const customSeed uint32 = 0x13572468
	tmpl, err := moelua.NewTemplate(func(st *moelua.State) error {
		_, err := st.DoString(`tbl = { alpha = 1, beta = 2, gamma = 3 }`)
		return err
	}, moelua.WithLibs(moelua.LibSafe), moelua.WithSeed(customSeed))
	if err != nil {
		t.Fatalf("NewTemplate+WithSeed: %v", err)
	}
	cl := tmpl.NewState(moelua.WithSeed(0x24681357))
	defer cl.Close()
	if cl.Seed() != 0x24681357 {
		t.Fatalf("cloned Seed = %#x, want 0x24681357", cl.Seed())
	}
	if _, err := cl.DoString(`assert(tbl.alpha == 1 and tbl.beta == 2 and tbl.gamma == 3)`); err != nil {
		t.Fatalf("cloned table lookup after WithSeed failed: %v", err)
	}

	// 3. Regression: CheckInt("3.5") reports "number has no integer representation".
	if err := s.RegisterFunc("check_int_fn", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		n, err := st.CheckInt(args, 1)
		if err != nil {
			return nil, err
		}
		return []moelua.Value{moelua.Int(n)}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DoString(`
		assert(check_int_fn("42") == 42)
		assert(check_int_fn(42.0) == 42)
		local ok, msg = pcall(check_int_fn, "3.5")
		assert(not ok and tostring(msg):find("no integer representation"), tostring(msg))
		local ok2, msg2 = pcall(check_int_fn, 3.5)
		assert(not ok2 and tostring(msg2):find("no integer representation"), tostring(msg2))
	`); err != nil {
		t.Fatalf("CheckInt regression failed: %v", err)
	}

	// 4. Regression: re-entrant __gc finalizer calling pcall works cleanly without corrupting state.
	if _, err := s.DoString(`
		gc_pcall_ran = false
		do
			local _ = setmetatable({}, {
				__gc = function()
					local ok, e = pcall(error, "inner-gc-err")
					assert(not ok and tostring(e):find("inner%-gc%-err"))
					gc_pcall_ran = true
				end
			})
		end
	`); err != nil {
		t.Fatal(err)
	}
	if err := s.CollectGarbage(); err != nil {
		t.Fatal(err)
	}
	if v, err := s.GetGlobal("gc_pcall_ran"); err != nil || !v.ToBool() {
		t.Fatalf("re-entrant __gc pcall did not complete: v=%v err=%v", v, err)
	}

	// 5. Regression: None() value stored via Table.SetString / SetGlobal / Pin does not break GC barriers.
	tbl, err := s.NewTable(0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := tbl.SetString("none_key", moelua.None()); err != nil {
		t.Fatal(err)
	}
	hNone := s.Pin(moelua.None())
	defer hNone.Release()
	if err := s.CollectGarbage(); err != nil {
		t.Fatalf("CollectGarbage with None() pin/set failed: %v", err)
	}
}
