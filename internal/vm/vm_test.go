package vm_test

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/yuchanns/moelua/internal/vm"
)

func runVMChunk(t *testing.T, src string) string {
	t.Helper()
	s := vm.NewTestState()
	defer s.Close()
	var buf bytes.Buffer
	s.SetOutput(&buf)
	cl, err := s.LoadChunk([]byte(src), "=test")
	if err != nil {
		t.Fatalf("LoadChunk failed: %v", err)
	}
	if _, err := s.Call(cl); err != nil {
		t.Fatalf("Call failed: %v", err)
	}
	return buf.String()
}

// TestDeletedCollectableHashKeyReclaimed verifies that deleting a collectable hash key
// drops its strong reference via a tombstone so Arena GC reclaims the deleted key graph
// without waiting for rehash, while preserving active pairs()/next() traversal while live.
func TestDeletedCollectableHashKeyReclaimed(t *testing.T) {
	s := vm.NewTestState()
	defer s.Close()

	var canary vm.Value
	func() {
		cl, err := s.LoadChunk([]byte(`
			T = {}
			local k1 = { payload = string.rep("x", 65536) }
			local k2 = { name = "keep" }
			T[k1] = 1
			T[k2] = 2
			-- Deleting during pairs() traversal must keep next(T, k1) working while k1 is live.
			local seen = 0
			for k, _ in pairs(T) do
				seen = seen + 1
				if k == k1 then
					T[k] = nil
				end
			end
			assert(seen == 2, "expected to visit both entries while deleting k1, got " .. seen)
			assert(T[k1] == nil and T[k2] == 2)
			return k1
		`), "=weak_tombstone")
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Call(cl)
		if err != nil {
			t.Fatal(err)
		}
		canary = res[0]
		res[0] = vm.NilValue()
	}()

	s.CollectFull()
	if s.IsLive(canary) {
		t.Fatalf("deleted collectable hash key remained strongly retained by tombstone after CollectFull")
	}
}

// TestNativeResultRootedAcrossStackGrowthEmergencyGC verifies that values returned by a native
// callback remain rooted if growing the result stack triggers emergency GC under a memory limit,
// covering both direct State.Call and Lua-side placeResults (MULTRET).
func TestNativeResultRootedAcrossStackGrowthEmergencyGC(t *testing.T) {
	runCase := func(t *testing.T, viaLua bool) {
		t.Helper()
		s := vm.NewTestState()
		defer s.Close()

		// Set up a weak-value table W and hold 512 KiB of droppable garbage G
		// plus a canary table C so we can prove emergency GC ran during stack growth.
		setup, err := s.LoadChunk([]byte(`
			collectgarbage("param", "pause", 100)
			W = setmetatable({}, { __mode = "v" })
			G = string.rep("g", 512 * 1024)
			C = {}
			W.c = C
		`), "=setup")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(setup); err != nil {
			t.Fatal(err)
		}
		s.SetMemoryLimit(64 << 20)
		s.CollectFull()
		baseMem := s.MemoryUsage()

		kStr, err := s.Intern("k")
		if err != nil {
			t.Fatal(err)
		}
		cStr, err := s.Intern("c")
		if err != nil {
			t.Fatal(err)
		}
		wTbl := s.AsTable(vm.GetGlobalRaw(s, "W"))
		cb, err := s.NewNative(&vm.NativeFunc{
			Name: "make_many",
			Fn: func(st *vm.State, _ []vm.Value) ([]vm.Value, error) {
				// Release 512 KiB garbage + canary so emergency GC during stack growth succeeds
				// and clears W.c.
				if err := st.SetGlobalMM("G", vm.NilValue()); err != nil {
					return nil, err
				}
				if err := st.SetGlobalMM("C", vm.NilValue()); err != nil {
					return nil, err
				}
				// Allocate a fresh table reachable only via the returned slice and weak W.k.
				tbl, err := st.NewTable(8, 0)
				if err != nil {
					return nil, err
				}
				if err := tbl.RawSetInt(st, 1, vm.IntValue(42)); err != nil {
					return nil, err
				}
				if err := wTbl.RawSetStr(st, kStr, vm.TableValue(tbl)); err != nil {
					return nil, err
				}
				// Push GC debt past 64 KiB threshold without tripping baseMem+96 KiB yet,
				// so State.Call enters its post-native GC check and grows th.stack for 5000 values.
				if _, err := st.Intern(string(bytes.Repeat([]byte{'d'}, 70*1024))); err != nil {
					return nil, err
				}
				res := make([]vm.Value, 5000)
				for i := range res {
					res[i] = vm.TableValue(tbl)
				}
				return res, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		vm.MustNoErr(t, s.SetGlobalMM("make_many", cb))

		// Tight memory limit: 70 KiB debt allocation fits, but growing th.stack for 5000
		// results (>= 64 KiB) exceeds baseMem+96 KiB and forces emergency GC while res is
		// still a Go-local slice.
		s.SetMemoryLimit(baseMem + 96*1024)

		if !viaLua {
			res, err := s.Call(cb)
			if err != nil {
				t.Fatalf("State.Call(cb) failed: %v", err)
			}
			if len(res) != 5000 || !res[0].IsTable() {
				t.Fatalf("unexpected result slice len=%d type=%s", len(res), res[0].TypeName())
			}
			if !wTbl.RawGetStr(s, cStr).IsNil() {
				t.Fatalf("expected stack growth to trigger emergency GC and clear canary W.c")
			}
			gotWeak := wTbl.RawGetStr(s, kStr)
			if !gotWeak.IsTable() || s.AsTable(gotWeak) != s.AsTable(res[0]) {
				t.Fatalf("weak-value entry cleared during stack-growth emergency GC in State.Call: got %s", gotWeak.TypeName())
			}
		} else {
			// Stop automatic GC so ONLY emergency GC during th.placeResults stack growth can clear W.c.
			// select(1, make_many()) compiles make_many() as MULTRET (nresults = -1), forcing
			// th.placeResults to grow th.stack for all 5000 return values.
			caller, err := s.LoadChunk([]byte(`
				collectgarbage("stop")
				local t = select(1, make_many())
				assert(type(t) == "table" and t[1] == 42)
				assert(W.c == nil, "expected stack growth to trigger emergency GC and clear canary W.c")
				assert(W.k == t, "weak-value entry cleared during stack-growth emergency GC in Lua call")
				return t
			`), "=lua_call")
			if err != nil {
				t.Fatal(err)
			}
			callerRef, err := s.Ref(caller)
			if err != nil {
				t.Fatal(err)
			}
			s.SetMemoryLimit(64 << 20)
			s.CollectFull()
			baseMem = s.MemoryUsage()
			s.SetMemoryLimit(baseMem + 96*1024)
			_, callErr := s.Call(caller)
			s.Unref(callerRef)
			if callErr != nil {
				t.Fatalf("Lua call failed: %v", callErr)
			}
		}
	}

	t.Run("state_call_direct", func(t *testing.T) { runCase(t, false) })
	t.Run("lua_call_place_results", func(t *testing.T) { runCase(t, true) })
}

// TestStringFormatResolvesToStringMetamethodSequentially verifies that string.format("%s", ...)
// resolves primitive __tostring metamethods lazily when each %s specifier is consumed, matching
// Lua 5.5.1 luaL_tolstring sequential evaluation.
func TestStringFormatResolvesToStringMetamethodSequentially(t *testing.T) {
	src := `
local savedStrMT = getmetatable("")
local savedStrToStr = savedStrMT.__tostring

local installer = setmetatable({}, {
  __tostring = function()
    debug.setmetatable(0, { __tostring = function(x) return "NUM:" .. (x + 1) end })
    debug.setmetatable(true, { __tostring = function(x) return x and "YES" or "NO" end })
    debug.setmetatable(nil, { __tostring = function() return "EMPTY" end })
    savedStrMT.__tostring = function(x) return "S(" .. x .. ")" end
    return "first"
  end
})
local a = string.format("%s|%s|%s|%s|%s|%s", installer, 7, 1.5, true, nil, "abc")

local remover = setmetatable({}, {
  __tostring = function()
    debug.setmetatable(0, nil)
    debug.setmetatable(true, nil)
    debug.setmetatable(nil, nil)
    savedStrMT.__tostring = savedStrToStr
    return "clear"
  end
})
local b = string.format("%s|%s|%s|%s|%s", remover, 7, true, nil, "abc")

-- Unused arguments and %p must not trigger __tostring until %s consumes them.
local calls = 0
local lazyObj = setmetatable({}, { __tostring = function() calls = calls + 1; error("tostring_boom") end })
assert(string.format("plain", lazyObj) == "plain" and calls == 0)
assert(string.format("%p", lazyObj):sub(1, 2) == "0x" and calls == 0)
local ok, err = pcall(string.format, "%s", lazyObj)
assert(not ok and tostring(err):find("tostring_boom", 1, true) and calls == 1)

print(a)
print(b)
`
	got := runVMChunk(t, src)
	want := "first|NUM:8|NUM:2.5|YES|EMPTY|S(abc)\nclear|7|true|nil|abc\n"
	if got != want {
		t.Fatalf("string.format sequential __tostring mismatch:\nwant:\n%s\ngot:\n%s", want, got)
	}
}

// TestDeadCoroutineClearsStackAndFrames verifies that completed and closed coroutines
// immediately drop stack slot and frame references so Arena GC reclaims discarded arguments
// and locals, while errored coroutines preserve debug.traceback until coroutine.close.
func TestDeadCoroutineClearsStackAndFrames(t *testing.T) {
	runReclaimCheck := func(t *testing.T, src string) {
		t.Helper()
		s := vm.NewTestState()
		defer s.Close()

		var canary vm.Value
		func() {
			cl, err := s.LoadChunk([]byte(src), "=dead_coro")
			if err != nil {
				t.Fatal(err)
			}
			res, err := s.Call(cl)
			if err != nil {
				t.Fatal(err)
			}
			canary = res[0]
			res[0] = vm.NilValue()
		}()

		s.CollectFull()
		if s.IsLive(canary) {
			t.Fatalf("discarded coroutine argument/local remained retained by dead coroutine")
		}
	}

	t.Run("normal_lua_completion", func(t *testing.T) {
		runReclaimCheck(t, `
			CO = coroutine.create(function(x)
				local y = { x }
				return 1
			end)
			local arg = { payload = string.rep("z", 65536) }
			local ok, r = coroutine.resume(CO, arg)
			assert(ok and r == 1 and coroutine.status(CO) == "dead")
			return arg
		`)
	})

	t.Run("normal_native_completion", func(t *testing.T) {
		runReclaimCheck(t, `
			CO = coroutine.create(function(x) return x end)
			-- Test native-backed coroutine directly as well.
			CO = coroutine.create(type)
			local arg = { payload = string.rep("z", 65536) }
			local ok, r = coroutine.resume(CO, arg)
			assert(ok and r == "table" and coroutine.status(CO) == "dead")
			return arg
		`)
	})

	t.Run("yield_then_close", func(t *testing.T) {
		runReclaimCheck(t, `
			CO = coroutine.create(function(x)
				local y = x
				coroutine.yield(1)
				return y
			end)
			local arg = { payload = string.rep("z", 65536) }
			local ok, r = coroutine.resume(CO, arg)
			assert(ok and r == 1 and coroutine.status(CO) == "suspended")
			local cok = coroutine.close(CO)
			assert(cok and coroutine.status(CO) == "dead")
			return arg
		`)
	})

	t.Run("error_preserves_traceback_then_close_releases", func(t *testing.T) {
		runReclaimCheck(t, `
			CO = coroutine.create(function(x)
				local y = x
				error("boom")
				return y
			end)
			local arg = { payload = string.rep("z", 65536) }
			local ok = coroutine.resume(CO, arg)
			assert(not ok and coroutine.status(CO) == "dead")
			local tb = debug.traceback(CO)
			assert(string.find(tb, "dead_coro", 1, true), "expected error traceback before close, got: " .. tb)
			local cok = coroutine.close(CO)
			assert(not cok)
			return arg
		`)
	})

	t.Run("self_close", func(t *testing.T) {
		runReclaimCheck(t, `
			CO = coroutine.create(function(x)
				local y = x
				coroutine.close()
				return y
			end)
			local arg = { payload = string.rep("z", 65536) }
			local ok = coroutine.resume(CO, arg)
			assert(ok and coroutine.status(CO) == "dead")
			return arg
		`)
	})

	t.Run("wrap_error_auto_close", func(t *testing.T) {
		runReclaimCheck(t, `
			W = coroutine.wrap(function(x)
				local y = x
				error("wrap_boom")
				return y
			end)
			local arg = { payload = string.rep("z", 65536) }
			local ok = pcall(W, arg)
			assert(not ok)
			return arg
		`)
	})
}

// TestUnreachableSuspendedCoroutineReclaimed verifies that Arena GC reclaims unreachable
// suspended coroutines and dead sibling open upvalues while keeping escaped closures live.
func TestUnreachableSuspendedCoroutineReclaimed(t *testing.T) {
	t.Run("reclaim_suspended_coro_keep_closure_live", func(t *testing.T) {
		s := vm.NewTestState()
		defer s.Close()

		var canary vm.Value
		func() {
			cl, err := s.LoadChunk([]byte(`
				local big = { payload = string.rep("x", 65536) }
				local co = coroutine.create(function(b)
					local small = 41
					coroutine.yield(function()
						small = small + 1
						return small
					end)
					return b
				end)
				local ok, fn = coroutine.resume(co, big)
				assert(ok and type(fn) == "function")
				FN = fn
				return big
			`), "=unreach_coro")
			if err != nil {
				t.Fatal(err)
			}
			res, err := s.Call(cl)
			if err != nil {
				t.Fatal(err)
			}
			canary = res[0]
			res[0] = vm.NilValue()
		}()

		s.CollectFull()
		if s.IsLive(canary) {
			t.Fatalf("unreachable suspended coroutine retained unrelated argument via escaped closure upvalue")
		}

		// The escaped closure must remain fully functional after its owning coroutine was collected.
		check, err := s.LoadChunk([]byte(`
			assert(FN() == 42)
			assert(FN() == 43)
		`), "=check_fn")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(check); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("escaped_higher_upval_does_not_retain_sibling_upval", func(t *testing.T) {
		s := vm.NewTestState()
		defer s.Close()

		var canary vm.Value
		func() {
			cl, err := s.LoadChunk([]byte(`
				local big = { payload = string.rep("x", 1024 * 1024) }
				local co = coroutine.create(function(b)
					local holdBig = function() return b end
					local small = 7
					coroutine.yield(function()
						small = small + 1
						return small
					end)
					return holdBig()
				end)
				local ok, fn = coroutine.resume(co, big)
				assert(ok and type(fn) == "function")
				FN = fn
				return big
			`), "=sibling_upval")
			if err != nil {
				t.Fatal(err)
			}
			res, err := s.Call(cl)
			if err != nil {
				t.Fatal(err)
			}
			canary = res[0]
			res[0] = vm.NilValue()
		}()

		s.CollectFull()
		if s.IsLive(canary) {
			t.Fatalf("escaped higher-index upvalue retained lower-index sibling upvalue payload")
		}

		check, err := s.LoadChunk([]byte(`assert(FN() == 8 and FN() == 9)`), "=check_sibling")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(check); err != nil {
			t.Fatal(err)
		}
	})
}

// TestDebugGetInfoRootsInfoTableAcrossActivelinesMemLimit verifies that debug.getinfo(f, "SLufn")
// keeps the partially constructed info table rooted across emergency GC while building activelines,
// so succeeding calls never exceed the configured memory limit after rooting the returned table.
func TestDebugGetInfoRootsInfoTableAcrossActivelinesMemLimit(t *testing.T) {
	var b strings.Builder
	b.WriteString("local function big(x)\n")
	for range 1000 {
		b.WriteString("  x = x + 1\n")
	}
	b.WriteString("  return x\nend\nBIGFN = big\n")

	s := vm.NewTestState()
	defer s.Close()
	setup, err := s.LoadChunk([]byte(b.String()), "=bigfn")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(setup); err != nil {
		t.Fatal(err)
	}
	caller, err := s.LoadChunk([]byte(`RES = debug.getinfo(BIGFN, "SLufn")`), "=getinfo")
	if err != nil {
		t.Fatal(err)
	}
	callerRef, err := s.Ref(caller)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Unref(callerRef)

	s.SetMemoryLimit(64 << 20)
	s.CollectFull()
	baseMem := s.MemoryUsage()

	// Sweep tight headrooms around the info+activelines allocation size: if debug.getinfo succeeds,
	// its retained RES table MUST fit within limit after a full collection.
	for _, headroom := range []int64{1024, 2048, 3000, 4096, 6144, 8192} {
		vm.MustNoErr(t, s.SetGlobalMM("RES", vm.NilValue()))
		s.SetMemoryLimit(64 << 20)
		s.CollectFull()
		baseMem = s.MemoryUsage()

		limit := baseMem + headroom
		s.SetMemoryLimit(limit)
		_, callErr := s.Call(caller)
		if callErr == nil {
			s.CollectFull()
			after := s.MemoryUsage()
			if after > limit {
				t.Fatalf("headroom=%d: debug.getinfo succeeded but rooted result uses %d bytes > limit %d (delta=%d)",
					headroom, after, limit, after-baseMem)
			}
		}
	}
}

// TestYieldablePairsInTailProtectedAndCoroCalls verifies that yielding __pairs metamethods
// (Lua closures, callable tables, and native coroutine.yield) suspend cleanly across direct calls,
// tail calls, pcall/xpcall, and coroutine.create(pairs), normalizing results to exactly 4 values.
func TestYieldablePairsInTailProtectedAndCoroCalls(t *testing.T) {
	src := `
local t = setmetatable({}, {
	__pairs = function(self)
		local x = coroutine.yield("from_pairs")
		return x, self, 1, 2, 3, 4
	end
})
local ct = setmetatable({}, {
	__pairs = setmetatable({}, {
		__call = function(_, self)
			local x = coroutine.yield("from_callable_pairs")
			return x, self
		end
	})
})
local nt = setmetatable({}, { __pairs = coroutine.yield })

local function run2(co, a, b)
	local r1 = table.pack(coroutine.resume(co, a))
	local r2 = table.pack(coroutine.resume(co, b))
	return r1, r2
end

local r1, r2 = run2(coroutine.create(function() return pairs(t) end), nil, "iter_tail")
assert(r1[1] == true and r1[2] == "from_pairs")
assert(r2.n == 5 and r2[1] == true and r2[2] == "iter_tail" and r2[3] == t and r2[4] == 1 and r2[5] == 2)

local p1, p2 = run2(coroutine.create(function() return pcall(pairs, t) end), nil, "iter_pcall")
assert(p1[1] == true and p1[2] == "from_pairs")
assert(p2.n == 6 and p2[1] == true and p2[2] == true and p2[3] == "iter_pcall" and p2[4] == t and p2[5] == 1 and p2[6] == 2)

local x1, x2 = run2(coroutine.create(function() return xpcall(pairs, tostring, t) end), nil, "iter_xpcall")
assert(x1[1] == true and x1[2] == "from_pairs")
assert(x2.n == 6 and x2[1] == true and x2[2] == true and x2[3] == "iter_xpcall" and x2[4] == t and x2[5] == 1 and x2[6] == 2)

local c1, c2 = run2(coroutine.create(pairs), t, "iter_coro")
assert(c1[1] == true and c1[2] == "from_pairs")
assert(c2.n == 5 and c2[1] == true and c2[2] == "iter_coro" and c2[3] == t and c2[4] == 1 and c2[5] == 2)

local k1, k2 = run2(coroutine.create(function() return pairs(ct) end), nil, "iter_call")
assert(k1[1] == true and k1[2] == "from_callable_pairs")
assert(k2.n == 5 and k2[1] == true and k2[2] == "iter_call" and k2[3] == ct and k2[4] == nil and k2[5] == nil)

local n1, n2 = run2(coroutine.create(function() return pcall(pairs, nt) end), nil, "iter_native")
assert(n1[1] == true and n1[2] == nt)
assert(n2.n == 6 and n2[1] == true and n2[2] == true and n2[3] == "iter_native" and n2[4] == nil and n2[5] == nil and n2[6] == nil)

-- Synchronous __pairs arity normalization: default 4, 1-return padded to 4, 5-return truncated to 4.
assert(select("#", pairs({})) == 4)
local p1t = setmetatable({}, { __pairs = function() return 11 end })
local p5t = setmetatable({}, { __pairs = function() return 1, 2, 3, 4, 5 end })
assert(select("#", pairs(p1t)) == 4 and select(1, pairs(p1t)) == 11 and select(4, pairs(p1t)) == nil)
assert(select("#", pairs(p5t)) == 4 and select(4, pairs(p5t)) == 4)

print("pairs_ok")
`
	if got := runVMChunk(t, src); got != "pairs_ok\n" {
		t.Fatalf("unexpected output: %q", got)
	}
}

// TestPackagePreloadAndFieldsHonorIndexMetamethod verifies that package.preload,
// package.path, package.cpath, and package.searchers honor __index metamethods
// (matching PUC-Rio Lua 5.5.1 loadlib.c lua_getfield).
func TestPackagePreloadAndFieldsHonorIndexMetamethod(t *testing.T) {
	src := `
setmetatable(package.preload, {
	__index = function(_, name)
		if name == "virt_mod" then
			return function(modname, extra)
				return "loaded:" .. modname .. ":" .. tostring(extra)
			end
		end
	end
})
local v, src = require("virt_mod")
assert(v == "loaded:virt_mod::preload:" and src == ":preload:", tostring(v) .. "|" .. tostring(src))

-- package.searchers resolved through __index on package
local origSearchers = package.searchers
package.searchers = nil
setmetatable(package, {
	__index = function(_, k)
		if k == "searchers" then
			return {
				function(modname)
					if modname == "via_meta_searchers" then
						return function(n) return "ms:" .. n end, ":meta:"
					end
				end,
				origSearchers[1],
				origSearchers[2],
				origSearchers[3],
			}
		elseif k == "path" then
			return "./nonexistent_meta_dir/?.lua"
		elseif k == "cpath" then
			return "./nonexistent_meta_dir/?.so"
		end
	end
})
local mv, msrc = require("via_meta_searchers")
assert(mv == "ms:via_meta_searchers" and msrc == ":meta:")

-- package.path & package.cpath resolved through __index on package
local origPath, origCPath = package.path, package.cpath
package.path = nil
package.cpath = nil
local ok, err = pcall(require, "missing_meta_mod_xyz")
assert(not ok and string.find(err, "nonexistent_meta_dir", 1, true), tostring(err))
package.path = origPath
package.cpath = origCPath
package.searchers = origSearchers
setmetatable(package, nil)
print("pkg_meta_ok")
`
	if got := runVMChunk(t, src); got != "pkg_meta_ok\n" {
		t.Fatalf("unexpected output: %q", got)
	}
}

// TestTableLibStringBuiltInLengthAndCheckTab verifies Lua 5.5.1 ltablib.c:checktab
// and built-in string length handling across table.concat/unpack/move/insert/remove/sort.
func TestTableLibStringBuiltInLengthAndCheckTab(t *testing.T) {
	src := `
local oldmt = debug.getmetatable("")
debug.setmetatable("", {
	__index = function(str, i) return string.sub(str, i, i) end,
	__len = function() return 999 end,
})
assert(table.concat("abc", "-") == "a-b-c")
local a, b, c, d = table.unpack("abc")
assert(a == "a" and b == "b" and c == "c" and d == nil)
local dst = table.move("abc", 1, 3, 1, {})
assert(table.concat(dst, ",") == "a,b,c")

local ok1, e1 = pcall(table.insert, "abc", "d")
assert(not ok1 and string.find(e1, "table expected, got string", 1, true), tostring(e1))
local ok2, e2 = pcall(table.remove, "abc")
assert(not ok2 and string.find(e2, "table expected, got string", 1, true), tostring(e2))
local ok3, e3 = pcall(table.sort, "abc")
assert(not ok3 and string.find(e3, "table expected, got string", 1, true), tostring(e3))
local ok4, e4 = pcall(table.move, "abc", 1, 2, 1)
assert(not ok4 and string.find(e4, "table expected, got string", 1, true), tostring(e4))

-- String without __index must be rejected even with explicit range.
debug.setmetatable("", {})
local ok5, e5 = pcall(table.concat, "abc", "", 1, 0)
assert(not ok5 and string.find(e5, "table expected, got string", 1, true), tostring(e5))
local ok6, e6 = pcall(table.unpack, "abc", 1, 0)
assert(not ok6 and string.find(e6, "table expected, got string", 1, true), tostring(e6))

-- Non-string with __index only (no __len) is accepted as table.move src, rejected by concat/unpack.
debug.setmetatable(1, { __index = function(_, i) return "n" .. i end })
local m = table.move(1, 1, 2, 1, {})
assert(m[1] == "n1" and m[2] == "n2")
local ok7, e7 = pcall(table.concat, 1, ",", 1, 2)
assert(not ok7 and string.find(e7, "table expected, got number", 1, true), tostring(e7))
local ok8, e8 = pcall(table.unpack, 1, 1, 2)
assert(not ok8 and string.find(e8, "table expected, got number", 1, true), tostring(e8))
debug.setmetatable(1, nil)
debug.setmetatable("", oldmt)
print("table_checktab_ok")
`
	if got := runVMChunk(t, src); got != "table_checktab_ok\n" {
		t.Fatalf("unexpected output: %q", got)
	}
}

// TestGoCallXPCallRunsHandlerBeforeUnwindAndClose verifies that invoking Lua's xpcall
// (and pcall) via Go State.Call uses a real protected-call boundary so the message handler
// runs before frame unwinding and <close> finalizers, sees the live failing traceback frames,
// and an inner Go State.Call(pcall, ...) does not leak to an enclosing xpcall handler.
func TestGoCallXPCallRunsHandlerBeforeUnwindAndClose(t *testing.T) {
	s := vm.NewTestState()
	defer s.Close()

	setup, err := s.LoadChunk([]byte(`
CLOSED = false
HANDLER_SAW_CLOSED = nil
HANDLER_TRACE = nil

function INNER_HELPER()
	error("boom_go_xpcall")
end

function FAILING()
	local guard <close> = setmetatable({}, {
		__close = function() CLOSED = true end
	})
	INNER_HELPER()
end

function MSGH(err)
	HANDLER_SAW_CLOSED = CLOSED
	HANDLER_TRACE = debug.traceback(tostring(err), 1)
	return HANDLER_SAW_CLOSED
end
`), "=go_xpcall_test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(setup); err != nil {
		t.Fatal(err)
	}

	xp := vm.GetGlobalRaw(s, "xpcall")
	fn := vm.GetGlobalRaw(s, "FAILING")
	msgh := vm.GetGlobalRaw(s, "MSGH")

	res, err := s.Call(xp, fn, msgh)
	if err != nil {
		t.Fatalf("State.Call(xpcall) returned unexpected error: %v", err)
	}
	if len(res) != 2 || !res[0].IsFalse() {
		t.Fatalf("expected [false, false], got %v", res)
	}
	if !res[1].IsFalse() {
		t.Fatalf("message handler ran after <close>: got HANDLER_SAW_CLOSED=%v, want false", res[1])
	}
	if !vm.GetGlobalRaw(s, "CLOSED").IsTrue() {
		t.Fatalf("<close> handler did not run after message handler")
	}
	trace := s.FormatValue(vm.GetGlobalRaw(s, "HANDLER_TRACE"))
	if !strings.Contains(trace, "INNER_HELPER") || !strings.Contains(trace, "go_xpcall_test:") || !strings.Contains(trace, "in function 'xpcall'") {
		t.Fatalf("traceback from State.Call(xpcall) lost live failing frames: %s", trace)
	}
	// Verify hook-enabled State.Call(xpcall) does not duplicate call/return hooks or break ordering.
	vm.MustNoErr(t, s.SetGlobalMM("CLOSED", vm.BoolValue(false)))
	vm.MustNoErr(t, s.SetGlobalMM("HANDLER_SAW_CLOSED", vm.NilValue()))
	hookSetup, err := s.LoadChunk([]byte(`
HOOK_EVENTS = {}
debug.sethook(function(ev)
	local info = debug.getinfo(2, "nf")
	if info and info.func == xpcall then
		assert(info.name == nil and info.namewhat == "", "direct C/Go call to xpcall must not fabricate name/namewhat")
		HOOK_EVENTS[#HOOK_EVENTS + 1] = ev .. ":xpcall"
	end
end, "cr")
`), "=hook_setup")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(hookSetup); err != nil {
		t.Fatal(err)
	}
	res2, err := s.Call(xp, fn, msgh)
	if err != nil {
		t.Fatalf("hooked State.Call(xpcall) error: %v", err)
	}
	if len(res2) != 2 || !res2[0].IsFalse() || !res2[1].IsFalse() {
		t.Fatalf("hooked State.Call(xpcall) expected [false, false], got %v", res2)
	}
	clearHook, err := s.LoadChunk([]byte(`
debug.sethook()
local callXP, retXP = 0, 0
for _, ev in ipairs(HOOK_EVENTS) do
	if ev == "call:xpcall" then callXP = callXP + 1 end
	if ev == "return:xpcall" then retXP = retXP + 1 end
end
assert(callXP == 1 and retXP == 1, "expected 1 call/return hook for xpcall, got " .. callXP .. "/" .. retXP)
`), "=clear_hook")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(clearHook); err != nil {
		t.Fatal(err)
	}
	// Verify nativePCall inside an outer xpcall does NOT trigger the outer xpcall's handler.
	outerCalled := false
	native1, err := s.NewNative(&vm.NativeFunc{
		Name: "go_call_pcall",
		Fn: func(st *vm.State, _ []vm.Value) ([]vm.Value, error) {
			return st.Call(vm.GetGlobalRaw(st, "pcall"), vm.GetGlobalRaw(st, "FAILING"))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	vm.MustNoErr(t, s.SetGlobalMM("GO_CALL_PCALL", native1))
	native2, err := s.NewNative(&vm.NativeFunc{
		Name: "outer_msgh",
		Fn: func(_ *vm.State, args []vm.Value) ([]vm.Value, error) {
			outerCalled = true
			return args, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	vm.MustNoErr(t, s.SetGlobalMM("OUTER_MSGH", native2))
	checkInner, err := s.LoadChunk([]byte(`
local ok, innerOk, innerErr = xpcall(GO_CALL_PCALL, OUTER_MSGH)
assert(ok == true and innerOk == false and string.find(innerErr, "boom_go_xpcall", 1, true))
`), "=check_inner_pcall")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(checkInner); err != nil {
		t.Fatal(err)
	}
	if outerCalled {
		t.Fatalf("outer xpcall handler was erroneously invoked for error caught by Go State.Call(pcall)")
	}
}

// TestRegistryLoadedAndRawSearchersParity verifies that require resolves _LOADED
// dynamically from debug.getregistry()._LOADED (honoring __index/__newindex) while
// package.searchers iteration uses raw integer indexing (lua_rawgeti, per loadlib.c:629).
func TestRegistryLoadedAndRawSearchersParity(t *testing.T) {
	src := `
local origLoaded = debug.getregistry()._LOADED
debug.getregistry()._LOADED = { virtual = 42 }
assert(require("virtual") == 42)

local stored = {}
debug.getregistry()._LOADED = setmetatable({}, {
	__index = function(_, k)
		if k == "lazy_loaded" then return 99 end
		return stored[k]
	end,
	__newindex = function(_, k, v)
		stored[k] = v
	end,
})
assert(require("lazy_loaded") == 99)

local origPreload = package.preload.custom_reg_mod
package.preload.custom_reg_mod = function(n) return "val:" .. n end
local r, extra = require("custom_reg_mod")
assert(r == "val:custom_reg_mod" and extra == ":preload:" and stored.custom_reg_mod == "val:custom_reg_mod")
package.preload.custom_reg_mod = origPreload
debug.getregistry()._LOADED = origLoaded

-- Per Lua 5.5.1 loadlib.c:629 (lua_rawgeti), package.searchers ignores __index.
local origSearchers = package.searchers
package.searchers = setmetatable({}, {
	__index = function(_, i)
		if i == 1 then
			return function() return function() return "should_not_run" end end
		end
	end
})
local ok, err = pcall(require, "not_found_raw_searchers")
package.searchers = origSearchers
assert(not ok and string.find(err, "module 'not_found_raw_searchers' not found:", 1, true), tostring(err))
print("reg_loaded_ok")
`
	if got := runVMChunk(t, src); got != "reg_loaded_ok\n" {
		t.Fatalf("unexpected output: %q", got)
	}
}

// TestInlineCacheDoesNotPinObjects verifies that stale or orphaned inline-cache
// entries (icProtoVal, polymorphic ICs, icAddSlot, icEnvSlot) are swept cleanly by Arena GC.
func TestInlineCacheDoesNotPinObjects(t *testing.T) {
	runReclaim := func(t *testing.T, src string) {
		t.Helper()
		s := vm.NewTestState()
		defer s.Close()
		var canary vm.Value
		func() {
			cl, err := s.LoadChunk([]byte(src), "=ic_reclaim")
			if err != nil {
				t.Fatal(err)
			}
			res, err := s.Call(cl)
			if err != nil {
				t.Fatal(err)
			}
			if len(res) != 1 || !res[0].IsTable() {
				t.Fatalf("expected table canary, got %v", res)
			}
			canary = res[0]
			res[0] = vm.NilValue()
		}()
		s.CollectFull()
		if s.IsLive(canary) {
			t.Fatalf("inline cache retained unreachable table across State.CollectFull")
		}
	}

	t.Run("deleted_proto_field_icProtoVal", func(t *testing.T) {
		runReclaim(t, `
			GETTER = function(t) return t.x end
			local payload = { data = string.rep("a", 1024 * 1024) }
			local proto = { x = payload }
			local mt = { __index = proto }
			local obj = setmetatable({}, mt)
			assert(GETTER(obj) == payload)
			assert(GETTER(obj) == payload)
			proto.x = nil
			return payload
		`)
	})

	t.Run("dropped_unmutated_proto_and_shape", func(t *testing.T) {
		runReclaim(t, `
			GETTER = function(t) return t.x end
			local payload = { data = string.rep("b", 1024 * 1024) }
			local proto = { x = payload }
			local obj = setmetatable({}, { __index = proto })
			assert(GETTER(obj) == payload)
			assert(GETTER(obj) == payload)
			return payload
		`)
	})

	t.Run("polymorphic_proto_and_env_slot", func(t *testing.T) {
		runReclaim(t, `
			POLY = function(t) return t.x end
			local p1 = { data = string.rep("c", 65536) }
			local p2 = { data = string.rep("d", 65536) }
			local o1 = setmetatable({ a = 1 }, { __index = { x = p1 } })
			local o2 = setmetatable({ b = 2 }, { __index = { x = p2 } })
			assert(POLY(o1) == p1 and POLY(o2) == p2 and POLY(o1) == p1)
			return p2
		`)
	})

	t.Run("swapped_env_dict_icEnvSlot", func(t *testing.T) {
		runReclaim(t, `
			local env1 = { GVAL = 123, BIG = { data = string.rep("e", 65536) } }
			for i = 1, 80 do env1["k" .. i] = i end -- force dict mode (shape == nil)
			FN = load("return GVAL", "=env_ic", "t", env1)
			assert(FN() == 123 and FN() == 123)
			debug.setupvalue(FN, 1, { GVAL = 456 })
			assert(FN() == 456)
			return env1.BIG
		`)
	})
}

// TestMathRandomFullRangeAppliesLowerBound verifies that math.random(math.mininteger, math.maxinteger)
// applies the +low wraparound offset matching Lua 5.5.1 lmathlib.c:math_random.
func TestMathRandomFullRangeAppliesLowerBound(t *testing.T) {
	src := `
math.randomseed(123, 456)
local a1, a2, a3 = math.random(0), math.random(0), math.random(0)
math.randomseed(123, 456)
local b1 = math.random(math.mininteger, math.maxinteger)
local b2 = math.random(math.mininteger, math.maxinteger)
local b3 = math.random(math.mininteger, math.maxinteger)
assert(b1 == a1 + math.mininteger, string.format("%d ~= %d", b1, a1 + math.mininteger))
assert(b2 == a2 + math.mininteger, string.format("%d ~= %d", b2, a2 + math.mininteger))
assert(b3 == a3 + math.mininteger, string.format("%d ~= %d", b3, a3 + math.mininteger))
`
	runVMChunk(t, src)
}

// TestMathModfNormalizesIntegralZero verifies that math.modf returns +0.0 as the
// fractional part for all integral inputs and matches Lua 5.5.1 integer-part subtype parity.
func TestMathModfNormalizesIntegralZero(t *testing.T) {
	src := `
for _, x in ipairs({-1.0, -0.0, 0.0, 1.0, -1e20, -math.huge, math.huge}) do
	local i, f = math.modf(x)
	assert(i == x and f == 0.0 and 1 / f == math.huge, string.format("x=%s i=%s f=%s 1/f=%s", x, i, f, 1 / f))
end
local i1, f1 = math.modf(-0.5)
assert(i1 == 0 and math.type(i1) == "integer" and f1 == -0.5 and 1 / i1 == math.huge)
local i2, f2 = math.modf(3.5)
assert(i2 == 3 and math.type(i2) == "integer" and f2 == 0.5)
local i3, f3 = math.modf(-3.5)
assert(i3 == -3 and math.type(i3) == "integer" and f3 == -0.5)
local i4, f4 = math.modf(1e20)
assert(i4 == 1e20 and math.type(i4) == "float" and f4 == 0.0)
local i5, f5 = math.modf(math.huge)
assert(i5 == math.huge and math.type(i5) == "float" and f5 == 0.0)
`
	runVMChunk(t, src)
}

// TestIOInputOutputRejectClosedHandles verifies that io.input(closedFile) and
// io.output(closedFile) raise "attempt to use a closed file" and preserve the
// previously installed default streams (matching Lua 5.5.1 liolib.c:g_iofile).
func TestIOInputOutputRejectClosedHandles(t *testing.T) {
	src := `
local prevIn = io.input()
local prevOut = io.output()
local f = assert(io.tmpfile())
assert(f:close())

local okIn, errIn = pcall(io.input, f)
assert(not okIn and string.find(errIn, "closed file", 1, true), tostring(errIn))
assert(io.input() == prevIn, "io.input replaced default stream on closed handle")

local okOut, errOut = pcall(io.output, f)
assert(not okOut and string.find(errOut, "closed file", 1, true), tostring(errOut))
assert(io.output() == prevOut, "io.output replaced default stream on closed handle")
`
	runVMChunk(t, src)
}

func TestReplacedLoadedAndPreloadCachesAreCollected(t *testing.T) {
	script := `
local finalized = {}
local w = setmetatable({}, { __mode = "v" })

local mod = setmetatable({ payload = string.rep("x", 1024 * 1024) }, {
	__gc = function() finalized[#finalized + 1] = "mod" end,
})
local pre = setmetatable({ payload = string.rep("y", 1024 * 1024) }, {
	__gc = function() finalized[#finalized + 1] = "pre" end,
})

package.loaded.big_mod = mod
package.preload.big_pre = pre
w.oldLoaded = package.loaded
w.oldPreload = package.preload
w.mod = mod
w.pre = pre
mod = nil
pre = nil

local reg = debug.getregistry()
local newLoaded = {}
local newPreload = {}
package.loaded = newLoaded
reg._LOADED = newLoaded
package.preload = newPreload
reg._PRELOAD = newPreload

collectgarbage("collect")
collectgarbage("collect")

return w.oldLoaded == nil, w.oldPreload == nil, w.mod == nil, w.pre == nil, #finalized
`
	s := vm.NewTestState()
	defer s.Close()

	// Also retain a Go weak reference to a host payload stored in original package.loaded
	// via userdata (GoRefs) plus an Arena liveness canary to confirm both Arena GC and Go GC reclaim it.
	goMod, err := s.NewTable(0, 2)
	if err != nil {
		t.Fatal(err)
	}
	str40, err := s.Intern("buf")
	if err != nil {
		t.Fatal(err)
	}
	str41, err := s.Intern(strings.Repeat("z", 1024*1024))
	if err != nil {
		t.Fatal(err)
	}
	vm.MustNoErr(t, goMod.RawSetStr(s, str40, vm.StringValue(str41)))
	hostBuf := make([]byte, 64*1024)
	wpMod := weak.Make(&hostBuf[0])
	udVal, err := s.NewUserdata(hostBuf, 0)
	if err != nil {
		t.Fatal(err)
	}
	str42, err := s.Intern("ud")
	if err != nil {
		t.Fatal(err)
	}
	vm.MustNoErr(t, goMod.RawSetStr(s, str42, udVal))
	hostBuf = nil
	goModCanary := vm.TableValue(goMod)
	str43, err := s.Intern("_LOADED")
	if err != nil {
		t.Fatal(err)
	}
	str44, err := s.Intern("go_mod")
	if err != nil {
		t.Fatal(err)
	}
	vm.MustNoErr(t, s.AsTable(s.Registry().RawGetStr(s, str43)).RawSetStr(s, str44, goModCanary))
	goMod = nil

	cl, err := s.LoadChunk([]byte(script), "=replaced_pkg_caches")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil {
		t.Fatal(err)
	}
	nFin, okFin := res[4].ToInt()
	if len(res) != 5 || !res[0].IsTrue() || !res[1].IsTrue() || !res[2].IsTrue() || !res[3].IsTrue() || !okFin || nFin != 2 {
		t.Fatalf("expected replaced _LOADED/_PRELOAD caches and payloads to be collected & finalized, got %v", res)
	}

	if s.IsLive(goModCanary) {
		t.Fatalf("replaced original package.loaded still pinned Arena module table after collectgarbage")
	}
	reclaimed := false
	for range 20 {
		runtime.GC()
		if wpMod.Value() == nil {
			reclaimed = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !reclaimed {
		t.Fatalf("replaced original package.loaded still pinned Go-heap userdata payload after collectgarbage")
	}

	// Preload registration must follow the live registry._PRELOAD replacement and recreate if cleared.
	reg := s.Registry()
	str45, err := s.Intern("_PRELOAD")
	if err != nil {
		t.Fatal(err)
	}
	livePreload := s.AsTable(reg.RawGetStr(s, str45))
	if err := s.PreloadLibs(vm.LibMath); err != nil {
		t.Fatalf("PreloadLibs on replaced _PRELOAD failed: %v", err)
	}
	mathKey, err := s.Intern("math")
	if err != nil {
		t.Fatal(err)
	}
	if !livePreload.RawGetStr(s, mathKey).IsFunction() {
		t.Fatalf("PreloadLibs did not write into live registry._PRELOAD replacement")
	}
	vm.MustNoErr(t, reg.RawSetStr(s, str45, vm.NilValue()))
	if err := s.PreloadLibs(vm.LibMath); err != nil {
		t.Fatalf("PreloadLibs after clearing _PRELOAD failed: %v", err)
	}
	recreated := reg.RawGetStr(s, str45)
	if !recreated.IsTable() || !s.AsTable(recreated).RawGetStr(s, mathKey).IsFunction() {
		t.Fatalf("PreloadLibs did not recreate cleared registry._PRELOAD")
	}
}

func TestNativeReturningArgsAfterStackGrowthPreservesResults(t *testing.T) {
	makeState := func(t *testing.T) (*vm.State, vm.Value) {
		t.Helper()
		s := vm.NewTestState()
		cl, err := s.LoadChunk([]byte(`
			local function grow(n)
				if n == 0 then return 0 end
				return grow(n - 1) + 1
			end
			return grow
		`), "=grow")
		if err != nil {
			t.Fatal(err)
		}
		growRes, err := s.Call(cl)
		if err != nil {
			t.Fatal(err)
		}
		growFn := growRes[0]
		echoGrow, err := s.NewNative(&vm.NativeFunc{
			Name: "echo_grow",
			Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
				if _, err := st.Call(growFn, vm.IntValue(400)); err != nil {
					return nil, err
				}
				return args, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		vm.MustNoErr(t, s.SetGlobalMM("echo_grow", echoGrow))
		return s, echoGrow
	}

	t.Run("direct_state_call", func(t *testing.T) {
		s, echoGrow := makeState(t)
		defer s.Close()
		str48, err := s.Intern("ok")
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Call(echoGrow, vm.IntValue(42), vm.StringValue(str48))
		if err != nil {
			t.Fatal(err)
		}
		if len(res) != 2 {
			t.Fatalf("expected 2 results, got %d", len(res))
		}
		got, ok := res[0].ToInt()
		if !ok || got != 42 || !res[1].IsString() || s.StringData(s.AsString(res[1])) != "ok" {
			t.Fatalf("aliased native results corrupted: got (%v, %v)", res[0], res[1])
		}
	})

	t.Run("direct_state_call_with_hooks", func(t *testing.T) {
		s, echoGrow := makeState(t)
		defer s.Close()
		cl, err := s.LoadChunk([]byte(`debug.sethook(function() end, "cr")`), "=hook")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(cl); err != nil {
			t.Fatal(err)
		}
		str49, err := s.Intern("ok")
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Call(echoGrow, vm.IntValue(42), vm.StringValue(str49))
		if err != nil {
			t.Fatal(err)
		}
		got, ok := res[0].ToInt()
		if len(res) != 2 || !ok || got != 42 || !res[1].IsString() || s.StringData(s.AsString(res[1])) != "ok" {
			t.Fatalf("hooked aliased native results corrupted: got %v", res)
		}
	})

	t.Run("lua_call_and_nested_native", func(t *testing.T) {
		s, echoGrow := makeState(t)
		defer s.Close()
		outer, err := s.NewNative(&vm.NativeFunc{
			Name: "outer_echo",
			Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
				innerRes, err := st.Call(echoGrow, args...)
				if err != nil {
					return nil, err
				}
				if got, ok := innerRes[0].ToInt(); !ok || got != 42 {
					t.Fatalf("inner result corrupted: %v", innerRes[0])
				}
				return args, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		vm.MustNoErr(t, s.SetGlobalMM("outer_echo", outer))
		cl, err := s.LoadChunk([]byte(`
			local a, b = echo_grow(42, "lua")
			assert(a == 42 and b == "lua", "callSlow corrupted: " .. tostring(a) .. "," .. tostring(b))
			local c, d = outer_echo(42, "nested")
			assert(c == 42 and d == "nested", "nested native corrupted: " .. tostring(c) .. "," .. tostring(d))
			return a, b, c, d
		`), "=lua_call_echo")
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Call(cl)
		if err != nil {
			t.Fatal(err)
		}
		if len(res) != 4 {
			t.Fatalf("expected 4 results, got %v", res)
		}
	})
}

func TestDoFileDiscardsExtraArguments(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.lua")
	if err := os.WriteFile(path, []byte("return marker\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `
marker = 7
local p = ...
assert(dofile(p, "b") == 7, "direct dofile failed on extra mode arg")
assert(dofile(p, nil, { marker = 99 }) == 7, "direct dofile used extra env arg")
local function tail() return dofile(p, "b", { marker = 99 }) end
assert(tail() == 7, "tail-call dofile failed on extra args")
local ok, v = pcall(dofile, p, "b", { marker = 99 })
assert(ok and v == 7, "pcall(dofile) failed on extra args")
local co = coroutine.create(dofile)
local ok2, v2 = coroutine.resume(co, p, "b", { marker = 99 })
assert(ok2 and v2 == 7, "coroutine(dofile) failed on extra args")
print("dofile_ok")
`
	s := vm.NewTestState()
	defer s.Close()
	var buf bytes.Buffer
	s.SetOutput(&buf)
	cl, err := s.LoadChunk([]byte(script), "=dofile_extra_args")
	if err != nil {
		t.Fatal(err)
	}
	str50, err := s.Intern(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(cl, vm.StringValue(str50)); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "dofile_ok\n" {
		t.Fatalf("unexpected output: %q", buf.String())
	}

	// Direct State.Call(dofile, path, "b", {marker=99})
	s2 := vm.NewTestState()
	defer s2.Close()
	vm.MustNoErr(t, s2.SetGlobalMM("marker", vm.IntValue(7)))
	envTbl, err := s2.NewTable(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	str51, err := s2.Intern("marker")
	if err != nil {
		t.Fatal(err)
	}
	vm.MustNoErr(t, envTbl.RawSetStr(s2, str51, vm.IntValue(99)))
	dofileFn := vm.GetGlobalRaw(s2, "dofile")
	str52, err := s2.Intern(path)
	if err != nil {
		t.Fatal(err)
	}
	str53, err := s2.Intern("b")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s2.Call(dofileFn, vm.StringValue(str52), vm.StringValue(str53), vm.TableValue(envTbl))
	if err != nil {
		t.Fatalf("direct State.Call(dofile) failed: %v", err)
	}
	got, ok := res[0].ToInt()
	if !ok || got != 7 {
		t.Fatalf("direct State.Call(dofile) expected 7, got %v", res[0])
	}
}

func TestFileFlushSynchronizesBufferedInput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "flush_sync.txt")
	if err := os.WriteFile(path, []byte("abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}

	script := `
local p = ...
local r = assert(io.open(p, "rb"))
assert(r:read(1) == "a")
assert(r:flush())
local w = assert(io.open(p, "r+b"))
assert(w:seek("set", 1))
assert(w:write("X"))
assert(w:close())
assert(r:read(1) == "X", "flush must discard stale read-ahead bytes")
assert(r:close())

-- Verify read -> flush -> write on r+b writes at logical position
local rw = assert(io.open(p, "r+b"))
assert(rw:read(1) == "a")
assert(rw:flush())
assert(rw:write("Z"))
assert(rw:flush())
assert(rw:seek("set", 0))
assert(rw:read("a") == "aZcdef")
assert(rw:close())
`
	s := vm.NewTestState()
	defer s.Close()
	cl, err := s.LoadChunk([]byte(script), "=flush_sync")
	if err != nil {
		t.Fatal(err)
	}
	str54, err := s.Intern(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(cl, vm.StringValue(str54)); err != nil {
		t.Fatal(err)
	}

	// Non-seekable pipe flush must succeed and preserve unread buffered input.
	if runtime.GOOS != "windows" {
		pipeScript := `
local p = assert(io.popen("printf hello", "r"))
assert(p:read(2) == "he")
assert(p:flush())
assert(p:read("a") == "llo")
assert(p:close())
`
		cl2, err := s.LoadChunk([]byte(pipeScript), "=flush_pipe")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(cl2); err != nil {
			t.Fatal(err)
		}
	}
}

func TestColdOpcodeCallbackSwitchesToHookedDispatch(t *testing.T) {
	t.Run("pure_lua_cold_metamethod_installs_count_hook", func(t *testing.T) {
		s := vm.NewTestState()
		defer s.Close()
		cl, err := s.LoadChunk([]byte(`
			local hits = 0
			local arr = setmetatable({3, 1, 2}, {
				__index = function(self, k)
					if k == "sort_and_hook" then
						table.sort(self, function(a, b)
							debug.sethook(function() hits = hits + 1 end, "", 5)
							return a < b
						end)
						return true
					end
				end
			})
			assert(arr.sort_and_hook)
			local sum = 0
			for i = 1, 200 do
				sum = sum + i
			end
			debug.sethook()
			return hits, sum
		`), "=cold_hook")
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Call(cl)
		if err != nil {
			t.Fatal(err)
		}
		hits, ok := res[0].ToInt()
		if !ok || hits < 50 {
			t.Fatalf("expected caller loop to be traced by hook installed in __index callback, got hits=%v", res[0])
		}
	})
}

func TestSetMemoryLimitRecountsExistingAllocations(t *testing.T) {
	t.Run("fresh_state_baseline_enforced_immediately", func(t *testing.T) {
		s := vm.NewTestState()
		defer s.Close()
		const limit = int64(65536)
		s.SetMemoryLimit(limit)
		initial := s.MemoryUsage()
		if initial <= 4096 {
			t.Fatalf("expected SetMemoryLimit to recount stdlib baseline (>4096), got %d", initial)
		}
		strTbl := s.AsTable(vm.GetGlobalRaw(s, "string"))
		str62, err := s.Intern("rep")
		if err != nil {
			t.Fatal(err)
		}
		repFn := strTbl.RawGetStr(s, str62)
		str63, err := s.Intern("x")
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Call(repFn, vm.StringValue(str63), vm.IntValue(49152))
		if err == nil {
			vm.MustNoErr(t, s.SetGlobalMM("PIN", res[0]))
			s.CollectFull()
			if used := s.MemoryUsage(); used > limit {
				t.Fatalf("string.rep('x', 49152) succeeded under limit=%d but pinned live usage is %d", limit, used)
			}
		} else if !strings.Contains(err.Error(), "not enough memory") {
			t.Fatalf("expected 'not enough memory', got %v", err)
		}
	})

	t.Run("preloaded_data_accounted_on_enable", func(t *testing.T) {
		s := vm.NewTestState()
		defer s.Close()
		setup, err := s.LoadChunk([]byte(`
			PRELOAD = {}
			local p = string.rep("p", 4096)
			for i = 1, 64 do
				PRELOAD[i] = p .. tostring(i)
			end
		`), "=preload_limit")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(setup); err != nil {
			t.Fatal(err)
		}
		// Transition from unlimited (0) to limited (> 0): must recount PRELOAD immediately.
		s.SetMemoryLimit(64 << 20)
		baseline := s.MemoryUsage()
		if baseline < 256*1024 {
			t.Fatalf("expected recounted baseline >= 256 KiB for preloaded data, got %d", baseline)
		}
		s.SetMemoryLimit(0)
		// Enable a tight limit directly from unlimited state without calling CollectFull first.
		tight := baseline + 16*1024
		s.SetMemoryLimit(tight)
		strTbl := s.AsTable(vm.GetGlobalRaw(s, "string"))
		str64, err := s.Intern("rep")
		if err != nil {
			t.Fatal(err)
		}
		repFn := strTbl.RawGetStr(s, str64)
		str65, err := s.Intern("z")
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.Call(repFn, vm.StringValue(str65), vm.IntValue(64*1024))
		if err == nil || !strings.Contains(err.Error(), "not enough memory") {
			t.Fatalf("expected 'not enough memory' for 64 KiB alloc with 16 KiB headroom above preload, got %v", err)
		}
	})
}

func TestShapeTransitionRootsNewShapeAcrossSlotGrowthMemLimit(t *testing.T) {
	runCase := func(t *testing.T, viaRawSet bool) {
		for _, headroom := range []int64{64, 128, 160, 200, 256, 320, 400, 512} {
			s := vm.NewTestState()
			defer s.Close()
			setup, err := s.LoadChunk([]byte(`
				t = {a = 1, b = 2}
				function add() t.c = 42 end
			`), "=shape_root")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Call(setup); err != nil {
				t.Fatal(err)
			}
			s.SetMemoryLimit(64 << 20)
			s.CollectFull()
			base := s.MemoryUsage()
			limit := base + headroom
			s.SetMemoryLimit(limit)

			var opErr error
			if viaRawSet {
				tbl := s.AsTable(vm.GetGlobalRaw(s, "t"))
				k, err := s.Intern("c")
				if err != nil {
					t.Fatal(err)
				}
				opErr = tbl.RawSetStr(s, k, vm.IntValue(42))
			} else {
				addFn := vm.GetGlobalRaw(s, "add")
				_, opErr = s.Call(addFn)
			}
			if opErr == nil {
				s.CollectFull()
				if used := s.MemoryUsage(); used > limit {
					t.Fatalf("headroom=%d viaRawSet=%v: assignment succeeded but post-GC live memory %d > limit %d (delta=%d)",
						headroom, viaRawSet, used, limit, used-base)
				}
			}
		}
	}
	t.Run("setfield", func(t *testing.T) { runCase(t, false) })
	t.Run("rawsetstr", func(t *testing.T) { runCase(t, true) })
}

func TestXPCallBypassesMessageHandlerOnAllocationError(t *testing.T) {
	s := vm.NewTestState()
	defer s.Close()
	cl, err := s.LoadChunk([]byte(`
		local direct_called = false
		local ok1, err1 = xpcall(function()
			return string.rep("x", 65536)
		end, function(e)
			direct_called = true
			return 42
		end)
		assert(not ok1, "expected allocation error")
		assert(err1 == "not enough memory", "expected raw 'not enough memory', got: " .. tostring(err1))
		assert(not direct_called, "xpcall msgh must NOT be called for LUA_ERRMEM")

		local nested_called = false
		local ok2, err2 = xpcall(function()
			table.sort({2, 1}, function()
				return string.rep("x", 65536)
			end)
		end, function(e)
			nested_called = true
			return 99
		end)
		assert(not ok2, "expected nested allocation error")
		assert(err2 == "not enough memory", "expected raw 'not enough memory' from nested callback, got: " .. tostring(err2))
		assert(not nested_called, "outer xpcall msgh must NOT be called for nested LUA_ERRMEM")

		-- Per PUC-Rio lapi.c:1264-1265 (lua_error), an unprefixed error("not enough memory", 0)
		-- matches G(L)->memerrmsg -> luaM_error (LUA_ERRMEM) and bypasses xpcall's handler.
		local raw_mem_called = false
		local ok3, err3 = xpcall(function()
			error("not enough memory", 0)
		end, function(e)
			raw_mem_called = true
			return "handled:" .. tostring(e)
		end)
		assert(not ok3 and not raw_mem_called and err3 == "not enough memory")

		-- Contrast: level-1 error("not enough memory") carries a file:line prefix, so it does
		-- not equal G(L)->memerrmsg and remains LUA_ERRRUN (invoking msgh).
		local user_called = false
		local ok4, err4 = xpcall(function()
			error("not enough memory")
		end, function(e)
			user_called = true
			return "handled:" .. tostring(e)
		end)
		assert(not ok4 and user_called and err4:find("^handled:xpcall_errmem:%d+: not enough memory$"), tostring(err4))
	`), "=xpcall_errmem")
	if err != nil {
		t.Fatal(err)
	}
	clRef, err := s.Ref(cl)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Unref(clRef)
	s.SetMemoryLimit(64 << 20)
	s.CollectFull()
	base := s.MemoryUsage()
	s.SetMemoryLimit(base + 16*1024)
	if _, err := s.Call(cl); err != nil {
		t.Fatalf("xpcall LUA_ERRMEM contract test failed: %v", err)
	}
}

func TestNumericForNaNStepAndBoundsParity(t *testing.T) {
	s := vm.NewTestState()
	defer s.Close()
	cl, err := s.LoadChunk([]byte(`
		local function run(code)
			return assert(load(code))()
		end
		-- Float loops with NaN step (Lua 5.5.1 lvm.c:forprep takes descending branch when !(0 < step))
		assert(run("local c=0; for i=1.0,10.0,0/0 do c=c+1 end; return c") == 0)
		assert(run("local c=0; for i=1,10,0/0 do c=c+1 end; return c") == 0)
		assert(run("local c=0; for i=10.0,1.0,0/0 do c=c+1 end; return c") == 1)
		assert(run("local c=0; for i=1.0,1.0,0/0 do c=c+1 end; return c") == 1)
		-- Float loops with NaN init or NaN limit
		assert(run("local c=0; for i=0/0,10.0,1.0 do c=c+1 end; return c") == 1)
		assert(run("local c=0; for i=0/0,10.0,-1.0 do c=c+1 end; return c") == 1)
		assert(run("local c=0; for i=1.0,0/0,1.0 do c=c+1 end; return c") == 1)
		assert(run("local c=0; for i=1.0,0/0,-1.0 do c=c+1 end; return c") == 1)
		-- Integer loops with NaN limit (Lua 5.5.1 lvm.c:forlimit)
		assert(run("local c=0; for i=1,0/0,1 do c=c+1 end; return c") == 0)
		assert(run("local c=0; for i=1,0/0,-1 do c=c+1; if c>5 then break end end; return c") == 6)
		assert(run("local c=0; for i=math.mininteger,0/0,-1 do c=c+1; if c>5 then break end end; return c") == 1)
		-- Infinity edge cases
		assert(run("local c=0; for i=math.huge,-math.huge,-math.huge do c=c+1; if c>5 then break end end; return c") == 1)
		assert(run("local c=0; for i=math.huge,math.huge,math.huge do c=c+1; if c>5 then break end end; return c") == 6)
		assert(run("local c=0; for i=-math.huge,math.huge,math.huge do c=c+1; if c>5 then break end end; return c") == 1)
	`), "=for_nan")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(cl); err != nil {
		t.Fatalf("numeric for NaN/Inf parity failed: %v", err)
	}
}

func TestRegistryLayoutAndDynamicGlobalsParity(t *testing.T) {
	tmpFile := t.TempDir() + "/dyn_env_chunk.lua"
	if err := os.WriteFile(tmpFile, []byte("return marker"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, noEnv := range []bool{false, true} {
		name := "default"
		if noEnv {
			name = "noenv"
		}
		t.Run(name, func(t *testing.T) {
			var s *vm.State
			if noEnv {
				s = vm.NewTestStateNoEnv()
			} else {
				s = vm.NewTestState()
			}
			defer s.Close()
			str87, err := s.Intern(tmpFile)
			if err != nil {
				t.Fatal(err)
			}
			vm.MustNoErr(t, s.SetGlobalMM("TMP_CHUNK_FILE", vm.StringValue(str87)))

			cl, err := s.LoadChunk([]byte(`
				local reg = debug.getregistry()
				-- Lua 5.5.1 lua.h / lstate.c: [1]=false (ref), [2]=_G (LUA_RIDX_GLOBALS), [3]=mainthread (LUA_RIDX_MAINTHREAD)
				assert(reg[1] == false, "expected reg[1] == false, got " .. tostring(reg[1]))
				assert(reg[2] == _G, "expected reg[2] == _G")
				local main, ismain = coroutine.running()
				assert(ismain and reg[3] == main, "expected reg[3] == main thread")

				local co = coroutine.create(function()
					local cur, isM = coroutine.running()
					assert(not isM and reg[3] == main and reg[3] ~= cur, "reg[3] must stay main thread inside coroutine")
				end)
				local ok, cerr = coroutine.resume(co)
				assert(ok, cerr)

				-- Replacing reg[2] dynamically redirects load / loadfile / dofile default _ENV
				local oldG = reg[2]
				local collected = false
				local replacedEnv = setmetatable({marker = 99}, {
					__gc = function() collected = true end,
				})
				reg[2] = replacedEnv
				assert(assert(load("return marker"))() == 99)
				assert(assert(loadfile(TMP_CHUNK_FILE))() == 99)
				assert(dofile(TMP_CHUNK_FILE) == 99)
				-- Explicit env overrides registry[2]
				assert(assert(load("return marker", "=exp", "t", {marker = 7}))() == 7)

				-- Non-table and nil values in reg[2] are also passed verbatim as _ENV
				reg[2] = "not_a_table"
				assert(assert(load("return _ENV"))() == "not_a_table")
				reg[2] = nil
				assert(assert(load("return _ENV"))() == nil)

				-- Restore and ensure replacedEnv is collectable (not pinned by any obsolete root)
				reg[2] = oldG
				replacedEnv = nil
				collectgarbage("collect")
				assert(collected, "replaced global environment table must be collected")
				assert(assert(load("return _G == _ENV"))() == true)
			`), "=reg_layout")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Call(cl); err != nil {
				t.Fatalf("registry layout & dynamic globals test failed: %v", err)
			}

			// Also verify Go State.LoadChunk / GlobalEnv / GetGlobal / GetGlobalMM observe registry[2] replacement.
			alt, err := s.NewTable(0, 1)
			if err != nil {
				t.Fatal(err)
			}
			str88, err := s.Intern("marker")
			if err != nil {
				t.Fatal(err)
			}
			vm.MustNoErr(t, alt.RawSetStr(s, str88, vm.IntValue(123)))
			vm.MustNoErr(t, s.Registry().RawSetInt(s, 2, vm.TableValue(alt)))
			if s.GlobalEnv() != alt {
				t.Fatalf("GlobalEnv() did not reflect updated registry[2]")
			}
			if got := vm.GetGlobalRaw(s, "marker"); !got.IsInt() || got.Int() != 123 {
				t.Fatalf("GetGlobal(marker) = %v, want 123", got)
			}
			if got, err := s.GetGlobalMM("marker"); err != nil || !got.IsInt() || got.Int() != 123 {
				t.Fatalf("GetGlobalMM(marker) = (%v, %v), want (123, nil)", got, err)
			}
			c2, err := s.LoadChunk([]byte(`return marker`), "=go_load")
			if err != nil {
				t.Fatal(err)
			}
			res, err := s.Call(c2)
			if err != nil || len(res) != 1 || !res[0].IsInt() || res[0].Int() != 123 {
				t.Fatalf("LoadChunk after registry[2] swap returned (%v, %v), want (123, nil)", res, err)
			}
		})
	}
}

func TestOPClosureStoresBeforeFinalizerGrowsStack(t *testing.T) {
	s := vm.NewTestState()
	defer s.Close()

	cl, err := s.LoadChunk([]byte(`
		local function grow(n)
			if n <= 0 then return 0 end
			local a, b, c, d, e, f, g, h = 1, 2, 3, 4, 5, 6, 7, 8
			return grow(n - 1) + a - a + b - b + c - c + d - d + e - e + f - f + g - g + h - h
		end
		local finRan = 0
		for i = 1, 32 do
			setmetatable({}, {
				__gc = function()
					finRan = finRan + 1
					grow(180) -- forces active thread stack reallocation during GC
				end
			})
		end
		-- Arm GC threshold to fire frequently while allocating closures in OP_CLOSURE.
		collectgarbage("param", "pause", 100)
		collectgarbage("param", "stepsize", 1)
		local sum = 0
		for i = 1, 2000 do
			local x = i
			local f = function() return x end
			sum = sum + f()
		end
		return sum, finRan
	`), "=closure_gc_stack_grow")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil {
		t.Fatalf("OP_CLOSURE with stack-growing __gc failed: %v", err)
	}
	wantSum := int64(2000 * 2001 / 2)
	gotSum, ok1 := res[0].ToInt()
	gotFin, ok2 := res[1].ToInt()
	if len(res) != 2 || !ok1 || !ok2 || gotSum != wantSum || gotFin == 0 {
		t.Fatalf("got sum=%v finRan=%v, want sum=%d finRan>0", res[0], res[1], wantSum)
	}
}

func TestConcatAndStringOpsAccountMemoryOnce(t *testing.T) {
	s := vm.NewTestState()
	defer s.Close()
	s.SetMemoryLimit(64 * 1024 * 1024)

	cl, err := s.LoadChunk([]byte(`
		collectgarbage("stop")
		local a = string.rep("a", 50)
		local b = string.rep("b", 50)
		return function()
			return a .. b
		end, function()
			return string.reverse(a)
		end, function()
			return string.upper(a)
		end
	`), "=concat_single_account")
	if err != nil {
		t.Fatal(err)
	}
	fns, err := s.Call(cl)
	if err != nil {
		t.Fatal(err)
	}

	before := s.MemoryUsage()
	res, err := s.Call(fns[0])
	if err != nil {
		t.Fatal(err)
	}
	after := s.MemoryUsage()
	delta := after - before
	if len(res) != 1 || len(s.StringData(s.AsString(res[0]))) != 100 {
		t.Fatalf("unexpected concat result: %v", res)
	}
	// 100-byte string header + payload should be accounted once (~148B-176B), never double-counted (~296B+).
	if delta > 220 {
		t.Fatalf("concat double-accounted string memory: before=%d after=%d delta=%d", before, after, delta)
	}

	beforeRev := s.MemoryUsage()
	if _, err := s.Call(fns[1]); err != nil {
		t.Fatal(err)
	}
	if deltaRev := s.MemoryUsage() - beforeRev; deltaRev > 160 {
		t.Fatalf("string.reverse double-accounted string memory: delta=%d", deltaRev)
	}

	beforeUp := s.MemoryUsage()
	if _, err := s.Call(fns[2]); err != nil {
		t.Fatal(err)
	}
	if deltaUp := s.MemoryUsage() - beforeUp; deltaUp > 160 {
		t.Fatalf("string.upper double-accounted string memory: delta=%d", deltaUp)
	}
}
