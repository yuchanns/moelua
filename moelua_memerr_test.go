package moelua_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/yuchanns/moelua"
)

// TestEmbeddingAPIMemErrUnpinnedSweep implements a memerr.lua-style critical memory-limit
// sweep across all allocating Go embedding API methods while holding unpinned Go-side Lua
// values, verifying:
//   - emergency GC recounts never lose Go-held arguments/receivers (memory limit is never bypassed)
//   - post-GC MemoryUsage() stays <= memLimit whenever an operation succeeds
//   - stale memExceeded / abortErr flags never poison subsequent host writes
func TestEmbeddingAPIMemErrUnpinnedSweep(t *testing.T) {
	const limit = int64(2 * 1024 * 1024)

	buildHeavyTable := func(t *testing.T, s *moelua.State) *moelua.Table {
		t.Helper()
		tb, err := s.NewTable(20000, 0)
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		for i := int64(1); i <= 20000; i++ {
			if err := tb.SetInt(i, moelua.Float(float64(i)+0.5)); err != nil {
				t.Fatalf("SetInt: %v", err)
			}
		}
		return tb
	}

	fillToMargin := func(t *testing.T, s *moelua.State, margin int64) {
		t.Helper()
		// Pre-seed the "_filler" slot and initial short-string bucket table before measuring avail
		// so setting "_filler" below cannot exceed the tight margin with bucket allocation.
		if err := s.SetGlobal("_filler", moelua.Bool(true)); err != nil {
			t.Fatalf("pre-seed SetGlobal _filler: %v", err)
		}
		s.CollectGarbage()
		avail := limit - s.MemoryUsage() - margin
		if avail > 64 {
			filler, err := s.NewString(strings.Repeat("x", int(avail-48)))
			if err != nil {
				t.Fatalf("filler String: %v", err)
			}
			if err := s.SetGlobal("_filler", filler); err != nil {
				t.Fatalf("SetGlobal _filler: %v", err)
			}
		}
	}

	t.Run("SetMetatable_roots_value_and_mt", func(t *testing.T) {
		s := moelua.New(moelua.WithMemoryLimit(limit))
		defer s.Close()
		// Create heavy table and fresh metatable held ONLY in Go variables (unpinned).
		tb := buildHeavyTable(t, s)
		mt, err := s.NewTable(0, 2)
		if err != nil {
			t.Fatal(err)
		}
		// Keep tb and mt temporarily rooted while creating filler, then unpin them to simulate
		// a caller holding Go-only Value handles right before SetMetatable.
		hTB, err := s.Pin(tb.Value())
		if err != nil {
			t.Fatal(err)
		}
		hMT, err := s.Pin(mt.Value())
		if err != nil {
			t.Fatal(err)
		}
		fillToMargin(t, s, 64)
		hTB.Release()
		hMT.Release()

		err = s.SetMetatable(tb.Value(), mt)
		if err == nil {
			// If it succeeded, live bytes including tb and mt must still fit within limit while pinned!
			h1, err := s.Pin(tb.Value())
			if err != nil {
				t.Fatal(err)
			}
			h2, err := s.Pin(mt.Value())
			if err != nil {
				t.Fatal(err)
			}
			s.CollectGarbage()
			usage := s.MemoryUsage()
			budget := s.BudgetUsage()
			h1.Release()
			h2.Release()
			if usage > limit || budget > limit {
				t.Fatalf("SetMetatable bypassed memory limit: usage=%d budget=%d > limit=%d", usage, budget, limit)
			}
		} else if !strings.Contains(err.Error(), "not enough memory") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("Call_and_Resume_root_fn_and_args_across_stack_growth", func(t *testing.T) {
		s := moelua.New(moelua.WithMemoryLimit(limit))
		defer s.Close()
		res, err := s.DoString(`return function(...) return select("#", ...) end`)
		if err != nil {
			t.Fatal(err)
		}
		callee := res[0]
		hFn, err := s.Pin(callee)
		if err != nil {
			t.Fatal(err)
		}
		tb := buildHeavyTable(t, s)
		hTB, err := s.Pin(tb.Value())
		if err != nil {
			t.Fatal(err)
		}
		fillToMargin(t, s, 256)
		hFn.Release()
		hTB.Release()

		args := make([]moelua.Value, 2000)
		args[0] = tb.Value()
		for i := 1; i < len(args); i++ {
			args[i] = moelua.Nil()
		}
		if _, err := s.Call(callee, args...); err == nil {
			h1, err := s.Pin(callee)
			if err != nil {
				t.Fatal(err)
			}
			h2, err := s.Pin(tb.Value())
			if err != nil {
				t.Fatal(err)
			}
			s.CollectGarbage()
			usage := s.MemoryUsage()
			budget := s.BudgetUsage()
			h1.Release()
			h2.Release()
			if usage > limit || budget > limit {
				t.Fatalf("Call bypassed memory limit across stack growth: usage=%d budget=%d > limit=%d", usage, budget, limit)
			}
		} else if !strings.Contains(err.Error(), "not enough memory") {
			t.Fatalf("unexpected Call error: %v", err)
		}

		// Also test Thread.Resume with unpinned heavy arg across stack growth.
		// Pin tb across NewThread (which only sees callee) and release right before Resume.
		hTB2, err := s.Pin(tb.Value())
		if err != nil {
			t.Fatal(err)
		}
		co, err := s.NewThread(callee)
		hTB2.Release()
		if err != nil {
			if !strings.Contains(err.Error(), "not enough memory") {
				t.Fatalf("unexpected NewThread error: %v", err)
			}
			return
		}
		if _, _, err := co.Resume(args...); err == nil {
			h1, err := s.Pin(tb.Value())
			if err != nil {
				t.Fatal(err)
			}
			s.CollectGarbage()
			usage := s.MemoryUsage()
			budget := s.BudgetUsage()
			h1.Release()
			if usage > limit || budget > limit {
				t.Fatalf("Thread.Resume bypassed memory limit across stack growth: usage=%d budget=%d > limit=%d", usage, budget, limit)
			}
		} else if !strings.Contains(err.Error(), "not enough memory") {
			t.Fatalf("unexpected Resume error: %v", err)
		}
	})

	t.Run("Preload_NewMetatable_NewUserdataWithMeta_AddSearcher_sweep", func(t *testing.T) {
		for _, delta := range []int64{0, 64, 128, 256, 512, 1024, 2048, 8192} {
			s := moelua.New(moelua.WithMemoryLimit(1 << 30))
			if err := s.SetGlobal("_sentinel", moelua.Int(1)); err != nil {
				s.Close()
				t.Fatal(err)
			}
			s.CollectGarbage()
			lim := s.MemoryUsage() + delta
			s.SetMemoryLimit(lim)

			_ = s.Preload("mod_sweep", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
				return []moelua.Value{moelua.Int(1)}, nil
			})
			mt, _, _ := s.NewMetatable("mt_sweep")
			if mt != nil {
				_, _ = s.NewUserdataWithMeta("payload", mt)
			}
			_ = s.AddSearcher("srch_sweep", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
				return nil, nil
			})
			s.AddFS(fstest.MapFS{"x.lua": {Data: []byte("return 1")}})

			// No-alloc write to existing global must NEVER fail with a leaked mem error.
			if err := s.SetGlobal("_sentinel", moelua.Int(2)); err != nil {
				s.Close()
				t.Fatalf("delta=%d: leaked mem error poisoned SetGlobal: %v", delta, err)
			}
			s.Close()
		}
	})
}

// TestStaleAbortErrDoesNotPoisonHostWrites verifies Track 1 A1 P1:
// after an instruction-limit or context abort, host writes (Table.Set, SetGlobal,
// Preload, NewMetatable, NewUserdataWithMeta) must NOT spuriously report the stale abort error.
func TestStaleAbortErrDoesNotPoisonHostWrites(t *testing.T) {
	t.Run("after_instruction_limit", func(t *testing.T) {
		s := moelua.New(moelua.WithInstructionLimit(10000))
		defer s.Close()
		tbl, err := s.NewTable(4, 4)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetGlobal("tbl", tbl.Value()); err != nil {
			t.Fatal(err)
		}

		_, err = s.DoString(`while true do end`)
		if !errors.Is(err, moelua.ErrInstructionLimit) {
			t.Fatalf("expected ErrInstructionLimit, got %v", err)
		}

		if err := tbl.Set(moelua.Int(1), moelua.Int(42)); err != nil {
			t.Fatalf("Table.Set failed with stale abortErr: %v", err)
		}
		if got := tbl.GetInt(1).Int(); got != 42 {
			t.Fatalf("expected tbl[1]==42, got %d", got)
		}
		if err := tbl.SetString("k", moelua.Int(7)); err != nil {
			t.Fatalf("Table.SetString failed with stale abortErr: %v", err)
		}
		if err := s.SetGlobal("g", moelua.Int(99)); err != nil {
			t.Fatalf("SetGlobal failed with stale abortErr: %v", err)
		}
		if err := s.Preload("m", func(*moelua.State, []moelua.Value) ([]moelua.Value, error) { return nil, nil }); err != nil {
			t.Fatalf("Preload failed with stale abortErr: %v", err)
		}
		mt, created, err := s.NewMetatable("after_insn_mt")
		if err != nil || !created || mt == nil {
			t.Fatalf("NewMetatable failed with stale abortErr: mt=%v created=%v err=%v", mt, created, err)
		}
		if _, err := s.NewUserdataWithMeta("u", mt); err != nil {
			t.Fatalf("NewUserdataWithMeta failed with stale abortErr: %v", err)
		}
	})

	t.Run("after_context_cancel", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		s := moelua.New(moelua.WithContext(ctx))
		defer s.Close()
		tbl, err := s.NewTable(0, 4)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetGlobal("tbl", tbl.Value()); err != nil {
			t.Fatal(err)
		}

		_, err = s.DoString(`while true do end`)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
		if err := tbl.SetString("after_cancel", moelua.Int(1)); err != nil {
			t.Fatalf("Table.SetString failed with stale ctx abortErr: %v", err)
		}
	})
}

func TestRegisterFuncReportsFailures(t *testing.T) {
	for _, register := range []struct {
		name string
		call func(*moelua.State, string) error
	}{
		{"multiple", func(s *moelua.State, name string) error {
			return s.RegisterFunc(name, func(*moelua.State, []moelua.Value) ([]moelua.Value, error) { return nil, nil })
		}},
		{"single", func(s *moelua.State, name string) error {
			return s.RegisterFunc1(name, func(*moelua.State, []moelua.Value) (moelua.Value, error) { return moelua.Nil(), nil })
		}},
	} {
		t.Run(register.name, func(t *testing.T) {
			t.Run("closed", func(t *testing.T) {
				s := moelua.New()
				s.Close()
				if err := register.call(s, "callback"); !errors.Is(err, moelua.ErrStateClosed) {
					t.Fatalf("registration error = %v, want ErrStateClosed", err)
				}
			})
			for _, stage := range []string{"closure", "global_key"} {
				t.Run(stage, func(t *testing.T) {
					s := moelua.New()
					defer s.Close()
					s.CollectGarbage()
					name := "callback"
					headroom := int64(1)
					if stage == "global_key" {
						headroom = 4096
						name = strings.Repeat("callback", 8192)
					}
					s.SetMemoryLimit(s.MemoryUsage() + headroom)
					if err := register.call(s, name); err == nil || !strings.Contains(err.Error(), "not enough memory") {
						t.Fatalf("registration error = %v, want memory error", err)
					}
					s.SetMemoryLimit(0)
					registered, err := s.GetGlobal(name)
					if err != nil {
						t.Fatal(err)
					}
					if !registered.IsNil() {
						t.Fatal("failed registration installed a global")
					}
					if err := register.call(s, "recovered"); err != nil {
						t.Fatalf("registration after failure: %v", err)
					}
				})
			}
		})
	}
}

func BenchmarkPinRelease(b *testing.B) {
	s := moelua.New()
	defer s.Close()
	tb, err := s.NewTable(0, 0)
	if err != nil {
		b.Fatal(err)
	}
	v := tb.Value()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		h, err := s.Pin(v)
		if err != nil {
			b.Fatal(err)
		}
		h.Release()
	}
}

func TestPinOverflowEnforcesMemoryLimit(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	var handles [8]*moelua.Handle
	for i := range handles {
		h, err := s.Pin(moelua.Int(int64(i + 1)))
		if err != nil {
			t.Fatalf("inline Pin #%d failed: %v", i, err)
		}
		handles[i] = h
	}
	defer func() {
		for _, h := range handles {
			if h != nil {
				h.Release()
			}
		}
	}()

	s.CollectGarbage()
	limit := s.BudgetUsage()
	s.SetMemoryLimit(limit)

	// 9th Pin would grow overflow storage past limit and must be rejected.
	if h9, err := s.Pin(moelua.Int(9)); err == nil || h9 != nil {
		t.Fatalf("9th Pin under exact budget = (%v, %v), want (nil, memory error)", h9, err)
	}
	if got := s.BudgetUsage(); got > limit {
		t.Fatalf("BudgetUsage=%d exceeded limit=%d after rejected 9th Pin", got, limit)
	}
	// Existing 8 handles remain intact.
	for i, h := range handles {
		if got := h.Value().Int(); got != int64(i+1) {
			t.Fatalf("handle[%d] corrupted after rejected Pin: got %d, want %d", i, got, i+1)
		}
	}
	// Releasing one inline handle allows reusing the free slot within limit.
	handles[3].Release()
	handles[3] = nil
	reused, err := s.Pin(moelua.Int(42))
	if err != nil {
		t.Fatalf("Pin after releasing inline slot failed: %v", err)
	}
	handles[3] = reused
	if got := s.BudgetUsage(); got > limit {
		t.Fatalf("BudgetUsage=%d exceeded limit=%d after free-slot reuse", got, limit)
	}
}

func TestPinClosedStateLifecycle(t *testing.T) {
	s := moelua.New()
	tb, err := s.NewTable(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	v := tb.Value()

	// Pin held before Close.
	h, err := s.Pin(v)
	if err != nil || h == nil {
		t.Fatalf("Pin before Close = (%v, %v), want valid handle", h, err)
	}

	s.Close()

	// Handle held across Close reports Nil and Release/double-Release are safe no-ops.
	if !h.Value().IsNil() {
		t.Fatalf("Handle.Value after Close = %v, want Nil", h.Value())
	}
	h.Release()
	h.Release()

	// Pin after Close must fail with ErrStateClosed and return nil Handle.
	if h2, err := s.Pin(v); h2 != nil || !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("Pin after Close = (%v, %v), want (nil, ErrStateClosed)", h2, err)
	}
}

func TestPR02PublicDebugUpvalueIDBudget(t *testing.T) {
	var oomCount, okCount int
	for headroom := int64(0); headroom <= 4096; headroom += 16 {
		s := moelua.New()
		if _, err := s.DoString(`
			iter = string.gmatch("ab", ".")
			local uid = debug.upvalueid
			function probe()
				return uid(iter, 1)
			end
		`); err != nil {
			s.Close()
			t.Fatal(err)
		}
		probeFn, err := s.GetGlobal("probe")
		if err != nil {
			s.Close()
			t.Fatal(err)
		}
		s.CollectGarbage()
		s.CollectGarbage()
		limit := s.BudgetUsage() + headroom
		s.SetMemoryLimit(limit)

		res, callErr := s.Call(probeFn)
		if callErr != nil {
			if !strings.Contains(callErr.Error(), "not enough memory") {
				s.Close()
				t.Fatalf("headroom=%d: unexpected error: %v", headroom, callErr)
			}
			if got := s.BudgetUsage(); got > limit {
				s.Close()
				t.Fatalf("headroom=%d: rejected debug.upvalueid overshot limit: budget=%d > limit=%d", headroom, got, limit)
			}
			oomCount++
			s.Close()
			continue
		}
		if got := s.BudgetUsage(); got > limit {
			s.Close()
			t.Fatalf("headroom=%d: debug.upvalueid succeeded but overshot limit: budget=%d > limit=%d", headroom, got, limit)
		}
		if len(res) != 1 || res[0].IsNil() {
			s.Close()
			t.Fatalf("headroom=%d: debug.upvalueid returned %v, want non-nil token", headroom, res)
		}
		okCount++
		s.Close()
	}
	if oomCount == 0 || okCount == 0 {
		t.Fatalf("expected both OOM and success across sweep: oom=%d ok=%d", oomCount, okCount)
	}
}

func TestHostHookMemoryLimitAndPreservation(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// Fill GoRefs to trigger growth on next SetHostHook by creating pinned userdata.
	for i := 0; i < 64; i++ {
		ud, err := s.NewUserdata(struct{ id int }{i})
		if err != nil {
			t.Fatalf("NewUserdata failed: %v", err)
		}
		if _, err := s.Pin(ud); err != nil {
			t.Fatalf("Pin failed: %v", err)
		}
	}

	hookAFires := 0
	hookA := func(_ *moelua.State, _ moelua.HookEvent, _ int) error {
		hookAFires++
		return nil
	}
	if err := s.SetHostHook(hookA, moelua.HookMaskCount, 1); err != nil {
		t.Fatalf("initial SetHostHook failed: %v", err)
	}

	// Replace hookA with hookB under 0 headroom: in-place slot reuse must succeed.
	s.CollectGarbage()
	limit := s.BudgetUsage()
	s.SetMemoryLimit(limit)

	hookBFires := 0
	hookB := func(_ *moelua.State, _ moelua.HookEvent, _ int) error {
		hookBFires++
		return nil
	}
	if err := s.SetHostHook(hookB, moelua.HookMaskCount, 1); err != nil {
		t.Fatalf("in-place SetHostHook replacement at 0 headroom failed: %v", err)
	}
	if got := s.BudgetUsage(); got > limit {
		t.Fatalf("in-place SetHostHook overshot limit: budget=%d > limit=%d", got, limit)
	}

	// Clear limit briefly to run a tiny loop and confirm hookB is active, not hookA.
	s.SetMemoryLimit(0)
	if _, err := s.DoString(`local x = 0; for i = 1, 5 do x = x + i end`); err != nil {
		t.Fatalf("DoString failed: %v", err)
	}
	if hookAFires != 0 || hookBFires == 0 {
		t.Fatalf("expected hookB to fire (got hookA=%d hookB=%d)", hookAFires, hookBFires)
	}
}
