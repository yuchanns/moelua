package moelua_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/yuchanns/moelua"
)

func TestCAPICoroYieldAndYieldContWithUpvalue(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// Yield without continuation returns resume args cleanly.
	if err := s.RegisterFunc("go_yield", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		if !st.IsYieldable() {
			return nil, st.Errorf("not yieldable")
		}
		return st.Yield(args...)
	}); err != nil {
		t.Fatal(err)
	}

	// YieldCont captures Go closure state, receives status == ErrYield, and retains CurrentUpvalue access!
	if err := s.RegisterFunc("go_yieldk", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		n, err := st.CheckInt(args, 1)
		if err != nil {
			return nil, err
		}
		step := int64(1)
		var cont moelua.ContFunc
		cont = func(cs *moelua.State, status moelua.ErrorKind, rargs []moelua.Value) ([]moelua.Value, error) {
			if status != moelua.ErrYield {
				return nil, cs.Errorf("unexpected status %v", status)
			}
			uv, ok := cs.CurrentUpvalue(1)
			if !ok {
				return nil, cs.Errorf("missing CurrentUpvalue in resumed continuation")
			}
			mul, _ := uv.Int()
			inc, _ := rargs[0].Int()
			if step == 1 {
				step = 2
				// Chained continuation!
				return cs.YieldCont([]moelua.Value{moelua.Int(inc * mul)}, cont)
			}
			return []moelua.Value{moelua.Int(inc + step*100 + mul)}, nil
		}
		return st.YieldCont([]moelua.Value{moelua.Int(n * 2)}, cont)
	}, moelua.Int(10)); err != nil {
		t.Fatal(err)
	}

	if s.IsYieldable() {
		t.Fatalf("main thread IsYieldable() must be false")
	}

	res, err := s.DoString(`
		local co1 = coroutine.create(function()
			local a, b = go_yield("p1", 7)
			return a .. ":" .. b
		end)
		local ok, y1, y2 = coroutine.resume(co1)
		assert(ok and y1 == "p1" and y2 == 7)
		local ok2, done1 = coroutine.resume(co1, "resumed", 99)
		assert(ok2 and done1 == "resumed:99")

		local co2 = coroutine.create(function()
			return go_yieldk(5)
		end)
		local ok3, v1 = coroutine.resume(co2)
		assert(ok3 and v1 == 10, tostring(v1))
		local ok4, v2 = coroutine.resume(co2, 3) -- 3 * upval(10) = 30
		assert(ok4 and v2 == 30, tostring(v2))
		local ok5, v3 = coroutine.resume(co2, 4) -- 4 + 2*100 + 10 = 214
		assert(ok5 and v3 == 214, tostring(v3))
		return done1, v3
	`)
	if err != nil {
		t.Fatalf("yield/yieldk script failed: %v", err)
	}
	if got, _ := s.ToString(res[0]); got != "resumed:99" {
		t.Fatalf("res[0] = %q", got)
	}
	if n, _ := res[1].Int(); n != 214 {
		t.Fatalf("res[1] = %d, want 214", n)
	}
}

func TestCAPICallContAndPCallCont(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// CallCont: handles both synchronous non-yielding callee AND yielding callee.
	if err := s.RegisterFunc("go_callk", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		fn := args[0]
		const offset int64 = 77
		out, err := st.CallCont(fn, args[1:], func(cs *moelua.State, status moelua.ErrorKind, rargs []moelua.Value) ([]moelua.Value, error) {
			if status != moelua.ErrYield {
				return nil, cs.Errorf("bad callk cont state: status=%v", status)
			}
			v, _ := rargs[0].Int()
			return []moelua.Value{moelua.Int(v + offset)}, nil
		})
		if err != nil {
			if !errors.Is(err, moelua.ErrYielded) {
				return nil, err
			}
			return nil, err
		}
		v, _ := out[0].Int()
		return []moelua.Value{moelua.Int(v + offset)}, nil
	}); err != nil {
		t.Fatal(err)
	}

	// PCallCont: handles sync success, sync error with msgh, yield+return, and yield+error.
	if err := s.RegisterFunc("go_pcallk", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		fn := args[0]
		msgh := moelua.Nil()
		var callArgs []moelua.Value
		if len(args) >= 2 {
			msgh = args[1]
			callArgs = args[2:]
		}
		tag := "captured"
		out, err := st.PCallCont(fn, msgh, callArgs, func(cs *moelua.State, stKind moelua.ErrorKind, rargs []moelua.Value) ([]moelua.Value, error) {
			if tag != "captured" {
				return nil, cs.Errorf("closure state lost")
			}
			if stKind == moelua.ErrYield {
				return append([]moelua.Value{moelua.Bool(true)}, rargs...), nil
			}
			var e moelua.Value = moelua.Nil()
			if len(rargs) > 0 {
				e = rargs[0]
			}
			return []moelua.Value{moelua.Bool(false), moelua.Int(int64(stKind)), e}, nil
		})
		if err != nil {
			if errors.Is(err, moelua.ErrYielded) {
				return nil, err
			}
			if le, ok := errors.AsType[*moelua.LuaError](err); ok {
				return []moelua.Value{moelua.Bool(false), moelua.Int(int64(le.Kind)), le.Val}, nil
			}
			return nil, err
		}
		return append([]moelua.Value{moelua.Bool(true)}, out...), nil
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := s.DoString(`
		-- Direct sync CallCont
		assert(go_callk(function(x) return x * 2 end, 5) == 87)

		-- Yielding CallCont inside coroutine
		local co1 = coroutine.create(function()
			return go_callk(function(x)
				local r = coroutine.yield(x + 1)
				return r * 3
			end, 10)
		end)
		local ok, y = coroutine.resume(co1)
		assert(ok and y == 11)
		local ok2, v = coroutine.resume(co1, 4) -- 4*3 + 77 = 89
		assert(ok2 and v == 89, tostring(v))

		-- Sync PCallCont with message handler
		local okS, rS = go_pcallk(function(x) return x + 1 end, nil, 41)
		assert(okS and rS == 42)
		local okE, kindE, msgE = go_pcallk(function() error("bad", 0) end, function(e) return "handled:" .. e end)
		assert(not okE and kindE == 2 and msgE == "handled:bad", tostring(msgE))

		-- Yielding PCallCont succeeding after resume
		local co2 = coroutine.create(function()
			return go_pcallk(function()
				local x = coroutine.yield("pause")
				return x + 5
			end, nil)
		end)
		local ok3, y2 = coroutine.resume(co2)
		assert(ok3 and y2 == "pause")
		local ok4, pok, pval = coroutine.resume(co2, 37)
		assert(ok4 and pok and pval == 42)

		-- Yielding PCallCont catching error after resume
		local co3 = coroutine.create(function()
			return go_pcallk(function()
				coroutine.yield("before-err")
				error("after-yield", 0)
			end, function(e) return "wrapped:" .. e end)
		end)
		local ok5, y3 = coroutine.resume(co3)
		assert(ok5 and y3 == "before-err")
		local ok6, pok2, pkind2, pmsg2 = coroutine.resume(co3)
		assert(ok6 and not pok2 and pkind2 == 2 and pmsg2 == "wrapped:after-yield", tostring(pmsg2))
	`); err != nil {
		t.Fatalf("CallCont/PCallCont script failed: %v", err)
	}

	// Direct State.PCall with msgh and *LuaError inspection via errors.AsType.
	errFnRes, err := s.DoString(`return function() error("direct-err", 0) end, function(e) return "msgh:" .. e end`)
	if err != nil {
		t.Fatal(err)
	}
	_, pErr := s.PCall(errFnRes[0], errFnRes[1])
	le, ok := errors.AsType[*moelua.LuaError](pErr)
	if !ok || le.Kind != moelua.ErrRun {
		t.Fatalf("PCall = %#v, want *LuaError with Kind=ErrRun", pErr)
	}
	if msg, _ := s.ToString(le.Val); msg != "msgh:direct-err" {
		t.Fatalf("PCall errObj = %q, want msgh:direct-err", msg)
	}
}

func TestCAPINativeToBeClosedInterleavedAndYieldable(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// Native function registering two TBC slots, invoking a Lua callback that has its own <close>,
	// closing the upper slot explicitly via CloseSlot, and letting the lower slot close on exit/error.
	if err := s.RegisterFunc("with_native_tbc", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		resA, resB, body := args[0], args[1], args[2]
		if err := st.MarkToBeClosed(resA, 1); err != nil {
			return nil, err
		}
		if err := st.MarkToBeClosed(resB, 2); err != nil {
			return nil, err
		}
		if _, err := st.Call(body); err != nil {
			return nil, err
		}
		if err := st.CloseSlot(2); err != nil {
			return nil, err
		}
		return []moelua.Value{moelua.Bool(true)}, nil
	}); err != nil {
		t.Fatal(err)
	}

	// Yieldable native TBC inside a coroutine AND via OP_TAILCALL.
	if err := s.RegisterFunc("with_yield_tbc", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		if err := st.MarkToBeClosed(args[0], 1); err != nil {
			return nil, err
		}
		return []moelua.Value{moelua.Int(99)}, nil
	}); err != nil {
		t.Fatal(err)
	}

	// Non-closable value rejected by MarkToBeClosed.
	if err := s.RegisterFunc("bad_tbc", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return nil, st.MarkToBeClosed(args[0], 1)
	}); err != nil {
		t.Fatal(err)
	}

	// Direct CloseValue helper.
	if err := s.RegisterFunc("direct_close", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		errObj := moelua.Nil()
		if len(args) >= 2 {
			errObj = args[1]
		}
		return nil, st.CloseValue(args[0], errObj)
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := s.DoString(`
		local log = {}
		local function mk(name)
			return setmetatable({}, {
				__close = function(_, err)
					log[#log+1] = name .. ":" .. tostring(err)
				end
			})
		end

		-- Normal exit: body's Lua <close> runs first, then CloseSlot(2) closes B, then exit closes A.
		assert(with_native_tbc(mk("A"), mk("B"), function()
			local l <close> = mk("L")
		end))
		assert(table.concat(log, ",") == "L:nil,B:nil,A:nil", table.concat(log, ","))

		-- Error unwind: L, B, A all receive the error object in strict LIFO order.
		log = {}
		local ok, err = pcall(with_native_tbc, mk("A"), mk("B"), function()
			local l <close> = mk("L")
			error("boom", 0)
		end)
		assert(not ok and err == "boom")
		assert(table.concat(log, ",") == "L:boom,B:boom,A:boom", table.concat(log, ","))

		-- Yielding __close on native TBC exit (direct call and OP_TAILCALL).
		local ylog = {}
		local function ymk(name)
			return setmetatable({}, {
				__close = function()
					local v = coroutine.yield("closing:" .. name)
					ylog[#ylog+1] = name .. "=" .. tostring(v)
				end
			})
		end
		local co = coroutine.create(function()
			local function tail_wrap(r)
				return with_yield_tbc(r)
			end
			return tail_wrap(ymk("T"))
		end)
		local ok1, y1 = coroutine.resume(co)
		assert(ok1 and y1 == "closing:T", tostring(y1))
		local ok2, ret2 = coroutine.resume(co, "ack")
		assert(ok2 and ret2 == 99 and ylog[1] == "T=ack", tostring(ret2))

		-- Non-closable value fails MarkToBeClosed.
		local okBad, errBad = pcall(bad_tbc, {})
		assert(not okBad and tostring(errBad):find("non%-closable"), tostring(errBad))

		-- Direct CloseValue invokes __close with supplied errObj.
		log = {}
		direct_close(mk("D"), "why")
		assert(log[1] == "D:why", tostring(log[1]))
	`); err != nil {
		t.Fatalf("native TBC script failed: %v", err)
	}

	// Verify ErrYielded does not match normal Go errors.
	if errors.Is(nil, moelua.ErrYielded) || errors.Is(errors.New("plain"), moelua.ErrYielded) {
		t.Fatalf("errors.Is matched ErrYielded for non-yield error")
	}
	if _, err := s.DoString(`return`); err != nil && strings.Contains(err.Error(), "yield") {
		t.Fatal(err)
	}
}
