package moelua_test

import (
	"errors"
	"fmt"
	"io"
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
			_, _ = s.NewUserdata(delta, 0)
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
				_, _ = s.GetMetatableByName(n)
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

type observedReader struct {
	r      io.Reader
	onRead func()
}

func (r observedReader) Read(p []byte) (int, error) {
	r.onRead()
	return r.r.Read(p)
}

func TestGCControlAndMemoryAPILifecycle(t *testing.T) {
	t.Run("GoLuaSharedGCControl", func(t *testing.T) {
		s := mustNewState(t, moelua.WithLibs(moelua.LibSafe|moelua.LibDebug), moelua.WithNoEnv())

		// 1. Default mode, running state, and all 6 Lua 5.5.1 default GC parameters.
		if s.GCMode() != moelua.GCIncremental {
			t.Fatalf("default GCMode = %v, want GCIncremental", s.GCMode())
		}
		if running, err := s.GCIsRunning(); err != nil || !running {
			t.Fatalf("default GCIsRunning = (%v, %v), want (true, nil)", running, err)
		}
		wantDefaults := []struct {
			param moelua.GCParam
			name  string
			val   int
		}{
			{moelua.GCParamMinorMul, "minormul", 20},
			{moelua.GCParamMajorMinor, "majorminor", 50},
			{moelua.GCParamMinorMajor, "minormajor", 68},
			{moelua.GCParamPause, "pause", 250},
			{moelua.GCParamStepMul, "stepmul", 200},
			{moelua.GCParamStepSize, "stepsize", 9600},
		}
		for _, tc := range wantDefaults {
			got, err := s.GCParam(tc.param)
			if err != nil || got != tc.val {
				t.Fatalf("GCParam(%s) = (%d, %v), want (%d, nil)", tc.name, got, err, tc.val)
			}
			v, err := s.DoString(fmt.Sprintf(`return collectgarbage("param", %q)`, tc.name))
			if err != nil || v[0].Int() != int64(got) {
				t.Fatalf("Lua param(%s) = (%v, %v), want %d", tc.name, v, err, got)
			}
		}

		// Invalid Go parameter / value / mode checks, Lua number-to-string coercion,
		// C int (int32) param truncation, and NUL-terminated option matching.
		if _, err := s.GCParam(moelua.GCParam(99)); err == nil {
			t.Fatal("expected error for invalid GCParam query")
		}
		if _, err := s.SetGCParam(moelua.GCParamPause, -1); err == nil {
			t.Fatal("expected error for negative SetGCParam value")
		}
		if _, err := s.SetGCMode(moelua.GCMode(99)); err == nil {
			t.Fatal("expected error for invalid GCMode")
		}
		v, err := s.DoString(`
			local ok1, e1 = pcall(collectgarbage, 123)
			local ok2, e2 = pcall(collectgarbage, "param", 123)
			local ok3, e3 = pcall(collectgarbage, "bad\0tail")
			local ok4, e4 = pcall(collectgarbage, "param", "wat\0tail")
			collectgarbage("stop")
			local nulRun = collectgarbage("isrunning\0tail")
			local nulPause = collectgarbage("param", "pause\0tail")
			collectgarbage("restart")
			local res = {}
			for i, val in ipairs({2147483648, 4294967296 + 200, -4294967296 + 200, math.mininteger}) do
				collectgarbage("param", "pause", 250)
				collectgarbage("param", "pause", val)
				res[i] = collectgarbage("param", "pause")
			end
			collectgarbage("param", "pause", 250)
			return ok1, e1, ok2, e2, ok3, e3, ok4, e4, nulRun, nulPause, res[1], res[2], res[3], res[4]
		`)
		if err != nil {
			t.Fatal(err)
		}
		if v[0].IsTrue() || !strings.Contains(s.FormatValue(v[1]), "invalid option '123'") ||
			v[2].IsTrue() || !strings.Contains(s.FormatValue(v[3]), "invalid option '123'") ||
			v[4].IsTrue() || !strings.Contains(s.FormatValue(v[5]), "invalid option 'bad'") || strings.Contains(s.FormatValue(v[5]), "tail") ||
			v[6].IsTrue() || !strings.Contains(s.FormatValue(v[7]), "invalid option 'wat'") || strings.Contains(s.FormatValue(v[7]), "tail") ||
			v[8].IsTrue() || v[9].Int() != 250 ||
			v[10].Int() != 250 || v[11].Int() != 200 || v[12].Int() != 200 || v[13].Int() != 0 {
			t.Fatalf("collectgarbage option/int32 parity mismatch: %v", v)
		}

		// 2. Parameter saturation (500000 -> 396800), RestartGC / Lua restart debt=0 timing
		// without premature finalizer execution, and stopped 20000-byte debt bound (lgc.c:1745).
		prevPause, err := s.SetGCParam(moelua.GCParamPause, 500000)
		if err != nil || prevPause != 250 {
			t.Fatalf("SetGCParam(pause, 500000) = (%d, %v), want (250, nil)", prevPause, err)
		}
		if cur, err := s.GCParam(moelua.GCParamPause); err != nil || cur != 396800 {
			t.Fatalf("saturated pause = (%d, %v), want (396800, nil)", cur, err)
		}
		if _, err := s.SetGCParam(moelua.GCParamStepMul, 0); err != nil {
			t.Fatal(err)
		}
		if err := s.CollectGarbage(); err != nil {
			t.Fatal(err)
		}
		// Under huge pause=396800, StepGC(1) must not trigger work until RestartGC resets debt=0.
		if fin, err := s.StepGC(1); err != nil || fin {
			t.Fatalf("StepGC(1) under huge pause = (%v, %v), want (false, nil)", fin, err)
		}
		if err := s.RestartGC(); err != nil {
			t.Fatal(err)
		}
		if fin, err := s.StepGC(1); err != nil || !fin {
			t.Fatalf("StepGC(1) immediately after RestartGC = (%v, %v), want (true, nil)", fin, err)
		}
		// Lua collectgarbage("restart") must leave debt=0 without prematurely running __gc on return
		// or after table growth + non-checking query ("isrunning"), while pushing a mode string
		// ("incremental") matches lapi.c:lua_pushstring -> luaC_checkGC.
		if err := s.SetGlobal("_gc_answer", moelua.Int(42)); err != nil {
			t.Fatal(err)
		}
		if err := s.RegisterFunc1("host_op", func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
			switch st.FormatValue(args[0]) {
			case "get":
				return st.GetGlobal("_gc_answer")
			case "set":
				return moelua.Int(42), st.SetGlobal("_gc_answer", moelua.Int(43))
			default:
				if _, err := st.NewString("answer"); err != nil {
					return moelua.Nil(), err
				}
				return st.GetGlobal("_gc_answer")
			}
		}); err != nil {
			t.Fatal(err)
		}
		v, err = s.DoString(`
			local keep = {}
			local function setup(onGC)
				collectgarbage("collect")
				collectgarbage("stop")
				local fin = false
				local t = setmetatable({}, {__gc = function() fin = true; if onGC then onGC() end end})
				return function() return fin end, function() local x = t; t = nil; return x end
			end
			local f1, drop1 = setup()
			drop1()
			local y, mt = {}, {}
			collectgarbage("restart")
			local r1 = f1()
			for i = 1, 16 do keep[i] = i end
			local _ = collectgarbage("isrunning")
			local _ = setmetatable(y, mt)
			local _ = host_op("get")
			local _ = host_op("set")
			local a1 = f1()
			local s1 = collectgarbage("step", 1)
			local c1 = f1()

			local callerOK = false
			local f2, drop2 = setup(function()
				local info = debug.getinfo(3, "fS")
				callerOK = info and info.func == collectgarbage and info.what == "C"
			end)
			drop2()
			collectgarbage("restart")
			local _ = collectgarbage("isrunning")
			local a2 = f2()
			local _ = collectgarbage("incremental")
			local b2 = f2()
			local s2 = collectgarbage("step", 1)

			local f3, take3 = setup()
			collectgarbage("restart")
			local _ = type(take3())
			local a3 = f3()
			local s3 = collectgarbage("step", 1)

			local f4, drop4 = setup()
			drop4()
			local z = setmetatable({}, {__tostring = function() return f4() and "after" or "before" end})
			collectgarbage("restart")
			local ts = tostring(z)
			local a4 = f4()

			local f5, drop5 = setup()
			drop5()
			collectgarbage("restart")
			local _ = string.len(123)
			local a5 = f5()

			local f6, drop6 = setup()
			drop6()
			collectgarbage("restart")
			local _ = pairs(z)
			local a6 = f6()

			local f7, drop7 = setup(function() _gc_answer = 44 end)
			drop7()
			collectgarbage("restart")
			local mid7 = host_op("str")
			local a7 = f7()
			return r1, a1, s1, c1, a2, b2, s2, callerOK, a3, s3, ts, a4, a5, a6, mid7, a7
		`)
		if err != nil || v[0].IsTrue() || v[1].IsTrue() || !v[2].IsTrue() || !v[3].IsTrue() ||
			v[4].IsTrue() || !v[5].IsTrue() || v[6].IsTrue() || !v[7].IsTrue() ||
			v[8].IsTrue() || v[9].IsTrue() || s.FormatValue(v[10]) != "after" || !v[11].IsTrue() ||
			!v[12].IsTrue() || !v[13].IsTrue() || v[14].Int() != 44 || !v[15].IsTrue() {
			t.Fatalf("Lua restart/checkGC timing = (%v, %v)", v, err)
		}
		// Restore default pause=250: StopGC + allocating > pause keeps debt bounded at 20000 bytes
		// (lgc.c:1745), so StepGC(1) stays false while StepGC(25000) finishes a cycle without unblocking GC.
		if _, err := s.SetGCParam(moelua.GCParamPause, 250); err != nil {
			t.Fatal(err)
		}
		if err := s.CollectGarbage(); err != nil {
			t.Fatal(err)
		}
		if err := s.StopGC(); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DoString(`local t = {}; for i = 1, 2000 do t[i] = {i, i+1, i+2} end`); err != nil {
			t.Fatal(err)
		}
		if fin, err := s.StepGC(1); err != nil || fin {
			t.Fatalf("StepGC(1) while stopped after allocs = (%v, %v), want (false, nil)", fin, err)
		}
		if fin, err := s.StepGC(25000); err != nil || !fin {
			t.Fatalf("StepGC(25000) while stopped = (%v, %v), want (true, nil)", fin, err)
		}
		if running, err := s.GCIsRunning(); err != nil || running {
			t.Fatalf("GCIsRunning after StepGC while stopped = (%v, %v), want (false, nil)", running, err)
		}
		if err := s.RestartGC(); err != nil {
			t.Fatal(err)
		}
		mustSetParam := func(p moelua.GCParam, val int) {
			t.Helper()
			if _, err := s.SetGCParam(p, val); err != nil {
				t.Fatalf("SetGCParam(%v, %d): %v", p, val, err)
			}
		}
		mustSetParam(moelua.GCParamStepMul, 200)

		// 3. Shared mode switching (incremental <-> generational), automatic minor->major next-step
		// setminordebt pacing (lgc.c:1753-1755), and coroutine self-close on SetGCMode(GCGenerational).
		prevMode, err := s.SetGCMode(moelua.GCGenerational)
		if err != nil || prevMode != moelua.GCIncremental || s.GCMode() != moelua.GCGenerational {
			t.Fatalf("SetGCMode(Gen) = (%v, %v) cur=%v", prevMode, err, s.GCMode())
		}
		if v, err := s.DoString(`return collectgarbage("incremental")`); err != nil || s.FormatValue(v[0]) != "generational" || s.GCMode() != moelua.GCIncremental {
			t.Fatalf("Lua switch to incremental = (%v, %v) cur=%v", v, err, s.GCMode())
		}
		mustSetParam(moelua.GCParamMinorMul, 0)
		mustSetParam(moelua.GCParamMinorMajor, 1)
		mustSetParam(moelua.GCParamStepMul, 0)
		mustSetParam(moelua.GCParamMajorMinor, 500000)
		if _, err := s.SetGCMode(moelua.GCGenerational); err != nil {
			t.Fatal(err)
		}
		if err := s.StopGC(); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DoString(`_G._gen_keep = {}; for i = 1, 5000 do _gen_keep[i] = {i} end`); err != nil {
			t.Fatal(err)
		}
		s1, e1 := s.StepGC(0)
		s2, e2 := s.StepGC(0)
		s3, e3 := s.StepGC(1)
		s4, e4 := s.StepGC(0)
		stillRunning, e5 := s.GCIsRunning()
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil || e5 != nil || s1 || s2 || !s3 || !s4 || stillRunning {
			t.Fatalf("minor->major step sequence = (%v,%v,%v,%v running=%v errs=%v,%v,%v,%v,%v), want (false,false,true,true running=false)",
				s1, s2, s3, s4, stillRunning, e1, e2, e3, e4, e5)
		}
		if err := s.SetGlobal("_gen_keep", moelua.Nil()); err != nil {
			t.Fatal(err)
		}
		if err := s.RestartGC(); err != nil {
			t.Fatal(err)
		}
		mustSetParam(moelua.GCParamMinorMul, 20)
		mustSetParam(moelua.GCParamMinorMajor, 70)
		mustSetParam(moelua.GCParamMajorMinor, 50)
		mustSetParam(moelua.GCParamStepMul, 200)
		if _, err := s.SetGCMode(moelua.GCIncremental); err != nil {
			t.Fatal(err)
		}

		// 4. Inside __gc finalizer (GCSTPGC), during Close() (GCSTPCLS), and after Close():
		// all 9 Go GC control methods return the expected sentinel error without mutating state.
		checkAllControls := func(cur *moelua.State, stage string, wantErr error) {
			t.Helper()
			ops := []struct {
				name string
				err  error
			}{
				{"StopGC", cur.StopGC()},
				{"RestartGC", cur.RestartGC()},
				{"CollectGarbage", cur.CollectGarbage()},
				{"StepGC", func() error { _, e := cur.StepGC(0); return e }()},
				{"GCIsRunning", func() error { _, e := cur.GCIsRunning(); return e }()},
				{"SetGCMode", func() error { _, e := cur.SetGCMode(moelua.GCGenerational); return e }()},
				{"GCParam", func() error { _, e := cur.GCParam(moelua.GCParamPause); return e }()},
				{"SetGCParam", func() error { _, e := cur.SetGCParam(moelua.GCParamPause, 120); return e }()},
				{"GCCount", func() error { _, e := cur.GCCount(); return e }()},
			}
			for _, op := range ops {
				if !errors.Is(op.err, wantErr) {
					t.Errorf("%s %s = %v, want %v", stage, op.name, op.err, wantErr)
				}
			}
		}
		var sawGCFin, sawCloseFin bool
		if err := s.RegisterFunc("check_stopped", func(cur *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			stage := cur.FormatValue(args[0])
			checkAllControls(cur, stage, moelua.ErrGCStopped)
			if cur.MemoryUsage() <= 0 {
				t.Errorf("%s MemoryUsage = %d, want > 0 while State is live", stage, cur.MemoryUsage())
			}
			if stage == "gc" {
				sawGCFin = true
			} else {
				if len(args) < 3 || !args[1].IsTrue() || args[2].Int() != -1 {
					t.Errorf("close finalizer Lua collectgarbage checks failed: countNil=%v param=%v", args[1], args[2])
				}
				sawCloseFin = true
			}
			return nil, nil
		}); err != nil {
			t.Fatal(err)
		}
		v, err = s.DoString(`
			local r = {}
			do
				local _ = setmetatable({}, {__gc = function()
					check_stopped("gc")
					r.nils = collectgarbage("collect") == nil and collectgarbage("stop") == nil and
						collectgarbage("restart") == nil and collectgarbage("count") == nil and
						collectgarbage("step", 0) == nil and collectgarbage("isrunning") == nil and
						collectgarbage("incremental") == nil and collectgarbage("generational") == nil
					r.param = collectgarbage("param", "pause")
					r.param_set = collectgarbage("param", "pause", 120)
				end})
			end
			collectgarbage("collect")
			_G.close_fin = setmetatable({}, {__gc = function()
				check_stopped("close", collectgarbage("count") == nil, collectgarbage("param", "pause"))
			end})
			return r.nils, r.param, r.param_set
		`)
		if err != nil || !sawGCFin || !v[0].IsTrue() || v[1].Int() != -1 || v[2].Int() != -1 {
			t.Fatalf("in-finalizer collectgarbage = (%v, %v, sawGCFin=%v)", v, err, sawGCFin)
		}
		if cur, err := s.GCParam(moelua.GCParamPause); err != nil || cur != 250 {
			t.Fatalf("pause mutated inside finalizer: got (%d, %v), want 250", cur, err)
		}

		// 5. Close runs remaining finalizers under GCSTPCLS and leaves all controls returning ErrStateClosed.
		s.Close()
		if !sawCloseFin {
			t.Fatal("Close() did not run close_fin finalizer")
		}
		if s.MemoryUsage() != 0 || s.MemoryLimit() != 0 || s.MemoryStats() != (moelua.MemoryStats{}) || s.GCMode() != moelua.GCIncremental {
			t.Fatalf("closed State stats non-zero: usage=%d limit=%d stats=%+v mode=%v",
				s.MemoryUsage(), s.MemoryLimit(), s.MemoryStats(), s.GCMode())
		}
		s.SetMemoryLimit(4096)
		if s.MemoryLimit() != 0 {
			t.Fatalf("SetMemoryLimit mutated closed State: %d", s.MemoryLimit())
		}
		checkAllControls(s, "closed", moelua.ErrStateClosed)

		// 6. Coroutine self-close inside __gc aborts remaining finalizers, keeps GCSTPGC set
		// on the State (matching lgc.c:GCTM longjmp), and still drains pending finalizers on Close().
		sc := mustNewState(t, moelua.WithLibs(moelua.LibSafe), moelua.WithNoEnv())
		var sawPendingA bool
		if err := sc.RegisterFunc("mark_a", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			sawPendingA = true
			return nil, nil
		}); err != nil {
			sc.Close()
			t.Fatal(err)
		}
		if err := sc.RegisterFunc("go_enter_gen", func(cur *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			_, err := cur.SetGCMode(moelua.GCGenerational)
			if err == nil {
				t.Error("SetGCMode returned nil error after coroutine self-close")
			}
			return nil, err
		}); err != nil {
			sc.Close()
			t.Fatal(err)
		}
		v, err = sc.DoString(`
			collectgarbage("stop")
			local finB, ran = false, false
			local co = coroutine.create(function()
				local a = setmetatable({}, {__gc = mark_a})
				local b = setmetatable({}, {__gc = function() finB = true; coroutine.close(coroutine.running()) end})
				a, b = nil, nil
				go_enter_gen()
				ran = true
				return 42
			end)
			local ok, r = coroutine.resume(co)
			return ok, r == nil, finB, ran, coroutine.status(co),
			       collectgarbage("incremental") == nil, collectgarbage("param", "pause")
		`)
		if err != nil || !v[0].IsTrue() || !v[1].IsTrue() || !v[2].IsTrue() || v[3].IsTrue() ||
			sc.FormatValue(v[4]) != "dead" || !v[5].IsTrue() || v[6].Int() != -1 || sawPendingA {
			sc.Close()
			t.Fatalf("self-close GCSTPGC/pending preservation = (%v, %v, sawPendingA=%v)", v, err, sawPendingA)
		}
		checkAllControls(sc, "post-self-close", moelua.ErrGCStopped)
		sc.Close()
		if !sawPendingA {
			t.Fatal("Close() did not drain pending finalizer A left after coroutine self-close")
		}
	})

	t.Run("MemoryCalibration", func(t *testing.T) {
		s := mustNewState(t, moelua.WithLibs(moelua.LibSafe), moelua.WithNoEnv(), moelua.WithMemoryLimit(1<<20))
		defer s.Close()
		if s.MemoryLimit() != 1<<20 {
			t.Fatalf("MemoryLimit() = %d, want %d", s.MemoryLimit(), 1<<20)
		}
		if err := s.CollectGarbage(); err != nil {
			t.Fatal(err)
		}
		// Exact calibration: collectgarbage("count") * 1024 == GCCount() == stats.LuaBytes() (Live + Temporary);
		// MemoryUsage() == stats.Used() == Live + Metadata + Temporary >= LuaBytes(); Budget() == Used() + Reserved.
		if err := s.RegisterFunc("check_count", func(cur *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			gotCount := args[0].Float()
			gb, err := cur.GCCount()
			if err != nil {
				return nil, err
			}
			curSt := cur.MemoryStats()
			if gotCount != float64(gb)/1024.0 || gb != curSt.LuaBytes() || curSt.LuaBytes() != curSt.Live+curSt.Temporary {
				return nil, fmt.Errorf("count mismatch: lua=%v go=%v stats=%+v", gotCount, float64(gb)/1024.0, curSt)
			}
			if cur.MemoryUsage() != curSt.Used() || cur.MemoryUsage() < gb || curSt.Metadata <= 0 || curSt.Reserved != 0 || curSt.Budget() != curSt.Used() {
				return nil, fmt.Errorf("usage=%d gccount=%d stats=%+v", cur.MemoryUsage(), gb, curSt)
			}
			return nil, nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DoString(`check_count(collectgarbage("count"))`); err != nil {
			t.Fatal(err)
		}
		// Verify Temporary buffers during streaming LoadReader appear in both GCCount/LuaBytes and MemoryUsage.
		var sawTemp bool
		rdr := observedReader{strings.NewReader("-- " + strings.Repeat("a", 8192) + "\nreturn 42\n"), func() {
			st := s.MemoryStats()
			if st.Temporary > 0 {
				sawTemp = true
				n, err := s.GCCount()
				if err != nil || n != st.Live+st.Temporary || n != st.LuaBytes() || s.MemoryUsage() != st.Used() {
					t.Fatalf("during read count=%d err=%v stats=%+v", n, err, st)
				}
			}
		}}
		fn, err := s.LoadReader("=stream", rdr)
		if err != nil {
			t.Fatalf("LoadReader: %v", err)
		}
		if !sawTemp || s.MemoryStats().Temporary != 0 {
			t.Fatalf("Temporary calibration failed: sawTemp=%v after=%+v", sawTemp, s.MemoryStats())
		}
		if rv, err := s.Call1(fn); err != nil || rv.Int() != 42 {
			t.Fatalf("Call1(loaded) = (%v, %v), want 42", rv, err)
		}
	})

	t.Run("EndToEndMemoryLifecycle", func(t *testing.T) {
		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			_, err := s.DoString(`seed = string.rep("s", 8192)`)
			return err
		}, moelua.WithLibs(moelua.LibSafe), moelua.WithNoEnv(), moelua.WithMemoryLimit(512<<10))
		if err != nil {
			t.Fatalf("NewTemplate: %v", err)
		}

		for _, ctor := range []struct {
			name string
			open func(limit int64) (*moelua.State, error)
		}{
			{"New", func(limit int64) (*moelua.State, error) {
				return moelua.New(moelua.WithLibs(moelua.LibSafe), moelua.WithNoEnv(), moelua.WithMemoryLimit(limit))
			}},
			{"TemplateNewState", func(limit int64) (*moelua.State, error) {
				return tmpl.NewState(moelua.WithMemoryLimit(limit))
			}},
		} {
			t.Run(ctor.name, func(t *testing.T) {
				const capBytes = int64(256 << 10)
				s, err := ctor.open(capBytes)
				if err != nil {
					t.Fatalf("construct under 256 KiB: %v", err)
				}
				defer s.Close()
				if err := s.CollectGarbage(); err != nil {
					t.Fatal(err)
				}
				baseUsage := s.MemoryUsage()

				// 1. Allocate pinned & global payloads up to limit, then trigger emergency GC while GC is stopped.
				if err := s.StopGC(); err != nil {
					t.Fatal(err)
				}
				pinnedStr, err := s.NewString(strings.Repeat("p", 96<<10))
				if err != nil {
					t.Fatalf("NewString(96K): %v", err)
				}
				pin, err := s.Pin(pinnedStr)
				if err != nil {
					t.Fatalf("Pin: %v", err)
				}
				// Create unreachable 80 KiB garbage; next 80 KiB alloc must trigger emergency GC even while stopped.
				if _, err := s.NewString(strings.Repeat("g", 80<<10)); err != nil {
					t.Fatalf("garbage alloc: %v", err)
				}
				live2, err := s.NewString(strings.Repeat("q", 80<<10))
				if err != nil {
					t.Fatalf("alloc after emergency GC under stopped GC failed: %v", err)
				}
				if running, err := s.GCIsRunning(); err != nil || running {
					t.Fatalf("emergency GC altered stopped state: (%v, %v)", running, err)
				}
				if err := s.SetGlobal("live2", live2); err != nil {
					t.Fatal(err)
				}
				// Now ~176 KiB live; allocating another 96 KiB must fail with ErrorMemory without corrupting live data.
				if _, err := s.NewString(strings.Repeat("z", 96<<10)); err == nil {
					t.Fatal("over-limit allocation unexpectedly succeeded")
				} else if kind, ok := moelua.ErrorKindOf(err); !ok || kind != moelua.ErrorMemory {
					t.Fatalf("over-limit err = %v, want ErrorMemory", err)
				}
				if s.MemoryUsage() > capBytes {
					t.Fatalf("MemoryUsage=%d exceeded cap=%d", s.MemoryUsage(), capBytes)
				}

				// 2. Lower limit below current MemoryUsage(): rejects new allocs, permits release + stepped/full GC, then retry succeeds.
				lowCap := baseUsage + 32<<10
				s.SetMemoryLimit(lowCap)
				if s.MemoryLimit() != lowCap || s.MemoryUsage() <= lowCap {
					t.Fatalf("expected usage(%d) > lowered limit(%d)", s.MemoryUsage(), lowCap)
				}
				if _, err := s.NewTable(64, 0); err == nil {
					t.Fatal("allocation above lowered limit unexpectedly succeeded")
				}
				pin.Release()
				if err := s.SetGlobal("live2", moelua.Nil()); err != nil {
					t.Fatal(err)
				}
				if _, err := s.StepGC(0); err != nil {
					t.Fatalf("StepGC(0) under lowered limit: %v", err)
				}
				if err := s.CollectGarbage(); err != nil {
					t.Fatalf("CollectGarbage under lowered limit: %v", err)
				}
				if s.MemoryUsage() > lowCap {
					t.Fatalf("after release + GC: usage=%d > lowCap=%d", s.MemoryUsage(), lowCap)
				}
				if err := s.RestartGC(); err != nil {
					t.Fatal(err)
				}
				if tbl, err := s.NewTable(32, 0); err != nil || tbl == nil {
					t.Fatalf("retry allocation after recovery failed: tbl=%v err=%v", tbl, err)
				}
				if s.MemoryUsage() > lowCap {
					t.Fatalf("recovered allocation exceeded lowCap: %d > %d", s.MemoryUsage(), lowCap)
				}
			})
		}

		// Finalizer deferral at hard memory limit (ldo.c:luaD_checkminstack): when frame growth
		// cannot fit under the active limit, tobefnz keeps the pending finalizer until headroom returns.
		sf := mustNewState(t, moelua.WithLibs(moelua.LibSafe), moelua.WithNoEnv())
		defer sf.Close()
		if err := sf.StopGC(); err != nil {
			t.Fatal(err)
		}
		if _, err := sf.SetGCParam(moelua.GCParamStepMul, 0); err != nil {
			t.Fatal(err)
		}
		if err := sf.CollectGarbage(); err != nil {
			t.Fatal(err)
		}
		if err := sf.RegisterFunc("cap_collect", func(cur *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			cur.SetMemoryLimit(cur.MemoryUsage())
			err := cur.CollectGarbage()
			cur.SetMemoryLimit(0)
			return nil, err
		}); err != nil {
			t.Fatal(err)
		}
		rv, err := sf.DoString(`
			local ran = 0
			local function f(i) if i > 0 then f(i - 1) else cap_collect() end end
			local x = setmetatable({}, {__gc = function() ran = ran + 1 end})
			x = nil
			f(29)
			local first = ran
			collectgarbage()
			return first, ran
		`)
		if err != nil || rv[0].Int() != 0 || rv[1].Int() != 1 {
			t.Fatalf("limit-deferred finalizer = (%v, %v), want (0, 1)", rv, err)
		}
	})
}
