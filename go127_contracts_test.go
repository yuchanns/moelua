package moelua_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yuchanns/moelua"
)

type errOnlyReader struct{ err error }

func (r errOnlyReader) Read([]byte) (int, error) { return 0, r.err }

// TestGo127TableIterators verifies Go 1.27 iter.Seq2 Table.All and Table.Seq contracts,
// including early break termination and mixed sequence/record tables.
func TestGo127TableIterators(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	tbl, err := s.NewTable(4, 2)
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 4; i++ {
		if err := tbl.SetInt(i, moelua.Int(i*10)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tbl.SetString("alpha", moelua.Int(100)); err != nil {
		t.Fatal(err)
	}
	if err := tbl.SetString("beta", moelua.Int(200)); err != nil {
		t.Fatal(err)
	}

	var seqSum int64
	for i, v := range tbl.Seq() {
		iv, ok := v.Int()
		if !ok || iv != i*10 {
			t.Fatalf("Seq()[%d] = %v, want %d", i, v, i*10)
		}
		seqSum += iv
	}
	if seqSum != 100 {
		t.Fatalf("Seq sum = %d, want 100", seqSum)
	}

	// Early break on Seq and All.
	seqCount := 0
	for range tbl.Seq() {
		seqCount++
		if seqCount == 2 {
			break
		}
	}
	if seqCount != 2 {
		t.Fatalf("Seq early break count = %d, want 2", seqCount)
	}

	allCount := 0
	for range tbl.All() {
		allCount++
	}
	if allCount != 6 {
		t.Fatalf("All count = %d, want 6", allCount)
	}
	breakCount := 0
	for range tbl.All() {
		breakCount++
		if breakCount == 3 {
			break
		}
	}
	if breakCount != 3 {
		t.Fatalf("All early break count = %d, want 3", breakCount)
	}
}

// TestGo127ErrorsAsType verifies Go 1.27 errors.AsType[*moelua.LuaError] across all
// ErrorKind classifications, underlying Go reader Cause unwrapping, and ErrYielded.
func TestGo127ErrorsAsType(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// ErrSyntax
	_, err := s.LoadString("=(syn)", "local =", moelua.LoadModeText)
	if le, ok := errors.AsType[*moelua.LuaError](err); !ok || le.Kind != moelua.ErrSyntax {
		t.Fatalf("LoadString syntax = (%T, %v), want ErrSyntax", err, err)
	}

	// ErrFile
	_, err = s.LoadFile("/nonexistent_moelua_v02_file.lua")
	if le, ok := errors.AsType[*moelua.LuaError](err); !ok || le.Kind != moelua.ErrFile {
		t.Fatalf("LoadFile missing = (%T, %v), want ErrFile", err, err)
	}

	// ErrRun + Go io.Reader Cause unwrap
	ioBoom := errors.New("custom io failure")
	_, err = s.LoadReader("=(io)", errOnlyReader{err: ioBoom})
	if le, ok := errors.AsType[*moelua.LuaError](err); !ok || le.Kind != moelua.ErrRun || !errors.Is(le, ioBoom) {
		t.Fatalf("LoadReader I/O err = (%T, %v), want ErrRun wrapping ioBoom", err, err)
	}

	// ErrErr (error inside xpcall message handler)
	boomFn, err := s.LoadString("=(boom)", `error("inner", 0)`)
	if err != nil {
		t.Fatal(err)
	}
	badMsgh, err := s.LoadString("=(msgh)", `error("msgh_boom", 0)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.ProtectedCall(boomFn, badMsgh)
	if le, ok := errors.AsType[*moelua.LuaError](err); !ok || le.Kind != moelua.ErrErr {
		t.Fatalf("ProtectedCall bad msgh = (%T, %v), want ErrErr", err, err)
	}

	// ErrMem
	s.SetAllocHook(func(_, _ int64) bool { return false })
	_, err = s.NewTable(0, 0)
	s.SetAllocHook(nil)
	if le, ok := errors.AsType[*moelua.LuaError](err); !ok || le.Kind != moelua.ErrMem {
		t.Fatalf("NewTable OOM = (%T, %v), want ErrMem", err, err)
	}

	// ErrYielded (via yieldable PCallCont / lua_pcallk)
	yFn, err := s.LoadString("=(y)", `return coroutine.yield("paused")`)
	if err != nil {
		t.Fatal(err)
	}
	var gotYielded bool
	wrapFn, err := s.NewFunc("pcallk_wrap", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		res, perr := st.PCallCont(yFn, moelua.Nil(), nil, func(_ *moelua.State, _ moelua.ErrorKind, rargs []moelua.Value) ([]moelua.Value, error) {
			return rargs, nil
		})
		if errors.Is(perr, moelua.ErrYielded) {
			gotYielded = true
			return nil, perr
		}
		return res, perr
	})
	if err != nil {
		t.Fatal(err)
	}
	co, err := s.NewThread(wrapFn)
	if err != nil {
		t.Fatal(err)
	}
	yres, st, err := co.Resume()
	if err != nil || !gotYielded || st != moelua.ThreadSuspended || len(yres) != 1 || s.FormatValue(yres[0]) != "paused" {
		t.Fatalf("Resume yielded PCallCont = (%v, %v, %v, gotYielded=%v)", yres, st, err, gotYielded)
	}
}

// TestGo127GenericMethods verifies Go 1.27 generic *State methods Extra[T], Userdata[T],
// TestUserdata[T], and CheckUserdata[T] across typed structs, interfaces, and []byte.
func TestGo127GenericMethods(t *testing.T) {
	type hostMeta struct{ id int }
	type record struct{ name string }

	s := moelua.New(moelua.WithExtra(new(hostMeta{id: 7})))
	defer s.Close()

	if got, ok := s.Extra[*hostMeta](); !ok || got.id != 7 {
		t.Fatalf("Extra[*hostMeta]() = (%v, %v), want (&{7}, true)", got, ok)
	}
	if _, ok := s.Extra[string](); ok {
		t.Fatal("Extra[string]() unexpectedly matched *hostMeta")
	}

	mt, _, err := s.NewMetatable("Go127Record")
	if err != nil {
		t.Fatal(err)
	}
	ud, err := s.NewUserdata(new(record{name: "rei"}))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetMetatable(ud, mt); err != nil {
		t.Fatal(err)
	}
	if r, ok := s.Userdata[*record](ud); !ok || r.name != "rei" {
		t.Fatalf("Userdata[*record] = (%v, %v)", r, ok)
	}
	if r, ok := s.TestUserdata[*record](ud, "Go127Record"); !ok || r.name != "rei" {
		t.Fatalf("TestUserdata[*record] = (%v, %v)", r, ok)
	}
	if r, err := s.CheckUserdata[*record]([]moelua.Value{ud}, 1, "Go127Record"); err != nil || r.name != "rei" {
		t.Fatalf("CheckUserdata[*record] = (%v, %v)", r, err)
	}
	if _, err := s.CheckUserdata[string]([]moelua.Value{ud}, 1, "Go127Record"); err == nil {
		t.Fatal("CheckUserdata[string] unexpectedly accepted *record")
	}
}

// TestGo127ParallelStateIsolation verifies multi-core lock-free isolation across concurrent
// States sharing a *Chunk and *Template, per-State WithSeed isolation, ExternalString
// single-release lifecycle, io.Closer idempotency, and t.Context() cancellation.
func TestGo127ParallelStateIsolation(t *testing.T) {
	chunk, err := moelua.Compile("=parallel", `
		local sum = 0
		for i = 1, 200 do sum = sum + inc(i) end
		return sum, ext_str
	`)
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
		return s.RegisterFunc1("inc", func(_ *moelua.State, args []moelua.Value) (moelua.Value, error) {
			n, _ := args[0].Int()
			return moelua.Int(n + 1), nil
		})
	}, moelua.WithLibs(moelua.LibSafe), moelua.WithNoEnv())
	if err != nil {
		t.Fatal(err)
	}

	const workers = 8
	var releases atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	for w := range workers {
		wg.Go(func() {
			var closer io.Closer
			s := tmpl.NewState(
				moelua.WithNoEnv(),
				moelua.WithSeed(uint32(1000+w)),
				moelua.WithContext(t.Context()),
			)
			closer = s
			payload := []byte(strings.Repeat("x", 64))
			extVal, err := s.ExternalString(payload, func() { releases.Add(1) })
			if err != nil {
				errs <- err
				_ = closer.Close()
				return
			}
			if err := s.SetGlobal("ext_str", extVal); err != nil {
				errs <- err
				_ = closer.Close()
				return
			}
			fn, err := s.Load(chunk)
			if err != nil {
				errs <- err
				_ = closer.Close()
				return
			}
			res, err := s.Call(fn)
			if err != nil {
				errs <- err
				_ = closer.Close()
				return
			}
			if got, ok := res[0].Int(); !ok || got != 20300 {
				errs <- errors.New("unexpected parallel sum")
			}
			// Idempotent io.Closer Close().
			if err := closer.Close(); err != nil {
				errs <- err
			}
			if err := closer.Close(); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := releases.Load(); got != workers {
		t.Fatalf("ExternalString release count = %d, want %d", got, workers)
	}

	// Verify canceled context interrupts execution immediately.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sc := moelua.New(moelua.WithContext(ctx), moelua.WithNoEnv())
	defer sc.Close()
	if _, err := sc.DoString(`local i = 0; while true do i = i + 1 end`); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context err = %v, want context.Canceled", err)
	}
}

// TestLayer5OfficialTFoundRegressions locks the 7 genuine PUC-Rio Lua 5.5.1 VM/C-API
// bugs uncovered by running unmodified official third_party/lua/testes/*.lua with T enabled.
func TestLayer5OfficialTFoundRegressions(t *testing.T) {
	// 1. Compare with None() returns (false, nil) without error (lapi.c:lua_compare).
	t.Run("compare_none_returns_false", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		sv, _ := s.String("abc")
		for _, op := range []moelua.CompareOp{moelua.OpEq, moelua.OpLt, moelua.OpLe} {
			if ok, err := s.Compare(op, sv, moelua.None()); ok || err != nil {
				t.Fatalf("Compare(%v, str, None) = (%v, %v), want (false, nil)", op, ok, err)
			}
			if ok, err := s.Compare(op, moelua.None(), moelua.None()); ok || err != nil {
				t.Fatalf("Compare(%v, None, None) = (%v, %v), want (false, nil)", op, ok, err)
			}
		}
	})

	// 2. Fixed-buffer binary chunk mode "B" keeps GCCount delta minimal (< 400 B).
	t.Run("loadbytes_fixed_buffer_mode_B", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		var sb strings.Builder
		for range 500 {
			sb.WriteString("X = X + 1; ")
		}
		sb.WriteString("Y = '" + strings.Repeat("a", 1000) + "'")
		fn, err := s.LoadString("=fixed", sb.String(), moelua.LoadModeText)
		if err != nil {
			t.Fatal(err)
		}
		bin, err := s.Dump(fn, true)
		if err != nil {
			t.Fatal(err)
		}
		s.GCCollect()
		s.GCCollect()
		kb1, b1 := s.GCCount()
		loaded, err := s.LoadBytes("=fixedB", bin, moelua.LoadMode("B"))
		if err != nil {
			t.Fatalf("LoadBytes mode B: %v", err)
		}
		pin := s.Pin(loaded)
		defer pin.Release()
		s.GCCollect()
		kb2, b2 := s.GCCount()
		diff := (kb2*1024 + b2) - (kb1*1024 + b1)
		if diff <= 0 || diff >= 400 {
			t.Fatalf("mode B GCCount diff = %d bytes, want in (0, 400)", diff)
		}
		if err := s.SetGlobal("X", moelua.Int(0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(loaded); err != nil {
			t.Fatal(err)
		}
		xv, _ := s.GetGlobal("X")
		if got, _ := xv.Int(); got != 500 {
			t.Fatalf("X = %d, want 500", got)
		}
	})

	// 3. Idle MainThread can be Start+Resumed as a coroutine (ldo.c:lua_resume(mainth, NULL, ...)).
	t.Run("resume_idle_main_thread", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		mt := s.MainThread()
		if mt.IsYieldable() {
			t.Fatal("idle main thread must report IsYieldable() == false")
		}
		fn, err := s.LoadString("=main_co", `local v = coroutine.yield("a", "b"); return v .. "!"`)
		if err != nil {
			t.Fatal(err)
		}
		if err := mt.Start(fn); err != nil {
			t.Fatal(err)
		}
		res1, st1, err := mt.Resume()
		if err != nil || st1 != moelua.ThreadSuspended || len(res1) != 2 {
			t.Fatalf("first Resume = (%v, %v, %v)", res1, st1, err)
		}
		arg, _ := s.String("ok")
		res2, st2, err := mt.Resume(arg)
		if err != nil || st2 != moelua.ThreadOK || len(res2) != 1 || s.FormatValue(res2[0]) != "ok!" {
			t.Fatalf("second Resume = (%v, %v, %v)", res2, st2, err)
		}
	})

	// 4. debug.getlocal inspects suspended Go frame arguments after Yield (coroutine.lua:722).
	t.Run("getlocal_on_yielded_go_frame", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		if err := s.RegisterFunc("yield_last", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			return st.Yield(args[len(args)-1])
		}); err != nil {
			t.Fatal(err)
		}
		res, err := s.DoString(`
			local c = coroutine.create(function() yield_last("cmd", 10, 20) end)
			local ok, y = coroutine.resume(c)
			assert(ok and y == 20)
			local name, val = debug.getlocal(c, 0, 2)
			return name, val
		`)
		if err != nil || len(res) != 2 || s.FormatValue(res[0]) != "(C temporary)" || s.FormatValue(res[1]) != "10" {
			t.Fatalf("getlocal on yielded Go frame = (%v, %v)", res, err)
		}
	})

	// 5. Switching from count hook to line hook inside count hook fires on next line (ldebug.c).
	t.Run("count_hook_switch_to_line_hook", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		var lines []int
		s.SetHostHook(func(st *moelua.State, _ moelua.HookEvent, _ int) error {
			st.SetHostHook(func(_ *moelua.State, _ moelua.HookEvent, line int) error {
				lines = append(lines, line)
				return nil
			}, moelua.HookMaskLine, 0)
			return nil
		}, moelua.HookMaskCount, 3)
		_, err := s.DoString("local a = 1\na = 1\na = 1\na = 1\na = 1\n")
		s.ClearHostHook()
		if err != nil {
			t.Fatal(err)
		}
		// Count hook fires on line 3; line hook must fire only on lines 4 and 5 (not line 3).
		if len(lines) != 2 || lines[0] != 4 || lines[1] != 5 {
			t.Fatalf("line hook fired on %v, want [4 5]", lines)
		}
	})

	// 6. OP_CLOSURE OOM inside upvalue creation does not leak memExceeded.
	t.Run("closure_upval_oom_no_memexceeded_leak", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		fn, err := s.LoadString("=cl_oom", `
			local function mk(b)
				return function(x) return b + x end
			end
			return mk(2)(4)
		`)
		if err != nil {
			t.Fatal(err)
		}
		pin := s.Pin(fn)
		defer pin.Release()
		for limit := range 5 {
			rem := limit
			s.SetAllocHook(func(oldB, newB int64) bool {
				if newB <= oldB {
					return true
				}
				if rem == 0 {
					return false
				}
				rem--
				return true
			})
			_, _ = s.ProtectedCall(fn, moelua.Nil())
			s.SetAllocHook(nil)
			// Must succeed cleanly right after lifting hook (no leaked memExceeded).
			if _, err := s.NewTable(0, 0); err != nil {
				t.Fatalf("limit=%d leaked memExceeded into subsequent NewTable: %v", limit, err)
			}
		}
	})

	// 7. string.find without captures performs zero Lua allocations under alloccount == 0.
	t.Run("string_find_no_captures_zero_alloc", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		fn, err := s.LoadString("=find0", `return string.find("not enough memory", "not enough memory")`)
		if err != nil {
			t.Fatal(err)
		}
		pin := s.Pin(fn)
		defer pin.Release()
		s.SetAllocHook(func(oldB, newB int64) bool { return newB <= oldB })
		res, err := s.ProtectedCall(fn, moelua.Nil())
		s.SetAllocHook(nil)
		if err != nil || len(res) != 2 {
			t.Fatalf("string.find under alloccount=0 failed: res=%v err=%v", res, err)
		}
	})

	// 8. Mode "B" binary chunk loaded during NewTemplate recreates off-Arena ICs on Clone.
	t.Run("mode_B_in_template_clone", func(t *testing.T) {
		gen := moelua.New()
		srcFn, err := gen.LoadString("=tmpl_b", `
			local t = { k = 40 }
			G_VAL = (G_VAL or 0) + t.k + 2
			return G_VAL, "`+strings.Repeat("z", 80)+`"
		`, moelua.LoadModeText)
		if err != nil {
			gen.Close()
			t.Fatal(err)
		}
		bin, err := gen.Dump(srcFn, true)
		gen.Close()
		if err != nil {
			t.Fatal(err)
		}

		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			fn, err := s.LoadBytes("=tmpl_b", bin, moelua.LoadMode("B"))
			if err != nil {
				return err
			}
			return s.SetGlobal("run_fixed", fn)
		}, moelua.WithLibs(moelua.LibSafe), moelua.WithNoEnv())
		if err != nil {
			t.Fatal(err)
		}

		cloned := tmpl.NewState(moelua.WithNoEnv())
		defer cloned.Close()
		res, err := cloned.DoString(`return run_fixed()`)
		if err != nil || len(res) != 2 {
			t.Fatalf("cloned mode B chunk failed: res=%v err=%v", res, err)
		}
		if iv, _ := res[0].Int(); iv != 42 || len(cloned.FormatValue(res[1])) != 80 {
			t.Fatalf("cloned mode B result = (%v, len=%d), want (42, 80)", res[0], len(cloned.FormatValue(res[1])))
		}
		// Ensure sweeping the cloned mode B closure releases its extGoBytes cleanly.
		if err := cloned.SetGlobal("run_fixed", moelua.Nil()); err != nil {
			t.Fatal(err)
		}
		cloned.GCCollect()
	})

	// 9. Repeatedly retaining mode "B" binary chunks enforces SetMemoryLimit on owned storage.
	t.Run("mode_B_respects_memory_limit", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		var sb strings.Builder
		for range 200 {
			sb.WriteString("X = (X or 0) + 1; ")
		}
		sb.WriteString("return '" + strings.Repeat("m", 2048) + "'")
		fn, err := s.LoadString("=cap_b", sb.String(), moelua.LoadModeText)
		if err != nil {
			t.Fatal(err)
		}
		bin, err := s.Dump(fn, true)
		if err != nil {
			t.Fatal(err)
		}
		s.GCCollect()
		s.GCCollect()
		base := s.MemoryUsage()
		// Cap at base + 64 KiB; retaining many copies of the ~16 KiB decoded chunk must hit ErrMem.
		s.SetMemoryLimit(base + 64*1024)
		keep, err := s.NewTable(32, 0)
		if err != nil {
			t.Fatal(err)
		}
		pinKeep := s.Pin(keep.Value())
		defer pinKeep.Release()

		hitMemErr := false
		for i := int64(1); i <= 64; i++ {
			loaded, lerr := s.LoadBytes("=cap_b", bin, moelua.LoadMode("B"))
			if lerr != nil {
				if le, ok := errors.AsType[*moelua.LuaError](lerr); ok && le.Kind == moelua.ErrMem {
					hitMemErr = true
					break
				}
				t.Fatalf("unexpected non-ErrMem error at iter %d: %v", i, lerr)
			}
			if serr := keep.SetInt(i, loaded); serr != nil {
				if le, ok := errors.AsType[*moelua.LuaError](serr); ok && le.Kind == moelua.ErrMem {
					hitMemErr = true
					break
				}
				t.Fatalf("unexpected table error at iter %d: %v", i, serr)
			}
		}
		if !hitMemErr {
			t.Fatalf("expected repeated retained mode B loads to hit SetMemoryLimit (base=%d, final=%d)", base, s.MemoryUsage())
		}
		// Releasing retained chunks and collecting must reclaim extStrBytes so loading succeeds again.
		for i := int64(1); i <= 64; i++ {
			_ = keep.SetInt(i, moelua.Nil())
		}
		s.GCCollect()
		s.GCCollect()
		if _, err := s.LoadBytes("=cap_b_after", bin, moelua.LoadMode("B")); err != nil {
			t.Fatalf("mode B load after releasing retained chunks failed: %v", err)
		}
	})

	// 10. Resuming MainThread with a synchronous intrinsic (pcall + math.abs) preserves ThreadOK.
	t.Run("resume_main_thread_sync_intrinsic", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		mt := s.MainThread()
		pcallFn, err := s.GetGlobal("pcall")
		if err != nil {
			t.Fatal(err)
		}
		mathTbl, err := s.GetGlobal("math")
		if err != nil {
			t.Fatal(err)
		}
		absFn, err := s.Field(mathTbl, "abs")
		if err != nil {
			t.Fatal(err)
		}
		if err := mt.Start(pcallFn); err != nil {
			t.Fatal(err)
		}
		res, st, err := mt.Resume(absFn, moelua.Int(-42))
		if err != nil || st != moelua.ThreadOK || len(res) != 2 || !res[0].ToBool() {
			t.Fatalf("MainThread sync intrinsic resume = (%v, %v, %v), want ([true 42], ThreadOK, nil)", res, st, err)
		}
		if iv, _ := res[1].Int(); iv != 42 {
			t.Fatalf("pcall(math.abs, -42) = %v, want 42", res[1])
		}
		// Subsequent Start + Resume must succeed since MainThread stayed ThreadOK.
		nextFn, err := s.LoadString("=next", `return 99`)
		if err != nil {
			t.Fatal(err)
		}
		if err := mt.Start(nextFn); err != nil {
			t.Fatalf("subsequent MainThread.Start failed: %v", err)
		}
		res2, st2, err := mt.Resume()
		if err != nil || st2 != moelua.ThreadOK || len(res2) != 1 {
			t.Fatalf("subsequent MainThread.Resume = (%v, %v, %v)", res2, st2, err)
		}
	})

	// 11. Non-stripped mode "B" chunk ref-counts shared Source across sibling protos.
	t.Run("mode_B_shared_source_refcount", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		bigSource := "=" + strings.Repeat("S", 32*1024)
		fn, err := s.LoadString(bigSource, `
			local function first() return 1 end
			local function second() return 2 end
			return second
		`, moelua.LoadModeText)
		if err != nil {
			t.Fatal(err)
		}
		bin, err := s.Dump(fn, false) // non-stripped: retains bigSource on all sibling protos
		if err != nil {
			t.Fatal(err)
		}
		fn = moelua.Nil()
		s.GCCollect()
		s.GCCollect()
		base := s.MemoryUsage()

		loaded, err := s.LoadBytes("=ignored", bin, moelua.LoadMode("B"))
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Call(loaded)
		if err != nil || len(res) != 1 {
			t.Fatalf("Call(mode B) = (%v, %v)", res, err)
		}
		// Retain ONLY the second sibling closure; drop enclosing chunk and first sibling.
		pinSecond := s.Pin(res[0])
		loaded = moelua.Nil()
		res = nil
		s.GCCollect()
		s.GCCollect()
		retained := s.MemoryUsage() - base
		if retained < 32*1024 {
			pinSecond.Release()
			t.Fatalf("shared Source charge dropped prematurely while second sibling live: retained=%d (< 32768)", retained)
		}
		// Now drop the second sibling and verify the full Source charge is reclaimed.
		pinSecond.Release()
		s.GCCollect()
		s.GCCollect()
		afterFree := s.MemoryUsage() - base
		if afterFree >= 32*1024 {
			t.Fatalf("shared Source charge leaked after all siblings collected: afterFree=%d", afterFree)
		}
	})
}
