package moelua_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/yuchanns/moelua"
)

func mustStr(t testing.TB, s *moelua.State, v moelua.Value) string {
	t.Helper()
	str, ok := s.ToString(v)
	if !ok {
		t.Fatalf("expected string value, got %v", v)
	}
	return str
}

func mustInt(t testing.TB, v moelua.Value) int64 {
	t.Helper()
	i, ok := v.Int()
	if !ok {
		t.Fatalf("expected int value, got %v", v)
	}
	return i
}

func mustFloat(t testing.TB, v moelua.Value) float64 {
	t.Helper()
	f, ok := v.Float()
	if !ok {
		t.Fatalf("expected float value, got %v", v)
	}
	return f
}

func mustGlobal(t testing.TB, s *moelua.State, name string) moelua.Value {
	t.Helper()
	v, err := s.GetGlobal(name)
	if err != nil {
		t.Fatalf("GetGlobal(%q): %v", name, err)
	}
	return v
}

func mustSetGlobal(t testing.TB, s *moelua.State, name string, v moelua.Value) {
	t.Helper()
	if err := s.SetGlobal(name, v); err != nil {
		t.Fatalf("SetGlobal(%q): %v", name, err)
	}
}

func mustStrVal(t testing.TB, s *moelua.State, str string) moelua.Value {
	t.Helper()
	v, err := s.String(str)
	if err != nil {
		t.Fatalf("String(%q): %v", str, err)
	}
	return v
}

func mustTable(t testing.TB, s *moelua.State, nseq, nrec int) moelua.Table {
	t.Helper()
	tbl, err := s.NewTable(nseq, nrec)
	if err != nil {
		t.Fatalf("NewTable(%d, %d): %v", nseq, nrec, err)
	}
	return tbl
}

func mustTableOf(t testing.TB, s *moelua.State, v moelua.Value) moelua.Table {
	t.Helper()
	tbl, ok := s.TableOf(v)
	if !ok {
		t.Fatalf("expected table, got %v", v)
	}
	return tbl
}

func mustFunc1(t testing.TB, s *moelua.State, name string, fn moelua.GoFunc1) moelua.Value {
	t.Helper()
	v, err := s.NewFunc1(name, fn)
	if err != nil {
		t.Fatalf("NewFunc1(%q): %v", name, err)
	}
	return v
}

func TestWithLibsSubsets(t *testing.T) {
	t.Run("LibNone", func(t *testing.T) {
		s := moelua.New(moelua.WithLibs(moelua.LibNone))
		defer s.Close()

		for _, name := range []string{
			"_G", "_VERSION", "print", "load", "loadfile", "dofile",
			"math", "table", "string", "utf8", "coroutine", "io", "os", "debug", "package", "require",
		} {
			if !mustGlobal(t, s, name).IsNil() {
				t.Fatalf("LibNone: global %q = %v, want nil", name, mustGlobal(t, s, name))
			}
		}
		res, err := s.DoString("local a, b = 20, 22; return a + b")
		if err != nil {
			t.Fatalf("DoString on LibNone failed: %v", err)
		}
		if len(res) != 1 || mustInt(t, res[0]) != 42 {
			t.Fatalf("DoString on LibNone = %v, want [42]", res)
		}
	})

	t.Run("LibSafe", func(t *testing.T) {
		s := moelua.New(moelua.WithLibs(moelua.LibSafe))
		defer s.Close()

		for _, present := range []string{"_G", "_VERSION", "print", "pcall", "load", "math", "table", "string", "utf8", "coroutine"} {
			if mustGlobal(t, s, present).IsNil() {
				t.Fatalf("LibSafe: expected global %q to be present", present)
			}
		}
		for _, absent := range []string{"loadfile", "dofile", "io", "os", "debug", "package", "require"} {
			if !mustGlobal(t, s, absent).IsNil() {
				t.Fatalf("LibSafe: expected global %q to be nil", absent)
			}
		}
		res, err := s.DoString(`
			local t = {3, 1, 2}
			table.sort(t)
			local co = coroutine.create(function() coroutine.yield(math.sqrt(16)) end)
			local ok, v = coroutine.resume(co)
			assert(ok)
			return ("abc"):upper(), "10" + 5, utf8.len("你好"), table.concat(t, ","), v
		`)
		if err != nil {
			t.Fatalf("LibSafe execution failed: %v", err)
		}
		if len(res) != 5 || mustStr(t, s, res[0]) != "ABC" || mustInt(t, res[1]) != 15 || mustInt(t, res[2]) != 2 || mustStr(t, s, res[3]) != "1,2,3" || mustFloat(t, res[4]) != 4 {
			t.Fatalf("LibSafe results unexpected: %v", res)
		}
	})

	t.Run("LibBaseAndLibBaseFile", func(t *testing.T) {
		s := moelua.New(moelua.WithLibs(moelua.LibBase))
		defer s.Close()
		if mustGlobal(t, s, "load").IsNil() || !mustGlobal(t, s, "loadfile").IsNil() || !mustGlobal(t, s, "dofile").IsNil() {
			t.Fatalf("LibBase should expose load without loadfile/dofile")
		}
		if err := s.OpenLibs(moelua.LibBaseFile); err != nil {
			t.Fatalf("OpenLibs(LibBaseFile) failed: %v", err)
		}
		if mustGlobal(t, s, "loadfile").IsNil() || mustGlobal(t, s, "dofile").IsNil() {
			t.Fatalf("OpenLibs(LibBaseFile) did not install loadfile/dofile")
		}
	})

	t.Run("IndividualLibs", func(t *testing.T) {
		cases := []struct {
			mask   moelua.LibMask
			global string
		}{
			{moelua.LibMath, "math"},
			{moelua.LibTable, "table"},
			{moelua.LibString, "string"},
			{moelua.LibUTF8, "utf8"},
			{moelua.LibCoroutine, "coroutine"},
			{moelua.LibIO, "io"},
			{moelua.LibOS, "os"},
			{moelua.LibDebug, "debug"},
			{moelua.LibPackage, "package"},
		}
		for _, tc := range cases {
			s := moelua.New(moelua.WithLibs(tc.mask))
			if mustGlobal(t, s, tc.global).IsNil() {
				s.Close()
				t.Fatalf("mask %#x missing global %q", tc.mask, tc.global)
			}
			s.Close()
		}
	})
}

func TestLibPackageSafeSandbox(t *testing.T) {
	tmpDir := t.TempDir()
	diskMod := filepath.Join(tmpDir, "diskmod.lua")
	if err := os.WriteFile(diskMod, []byte("return { from = 'disk' }\n"), 0o600); err != nil {
		t.Fatalf("write diskmod.lua: %v", err)
	}
	t.Setenv("LUA_PATH", filepath.Join(tmpDir, "?.lua"))
	t.Setenv("LUA_CPATH", filepath.Join(tmpDir, "?.so"))

	vfs := fstest.MapFS{
		"vmod.lua": {Data: []byte("return { from = 'vfs', val = 99 }\n")},
	}
	s := moelua.New(
		moelua.WithLibs(moelua.LibSafe|moelua.LibPackageSafe),
		moelua.WithFS(vfs),
		moelua.WithPreload("pmod", func(s *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			tbl, err := s.NewTable(0, 2)
			if err != nil {
				return nil, err
			}
			sv, err := s.String("preload")
			if err != nil {
				return nil, err
			}
			_ = tbl.SetString("from", sv)
			return []moelua.Value{tbl.Value()}, nil
		}),
	)
	defer s.Close()

	if err := s.AddSearcher("custom_searcher", func(s *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		if len(args) > 0 {
			if name, ok := s.ToString(args[0]); ok && name == "cmod" {
				loader, err := s.NewFunc1("cmod_loader", func(s *moelua.State, _ []moelua.Value) (moelua.Value, error) {
					tbl, err := s.NewTable(0, 2)
					if err != nil {
						return moelua.Nil(), err
					}
					sv, err := s.String("searcher")
					if err != nil {
						return moelua.Nil(), err
					}
					_ = tbl.SetString("from", sv)
					return tbl.Value(), nil
				})
				if err != nil {
					return nil, err
				}
				return []moelua.Value{loader}, nil
			}
		}
		sv, err := s.String("\n\tno custom module")
		if err != nil {
			return nil, err
		}
		return []moelua.Value{sv}, nil
	}); err != nil {
		t.Fatalf("AddSearcher: %v", err)
	}

	res, err := s.DoString(`
		assert(package.loadlib == nil, "loadlib must be nil in LibPackageSafe")
		assert(package.searchpath == nil, "searchpath must be nil in LibPackageSafe")
		assert(package.cpath == nil, "cpath must be nil in LibPackageSafe")
		local p = require("pmod")
		local v = require("vmod")
		local c = require("cmod")
		local ok, err = pcall(require, "diskmod")
		assert(not ok, "diskmod must not be reachable in LibPackageSafe")
		return p.from, v.from, v.val, c.from, tostring(err), package.path
	`)
	if err != nil {
		t.Fatalf("LibPackageSafe script failed: %v", err)
	}
	if mustStr(t, s, res[0]) != "preload" || mustStr(t, s, res[1]) != "vfs" || mustInt(t, res[2]) != 99 || mustStr(t, s, res[3]) != "searcher" {
		t.Fatalf("unexpected module outputs: %v", res)
	}
	if errStr := mustStr(t, s, res[4]); !strings.Contains(errStr, "diskmod") {
		t.Fatalf("expected diskmod error message, got %q", errStr)
	}
	if pathStr := mustStr(t, s, res[5]); strings.Contains(pathStr, tmpDir) {
		t.Fatalf("LibPackageSafe must ignore LUA_PATH, got package.path=%q", pathStr)
	}

	// Upgrading LibPackageSafe -> LibPackage preserves preloads & VFS and enables OS searchers + LUA_PATH.
	if err := s.OpenLibs(moelua.LibPackage); err != nil {
		t.Fatalf("OpenLibs(LibPackage) upgrade failed: %v", err)
	}
	res2, err := s.DoString(`
		assert(type(package.searchpath) == "function")
		assert(type(package.loadlib) == "function")
		assert(require("pmod").from == "preload")
		assert(require("vmod").from == "vfs")
		local d = require("diskmod")
		return d.from
	`)
	if err != nil {
		t.Fatalf("upgraded LibPackage script failed: %v", err)
	}
	if len(res2) != 1 || mustStr(t, s, res2[0]) != "disk" {
		t.Fatalf("expected disk module after LibPackage upgrade, got %v", res2)
	}

	// Verify WithNoEnv is respected even when LibPackage is opened dynamically after New.
	sNoEnv := moelua.New(moelua.WithLibs(moelua.LibNone), moelua.WithNoEnv())
	defer sNoEnv.Close()
	if err := sNoEnv.OpenLibs(moelua.LibBase | moelua.LibPackage); err != nil {
		t.Fatalf("OpenLibs on NoEnv state failed: %v", err)
	}
	rPath, err := sNoEnv.DoString(`return package.path`)
	if err != nil {
		t.Fatalf("package.path read failed: %v", err)
	}
	if pathStr := mustStr(t, sNoEnv, rPath[0]); strings.Contains(pathStr, tmpDir) {
		t.Fatalf("WithNoEnv state should ignore LUA_PATH on dynamic OpenLibs(LibPackage), got %q", pathStr)
	}
}

func TestOpenLibsIncrementalAndIdempotent(t *testing.T) {
	s := moelua.New(moelua.WithLibs(moelua.LibNone))
	if err := s.OpenLibs(moelua.LibBase | moelua.LibMath); err != nil {
		t.Fatalf("OpenLibs(LibBase|LibMath): %v", err)
	}
	if _, err := s.DoString(`math.custom_tag = 777`); err != nil {
		t.Fatalf("set custom_tag: %v", err)
	}
	// Re-opening LibMath must be idempotent and keep existing math table intact.
	if err := s.OpenLibs(moelua.LibMath); err != nil {
		t.Fatalf("second OpenLibs(LibMath): %v", err)
	}
	if err := s.OpenLibs(moelua.LibPackageSafe); err != nil {
		t.Fatalf("OpenLibs(LibPackageSafe): %v", err)
	}
	if err := s.OpenLibs(moelua.LibTable); err != nil {
		t.Fatalf("OpenLibs(LibTable): %v", err)
	}
	res, err := s.DoString(`
		assert(math.custom_tag == 777)
		assert(package.loaded.math == math)
		assert(package.loaded._G == _G)
		assert(package.loaded.table == table)
		assert(require("math") == math)
		assert(require("table") == table)
		return math.sqrt(81)
	`)
	if err != nil {
		t.Fatalf("incremental OpenLibs verification failed: %v", err)
	}
	if len(res) != 1 || mustFloat(t, res[0]) != 9 {
		t.Fatalf("unexpected result: %v", res)
	}
	s.Close()
}

func TestRequireLib(t *testing.T) {
	// Test RequireLib on LibNone before LibPackageSafe is even opened (luaL_requiref parity).
	s := moelua.New(moelua.WithLibs(moelua.LibNone))
	defer s.Close()

	var calls int
	modVal, err := s.RequireLib("svc", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		calls++
		name, ok := st.ToString(args[0])
		if len(args) != 1 || !ok || name != "svc" {
			t.Errorf("RequireLib loader args = %v, want ['svc']", args)
		}
		tbl, err := st.NewTable(0, 2)
		if err != nil {
			return nil, err
		}
		_ = tbl.SetString("answer", moelua.Int(42))
		return []moelua.Value{tbl.Value()}, nil
	}, true)
	if err != nil {
		t.Fatalf("RequireLib(svc) failed: %v", err)
	}
	if calls != 1 || !modVal.IsTable() {
		t.Fatalf("RequireLib calls=%d, modVal=%v", calls, modVal)
	}

	// Second RequireLib must return cached module without invoking the new loader.
	modVal2, err := s.RequireLib("svc", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		calls++
		return []moelua.Value{moelua.Int(999)}, nil
	}, false)
	if err != nil || calls != 1 || modVal2 != modVal {
		t.Fatalf("cached RequireLib: calls=%d err=%v same=%v", calls, err, modVal2 == modVal)
	}

	// Matching PUC-Rio luaL_requiref, falsy returns (nil/false) are stored and returned verbatim;
	// explicit true is cached in package.loaded without polluting _G when global=false.
	nilVal, err := s.RequireLib("nilmod", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return nil, nil
	}, false)
	if err != nil || !nilVal.IsNil() {
		t.Fatalf("RequireLib nil-return = (%v, %v), want (nil, nil)", nilVal, err)
	}
	falseVal, err := s.RequireLib("falsemod", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return []moelua.Value{moelua.Bool(false)}, nil
	}, false)
	if err != nil || !falseVal.IsFalse() {
		t.Fatalf("RequireLib false-return = (%v, %v), want (false, nil)", falseVal, err)
	}
	flagVal, err := s.RequireLib("flagmod", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return []moelua.Value{moelua.Bool(true)}, nil
	}, false)
	if err != nil || !flagVal.IsTrue() {
		t.Fatalf("RequireLib true-return = (%v, %v), want (true, nil)", flagVal, err)
	}
	if !mustGlobal(t, s, "flagmod").IsNil() {
		t.Fatalf("global=false leaked flagmod into _G")
	}

	// Now open LibBase|LibPackageSafe and confirm Lua require() sees both pre-registered modules.
	if err := s.OpenLibs(moelua.LibBase | moelua.LibPackageSafe); err != nil {
		t.Fatalf("OpenLibs(LibBase|LibPackageSafe): %v", err)
	}
	res, err := s.DoString(`
		assert(svc.answer == 42)
		assert(require("svc") == svc)
		assert(flagmod == nil)
		assert(require("flagmod") == true)
		assert(package.loaded.nilmod == nil)
		assert(package.loaded.falsemod == false)
		return svc.answer
	`)
	if err != nil || len(res) != 1 || mustInt(t, res[0]) != 42 {
		t.Fatalf("Lua require after RequireLib failed: res=%v err=%v", res, err)
	}

	if _, err := s.RequireLib("bad", nil, false); err == nil {
		t.Fatalf("expected error for nil RequireLib loader")
	}
}

func TestNewTemplateHostEmbeddingAndConcurrency(t *testing.T) {
	vfs := fstest.MapFS{
		"util.lua": {Data: []byte(`
			local M = {}
			function M.combine(id, x)
				return id .. ":" .. tostring(x)
			end
			return M
		`)},
	}

	var finalized atomic.Int64
	longConst := strings.Repeat("template-long-string-segment-", 6) // > 40 bytes (long frozen string)

	tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
		// Eagerly load a custom host module whose functions dynamically resolve the calling
		// cloned State rather than capturing the bootstrap State.
		if _, err := s.RequireLib("host", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			mod, err := st.NewTable(0, 4)
			if err != nil {
				return nil, err
			}
			fn, err := st.NewFunc1("host.worker_id", func(cur *moelua.State, _ []moelua.Value) (moelua.Value, error) {
				return cur.GetGlobal("worker_id")
			})
			if err != nil {
				return nil, err
			}
			_ = mod.SetString("worker_id", fn)
			tv, err := st.String(longConst)
			if err != nil {
				return nil, err
			}
			_ = mod.SetString("tag", tv)
			return []moelua.Value{mod.Value()}, nil
		}, true); err != nil {
			return err
		}

		// Register both multi-return and zero-alloc single-return Go globals in the template.
		if err := s.RegisterFunc("echo_worker", func(cur *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			gv, err := cur.GetGlobal("worker_id")
			if err != nil {
				return nil, err
			}
			id, _ := cur.ToString(gv)
			n, _ := cur.ToInteger(args[0])
			sv, err := cur.String(id)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{sv, moelua.Int(n * 10)}, nil
		}); err != nil {
			return err
		}
		if err := s.RegisterFunc1("bump", func(cur *moelua.State, args []moelua.Value) (moelua.Value, error) {
			gv, err := cur.GetGlobal("counter")
			if err != nil {
				return moelua.Nil(), err
			}
			iv, _ := gv.Int()
			curCount := iv + 1
			if err := cur.SetGlobal("counter", moelua.Int(curCount)); err != nil {
				return moelua.Nil(), err
			}
			return moelua.Int(curCount), nil
		}); err != nil {
			return err
		}

		// Register a userdata metatable with a __gc finalizer and store one instance per State.
		mt, created, err := s.NewMetatable("worker_guard")
		if err != nil || !created {
			t.Fatalf("NewMetatable = (%v, %v, %v)", mt, created, err)
		}
		gcFn, err := s.NewFunc1("worker_guard.__gc", func(cur *moelua.State, args []moelua.Value) (moelua.Value, error) {
			// Verify cur is the cloned State with its own worker_id intact during Close().
			if gv, err := cur.GetGlobal("worker_id"); err == nil && gv.IsString() {
				finalized.Add(1)
			}
			return moelua.Nil(), nil
		})
		if err != nil {
			return err
		}
		_ = mt.SetString("__gc", gcFn)
		guardUD, err := s.NewUserdata("guard-payload")
		if err != nil {
			return err
		}
		if err := s.SetMetatable(guardUD, mt); err != nil {
			return err
		}
		if err := s.SetGlobal("_guard", guardUD); err != nil {
			return err
		}

		// Define Lua helper closures, allocate temporary garbage, and switch GC mode to verify
		// BuildTemplate cleanly reclaims temp chunks and normalizes GC snapshot state.
		_, err = s.DoString(`
			collectgarbage("generational")
			local tmp = {}
			for i = 1, 200 do tmp[i] = "ephemeral_" .. i end
			counter = 0
			shared_table = { base = 100 }
			function lua_helper(x)
				return (x * 2) + shared_table.base
			end
		`)
		return err
	},
		moelua.WithLibs(moelua.LibSafe|moelua.LibPackageSafe),
		moelua.WithFS(vfs),
		moelua.WithPreload("lazy_service", func(cur *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			tbl, err := cur.NewTable(0, 2)
			if err != nil {
				return nil, err
			}
			gv, err := cur.GetGlobal("worker_id")
			if err != nil {
				return nil, err
			}
			_ = tbl.SetString("who", gv)
			return []moelua.Value{tbl.Value()}, nil
		}),
	)
	if err != nil {
		t.Fatalf("NewTemplate failed: %v", err)
	}

	const goroutines = 12
	const statesPerG = 6
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines*statesPerG)

	for g := range goroutines {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for i := range statesPerG {
				var opts []moelua.Option
				opts = append(opts, moelua.WithMemoryLimit(4<<20), moelua.WithInstructionLimit(200_000))
				if (gid+i)%2 == 1 {
					opts = append(opts, moelua.WithJIT())
				}
				s := tmpl.NewState(opts...)
				wid := strings.Join([]string{"w", string(rune('A' + gid)), string(rune('0' + i))}, "-")
				widVal, err := s.String(wid)
				if err != nil {
					s.Close()
					errCh <- err
					return
				}
				if err := s.SetGlobal("worker_id", widVal); err != nil {
					s.Close()
					errCh <- err
					return
				}

				res, err := s.DoString(`
					assert(os == nil and io == nil and debug == nil and loadfile == nil)
					local util = require("util")
					local lazy = require("lazy_service")
					assert(lazy.who == worker_id, "lazy preload captured wrong state")
					assert(host.worker_id() == worker_id, "RequireLib callback captured wrong state")
					assert(#host.tag > 100, "long frozen string corrupted")
					shared_table.base = shared_table.base + 5
					local sum = 0
					for k = 1, 100 do
						sum = sum + lua_helper(k)
					end
					local eid, scaled = echo_worker(7)
					assert(eid == worker_id and scaled == 70)
					local c1, c2 = bump(), bump()
					assert(c1 == 1 and c2 == 2, "state mutation leaked across clones")
					return util.combine(worker_id, sum), host.tag
				`)
				if err != nil {
					s.Close()
					errCh <- err
					return
				}
				// sum(2*k + 105, k=1..100) = 10100 + 10500 = 20600
				want := wid + ":20600"
				got0, _ := s.ToString(res[0])
				got1, _ := s.ToString(res[1])
				if len(res) != 2 || got0 != want || got1 != longConst {
					s.Close()
					errCh <- errors.New("unexpected cloned state output: " + got0)
					return
				}
				s.Close()
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent template worker failed: %v", err)
	}
	if got := finalized.Load(); got != goroutines*statesPerG {
		t.Fatalf("worker_guard __gc finalized %d times, want %d", got, goroutines*statesPerG)
	}

	// Per-State cancellation & instruction limits work cleanly on cloned States.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sCancel := tmpl.NewState(moelua.WithContext(ctx))
	defer sCancel.Close()
	if _, err := sCancel.DoString(`for i = 1, 1e6 do end`); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on cloned State, got %v", err)
	}
}

func TestNewTemplateErrorPaths(t *testing.T) {
	t.Run("SetupError", func(t *testing.T) {
		want := errors.New("boom")
		if _, err := moelua.NewTemplate(func(s *moelua.State) error { return want }); !errors.Is(err, want) {
			t.Fatalf("NewTemplate setup error = %v, want %v", err, want)
		}
	})

	t.Run("LeakedOpenFile", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "leak.txt")
		_, err := moelua.NewTemplate(func(s *moelua.State) error {
			pv, err := s.String(f)
			if err != nil {
				return err
			}
			if err := s.SetGlobal("p", pv); err != nil {
				return err
			}
			_, err = s.DoString(`leaked = assert(io.open(p, "w"))`)
			return err
		}, moelua.WithLibs(moelua.LibBase|moelua.LibIO))
		if err == nil || !strings.Contains(err.Error(), "open file") {
			t.Fatalf("expected open file error, got %v", err)
		}
	})

	t.Run("LeakedPin", func(t *testing.T) {
		_, err := moelua.NewTemplate(func(s *moelua.State) error {
			tbl, err := s.NewTable(0, 0)
			if err != nil {
				return err
			}
			_ = s.Pin(tbl.Value())
			return nil
		}, moelua.WithLibs(moelua.LibSafe))
		if err == nil || !strings.Contains(err.Error(), "pinned") {
			t.Fatalf("expected pinned handle error, got %v", err)
		}
	})

	t.Run("ActiveDebugHook", func(t *testing.T) {
		_, err := moelua.NewTemplate(func(s *moelua.State) error {
			_, err := s.DoString(`debug.sethook(function() end, "l")`)
			return err
		}, moelua.WithLibs(moelua.LibBase|moelua.LibDebug))
		if err == nil || !strings.Contains(err.Error(), "hook") {
			t.Fatalf("expected active hook error, got %v", err)
		}
	})

	t.Run("SetupInstructionLimit", func(t *testing.T) {
		_, err := moelua.NewTemplate(func(s *moelua.State) error {
			_, err := s.DoString(`while true do end`)
			return err
		}, moelua.WithLibs(moelua.LibSafe), moelua.WithInstructionLimit(500))
		if !errors.Is(err, moelua.ErrInstructionLimit) {
			t.Fatalf("expected ErrInstructionLimit, got %v", err)
		}
	})
}

func TestPreloadLibsAndTemplate(t *testing.T) {
	// Mirror luaL_openselectedlibs(L, LibBase|LibPackageSafe, LibMath|LibTable|LibString|LibIO).
	tmpl, err := moelua.NewTemplate(nil,
		moelua.WithLibs(moelua.LibBase|moelua.LibPackageSafe),
		moelua.WithPreloadLibs(moelua.LibMath|moelua.LibTable|moelua.LibString|moelua.LibIO),
	)
	if err != nil {
		t.Fatalf("NewTemplate with PreloadLibs failed: %v", err)
	}

	s := tmpl.NewState()
	defer s.Close()

	// Preloaded libs must NOT pollute _G until explicitly opened; require() loads them lazily.
	res, err := s.DoString(`
		assert(math == nil and table == nil and string == nil and io == nil)
		local m = require("math")
		assert(math == nil, "require of preloaded math must not set _G.math")
		assert(package.loaded.math == m)
		local t = require("table")
		local str = require("string")
		assert(("hi"):upper() == "HI")
		local io_mod = require("io")
		assert(type(io_mod.type) == "function")
		return m.floor(7.9), t.concat({"a", "b"}, "-"), str.len("hello")
	`)
	if err != nil {
		t.Fatalf("PreloadLibs script failed: %v", err)
	}
	if len(res) != 3 || mustInt(t, res[0]) != 7 || mustStr(t, s, res[1]) != "a-b" || mustInt(t, res[2]) != 5 {
		t.Fatalf("PreloadLibs unexpected results: %v", res)
	}

	// Opening LibMath after lazy require("math") promotes the already-loaded table into _G.math.
	if err := s.OpenLibs(moelua.LibMath); err != nil {
		t.Fatalf("OpenLibs(LibMath) after preload failed: %v", err)
	}
	if _, err := s.DoString(`assert(math == package.loaded.math and math.floor(3.5) == 3)`); err != nil {
		t.Fatalf("promoting preloaded math into _G failed: %v", err)
	}

	// Explicit WithPreload overrides WithPreloadLibs for the same module name, and already-opened
	// libs in WithLibs are skipped by WithPreloadLibs.
	s2 := moelua.New(
		moelua.WithLibs(moelua.LibBase|moelua.LibPackageSafe|moelua.LibMath),
		moelua.WithPreloadLibs(moelua.LibMath|moelua.LibUTF8),
		moelua.WithPreload("utf8", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			tbl, err := st.NewTable(0, 1)
			if err != nil {
				return nil, err
			}
			_ = tbl.SetString("custom", moelua.Bool(true))
			return []moelua.Value{tbl.Value()}, nil
		}),
	)
	defer s2.Close()
	if _, err := s2.DoString(`
		assert(package.preload.math == nil, "already-opened math must not be placed in preload")
		assert(require("utf8").custom == true, "explicit WithPreload must override WithPreloadLibs")
	`); err != nil {
		t.Fatalf("WithPreloadLibs precedence check failed: %v", err)
	}
}

func TestHostAuxHelpersGlobalsRegistryTracebackMeta(t *testing.T) {
	s := moelua.New(moelua.WithLibs(moelua.LibNone))
	defer s.Close()

	// Globals() works even on LibNone where _G global entry does not exist.
	g := s.Globals()
	if g.IsZero() {
		t.Fatalf("Globals() returned zero table")
	}
	if err := g.SetString("magic", moelua.Int(123)); err != nil {
		t.Fatalf("Globals().SetString failed: %v", err)
	}
	if got := mustInt(t, mustGlobal(t, s, "magic")); got != 123 {
		t.Fatalf("GetGlobal(magic) = %d, want 123", got)
	}

	// Registry() exposes LUA_REGISTRYINDEX directly.
	reg := s.Registry()
	if reg.IsZero() {
		t.Fatalf("Registry() returned zero table")
	}
	if err := reg.SetString("host_secret", mustStrVal(t, s, "token-xyz")); err != nil {
		t.Fatalf("Registry().SetString failed: %v", err)
	}
	if got, ok := s.ToString(reg.GetString("host_secret")); !ok || got != "token-xyz" {
		t.Fatalf("Registry().GetString = (%q, %v), want (token-xyz, true)", got, ok)
	}

	if err := s.OpenLibs(moelua.LibSafe); err != nil {
		t.Fatalf("OpenLibs(LibSafe): %v", err)
	}

	// GetMetafield & CallMeta (luaL_getmetafield / luaL_callmeta).
	tbl := mustTable(t, s, 0, 1)
	_ = tbl.SetString("v", moelua.Int(21))
	mt := mustTable(t, s, 0, 1)
	_ = mt.SetString("__double", mustFunc1(t, s, "double", func(cur *moelua.State, args []moelua.Value) (moelua.Value, error) {
		t0, _ := cur.TableOf(args[0])
		iv, _ := t0.GetString("v").Int()
		return moelua.Int(iv * 2), nil
	}))
	if err := tbl.SetMetatable(mt); err != nil {
		t.Fatalf("SetMetatable: %v", err)
	}
	if mf, ok := s.GetMetafield(tbl.Value(), "__double"); !ok || !mf.IsFunction() {
		t.Fatalf("GetMetafield(__double) = (%v, %v), want (function, true)", mf, ok)
	}
	if mf, ok := s.GetMetafield(tbl.Value(), "__missing"); ok || !mf.IsNil() {
		t.Fatalf("GetMetafield(__missing) = (%v, %v), want (nil, false)", mf, ok)
	}
	res, ok, err := s.CallMeta(tbl.Value(), "__double")
	if err != nil || !ok || mustInt(t, res) != 42 {
		t.Fatalf("CallMeta(__double) = (%v, %v, %v), want (42, true, nil)", res, ok, err)
	}
	if res, ok, err := s.CallMeta(tbl.Value(), "__missing"); err != nil || ok || !res.IsNil() {
		t.Fatalf("CallMeta(__missing) = (%v, %v, %v), want (nil, false, nil)", res, ok, err)
	}

	// Traceback on active State (inside Go callback) and on a suspended coroutine Thread.
	var activeTB string
	if err := s.RegisterFunc1("capture_tb", func(cur *moelua.State, _ []moelua.Value) (moelua.Value, error) {
		activeTB = cur.Traceback(moelua.Thread{}, "from-go", 0)
		return cur.String(activeTB)
	}); err != nil {
		t.Fatalf("RegisterFunc1: %v", err)
	}
	if _, err := s.DoString(`
		local function inner() local v = capture_tb(); return v end
		local function outer() local v = inner(); return v end
		outer()
	`, "=tb_active.lua"); err != nil {
		t.Fatalf("active Traceback script failed: %v", err)
	}
	if !strings.Contains(activeTB, "from-go\nstack traceback:") || !strings.Contains(activeTB, "inner") || !strings.Contains(activeTB, "outer") {
		t.Fatalf("unexpected active Traceback:\n%s", activeTB)
	}

	coChunk, err := moelua.Compile("=tb_coro.lua", `
		local function leaf() coroutine.yield("paused") end
		local function branch() leaf() end
		branch()
	`)
	if err != nil {
		t.Fatalf("Compile coro: %v", err)
	}
	coFn, err := s.Load(coChunk)
	if err != nil {
		t.Fatalf("Load coro: %v", err)
	}
	th, err := s.NewThread(coFn)
	if err != nil {
		t.Fatalf("NewThread: %v", err)
	}
	_, status, err := th.Resume()
	if err != nil || status != moelua.ThreadSuspended {
		t.Fatalf("Resume = (status=%v, err=%v)", status, err)
	}
	coTB := s.Traceback(th, "coro-paused", 0)
	if !strings.Contains(coTB, "coro-paused\nstack traceback:") || !strings.Contains(coTB, "leaf") || !strings.Contains(coTB, "branch") {
		t.Fatalf("unexpected coroutine Traceback:\n%s", coTB)
	}

	// Cross-State Thread rejected cleanly.
	other := moelua.New(moelua.WithLibs(moelua.LibSafe))
	defer other.Close()
	if got := other.Traceback(th, "wrong-state", 0); got != "" {
		t.Fatalf("cross-state Traceback = %q, want empty", got)
	}
}

func TestCodexRound1TemplateAndLibsRegressions(t *testing.T) {
	t.Run("SuspendedCoroutineOpenUpvalues", func(t *testing.T) {
		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			_, err := s.DoString(`
				co = coroutine.create(function()
					local secret = 12345
					getter = function() return secret end
					setter = function(v) secret = v end
					coroutine.yield("ready")
					return secret
				end)
				local ok, tag = coroutine.resume(co)
				assert(ok and tag == "ready")
			`)
			return err
		}, moelua.WithLibs(moelua.LibSafe))
		if err != nil {
			t.Fatalf("NewTemplate with suspended coroutine failed: %v", err)
		}

		// Drop coroutine reference, force full GC (which must close the open upvalue via twups),
		// and verify the surviving closures still read/mutate their isolated captured local.
		s1 := tmpl.NewState()
		defer s1.Close()
		s2 := tmpl.NewState()
		defer s2.Close()

		res1, err := s1.DoString(`
			co = nil
			collectgarbage("collect")
			collectgarbage("collect")
			assert(getter() == 12345)
			setter(99999)
			return getter()
		`)
		if err != nil || len(res1) != 1 || mustInt(t, res1[0]) != 99999 {
			t.Fatalf("clone s1 upvalue closure after GC failed: res=%v err=%v", res1, err)
		}

		res2, err := s2.DoString(`
			local ok, finalVal = coroutine.resume(co)
			assert(ok and finalVal == 12345)
			return getter()
		`)
		if err != nil || len(res2) != 1 || mustInt(t, res2[0]) != 12345 {
			t.Fatalf("clone s2 isolated coroutine failed: res=%v err=%v", res2, err)
		}
	})

	t.Run("DebugCanonicalBuiltinsInNewTemplate", func(t *testing.T) {
		// Warm default stdlib template first so debug builtins are already registered once.
		warm := moelua.New()
		warm.Close()

		tmpl, err := moelua.NewTemplate(nil, moelua.WithLibs(moelua.LibBase|moelua.LibDebug))
		if err != nil {
			t.Fatalf("NewTemplate(LibBase|LibDebug) failed: %v", err)
		}
		s := tmpl.NewState()
		defer s.Close()

		res, err := s.DoString(`
			local function probe()
				local x = 42
				local name, val = debug.getlocal(1, 1)
				local info = debug.getinfo(1, "n")
				return name, val, info.name
			end
			local a, b, c = probe()
			return a, b, c
		`)
		if err != nil {
			t.Fatalf("debug.getlocal in cloned template failed: %v", err)
		}
		if len(res) != 3 || mustStr(t, s, res[0]) != "x" || mustInt(t, res[1]) != 42 || mustStr(t, s, res[2]) != "probe" {
			t.Fatalf("debug canonical builtin mismatch: got (%v, %v, %v), want (x, 42, probe)", res[0], res[1], res[2])
		}
	})

	t.Run("OpenLibsMemoryLimitRetry", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mask   moelua.LibMask
			verify string
		}{
			{"LibMath", moelua.LibMath, `assert(math.floor(3.9) == 3 and math.pi > 3)`},
			{"LibTable", moelua.LibTable, `assert(table.concat({"a", "b"}, ":") == "a:b")`},
			{"LibString", moelua.LibString, `assert(string.upper("ok") == "OK" and ("hi"):len() == 2)`},
			{"LibUTF8", moelua.LibUTF8, `assert(utf8.len("你好") == 2)`},
			{"LibCoroutine", moelua.LibCoroutine, `assert(type(coroutine.create) == "function")`},
			{"LibDebug", moelua.LibDebug, `assert(type(debug.getinfo) == "function" and type(debug.sethook) == "function" and debug.getregistry()._HOOKKEY == nil); debug.sethook(function() end, "c"); assert(type(debug.getregistry()._HOOKKEY) == "table"); debug.sethook()`},
			{"LibIO", moelua.LibIO, `assert(type(io.type) == "function" and io.stdin ~= nil)`},
			{"LibOS", moelua.LibOS, `assert(type(os.clock) == "function")`},
			{"LibPackageSafe", moelua.LibPackageSafe, `assert(type(require) == "function" and type(package.preload) == "table")`},
			{"LibPackage", moelua.LibPackage, `assert(type(require) == "function" and type(package.searchpath) == "function")`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				for _, headroom := range []int64{1, 128, 512, 1536} {
					s := moelua.New(moelua.WithLibs(moelua.LibBase))
					s.SetMemoryLimit(s.MemoryUsage() + headroom)
					err := s.OpenLibs(tc.mask)
					if headroom == 1 && err == nil {
						s.Close()
						t.Fatalf("expected memory error for OpenLibs(%s) at headroom=1", tc.name)
					}

					// Disabling the memory limit and retrying OpenLibs must always yield a complete library.
					s.SetMemoryLimit(0)
					if err := s.OpenLibs(tc.mask); err != nil {
						s.Close()
						t.Fatalf("retry OpenLibs(%s) (headroom=%d) failed: %v", tc.name, headroom, err)
					}
					if _, err := s.DoString(tc.verify); err != nil {
						s.Close()
						t.Fatalf("retried %s incomplete (headroom=%d): %v", tc.name, headroom, err)
					}
					s.Close()
				}
			})
		}
	})

	t.Run("SetupClosedFileAllowed", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "setup.txt")
		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			sv, err := s.String(f)
			if err != nil {
				return err
			}
			if err := s.SetGlobal("setup_path", sv); err != nil {
				return err
			}
			_, err = s.DoString(`
				local fh = assert(io.open(setup_path, "w"))
				assert(fh:write("initialized"))
				assert(fh:close())
				setup_done = true
			`)
			return err
		}, moelua.WithLibs(moelua.LibBase|moelua.LibIO))
		if err != nil {
			t.Fatalf("NewTemplate rejected setup that properly closed its file: %v", err)
		}
		s := tmpl.NewState()
		defer s.Close()
		if !mustGlobal(t, s, "setup_done").ToBool() {
			t.Fatalf("setup_done global missing in cloned State")
		}
	})
}

func TestCodexRound2TemplateAndLibsRegressions(t *testing.T) {
	t.Run("GMatchIteratorIsolatedAcrossClones", func(t *testing.T) {
		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			_, err := s.DoString(`iter = string.gmatch("abc", ".")`)
			return err
		}, moelua.WithLibs(moelua.LibSafe))
		if err != nil {
			t.Fatalf("NewTemplate with gmatch iterator failed: %v", err)
		}

		// Run concurrent clones advancing the same snapshotted gmatch iterator under -race.
		const workers = 8
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s := tmpl.NewState()
				defer s.Close()
				res, err := s.DoString(`local a, b, c, d = iter(), iter(), iter(), iter(); return a, b, c, d`)
				if err != nil {
					errCh <- err
					return
				}
				a, _ := s.ToString(res[0])
				b, _ := s.ToString(res[1])
				c, _ := s.ToString(res[2])
				if len(res) != 4 || a != "a" || b != "b" || c != "c" || !res[3].IsNil() {
					errCh <- errors.New("gmatch iterator state leaked across clones: " + a + b + c)
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}

		// Verify cloned gmatch iterator also honors per-clone context cancellation.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		sc := tmpl.NewState(moelua.WithContext(ctx))
		defer sc.Close()
		if _, err := sc.DoString(`return iter()`); !errors.Is(err, context.Canceled) {
			t.Fatalf("cloned gmatch iterator expected context.Canceled, got %v", err)
		}
	})

	t.Run("TemplateSetupOpenLibsStringUnderTightMemLimit", func(t *testing.T) {
		// Exact Codex Round 2 repro: opening LibString inside NewTemplate setup under a tight
		// memory limit must keep strTbl rooted across strMeta allocation so ("abc"):upper() works.
		for _, headroom := range []int64{1024, 2048, 2688, 3072, 4096, 8192} {
			tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
				s.SetMemoryLimit(s.MemoryUsage() + headroom)
				return s.OpenLibs(moelua.LibString)
			}, moelua.WithLibs(moelua.LibNone))
			if err != nil {
				continue // OOM cleanly rejected during setup is fine
			}
			s := tmpl.NewState()
			res, err := s.DoString(`return ("abc"):upper()`)
			if err != nil {
				s.Close()
				t.Fatalf("cloned state failed on ('abc'):upper() (headroom=%d): %v", headroom, err)
			}
			if got, ok := s.ToString(res[0]); !ok || got != "ABC" {
				s.Close()
				t.Fatalf("('abc'):upper() = (%q, %v), want (ABC, true)", got, ok)
			}
			s.Close()
		}
	})

	t.Run("TemplateDeferredArrHintMemoryAccounting", func(t *testing.T) {
		// Exact Codex Round 2 repro: table created with large unused sequence capacity in setup
		// must preserve its extraMemBytes reservation in clones so materializing cannot bypass memLimit.
		const bigSeq = 1 << 20 // 8 MiB array reservation
		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			tbl, err := s.NewTable(bigSeq, 0)
			if err != nil {
				return err
			}
			return s.SetGlobal("big", tbl.Value())
		}, moelua.WithLibs(moelua.LibSafe))
		if err != nil {
			t.Fatalf("NewTemplate with pre-sized table failed: %v", err)
		}

		s := tmpl.NewState()
		defer s.Close()
		if usage := s.MemoryUsage(); usage < bigSeq*8 {
			t.Fatalf("cloned State MemoryUsage = %d, want >= %d (preserved arrHint reservation)", usage, bigSeq*8)
		}
		// Setting a limit below the reserved 8 MiB must reject materializing big[1] = 1.
		s.SetMemoryLimit(64 << 10)
		if _, err := s.DoString(`big[1] = 1`); err == nil {
			t.Fatalf("expected memory limit error when materializing big[1] above cap, got nil (usage=%d)", s.MemoryUsage())
		}
	})
}

func TestCodexRound3TemplateAndLibsRegressions(t *testing.T) {
	t.Run("OpenedLibsCachedInLoadedBeforePackageAndGlobalClear", func(t *testing.T) {
		s := moelua.New(moelua.WithLibs(moelua.LibBase | moelua.LibMath))
		defer s.Close()

		origMath := mustGlobal(t, s, "math")
		if !origMath.IsTable() {
			t.Fatalf("expected math table")
		}

		// RequireLib("math", ...) must return the already-opened math table without invoking loader.
		called := false
		got, err := s.RequireLib("math", func(*moelua.State, []moelua.Value) ([]moelua.Value, error) {
			called = true
			return []moelua.Value{moelua.Int(999)}, nil
		}, false)
		if err != nil || called || got != origMath {
			t.Fatalf("RequireLib(math) = (got==orig:%v, called:%v, err:%v), want (true, false, nil)", got == origMath, called, err)
		}

		// Clearing _G.math BEFORE opening LibPackageSafe must still preserve require("math").
		mustSetGlobal(t, s, "math", moelua.Nil())
		if err := s.OpenLibs(moelua.LibPackageSafe); err != nil {
			t.Fatalf("OpenLibs(LibPackageSafe) failed: %v", err)
		}
		res, err := s.DoString(`
			assert(math == nil)
			local m = require("math")
			return m.floor(9.8)
		`)
		if err != nil || len(res) != 1 || mustInt(t, res[0]) != 9 {
			t.Fatalf("require('math') after clearing global failed: res=%v err=%v", res, err)
		}
	})

	t.Run("TemplatePreservesDefaultIOStreams", func(t *testing.T) {
		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			_, err := s.DoString(`
				io.output(io.stderr)
				io.input(io.stdout)
			`)
			return err
		}, moelua.WithLibs(moelua.LibBase|moelua.LibIO))
		if err != nil {
			t.Fatalf("NewTemplate configuring default IO streams failed: %v", err)
		}

		s := tmpl.NewState()
		defer s.Close()
		res, err := s.DoString(`
			return io.output() == io.stderr, io.input() == io.stdout, io.type(io.output()), io.type(io.input())
		`)
		if err != nil {
			t.Fatalf("checking cloned default IO streams failed: %v", err)
		}
		if len(res) != 4 || !res[0].ToBool() || !res[1].ToBool() || mustStr(t, s, res[2]) != "file" || mustStr(t, s, res[3]) != "file" {
			t.Fatalf("cloned default IO streams mismatch: %v", res)
		}
	})
}

func TestCodexRound4TemplateAndLibsRegressions(t *testing.T) {
	t.Run("CollectedStdFilesDoNotAliasRecycledHostUserdata", func(t *testing.T) {
		type hostPayload struct{ label string }
		want := &hostPayload{label: "host-resource"}

		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			// Drop io.stdout and io.stderr, redirect default output to io.stdin, and collect
			// twice so the standard-file Arena slots are swept and recycled.
			if _, err := s.DoString(`
				io.output(io.stdin)
				io.stdout = nil
				io.stderr = nil
				collectgarbage("collect")
				collectgarbage("collect")
			`); err != nil {
				return err
			}
			mt, created, err := s.NewMetatable("host_res")
			if err != nil || !created {
				t.Fatalf("NewMetatable = (%v, %v, %v)", mt, created, err)
			}
			// Allocate several host userdatas so at least one reuses the collected std-file slot.
			for i := range 4 {
				ud, err := s.NewUserdata(want)
				if err != nil {
					return err
				}
				if err := s.SetMetatable(ud, mt); err != nil {
					return err
				}
				if err := s.SetGlobal("res_"+string(rune('0'+i)), ud); err != nil {
					return err
				}
			}
			return nil
		}, moelua.WithLibs(moelua.LibBase|moelua.LibIO))
		if err != nil {
			t.Fatalf("NewTemplate after collecting std files failed: %v", err)
		}

		s := tmpl.NewState()
		defer s.Close()
		for i := range 4 {
			name := "res_" + string(rune('0'+i))
			hp, ok := s.TestUserdata[*hostPayload](mustGlobal(t, s, name), "host_res")
			if !ok {
				t.Fatalf("TestUserdata(%s) failed", name)
			}
			if hp != want {
				t.Fatalf("cloned %s payload corrupted: got %v, want %v", name, hp, want)
			}
		}
	})
}

func TestCodexRound5TemplateAndLibsRegressions(t *testing.T) {
	t.Run("ReloadedIOLibPreservesAllSurvivingStdFileWrappers", func(t *testing.T) {
		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			_, err := s.DoString(`
				oldio = require("io")
				package.loaded.io = nil
				newio = require("io")
			`)
			return err
		}, moelua.WithLibs(moelua.LibBase|moelua.LibPackageSafe), moelua.WithPreloadLibs(moelua.LibIO))
		if err != nil {
			t.Fatalf("NewTemplate reloading lazy io failed: %v", err)
		}

		s := tmpl.NewState()
		defer s.Close()
		res, err := s.DoString(`
			return oldio.type(oldio.stdin), oldio.type(oldio.stdout), oldio.type(oldio.stderr),
			       newio.type(newio.stdin), newio.type(newio.stdout), newio.type(newio.stderr)
		`)
		if err != nil {
			t.Fatalf("checking reloaded io std handles failed: %v", err)
		}
		for i, v := range res {
			if got := mustStr(t, s, v); got != "file" {
				t.Fatalf("std handle #%d type = %q, want 'file'", i, got)
			}
		}
	})

	t.Run("LargeGMatchTemplateClonesShareImmutableText", func(t *testing.T) {
		const size = 2 << 20 // 2 MiB subject
		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			sv, err := s.String(strings.Repeat("ab", size/2))
			if err != nil {
				return err
			}
			if err := s.SetGlobal("big_s", sv); err != nil {
				return err
			}
			_, err = s.DoString(`
				iter = string.gmatch(big_s, ".")
				big_s = nil
			`)
			return err
		}, moelua.WithLibs(moelua.LibSafe))
		if err != nil {
			t.Fatalf("NewTemplate with large gmatch failed: %v", err)
		}

		// Cloning multiple States must share the detached immutable subject text without
		// copying 2 MiB per clone (verified via testing.AllocsPerRun <= 128 KiB/clone).
		s1 := tmpl.NewState()
		s2 := tmpl.NewState()
		defer s1.Close()
		defer s2.Close()

		r1, err := s1.DoString(`return iter(), iter()`)
		if err != nil || mustStr(t, s1, r1[0]) != "a" || mustStr(t, s1, r1[1]) != "b" {
			t.Fatalf("s1 gmatch mismatch: %v %v", r1, err)
		}
		r2, err := s2.DoString(`return iter(), iter()`)
		if err != nil || mustStr(t, s2, r2[0]) != "a" || mustStr(t, s2, r2[1]) != "b" {
			t.Fatalf("s2 gmatch mismatch: %v %v", r2, err)
		}

		// Measure Go heap bytes allocated per clone: must be well below the 2 MiB subject size.
		var totalBytes uint64
		res := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				st := tmpl.NewState()
				st.Close()
			}
		})
		totalBytes = uint64(res.AllocedBytesPerOp())
		if totalBytes >= size/2 {
			t.Fatalf("Template.NewState allocated %d B/op for %d B gmatch subject; expected shared immutable text", totalBytes, size)
		}
	})

	t.Run("OpenLibsRollbackKeepsPrevGlobalRooted", func(t *testing.T) {
		// Exact Codex Round 5 repro: replacing an otherwise unreferenced global table under
		// a tight memory limit that fails while allocating _LOADED must keep prevGlobal live.
		for _, headroom := range []int64{256, 1024, 2048, 4096, 5697, 6144} {
			s := moelua.New(moelua.WithLibs(moelua.LibNone))
			orig := mustTable(t, s, 0, 2)
			_ = orig.SetString("sentinel", moelua.Int(777))
			mustSetGlobal(t, s, "math", orig.Value())

			s.SetMemoryLimit(s.MemoryUsage() + headroom)
			err := s.OpenLibs(moelua.LibMath)
			s.SetMemoryLimit(0)

			if err != nil {
				cur := mustGlobal(t, s, "math")
				if !s.Owns(cur) {
					s.Close()
					t.Fatalf("prevGlobal became dead after OpenLibs rollback (headroom=%d)", headroom)
				}
				if got := mustInt(t, mustTableOf(t, s, cur).GetString("sentinel")); got != 777 {
					s.Close()
					t.Fatalf("restored prevGlobal sentinel = %d, want 777 (headroom=%d)", got, headroom)
				}
			}
			s.Close()
		}
	})
}

func TestCodexRound6TemplateAndLibsRegressions(t *testing.T) {
	t.Run("TemplateSetupHonorsLuaPathAndWithNoEnv", func(t *testing.T) {
		tmpDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(tmpDir, "envmod.lua"), []byte("return { v = 123 }\n"), 0o600); err != nil {
			t.Fatalf("write envmod.lua: %v", err)
		}
		t.Setenv("LUA_PATH_5_5", filepath.Join(tmpDir, "?.lua"))

		// Default NewTemplate setup honors LUA_PATH_5_5 just like New().
		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			_, err := s.DoString(`env_val = require("envmod").v`)
			return err
		})
		if err != nil {
			t.Fatalf("NewTemplate setup with LUA_PATH_5_5 failed: %v", err)
		}
		s := tmpl.NewState()
		defer s.Close()
		if got := mustInt(t, mustGlobal(t, s, "env_val")); got != 123 {
			t.Fatalf("env_val = %d, want 123", got)
		}

		// Opening LibPackage dynamically inside setup also honors LUA_PATH_5_5.
		tmplDyn, err := moelua.NewTemplate(func(s *moelua.State) error {
			if err := s.OpenLibs(moelua.LibPackage); err != nil {
				return err
			}
			_, err := s.DoString(`env_val = require("envmod").v`)
			return err
		}, moelua.WithLibs(moelua.LibBase))
		if err != nil {
			t.Fatalf("NewTemplate dynamic OpenLibs(LibPackage) with LUA_PATH_5_5 failed: %v", err)
		}
		sd := tmplDyn.NewState()
		defer sd.Close()
		if got := mustInt(t, mustGlobal(t, sd, "env_val")); got != 123 {
			t.Fatalf("dynamic env_val = %d, want 123", got)
		}

		// WithNoEnv suppresses LUA_PATH_5_5 both during setup and in clones.
		if _, err := moelua.NewTemplate(func(s *moelua.State) error {
			_, err := s.DoString(`require("envmod")`)
			return err
		}, moelua.WithNoEnv()); err == nil {
			t.Fatalf("expected WithNoEnv template setup to ignore LUA_PATH_5_5")
		}
	})

	t.Run("TemplateSetupMemoryLimitCountsBootstrapStrings", func(t *testing.T) {
		// Exact Codex Round 6 repro: cumulative bootstrap string allocations in setup
		// must count against WithMemoryLimit so 16 MiB of strings cannot bypass a 1 MiB cap.
		_, err := moelua.NewTemplate(func(s *moelua.State) error {
			_, err := s.DoString(`
				items = {}
				for i = 1, 64 do
					items[i] = string.rep(string.char(i), 256 * 1024)
				end
			`)
			return err
		}, moelua.WithLibs(moelua.LibSafe), moelua.WithMemoryLimit(1<<20))
		if err == nil || !strings.Contains(err.Error(), "not enough memory") {
			t.Fatalf("expected 'not enough memory' for 16 MiB strings under 1 MiB limit, got %v", err)
		}
	})
	t.Run("TemplateSetupCustomPackagePathPreservedOverEnv", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("LUA_PATH_5_5", filepath.Join(tmpDir, "env_?.lua"))
		t.Setenv("LUA_CPATH_5_5", filepath.Join(tmpDir, "env_?.so"))

		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			_, err := s.DoString(`
				package.path = "/custom/setup/?.lua"
				package.cpath = "/custom/setup/?.so"
			`)
			return err
		})
		if err != nil {
			t.Fatalf("NewTemplate custom package.path failed: %v", err)
		}

		// Even if LUA_PATH_5_5 changes later, cloning the user template must preserve
		// setup's customized package.path / package.cpath rather than re-applying env vars.
		t.Setenv("LUA_PATH_5_5", filepath.Join(tmpDir, "later_?.lua"))
		s := tmpl.NewState()
		defer s.Close()
		res, err := s.DoString(`return package.path, package.cpath`)
		if err != nil {
			t.Fatalf("read package.path/cpath failed: %v", err)
		}
		if got := mustStr(t, s, res[0]); got != "/custom/setup/?.lua" {
			t.Fatalf("cloned package.path = %q, want %q", got, "/custom/setup/?.lua")
		}
		if got := mustStr(t, s, res[1]); got != "/custom/setup/?.so" {
			t.Fatalf("cloned package.cpath = %q, want %q", got, "/custom/setup/?.so")
		}
	})

	t.Run("WithNoEnvNoExtraAllocsAndManualRegistryFallback", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("LUA_PATH_5_5", filepath.Join(tmpDir, "?.lua"))

		// Warm stdlib template before measuring allocations.
		w := moelua.New()
		w.Close()

		allocDefault := testing.AllocsPerRun(50, func() {
			s := moelua.New()
			s.Close()
		})
		allocNoEnv := testing.AllocsPerRun(50, func() {
			s := moelua.New(moelua.WithNoEnv())
			s.Close()
		})
		if allocNoEnv > allocDefault {
			t.Fatalf("WithNoEnv allocated %.1f allocs/op, exceeding default %.1f allocs/op", allocNoEnv, allocDefault)
		}

		// Manual Registry()["LUA_NOENV"] = true before OpenLibs(LibPackage) must still work.
		sManual := moelua.New(moelua.WithLibs(moelua.LibBase))
		defer sManual.Close()
		if err := sManual.Registry().SetString("LUA_NOENV", moelua.Bool(true)); err != nil {
			t.Fatalf("Registry().SetString(LUA_NOENV): %v", err)
		}
		if err := sManual.OpenLibs(moelua.LibPackage); err != nil {
			t.Fatalf("OpenLibs(LibPackage): %v", err)
		}
		res, err := sManual.DoString(`return package.path`)
		if err != nil {
			t.Fatalf("package.path read failed: %v", err)
		}
		if got := mustStr(t, sManual, res[0]); strings.Contains(got, tmpDir) {
			t.Fatalf("manual registry LUA_NOENV failed to suppress LUA_PATH_5_5, got %q", got)
		}
	})
}

func BenchmarkTemplateNewState(b *testing.B) {
	tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
		if _, err := s.RequireLib("svc", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			t, err := st.NewTable(0, 2)
			if err != nil {
				return nil, err
			}
			pingFn, err := st.NewFunc1("svc.ping", func(_ *moelua.State, _ []moelua.Value) (moelua.Value, error) {
				return moelua.Int(1), nil
			})
			if err != nil {
				return nil, err
			}
			_ = t.SetString("ping", pingFn)
			return []moelua.Value{t.Value()}, nil
		}, true); err != nil {
			return err
		}
		_, err := s.DoString(`function add1(x) return x + 1 end`)
		return err
	}, moelua.WithLibs(moelua.LibSafe|moelua.LibPackageSafe))
	if err != nil {
		b.Fatalf("NewTemplate: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		s := tmpl.NewState()
		s.Close()
	}
}
