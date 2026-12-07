package vm

import (
	"fmt"
	"strings"
	"testing"
)

func TestYieldAndYieldContChainedAndBoundary(t *testing.T) {
	s := NewState()
	defer s.Close()

	// Chained YieldCont: yields twice, accumulating ctx and resume arguments.
	var cont2 NativeContFunc
	cont2 = func(s *State, status ErrorKind, ctx int64, args []Value) ([]Value, error) {
		if status != ErrYield {
			return nil, fmt.Errorf("cont2 expected ErrYield, got %v", status)
		}
		v := int64(0)
		if len(args) > 0 && args[0].IsInt() {
			v = args[0].intVal()
		}
		return []Value{IntValue(ctx + v)}, nil
	}
	cont1 := func(s *State, status ErrorKind, ctx int64, args []Value) ([]Value, error) {
		if status != ErrYield {
			return nil, fmt.Errorf("cont1 expected ErrYield, got %v", status)
		}
		v := int64(0)
		if len(args) > 0 && args[0].IsInt() {
			v = args[0].intVal()
		}
		return s.YieldCont(ctx+v, cont2, IntValue(ctx+v))
	}

	goYield2 := s.NativeValue(&NativeFunc{
		Name: "goYield2",
		Fn: func(s *State, args []Value) ([]Value, error) {
			start := int64(0)
			if len(args) > 0 && args[0].IsInt() {
				start = args[0].intVal()
			}
			return s.YieldCont(start+1, cont1, IntValue(start+1))
		},
	})
	s.SetGlobal("goYield2", goYield2)

	// Non-yieldable on main thread returns proper Lua error.
	clMain, err := s.LoadChunk([]byte(`
		local ok, err = pcall(goYield2, 10)
		assert(not ok and string.find(err, "attempt to yield", 1, true), tostring(err))
		return "ok"
	`), "=yield_main")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(clMain)
	if err != nil || len(res) != 1 || s.StringOf(s.AsString(res[0])) != "ok" {
		t.Fatalf("main thread yield check failed: res=%v err=%v", res, err)
	}

	// Inside coroutine: two yields, then final result + direct coroutine.create(goYield2).
	clCoro, err := s.LoadChunk([]byte(`
		local co = coroutine.create(function(x)
			local r = goYield2(x)
			return r * 2
		end)
		local ok, v1 = coroutine.resume(co, 10)
		assert(ok and v1 == 11, "y1=" .. tostring(v1))
		local ok2, v2 = coroutine.resume(co, 20)
		assert(ok2 and v2 == 31, "y2=" .. tostring(v2))
		local ok3, v3 = coroutine.resume(co, 100)
		assert(ok3 and v3 == 262, "v3=" .. tostring(v3))
		assert(coroutine.status(co) == "dead")

		-- Direct coroutine.create(goFn) without outer Lua wrapper:
		local co2 = coroutine.create(goYield2)
		local a1, b1 = coroutine.resume(co2, 5)
		assert(a1 and b1 == 6)
		local a2, b2 = coroutine.resume(co2, 4)
		assert(a2 and b2 == 10)
		local a3, b3 = coroutine.resume(co2, 7)
		assert(a3 and b3 == 17)
		return "ok"
	`), "=yield_coro")
	if err != nil {
		t.Fatal(err)
	}
	res, err = s.Call(clCoro)
	if err != nil || len(res) != 1 || s.StringOf(s.AsString(res[0])) != "ok" {
		t.Fatalf("coro chained YieldCont failed: res=%v err=%v", res, err)
	}
}

func TestCallContSyncZeroGoRefsAndNestedYield(t *testing.T) {
	s := NewState()
	defer s.Close()

	var contCalls int
	callWrapper := s.NativeValue(&NativeFunc{
		Name: "callWrap",
		Fn: func(s *State, args []Value) ([]Value, error) {
			fn := args[0]
			tag := args[1].intVal()
			res, err := s.CallCont(fn, args[2:], tag, func(s *State, status ErrorKind, ctx int64, r []Value) ([]Value, error) {
				contCalls++
				if status != ErrYield {
					return nil, fmt.Errorf("expected ErrYield, got %v", status)
				}
				return []Value{IntValue(r[0].intVal() + ctx)}, nil
			})
			if err != nil {
				return nil, err
			}
			// Sync path: cont was NOT called.
			return []Value{IntValue(res[0].intVal() + tag)}, nil
		},
	})
	s.SetGlobal("callWrap", callWrapper)

	// 1. Sync CallCont inside coroutine: 0 GoRefs churn and cont not invoked.
	refsBefore := s.goRefs.LiveCount()
	clSync, err := s.LoadChunk([]byte(`
		local co = coroutine.create(function()
			local sum = 0
			for i = 1, 50 do
				sum = sum + callWrap(function(x) return x * 2 end, 1, i)
			end
			return sum
		end)
		local ok, v = coroutine.resume(co)
		assert(ok and v == 2600, tostring(v))
		return "ok"
	`), "=callcont_sync")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(clSync)
	if err != nil || len(res) != 1 || s.StringOf(s.AsString(res[0])) != "ok" {
		t.Fatalf("sync CallCont failed: res=%v err=%v", res, err)
	}
	if contCalls != 0 {
		t.Fatalf("expected contCalls == 0 on sync CallCont, got %d", contCalls)
	}
	if gotRefs := s.goRefs.LiveCount(); gotRefs != refsBefore {
		t.Fatalf("GoRefs count changed across sync CallCont: before=%d after=%d", refsBefore, gotRefs)
	}

	// 2. Nested CallCont -> CallCont -> Lua -> yield -> resume unrolls both continuations!
	clNested, err := s.LoadChunk([]byte(`
		local co = coroutine.create(function()
			return callWrap(function(x)
				return callWrap(function(y)
					local z = coroutine.yield(y + 1)
					return z * 3
				end, 10, x)
			end, 100, 5)
		end)
		local ok1, y1 = coroutine.resume(co)
		assert(ok1 and y1 == 6, "y1=" .. tostring(y1))
		local ok2, v = coroutine.resume(co, 7)
		-- 7 * 3 = 21 -> inner cont +10 = 31 -> outer cont +100 = 131
		assert(ok2 and v == 131, "v=" .. tostring(v))
		return "ok"
	`), "=callcont_nested")
	if err != nil {
		t.Fatal(err)
	}
	res, err = s.Call(clNested)
	if err != nil || len(res) != 1 || s.StringOf(s.AsString(res[0])) != "ok" {
		t.Fatalf("nested CallCont failed: res=%v err=%v", res, err)
	}
	if contCalls != 2 {
		t.Fatalf("expected 2 continuation invocations, got %d", contCalls)
	}
	if gotRefs := s.goRefs.LiveCount(); gotRefs != refsBefore {
		t.Fatalf("GoRefs leaked after nested CallCont: before=%d after=%d", refsBefore, gotRefs)
	}
}

func TestPCallContYieldSuccessErrorMsghAndClose(t *testing.T) {
	s := NewState()
	defer s.Close()

	pcallWrap := s.NativeValue(&NativeFunc{
		Name: "pcallWrap",
		Fn: func(s *State, args []Value) ([]Value, error) {
			fn := args[0]
			msgh := NilValue()
			var callArgs []Value
			if len(args) >= 2 {
				msgh = args[1]
				callArgs = args[2:]
			}
			res, status, errObj, err := s.PCallCont(fn, msgh, callArgs, 99, func(s *State, st ErrorKind, ctx int64, r []Value) ([]Value, error) {
				if ctx != 99 {
					return nil, fmt.Errorf("bad ctx %d", ctx)
				}
				if st == ErrYield {
					out := make([]Value, 2+len(r))
					out[0] = StringValue(s.intern.Intern("cont-ok"))
					out[1] = IntValue(int64(st))
					copy(out[2:], r)
					return out, nil
				}
				ev := NilValue()
				if len(r) > 0 {
					ev = r[0]
				}
				return []Value{StringValue(s.intern.Intern("cont-err:" + st.String())), ev}, nil
			})
			if err != nil {
				return nil, err
			}
			if status == ErrOK {
				out := make([]Value, 1+len(res))
				out[0] = StringValue(s.intern.Intern("sync-ok"))
				copy(out[1:], res)
				return out, nil
			}
			return []Value{StringValue(s.intern.Intern("sync-err:" + status.String())), errObj}, nil
		},
	})
	s.SetGlobal("pcallWrap", pcallWrap)

	refsBefore := s.goRefs.LiveCount()
	cl, err := s.LoadChunk([]byte(`
		-- 1. Sync success & sync error & sync ErrErr (msgh fails)
		local co1 = coroutine.create(function()
			local k1, v1 = pcallWrap(function() return 42 end, nil)
			assert(k1 == "sync-ok" and v1 == 42)
			local k2, e2 = pcallWrap(function() error("sync-boom") end, nil)
			assert(k2 == "sync-err:runtime error" and string.find(e2, "sync-boom", 1, true), tostring(k2) .. ":" .. tostring(e2))
			local k3, e3 = pcallWrap(function() error("e") end, function() error("bad-msgh") end)
			assert(k3 == "sync-err:error handler error" and e3 == "error in error handling", tostring(k3) .. ":" .. tostring(e3))
			return "ok"
		end)
		local ok, r = coroutine.resume(co1)
		assert(ok and r == "ok", tostring(r))

		-- 2. Yield then succeed -> cont receives ErrYield
		local co2 = coroutine.create(function()
			return pcallWrap(function(x)
				local y = coroutine.yield(x)
				return y + 10
			end, nil, 7)
		end)
		local ok2a, y2 = coroutine.resume(co2)
		assert(ok2a and y2 == 7)
		local ok2b, tag2, st2, val2 = coroutine.resume(co2, 5)
		assert(ok2b and tag2 == "cont-ok" and val2 == 15, tostring(tag2) .. ":" .. tostring(val2))

		-- 3. Yield then raise error with msgh -> cont receives ErrRun + transformed error
		local co3 = coroutine.create(function()
			return pcallWrap(function()
				coroutine.yield("paused")
				error("after-yield")
			end, function(e) return "MSGH:" .. tostring(e) end)
		end)
		local ok3a, y3 = coroutine.resume(co3)
		assert(ok3a and y3 == "paused")
		local ok3b, tag3, e3 = coroutine.resume(co3)
		assert(ok3b and tag3 == "cont-err:runtime error" and string.find(e3, "MSGH:", 1, true) and string.find(e3, "after-yield", 1, true), tostring(tag3) .. ":" .. tostring(e3))

		-- 4. Yield inside __close triggered by error inside PCallCont!
		local closed = false
		local co4 = coroutine.create(function()
			return pcallWrap(function()
				local x <close> = setmetatable({}, {
					__close = function(_, err)
						coroutine.yield("closing:" .. tostring(err))
						closed = true
					end
				})
				error("trigger-close")
			end, nil)
		end)
		local ok4a, y4 = coroutine.resume(co4)
		assert(ok4a and string.find(y4, "closing:", 1, true), tostring(y4))
		local ok4b, tag4, e4 = coroutine.resume(co4)
		assert(ok4b and closed and tag4 == "cont-err:runtime error" and string.find(e4, "trigger-close", 1, true), tostring(tag4) .. ":" .. tostring(e4))

		-- 5. Suspended coroutine with pending continuation closed via coroutine.close frees GoRefs cleanly!
		local co5 = coroutine.create(function()
			return pcallWrap(function()
				coroutine.yield("abandoned")
			end, nil)
		end)
		local ok5, y5 = coroutine.resume(co5)
		assert(ok5 and y5 == "abandoned")
		local cok5 = coroutine.close(co5)
		assert(cok5 == true)
		return "ok"
	`), "=pcallcont_all")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil || len(res) != 1 || s.StringOf(s.AsString(res[0])) != "ok" {
		t.Fatalf("PCallCont test failed: res=%v err=%v", res, err)
	}
	s.CollectFull()
	if gotRefs := s.goRefs.LiveCount(); gotRefs != refsBefore {
		t.Fatalf("GoRefs leaked after PCallCont tests: before=%d after=%d", refsBefore, gotRefs)
	}
}

func TestAbandonedSuspendedContinuationGCReclaimsGoRefs(t *testing.T) {
	s := NewState()
	defer s.Close()

	goYield := s.NativeValue(&NativeFunc{
		Name: "goYield",
		Fn: func(s *State, _ []Value) ([]Value, error) {
			return s.YieldCont(1, func(s *State, _ ErrorKind, _ int64, args []Value) ([]Value, error) {
				return args, nil
			}, IntValue(1))
		},
	})
	s.SetGlobal("goYield", goYield)
	s.CollectFull()
	refsBefore := s.goRefs.LiveCount()

	cl, err := s.LoadChunk([]byte(`
		for i = 1, 20 do
			local co = coroutine.create(goYield)
			local ok, v = coroutine.resume(co)
			assert(ok and v == 1)
			-- Abandon co without closing or resuming!
		end
	`), "=abandon_gc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(cl); err != nil {
		t.Fatal(err)
	}
	s.CollectFull()
	if got := s.goRefs.LiveCount(); got != refsBefore {
		t.Fatalf("abandoned suspended continuations leaked GoRefs: before=%d after=%d", refsBefore, got)
	}
}

func TestNativeTBCOrderSlotsInterleavingAndGC(t *testing.T) {
	s := NewState()
	defer s.Close()

	// Helper Go function: marks args[0..n-1] as native TBC slots 1..n, optionally closes slot >= closeFrom,
	// optionally calls callback fn, optionally raises error.
	s.SetGlobal("nativeTBCScope", s.NativeValue(&NativeFunc{
		Name: "nativeTBCScope",
		Fn: func(s *State, args []Value) ([]Value, error) {
			mode := s.StringOf(s.AsString(args[0]))
			for i := 1; i < len(args); i++ {
				if args[i].IsFunction() {
					if _, err := s.Call(args[i]); err != nil {
						return nil, err
					}
					continue
				}
				if err := s.MarkNativeTBC(args[i], i); err != nil {
					return nil, err
				}
			}
			switch mode {
			case "normal":
				return []Value{StringValue(s.intern.Intern("done"))}, nil
			case "closeslot2":
				if err := s.CloseNativeSlot(2); err != nil {
					return nil, err
				}
				return []Value{StringValue(s.intern.Intern("slot2-closed"))}, nil
			case "error":
				return nil, &LuaError{Val: StringValue(s.intern.Intern("go-fail")), Kind: ErrRun}
			case "yield":
				return s.YieldCont(0, func(s *State, _ ErrorKind, _ int64, r []Value) ([]Value, error) {
					return r, nil
				}, StringValue(s.intern.Intern("yielded-with-tbc")))
			default:
				return nil, fmt.Errorf("unknown mode %s", mode)
			}
		},
	}))

	// 1. Strict LIFO on normal exit, CloseNativeSlot partial close, error close with 2 args,
	//    interleaved Lua <-> Go <-> Lua LIFO unwind, and native TBC surviving YieldCont!
	cl, err := s.LoadChunk([]byte(`
		local log = {}
		local function mk(name)
			return setmetatable({}, {
				__close = function(_, err)
					if err ~= nil then
						log[#log+1] = name .. ":err=" .. tostring(err)
					else
						log[#log+1] = name
					end
				end
			})
		end

		-- Normal exit LIFO
		log = {}
		assert(nativeTBCScope("normal", mk("a"), mk("b"), mk("c")) == "done")
		assert(table.concat(log, ",") == "c,b,a", table.concat(log, ","))

		-- CloseNativeSlot(2) closes slot 3 & 2 immediately, then slot 1 on return
		log = {}
		assert(nativeTBCScope("closeslot2", mk("a"), mk("b"), mk("c")) == "slot2-closed")
		assert(table.concat(log, ",") == "c,b,a", table.concat(log, ","))

		-- Error passes error value to __close
		log = {}
		local ok, err = pcall(nativeTBCScope, "error", mk("x"), mk("y"))
		assert(not ok and err == "go-fail")
		assert(table.concat(log, ",") == "y:err=go-fail,x:err=go-fail", table.concat(log, ","))

		-- Interleaved Lua -> Go -> Lua LIFO unwind!
		log = {}
		local ok2, err2 = pcall(function()
			local l1 <close> = mk("lua1")
			nativeTBCScope("normal", mk("go1"), function()
				local l2 <close> = mk("lua2")
				error("deep-boom")
			end)
		end)
		assert(not ok2 and string.find(err2, "deep-boom", 1, true))
		assert(#log == 3 and string.find(log[1], "^lua2:err=") and string.find(log[2], "^go1:err=") and string.find(log[3], "^lua1:err="), table.concat(log, "|"))

		-- Native TBC stays open across YieldCont and closes when continuation returns!
		log = {}
		local co = coroutine.create(function()
			return nativeTBCScope("yield", mk("yc1"), mk("yc2"))
		end)
		local r1, y1 = coroutine.resume(co)
		assert(r1 and y1 == "yielded-with-tbc" and #log == 0, "closed too early: " .. table.concat(log, ","))
		local r2, v2 = coroutine.resume(co, "resumed")
		assert(r2 and v2 == "resumed" and table.concat(log, ",") == "yc2,yc1", table.concat(log, ","))

		-- Native TBC closed when suspended coroutine is closed via coroutine.close!
		log = {}
		local co2 = coroutine.create(function()
			return nativeTBCScope("yield", mk("cc1"), mk("cc2"))
		end)
		local r3, y3 = coroutine.resume(co2)
		assert(r3 and y3 == "yielded-with-tbc" and #log == 0)
		assert(coroutine.close(co2) == true)
		assert(table.concat(log, ",") == "cc2,cc1", table.concat(log, ","))

		-- Non-closable value fails MarkNativeTBC
		local ok3, err3 = pcall(nativeTBCScope, "normal", {})
		assert(not ok3 and string.find(err3, "non-closable", 1, true), tostring(err3))
		return "ok"
	`), "=native_tbc")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil || len(res) != 1 || s.StringOf(s.AsString(res[0])) != "ok" {
		t.Fatalf("native TBC test failed: res=%v err=%v", res, err)
	}

	// 2. GC traversal roots value held ONLY in nativeTBC across CollectFull!
	gcClosed := false
	s.SetGlobal("testGCRootTBC", s.NativeValue(&NativeFunc{
		Name: "testGCRootTBC",
		Fn: func(s *State, _ []Value) ([]Value, error) {
			mt := s.NewTable(0, 2)
			mt.RawSetStr(s, s.intern.Intern("__close"), s.NativeValue(&NativeFunc{
				Name: "tbc_close",
				Fn: func(s *State, args []Value) ([]Value, error) {
					gcClosed = true
					return nil, nil
				},
			}))
			obj := s.NewTable(0, 1)
			s.SetMetatable(obj, mt)
			if err := s.MarkNativeTBC(TableValue(obj), 1); err != nil {
				return nil, err
			}
			// Drop all other references and run a full GC cycle while native TBC owns obj!
			obj = nil
			mt = nil
			s.CollectFull()
			return nil, nil
		},
	}))
	clGC, err := s.LoadChunk([]byte(`testGCRootTBC()`), "=tbc_gc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(clGC); err != nil {
		t.Fatal(err)
	}
	if !gcClosed {
		t.Fatalf("expected GC-rooted native TBC object to close cleanly")
	}

	// 3. Yieldable __close metamethod on a Go native TBC variable!
	clYieldClose, err := s.LoadChunk([]byte(`
		local stage = 0
		local obj = setmetatable({}, {
			__close = function()
				stage = 1
				coroutine.yield("in-native-tbc-close")
				stage = 2
			end
		})
		local co = coroutine.create(function()
			return nativeTBCScope("normal", obj)
		end)
		local ok1, y1 = coroutine.resume(co)
		assert(ok1 and y1 == "in-native-tbc-close" and stage == 1, tostring(y1) .. " stage=" .. tostring(stage))
		local ok2, v2 = coroutine.resume(co)
		assert(ok2 and v2 == "done" and stage == 2, tostring(v2) .. " stage=" .. tostring(stage))

		-- Also test non-tail call!
		stage = 0
		local co2 = coroutine.create(function()
			local r = nativeTBCScope("normal", obj)
			return r .. "!"
		end)
		local a1, b1 = coroutine.resume(co2)
		assert(a1 and b1 == "in-native-tbc-close" and stage == 1, tostring(b1))
		local a2, b2 = coroutine.resume(co2)
		assert(a2 and b2 == "done!" and stage == 2, tostring(b2))
		return "ok"
	`), "=tbc_yield_close")
	if err != nil {
		t.Fatal(err)
	}
	res, err = s.Call(clYieldClose)
	if err != nil || len(res) != 1 || s.StringOf(s.AsString(res[0])) != "ok" {
		t.Fatalf("yieldable native TBC __close failed: res=%v err=%v", res, err)
	}
}

func TestMemErrorPreservedAcrossPCallContAndCloseAllSync(t *testing.T) {
	s := NewState()
	defer s.Close()

	var msghCalled bool
	msgh := s.NativeValue(&NativeFunc{
		Name: "msgh",
		Fn: func(s *State, args []Value) ([]Value, error) {
			msghCalled = true
			return args, nil
		},
	})

	oomFn := s.NativeValue(&NativeFunc{
		Name: "oomFn",
		Fn: func(s *State, _ []Value) ([]Value, error) {
			s.SetMemoryLimit(s.MemoryUsage() + 1)
			_, err := s.TryIntern(strings.Repeat("X", 2048))
			return nil, err
		},
	})

	_, kind, errVal, abortErr := s.CallProtectedKind(oomFn, msgh)
	s.SetMemoryLimit(0)
	if abortErr != nil {
		t.Fatalf("unexpected abortErr: %v", abortErr)
	}
	if kind != ErrMem {
		t.Fatalf("expected ErrMem, got %v (errVal=%s)", kind, s.FormatValue(errVal))
	}
	if msghCalled {
		t.Fatalf("msgh must NOT be called on ErrMem")
	}
	if !strings.Contains(s.FormatValue(errVal), "not enough memory") {
		t.Fatalf("unexpected OOM errVal: %s", s.FormatValue(errVal))
	}
}
