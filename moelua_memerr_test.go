package moelua_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/yuchanns/moelua"
)

// TestEmbeddingAPIMemErrUnpinnedSweep implements a memerr.lua-style critical memory-limit
// sweep across all allocating Go embedding API methods while holding unpinned Go-side Lua
// values, verifying:
//   - emergency GC recounts never lose Go-held arguments/receivers (memory limit is never bypassed)
//   - post-GC MemoryUsage() stays <= memLimit whenever an operation succeeds
//   - a stale memExceeded flag never poisons subsequent host writes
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
		s := mustNewState(t, moelua.WithMemoryLimit(limit))
		defer s.Close()
		// Create heavy table and fresh metatable held ONLY in Go variables (unpinned).
		tb := buildHeavyTable(t, s)
		mt, err := s.NewTable(0, 2)
		if err != nil {
			t.Fatal(err)
		}
		// Keep tb and mt temporarily rooted while creating filler, then unpin them to simulate
		// a caller holding Go-only Value handles right before SetMetatable.
		hs, err := s.PinAll(tb.Value(), mt.Value())
		if err != nil {
			t.Fatal(err)
		}
		fillToMargin(t, s, 64)
		hs[0].Release()
		hs[1].Release()

		err = s.SetMetatable(tb.Value(), mt)
		if err == nil {
			// If it succeeded, live bytes including tb and mt must still fit within limit!
			hs2, err2 := s.PinAll(tb.Value(), mt.Value())
			if err2 != nil {
				t.Fatalf("PinAll failed after SetMetatable: %v", err2)
			}
			s.CollectGarbage()
			usage := s.MemoryUsage()
			hs2[0].Release()
			hs2[1].Release()
			if usage > limit {
				t.Fatalf("SetMetatable bypassed memory limit: usage=%d > limit=%d", usage, limit)
			}
		} else if !strings.Contains(err.Error(), "not enough memory") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("Call_and_Resume_root_fn_and_args_across_stack_growth", func(t *testing.T) {
		s := mustNewState(t, moelua.WithMemoryLimit(limit))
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
			hs, perr := s.PinAll(callee, tb.Value())
			if perr != nil {
				t.Fatalf("PinAll failed after Call: %v", perr)
			}
			s.CollectGarbage()
			usage := s.MemoryUsage()
			hs[0].Release()
			hs[1].Release()
			if usage > limit {
				t.Fatalf("Call bypassed memory limit across stack growth: usage=%d > limit=%d", usage, limit)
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
			h1, err1 := s.Pin(tb.Value())
			if err1 != nil {
				t.Fatalf("Pin failed after Resume: %v", err1)
			}
			s.CollectGarbage()
			usage := s.MemoryUsage()
			h1.Release()
			if usage > limit {
				t.Fatalf("Thread.Resume bypassed memory limit across stack growth: usage=%d > limit=%d", usage, limit)
			}
		} else if !strings.Contains(err.Error(), "not enough memory") {
			t.Fatalf("unexpected Resume error: %v", err)
		}
	})

	t.Run("Preload_NewMetatable_NewUserdataWithMeta_AddSearcher_sweep", func(t *testing.T) {
		for _, delta := range []int64{0, 64, 128, 256, 512, 1024, 2048, 8192} {
			s := mustNewState(t, moelua.WithMemoryLimit(1<<30))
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
			if tbl, _ := s.NewTable(0, 8); tbl != nil {
				_ = tbl.SetString("k", moelua.Int(1))
				_ = tbl.SetInt(1, moelua.Int(1))
				_ = tbl.Set(moelua.Int(2), moelua.Int(2))
			}
			_, _ = s.NewString("str_sweep")
			_, _ = s.NewFunc("fn_sweep", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) { return nil, nil })
			_, _ = s.NewFunc1("fn1_sweep", func(_ *moelua.State, _ []moelua.Value) (moelua.Value, error) { return moelua.Nil(), nil })
			_, _ = s.NewUserdata(delta)
			mt, _, _ := s.NewMetatable("mt_sweep")
			if mt != nil {
				_, _ = s.NewUserdataWithMeta("payload", mt)
			}
			_ = s.AddSearcher("srch_sweep", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
				return nil, nil
			})
			_ = s.AddFS(fstest.MapFS{"x.lua": {Data: []byte("return 1")}})

			// No-alloc write to existing global must NEVER fail with a leaked mem error.
			if err := s.SetGlobal("_sentinel", moelua.Int(2)); err != nil {
				s.Close()
				t.Fatalf("delta=%d: leaked mem error poisoned SetGlobal: %v", delta, err)
			}
			s.Close()
		}
	})

	t.Run("operand_rooting_and_lookup_preserves_limit", func(t *testing.T) {
		check := func(t *testing.T, name string, fn func(*testing.T, *moelua.State) (int64, *moelua.Handle)) {
			t.Run(name, func(t *testing.T) {
				s := mustNewState(t)
				defer s.Close()
				lim, pin := fn(t, s)
				if pin != nil {
					defer pin.Release()
				}
				s.CollectGarbage()
				if usage := s.MemoryUsage(); usage > lim {
					t.Fatalf("%s: recounted MemoryUsage()=%d exceeded limit=%d", name, usage, lim)
				}
			})
		}

		check(t, "TableGetString_before_SetString", func(t *testing.T, s *moelua.State) (int64, *moelua.Handle) {
			const lim = int64(65536)
			s.SetMemoryLimit(lim)
			tbl, err := s.NewTable(0, 0)
			if err != nil {
				t.Fatal(err)
			}
			_ = s.SetGlobal("t", tbl.Value())
			s.CollectGarbage()
			for i := range 500 {
				k := fmt.Sprintf("k%039d", i)
				_ = tbl.GetString(k)
				_ = tbl.SetString(k, moelua.Nil())
				if err := tbl.SetString(k, moelua.Int(int64(i))); err != nil {
					return lim, nil
				}
			}
			t.Fatal("expected memory limit error")
			return lim, nil
		})
		check(t, "GetMetatableByName_before_NewMetatable", func(t *testing.T, s *moelua.State) (int64, *moelua.Handle) {
			const lim = int64(65536)
			s.SetMemoryLimit(lim)
			s.CollectGarbage()
			for i := range 300 {
				n := fmt.Sprintf("m%039d", i)
				_ = s.GetMetatableByName(n)
				if _, _, err := s.NewMetatable(n); err != nil {
					return lim, nil
				}
			}
			t.Fatal("expected memory limit error")
			return lim, nil
		})
		t.Run("GlobalKeyAllocationErrors", func(t *testing.T) {
			name := strings.Repeat("global-key", 8192)
			for _, op := range []string{"get", "set", "set_nil"} {
				s := mustNewState(t)
				s.CollectGarbage()
				s.SetMemoryLimit(s.MemoryUsage() + 1024)
				var err error
				switch op {
				case "get":
					_, err = s.GetGlobal(name)
				case "set":
					err = s.SetGlobal(name, moelua.Int(1))
				case "set_nil":
					err = s.SetGlobal(name, moelua.Nil())
				}
				if err == nil || !strings.Contains(err.Error(), "not enough memory") {
					s.Close()
					t.Fatalf("%s error = %v", op, err)
				}
				s.SetMemoryLimit(0)
				if got, err := s.GetGlobal(name); err != nil || !got.IsNil() {
					s.Close()
					t.Fatalf("%s mutated global: %v, %v", op, got, err)
				}
				if err := s.SetGlobal(name, moelua.Int(7)); err != nil {
					s.Close()
					t.Fatalf("%s recovery: %v", op, err)
				}
				s.Close()
			}
		})

		for _, tc := range []struct {
			name string
			run  func(*testing.T, *moelua.State) (int64, *moelua.Handle)
		}{
			{"SetGlobal_val_key", func(t *testing.T, s *moelua.State) (int64, *moelua.Handle) {
				const lim = int64(65536)
				s.SetMemoryLimit(lim)
				s.CollectGarbage()
				n := int((lim - s.MemoryUsage()) * 3 / 5)
				v, err := s.NewString(strings.Repeat("v", n))
				if err != nil {
					t.Fatal(err)
				}
				_ = s.SetGlobal(strings.Repeat("k", n), v)
				return lim, nil
			}},
			{"TableSetString_val_key", func(t *testing.T, s *moelua.State) (int64, *moelua.Handle) {
				const lim = int64(65536)
				s.SetMemoryLimit(lim)
				tbl, _ := s.NewTable(0, 0)
				_ = s.SetGlobal("t", tbl.Value())
				s.CollectGarbage()
				n := int((lim - s.MemoryUsage()) * 3 / 5)
				v, err := s.NewString(strings.Repeat("v", n))
				if err != nil {
					t.Fatal(err)
				}
				_ = tbl.SetString(strings.Repeat("k", n), v)
				return lim, nil
			}},
			{"TableSetInt", func(t *testing.T, s *moelua.State) (int64, *moelua.Handle) {
				tbl, _ := s.NewTable(2000, 0)
				_ = s.SetGlobal("t", tbl.Value())
				s.CollectGarbage()
				lim := s.MemoryUsage() + 50000
				s.SetMemoryLimit(lim)
				v, _ := s.NewString(strings.Repeat("v", 30000))
				_ = tbl.SetInt(1, v)
				return lim, nil
			}},
			{"TableSet_int", func(t *testing.T, s *moelua.State) (int64, *moelua.Handle) {
				tbl, _ := s.NewTable(2000, 0)
				_ = s.SetGlobal("t", tbl.Value())
				s.CollectGarbage()
				lim := s.MemoryUsage() + 50000
				s.SetMemoryLimit(lim)
				v, _ := s.NewString(strings.Repeat("v", 30000))
				_ = tbl.Set(moelua.Int(1), v)
				return lim, nil
			}},
			{"TableSetString_key", func(t *testing.T, s *moelua.State) (int64, *moelua.Handle) {
				tbl, _ := s.NewTable(0, 0)
				_ = s.SetGlobal("t", tbl.Value())
				s.CollectGarbage()
				lim := s.MemoryUsage() + 30048
				s.SetMemoryLimit(lim)
				_ = tbl.SetString(strings.Repeat("k", 30000), moelua.Int(1))
				return lim, nil
			}},
			{"Preload", func(t *testing.T, s *moelua.State) (int64, *moelua.Handle) {
				name := strings.Repeat("p", 30000)
				s.CollectGarbage()
				lim := s.MemoryUsage() + int64(len(name)) + 56
				s.SetMemoryLimit(lim)
				_ = s.Preload(name, func(*moelua.State, []moelua.Value) ([]moelua.Value, error) { return nil, nil })
				return lim, nil
			}},
			{"NewMetatable", func(t *testing.T, s *moelua.State) (int64, *moelua.Handle) {
				name := strings.Repeat("m", 30000)
				s.CollectGarbage()
				lim := s.MemoryUsage() + int64(len(name)) + 56
				s.SetMemoryLimit(lim)
				_, _, _ = s.NewMetatable(name)
				return lim, nil
			}},
			{"NewThread", func(t *testing.T, s *moelua.State) (int64, *moelua.Handle) {
				rets, err := s.DoString(`local big = string.rep("c", 35000) return function() return #big end`)
				if err != nil {
					t.Fatal(err)
				}
				lim := s.MemoryUsage() + 5000
				s.SetMemoryLimit(lim)
				if th, err := s.NewThread(rets[0]); err == nil {
					h, perr := s.Pin(th.Value())
					if perr != nil {
						t.Fatalf("NewThread succeeded but Pin failed: %v", perr)
					}
					return lim, h
				}
				return lim, nil
			}},
			{"NewUserdataWithMeta", func(t *testing.T, s *moelua.State) (int64, *moelua.Handle) {
				rets, err := s.DoString(`return {payload = string.rep("m", 30000)}`)
				if err != nil {
					t.Fatal(err)
				}
				mt := s.TableOf(rets[0])
				pin, err := s.Pin(rets[0])
				if err != nil {
					t.Fatal(err)
				}
				s.CollectGarbage()
				pin.Release()
				lim := s.MemoryUsage() + 32
				s.SetMemoryLimit(lim)
				if u, err := s.NewUserdataWithMeta(struct{}{}, mt); err == nil {
					h, perr := s.Pin(u)
					if perr != nil {
						t.Fatalf("NewUserdataWithMeta succeeded but Pin failed: %v", perr)
					}
					return lim, h
				}
				return lim, nil
			}},
		} {
			check(t, tc.name, tc.run)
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
				s := mustNewState(t)
				s.Close()
				if err := register.call(s, "callback"); !errors.Is(err, moelua.ErrStateClosed) {
					t.Fatalf("registration error = %v, want ErrStateClosed", err)
				}
			})
			for _, stage := range []string{"closure", "global_key"} {
				t.Run(stage, func(t *testing.T) {
					s := mustNewState(t)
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
					st := s.MemoryStats()
					if st.Live <= 0 || st.Metadata <= 0 || st.Reserved != 0 || st.Temporary != 0 || st.Used() != s.MemoryUsage() || st.Budget() != st.Used() {
						t.Fatalf("MemoryStats invariant failed: %+v usage=%d", st, s.MemoryUsage())
					}
				})
			}
		})
	}
}
