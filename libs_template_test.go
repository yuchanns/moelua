package moelua

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
)

func mustNew(t testing.TB, opts ...Option) *State {
	t.Helper()
	s, err := New(opts...)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	return s
}

func mustNewTemplateState(t testing.TB, tmpl *Template, opts ...Option) *State {
	t.Helper()
	s, err := tmpl.NewState(opts...)
	if err != nil {
		t.Fatalf("Template.NewState failed: %v", err)
	}
	return s
}

func mustStr(t testing.TB, s *State, v Value) string {
	t.Helper()
	str, ok := s.ToString(v)
	if !ok {
		t.Fatalf("expected string value, got %v", v)
	}
	return str
}

func TestWithLibsSubsets(t *testing.T) {
	t.Run("LibNone", func(t *testing.T) {
		s := mustNew(t, WithLibs(LibNone))
		defer s.Close()

		for _, name := range []string{
			"_G", "_VERSION", "print", "load", "loadfile", "dofile",
			"math", "table", "string", "utf8", "coroutine", "io", "os", "debug", "package", "require",
		} {
			global, err := s.GetGlobal(name)
			if err != nil {
				t.Fatal(err)
			}
			if !global.IsNil() {
				t.Fatalf("LibNone: global %q = %v, want nil", name, global)
			}
		}
		res, err := s.DoString("local a, b = 20, 22; return a + b")
		if err != nil {
			t.Fatalf("DoString on LibNone failed: %v", err)
		}
		if len(res) != 1 || res[0].Int() != 42 {
			t.Fatalf("DoString on LibNone = %v, want [42]", res)
		}
		badFn, err := s.DoString("return function() return (nil) + 1 end")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.CallProtectedWithHandler(badFn[0], func(st *State, v Value) (Value, error) {
			return st.NewString("libnone:" + st.FormatValue(v))
		}); err == nil || !strings.HasPrefix(err.Error(), "libnone:") {
			t.Fatalf("LibNone CallProtectedWithHandler failed: %v", err)
		}
	})

	t.Run("LibSafe", func(t *testing.T) {
		s := mustNew(t, WithLibs(LibSafe))
		defer s.Close()

		for _, present := range []string{"_G", "_VERSION", "print", "pcall", "load", "math", "table", "string", "utf8", "coroutine"} {
			presentValue, err := s.GetGlobal(present)
			if err != nil {
				t.Fatal(err)
			}
			if presentValue.IsNil() {
				t.Fatalf("LibSafe: expected global %q to be present", present)
			}
		}
		for _, absent := range []string{"loadfile", "dofile", "io", "os", "debug", "package", "require"} {
			absentValue, err := s.GetGlobal(absent)
			if err != nil {
				t.Fatal(err)
			}
			if !absentValue.IsNil() {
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
		if len(res) != 5 || mustStr(t, s, res[0]) != "ABC" || res[1].Int() != 15 || res[2].Int() != 2 || mustStr(t, s, res[3]) != "1,2,3" || res[4].Float() != 4 {
			t.Fatalf("LibSafe results unexpected: %v", res)
		}
	})

	t.Run("LibBaseAndLibBaseFile", func(t *testing.T) {
		s := mustNew(t, WithLibs(LibBase))
		defer s.Close()
		load, err := s.GetGlobal("load")
		if err != nil {
			t.Fatal(err)
		}
		loadfile, err := s.GetGlobal("loadfile")
		if err != nil {
			t.Fatal(err)
		}
		dofile, err := s.GetGlobal("dofile")
		if err != nil {
			t.Fatal(err)
		}
		if load.IsNil() || !loadfile.IsNil() || !dofile.IsNil() {
			t.Fatalf("LibBase should expose load without loadfile/dofile")
		}
		if err := s.OpenLibs(LibBaseFile); err != nil {
			t.Fatalf("OpenLibs(LibBaseFile) failed: %v", err)
		}
		loadfile, err = s.GetGlobal("loadfile")
		if err != nil {
			t.Fatal(err)
		}
		dofile, err = s.GetGlobal("dofile")
		if err != nil {
			t.Fatal(err)
		}
		if loadfile.IsNil() || dofile.IsNil() {
			t.Fatalf("OpenLibs(LibBaseFile) did not install loadfile/dofile")
		}
	})

	t.Run("IndividualLibs", func(t *testing.T) {
		cases := []struct {
			mask   LibMask
			global string
		}{
			{LibMath, "math"},
			{LibTable, "table"},
			{LibString, "string"},
			{LibUTF8, "utf8"},
			{LibCoroutine, "coroutine"},
			{LibIO, "io"},
			{LibOS, "os"},
			{LibDebug, "debug"},
			{LibPackage, "package"},
		}
		for _, tc := range cases {
			s := mustNew(t, WithLibs(tc.mask))
			global, err := s.GetGlobal(tc.global)
			if err != nil {
				t.Fatal(err)
			}
			if global.IsNil() {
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
	s := mustNew(t,
		WithLibs(LibSafe|LibPackageSafe),
		WithFS(vfs),
		WithPreload("pmod", func(s *State, args []Value) ([]Value, error) {
			tbl, err := s.NewTable(0, 2)
			if err != nil {
				return nil, err
			}
			preloadSource, err := s.NewString("preload")
			if err != nil {
				return nil, err
			}
			_ = tbl.SetString("from", preloadSource)
			return []Value{tbl.Value()}, nil
		}),
	)
	defer s.Close()

	if err := s.AddSearcher("custom_searcher", func(s *State, args []Value) ([]Value, error) {
		if len(args) > 0 {
			if name, ok := s.ToString(args[0]); ok && name == "cmod" {
				loader, err := s.NewFunc1("cmod_loader", func(s *State, _ []Value) (Value, error) {
					tbl, err := s.NewTable(0, 2)
					if err != nil {
						return Nil(), err
					}
					searcherSource, err := s.NewString("searcher")
					if err != nil {
						return Nil(), err
					}
					_ = tbl.SetString("from", searcherSource)
					return tbl.Value(), nil
				})
				if err != nil {
					return nil, err
				}
				return []Value{loader}, nil
			}
		}
		searcherMessage, err := s.NewString("\n\tno custom module")
		if err != nil {
			return nil, err
		}
		return []Value{searcherMessage}, nil
	}); err != nil {
		t.Fatal(err)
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
	if mustStr(t, s, res[0]) != "preload" || mustStr(t, s, res[1]) != "vfs" || res[2].Int() != 99 || mustStr(t, s, res[3]) != "searcher" {
		t.Fatalf("unexpected module outputs: %v", res)
	}
	if errStr := mustStr(t, s, res[4]); !strings.Contains(errStr, "diskmod") {
		t.Fatalf("expected diskmod error message, got %q", errStr)
	}
	if pathStr := mustStr(t, s, res[5]); strings.Contains(pathStr, tmpDir) {
		t.Fatalf("LibPackageSafe must ignore LUA_PATH, got package.path=%q", pathStr)
	}

	// Failed LibPackageSafe -> LibPackage upgrade (e.g. oversized LUA_CPATH_5_5) must leave
	// the existing safe package table, searchers, path, WithFS, and preloaded libs intact
	// without backfilling unrelated globals into package.loaded.
	origPath := mustStr(t, s, res[5])
	if _, err := s.DoString(`package.loaded.math = nil; math = {name = "global"}; package.preload.math = package.preload.pmod`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LUA_PATH_5_5", "module/?.lua")
	t.Setenv("LUA_CPATH_5_5", strings.Repeat("c/?.so;", 11703))
	s.CollectGarbage()
	s.SetMemoryLimit(s.MemoryUsage() + 24000)
	if err := s.OpenLibs(LibPackage); err == nil {
		t.Fatalf("expected OpenLibs(LibPackage) upgrade OOM with oversized LUA_CPATH_5_5")
	} else {
		assertErrMemory(t, err, "LibPackageSafe upgrade OOM")
	}
	s.SetMemoryLimit(0)
	if _, err := s.DoString(`
		assert(package.cpath == nil and package.searchpath == nil and package.loadlib == nil, "failed upgrade leaked OS fields")
		assert(#package.searchers == 3, "failed upgrade mutated searchers")
		assert(package.loaded.math == nil, "failed upgrade polluted package.loaded.math")
		assert(require("math").from == "preload", "failed upgrade hijacked preloaded math")
		package.loaded.vmod = nil
		assert(require("vmod").val == 99, "failed upgrade broke WithFS require")
	`); err != nil {
		t.Fatalf("safe package corrupted after failed upgrade: %v", err)
	}
	if pRes, err := s.DoString(`return package.path`); err != nil || mustStr(t, s, pRes[0]) != origPath {
		t.Fatalf("failed upgrade mutated package.path: got (%v, %v), want %q", pRes, err, origPath)
	}
	_ = os.Unsetenv("LUA_PATH_5_5")
	_ = os.Unsetenv("LUA_CPATH_5_5")

	// Rejecting the final _G.package bind during upgrade must roll back all OS fields & searchers.
	if _, err := s.DoString(`saved_pkg = package; package = nil; setmetatable(_G, { __newindex = function(_, k) if k == "package" then error("reject_pkg") end end })`); err != nil {
		t.Fatal(err)
	}
	if err := s.OpenLibs(LibPackage); err == nil || !strings.Contains(err.Error(), "reject_pkg") {
		t.Fatalf("expected reject_pkg upgrade error, got %v", err)
	}
	if _, err := s.DoString(`
		setmetatable(_G, nil)
		assert(saved_pkg.cpath == nil and saved_pkg.searchpath == nil and saved_pkg.loadlib == nil and #saved_pkg.searchers == 3 and package == nil)
	`); err != nil {
		t.Fatalf("failed global bind left partial OS upgrade: %v", err)
	}

	// Upgrading LibPackageSafe -> LibPackage preserves preloads & VFS and enables OS searchers + LUA_PATH.
	if err := s.OpenLibs(LibPackage); err != nil {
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
	sNoEnv := mustNew(t, WithLibs(LibNone), WithNoEnv())
	defer sNoEnv.Close()
	if err := sNoEnv.OpenLibs(LibBase | LibPackage); err != nil {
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
	s := mustNew(t, WithLibs(LibNone))
	if err := s.OpenLibs(LibBase | LibMath); err != nil {
		t.Fatalf("OpenLibs(LibBase|LibMath): %v", err)
	}
	if _, err := s.DoString(`math.custom_tag = 777`); err != nil {
		t.Fatalf("set custom_tag: %v", err)
	}
	// Re-opening LibMath must be idempotent and keep existing math table intact.
	if err := s.OpenLibs(LibMath); err != nil {
		t.Fatalf("second OpenLibs(LibMath): %v", err)
	}
	if err := s.OpenLibs(LibPackageSafe); err != nil {
		t.Fatalf("OpenLibs(LibPackageSafe): %v", err)
	}
	if err := s.OpenLibs(LibTable); err != nil {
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
	if len(res) != 1 || res[0].Float() != 9 {
		t.Fatalf("unexpected result: %v", res)
	}

	// Deleted bindings, replaced _LOADED entries, and cleared _LOADED entries follow
	// unified luaL_requiref semantics and honor metamethods on repeated OpenLibs calls.
	if _, err := s.DoString(`
		orig_math = math
		math = nil
		log = {}
		setmetatable(_G, { __newindex = function(t, k, v) log[#log+1] = "G:" .. k; rawset(t, k, v) end })
	`); err != nil {
		t.Fatalf("setup rebind: %v", err)
	}
	if err := s.OpenLibs(LibMath); err != nil {
		t.Fatalf("rebind OpenLibs(LibMath): %v", err)
	}
	if _, err := s.DoString(`
		setmetatable(_G, nil)
		assert(math == orig_math and math.custom_tag == 777)
		assert(table.concat(log, ",") == "G:math")
		custom_math = { custom = 42 }
		package.loaded.math = custom_math
		math = nil
	`); err != nil {
		t.Fatalf("verify rebind math: %v", err)
	}
	if err := s.OpenLibs(LibMath); err != nil {
		t.Fatalf("replaced-loaded OpenLibs(LibMath): %v", err)
	}
	if _, err := s.DoString(`
		assert(math == custom_math and math.custom == 42)
		package.loaded.math = false
		math = nil
	`); err != nil {
		t.Fatalf("verify replaced math: %v", err)
	}
	if err := s.OpenLibs(LibMath); err != nil {
		t.Fatalf("reinit OpenLibs(LibMath): %v", err)
	}
	if _, err := s.DoString(`
		assert(math ~= orig_math and math ~= custom_math and math == package.loaded.math and math.floor(3.9) == 3)
		print = nil; _G = nil
	`); err != nil {
		t.Fatalf("verify reinit math: %v", err)
	}
	if err := s.OpenLibs(LibBase); err != nil {
		t.Fatalf("rebind OpenLibs(LibBase): %v", err)
	}
	if _, err := s.DoString(`
		assert(_G == package.loaded._G and print == nil)
		package.loaded._G = nil
	`); err != nil {
		t.Fatalf("verify rebind _G: %v", err)
	}
	if err := s.OpenLibs(LibBase); err != nil {
		t.Fatalf("reinit OpenLibs(LibBase): %v", err)
	}
	if _, err := s.DoString(`
		assert(type(print) == "function" and _VERSION == "Lua 5.5")
		old_pkg, old_req = package, require
		old_pkg.searchers = { function() return function() return "old_pkg" end end }
		package.loaded.package = nil
		package = nil
		require = nil
	`); err != nil {
		t.Fatalf("verify reinit _G: %v", err)
	}
	if err := s.OpenLibs(LibPackageSafe); err != nil {
		t.Fatalf("reinit OpenLibs(LibPackageSafe): %v", err)
	}
	if _, err := s.DoString(`
		assert(type(package) == "table" and type(require) == "function" and package ~= old_pkg and require ~= old_req)
		package.searchers = { function() return function() return "new_pkg" end end }
		assert(old_req("m1") == "old_pkg" and require("m2") == "new_pkg")
	`); err != nil {
		t.Fatalf("verify reinit package: %v", err)
	}

	s.Close()
	if err := s.OpenLibs(LibBase); !errors.Is(err, ErrStateClosed) {
		t.Fatalf("OpenLibs on closed State = %v, want ErrStateClosed", err)
	}
}

func TestRequireLib(t *testing.T) {
	// Test RequireLib on LibNone before LibPackageSafe is even opened (luaL_requiref parity).
	s := mustNew(t, WithLibs(LibNone))
	defer s.Close()

	var calls int
	modVal, err := s.RequireLib("svc", func(st *State, args []Value) ([]Value, error) {
		calls++
		name, ok := st.ToString(args[0])
		if len(args) != 1 || !ok || name != "svc" {
			t.Errorf("RequireLib loader args = %v, want ['svc']", args)
		}
		tbl, err := st.NewTable(0, 2)
		if err != nil {
			return nil, err
		}
		_ = tbl.SetString("answer", Int(42))
		return []Value{tbl.Value()}, nil
	}, true)
	if err != nil {
		t.Fatalf("RequireLib(svc) failed: %v", err)
	}
	if calls != 1 || !modVal.IsTable() {
		t.Fatalf("RequireLib calls=%d, modVal=%v", calls, modVal)
	}

	// Second RequireLib must return cached module without invoking the new loader.
	modVal2, err := s.RequireLib("svc", func(st *State, args []Value) ([]Value, error) {
		calls++
		return []Value{Int(999)}, nil
	}, false)
	if err != nil || calls != 1 || modVal2 != modVal {
		t.Fatalf("cached RequireLib: calls=%d err=%v same=%v", calls, err, modVal2 == modVal)
	}

	// Loader returning nil preserves nil (clears existing global when global=true) and
	// re-invokes loader on subsequent RequireLib; global=false does not touch _G.
	if err := s.SetGlobal("nilmod", Int(123)); err != nil {
		t.Fatal(err)
	}
	nilCalls := 0
	nilLoader := func(st *State, args []Value) ([]Value, error) {
		nilCalls++
		return nil, nil
	}
	nilVal, err := s.RequireLib("nilmod", nilLoader, true)
	if err != nil || !nilVal.IsNil() || nilCalls != 1 {
		t.Fatalf("RequireLib nil-return = (%v, %v, calls=%d), want (nil, nil, 1)", nilVal, err, nilCalls)
	}
	if gv, err := s.GetGlobal("nilmod"); err != nil || !gv.IsNil() {
		t.Fatalf("global=true nil-return left _G.nilmod = (%v, %v)", gv, err)
	}
	if nilVal2, err := s.RequireLib("nilmod", nilLoader, false); err != nil || !nilVal2.IsNil() || nilCalls != 2 {
		t.Fatalf("second RequireLib(nilmod) = (%v, %v, calls=%d), want (nil, nil, 2)", nilVal2, err, nilCalls)
	}
	// Loader returning false preserves false and re-invokes the same loader on next RequireLib.
	falseCalls := 0
	falseLoader := func(st *State, args []Value) ([]Value, error) {
		falseCalls++
		if falseCalls == 1 {
			return []Value{Bool(false)}, nil
		}
		v, err := st.NewString("second")
		return []Value{v}, err
	}
	falseVal, err := s.RequireLib("falsemod", falseLoader, false)
	if err != nil || !falseVal.IsBool() || falseVal.IsTrue() || falseCalls != 1 {
		t.Fatalf("RequireLib false-return = (%v, %v, calls=%d), want (false, nil, 1)", falseVal, err, falseCalls)
	}
	if gv, err := s.GetGlobal("falsemod"); err != nil || !gv.IsNil() {
		t.Fatalf("global=false leaked falsemod into _G: (%v, %v)", gv, err)
	}

	// Open LibBase|LibPackageSafe|LibDebug|LibTable and confirm Lua sees preserved values,
	// cache replacement writes to pre-call _LOADED, and registry/_LOADED/_G metamethods fire.
	if err := s.OpenLibs(LibBase | LibPackageSafe | LibDebug | LibTable); err != nil {
		t.Fatalf("OpenLibs: %v", err)
	}
	res, err := s.DoString(`
		assert(svc.answer == 42)
		assert(require("svc") == svc)
		assert(package.loaded.nilmod == nil)
		assert(package.loaded.falsemod == false)
		return svc.answer
	`)
	if err != nil || len(res) != 1 || res[0].Int() != 42 {
		t.Fatalf("Lua require after RequireLib failed: res=%v err=%v", res, err)
	}
	// Second RequireLib on falsy falsemod re-runs falseLoader and caches truthy "second".
	falseVal2, err := s.RequireLib("falsemod", falseLoader, true)
	if err != nil || falseCalls != 2 || mustStr(t, s, falseVal2) != "second" {
		t.Fatalf("second RequireLib(falsemod) = (%v, %v, calls=%d), want ('second', nil, 2)", falseVal2, err, falseCalls)
	}

	// Loader replacing registry._LOADED writes back to the pre-call _LOADED table, not the new one.
	if _, err := s.DoString(`old_loaded = debug.getregistry()._LOADED`); err != nil {
		t.Fatal(err)
	}
	repVal, err := s.RequireLib("repmod", func(st *State, _ []Value) ([]Value, error) {
		if _, err := st.DoString(`debug.getregistry()._LOADED = { fresh = true }; collectgarbage("collect")`); err != nil {
			return nil, err
		}
		v, err := st.NewString("cached_in_old")
		return []Value{v}, err
	}, true)
	if err != nil || mustStr(t, s, repVal) != "cached_in_old" {
		t.Fatalf("RequireLib replaced _LOADED = (%v, %v)", repVal, err)
	}
	if _, err := s.DoString(`
		local cur = debug.getregistry()._LOADED
		assert(repmod == "cached_in_old")
		assert(old_loaded.repmod == "cached_in_old")
		assert(cur.fresh == true and cur.repmod == nil)
		debug.getregistry()._LOADED = old_loaded
	`); err != nil {
		t.Fatalf("replaced _LOADED assertion failed: %v", err)
	}

	// Metamethods on registry, _LOADED, and _G are honored, and errors close pending <close>.
	if _, err := s.DoString(`
		mm_log = {}
		local reg = debug.getregistry()
		local orig_loaded = reg._LOADED
		local shadow = {}
		local mm_loaded = setmetatable({}, {
			__index = function(_, k) mm_log[#mm_log+1] = "L_idx:" .. k; return shadow[k] end,
			__newindex = function(_, k, v) mm_log[#mm_log+1] = "L_new:" .. k; shadow[k] = v end,
		})
		_G._restore_mm = function()
			setmetatable(_G, nil)
			setmetatable(reg, nil)
			reg._LOADED = orig_loaded
		end
		reg._LOADED = nil
		setmetatable(reg, {
			__index = function(_, k) mm_log[#mm_log+1] = "R_idx:" .. k; if k == "_LOADED" then return mm_loaded end end,
		})
		setmetatable(_G, {
			__newindex = function(t, k, v) mm_log[#mm_log+1] = "G_new:" .. k; rawset(t, k, v) end,
		})
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequireLib("mmmod", func(st *State, _ []Value) ([]Value, error) {
		v, err := st.NewString("ok")
		return []Value{v}, err
	}, true); err != nil {
		t.Fatalf("RequireLib with metamethods: %v", err)
	}
	if _, err := s.DoString(`
		_restore_mm()
		assert(mmmod == "ok")
		assert(table.concat(mm_log, ",") == "R_idx:_LOADED,L_idx:mmmod,L_new:mmmod,G_new:mmmod", table.concat(mm_log, ","))
	`); err != nil {
		t.Fatalf("RequireLib metamethod log failed: %v", err)
	}

	// Unprotected metamethod error inside RequireLib unwinds and closes pending <close> vars.
	if _, err := s.DoString(`
		tbc_closed = false
		setmetatable(_G, {
			__newindex = function()
				local _ <close> = setmetatable({}, { __close = function() tbc_closed = true end })
				error("newindex_fail")
			end,
		})
	`); err != nil {
		t.Fatal(err)
	}
	_, err = s.RequireLib("err_tbc", func(st *State, _ []Value) ([]Value, error) {
		return []Value{Int(1)}, nil
	}, true)
	if err == nil || !strings.Contains(err.Error(), "newindex_fail") {
		t.Fatalf("RequireLib metamethod error = %v, want newindex_fail", err)
	}
	if _, err := s.DoString(`setmetatable(_G, nil); assert(tbc_closed == true)`); err != nil {
		t.Fatalf("RequireLib TBC cleanup failed: %v", err)
	}

	if _, err := s.RequireLib("bad", nil, false); err == nil {
		t.Fatalf("expected error for nil RequireLib loader")
	}

	// Closed state returns ErrStateClosed.
	s2 := mustNew(t, WithLibs(LibNone))
	s2.Close()
	if _, err := s2.RequireLib("x", func(*State, []Value) ([]Value, error) { return nil, nil }, false); !errors.Is(err, ErrStateClosed) {
		t.Fatalf("RequireLib on closed state = %v, want ErrStateClosed", err)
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

	tmpl, err := NewTemplate(func(s *State) error {
		// Eagerly load a custom host module whose functions dynamically resolve the calling
		// cloned State rather than capturing the bootstrap State.
		if _, err := s.RequireLib("host", func(st *State, args []Value) ([]Value, error) {
			mod, err := st.NewTable(0, 4)
			if err != nil {
				return nil, err
			}
			workerIDFunc, err := st.NewFunc1("host.worker_id", func(cur *State, _ []Value) (Value, error) {
				return cur.GetGlobal("worker_id")
			})
			if err != nil {
				return nil, err
			}
			_ = mod.SetString("worker_id", workerIDFunc)
			tagValue, err := st.NewString(longConst)
			if err != nil {
				return nil, err
			}
			_ = mod.SetString("tag", tagValue)
			return []Value{mod.Value()}, nil
		}, true); err != nil {
			return err
		}

		// Register both multi-return and zero-alloc single-return Go globals in the template.
		if err := s.RegisterFunc("echo_worker", func(cur *State, args []Value) ([]Value, error) {
			workerID, err := cur.GetGlobal("worker_id")
			if err != nil {
				return nil, err
			}
			id, _ := cur.ToString(workerID)
			n, _ := args[0].ToInt()
			idValue, err := cur.NewString(id)
			if err != nil {
				return nil, err
			}
			return []Value{idValue, Int(n * 10)}, nil
		}); err != nil {
			return err
		}
		if err := s.RegisterFunc1("bump", func(cur *State, args []Value) (Value, error) {
			counter, err := cur.GetGlobal("counter")
			if err != nil {
				return Nil(), err
			}
			curCount := counter.Int() + 1
			if err := cur.SetGlobal("counter", Int(curCount)); err != nil {
				return Nil(), err
			}
			return Int(curCount), nil
		}); err != nil {
			return err
		}

		// Register a userdata metatable with a __gc finalizer and store one instance per State.
		mt, created, err := s.NewMetatable("worker_guard")
		if err != nil || !created {
			t.Fatalf("NewMetatable = (%v, %v, %v)", mt, created, err)
		}
		finalizer, err := s.NewFunc1("worker_guard.__gc", func(cur *State, args []Value) (Value, error) {
			// Verify cur is the cloned State with its own worker_id intact during Close().
			workerID, err := cur.GetGlobal("worker_id")
			if err != nil {
				return Nil(), err
			}
			if workerID.IsString() {
				finalized.Add(1)
			}
			return Nil(), nil
		})
		if err != nil {
			return err
		}
		_ = mt.SetString("__gc", finalizer)
		guardUD, err := s.NewUserdataWithMeta("guard-payload", mt)
		if err != nil {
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
		WithLibs(LibSafe|LibPackageSafe),
		WithFS(vfs),
		WithPreload("lazy_service", func(cur *State, args []Value) ([]Value, error) {
			tbl, err := cur.NewTable(0, 2)
			if err != nil {
				return nil, err
			}
			workerID, err := cur.GetGlobal("worker_id")
			if err != nil {
				return nil, err
			}
			_ = tbl.SetString("who", workerID)
			return []Value{tbl.Value()}, nil
		}),
	)
	if err != nil {
		t.Fatalf("NewTemplate failed: %v", err)
	}

	probe := mustNewTemplateState(t, tmpl)
	cloneBase := probe.MemoryUsage()
	probe.Close()
	finalized.Store(0)

	const goroutines = 12
	const statesPerG = 6
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines*statesPerG)

	for g := range goroutines {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			if _, err := tmpl.NewState(WithMemoryLimit(cloneBase - 1)); err == nil {
				errCh <- fmt.Errorf("worker %d: expected OOM at cloneBase-1", gid)
				return
			} else if kind, ok := ErrorKindOf(err); !ok || kind != ErrorMemory {
				errCh <- fmt.Errorf("worker %d: cloneBase-1 err = %v, want ErrorMemory", gid, err)
				return
			}
			for i := range statesPerG {
				var opts []Option
				opts = append(opts, WithMemoryLimit(4<<20))
				if (gid+i)%2 == 1 {
					opts = append(opts, WithJIT())
				}
				s, err := tmpl.NewState(opts...)
				if err != nil {
					errCh <- err
					return
				}
				wid := strings.Join([]string{"w", string(rune('A' + gid)), string(rune('0' + i))}, "-")
				workerID, err := s.NewString(wid)
				if err != nil {
					s.Close()
					errCh <- err
					return
				}
				if err := s.SetGlobal("worker_id", workerID); err != nil {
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
					return util.combine(worker_id, sum), host.tag, function() error("tmpl-boom", 0) end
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
				if len(res) != 3 || got0 != want || got1 != longConst {
					s.Close()
					errCh <- errors.New("unexpected cloned state output: " + got0)
					return
				}
				if _, err := s.CallProtected1WithHandler(res[2], func(st *State, v Value) (Value, error) {
					return st.NewString(wid + ":" + st.FormatValue(v))
				}); err == nil || err.Error() != wid+":tmpl-boom" {
					s.Close()
					errCh <- errors.New("template handler failed for " + wid)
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
}

func TestNewTemplateErrorPaths(t *testing.T) {
	t.Run("SetupError", func(t *testing.T) {
		want := errors.New("boom")
		if _, err := NewTemplate(func(s *State) error { return want }); !errors.Is(err, want) {
			t.Fatalf("NewTemplate setup error = %v, want %v", err, want)
		}
	})

	t.Run("LeakedOpenFile", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "leak.txt")
		_, err := NewTemplate(func(s *State) error {
			pathValue, err := s.NewString(f)
			if err != nil {
				return err
			}
			if err := s.SetGlobal("p", pathValue); err != nil {
				return err
			}
			_, err = s.DoString(`leaked = assert(io.open(p, "w"))`)
			return err
		}, WithLibs(LibBase|LibIO))
		if err == nil || !strings.Contains(err.Error(), "left 1 open file handle(s)") {
			t.Fatalf("expected 'left 1 open file handle(s)' error, got %v", err)
		}
	})

	t.Run("LeakedPin", func(t *testing.T) {
		_, err := NewTemplate(func(s *State) error {
			pinnedTable, err := s.NewTable(0, 0)
			if err != nil {
				return err
			}
			if _, err := s.Pin(pinnedTable.Value()); err != nil {
				return err
			}
			return nil
		}, WithLibs(LibSafe))
		if err == nil || !strings.Contains(err.Error(), "left 1 pinned Handle(s)") {
			t.Fatalf("expected 'left 1 pinned Handle(s)' error, got %v", err)
		}
	})

	t.Run("ActiveDebugHook", func(t *testing.T) {
		_, err := NewTemplate(func(s *State) error {
			_, err := s.DoString(`debug.sethook(function() end, "l")`)
			return err
		}, WithLibs(LibBase|LibDebug))
		if err == nil || !strings.Contains(err.Error(), "hook") {
			t.Fatalf("expected active hook error, got %v", err)
		}
	})
}

func TestPreloadLibsAndTemplate(t *testing.T) {
	// Mirror luaL_openselectedlibs(L, LibBase|LibPackageSafe, LibMath|LibTable|LibString|LibIO).
	tmpl, err := NewTemplate(nil,
		WithLibs(LibBase|LibPackageSafe),
		WithPreloadLibs(LibMath|LibTable|LibString|LibIO),
	)
	if err != nil {
		t.Fatalf("NewTemplate with PreloadLibs failed: %v", err)
	}

	s := mustNewTemplateState(t, tmpl)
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
	if len(res) != 3 || res[0].Int() != 7 || mustStr(t, s, res[1]) != "a-b" || res[2].Int() != 5 {
		t.Fatalf("PreloadLibs unexpected results: %v", res)
	}

	// Opening LibMath after lazy require("math") promotes the already-loaded table into _G.math.
	if err := s.OpenLibs(LibMath); err != nil {
		t.Fatalf("OpenLibs(LibMath) after preload failed: %v", err)
	}
	if _, err := s.DoString(`assert(math == package.loaded.math and math.floor(3.5) == 3)`); err != nil {
		t.Fatalf("promoting preloaded math into _G failed: %v", err)
	}

	// Explicit WithPreload overrides WithPreloadLibs for the same module name, and already-opened
	// libs in WithLibs are skipped by WithPreloadLibs.
	s2 := mustNew(t,
		WithLibs(LibBase|LibPackageSafe|LibMath),
		WithPreloadLibs(LibMath|LibUTF8),
		WithPreload("utf8", func(st *State, _ []Value) ([]Value, error) {
			tbl, err := st.NewTable(0, 1)
			if err != nil {
				return nil, err
			}
			_ = tbl.SetString("custom", Bool(true))
			return []Value{tbl.Value()}, nil
		}),
	)
	defer s2.Close()
	if _, err := s2.DoString(`
		assert(package.preload.math == nil, "already-opened math must not be placed in preload")
		assert(require("utf8").custom == true, "explicit WithPreload must override WithPreloadLibs")
		plog = {}
		setmetatable(package.preload, { __newindex = function(t, k, v) plog[#plog+1] = k; rawset(t, k, v) end })
	`); err != nil {
		t.Fatalf("WithPreloadLibs precedence check failed: %v", err)
	}
	// Direct PreloadLibs and Preload restore deleted entries even for already-opened libs
	// and honor package.preload.__newindex.
	if err := s2.PreloadLibs(LibBase | LibMath); err != nil {
		t.Fatalf("PreloadLibs restore: %v", err)
	}
	if err := s2.Preload("custom_mm", func(*State, []Value) ([]Value, error) {
		return []Value{Int(7)}, nil
	}); err != nil {
		t.Fatalf("Preload with __newindex: %v", err)
	}
	if _, err := s2.DoString(`
		setmetatable(package.preload, nil)
		assert(type(package.preload._G) == "function" and type(package.preload.math) == "function")
		assert(plog[1] == "_G" and plog[2] == "math" and plog[3] == "custom_mm")
		assert(require("custom_mm") == 7)
		package.loaded._G = nil
		print = nil
		assert(require("_G") == _G and type(print) == "function")
	`); err != nil {
		t.Fatalf("PreloadLibs restore verification failed: %v", err)
	}

	// Closed state returns ErrStateClosed.
	s3 := mustNew(t, WithLibs(LibNone))
	s3.Close()
	if err := s3.PreloadLibs(LibMath); !errors.Is(err, ErrStateClosed) {
		t.Fatalf("PreloadLibs on closed State = %v, want ErrStateClosed", err)
	}
}

func TestHostAuxHelpersGlobalsRegistryTracebackMeta(t *testing.T) {
	s := mustNew(t, WithLibs(LibNone))
	defer s.Close()

	// Globals() works even on LibNone where _G global entry does not exist.
	g := s.Globals()
	if g == nil {
		t.Fatalf("Globals() returned nil")
	}
	if err := g.SetString("magic", Int(123)); err != nil {
		t.Fatalf("Globals().SetString failed: %v", err)
	}
	magic, err := s.GetGlobal("magic")
	if err != nil {
		t.Fatal(err)
	}
	if got := magic.Int(); got != 123 {
		t.Fatalf("GetGlobal(magic) = %d, want 123", got)
	}

	// Registry() exposes LUA_REGISTRYINDEX directly.
	reg := s.Registry()
	if reg == nil {
		t.Fatalf("Registry() returned nil")
	}
	secretValue, err := s.NewString("token-xyz")
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.SetString("host_secret", secretValue); err != nil {
		t.Fatalf("Registry().SetString failed: %v", err)
	}
	if got, ok := s.ToString(reg.GetString("host_secret")); !ok || got != "token-xyz" {
		t.Fatalf("Registry().GetString = (%q, %v), want (token-xyz, true)", got, ok)
	}

	if err := s.OpenLibs(LibSafe); err != nil {
		t.Fatalf("OpenLibs(LibSafe): %v", err)
	}

	// GetMetafield & CallMeta (luaL_getmetafield / luaL_callmeta).
	tbl, err := s.NewTable(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	_ = tbl.SetString("v", Int(21))
	mt, err := s.NewTable(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	doubleFunc, err := s.NewFunc1("double", func(cur *State, args []Value) (Value, error) {
		return Int(cur.TableOf(args[0]).GetString("v").Int() * 2), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = mt.SetString("__double", doubleFunc)
	if err := tbl.SetMetatable(mt); err != nil {
		t.Fatalf("SetMetatable: %v", err)
	}
	if mf := s.GetMetafield(tbl.Value(), "__double"); !mf.IsFunction() {
		t.Fatalf("GetMetafield(__double) = %v, want function", mf)
	}
	if mf := s.GetMetafield(tbl.Value(), "__missing"); !mf.IsNil() {
		t.Fatalf("GetMetafield(__missing) = %v, want nil", mf)
	}
	res, ok, err := s.CallMeta(tbl.Value(), "__double")
	if err != nil || !ok || res.Int() != 42 {
		t.Fatalf("CallMeta(__double) = (%v, %v, %v), want (42, true, nil)", res, ok, err)
	}
	if res, ok, err := s.CallMeta(tbl.Value(), "__missing"); err != nil || ok || !res.IsNil() {
		t.Fatalf("CallMeta(__missing) = (%v, %v, %v), want (nil, false, nil)", res, ok, err)
	}

	// Traceback on active State (inside Go callback) and on a suspended coroutine Thread.
	var activeTB string
	if err := s.RegisterFunc1("capture_tb", func(cur *State, _ []Value) (Value, error) {
		var err error
		activeTB, err = cur.Traceback(nil, "from-go", 0)
		if err != nil {
			return Nil(), err
		}
		tracebackValue, err := cur.NewString(activeTB)
		if err != nil {
			return Nil(), err
		}
		return tracebackValue, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DoStringNamed("=tb_active.lua", `
		local function inner() local v = capture_tb(); return v end
		local function outer() local v = inner(); return v end
		outer()
	`); err != nil {
		t.Fatalf("active Traceback script failed: %v", err)
	}
	if !strings.Contains(activeTB, "from-go\nstack traceback:") || !strings.Contains(activeTB, "inner") || !strings.Contains(activeTB, "outer") {
		t.Fatalf("unexpected active Traceback:\n%s", activeTB)
	}

	coChunk, err := Compile("=tb_coro.lua", `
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
	_, yielded, err := th.Resume()
	if err != nil || !yielded {
		t.Fatalf("Resume = (yielded=%v, err=%v)", yielded, err)
	}
	coTB, err := s.Traceback(th, "coro-paused", 0)
	if err != nil || !strings.Contains(coTB, "coro-paused\nstack traceback:") || !strings.Contains(coTB, "leaf") || !strings.Contains(coTB, "branch") {
		t.Fatalf("unexpected coroutine Traceback (err=%v):\n%s", err, coTB)
	}

	// Cross-State Thread rejected cleanly; closed State helpers return nil/empty/ErrStateClosed.
	other := mustNew(t, WithLibs(LibSafe))
	defer other.Close()
	if got, err := other.Traceback(th, "wrong-state", 0); err == nil || got != "" {
		t.Fatalf("cross-state Traceback = (%q, %v), want empty + error", got, err)
	}
	closed := mustNew(t, WithLibs(LibNone))
	closed.Close()
	if closed.Globals() != nil || closed.Registry() != nil || !closed.GetMetafield(Nil(), "__index").IsNil() {
		t.Fatalf("closed State aux helpers must return zero values")
	}
	if got, err := closed.Traceback(nil, "x", 0); !errors.Is(err, ErrStateClosed) || got != "" {
		t.Fatalf("closed State Traceback = (%q, %v), want ErrStateClosed", got, err)
	}
	if _, _, err := closed.CallMeta(Nil(), "__index"); !errors.Is(err, ErrStateClosed) {
		t.Fatalf("CallMeta on closed State = %v, want ErrStateClosed", err)
	}
}

func TestCodexRound1TemplateAndLibsRegressions(t *testing.T) {
	t.Run("SuspendedCoroutineOpenUpvalues", func(t *testing.T) {
		tmpl, err := NewTemplate(func(s *State) error {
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
		}, WithLibs(LibSafe))
		if err != nil {
			t.Fatalf("NewTemplate with suspended coroutine failed: %v", err)
		}

		// Drop coroutine reference, force full GC (which must close the open upvalue via twups),
		// and verify the surviving closures still read/mutate their isolated captured local.
		s1 := mustNewTemplateState(t, tmpl)
		defer s1.Close()
		s2 := mustNewTemplateState(t, tmpl)
		defer s2.Close()

		res1, err := s1.DoString(`
			co = nil
			collectgarbage("collect")
			collectgarbage("collect")
			assert(getter() == 12345)
			setter(99999)
			return getter()
		`)
		if err != nil || len(res1) != 1 || res1[0].Int() != 99999 {
			t.Fatalf("clone s1 upvalue closure after GC failed: res=%v err=%v", res1, err)
		}

		res2, err := s2.DoString(`
			local ok, finalVal = coroutine.resume(co)
			assert(ok and finalVal == 12345)
			return getter()
		`)
		if err != nil || len(res2) != 1 || res2[0].Int() != 12345 {
			t.Fatalf("clone s2 isolated coroutine failed: res=%v err=%v", res2, err)
		}
	})

	t.Run("DebugCanonicalBuiltinsInNewTemplate", func(t *testing.T) {
		// Warm default stdlib template first so debug builtins are already registered once.
		warm := mustNew(t)
		warm.Close()

		tmpl, err := NewTemplate(nil, WithLibs(LibBase|LibDebug))
		if err != nil {
			t.Fatalf("NewTemplate(LibBase|LibDebug) failed: %v", err)
		}
		s := mustNewTemplateState(t, tmpl)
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
		if len(res) != 3 || mustStr(t, s, res[0]) != "x" || res[1].Int() != 42 || mustStr(t, s, res[2]) != "probe" {
			t.Fatalf("debug canonical builtin mismatch: got (%v, %v, %v), want (x, 42, probe)", res[0], res[1], res[2])
		}
	})

	t.Run("OpenLibsMemoryLimitRetry", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mask   LibMask
			verify string
		}{
			{"LibMath", LibMath, `assert(math.floor(3.9) == 3 and math.pi > 3)`},
			{"LibTable", LibTable, `assert(table.concat({"a", "b"}, ":") == "a:b")`},
			{"LibString", LibString, `assert(string.upper("ok") == "OK" and ("hi"):len() == 2)`},
			{"LibUTF8", LibUTF8, `assert(utf8.len("你好") == 2)`},
			{"LibCoroutine", LibCoroutine, `assert(type(coroutine.create) == "function")`},
			{"LibDebug", LibDebug, `assert(type(debug.getinfo) == "function" and type(debug.sethook) == "function" and debug.getregistry()._HOOKKEY == nil); debug.sethook(function() end, "c"); assert(type(debug.getregistry()._HOOKKEY) == "table"); debug.sethook()`},
			{"LibIO", LibIO, `assert(type(io.type) == "function" and io.stdin ~= nil)`},
			{"LibOS", LibOS, `assert(type(os.clock) == "function")`},
			{"LibPackageSafe", LibPackageSafe, `assert(type(require) == "function" and type(package.preload) == "table")`},
			{"LibPackage", LibPackage, `assert(type(require) == "function" and type(package.searchpath) == "function" and #package.searchers == 4)`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				headrooms := []int64{1, 128, 512, 1536}
				if tc.mask == LibIO {
					headrooms = append(headrooms, 8192, 9216)
				} else if tc.mask == LibPackage {
					headrooms = append(headrooms, 5936)
				}
				for _, headroom := range headrooms {
					s := mustNew(t, WithLibs(LibBase))
					s.CollectGarbage()
					s.SetMemoryLimit(s.MemoryUsage() + headroom)
					err := s.OpenLibs(tc.mask)
					s.SetMemoryLimit(0)
					if headroom == 1 && err == nil {
						s.Close()
						t.Fatalf("expected memory error for OpenLibs(%s) at headroom=1", tc.name)
					}
					if err != nil {
						// Failed init must be safe to GC without retrying first (e.g. no dangling IO __gc)
						// and must not cache package in _LOADED without publishing require.
						s.CollectGarbage()
						if tc.mask == LibPackage {
							if loaded := s.Registry().GetString("_LOADED"); loaded.IsTable() && !s.TableOf(loaded).GetString("package").IsNil() {
								s.Close()
								t.Fatalf("failed OpenLibs(LibPackage) (headroom=%d) cached _LOADED.package without require", headroom)
							}
						}
					}

					// Disabling the memory limit and retrying OpenLibs must always yield a complete library.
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
		tmpl, err := NewTemplate(func(s *State) error {
			setupPath, err := s.NewString(f)
			if err != nil {
				return err
			}
			if err := s.SetGlobal("setup_path", setupPath); err != nil {
				return err
			}
			_, err = s.DoString(`
				local fh = assert(io.open(setup_path, "w"))
				assert(fh:write("initialized"))
				assert(fh:close())
				setup_done = true
			`)
			return err
		}, WithLibs(LibBase|LibIO))
		if err != nil {
			t.Fatalf("NewTemplate rejected setup that properly closed its file: %v", err)
		}
		s := mustNewTemplateState(t, tmpl)
		defer s.Close()
		setupDone, err := s.GetGlobal("setup_done")
		if err != nil {
			t.Fatal(err)
		}
		if !setupDone.IsTrue() {
			t.Fatalf("setup_done global missing in cloned State")
		}
	})
}

func TestCodexRound2TemplateAndLibsRegressions(t *testing.T) {
	t.Run("GMatchIteratorIsolatedAcrossClones", func(t *testing.T) {
		tmpl, err := NewTemplate(func(s *State) error {
			_, err := s.DoString(`iter = string.gmatch("abc", ".")`)
			return err
		}, WithLibs(LibSafe))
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
				s, err := tmpl.NewState()
				if err != nil {
					errCh <- err
					return
				}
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
	})

	t.Run("TemplateSetupOpenLibsStringUnderTightMemLimit", func(t *testing.T) {
		// Exact Codex Round 2 repro: opening LibString inside NewTemplate setup under a tight
		// memory limit must keep strTbl rooted across strMeta allocation so ("abc"):upper() works.
		for _, headroom := range []int64{1024, 2048, 2688, 3072, 4096, 8192} {
			tmpl, err := NewTemplate(func(s *State) error {
				s.SetMemoryLimit(s.MemoryUsage() + headroom)
				return s.OpenLibs(LibString)
			}, WithLibs(LibNone))
			if err != nil {
				continue // OOM cleanly rejected during setup is fine
			}
			s := mustNewTemplateState(t, tmpl)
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

	t.Run("TemplatePreallocatedTableMemoryAccounting", func(t *testing.T) {
		// Table created with large sequence capacity in setup allocates its real backing array
		// upfront (no deferred reservation mixed into Used/extraMemBytes), so cloned States
		// carry the exact occupied Arena usage and honor a lowered memLimit.
		const bigSeq = 1 << 20 // 16 MiB array backing
		tmpl, err := NewTemplate(func(s *State) error {
			tbl, err := s.NewTable(bigSeq, 0)
			if err != nil {
				return err
			}
			return s.SetGlobal("big", tbl.Value())
		}, WithLibs(LibSafe))
		if err != nil {
			t.Fatalf("NewTemplate with pre-sized table failed: %v", err)
		}

		s := mustNewTemplateState(t, tmpl)
		defer s.Close()
		st := s.MemoryStats()
		if st.Reserved != 0 || st.Used() < bigSeq*16 || s.MemoryUsage() != st.Used() {
			t.Fatalf("cloned State stats = %+v usage=%d, want Reserved=0 and Used >= %d", st, s.MemoryUsage(), bigSeq*16)
		}
		if _, err := tmpl.NewState(WithMemoryLimit(st.Used() - 1)); err == nil {
			t.Fatalf("Template.NewState(Used-1) succeeded, want ErrorMemory")
		} else {
			assertErrMemory(t, err, "Template.NewState(Used-1)")
		}
		// Writing into preallocated sequence slots succeeds in place with zero extra allocation,
		// while lowering the limit rejects new allocations such as compiling a chunk.
		bigVal, err := s.GetGlobal("big")
		if err != nil {
			t.Fatalf("GetGlobal(big): %v", err)
		}
		big := s.TableOf(bigVal)
		if err := big.SetInt(1, Int(1)); err != nil {
			t.Fatalf("in-place write to preallocated slot failed: %v", err)
		}
		if s.MemoryUsage() != st.Used() {
			t.Fatalf("in-place write changed MemoryUsage: %d -> %d", st.Used(), s.MemoryUsage())
		}
		s.SetMemoryLimit(64 << 10)
		if _, err := s.DoString(`big[2] = 2`); err == nil {
			t.Fatalf("expected memory limit error above lowered cap, got nil (stats=%+v)", s.MemoryStats())
		}
	})
}

func TestCodexRound3TemplateAndLibsRegressions(t *testing.T) {
	t.Run("OpenedLibsCachedInLoadedBeforePackageAndGlobalClear", func(t *testing.T) {
		s := mustNew(t, WithLibs(LibBase|LibMath))
		defer s.Close()

		origMath, err := s.GetGlobal("math")
		if err != nil {
			t.Fatal(err)
		}
		if !origMath.IsTable() {
			t.Fatalf("expected math table")
		}

		// RequireLib("math", ...) must return the already-opened math table without invoking loader.
		called := false
		got, err := s.RequireLib("math", func(*State, []Value) ([]Value, error) {
			called = true
			return []Value{Int(999)}, nil
		}, false)
		if err != nil || called || got != origMath {
			t.Fatalf("RequireLib(math) = (got==orig:%v, called:%v, err:%v), want (true, false, nil)", got == origMath, called, err)
		}

		// Clearing _G.math BEFORE opening LibPackageSafe must still preserve require("math").
		if err := s.SetGlobal("math", Nil()); err != nil {
			t.Fatal(err)
		}
		if err := s.OpenLibs(LibPackageSafe); err != nil {
			t.Fatalf("OpenLibs(LibPackageSafe) failed: %v", err)
		}
		res, err := s.DoString(`
			assert(math == nil)
			local m = require("math")
			return m.floor(9.8)
		`)
		if err != nil || len(res) != 1 || res[0].Int() != 9 {
			t.Fatalf("require('math') after clearing global failed: res=%v err=%v", res, err)
		}
	})

	t.Run("TemplatePreservesDefaultIOStreams", func(t *testing.T) {
		tmpl, err := NewTemplate(func(s *State) error {
			_, err := s.DoString(`
				io.output(io.stderr)
				io.input(io.stdout)
			`)
			return err
		}, WithLibs(LibBase|LibIO))
		if err != nil {
			t.Fatalf("NewTemplate configuring default IO streams failed: %v", err)
		}

		s := mustNewTemplateState(t, tmpl)
		defer s.Close()
		res, err := s.DoString(`
			return io.output() == io.stderr, io.input() == io.stdout, io.type(io.output()), io.type(io.input())
		`)
		if err != nil {
			t.Fatalf("checking cloned default IO streams failed: %v", err)
		}
		if len(res) != 4 || !res[0].IsTrue() || !res[1].IsTrue() || mustStr(t, s, res[2]) != "file" || mustStr(t, s, res[3]) != "file" {
			t.Fatalf("cloned default IO streams mismatch: %v", res)
		}
	})
}

func TestCodexRound4TemplateAndLibsRegressions(t *testing.T) {
	t.Run("CollectedStdFilesDoNotAliasRecycledHostUserdata", func(t *testing.T) {
		type hostPayload struct{ label string }
		want := &hostPayload{label: "host-resource"}

		tmpl, err := NewTemplate(func(s *State) error {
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
				ud, err := s.NewUserdataWithMeta(want, mt)
				if err != nil {
					return err
				}
				if err := s.SetGlobal("res_"+string(rune('0'+i)), ud); err != nil {
					return err
				}
			}
			return nil
		}, WithLibs(LibBase|LibIO))
		if err != nil {
			t.Fatalf("NewTemplate after collecting std files failed: %v", err)
		}

		s := mustNewTemplateState(t, tmpl)
		defer s.Close()
		for i := range 4 {
			name := "res_" + string(rune('0'+i))
			userdata, err := s.GetGlobal(name)
			if err != nil {
				t.Fatal(err)
			}
			hp, ok, err := s.TestUserdata[*hostPayload](userdata, "host_res")
			if err != nil || !ok {
				t.Fatalf("TestUserdata(%s) failed: ok=%v err=%v", name, ok, err)
			}
			if hp != want {
				t.Fatalf("cloned %s payload corrupted: got %v, want %v", name, hp, want)
			}
		}
	})
}

func TestCodexRound5TemplateAndLibsRegressions(t *testing.T) {
	t.Run("ReloadedIOLibPreservesAllSurvivingStdFileWrappers", func(t *testing.T) {
		tmpl, err := NewTemplate(func(s *State) error {
			_, err := s.DoString(`
				oldio = require("io")
				package.loaded.io = nil
				newio = require("io")
			`)
			return err
		}, WithLibs(LibBase|LibPackageSafe), WithPreloadLibs(LibIO))
		if err != nil {
			t.Fatalf("NewTemplate reloading lazy io failed: %v", err)
		}

		s := mustNewTemplateState(t, tmpl)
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
		tmpl, err := NewTemplate(func(s *State) error {
			subjectValue, err := s.NewString(strings.Repeat("ab", size/2))
			if err != nil {
				return err
			}
			if err := s.SetGlobal("big_s", subjectValue); err != nil {
				return err
			}
			_, err = s.DoString(`
				iter = string.gmatch(big_s, ".")
				big_s = nil
			`)
			return err
		}, WithLibs(LibSafe))
		if err != nil {
			t.Fatalf("NewTemplate with large gmatch failed: %v", err)
		}

		// Cloning multiple States must share the detached immutable subject text without
		// copying 2 MiB per clone (verified via testing.AllocsPerRun <= 128 KiB/clone).
		s1 := mustNewTemplateState(t, tmpl)
		s2 := mustNewTemplateState(t, tmpl)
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
				st, err := tmpl.NewState()
				if err != nil {
					b.Fatal(err)
				}
				st.Close()
			}
		})
		totalBytes = uint64(res.AllocedBytesPerOp())
		if totalBytes >= size/2 {
			t.Fatalf("Template.NewState allocated %d B/op for %d B gmatch subject; expected shared immutable text", totalBytes, size)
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
		tmpl, err := NewTemplate(func(s *State) error {
			_, err := s.DoString(`env_val = require("envmod").v`)
			return err
		})
		if err != nil {
			t.Fatalf("NewTemplate setup with LUA_PATH_5_5 failed: %v", err)
		}
		s := mustNewTemplateState(t, tmpl)
		defer s.Close()
		envValue, err := s.GetGlobal("env_val")
		if err != nil {
			t.Fatal(err)
		}
		if got := envValue.Int(); got != 123 {
			t.Fatalf("env_val = %d, want 123", got)
		}

		// Opening LibPackage dynamically inside setup also honors LUA_PATH_5_5.
		tmplDyn, err := NewTemplate(func(s *State) error {
			if err := s.OpenLibs(LibPackage); err != nil {
				return err
			}
			_, err := s.DoString(`env_val = require("envmod").v`)
			return err
		}, WithLibs(LibBase))
		if err != nil {
			t.Fatalf("NewTemplate dynamic OpenLibs(LibPackage) with LUA_PATH_5_5 failed: %v", err)
		}
		sd := mustNewTemplateState(t, tmplDyn)
		defer sd.Close()
		envValue, err = sd.GetGlobal("env_val")
		if err != nil {
			t.Fatal(err)
		}
		if got := envValue.Int(); got != 123 {
			t.Fatalf("dynamic env_val = %d, want 123", got)
		}

		// WithNoEnv suppresses LUA_PATH_5_5 both during setup and in clones.
		if _, err := NewTemplate(func(s *State) error {
			_, err := s.DoString(`require("envmod")`)
			return err
		}, WithNoEnv()); err == nil {
			t.Fatalf("expected WithNoEnv template setup to ignore LUA_PATH_5_5")
		}
	})

	t.Run("TemplateSetupMemoryLimitCountsBootstrapStrings", func(t *testing.T) {
		// Exact Codex Round 6 repro: cumulative bootstrap string allocations in setup
		// must count against WithMemoryLimit so 16 MiB of strings cannot bypass a 1 MiB cap.
		_, err := NewTemplate(func(s *State) error {
			_, err := s.DoString(`
				items = {}
				for i = 1, 64 do
					items[i] = string.rep(string.char(i), 256 * 1024)
				end
			`)
			return err
		}, WithLibs(LibSafe), WithMemoryLimit(1<<20))
		if err == nil || !strings.Contains(err.Error(), "not enough memory") {
			t.Fatalf("expected 'not enough memory' for 16 MiB strings under 1 MiB limit, got %v", err)
		}
	})
}

func assertErrMemory(t testing.TB, err error, ctx string) {
	t.Helper()
	if kind, ok := ErrorKindOf(err); !ok || kind != ErrorMemory {
		t.Fatalf("%s: err = %v (%v, %v), want ErrorMemory", ctx, err, kind, ok)
	}
}

func TestInitTemplateMemoryAndRegistrationErrors(t *testing.T) {
	for _, k := range []string{"LUA_PATH_5_5", "LUA_PATH", "LUA_CPATH_5_5", "LUA_CPATH"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	vfs := fstest.MapFS{"mod.lua": {Data: []byte("return 42")}}
	noop := func(*State, []Value) ([]Value, error) { return nil, nil }

	t.Run("NewBoundaryAndEnvBudget", func(t *testing.T) {
		probe := mustNew(t)
		base := probe.MemoryUsage()
		probe.Close()

		_, err := New(WithMemoryLimit(base - 1))
		assertErrMemory(t, err, "New(base-1)")
		exact, err := New(WithMemoryLimit(base))
		if err != nil {
			t.Fatalf("New(base=%d): %v", base, err)
		}
		if exact.MemoryUsage() != base {
			exact.Close()
			t.Fatalf("exact New usage=%d, want %d", exact.MemoryUsage(), base)
		}
		exact.Close()

		t.Setenv("LUA_PATH_5_5", strings.Repeat("/a/?.lua;", 8192)+";;")
		_, err = New(WithMemoryLimit(base + 4096))
		assertErrMemory(t, err, "New(oversized LUA_PATH_5_5 with ;;)")
		sNoEnv, err := New(WithNoEnv(), WithMemoryLimit(base+4096))
		if err != nil {
			t.Fatalf("New(WithNoEnv) failed: %v", err)
		}
		sNoEnv.Close()
	})

	t.Run("FinalizerCap", func(t *testing.T) {
		// __gc finalizers invoked during BuildTemplate's CollectFull must stay under WithMemoryLimit.
		finTmpl, err := NewTemplate(func(s *State) error {
			if err := s.RegisterFunc("build_big", func(cur *State, _ []Value) ([]Value, error) {
				tbl, err := cur.NewTable(65536, 0)
				if err != nil {
					return nil, err
				}
				return nil, cur.SetGlobal("big", tbl.Value())
			}); err != nil {
				return err
			}
			_, err := s.DoString(`collectgarbage("stop"); setmetatable({}, {__gc = build_big})`)
			return err
		}, WithLibs(LibBase), WithMemoryLimit(128<<10))
		if err != nil {
			t.Fatalf("NewTemplate(finalizer cap): %v", err)
		}
		fs := mustNewTemplateState(t, finTmpl)
		defer fs.Close()
		bigVal, err := fs.GetGlobal("big")
		if err != nil || !bigVal.IsNil() || fs.MemoryUsage() >= 128<<10 {
			t.Fatalf("finalizer bypassed template memLimit: big=%v err=%v usage=%d", bigVal, err, fs.MemoryUsage())
		}
	})

	t.Run("PartialCleanupSetupEscapeAndRawClose", func(t *testing.T) {
		tmpPath := filepath.Join(t.TempDir(), "partial.txt")
		var leakedFailed *State
		_, err := NewTemplate(func(s *State) error {
			leakedFailed = s
			pVal, err := s.NewString(tmpPath)
			if err != nil {
				return err
			}
			if err := s.SetGlobal("out_path", pVal); err != nil {
				return err
			}
			_, err = s.DoString(`f = assert(io.open(out_path, "w")); assert(f:write("flushed-on-oom")); return #string.rep("x", 1024 * 1024)`)
			return err
		}, WithLibs(LibBase|LibString|LibIO), WithMemoryLimit(512<<10))
		assertErrMemory(t, err, "NewTemplate partial OOM with open file")
		if data, rerr := os.ReadFile(tmpPath); rerr != nil || string(data) != "flushed-on-oom" {
			t.Fatalf("partial-init open file = (%q, %v)", string(data), rerr)
		}
		if _, err := leakedFailed.DoString("return 1"); !errors.Is(err, ErrStateClosed) {
			t.Fatalf("escaped failed setup State = %v, want ErrStateClosed", err)
		}

		var leakedOK *State
		var seen []*State
		tmpl, err := NewTemplate(func(st *State) error {
			leakedOK = st
			if err := st.SetGlobal("x", Int(1)); err != nil {
				return err
			}
			if err := st.RegisterFunc("fin", func(cur *State, _ []Value) ([]Value, error) {
				seen = append(seen, cur)
				return nil, nil
			}); err != nil {
				return err
			}
			_, err := st.DoString(`live1 = setmetatable({}, {__gc = fin}); live2 = setmetatable({}, {__gc = fin})`)
			return err
		}, WithLibs(LibBase|LibPackage))
		if err != nil {
			t.Fatalf("NewTemplate: %v", err)
		}
		if err := leakedOK.SetGlobal("x", Int(2)); !errors.Is(err, ErrStateClosed) {
			t.Fatalf("escaped succeeded setup State = %v, want ErrStateClosed", err)
		}
		s := mustNewTemplateState(t, tmpl)
		r := s.Raw()
		r.SetHost("other")
		r.Close()
		if len(seen) != 2 || seen[0] != s || seen[1] != s || s.Raw() != nil {
			t.Fatalf("SetHost+Raw().Close() saw %d states (match=%v, raw=%v)", len(seen), len(seen) == 2 && seen[0] == s && seen[1] == s, s.Raw() != nil)
		}
		if _, err := s.GetGlobal("x"); !errors.Is(err, ErrStateClosed) {
			t.Fatalf("State after SetHost+Raw().Close() = %v, want ErrStateClosed", err)
		}

		// Go __gc callbacks invoked when Template.NewState fails during env setup must reuse a
		// single root *State that detaches on Close.
		seen = nil
		t.Setenv("LUA_PATH_5_5", strings.Repeat("x", 81920))
		_, err = tmpl.NewState(WithMemoryLimit(65536))
		assertErrMemory(t, err, "Template.NewState env OOM with __gc")
		if len(seen) != 2 || seen[0] != seen[1] || seen[0].Raw() != nil {
			t.Fatalf("clone env-OOM __gc saw %d states (same=%v, raw=%v)", len(seen), len(seen) == 2 && seen[0] == seen[1], len(seen) > 0 && seen[0].Raw() != nil)
		}
		if _, err := seen[0].GetGlobal("x"); !errors.Is(err, ErrStateClosed) {
			t.Fatalf("leaked __gc State after failed clone = %v, want ErrStateClosed", err)
		}
		_ = os.Unsetenv("LUA_PATH_5_5")

		if _, err := NewTemplate(func(s *State) error { s.Close(); return nil }, WithLibs(LibNone)); !errors.Is(err, ErrStateClosed) {
			t.Fatalf("NewTemplate closing setup State = %v, want ErrStateClosed", err)
		}
		if _, err := (*Template)(nil).NewState(); err == nil {
			t.Fatalf("(*Template)(nil).NewState() succeeded, want error")
		}
	})

	t.Run("RegistrationErrors", func(t *testing.T) {
		closed := mustNew(t)
		closed.Close()
		if err := closed.AddFS(vfs); !errors.Is(err, ErrStateClosed) {
			t.Fatalf("closed.AddFS = %v, want ErrStateClosed", err)
		}
		if err := closed.AddSearcher("s", noop); !errors.Is(err, ErrStateClosed) {
			t.Fatalf("closed.AddSearcher = %v, want ErrStateClosed", err)
		}

		noPkg := mustNew(t, WithLibs(LibNone))
		beforeNoPkg := noPkg.Raw().ArenaStats()
		if noPkg.AddFS(vfs) == nil || noPkg.AddSearcher("s", noop) == nil {
			noPkg.Close()
			t.Fatalf("AddFS/AddSearcher without package succeeded")
		}
		if after := noPkg.Raw().ArenaStats(); after.GoRefsLive != beforeNoPkg.GoRefsLive || after.LiveObjects != beforeNoPkg.LiveObjects {
			noPkg.Close()
			t.Fatalf("failed AddFS/AddSearcher leaked objects: %+v -> %+v", beforeNoPkg, after)
		}
		noPkg.Close()

		if _, err := New(WithLibs(LibNone), WithFS(vfs)); err == nil {
			t.Fatalf("New(LibNone, WithFS) succeeded")
		}
		if _, err := New(WithFS(nil)); err == nil {
			t.Fatalf("New(WithFS(nil)) succeeded")
		}
		if _, err := NewTemplate(nil, WithLibs(LibNone), WithFS(vfs)); err == nil {
			t.Fatalf("NewTemplate(LibNone, WithFS) succeeded")
		}

		s := mustNew(t, WithLibs(LibBase|LibPackageSafe))
		if s.AddFS(nil) == nil || s.AddSearcher("nil", nil) == nil {
			s.Close()
			t.Fatalf("AddFS(nil)/AddSearcher(nil) succeeded")
		}
		if _, err := s.DoString(`package.searchers = "broken"`); err != nil {
			s.Close()
			t.Fatal(err)
		}
		beforeBroken := s.Raw().ArenaStats()
		if s.AddFS(vfs) == nil || s.AddSearcher("s", noop) == nil {
			s.Close()
			t.Fatalf("AddFS/AddSearcher on broken searchers succeeded")
		}
		if s.Raw().ArenaStats().GoRefsLive != beforeBroken.GoRefsLive {
			s.Close()
			t.Fatalf("broken searchers AddFS/AddSearcher leaked GoRefs")
		}
		s.Close()

		// Config option OOM propagation across New and Template.NewState.
		probe := mustNew(t, WithLibs(LibBase|LibPackageSafe))
		pBase := probe.MemoryUsage()
		probe.Close()
		_, err := New(WithLibs(LibBase|LibPackageSafe), WithPreloadLibs(LibMath|LibTable|LibString|LibIO), WithMemoryLimit(pBase+16))
		assertErrMemory(t, err, "New(WithPreloadLibs) OOM")
		_, err = New(WithLibs(LibBase|LibPackageSafe), WithPreload(strings.Repeat("m", 4096), noop), WithMemoryLimit(pBase+64))
		assertErrMemory(t, err, "New(WithPreload) OOM")
		_, err = New(WithLibs(LibBase|LibPackageSafe), WithFS(vfs), WithMemoryLimit(pBase+16))
		assertErrMemory(t, err, "New(WithFS) OOM")

		tmpl, err := NewTemplate(nil, WithLibs(LibBase|LibPackageSafe))
		if err != nil {
			t.Fatal(err)
		}
		tp := mustNewTemplateState(t, tmpl)
		tBase := tp.MemoryUsage()
		tp.Close()
		_, err = tmpl.NewState(WithLibs(LibAll), WithMemoryLimit(tBase+32))
		assertErrMemory(t, err, "Template.NewState(WithLibs) OOM")
		_, err = tmpl.NewState(WithFS(vfs), WithMemoryLimit(tBase+16))
		assertErrMemory(t, err, "Template.NewState(WithFS) OOM")
	})
}

func BenchmarkTemplateNewState(b *testing.B) {
	tmpl, err := NewTemplate(func(s *State) error {
		if _, err := s.RequireLib("svc", func(st *State, _ []Value) ([]Value, error) {
			t, err := st.NewTable(0, 2)
			if err != nil {
				return nil, err
			}
			pingFunc, err := st.NewFunc1("svc.ping", func(_ *State, _ []Value) (Value, error) {
				return Int(1), nil
			})
			if err != nil {
				return nil, err
			}
			_ = t.SetString("ping", pingFunc)
			return []Value{t.Value()}, nil
		}, true); err != nil {
			return err
		}
		_, err := s.DoString(`function add1(x) return x + 1 end`)
		return err
	}, WithLibs(LibSafe|LibPackageSafe))
	if err != nil {
		b.Fatalf("NewTemplate: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		s, err := tmpl.NewState()
		if err != nil {
			b.Fatal(err)
		}
		s.Close()
	}
}
