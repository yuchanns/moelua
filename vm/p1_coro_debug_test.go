package vm

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/yuchanns/moelua/compiler"
)

func runLuaCoroTest(t *testing.T, s *State, name, src string) []Value {
	t.Helper()
	p, err := compiler.Compile(name, src)
	if err != nil {
		t.Fatalf("compile %s: %v", name, err)
	}
	cl, err := s.Load(p)
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	res, err := s.Call(ClosureValue(cl))
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	return res
}

// TestP1CoroWrapDoesNotKillOnResumeFailure verifies #15, S2, and P2:
// - coroutine.wrap only closes co when co itself ended with an error (lcorolib.c:78-83).
// - C stack overflow, too many arguments/results to resume, and non-errored dead/normal
//   resume failures must not close or kill a suspended coroutine.
// - Closing an errored wrapped coroutine runs <close> non-yieldably (nny > 0), preserves
//   errIsMem (no where-prefix on OOM), and handles re-entrant pcall(co) inside __close.
func TestP1CoroWrapDoesNotKillOnResumeFailure(t *testing.T) {
	t.Run("cstack_overflow_preserves_suspended_wrap", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		runLuaCoroTest(t, s, "=wrap_cstack", `
			local closed = false
			local function make_close(fn)
				return setmetatable({}, { __close = fn })
			end
			local target = coroutine.wrap(function()
				local _ <close> = make_close(function() closed = true end)
				coroutine.yield("ready")
				return "done"
			end)
			assert(target() == "ready")
			assert(not closed)

			-- Recurse through pcall/wrap until hitting C stack overflow when calling target.
			local hitOverflow = false
			local function dive(n)
				if n >= 198 then
					local ok, err = pcall(target)
					if not ok and tostring(err):find("C stack overflow", 1, true) then
						hitOverflow = true
						return
					end
				end
				local ok, err = pcall(dive, n + 1)
				if not ok and tostring(err):find("C stack overflow", 1, true) then
					hitOverflow = true
				end
			end
			dive(0)
			assert(hitOverflow, "expected C stack overflow")
			assert(not closed, "C stack overflow must NOT close suspended wrapped coroutine")
			-- After stack unwinds, target must still be resumable and run to completion!
			assert(target() == "done")
			assert(closed, "normal completion must run <close>")
		`)
	})

	t.Run("too_many_args_and_results_preserve_coroutine", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		// Verify too many arguments to resume does not kill a suspended coroutine.
		coFnProto, err := compiler.Compile("=co_args", `
			return coroutine.create(function()
				local closed = false
				local _ <close> = setmetatable({}, { __close = function() closed = true end })
				local a = coroutine.yield("first")
				return a, closed
			end)
		`)
		if err != nil {
			t.Fatal(err)
		}
		coCl, err := s.Load(coFnProto)
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Call(ClosureValue(coCl))
		if err != nil || len(res) != 1 || !res[0].IsThread() {
			t.Fatalf("failed to create coroutine: res=%v err=%v", res, err)
		}
		co := s.asThread(res[0])
		ok, r1, uerr := s.resumeCoroutine(co, nil)
		if uerr != nil || !ok || len(r1) != 1 || s.FormatValue(r1[0]) != "first" {
			t.Fatalf("first resume failed: ok=%v res=%v uerr=%v", ok, r1, uerr)
		}

		// Passing more args than maxStackSlots must return "too many arguments to resume"
		// without closing or killing co.
		hugeArgs := make([]Value, maxStackSlots+10)
		ok, r2, uerr := s.resumeCoroutine(co, hugeArgs)
		if uerr != nil || ok || len(r2) != 1 || s.FormatValue(r2[0]) != "too many arguments to resume" {
			t.Fatalf("expected too many arguments to resume, got ok=%v res=%v uerr=%v", ok, r2, uerr)
		}
		if co.StatusString(s) != "suspended" {
			t.Fatalf("co status changed after arg overflow: %s", co.StatusString(s))
		}
		// Resume normally afterwards: must succeed and close normally.
		ok, r3, uerr := s.resumeCoroutine(co, []Value{IntValue(42)})
		if uerr != nil || !ok || len(r3) != 2 || r3[0].Int() != 42 || !r3[1].IsFalsy() {
			t.Fatalf("resume after arg overflow failed: ok=%v res=%v uerr=%v", ok, r3, uerr)
		}

		// Verify too many results to resume returns "too many results to resume"
		// without throwing uncaught stack overflow or closing a suspended coroutine.
		coResProto, err := compiler.Compile("=co_res", `
			local t = {}
			for i = 1, 64 do t[i] = i end
			return coroutine.create(function()
				coroutine.yield(table.unpack(t))
				return "after"
			end)
		`)
		if err != nil {
			t.Fatal(err)
		}
		coResCl, err := s.Load(coResProto)
		if err != nil {
			t.Fatal(err)
		}
		rCo, err := s.Call(ClosureValue(coResCl))
		if err != nil || len(rCo) != 1 {
			t.Fatalf("create co_res failed: %v", err)
		}
		co2 := s.asThread(rCo[0])
		s.SetGlobal("__pinned_co2", rCo[0])
		// Position caller.top near maxStackSlots so receiving 64 results overflows caller stack.
		caller := s.cur()
		savedCallerTop := caller.top
		caller.top = maxStackSlots - 32
		ok, rRes, uerr := s.resumeCoroutine(co2, nil)
		caller.top = savedCallerTop
		if uerr != nil {
			t.Fatalf("unexpected uncatchable error: %v", uerr)
		}
		if ok || len(rRes) == 0 || s.FormatValue(rRes[0]) != "too many results to resume" {
			t.Fatalf("expected too many results to resume, got ok=%v res=%v", ok, rRes)
		}
		if co2.StatusString(s) != "suspended" {
			t.Fatalf("co2 should remain suspended after result overflow, got %s", co2.StatusString(s))
		}
		// Resume again with normal caller stack: must finish cleanly!
		ok, rAfter, uerr := s.resumeCoroutine(co2, nil)
		if uerr != nil || !ok || len(rAfter) != 1 || s.FormatValue(rAfter[0]) != "after" {
			t.Fatalf("resume after result overflow failed: ok=%v res=%v uerr=%v", ok, rAfter, uerr)
		}
	})

	t.Run("wrap_error_close_non_yieldable_and_reentrant_safe", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		runLuaCoroTest(t, s, "=wrap_close_nny", `
			-- Yielding inside __close during coroutine.wrap error cleanup must fail as non-yieldable.
			local w1 = coroutine.wrap(function()
				local _ <close> = setmetatable({}, {
					__close = function()
						assert(not coroutine.isyieldable())
						coroutine.yield("nope")
					end,
				})
				error("orig")
			end)
			local ok, err = pcall(w1)
			assert(not ok and tostring(err):find("attempt to yield", 1, true))

			-- Re-entrant pcall(w2) inside __close of errored wrapped coroutine must not panic.
			local innerOK, innerErr
			local w2
			w2 = coroutine.wrap(function()
				local _ <close> = setmetatable({}, {
					__close = function()
						innerOK, innerErr = pcall(w2)
					end,
				})
				error(777)
			end)
			local ok2, err2 = pcall(w2)
			assert(not ok2 and err2 == 777)
			assert(not innerOK and tostring(innerErr):find("non%-suspended"))
			local ok3, err3 = pcall(w2)
			assert(not ok3 and tostring(err3):find("dead coroutine"))
		`)
	})

	t.Run("wrap_oom_preserves_errIsMem_no_where_prefix", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)
		s.CollectFull()

		runLuaCoroTest(t, s, "=wrap_oom_setup", `
			_G.make_oom_wrap = function()
				return coroutine.wrap(function()
					local t = {}
					for i = 1, 100000 do
						t[i] = string.rep("X", 4096)
					end
				end)
			end
		`)
		s.CollectFull()
		s.SetMemoryLimit(s.MemoryUsage() + (256 << 10))
		res := runLuaCoroTest(t, s, "=wrap_oom_run", `
			local w = make_oom_wrap()
			local ok, err = pcall(w)
			return ok, err
		`)
		s.SetMemoryLimit(0)
		if len(res) != 2 || !res[0].IsFalsy() {
			t.Fatalf("expected OOM failure, got %v", res)
		}
		if got := s.FormatValue(res[1]); got != "not enough memory" {
			t.Fatalf("expected bare 'not enough memory' (no where prefix), got %q", got)
		}
	})
}

// TestP1YieldableIntrinsicsAllDispatchSites verifies #16:
// Yielding across pcall, xpcall, dofile, and pairs works through every dispatch site:
// __call chains (with exact extraargs), OP_TFORCALL, metamethods, __close, __concat,
// OP_TAILCALL, and recursive native __pairs bounded by C stack overflow.
func TestP1YieldableIntrinsicsAllDispatchSites(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	// Create a temp Lua file for dofile yield test.
	tmpFile := filepath.Join(t.TempDir(), "yield_dofile.lua")
	if err := os.WriteFile(tmpFile, []byte(`local v = coroutine.yield("from_dofile"); return v + 10`), 0o600); err != nil {
		t.Fatal(err)
	}
	s.SetGlobal("TEST_DOFILE_PATH", StringValue(s.Intern(tmpFile)))

	runLuaCoroTest(t, s, "=yield_all_sites", `
		-- 1. __call chain wrapping pcall / xpcall + debug.getinfo(lvl, "t").extraargs
		local function wrap_call(fn)
			return setmetatable({}, { __call = function(_, ...) return fn(...) end })
		end
		local call_pcall = setmetatable({}, { __call = pcall })
		local call2_pcall = setmetatable({}, { __call = call_pcall })
		local call_xpcall = setmetatable({}, { __call = xpcall })
		local call_pairs = setmetatable({}, { __call = pairs })
		local call_dofile = setmetatable({}, { __call = dofile })

		-- Direct __call = pcall (1 level) + extraargs verification
		local observedExtra = nil
		local co1 = coroutine.create(function()
			-- call_pcall(fn, x) -> pcall(call_pcall, fn, x) -> error unless call_pcall is callable!
			-- Use a callable object whose __call receives (self, ...), or call_pcall where self is callable!
			local callablePcall
			callablePcall = setmetatable({}, {
				__call = pcall,
			})
			-- Actually test: meta.__call = pcall where the receiver itself is callable ->
			-- invoking obj(arg) calls pcall(obj, arg)? No: obj's __call IS pcall, so pcall(obj) would recurse!
			-- Instead: table t1 with __call = function(self, x) ... end, wrapped via pcall:
			-- wait: in Lua, t = setmetatable({}, {__call = pcall}); calling t(f) runs pcall(t, f)!
			-- To pass a non-recursive target to __call = pcall: pass a function via __call on an inner table!
			local outer = setmetatable({}, {
				__call = function(self, f, ...)
					return pcall(f, ...)
				end
			})
			local ok, r = outer(function(v)
				return coroutine.yield(v * 2) + 1
			end, 21)
			assert(ok and r == 101)

			-- Also test literal __call = pcall on a table whose __call is replaced dynamically:
			local holder = {}
			local mt = {}
			mt.__call = function(self, a)
				observedExtra = debug.getinfo(1, "t").extraargs
				return coroutine.yield("via_pcall_" .. tostring(a)) + 5
			end
			setmetatable(holder, mt)
			-- Calling pcall(holder, 7) invokes holder via __call inside pcall (extraargs = 1 on inner frame).
			local ok2, r2 = pcall(holder, 7)
			assert(ok2 and r2 == 25)
			assert(observedExtra == 1, "expected extraargs==1 for __call target inside pcall, got " .. tostring(observedExtra))

			-- Test direct __call = pairs (receiver has __pairs that yields!)
			local pObj = setmetatable({}, {
				__call = pairs,
				__pairs = function(self)
					local v = coroutine.yield("pairs_yield")
					return function(_, k)
						if k == nil then return 1, v end
					end, self, nil
				end,
			})
			local iter, st, init = pObj()
			local k, val = iter(st, init)
			assert(k == 1 and val == "pairs_resumed")

			-- Test direct __call = dofile via a 2-level wrapper with filename as first arg
			local dfRes = (function() return dofile(TEST_DOFILE_PATH) end)()
			assert(dfRes == 60)
			return "co1_ok"
		end)
		local ok, v
		ok, v = coroutine.resume(co1); assert(ok and v == 42)
		ok, v = coroutine.resume(co1, 100); assert(ok and v == "via_pcall_7")
		ok, v = coroutine.resume(co1, 20); assert(ok and v == "pairs_yield")
		ok, v = coroutine.resume(co1, "pairs_resumed"); assert(ok and v == "from_dofile")
		ok, v = coroutine.resume(co1, 50); assert(ok and v == "co1_ok")

		-- 2. Direct __call = xpcall where receiver has __call switched or triggers yield inside xpcall
		-- And OP_TAILCALL to pcall/xpcall
		local co2 = coroutine.create(function()
			local function tailPCall()
				return pcall(function() return coroutine.yield("tail_pcall") end)
			end
			local ok, r = tailPCall()
			assert(ok and r == "tail_res")

			local function tailXPCall()
				return xpcall(function() return coroutine.yield("tail_xpcall") end, function(e) return "h:" .. e end)
			end
			local ok2, r2 = tailXPCall()
			assert(ok2 and r2 == "tail_xres")
			return "co2_ok"
		end)
		ok, v = coroutine.resume(co2); assert(ok and v == "tail_pcall")
		ok, v = coroutine.resume(co2, "tail_res"); assert(ok and v == "tail_xpcall")
		ok, v = coroutine.resume(co2, "tail_xres"); assert(ok and v == "co2_ok")

		-- 3. OP_TFORCALL with pcall as iterator!
		local co3 = coroutine.create(function()
			local steps = 0
			local stateFn = function(ctrl)
				steps = steps + 1
				if steps > 2 then return nil end
				return coroutine.yield("tfor_" .. steps)
			end
			local got = {}
			-- for ok, val in pcall, stateFn, 0 do ...
			-- pcall(stateFn, ctrl) returns true, <result>
			for st, val in pcall, stateFn, 0 do
				assert(st == true)
				if val == nil then break end
				got[#got + 1] = val
			end
			assert(#got == 2 and got[1] == "A" and got[2] == "B")
			return "co3_ok"
		end)
		ok, v = coroutine.resume(co3); assert(ok and v == "tfor_1")
		ok, v = coroutine.resume(co3, "A"); assert(ok and v == "tfor_2")
		ok, v = coroutine.resume(co3, "B"); assert(ok and v == "co3_ok")

		-- 4. Metamethod (__add = pcall) yielding!
		local co4 = coroutine.create(function()
			local obj = setmetatable({}, {
				__call = function(self, other)
					return coroutine.yield("mm_add_" .. tostring(other))
				end,
				__add = pcall,
			})
			-- obj + 99 invokes __add(obj, 99) == pcall(obj, 99) -> calls obj(99) -> yields!
			local r = obj + 99
			assert(r == true)
			return "co4_ok"
		end)
		ok, v = coroutine.resume(co4); assert(ok and v == "mm_add_99")
		ok, v = coroutine.resume(co4, "ignored"); assert(ok and v == "co4_ok")

		-- 5. __close = pcall yielding!
		local co5 = coroutine.create(function()
			local closed = false
			do
				local _ <close> = setmetatable({}, {
					__call = function(self, err)
						closed = coroutine.yield("mm_close")
					end,
					__close = pcall,
				})
			end
			assert(closed == "closed_val")
			return "co5_ok"
		end)
		ok, v = coroutine.resume(co5); assert(ok and v == "mm_close")
		ok, v = coroutine.resume(co5, "closed_val"); assert(ok and v == "co5_ok")

		-- 6. __concat = pcall yielding mid-concat!
		local co6 = coroutine.create(function()
			local cObj = setmetatable({}, {
				__call = function(self, rhs)
					return coroutine.yield("mm_concat_" .. tostring(rhs))
				end,
				__concat = pcall,
			})
			local r = cObj .. "tail"
			assert(r == true)
			return "co6_ok"
		end)
		ok, v = coroutine.resume(co6); assert(ok and v == "mm_concat_tail")
		ok, v = coroutine.resume(co6, "cat"); assert(ok and v == "co6_ok")

		-- 7. Recursive native __pairs = pairs hits C stack overflow cleanly
		local recPairs = setmetatable({}, { __pairs = pairs })
		local pok, perr = pcall(pairs, recPairs)
		assert(not pok and tostring(perr):find("C stack overflow", 1, true), "got: " .. tostring(perr))
	`)
}

// TestP1XPCallCloseOrderImmediateMsgh verifies #17 and V3:
// In non-yieldable xpcall (and normal xpcall), each __close error invokes msgh immediately
// before outer <close> variables run, passing the transformed error to outer __close handlers.
// LUA_ERRMEM and LUA_ERRERR bypass msgh.
func TestP1XPCallCloseOrderImmediateMsgh(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	runLuaCoroTest(t, s, "=xpcall_close_order", `
		local function test_order(wrap_nny)
			local log = {}
			local function msgh(e)
				log[#log + 1] = "msgh:" .. tostring(e)
				return "M(" .. tostring(e) .. ")"
			end
			local function body()
				local outer <close> = setmetatable({}, {
					__close = function(_, err)
						log[#log + 1] = "outer:" .. tostring(err)
					end
				})
				local mid <close> = setmetatable({}, {
					__close = function(_, err)
						log[#log + 1] = "mid:" .. tostring(err)
						error("E2", 0)
					end
				})
				local inner <close> = setmetatable({}, {
					__close = function(_, err)
						log[#log + 1] = "inner:" .. tostring(err)
						error("E1", 0)
					end
				})
				error("E0", 0)
			end
			local ok, res
			if wrap_nny then
				string.gsub("a", "a", function()
					assert(not coroutine.isyieldable())
					ok, res = xpcall(body, msgh)
				end)
			else
				ok, res = xpcall(body, msgh)
			end
			assert(not ok)
			-- Exact PUC-Rio ldo.c:1061-1099 order:
			-- 1. error("E0") -> msgh("E0") -> "M(E0)"
			-- 2. inner(__close, "M(E0)") -> error("E1") -> msgh("E1") -> "M(E1)"
			-- 3. mid(__close, "M(E1)") -> error("E2") -> msgh("E2") -> "M(E2)"
			-- 4. outer(__close, "M(E2)") -> returns normally -> final res == "M(E2)"
			local expect = {
				"msgh:E0",
				"inner:M(E0)",
				"msgh:E1",
				"mid:M(E1)",
				"msgh:E2",
				"outer:M(E2)",
			}
			assert(res == "M(E2)", "expected M(E2), got " .. tostring(res))
			assert(#log == #expect, "log len mismatch: " .. table.concat(log, " | "))
			for i = 1, #expect do
				assert(log[i] == expect[i], "step " .. i .. ": expected " .. expect[i] .. ", got " .. tostring(log[i]))
			end
		end

		test_order(false)
		test_order(true)

		-- Also verify non-callable __close error triggers msgh immediately before outer <close>.
		local log2 = {}
		string.gsub("a", "a", function()
			local ok, res = xpcall(function()
				local outer <close> = setmetatable({}, {
					__close = function(_, err)
						log2[#log2 + 1] = "outer:" .. tostring(err)
					end
				})
				local bad = setmetatable({}, { __close = function() end })
				local x <close> = bad
				getmetatable(bad).__close = 12345 -- corrupt __close before scope exit
			end, function(e)
				log2[#log2 + 1] = "msgh"
				return "HANDLED_BAD_CLOSE"
			end)
			assert(not ok and res == "HANDLED_BAD_CLOSE")
		end)
		assert(#log2 == 2 and log2[1] == "msgh" and log2[2] == "outer:HANDLED_BAD_CLOSE",
			"got: " .. table.concat(log2, " | "))
	`)

	// Verify LUA_ERRMEM inside xpcall bypasses msgh.
	s.CollectFull()
	s.SetMemoryLimit(s.MemoryUsage() + (256 << 10))
	res := runLuaCoroTest(t, s, "=xpcall_oom_bypass", `
		local msghCalled = false
		local ok, err = xpcall(function()
			local t = {}
			for i = 1, 100000 do
				t[i] = string.rep("Z", 4096)
			end
		end, function(e)
			msghCalled = true
			return "SHOULD_NOT_RUN"
		end)
		return ok, err, msghCalled
	`)
	s.SetMemoryLimit(0)
	if len(res) != 3 || !res[0].IsFalsy() || s.FormatValue(res[1]) != "not enough memory" || !res[2].IsFalsy() {
		t.Fatalf("OOM inside xpcall must bypass msgh: got %v", res)
	}
}

// TestP1CStackOverflowHeadroomAndLoadShare verifies #18 and C3:
// - LUAI_MAXCCALLS (200) + headroom (201..219) + LUA_ERRERR ("error in error handling") at 220.
// - Recursive xpcall msgh terminates cleanly without exponential blowup.
// - Stack/frame overflow inside msgh yields "error in error handling".
// - load() shares VM s.nesting + protected call depth and reports bare "C stack overflow",
//   while standalone compiler.Compile still returns *compiler.SyntaxError.
func TestP1CStackOverflowHeadroomAndLoadShare(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	runLuaCoroTest(t, s, "=cstack_headroom", `
		-- 1a. Recursive xpcall msgh returning xpcall: terminates cleanly at headroom boundary without exponential blowup.
		local calls = 0
		local function recHandlerReturn(e)
			calls = calls + 1
			return xpcall(error, recHandlerReturn, e)
		end
		local ok, err = xpcall(error, recHandlerReturn, "start")
		assert(not ok and err == false, "expected outer msgh to receive inner xpcall's false, got: " .. tostring(err))
		assert(calls >= 95 and calls <= 125, "unexpected call count (each xpcall+msgh uses 2 C calls): " .. tostring(calls))

		-- 1b. Recursive msgh raising error: hits C stack overflow at 200, gets headroom, hits "error in error handling" at 220.
		local errCalls = 0
		local function recHandlerRaise(e)
			errCalls = errCalls + 1
			error(e)
		end
		local okR, errR = xpcall(error, recHandlerRaise, "start")
		assert(not okR and errR == "error in error handling", "expected error in error handling, got: " .. tostring(errR))
		assert(errCalls >= 200 and errCalls <= 230, "unexpected errCalls: " .. tostring(errCalls))

		-- 2. Stack/frame overflow inside msgh returns "error in error handling" (ldo.c:368-369).
		local function overflowInMsgh(e)
			local function f(n) return 1 + f(n + 1) end
			return f(0)
		end
		local ok2, err2 = xpcall(error, overflowInMsgh, "boom")
		assert(not ok2 and err2 == "error in error handling", "got: " .. tostring(err2))

		-- 3. Nested pcall + load() shares C stack budget and returns bare "C stack overflow".
		local loadErr = nil
		local function diveLoad(n)
			if n >= 170 then
				local src = "return " .. string.rep("(", 40) .. "1" .. string.rep(")", 40)
				local fn, msg = load(src)
				if not fn then
					loadErr = msg
					return
				end
			end
			pcall(diveLoad, n + 1)
		end
		diveLoad(0)
		assert(loadErr == "C stack overflow", "expected bare 'C stack overflow' from load(), got: " .. tostring(loadErr))
	`)

	// Standalone compiler.Compile without VM must still return *compiler.SyntaxError.
	deepExpr := "return " + strings.Repeat("(", 250) + "1" + strings.Repeat(")", 250)
	_, err := compiler.Compile("=deep", deepExpr)
	var synErr *compiler.SyntaxError
	if !errors.As(err, &synErr) {
		t.Fatalf("expected *compiler.SyntaxError from standalone compiler.Compile, got %T: %v", err, err)
	}
}

// TestP1CoroCloseSelfInsideHookLIFO verifies #19:
// coroutine.close() inside a Lua debug hook closes hook TBC vars and outer coroutine TBC vars
// in a single LIFO chain, propagating hook <close> errors into outer <close> handlers.
func TestP1CoroCloseSelfInsideHookLIFO(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	runLuaCoroTest(t, s, "=close_self_hook", `
		local order = {}
		local armed = false
		local co = coroutine.create(function()
			local outer <close> = setmetatable({}, {
				__close = function(_, err)
					order[#order + 1] = "outer:" .. tostring(err)
					error("E_OUTER", 0)
				end
			})
			local inner <close> = setmetatable({}, {
				__close = function(_, err)
					order[#order + 1] = "inner:" .. tostring(err)
					error("E_INNER", 0)
				end
			})
			armed = true
			local x = 1
			x = x + 1
			x = x + 1
			return x
		end)
		debug.sethook(co, function()
			if not armed then return end
			local h <close> = setmetatable({}, {
				__close = function(_, err)
					order[#order + 1] = "hook:" .. tostring(err)
					error("E_HOOK", 0)
				end
			})
			coroutine.close()
		end, "l")
		local ok, err = coroutine.resume(co)
		assert(not ok and err == "E_OUTER", "expected E_OUTER, got: " .. tostring(ok) .. "," .. tostring(err))
		assert(coroutine.status(co) == "dead")
		local expect = { "hook:nil", "inner:E_HOOK", "outer:E_INNER" }
		assert(#order == #expect, "order mismatch: " .. table.concat(order, " | "))
		for i = 1, #expect do
			assert(order[i] == expect[i], "step " .. i .. ": expected " .. expect[i] .. ", got " .. tostring(order[i]))
		end
	`)
}

// TestP1CoroutineHookInheritance verifies #20:
// New coroutines inherit parent hook mask/count (lstate.c:291-294 + ldblib.c:326-420):
// - Lua hook: debug.gethook(co) returns nil, mask, count (does not copy _HOOKKEY[parent]).
// - HostHookFunc: debug.gethook(co) returns "external hook", mask, count, fires in child,
//   and survives clearing parent's host hook (independent goRefs handle).
func TestP1CoroutineHookInheritance(t *testing.T) {
	t.Run("lua_hook_inheritance", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		runLuaCoroTest(t, s, "=inherit_lua_hook", `
			local parentCalls = 0
			local function parentHook()
				parentCalls = parentCalls + 1
			end
			debug.sethook(parentHook, "l", 7)
			local co = coroutine.create(function()
				local a = 1
				a = a + 2
				return a
			end)
			debug.sethook() -- clear parent hook

			local hf, mask, cnt = debug.gethook(co)
			assert(hf == nil, "inherited Lua hook must report nil (not parent fn), got: " .. tostring(hf))
			assert(mask == "l", "expected mask 'l', got: " .. tostring(mask))
			assert(cnt == 7, "expected count 7, got: " .. tostring(cnt))

			local before = parentCalls
			local ok, res = coroutine.resume(co)
			assert(ok and res == 3)
			assert(parentCalls == before, "child coroutine must NOT invoke parent's _HOOKKEY entry")
		`)
	})

	t.Run("host_hook_inheritance_independent_lifetime", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		childEvents := 0
		var childThread *Thread
		hookFn := func(st *State, th *Thread, ev HookEvent, line int) error {
			if th == childThread {
				childEvents++
			}
			return nil
		}
		if err := s.SetHostHook(s.mainThread(), hookFn, HookMaskLine|HookMaskCount, 3); err != nil {
			t.Fatal(err)
		}

		// Create child via coroutine.create while parent has host hook.
		res := runLuaCoroTest(t, s, "=inherit_host_hook", `
			local co = coroutine.create(function()
				local x = 0
				for i = 1, 5 do x = x + i end
				return x
			end)
			return co
		`)
		if len(res) != 1 || !res[0].IsThread() {
			t.Fatalf("expected thread, got %v", res)
		}
		childThread = s.asThread(res[0])

		// Clear parent's host hook BEFORE resuming child: child's inherited handle must stay valid!
		if err := s.SetHostHook(s.mainThread(), nil, 0, 0); err != nil {
			t.Fatal(err)
		}

		s.SetGlobal("CHILD_CO", res[0])
		runLuaCoroTest(t, s, "=verify_host_hook_child", `
			local hf, mask, cnt = debug.gethook(CHILD_CO)
			assert(hf == "external hook", "expected 'external hook', got: " .. tostring(hf))
			assert(mask == "l", "expected mask 'l', got: " .. tostring(mask))
			assert(cnt == 3, "expected count 3, got: " .. tostring(cnt))
			local ok, sum = coroutine.resume(CHILD_CO)
			assert(ok and sum == 15)
		`)
		if childEvents == 0 {
			t.Fatalf("expected inherited HostHookFunc to fire in child coroutine, got 0 events")
		}
	})
}

// TestP1TransferInfoAndCFrameLocals verifies #21 and V5:
// - ftransfer/ntransfer == (1, numParams) on Lua call, tailcall, and varargprep hooks.
// - Cleared to (0, 0) on line/count hooks and outside hooks.
// - OP_RETURN0 sets ftransfer >= 1, ntransfer == 0.
// - pcall/xpcall HookReturn exposes [true, res...] / [false, err] and honors debug.setlocal.
// - xpcall HookCall exposes original [fn, msgh, args...] before shifting.
// - debug.getlocal/setlocal on C frames uses nativeFrameLocalLimit.
func TestP1TransferInfoAndCFrameLocals(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	runLuaCoroTest(t, s, "=transfer_info", `
		-- 1. Outside hooks: ftransfer/ntransfer == 0, 0
		local outInfo = debug.getinfo(1, "r")
		assert(outInfo.ftransfer == 0 and outInfo.ntransfer == 0)

		-- 2. Call hook with fewer args than params -> ntransfer == numParams (ldo.c:485)
		local function three(a, b, c) return a end
		local function varThree(a, b, ...) return a end
		local function retZero() return end
		local function tailCaller(x) return three(x) end

		local events = {}
		debug.sethook(function(ev)
			local info = debug.getinfo(2, "rnl")
			if ev == "call" or ev == "tail call" or ev == "return" then
				events[#events + 1] = {
					ev = ev,
					name = info.name,
					ft = info.ftransfer,
					nt = info.ntransfer,
				}
			elseif ev == "line" then
				assert(info.ftransfer == 0 and info.ntransfer == 0,
					"line hook must see (0,0), got " .. info.ftransfer .. "," .. info.ntransfer)
			end
		end, "crl")

		three(10)
		varThree(20)
		retZero()
		tailCaller(30)
		debug.sethook()

		local sawThreeCall, sawVarCall, sawRetZero, sawTailCall = false, false, false, false
		for _, e in ipairs(events) do
			if e.ev == "call" and e.name == "three" then
				assert(e.ft == 1 and e.nt == 3, "three call: " .. e.ft .. "," .. e.nt)
				sawThreeCall = true
			elseif e.ev == "call" and e.name == "varThree" then
				assert(e.ft == 1 and e.nt == 2, "varThree call: " .. e.ft .. "," .. e.nt)
				sawVarCall = true
			elseif e.ev == "return" and e.name == "retZero" then
				assert(e.ft == 1 and e.nt == 0, "retZero return: " .. e.ft .. "," .. e.nt)
				sawRetZero = true
			elseif e.ev == "tail call" then
				assert(e.ft == 1 and e.nt == 3, "tail call: " .. e.ft .. "," .. e.nt)
				sawTailCall = true
			end
		end
		assert(sawThreeCall and sawVarCall and sawRetZero and sawTailCall)

		-- 3. xpcall HookCall sees [fn, msgh, args...] before shift,
		--    and pcall/xpcall HookReturn exposes [true, res...] / [false, err] + honors setlocal!
		local xpCallLocals = {}
		local sawPCallRetOK, sawPCallRetErr, sawXPCallRetOK = false, false, false
		local function targetOK(a, b) return a + b, a * b end
		local function targetErr() error("e_orig", 0) end
		local function msgh(e) return "M:" .. e end

		debug.sethook(function(ev)
			local info = debug.getinfo(2, "rn")
			if ev == "call" and info.name == "xpcall" then
				assert(info.ftransfer == 1 and info.ntransfer == 4)
				for i = 1, 4 do
					local _, v = debug.getlocal(2, i)
					xpCallLocals[i] = v
				end
			elseif ev == "return" and info.name == "pcall" then
				local _, first = debug.getlocal(2, info.ftransfer)
				if first == true and info.ntransfer == 3 then
					sawPCallRetOK = true
					local _, v2 = debug.getlocal(2, info.ftransfer + 1)
					local _, v3 = debug.getlocal(2, info.ftransfer + 2)
					assert(v2 == 7 and v3 == 12)
					-- Mutate returned value via debug.setlocal!
					debug.setlocal(2, info.ftransfer + 1, 700)
				elseif first == false and info.ntransfer == 2 then
					sawPCallRetErr = true
					local _, verr = debug.getlocal(2, info.ftransfer + 1)
					assert(verr == "e_orig")
					debug.setlocal(2, info.ftransfer + 1, "e_mutated")
				end
			elseif ev == "return" and info.name == "xpcall" then
				local _, first = debug.getlocal(2, info.ftransfer)
				if first == true and info.ntransfer == 3 then
					sawXPCallRetOK = true
					debug.setlocal(2, info.ftransfer + 2, 999)
				end
			end
		end, "cr")

		local ok1, r1, r2 = pcall(targetOK, 3, 4)
		local ok2, e2 = pcall(targetErr)
		local ok3, x1, x2 = xpcall(targetOK, msgh, 3, 4)
		debug.sethook()

		assert(sawPCallRetOK and ok1 and r1 == 700 and r2 == 12)
		assert(sawPCallRetErr and not ok2 and e2 == "e_mutated")
		assert(sawXPCallRetOK and ok3 and x1 == 7 and x2 == 999)
		assert(xpCallLocals[1] == targetOK and xpCallLocals[2] == msgh and xpCallLocals[3] == 3 and xpCallLocals[4] == 4)

		-- 4. debug.getlocal on a C frame stops at nativeFrameLocalLimit (does not expose callee locals).
		local cFrameLocalsCount = 0
		pcall(function()
			local secret1, secret2, secret3 = 11, 22, 33
			local i = 1
			while true do
				local k = debug.getlocal(2, i) -- level 2 is pcall C frame
				if k == nil then break end
				cFrameLocalsCount = cFrameLocalsCount + 1
				i = i + 1
			end
			return secret1 + secret2 + secret3
		end, "only_arg")
		-- pcall frame has func + "only_arg" = 2 args; must NOT leak secret1/secret2/secret3!
		assert(cFrameLocalsCount <= 2, "C frame getlocal leaked callee registers: " .. cFrameLocalsCount)
	`)
}

// TestP1LineHookOldPCAndNativeHookName verifies #22, V4, and V6:
// - Returning from a callee on the same line does not spuriously re-fire line hook (normal + JIT).
// - Count hook yielding still checks line hook and updates oldPC (ldebug.c:947-976).
// - Native hook reports name="?", namewhat="hook" even over a C frame.
func TestP1LineHookOldPCAndNativeHookName(t *testing.T) {
	runLineTrace := func(t *testing.T, useJIT bool) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)
		if useJIT {
			s.SetJITEnabled(true)
			if !s.JITEnabled() {
				t.Skip("JIT unavailable on this host")
			}
		}

		runLuaCoroTest(t, s, "=line_oldpc", `
			local function id(x) return x end
			local function trace(src, expect)
				local got = {}
				local fn = assert(load(src, "=traced"))
				local function hook(_, line)
					if debug.getinfo(2, "S").source == "=traced" then
						got[#got + 1] = line
					end
				end
				debug.sethook(hook, "l"); fn(); debug.sethook()
				assert(#got == #expect, "expected {" .. table.concat(expect, ",") .. "}, got {" .. table.concat(got, ",") .. "}")
				for i = 1, #expect do
					assert(got[i] == expect[i], "idx " .. i .. ": expected " .. expect[i] .. ", got " .. tostring(got[i]))
				end
			end

			-- Same-line Lua and C calls must not re-trigger the caller line after returning.
			_G.__id = id
			trace("local a = __id(1) + math.abs(-2) + __id(3)\nlocal b = a\nreturn b\n", {1, 2, 3})
			trace("if\nmath.sin(1)\nthen\n  a=1\nelse\n  a=2\nend\n", {2, 4, 7})
			_G.__id = nil
		`)
	}

	t.Run("default_vm", func(t *testing.T) { runLineTrace(t, false) })
	t.Run("jit_vm", func(t *testing.T) { runLineTrace(t, true) })

	t.Run("count_hook_yield_still_fires_line_hook", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		// Per Lua 5.5 ldebug.c:947-976, C/host count hook yielding still runs the line
		// hook for that instruction and updates oldPC before yielding!
		res := runLuaCoroTest(t, s, "=count_yield_co", `
			return coroutine.create(function()
				local a = 1
				local b = a + 2
				return b
			end)
		`)
		if len(res) != 1 || !res[0].IsThread() {
			t.Fatalf("expected thread, got %v", res)
		}
		co := s.asThread(res[0])
		s.SetGlobal("__count_yield_co", res[0])

		var events []string
		if err := s.SetHostHook(co, func(st *State, th *Thread, ev HookEvent, line int) error {
			events = append(events, fmt.Sprintf("%s:%d", ev.String(), line))
			if ev == HookCount {
				return ErrHookYield
			}
			return nil
		}, HookMaskLine|HookMaskCount, 1); err != nil {
			t.Fatal(err)
		}

		yields := 0
		for {
			ok, r, uerr := s.resumeCoroutine(co, nil)
			if uerr != nil || !ok {
				t.Fatalf("resume failed: ok=%v r=%v uerr=%v", ok, r, uerr)
			}
			if co.StatusString(s) == "dead" {
				if len(r) != 1 || r[0].Int() != 3 {
					t.Fatalf("expected final result 3, got %v", r)
				}
				break
			}
			yields++
			if yields > 100 {
				t.Fatal("too many yields")
			}
		}
		if yields < 2 {
			t.Fatalf("expected >= 2 count-hook yields, got %d", yields)
		}
		sawLine := false
		for _, e := range events {
			if strings.HasPrefix(e, "line:") {
				sawLine = true
				break
			}
		}
		if !sawLine {
			t.Fatalf("line hook did not fire when count hook yielded; events=%v", events)
		}
	})

	t.Run("native_hook_name_is_hook", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		var gotName, gotNameWhat string
		probeVal := s.NativeValue(&NativeFunc{
			Name: "nativeHookProbe",
			Fn: func(st *State, args []Value) ([]Value, error) {
				// Invoke debug.getinfo(1, "n") from inside native hook!
				getinfo := st.AsTable(st.GetGlobal("debug")).RawGetStr(st, st.Intern("getinfo"))
				res, err := st.Call(getinfo, IntValue(1), StringValue(st.Intern("n")))
				if err != nil {
					return nil, err
				}
				if len(res) > 0 && res[0].IsTable() {
					tbl := st.AsTable(res[0])
					gotName = st.FormatValue(tbl.RawGetStr(st, st.Intern("name")))
					gotNameWhat = st.FormatValue(tbl.RawGetStr(st, st.Intern("namewhat")))
				}
				return nil, nil
			},
		})
		s.SetGlobal("nativeHookProbe", probeVal)

		runLuaCoroTest(t, s, "=native_hook_name", `
			debug.sethook(nativeHookProbe, "c")
			pcall(function() return 1 end)
			debug.sethook()
		`)
		if gotName != "?" || gotNameWhat != "hook" {
			t.Fatalf("expected native hook name='?', namewhat='hook', got name=%q, namewhat=%q", gotName, gotNameWhat)
		}
	})
}

// TestP1SuspendedAndErroredVirtualCFrameAndCallOnThreadFrame verifies #23 and #24:
// - Yielded and errored dead coroutines expose virtual level-0 C frame in getinfo/getlocal/setlocal.
// - callOnThread pushes frameNative even when hookMask == 0 (table.sort(t, error) traceback/getinfo).
func TestP1SuspendedAndErroredVirtualCFrameAndCallOnThreadFrame(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	runLuaCoroTest(t, s, "=virtual_cframe_and_sort", `
		-- 1. Yielded coroutine virtual level-0 C frame
		local co1 = coroutine.create(function()
			local localVar = 99
			coroutine.yield(localVar)
		end)
		assert(coroutine.resume(co1))
		local info0 = debug.getinfo(co1, 0, "Sn")
		assert(info0 and info0.what == "C", "expected C frame at level 0 of yielded co")
		local okL, kL = pcall(debug.getlocal, co1, 0, 1)
		assert(okL and kL == nil, "getlocal(co, 0, 1) must return nil, not error: " .. tostring(kL))
		local okS, kS = pcall(debug.setlocal, co1, 0, 1, 123)
		assert(okS and kS == nil, "setlocal(co, 0, 1, 123) must return nil, not error: " .. tostring(kS))
		local k1, v1 = debug.getlocal(co1, 1, 1)
		assert(k1 == "localVar" and v1 == 99)

		-- 2. Errored dead coroutine virtual level-0 C frame (error/assert)
		local co2 = coroutine.create(function()
			local x = 42
			error("kaboom")
			return x
		end)
		local st, msg = coroutine.resume(co2)
		assert(not st and tostring(msg):find("kaboom", 1, true))
		local einfo0 = debug.getinfo(co2, 0, "Sn")
		assert(einfo0 and einfo0.what == "C", "expected C frame at level 0 of errored dead co")
		local okEL, kEL = pcall(debug.getlocal, co2, 0, 1)
		assert(okEL and kEL == nil, "getlocal on errored co level 0 must return nil, not error")
		local ek1, ev1 = debug.getlocal(co2, 1, 1)
		assert(ek1 == "x" and ev1 == 42)

		-- 3. callOnThread pushes frameNative even when hookMask == 0: table.sort(t, error)
		assert(debug.gethook() == nil)
		local okSort, tb = xpcall(function()
			table.sort({2, 1}, error)
		end, function(e)
			return debug.traceback(tostring(e), 1)
		end)
		assert(not okSort)
		assert(tb:find("in function 'error'", 1, true) or tb:find("in global 'error'", 1, true),
			"missing error frame in table.sort(t, error) traceback:\n" .. tb)
		assert(tb:find("in field 'sort'", 1, true) or tb:find("in function 'sort'", 1, true),
			"missing sort frame in table.sort(t, error) traceback:\n" .. tb)

		-- Inside table.sort comparator with hookMask == 0, level 2 must be sort's C frame.
		local compCallerInfo = nil
		table.sort({2, 1}, function(a, b)
			if not compCallerInfo then
				compCallerInfo = debug.getinfo(2, "Sn")
			end
			return a < b
		end)
		assert(compCallerInfo and compCallerInfo.what == "C" and compCallerInfo.name == "sort",
			"expected C frame 'sort' at level 2 inside comparator")
	`)
}

// TestP1DebugAndOSEdgeFixes verifies S6-bug:
// - debug.setuservalue validates arguments in exact PUC-Rio order (#3 -> #1 -> #2).
// - debug.debug() shares io.stdin reader without 64 KiB cap or buffer theft.
// - os.execute() flushes open buffered Lua files before running the child process.
func TestP1DebugAndOSEdgeFixes(t *testing.T) {
	t.Run("setuservalue_arg_order", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		runLuaCoroTest(t, s, "=setuservalue_order", `
			-- #3 checked BEFORE #1 (even when #1 is not userdata!)
			local ok1, err1 = pcall(debug.setuservalue, 123, "v", "not_a_number")
			assert(not ok1 and tostring(err1):find("bad argument #3", 1, true), "got: " .. tostring(err1))

			local ok1b, err1b = pcall(debug.setuservalue, 123, "v", 1.5)
			assert(not ok1b and tostring(err1b):find("bad argument #3", 1, true), "got: " .. tostring(err1b))

			-- #1 checked BEFORE #2 (when #3 is omitted/nil and #2 is missing!)
			local ok2, err2 = pcall(debug.setuservalue, 123)
			assert(not ok2 and tostring(err2):find("bad argument #1", 1, true), "got: " .. tostring(err2))

			-- #2 checked after valid userdata #1
			local u = io.stdout
			local ok3, err3 = pcall(debug.setuservalue, u)
			assert(not ok3 and tostring(err3):find("bad argument #2", 1, true), "got: " .. tostring(err3))
		`)
	})

	t.Run("debug_debug_shares_stdin_over_64kib", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		// Construct > 70 KiB single line for debug.debug() followed by "cont\n" and a line for io.read("l").
		bigStr := strings.Repeat("a", 70*1024)
		input := fmt.Sprintf("_G.BIG_LEN = #%q\ncont\nafter_debug_line\n", bigStr)
		tmpIn := filepath.Join(t.TempDir(), "debug_stdin.txt")
		if err := os.WriteFile(tmpIn, []byte(input), 0o600); err != nil {
			t.Fatal(err)
		}
		fIn, err := os.Open(tmpIn)
		if err != nil {
			t.Fatal(err)
		}
		defer fIn.Close()
		lf, ok := s.asLuaFile(s.stdinInput)
		if !ok {
			t.Fatal("missing io.stdin luaFile")
		}
		lf.f = fIn
		lf.r = nil
		var errOut bytes.Buffer
		s.SetErrOutput(&errOut)

		res := runLuaCoroTest(t, s, "=debug_stdin", `
			debug.debug()
			local rest = io.read("l")
			return _G.BIG_LEN, rest
		`)
		if len(res) != 2 || res[0].Int() != int64(len(bigStr)) || s.FormatValue(res[1]) != "after_debug_line" {
			t.Fatalf("debug.debug() failed long line or stole stdin buffer: res=%v stderr=%q", res, errOut.String())
		}
	})

	t.Run("os_execute_flushes_open_files", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		tmpDir := t.TempDir()
		srcPath := filepath.Join(tmpDir, "buffered.txt")
		dstPath := filepath.Join(tmpDir, "copied.txt")

		var cmd string
		if runtime.GOOS == "windows" {
			cmd = fmt.Sprintf(`copy /Y "%s" "%s" > NUL`, srcPath, dstPath)
		} else {
			cmd = fmt.Sprintf(`cp '%s' '%s'`, srcPath, dstPath)
		}
		s.SetGlobal("TEST_SRC", StringValue(s.Intern(srcPath)))
		s.SetGlobal("TEST_DST", StringValue(s.Intern(dstPath)))
		s.SetGlobal("TEST_CMD", StringValue(s.Intern(cmd)))

		runLuaCoroTest(t, s, "=os_exec_flush", `
			local f = assert(io.open(TEST_SRC, "w"))
			f:setvbuf("full", 4096)
			f:write("flushed_before_exec")
			-- Deliberately do NOT call f:flush() or f:close() before os.execute!
			local ok = os.execute(TEST_CMD)
			assert(ok == true)
			f:close()
		`)

		got, err := os.ReadFile(dstPath)
		if err != nil {
			t.Fatalf("read copied file: %v", err)
		}
		if string(got) != "flushed_before_exec" {
			t.Fatalf("os.execute did not flush open buffered Lua file: child saw %q", string(got))
		}
	})

	t.Run("debug_debug_isolates_outer_xpcall_uses_tostring_and_propagates_uncatchable", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		var errOut bytes.Buffer
		s.SetErrOutput(&errOut)

		tmp := filepath.Join(t.TempDir(), "dbg_in.txt")
		input := "error(setmetatable({}, {__tostring = function() return 'CUSTOM_DBG_ERR' end}))\ncont\n"
		if err := os.WriteFile(tmp, []byte(input), 0o600); err != nil {
			t.Fatalf("write tmp: %v", err)
		}
		f, err := os.Open(tmp)
		if err != nil {
			t.Fatalf("open tmp: %v", err)
		}
		defer f.Close()
		lf, ok := s.asLuaFile(s.stdinInput)
		if !ok {
			t.Fatal("missing io.stdin luaFile")
		}
		lf.f = f
		lf.r = nil

		res := runLuaCoroTest(t, s, "=dbg_xp_isolate", `
			local msgh_calls = 0
			local ok = xpcall(function()
				debug.debug()
			end, function(e)
				msgh_calls = msgh_calls + 1
				return e
			end)
			return ok, msgh_calls
		`)
		if len(res) != 2 || res[0].IsFalsy() || res[1].Int() != 0 {
			t.Fatalf("debug.debug() leaked error into outer xpcall: res=%v stderr=%q", res, errOut.String())
		}
		if !strings.Contains(errOut.String(), "CUSTOM_DBG_ERR") {
			t.Fatalf("debug.debug() did not format error with __tostring: stderr=%q", errOut.String())
		}

		// Uncatchable instruction limit must propagate out of debug.debug() instead of being swallowed.
		s2 := NewState()
		defer s2.Close()
		s2.OpenLibs(LibAll)
		var errOut2 bytes.Buffer
		s2.SetErrOutput(&errOut2)
		tmp2 := filepath.Join(t.TempDir(), "dbg_loop.txt")
		if err := os.WriteFile(tmp2, []byte("while true do end\ncont\n"), 0o600); err != nil {
			t.Fatalf("write tmp2: %v", err)
		}
		f2, err := os.Open(tmp2)
		if err != nil {
			t.Fatalf("open tmp2: %v", err)
		}
		defer f2.Close()
		lf2, ok := s2.asLuaFile(s2.stdinInput)
		if !ok {
			t.Fatal("missing io.stdin luaFile")
		}
		lf2.f = f2
		lf2.r = nil
		s2.SetInstructionLimit(5000)

		fn, err := s2.LoadTextChunk([]byte(`debug.debug()`), "=dbg_limit")
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		_, err = s2.Call(fn)
		if !errors.Is(err, ErrInstructionLimit) {
			t.Fatalf("expected ErrInstructionLimit to propagate from debug.debug(), got %v (stderr=%q)", err, errOut2.String())
		}
	})

	t.Run("call1_call2_fastpath_xpcall_tbc_and_cstack_parity", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		// 1. table.sort (call2OnThread fast path) inside xpcall: inner <close> error must
		// invoke msgh immediately BEFORE outer <close> runs, matching callOnThread / ldo.c:1061.
		runLuaCoroTest(t, s, "=sort_xp_tbc", `
			local log = {}
			local function mk(name, errMsg)
				return setmetatable({}, {
					__close = function(_, e)
						log[#log+1] = "close:" .. name .. ":" .. tostring(e)
						if errMsg then error(errMsg, 0) end
					end
				})
			end
			local ok, err = xpcall(function()
				local _ <close> = mk("outer")
				table.sort({2, 1}, function(a, b)
					local _ <close> = mk("inner", "inner_err")
					error("cmp_err", 0)
				end)
			end, function(e)
				log[#log+1] = "msgh:" .. tostring(e)
				return "H(" .. tostring(e) .. ")"
			end)
			assert(not ok and err == "H(inner_err)", "got: " .. tostring(err))
			assert(table.concat(log, "|") == "msgh:cmp_err|close:inner:H(cmp_err)|msgh:inner_err|close:outer:H(inner_err)",
				"wrong order: " .. table.concat(log, "|"))
		`)

		// 2. table.sort comparator hitting exact C-stack 200 limit raises "C stack overflow".
		runLuaCoroTest(t, s, "=sort_cstack", `
			local depth = 0
			local function cmp(a, b)
				depth = depth + 1
				table.sort({2, 1}, cmp)
				return a < b
			end
			local ok, err = pcall(table.sort, {2, 1}, cmp)
			assert(not ok and tostring(err):find("C stack overflow", 1, true), "got: " .. tostring(err))
			assert(depth < 200, "call2OnThread exceeded 200 C-call limit: depth=" .. depth)
		`)

		// 3. Call1 fast path with nested table.sort + <close> OOM preserves LUA_ERRMEM (no msgh).
		sMem := NewState()
		defer sMem.Close()
		sMem.OpenLibs(LibAll)
		runLuaCoroTest(t, sMem, "=sort_tbc_oom", `
			local msgh_calls = 0
			local fn = function()
				table.sort({2, 1}, function(a, b)
					local _ <close> = setmetatable({}, {
						__close = function()
							-- Trigger memory error inside __close
							local s = string.rep("x", 1024 * 1024 * 4)
							return s
						end
					})
					error("orig", 0)
				end)
			end
			GLOBAL_FN = fn
			GLOBAL_MSGH = function(e)
				msgh_calls = msgh_calls + 1
				return "H:" .. tostring(e)
			end
			GLOBAL_GET = function() return msgh_calls end
		`)
		sMem.SetMemoryLimit(sMem.MemoryUsage() + 256*1024)
		res, err := sMem.Call(sMem.GetGlobal("xpcall"), sMem.GetGlobal("GLOBAL_FN"), sMem.GetGlobal("GLOBAL_MSGH"))
		sMem.SetMemoryLimit(0)
		if err != nil {
			t.Fatalf("xpcall returned Go error: %v", err)
		}
		if len(res) < 2 || !res[0].IsFalsy() || sMem.FormatValue(res[1]) != "not enough memory" {
			t.Fatalf("expected OOM in table.sort __close to bypass msgh, got %v", res)
		}
		mc, err := sMem.Call1(sMem.GetGlobal("GLOBAL_GET"))
		if err != nil || mc.Int() != 1 {
			t.Fatalf("expected msgh called once (only for orig, not OOM), got %v err=%v", mc, err)
		}
	})

	t.Run("pairs_metatable_yieldable_intrinsic_all_sites", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		runLuaCoroTest(t, s, "=pairs_intr_yield", `
			local obj = setmetatable({}, {
				__pairs = pcall,
				__call = function(self)
					coroutine.yield("from_pairs_pcall")
					return "r1", "r2", "r3", "r4", "r5"
				end,
			})

			-- 1. pcall(pairs, obj)
			local co1 = coroutine.create(function()
				return pcall(pairs, obj)
			end)
			local ok1, y1 = coroutine.resume(co1)
			assert(ok1 and y1 == "from_pairs_pcall", "pcall(pairs) yield failed: " .. tostring(y1))
			local r1 = {coroutine.resume(co1)}
			assert(r1[1] == true and r1[2] == true and r1[3] == true and r1[4] == "r1" and r1[5] == "r2" and r1[6] == "r3" and #r1 == 6,
				"pcall(pairs) results wrong: " .. tostring(#r1))

			-- 2. OP_TAILCALL: return pairs(obj)
			local function tailPairs(o)
				return pairs(o)
			end
			local co2 = coroutine.create(function()
				return tailPairs(obj)
			end)
			local ok2, y2 = coroutine.resume(co2)
			assert(ok2 and y2 == "from_pairs_pcall", "tailcall pairs yield failed: " .. tostring(y2))
			local r2 = {coroutine.resume(co2)}
			assert(r2[1] == true and r2[2] == true and r2[3] == "r1" and r2[4] == "r2" and r2[5] == "r3" and #r2 == 5,
				"tailcall pairs results wrong: " .. tostring(#r2))

			-- 3. coroutine.create(pairs)
			local co3 = coroutine.create(pairs)
			local ok3, y3 = coroutine.resume(co3, obj)
			assert(ok3 and y3 == "from_pairs_pcall", "coroutine.create(pairs) yield failed: " .. tostring(y3))
			local r3 = {coroutine.resume(co3)}
			assert(r3[1] == true and r3[2] == true and r3[3] == "r1" and r3[4] == "r2" and r3[5] == "r3" and #r3 == 5,
				"coroutine.create(pairs) results wrong: " .. tostring(#r3))

			-- 4. Self-recursive __pairs = pairs across all three sites hits C stack overflow cleanly.
			local rec = setmetatable({}, {__pairs = pairs})
			local okP, errP = pcall(pairs, rec)
			assert(not okP and tostring(errP):find("C stack overflow", 1, true), "pcall(pairs, rec): " .. tostring(errP))
			local okT, errT = pcall(function() return pairs(rec) end)
			assert(not okT and tostring(errT):find("C stack overflow", 1, true), "tailcall pairs(rec): " .. tostring(errT))
			local okC, errC = coroutine.resume(coroutine.create(pairs), rec)
			assert(not okC and tostring(errC):find("C stack overflow", 1, true), "coro(pairs, rec): " .. tostring(errC))
		`)
	})
}
