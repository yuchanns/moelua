package moelua_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/yuchanns/moelua"
)

func TestCAPIProtectedCallAndRaiseValue(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// 1. RaiseValue propagates arbitrary non-string Lua objects across ProtectedCall & Lua pcall.
	if err := s.RegisterFunc("raise_table", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		tbl, err := st.NewTable(0, 2)
		if err != nil {
			return nil, err
		}
		_ = tbl.SetString("code", moelua.Int(418))
		msg, err := st.String("teapot")
		if err != nil {
			return nil, err
		}
		_ = tbl.SetString("msg", msg)
		return nil, st.RaiseValue(tbl.Value())
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterFunc("raise_str", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		return nil, st.RaiseError("plain-raised")
	}); err != nil {
		t.Fatal(err)
	}

	// Lua pcall receives the exact table object.
	res, err := s.DoString(`
		local ok, err = pcall(raise_table)
		assert(not ok and type(err) == "table" and err.code == 418 and err.msg == "teapot")
		local ok2, err2 = pcall(raise_str)
		assert(not ok2 and err2 == "plain-raised")
		return true
	`)
	if err != nil || len(res) != 1 || !isTrue(res[0]) {
		t.Fatalf("pcall(raise_table) failed: res=%v err=%v", res, err)
	}

	// ProtectedCall without errHandler returns *LuaError carrying the table value.
	raiseTblFn, _ := s.GetGlobal("raise_table")
	_, perr := s.ProtectedCall(raiseTblFn, moelua.Nil())
	le, ok := errors.AsType[*moelua.LuaError](perr)
	if !ok || le.Kind != moelua.ErrRun || !le.Value.IsTable() {
		t.Fatalf("ProtectedCall(raise_table) = (ok=%v, le=%+v)", ok, le)
	}
	if mustInt(t, s.TableOf(le.Value).GetString("code")) != 418 {
		t.Fatalf("ProtectedCall table code = %v, want 418", s.TableOf(le.Value).GetString("code"))
	}

	// ProtectedCall with errHandler transforms the error object.
	msgh, err := s.DoString(`return function(e) return "handled:" .. tostring(e.code) end`)
	if err != nil {
		t.Fatal(err)
	}
	_, herr := s.ProtectedCall(raiseTblFn, msgh[0])
	le2, ok := errors.AsType[*moelua.LuaError](herr)
	if !ok || le2.Kind != moelua.ErrRun || le2.Message != "handled:418" {
		t.Fatalf("ProtectedCall with msgh = (ok=%v, le=%+v)", ok, le2)
	}

	// ProtectedCall where errHandler itself errors produces ErrErr.
	badMsgh, err := s.DoString(`return function() error("msgh-boom") end`)
	if err != nil {
		t.Fatal(err)
	}
	_, errErr := s.ProtectedCall(raiseTblFn, badMsgh[0])
	if le3, ok := errors.AsType[*moelua.LuaError](errErr); !ok || le3.Kind != moelua.ErrErr {
		t.Fatalf("expected ErrErr when msgh fails, got ok=%v le=%+v err=%v", ok, le3, errErr)
	}
}

func TestCAPIIsYieldableYieldAndContinuations(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// Main thread is NOT yieldable.
	if s.IsYieldable() {
		t.Fatalf("main thread must not be yieldable")
	}

	if err := s.RegisterFunc1("is_yieldable", func(st *moelua.State, _ []moelua.Value) (moelua.Value, error) {
		return moelua.Bool(st.IsYieldable()), nil
	}); err != nil {
		t.Fatal(err)
	}

	// Synchronous Call increments non-yieldable depth -> IsYieldable == false inside callback.
	if err := s.RegisterFunc("sync_call", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return st.Call(args[0], args[1:]...)
	}); err != nil {
		t.Fatal(err)
	}

	// Yield without continuation (returns resume values directly on next resume).
	if err := s.RegisterFunc("go_yield", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return st.Yield(args...)
	}); err != nil {
		t.Fatal(err)
	}

	// YieldCont with continuation transforming resumed values (including chained YieldCont!).
	if err := s.RegisterFunc("go_yield_cont", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		base, _ := args[0].Int()
		hop1, err := st.String("hop1")
		if err != nil {
			return nil, err
		}
		return st.YieldCont([]moelua.Value{hop1, moelua.Int(base + 1)}, func(st2 *moelua.State, status moelua.ErrorKind, resumed ...moelua.Value) ([]moelua.Value, error) {
			if status != moelua.ErrYield {
				return nil, st2.Errorf("unexpected status in hop1: %v", status)
			}
			mid, _ := resumed[0].Int()
			hop2, err := st2.String("hop2")
			if err != nil {
				return nil, err
			}
			return st2.YieldCont([]moelua.Value{hop2, moelua.Int(mid * 2)}, func(st3 *moelua.State, status2 moelua.ErrorKind, resumed2 ...moelua.Value) ([]moelua.Value, error) {
				if status2 != moelua.ErrYield {
					return nil, st3.Errorf("unexpected status in hop2: %v", status2)
				}
				r2, _ := resumed2[0].Int()
				return []moelua.Value{moelua.Int(base + mid + r2)}, nil
			})
		})
	}); err != nil {
		t.Fatal(err)
	}

	// CallCont invoking a Lua function that yields multiple times, then transforming final results in k.
	if err := s.RegisterFunc("go_call_cont", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		fn := args[0]
		return st.CallCont(fn, args[1:], func(st2 *moelua.State, status moelua.ErrorKind, res ...moelua.Value) ([]moelua.Value, error) {
			if status != moelua.ErrOK && status != moelua.ErrYield {
				return nil, st2.Errorf("unexpected CallCont status: %v", status)
			}
			tag, err := st2.String("after-callk")
			if err != nil {
				return nil, err
			}
			out := make([]moelua.Value, 0, len(res)+1)
			out = append(out, tag)
			out = append(out, res...)
			return out, nil
		})
	}); err != nil {
		t.Fatal(err)
	}

	// PCallCont catching errors both synchronously AND after yielding, with optional msgh.
	if err := s.RegisterFunc("go_pcall_cont", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		fn := args[0]
		msgh := moelua.Nil()
		callArgs := args[1:]
		if len(args) >= 2 && (args[1].IsFunction() || args[1].IsNil()) {
			msgh = args[1]
			callArgs = args[2:]
		}
		return st.PCallCont(fn, msgh, callArgs, func(st2 *moelua.State, status moelua.ErrorKind, res ...moelua.Value) ([]moelua.Value, error) {
			if status == moelua.ErrOK || status == moelua.ErrYield {
				return append([]moelua.Value{moelua.Bool(true)}, res...), nil
			}
			errVal := moelua.Nil()
			if len(res) > 0 {
				errVal = res[0]
			}
			kindStr, err := st2.String(status.String())
			if err != nil {
				return nil, err
			}
			return []moelua.Value{moelua.Bool(false), kindStr, errVal}, nil
		})
	}); err != nil {
		t.Fatal(err)
	}

	res, err := s.DoString(`
		-- 1. IsYieldable check on main vs coroutine vs sync_call.
		assert(is_yieldable() == false)
		local coY = coroutine.create(function()
			assert(is_yieldable() == true)
			assert(sync_call(function() return is_yieldable() end) == false)
			return "ok"
		end)
		local ok, v = coroutine.resume(coY)
		assert(ok and v == "ok", tostring(v))

		-- 2. Direct Yield without continuation.
		local co1 = coroutine.create(function()
			local a, b = go_yield(10, 20)
			return a + b
		end)
		local ok1, y1, y2 = coroutine.resume(co1)
		assert(ok1 and y1 == 10 and y2 == 20)
		local ok2, sum = coroutine.resume(co1, 100, 23)
		assert(ok2 and sum == 123)

		-- 3. Multi-hop YieldCont.
		local co2 = coroutine.create(function()
			return go_yield_cont(5)
		end)
		local okA, tag1, v1 = coroutine.resume(co2)
		assert(okA and tag1 == "hop1" and v1 == 6)
		local okB, tag2, v2 = coroutine.resume(co2, 10)
		assert(okB and tag2 == "hop2" and v2 == 20)
		local okC, total = coroutine.resume(co2, 7)
		assert(okC and total == 22) -- 5 + 10 + 7

		-- 4. Nested CallCont across Lua<->Go<->Lua yield.
		local co3 = coroutine.create(function()
			return go_call_cont(function(x)
				local a = coroutine.yield(x + 1)
				local b = go_call_cont(function(y)
					return coroutine.yield(y * 10) + 1
				end, a)
				return b
			end, 3)
		end)
		local o1, r1 = coroutine.resume(co3)
		assert(o1 and r1 == 4)
		local o2, r2 = coroutine.resume(co3, 7)
		assert(o2 and r2 == 70)
		local o3, t1, t2 = coroutine.resume(co3, 99)
		assert(o3 and t1 == "after-callk" and t2 == "after-callk")

		-- 5. PCallCont: sync success, sync error, post-yield success, post-yield error with msgh.
		local co4 = coroutine.create(function()
			local s1, v1 = go_pcall_cont(function(x) return x + 1 end, nil, 41)
			assert(s1 == true and v1 == 42)

			local s2, kind2, msg2 = go_pcall_cont(function() error("sync-fail", 0) end, nil)
			assert(s2 == false and kind2 == "runtime error" and msg2 == "sync-fail", tostring(kind2))

			local s3, v3 = go_pcall_cont(function()
				local z = coroutine.yield("inside-pcallk")
				return z * 3
			end, nil)
			assert(s3 == true and v3 == 33)

			local s4, kind4, msg4 = go_pcall_cont(function()
				coroutine.yield("about-to-fail")
				error("post-yield-fail", 0)
			end, function(e) return "msgh:" .. tostring(e) end)
			assert(s4 == false and kind4 == "runtime error" and msg4 == "msgh:post-yield-fail", tostring(kind4) .. ":" .. tostring(msg4))

			return "all-cont-ok"
		end)
		local p1, pv1 = coroutine.resume(co4)
		assert(p1 and pv1 == "inside-pcallk", tostring(p1) .. ":" .. tostring(pv1))
		local p2, pv2 = coroutine.resume(co4, 11)
		assert(p2 and pv2 == "about-to-fail", tostring(p2) .. ":" .. tostring(pv2))
		local p3, pv3 = coroutine.resume(co4)
		assert(p3 and pv3 == "all-cont-ok", tostring(pv3))
		return pv3
	`)
	if err != nil {
		t.Fatalf("continuation conformance script failed: %v", err)
	}
	if len(res) != 1 || s.FormatValue(res[0]) != "all-cont-ok" {
		t.Fatalf("unexpected result: %v", res)
	}
}

func TestCAPIToCloseCloseSlotAndCloseValue(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// Helper in Lua creating a <close>-able tracker recording close order and err argument.
	if _, err := s.DoString(`
		events = {}
		function make_guard(name)
			return setmetatable({}, {
				__close = function(_, err)
					events[#events + 1] = name .. ":" .. tostring(err)
				end
			})
		end
	`); err != nil {
		t.Fatal(err)
	}

	// 1. Direct CloseValue.
	makeGuard, _ := s.GetGlobal("make_guard")
	gDirect, err := s.Call1(makeGuard, mustStrVal(t, s, "direct"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CloseValue(gDirect, mustStrVal(t, s, "custom-err")); err != nil {
		t.Fatalf("CloseValue failed: %v", err)
	}
	// CloseValue on nil/false is a no-op; on non-closable table returns error.
	if err := s.CloseValue(moelua.Nil(), moelua.Nil()); err != nil {
		t.Fatalf("CloseValue(nil) should be no-op, got %v", err)
	}
	if err := s.CloseValue(mustTable(t, s, 0, 0).Value(), moelua.Nil()); err == nil {
		t.Fatalf("CloseValue on table without __close should fail")
	}

	// 2. ToClose / CloseSlot LIFO order on normal return, explicit CloseSlot, and error unwind.
	if err := s.RegisterFunc("tbc_normal", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		if err := st.ToClose(1, args[0]); err != nil {
			return nil, err
		}
		if err := st.ToClose(2, args[1]); err != nil {
			return nil, err
		}
		if err := st.ToClose(3, args[2]); err != nil {
			return nil, err
		}
		// Explicitly close slot 2 (must close slot 3 then slot 2 in LIFO order, leaving slot 1 open until return).
		if err := st.CloseSlot(2); err != nil {
			return nil, err
		}
		done, err := st.String("done")
		if err != nil {
			return nil, err
		}
		return []moelua.Value{done}, nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.RegisterFunc("tbc_error", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		if err := st.ToClose(1, args[0]); err != nil {
			return nil, err
		}
		if err := st.ToClose(2, args[1]); err != nil {
			return nil, err
		}
		return nil, st.RaiseError("unwind-boom")
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.RegisterFunc("tbc_yield_cont", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		if err := st.ToClose(1, args[0]); err != nil {
			return nil, err
		}
		held, err := st.String("held")
		if err != nil {
			return nil, err
		}
		return st.YieldCont([]moelua.Value{held}, func(st2 *moelua.State, _ moelua.ErrorKind, resumed ...moelua.Value) ([]moelua.Value, error) {
			if len(resumed) > 0 && isTrue(resumed[0]) {
				return nil, st2.RaiseError("after-yield-boom")
			}
			okStr, err := st2.String("resumed-ok")
			if err != nil {
				return nil, err
			}
			return []moelua.Value{okStr}, nil
		})
	}); err != nil {
		t.Fatal(err)
	}

	res, err := s.DoString(`
		-- Check direct CloseValue event.
		assert(events[1] == "direct:custom-err", tostring(events[1]))

		-- Check LIFO CloseSlot(2) -> closes 3, 2, then return closes 1.
		events = {}
		assert(tbc_normal(make_guard("g1"), make_guard("g2"), make_guard("g3")) == "done")
		assert(table.concat(events, ",") == "g3:nil,g2:nil,g1:nil", table.concat(events, ","))

		-- Check error unwind closes 2 then 1 with the error value.
		events = {}
		local ok, err = pcall(tbc_error, make_guard("e1"), make_guard("e2"))
		assert(not ok and err == "unwind-boom")
		assert(table.concat(events, ",") == "e2:unwind-boom,e1:unwind-boom", table.concat(events, ","))

		-- Check YieldCont + interleaved Lua <close> on normal completion.
		events = {}
		local co1 = coroutine.create(function()
			local _ <close> = make_guard("lua_outer")
			return tbc_yield_cont(make_guard("go_inner"))
		end)
		local o1, v1 = coroutine.resume(co1)
		assert(o1 and v1 == "held" and #events == 0)
		local o2, v2 = coroutine.resume(co1, false)
		assert(o2 and v2 == "resumed-ok")
		assert(table.concat(events, ",") == "go_inner:nil,lua_outer:nil", table.concat(events, ","))

		-- Check YieldCont + coroutine.close while suspended closes go_inner then lua_outer in LIFO order.
		events = {}
		local co2 = coroutine.create(function()
			local _ <close> = make_guard("lua_outer2")
			return tbc_yield_cont(make_guard("go_inner2"))
		end)
		local o3, v3 = coroutine.resume(co2)
		assert(o3 and v3 == "held" and #events == 0)
		local okClose = coroutine.close(co2)
		assert(okClose)
		assert(table.concat(events, ",") == "go_inner2:nil,lua_outer2:nil", table.concat(events, ","))
		return "tbc-ok"
	`)
	if err != nil {
		t.Fatalf("TBC test script failed: %v", err)
	}
	if len(res) != 1 || s.FormatValue(res[0]) != "tbc-ok" {
		t.Fatalf("unexpected result: %v", res)
	}

	// ToClose on non-closable value returns error.
	if err := s.RegisterFunc("tbc_bad", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		tbl, err := st.NewTable(0, 0)
		if err != nil {
			return nil, err
		}
		return nil, st.ToClose(1, tbl.Value())
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DoString(`tbc_bad()`); err == nil || !strings.Contains(err.Error(), "non-closable") {
		t.Fatalf("expected non-closable error from ToClose, got %v", err)
	}
}

func TestCAPINativeContRootingAndTBCThreadAndAtPanicRegressions(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// 1. AtPanic must NOT fire for errors raised inside a resumed coroutine (protected boundary).
	var panicCalls int
	s.AtPanic(func(_ *moelua.State, _ error) { panicCalls++ })
	if err := s.RegisterFunc("call_err_in_coro", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return st.Call(args[0])
	}); err != nil {
		t.Fatal(err)
	}
	res, err := s.DoString(`
		local co = coroutine.create(function()
			return call_err_in_coro(function() error("boom-in-coro") end)
		end)
		local ok, msg = coroutine.resume(co)
		assert(not ok and tostring(msg):find("boom-in-coro", 1, true))
		return "ok"
	`)
	if err != nil || len(res) != 1 || s.FormatValue(res[0]) != "ok" {
		t.Fatalf("coro error test failed: res=%v err=%v", res, err)
	}
	if panicCalls != 0 {
		t.Fatalf("AtPanic fired %d times inside resumed coroutine, want 0", panicCalls)
	}

	// 2. Native TBC __close on coroutine.close runs on co (coroutine.running() == co),
	// receives 1 argument on normal close and 2 on error close, and survives GC inside __close.
	if err := s.RegisterFunc("tbc_hold_yield", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		if err := st.ToClose(1, args[0]); err != nil {
			return nil, err
		}
		payloadStr, err := st.String("yielded-payload-" + strings.Repeat("a", 48))
		if err != nil {
			return nil, err
		}
		return st.YieldCont([]moelua.Value{payloadStr}, func(st2 *moelua.State, status moelua.ErrorKind, vals ...moelua.Value) ([]moelua.Value, error) {
			st2.GCCollect()
			if len(vals) != 1 {
				return nil, st2.Errorf("expected 1 resumed val")
			}
			// Return freshly allocated string; __close runs GC before return completes.
			return []moelua.Value{vals[0]}, nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	res, err = s.DoString(`
		local seen = {}
		local function mk(tag, expect_co)
			return setmetatable({}, {
				__close = function(...)
					collectgarbage("collect")
					local running = coroutine.running()
					seen[#seen+1] = tag .. ":" .. tostring(select("#", ...)) .. ":" .. tostring(running == expect_co)
				end
			})
		end

		-- Normal close via coroutine.close(co): 1 arg, running == co.
		local co1
		co1 = coroutine.create(function()
			return tbc_hold_yield(mk("c1", co1))
		end)
		local ok1, y1 = coroutine.resume(co1)
		assert(ok1 and #y1 > 40)
		assert(coroutine.close(co1))
		assert(seen[1] == "c1:1:true", seen[1])

		-- Resume with long GC-allocated string; GC inside continuation and __close must not sweep it.
		seen = {}
		local co2
		co2 = coroutine.create(function()
			return tbc_hold_yield(mk("c2", co2))
		end)
		assert(coroutine.resume(co2))
		local payload = string.rep("Z", 64)
		local ok2, r2 = coroutine.resume(co2, payload)
		assert(ok2 and r2 == payload, tostring(r2))
		assert(seen[1] == "c2:1:true", seen[1])
		return "ok"
	`)
	if err != nil || len(res) != 1 || s.FormatValue(res[0]) != "ok" {
		t.Fatalf("TBC thread/GC regression failed: res=%v err=%v", res, err)
	}

	// 3. GetLocal on active parent frameNativeCont reads native frame's own arg, not callee slot.
	if err := s.RegisterFunc("cont_caller", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return st.CallCont(args[1], nil, func(_ *moelua.State, _ moelua.ErrorKind, vals ...moelua.Value) ([]moelua.Value, error) {
			return vals, nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterFunc("inspect_parent_local", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		_, v, ok := st.GetLocal(1, 1)
		if !ok {
			return []moelua.Value{moelua.Nil()}, nil
		}
		return []moelua.Value{v}, nil
	}); err != nil {
		t.Fatal(err)
	}
	res, err = s.DoString(`return cont_caller(12345, inspect_parent_local)`)
	if err != nil || len(res) != 1 || mustInt(t, res[0]) != 12345 {
		t.Fatalf("GetLocal on frameNativeCont = (%v, %v), want 12345", res, err)
	}
}
