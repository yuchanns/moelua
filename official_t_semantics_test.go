package moelua_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yuchanns/moelua"
)

// TestOfficialLua55StringsWithBlackBoxTLib runs the UNMODIFIED PUC-Rio Lua 5.5.1
// third_party/lua/testes/strings.lua script with our pure black-box Go T library installed,
// unlocking both the 'pushfstring' and 'external strings' test sections.
func TestOfficialLua55StringsWithBlackBoxTLib(t *testing.T) {
	scriptPath := filepath.Join("third_party", "lua", "testes", "strings.lua")
	if _, err := os.Stat(scriptPath); err != nil {
		t.Skipf("official lua testes submodule not checked out (%s): %v", scriptPath, err)
	}

	var out bytes.Buffer
	s := moelua.New(moelua.WithOutput(&out))
	defer s.Close()

	// Disable portable-only skipping so strings.lua runs in full with T active.
	if err := s.SetGlobal("_port", moelua.Bool(true)); err != nil {
		t.Fatal(err)
	}
	stats, err := InstallTestLib(s)
	if err != nil {
		t.Fatalf("InstallTestLib: %v", err)
	}

	if _, err := s.DoFile(scriptPath); err != nil {
		t.Fatalf("strings.lua with T failed: %v\noutput:\n%s", err, out.String())
	}
	// Force GC before Close so all external strings created during strings.lua are released!
	if err := s.CollectGarbage(); err != nil {
		t.Fatal(err)
	}

	output := out.String()
	for _, want := range []string{"testing 'pushfstring'", "testing external strings", "OK"} {
		if !strings.Contains(output, want) {
			t.Fatalf("expected %q in strings.lua output, got:\n%s", want, output)
		}
	}
	if strings.Contains(output, "skipping") {
		t.Fatalf("strings.lua skipped a T-gated section:\n%s", output)
	}
	if stats.ExternCreated.Load() == 0 {
		t.Fatalf("expected T.externstr / T.externKstr to be exercised")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if stats.ExternReleased.Load() != stats.ExternCreated.Load() {
		t.Fatalf("external string leak: created=%d released=%d", stats.ExternCreated.Load(), stats.ExternReleased.Load())
	}
}

// TestOfficialTSemanticsBlackBox exercises PUC-Rio Lua 5.5.1 T-gated host semantics
// (corresponding to api.lua, memerr.lua, coroutine.lua, gc.lua, locals.lua, errors.lua,
// and events.lua) purely through package moelua and InstallTestLib.
func TestOfficialTSemanticsBlackBox(t *testing.T) {
	t.Run("APIAndEventsViaT", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		if _, err := InstallTestLib(s); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DoString(`
			-- T.newuserdata / T.udataval / T.pushuserdata
			local u = T.newuserdata(32, 2)
			assert(T.testC("rawlen 2; return 1", u) == 32)
			local addr = T.udataval(u)
			assert(addr ~= 0)
			local lud = T.pushuserdata(addr)
			assert(type(lud) == "userdata" and T.udataval(lud) == addr)

			-- T.ref / T.unref on registry
			local o1, o2 = {k=1}, {k=2}
			local r1 = T.ref(o1)
			local r2 = T.ref(o2)
			assert(r1 > 1 and r2 > 1 and r1 ~= r2)
			T.unref(r1)
			local r3 = T.ref({k=3})
			assert(r3 == r1)
			T.unref(r2)
			T.unref(r3)

			-- T.d2s / T.s2d IEEE-754 round-trip
			local raw = T.d2s(3.141592653589793)
			assert(#raw == 8 and T.s2d(raw) == 3.141592653589793)

			-- T.testC concat / len / compare / gettable / settable / rawequal
			local mt = {
				__index = function(_, k) return "idx:" .. k end,
				__len = function() return 123 end,
				__lt = function(a, b) return a.n < b.n end,
				__le = function(a, b) return a.n <= b.n end,
				__eq = function(a, b) return a.n == b.n end,
			}
			local a = setmetatable({n=5}, mt)
			local b = setmetatable({n=5}, mt)
			assert(T.testC("len 2; return 1", a) == 123)
			assert(T.testC("compare EQ 2 3; return 1", a, b) == true)
			assert(T.testC("compare LE 2 3; return 1", a, b) == true)
			assert(T.testC("rawequal 2 3; return 1", a, b) == false)
			assert(T.testC("pushstring foo; gettable 2; return 1", a) == "idx:foo")
			assert(T.testC("pushstring A; pushstring B; pushstring C; concat 3; return 1") == "ABC")

			-- Non-table gettable / settable on userdata with __index / __newindex
			local udStore = {}
			local uIdx = T.newuserdata(8, 0)
			debug.setmetatable(uIdx, {
				__index = function(_, k) return udStore[k] end,
				__newindex = function(_, k, v) udStore[k] = v end,
			})
			T.testC("pushstring key; pushint 77; settable 2; return 0", uIdx)
			assert(T.testC("pushstring key; gettable 2; return 1", uIdx) == 77)
		`); err != nil {
			t.Fatalf("APIAndEventsViaT failed: %v", err)
		}
	})

	t.Run("MemErrAllocationFailureSweep", func(t *testing.T) {
		// Mirrors PUC-Rio memerr.lua checkerr pattern using T.alloccount(n) across 0..N.
		s := moelua.New()
		defer s.Close()
		if _, err := InstallTestLib(s); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DoString(`
			local function workload()
				local t = {}
				for i = 1, 20 do
					t["entry_" .. i] = { i, string.rep("x", 60) }
				end
				return #t
			end
			local failed_once = false
			local succeeded = false
			for limit = 0, 200 do
				collectgarbage("collect")
				T.alloccount(limit)
				local ok, res = pcall(workload)
				T.alloccount(nil)
				if not ok then
					assert(tostring(res):find("not enough memory"), "unexpected err at limit=" .. limit .. ": " .. tostring(res))
					failed_once = true
				else
					succeeded = true
					break
				end
			end
			assert(failed_once and succeeded, "alloccount sweep must observe both OOM and recovery")
			assert(T.totalmem() > 0)
		`); err != nil {
			t.Fatalf("MemErrAllocationFailureSweep failed: %v", err)
		}
	})

	t.Run("CoroutineYieldHookAndCloseThread", func(t *testing.T) {
		// Mirrors coroutine.lua T.setyhook + T.closethread semantics.
		s := moelua.New()
		defer s.Close()
		if _, err := InstallTestLib(s); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DoString(`
			local closed = false
			local co = coroutine.create(function()
				local g <close> = setmetatable({}, { __close = function() closed = true end })
				T.setyhook("l")
				local x = 1
				local y = x + 2
				local z = y + 3
				T.setyhook(nil)
				return z
			end)
			local yields = 0
			while true do
				local ok, val = coroutine.resume(co)
				assert(ok, tostring(val))
				if coroutine.status(co) == "dead" then
					assert(val == 6, tostring(val))
					break
				end
				yields = yields + 1
				assert(yields < 50, "too many yields")
			end
			assert(yields >= 2 and closed)

			-- Suspended coroutine closed via T.closethread runs <close> and resets cleanly.
			local closed2 = false
			local co2 = coroutine.create(function()
				local g <close> = setmetatable({}, { __close = function() closed2 = true end })
				coroutine.yield("hold")
			end)
			local ok, tag = coroutine.resume(co2)
			assert(ok and tag == "hold")
			local okClose = T.closethread(co2)
			assert(okClose and closed2 and coroutine.status(co2) == "dead")
		`); err != nil {
			t.Fatalf("CoroutineYieldHookAndCloseThread failed: %v", err)
		}
	})

	t.Run("LocalsAndErrorsNativeToBeClosed", func(t *testing.T) {
		// Mirrors locals.lua / errors.lua T.testC toclose + closeslot + error semantics.
		s := moelua.New()
		defer s.Close()
		if _, err := InstallTestLib(s); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DoString(`
			local trace = {}
			local function res(name)
				return setmetatable({}, {
					__close = function(_, e)
						trace[#trace+1] = name .. ":" .. tostring(e)
					end
				})
			end

			-- Normal exit closes slot 3 via closeslot, then slot 2 on return.
			T.testC("toclose 2; toclose 3; closeslot 3; return 0", res("R1"), res("R2"))
			assert(table.concat(trace, ",") == "R2:nil,R1:nil", table.concat(trace, ","))

			-- Error unwind via T.testC error closes both in LIFO order with error value.
			trace = {}
			local ok, err = pcall(T.testC, "toclose 2; toclose 3; pushstring fail; error", res("E1"), res("E2"))
			assert(not ok and err == "fail")
			assert(table.concat(trace, ",") == "E2:fail,E1:fail", table.concat(trace, ","))
		`); err != nil {
			t.Fatalf("LocalsAndErrorsNativeToBeClosed failed: %v", err)
		}
	})

	t.Run("GCExternalStringsAndResurrection", func(t *testing.T) {
		// Mirrors gc.lua external string collection & finalizer resurrection ordering.
		s := moelua.New()
		defer s.Close()
		stats, err := InstallTestLib(s)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.DoString(`
			-- 1. Unreachable external string inside a weak-referenced box is collected immediately.
			local weak = setmetatable({}, { __mode = "v" })
			do
				local box = { data = T.externstr(string.rep("G", 128)) }
				weak[1] = box
			end
			collectgarbage("collect")
			assert(weak[1] == nil, "unreachable box holding external string should be collected")

			-- 2. Finalizer resurrection keeps an external string alive until second collection.
			resurrected = nil
			do
				local obj = setmetatable({ s = T.externstr(string.rep("R", 128)) }, {
					__gc = function(self) resurrected = self end,
				})
			end
			collectgarbage("collect")
			assert(resurrected ~= nil and #resurrected.s == 128)
		`); err != nil {
			t.Fatalf("GCExternalStringsAndResurrection first collection failed: %v", err)
		}
		if stats.ExternCreated.Load() != 2 || stats.ExternReleased.Load() != 1 {
			t.Fatalf("after first collection expected created=2 released=1 (resurrected kept alive), got created=%d released=%d",
				stats.ExternCreated.Load(), stats.ExternReleased.Load())
		}
		if _, err := s.DoString(`
			resurrected = nil
			collectgarbage("collect")
		`); err != nil {
			t.Fatalf("GCExternalStringsAndResurrection second collection failed: %v", err)
		}
		if stats.ExternReleased.Load() != 2 {
			t.Fatalf("after dropping resurrected object expected released=2 before Close, got %d",
				stats.ExternReleased.Load())
		}
	})
}
