package vm_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/vm"
)

func mustDoStringL2(t *testing.T, s *vm.State, src string) []vm.Value {
	t.Helper()
	cl, err := s.LoadChunk([]byte(src), "=test")
	if err != nil {
		t.Fatalf("LoadChunk failed: %v", err)
	}
	res, err := s.Call(cl)
	if err != nil {
		t.Fatalf("Call failed: %v", err)
	}
	return res
}

func TestLayer2YieldContAndCallCont(t *testing.T) {
	s := vm.NewState()
	defer s.Close()

	// YieldCont resumes into continuation k with (ErrYield, resumeArgs).
	s.SetGlobal("yield_add", s.NativeValue(&vm.NativeFunc{
		Name: "yield_add",
		Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
			base, _ := args[0].Int()
			return st.YieldCont([]vm.Value{vm.IntValue(base * 10)}, func(_ *vm.State, status vm.ErrorKind, rargs []vm.Value) ([]vm.Value, error) {
				if status != vm.ErrYield {
					t.Errorf("YieldCont status = %v, want ErrYield", status)
				}
				r0, _ := rargs[0].Int()
				return []vm.Value{vm.IntValue(base + r0)}, nil
			})
		},
	}))

	// CallCont invokes a Lua callback that yields, then runs continuation k on resume.
	s.SetGlobal("call_cont", s.NativeValue(&vm.NativeFunc{
		Name: "call_cont",
		Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
			if !st.IsYieldable() {
				t.Errorf("expected IsYieldable() == true inside coroutine")
			}
			return st.CallCont(args[0], args[1:], func(_ *vm.State, status vm.ErrorKind, rargs []vm.Value) ([]vm.Value, error) {
				if status != vm.ErrYield {
					t.Errorf("CallCont status = %v, want ErrYield", status)
				}
				r0, _ := rargs[0].Int()
				return []vm.Value{vm.IntValue(r0 + 100)}, nil
			})
		},
	}))

	// PCallCont catches both sync errors and errors raised after yielding, with optional msgh.
	s.SetGlobal("pcall_cont", s.NativeValue(&vm.NativeFunc{
		Name: "pcall_cont",
		Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
			fn := args[0]
			msgh := args[1]
			cont := func(_ *vm.State, status vm.ErrorKind, rargs []vm.Value) ([]vm.Value, error) {
				if status == vm.ErrOK || status == vm.ErrYield {
					return append([]vm.Value{vm.TrueValue()}, rargs...), nil
				}
				return []vm.Value{vm.FalseValue(), vm.IntValue(int64(status)), rargs[0]}, nil
			}
			res, err := st.PCallCont(fn, msgh, args[2:], cont)
			if vm.IsYieldError(err) {
				return nil, err
			}
			if err != nil {
				if le, ok := errors.AsType[*vm.LuaError](err); ok {
					return cont(st, le.ErrorKind(), []vm.Value{le.Val})
				}
				return nil, err
			}
			return cont(st, vm.ErrOK, res)
		},
	}))

	res := mustDoStringL2(t, s, `
		-- 1. YieldCont
		local co1 = coroutine.create(function() return yield_add(7) end)
		local ok1, y1 = coroutine.resume(co1)
		assert(ok1 and y1 == 70, "yield1: " .. tostring(y1))
		local ok2, r1 = coroutine.resume(co1, 5)
		assert(ok2 and r1 == 12, "res1: " .. tostring(r1))

		-- 2. CallCont across yield
		local co2 = coroutine.create(function()
			return call_cont(function(x)
				local y = coroutine.yield(x + 1)
				return y * 2
			end, 9)
		end)
		local ok3, y2 = coroutine.resume(co2)
		assert(ok3 and y2 == 10, "yield2: " .. tostring(y2))
		local ok4, r2 = coroutine.resume(co2, 21)
		assert(ok4 and r2 == 142, "res2: " .. tostring(r2))

		-- 3. PCallCont catching error after yield with msgh
		local co3 = coroutine.create(function()
			return pcall_cont(function()
				coroutine.yield("mid")
				error("boom", 0)
			end, function(e) return "handled:" .. tostring(e) end)
		end)
		local ok5, y3 = coroutine.resume(co3)
		assert(ok5 and y3 == "mid")
		local ok6, pok, st, msg = coroutine.resume(co3)
		assert(ok6 and pok == false and msg == "handled:boom", tostring(pok) .. "," .. tostring(msg))

		-- 4. PCallCont sync fast path (no yield)
		local pok2, r3 = pcall_cont(function(a, b) return a + b end, nil, 11, 22)
		assert(pok2 == true and r3 == 33)

		-- 5. YieldCont outside coroutine fails cleanly
		local ok7, err7 = pcall(yield_add, 1)
		assert(not ok7 and tostring(err7):find("attempt to yield from outside a coroutine", 1, true))

		return "ok"
	`)
	if len(res) != 1 || s.FormatValue(res[0]) != "ok" {
		t.Fatalf("unexpected result: %v", res)
	}
}

func TestLayer2NativeTBCAndResetThread(t *testing.T) {
	s := vm.NewState()
	defer s.Close()

	// Native function registering multiple Go <close> values and selectively closing via CloseSlot.
	s.SetGlobal("with_tbc", s.NativeValue(&vm.NativeFunc{
		Name: "with_tbc",
		Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
			if err := st.ToClose(1, args[0]); err != nil {
				return nil, err
			}
			if err := st.ToClose(2, args[1]); err != nil {
				return nil, err
			}
			if len(args) >= 3 && args[2].IsTrue() {
				// Close slot >= 2 early (leaves slot 1 for frame exit).
				if err := st.CloseSlot(2); err != nil {
					return nil, err
				}
			}
			if len(args) >= 4 && args[3].IsTrue() {
				return nil, st.CloseValue(vm.NilValue(), vm.NoneValue()) // no-op on falsy
			}
			if len(args) >= 5 && args[4].IsTrue() {
				return st.YieldCont([]vm.Value{vm.StringValue(st.Intern("paused"))}, func(_ *vm.State, _ vm.ErrorKind, rargs []vm.Value) ([]vm.Value, error) {
					return rargs, nil
				})
			}
			return []vm.Value{vm.StringValue(st.Intern("done"))}, nil
		},
	}))

	res := mustDoStringL2(t, s, `
		local log = {}
		local function mk(name)
			return setmetatable({}, {
				__close = function(_, err)
					log[#log + 1] = name .. ":" .. tostring(err)
				end,
			})
		end

		-- 1. CloseSlot closes slot 2 immediately, slot 1 closes on native return
		assert(with_tbc(mk("a"), mk("b"), true) == "done")
		assert(table.concat(log, ",") == "b:nil,a:nil", table.concat(log, ","))

		-- 2. Native ToClose survives YieldCont and closes on continuation completion
		log = {}
		local co = coroutine.create(function()
			local x <close> = mk("lua")
			return with_tbc(mk("n1"), mk("n2"), false, false, true)
		end)
		local ok1, v1 = coroutine.resume(co)
		assert(ok1 and v1 == "paused" and #log == 0)
		local ok2, v2 = coroutine.resume(co, "resumed")
		assert(ok2 and v2 == "resumed")
		assert(table.concat(log, ",") == "n2:nil,n1:nil,lua:nil", table.concat(log, ","))

		return "ok"
	`)
	if len(res) != 1 || s.FormatValue(res[0]) != "ok" {
		t.Fatalf("unexpected result: %v", res)
	}

	// 3. NewEmptyThread + SetThreadFunc + ResetThread + CloseThread lifecycle
	co, err := s.NewEmptyThread()
	if err != nil {
		t.Fatalf("NewEmptyThread: %v", err)
	}
	s.SetGlobal("CO", vm.ThreadValue(co))
	fnRes := mustDoStringL2(t, s, `
		RESET_LOG = {}
		return function()
			local g <close> = setmetatable({}, {
				__close = function(_, e) RESET_LOG[#RESET_LOG + 1] = "closed:" .. tostring(e) end,
			})
			coroutine.yield(42)
			return 99
		end
	`)
	if err := s.SetThreadFunc(co, fnRes[0]); err != nil {
		t.Fatalf("SetThreadFunc: %v", err)
	}
	mustDoStringL2(t, s, `
		local ok, v = coroutine.resume(CO)
		assert(ok and v == 42 and #RESET_LOG == 0)
	`)
	if err := s.ResetThread(co); err != nil {
		t.Fatalf("ResetThread: %v", err)
	}
	mustDoStringL2(t, s, `
		assert(#RESET_LOG == 1 and RESET_LOG[1] == "closed:nil", tostring(RESET_LOG[1]))
		assert(coroutine.status(CO) == "dead")
	`)
	// Re-arm and reuse the reset thread cleanly!
	if err := s.SetThreadFunc(co, fnRes[0]); err != nil {
		t.Fatalf("SetThreadFunc after ResetThread: %v", err)
	}
	mustDoStringL2(t, s, `
		local ok1, v1 = coroutine.resume(CO)
		assert(ok1 and v1 == 42)
		local ok2, v2 = coroutine.resume(CO)
		assert(ok2 and v2 == 99)
		assert(#RESET_LOG == 2)
	`)
	if err := s.CloseThread(co); err != nil {
		t.Fatalf("CloseThread: %v", err)
	}
}

func TestLayer2CheckStackAndNestingLimiter(t *testing.T) {
	s := vm.NewState()
	defer s.Close()

	if !s.CheckStack(100) {
		t.Fatal("CheckStack(100) unexpectedly failed")
	}
	if s.CheckStack(-1) {
		t.Fatal("CheckStack(-1) must return false")
	}
	if s.CheckStack(2_000_000) {
		t.Fatal("CheckStack(2_000_000) must fail above LUAI_MAXSTACK")
	}

	// Verify EnterGoCall/LeaveGoCall shares C-stack budget with compiler.NestingLimiter.
	var limCount int
	var lim compiler.NestingLimiter = &testLimiter{limit: 6, count: &limCount}
	_, err := compiler.Compile("=nest", "return (((1)))", compiler.WithNestingLimiter(lim))
	if err != nil {
		t.Fatalf("expected 3 parens to succeed under limit 6, got: %v", err)
	}
	limCount = 0
	_, err = compiler.Compile("=nest", "return (((((((1)))))))", compiler.WithNestingLimiter(lim))
	if err == nil || !strings.Contains(err.Error(), "C stack overflow") {
		t.Fatalf("expected C stack overflow error, got: %v", err)
	}

	if err := s.EnterGoCall(); err != nil {
		t.Fatalf("EnterGoCall: %v", err)
	}
	s.LeaveGoCall()
}

type testLimiter struct {
	limit int
	count *int
}

func (l *testLimiter) Enter() error {
	*l.count++
	if *l.count > l.limit {
		return errors.New("C stack overflow")
	}
	return nil
}

func (l *testLimiter) Leave() {
	*l.count--
}

func TestLayer2HostDebugAPI(t *testing.T) {
	s := vm.NewState()
	defer s.Close()

	var (
		inspectedDepth int
		inspectedName  string
		inspectedLocal string
		inspectedVal   int64
	)
	s.SetGlobal("inspect_caller", s.NativeValue(&vm.NativeFunc{
		Name: "inspect_caller",
		Fn: func(st *vm.State, _ []vm.Value) ([]vm.Value, error) {
			inspectedDepth = st.StackDepth(nil)
			if !st.HasStack(nil, 1) || st.HasStack(nil, 99) {
				t.Errorf("HasStack mismatch at depth %d", inspectedDepth)
			}
			di, ok, err := st.GetStackInfo(nil, 1, "nSluf")
			if err != nil || !ok {
				t.Fatalf("GetStackInfo(1): ok=%v err=%v", ok, err)
			}
			inspectedName = di.Name
			nm, val, lok := st.GetLocal(nil, 1, 1)
			if !lok {
				t.Fatal("GetLocal(1, 1) returned false")
			}
			inspectedLocal = nm
			inspectedVal, _ = val.Int()
			if setNm, sok := st.SetLocal(nil, 1, 1, vm.IntValue(777)); !sok || setNm != nm {
				t.Fatalf("SetLocal(1, 1) = (%q, %v), want (%q, true)", setNm, sok, nm)
			}
			return nil, nil
		},
	}))

	res := mustDoStringL2(t, s, `
		local function target(alpha)
			inspect_caller()
			return alpha
		end
		local r = target(123)
		return r
	`)
	if len(res) != 1 {
		t.Fatalf("SetLocal mutation not observed: got %v, want [777]", res)
	}
	if rv, ok := res[0].Int(); !ok || rv != 777 {
		t.Fatalf("SetLocal mutation not observed: got %v, want [777]", res)
	}
	if inspectedName != "target" || inspectedLocal != "alpha" || inspectedVal != 123 || inspectedDepth < 3 {
		t.Fatalf("unexpected inspection: depth=%d name=%q local=%q val=%d",
			inspectedDepth, inspectedName, inspectedLocal, inspectedVal)
	}

	// GetFuncInfo, GetFuncParam, GetUpvalue, SetUpvalue, UpvalueID, UpvalueJoin (with GC barrier)
	fnRes := mustDoStringL2(t, s, `
		local x, y = 10, 20
		local function f1(p1, p2) return x end
		local function f2() return y end
		return f1, f2
	`)
	f1, f2 := fnRes[0], fnRes[1]
	s.SetGlobal("F1", f1)
	s.SetGlobal("F2", f2)
	fi, err := s.GetFuncInfo(f1, "uS")
	if err != nil || fi.NParams != 2 || fi.NUps != 1 || fi.What != "Lua" {
		t.Fatalf("GetFuncInfo(f1) = %+v, err=%v", fi, err)
	}
	if pname, ok := s.GetFuncParam(f1, 2); !ok || pname != "p2" {
		t.Fatalf("GetFuncParam(f1, 2) = (%q, %v), want (\"p2\", true)", pname, ok)
	}
	un, uv, ok := s.GetUpvalue(f1, 1)
	if uvInt, uok := uv.Int(); !ok || un != "x" || !uok || uvInt != 10 {
		t.Fatalf("GetUpvalue(f1, 1) = (%q, %v, %v)", un, uv, ok)
	}
	if un2, ok2 := s.SetUpvalue(f1, 1, vm.IntValue(55)); !ok2 || un2 != "x" {
		t.Fatalf("SetUpvalue(f1, 1) = (%q, %v)", un2, ok2)
	}
	id1, ok1, err := s.UpvalueID(f1, 1)
	id2, ok2, err2 := s.UpvalueID(f2, 1)
	if err != nil || err2 != nil || !ok1 || !ok2 || id1 == id2 {
		t.Fatalf("UpvalueID mismatch: id1=%d(%v,%v) id2=%d(%v,%v)", id1, ok1, err, id2, ok2, err2)
	}
	if err := s.UpvalueJoin(f1, 1, f2, 1); err != nil {
		t.Fatalf("UpvalueJoin: %v", err)
	}
	id1After, _, _ := s.UpvalueID(f1, 1)
	if id1After != id2 {
		t.Fatalf("UpvalueJoin did not unify IDs: %d != %d", id1After, id2)
	}
	// Run full GC cycle after UpvalueJoin to exercise write barrier integrity.
	s.GCCollect()
	rAfter, err := s.Call(f1)
	if err != nil || len(rAfter) != 1 {
		t.Fatalf("f1() after UpvalueJoin+GC = (%v, %v), want [20]", rAfter, err)
	}
	if rv, ok := rAfter[0].Int(); !ok || rv != 20 {
		t.Fatalf("f1() after UpvalueJoin+GC = (%v, %v), want [20]", rAfter, err)
	}

	// SetHostHook / GetHostHook
	var hookHits int
	hookFn := func(_ *vm.State, _ *vm.Thread, _ vm.HookEvent, _ int) error {
		hookHits++
		return nil
	}
	if err := s.SetHostHook(nil, hookFn, vm.HookMaskCall, 0); err != nil {
		t.Fatalf("SetHostHook: %v", err)
	}
	gotFn, gotMask, gotCount := s.GetHostHook(nil)
	if gotFn == nil || gotMask != vm.HookMaskCall || gotCount != 0 {
		t.Fatalf("GetHostHook = (%v, %v, %d), want (non-nil, HookMaskCall, 0)", gotFn != nil, gotMask, gotCount)
	}
	mustDoStringL2(t, s, `local function g() return 1 end; return g()`)
	if hookHits == 0 {
		t.Fatal("HostHook did not fire")
	}
	_ = s.SetHostHook(nil, nil, 0, 0)
}

func TestLayer2ContArgsRootedAcrossGCInContinuation(t *testing.T) {
	s := vm.NewState()
	defer s.Close()

	// 1. CallCont callee yields then returns a fresh table; continuation triggers full GC.
	s.SetGlobal("call_cont_gc", s.NativeValue(&vm.NativeFunc{
		Name: "call_cont_gc",
		Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
			return st.CallCont(args[0], nil, func(st2 *vm.State, status vm.ErrorKind, rargs []vm.Value) ([]vm.Value, error) {
				st2.CollectFull()
				return rargs, nil
			})
		},
	}))

	// 2. YieldCont resumed with a fresh table; continuation triggers full GC.
	s.SetGlobal("yield_cont_gc", s.NativeValue(&vm.NativeFunc{
		Name: "yield_cont_gc",
		Fn: func(st *vm.State, _ []vm.Value) ([]vm.Value, error) {
			return st.YieldCont([]vm.Value{vm.StringValue(st.Intern("wait"))}, func(st2 *vm.State, status vm.ErrorKind, rargs []vm.Value) ([]vm.Value, error) {
				st2.CollectFull()
				return rargs, nil
			})
		},
	}))

	// 3. PCallCont callee yields then raises a fresh table error; continuation triggers full GC.
	s.SetGlobal("pcall_cont_gc", s.NativeValue(&vm.NativeFunc{
		Name: "pcall_cont_gc",
		Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
			return st.PCallCont(args[0], vm.NilValue(), nil, func(st2 *vm.State, status vm.ErrorKind, rargs []vm.Value) ([]vm.Value, error) {
				st2.CollectFull()
				return append([]vm.Value{vm.IntValue(int64(status))}, rargs...), nil
			})
		},
	}))

	mustDoStringL2(t, s, `
		local weak = setmetatable({}, { __mode = "v" })

		-- Branch 1: CallCont callee yields then returns fresh table
		local co1 = coroutine.create(function()
			return call_cont_gc(function()
				coroutine.yield("p1")
				local fresh = { tag = "call_cont_alive" }
				weak.c1 = fresh
				return fresh
			end)
		end)
		local ok, y = coroutine.resume(co1)
		assert(ok and y == "p1")
		local ok2, t1 = coroutine.resume(co1)
		assert(ok2 and type(t1) == "table" and t1.tag == "call_cont_alive")
		assert(weak.c1 == t1, "CallCont argument was collected inside continuation")

		-- Branch 2: YieldCont resumed with fresh table
		local co2 = coroutine.create(function()
			return yield_cont_gc()
		end)
		local ok3, y2 = coroutine.resume(co2)
		assert(ok3 and y2 == "wait")
		local function resumeWithFresh()
			local fresh = { tag = "yield_cont_alive" }
			weak.c2 = fresh
			return coroutine.resume(co2, fresh)
		end
		local ok4, t2 = resumeWithFresh()
		assert(ok4 and type(t2) == "table" and t2.tag == "yield_cont_alive")
		assert(weak.c2 == t2, "YieldCont argument was collected inside continuation")

		-- Branch 3: PCallCont yields then raises fresh table error
		local co3 = coroutine.create(function()
			return pcall_cont_gc(function()
				coroutine.yield("p3")
				local fresh = { tag = "pcall_err_alive" }
				weak.c3 = fresh
				error(fresh)
			end)
		end)
		local ok5, y3 = coroutine.resume(co3)
		assert(ok5 and y3 == "p3")
		local ok6, st3, t3 = coroutine.resume(co3)
		assert(ok6 and st3 ~= 0 and type(t3) == "table" and t3.tag == "pcall_err_alive")
		assert(weak.c3 == t3, "PCallCont error object was collected inside continuation")
	`)
}

func TestLayer2NativeResultsRootedAcrossToCloseGC(t *testing.T) {
	s := vm.NewState()
	defer s.Close()

	// Native registers args[0] with ToClose, calls args[1]() to create a fresh table,
	// and returns that table while __close triggers a full GC.
	nativeWithTBC := s.NativeValue(&vm.NativeFunc{
		Name: "tbc_ret_fresh",
		Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
			if err := st.ToClose(1, args[0]); err != nil {
				return nil, err
			}
			return st.Call(args[1])
		},
	})
	s.SetGlobal("tbc_ret_fresh", nativeWithTBC)

	// Direct s.Call helper (exercises callOnThread unhooked & callNativeHooked).
	s.SetGlobal("direct_call_tbc", s.NativeValue(&vm.NativeFunc{
		Name: "direct_call_tbc",
		Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
			return st.Call(nativeWithTBC, args[0], args[1])
		},
	}))

	mustDoStringL2(t, s, `
		local weak = setmetatable({}, { __mode = "v" })
		local closed = 0
		local closer = setmetatable({}, {
			__close = function()
				closed = closed + 1
				collectgarbage("collect")
			end,
		})
		local function makeFresh(key)
			return function()
				local fresh = { tag = key }
				weak[key] = fresh
				return fresh
			end
		end

		-- 1. Normal Lua OP_CALL (both yieldable and non-yieldable)
		local r1 = tbc_ret_fresh(closer, makeFresh("k1"))
		assert(type(r1) == "table" and r1.tag == "k1" and weak.k1 == r1)

		-- 2. Direct callOnThread path (non-yieldable C boundary)
		local r2 = direct_call_tbc(closer, makeFresh("k2"))
		assert(type(r2) == "table" and r2.tag == "k2" and weak.k2 == r2)

		-- 3. Hooked path (callNativeHooked)
		local hits = 0
		debug.sethook(function() hits = hits + 1 end, "cr")
		local r3 = direct_call_tbc(closer, makeFresh("k3"))
		local r4 = tbc_ret_fresh(closer, makeFresh("k4"))
		debug.sethook()
		assert(hits > 0)
		assert(type(r3) == "table" and r3.tag == "k3" and weak.k3 == r3)
		assert(type(r4) == "table" and r4.tag == "k4" and weak.k4 == r4)
		-- 4. Tailcall path (OP_TAILCALL)
		local function tailCall()
			return tbc_ret_fresh(closer, makeFresh("k5"))
		end
		local r5 = tailCall()
		assert(type(r5) == "table" and r5.tag == "k5" and weak.k5 == r5)
		assert(closed == 5, "expected 5 closes, got " .. tostring(closed))
	`)
}

func TestLayer2YieldableNativeTBCAllDispatchPaths(t *testing.T) {
	s := vm.NewState()
	defer s.Close()

	// Native that registers args[0] as ToClose and returns args[1:] (or a fresh table if args[1] is a tag string).
	nativeTBC := s.NativeValue(&vm.NativeFunc{
		Name: "native_tbc",
		Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
			if err := st.ToClose(1, args[0]); err != nil {
				return nil, err
			}
			return args[1:], nil
		},
	})
	s.SetGlobal("native_tbc", nativeTBC)

	// Native wrapper using CallCont to invoke native_tbc yieldably.
	s.SetGlobal("callcont_native_tbc", s.NativeValue(&vm.NativeFunc{
		Name: "callcont_native_tbc",
		Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
			return st.CallCont(nativeTBC, args, func(_ *vm.State, status vm.ErrorKind, res []vm.Value) ([]vm.Value, error) {
				if status != vm.ErrYield {
					return nil, fmt.Errorf("unexpected status %v", status)
				}
				return res, nil
			})
		},
	}))

	// Native __close metamethod that itself registers a ToClose whose __close yields,
	// and a synchronous native __close (tests both pushed=true and placed=true,pushed=false).
	s.SetGlobal("make_nested_native_closer", s.NativeValue(&vm.NativeFunc{
		Name: "make_nested_native_closer",
		Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
			inner := args[0]
			return []vm.Value{st.NativeValue(&vm.NativeFunc{
				Name: "nested_native_close",
				Fn: func(st2 *vm.State, _ []vm.Value) ([]vm.Value, error) {
					return nil, st2.ToClose(1, inner)
				},
			})}, nil
		},
	}))

	syncCloseHits := 0
	s.SetGlobal("sync_native_close", s.NativeValue(&vm.NativeFunc{
		Name: "sync_native_close",
		Fn: func(_ *vm.State, _ []vm.Value) ([]vm.Value, error) {
			syncCloseHits++
			return nil, nil
		},
	}))

	// Native __add / __concat / __pairs / iterator helpers that register closer from self.closer.
	s.SetGlobal("make_mm_native", s.NativeValue(&vm.NativeFunc{
		Name: "make_mm_native",
		Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
			closer := args[0]
			retVal := args[1]
			return []vm.Value{st.NativeValue(&vm.NativeFunc{
				Name: "mm_native_tbc",
				Fn: func(st2 *vm.State, _ []vm.Value) ([]vm.Value, error) {
					if err := st2.ToClose(1, closer); err != nil {
						return nil, err
					}
					return []vm.Value{retVal}, nil
				},
			})}, nil
		},
	}))

	mustDoStringL2(t, s, `
		local function newYieldCloser(tag)
			local closed = false
			local obj = setmetatable({}, {
				__close = function(_, err)
					coroutine.yield("close:" .. tag, err)
					closed = true
				end,
			})
			return obj, function() return closed end
		end

		local function runYielding(fn, expectedTag, ...)
			local co = coroutine.create(fn)
			local ok1, y1, yerr = coroutine.resume(co, ...)
			assert(ok1, "first resume failed: " .. tostring(y1))
			assert(y1 == "close:" .. expectedTag, "expected yield close:" .. expectedTag .. ", got " .. tostring(y1))
			assert(yerr == nil, "unexpected close err: " .. tostring(yerr))
			local res = { coroutine.resume(co) }
			assert(res[1], "second resume failed: " .. tostring(res[2]))
			return table.unpack(res, 2)
		end

		-- 1. pcall(native_tbc, ...)
		do
			local c, isClosed = newYieldCloser("pcall")
			local ok, v1, v2 = runYielding(function()
				return pcall(native_tbc, c, "a", "b")
			end, "pcall")
			assert(ok == true and v1 == "a" and v2 == "b" and isClosed())
		end

		-- 2. xpcall(native_tbc, msgh, ...)
		do
			local c, isClosed = newYieldCloser("xpcall")
			local ok, v1 = runYielding(function()
				return xpcall(native_tbc, function(e) return "handled:" .. tostring(e) end, c, 42)
			end, "xpcall")
			assert(ok == true and v1 == 42 and isClosed())
		end

		-- 3. coroutine.create(native_tbc) (native coroutine entry)
		do
			local c, isClosed = newYieldCloser("coro_entry")
			local v1, v2 = runYielding(native_tbc, "coro_entry", c, "x", "y")
			assert(v1 == "x" and v2 == "y" and isClosed())
		end

		-- 4. Callable table (__call = native_tbc)
		do
			local c, isClosed = newYieldCloser("call_mm")
			local callable = setmetatable({}, { __call = function(self, ...) return native_tbc(...) end })
			-- Direct native __call without Lua wrapper:
			local directCallable = setmetatable({}, { __call = native_tbc })
			-- directCallable(x, y) calls native_tbc(directCallable, x, y), so give directCallable __close:
			setmetatable(directCallable, {
				__call = native_tbc,
				__close = function() coroutine.yield("close:direct_call") end,
			})
			local r1, r2 = runYielding(function()
				return directCallable("p", "q")
			end, "direct_call")
			assert(r1 == "p" and r2 == "q")
			assert(callable ~= nil and c ~= nil and not isClosed())
		end

		-- 5. __add and __concat native metamethods
		do
			local c1, isClosed1 = newYieldCloser("add")
			local lhs = setmetatable({}, { __add = make_mm_native(c1, 99) })
			local sum = runYielding(function() return lhs + 1 end, "add")
			assert(sum == 99 and isClosed1())

			local c2, isClosed2 = newYieldCloser("concat")
			local rhs = setmetatable({}, { __concat = make_mm_native(c2, "joined") })
			local cat = runYielding(function() return "a" .. rhs end, "concat")
			assert(cat == "joined" and isClosed2())
		end

		-- 6. OP_TFORCALL native iterator
		do
			local c, isClosed = newYieldCloser("tfor")
			local step = 0
			local iter = make_mm_native(c, nil)
			local got = runYielding(function()
				local n = 0
				for v in iter do
					n = n + 1
				end
				return n
			end, "tfor")
			assert(got == 0 and step == 0 and isClosed())
		end

		-- 7. CallCont -> native_tbc
		do
			local c, isClosed = newYieldCloser("callcont")
			local r1, r2 = runYielding(function()
				return callcont_native_tbc(c, "cc1", "cc2")
			end, "callcont")
			assert(r1 == "cc1" and r2 == "cc2" and isClosed())
		end

		-- 7b. __pairs = native_tbc (yieldable intrinsic __pairs dispatch)
		do
			local c, isClosed = newYieldCloser("pairs")
			local iterable = setmetatable({}, {
				__pairs = make_mm_native(c, function() return nil end),
			})
			local n = runYielding(function()
				local count = 0
				for _ in pairs(iterable) do
					count = count + 1
				end
				return count
			end, "pairs")
			assert(n == 0 and isClosed())
		end

		-- 8. Nested native __close registering a yielding Lua __close
		do
			local inner, isClosed = newYieldCloser("nested")
			local outer = setmetatable({}, { __close = make_nested_native_closer(inner) })
			local ok, v = runYielding(function()
				return pcall(native_tbc, outer, "ok_nested")
			end, "nested")
			assert(ok == true and v == "ok_nested" and isClosed())
		end

		-- 9. Synchronous native __close across yieldable paths (placed=true, pushed=false)
		do
			local sc = setmetatable({}, { __close = sync_native_close })
			local co = coroutine.create(function()
				local ok, v = pcall(native_tbc, sc, "sync_pcall")
				assert(ok and v == "sync_pcall")
				local a = setmetatable({}, { __add = make_mm_native(sc, 7) })
				assert(a + 1 == 7)
				local b = setmetatable({}, { __concat = make_mm_native(sc, "ok") })
				assert("x" .. b == "ok")
				local c1 = callcont_native_tbc(sc, "sync_cc")
				assert(c1 == "sync_cc")
				return "done"
			end)
			local ok, r = coroutine.resume(co)
			assert(ok and r == "done")

			local coEntry = coroutine.create(native_tbc)
			local ok2, r2 = coroutine.resume(coEntry, sc, "entry_sync")
			assert(ok2 and r2 == "entry_sync")
		end
	`)
	if syncCloseHits != 5 {
		t.Fatalf("expected 5 sync native closes, got %d", syncCloseHits)
	}
}

func TestLayer2FastFnToClose(t *testing.T) {
	s := vm.NewState()
	defer s.Close()

	// Unhooked FastFn registering ToClose and returning a fresh table (or args[1]).
	s.SetGlobal("fast_tbc", s.NativeValue(&vm.NativeFunc{
		Name: "fast_tbc",
		FastFn: func(st *vm.State, args []vm.Value) (vm.Value, error) {
			if err := st.ToClose(1, args[0]); err != nil {
				return vm.NilValue(), err
			}
			if len(args) >= 2 && args[1].IsString() && st.StringOf(st.AsString(args[1])) == "error" {
				return vm.NilValue(), fmt.Errorf("fast_boom")
			}
			if len(args) >= 2 && args[1].IsString() && st.StringOf(st.AsString(args[1])) == "early" {
				if err := st.CloseSlot(1); err != nil {
					return vm.NilValue(), err
				}
				return vm.IntValue(77), nil
			}
			if len(args) >= 2 && args[1].IsFunction() {
				res, err := st.Call(args[1])
				if err != nil {
					return vm.NilValue(), err
				}
				if len(res) > 0 {
					return res[0], nil
				}
				return vm.NilValue(), nil
			}
			return vm.IntValue(123), nil
		},
	}))

	// Unhooked FastFn registering ToClose and yielding via YieldCont.
	s.SetGlobal("fast_tbc_yieldk", s.NativeValue(&vm.NativeFunc{
		Name: "fast_tbc_yieldk",
		FastFn: func(st *vm.State, args []vm.Value) (vm.Value, error) {
			if err := st.ToClose(1, args[0]); err != nil {
				return vm.NilValue(), err
			}
			_, err := st.YieldCont([]vm.Value{vm.StringValue(st.Intern("fast_y"))}, func(_ *vm.State, status vm.ErrorKind, res []vm.Value) ([]vm.Value, error) {
				if status != vm.ErrYield {
					return nil, fmt.Errorf("unexpected status %v", status)
				}
				return res, nil
			})
			return vm.NilValue(), err
		},
	}))

	// Unhooked FastFn registering ToClose and calling a Lua function via CallCont.
	s.SetGlobal("fast_tbc_callcont", s.NativeValue(&vm.NativeFunc{
		Name: "fast_tbc_callcont",
		FastFn: func(st *vm.State, args []vm.Value) (vm.Value, error) {
			if err := st.ToClose(1, args[0]); err != nil {
				return vm.NilValue(), err
			}
			res, err := st.CallCont(args[1], nil, func(_ *vm.State, status vm.ErrorKind, r []vm.Value) ([]vm.Value, error) {
				if status != vm.ErrYield {
					return nil, fmt.Errorf("unexpected status %v", status)
				}
				return r, nil
			})
			if err != nil {
				return vm.NilValue(), err
			}
			if len(res) > 0 {
				return res[0], nil
			}
			return vm.NilValue(), nil
		},
	}))

	// Regular framed native registering ToClose at caller-specified slot (for exact parity check with FastFn).
	s.SetGlobal("regular_tbc_slot", s.NativeValue(&vm.NativeFunc{
		Name: "regular_tbc_slot",
		Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
			slot := 1
			if len(args) >= 2 {
				if iv, ok := args[1].Int(); ok {
					slot = int(iv)
				}
			}
			return nil, st.ToClose(slot, args[0])
		},
	}))

	// Unhooked FastFn registering ToClose at caller-specified slot (tests slot <= 0 vs slot > 0).
	s.SetGlobal("fast_tbc_slot", s.NativeValue(&vm.NativeFunc{
		Name: "fast_tbc_slot",
		FastFn: func(st *vm.State, args []vm.Value) (vm.Value, error) {
			slot := 1
			if len(args) >= 2 {
				if iv, ok := args[1].Int(); ok {
					slot = int(iv)
				}
			}
			return vm.NilValue(), st.ToClose(slot, args[0])
		},
	}))

	mustDoStringL2(t, s, `
		local log = {}
		local function mkCloser(name, doGC, doYield)
			return setmetatable({}, {
				__close = function(_, err)
					if doYield then
						coroutine.yield("yield_close:" .. name)
					end
					if doGC then
						collectgarbage("collect")
					end
					log[#log+1] = name .. (err and (":" .. tostring(err)) or "")
				end,
			})
		end

		-- 1. Unhooked FastFn OP_CALL drains ToClose immediately upon FastFn return (before caller continues)
		do
			local function caller()
				local r = fast_tbc(mkCloser("c1"))
				assert(r == 123)
				log[#log+1] = "after_fast"
			end
			caller()
			assert(log[1] == "c1" and log[2] == "after_fast", "expected c1 before after_fast, got: " .. table.concat(log, ","))
		end

		-- 2. Unhooked FastFn returning fresh table survives GC triggered by __close
		do
			local weak = setmetatable({}, { __mode = "v" })
			local r = fast_tbc(mkCloser("c2", true), function()
				local t = { k = "alive" }
				weak.t = t
				return t
			end)
			assert(type(r) == "table" and r.k == "alive" and weak.t == r)
		end

		-- 3. Unhooked FastFn with CloseSlot early drains cleanly without leaking frame
		do
			log = {}
			local r = fast_tbc(mkCloser("c3"), "early")
			assert(r == 77 and #log == 1 and log[1] == "c3")
		end

		-- 4. Unhooked FastFn returning error closes TBC with error
		do
			log = {}
			local ok, err = pcall(function() return fast_tbc(mkCloser("c4"), "error") end)
			assert(not ok and tostring(err):find("fast_boom", 1, true))
			assert(#log == 1 and log[1]:find("^c4:.*fast_boom"))
		end

		-- 5. Non-closable value matches PUC-Rio C-frame bare error identically for FastFn (unhooked/hooked) and Fn
		do
			local wantCTemp = "variable '(C temporary)' got a non-closable value"
			local wantQ = "variable '?' got a non-closable value"

			local ok1, err1 = pcall(function() return fast_tbc({}) end)
			assert(not ok1 and err1 == wantCTemp, "unhooked FastFn got: " .. tostring(err1))

			local ok2, err2 = pcall(function() return regular_tbc_slot({}, 1) end)
			assert(not ok2 and err2 == wantCTemp, "regular Fn got: " .. tostring(err2))

			local ok3, err3 = pcall(function() return fast_tbc_slot({}, 0) end)
			assert(not ok3 and err3 == wantQ, "unhooked FastFn slot 0 got: " .. tostring(err3))

			local ok4, err4 = pcall(function() return regular_tbc_slot({}, 0) end)
			assert(not ok4 and err4 == wantQ, "regular Fn slot 0 got: " .. tostring(err4))

			debug.sethook(function() end, "cr")
			local ok5, err5 = pcall(function() return fast_tbc({}) end)
			debug.sethook()
			assert(not ok5 and err5 == wantCTemp, "hooked FastFn got: " .. tostring(err5))
		end

		-- 6. Unhooked FastFn OP_TAILCALL closes immediately on normal return and yields cleanly in coroutine
		do
			log = {}
			local function tailDirect()
				return fast_tbc(mkCloser("c5"))
			end
			assert(tailDirect() == 123)
			assert(#log == 1 and log[1] == "c5")

			log = {}
			local co = coroutine.create(function()
				local function tailYield()
					return fast_tbc(mkCloser("c6", false, true))
				end
				return tailYield()
			end)
			local ok1, y1 = coroutine.resume(co)
			assert(ok1 and y1 == "yield_close:c6")
			local ok2, r2 = coroutine.resume(co)
			assert(ok2 and r2 == 123 and #log == 1 and log[1] == "c6")
		end

		-- 7. Unhooked FastFn with ToClose + YieldCont closes upon continuation return
		do
			log = {}
			local co = coroutine.create(function()
				local v = fast_tbc_yieldk(mkCloser("c7"))
				log[#log+1] = "after_yieldk:" .. tostring(v)
				return v
			end)
			local ok1, y1 = coroutine.resume(co)
			assert(ok1 and y1 == "fast_y" and #log == 0)
			local ok2, r2 = coroutine.resume(co, "resumed_val")
			assert(ok2 and r2 == "resumed_val")
			assert(log[1] == "c7" and log[2] == "after_yieldk:resumed_val")
		end

		-- 8. Unhooked FastFn in coroutine with yielding __close via OP_CALL
		do
			log = {}
			local co = coroutine.create(function()
				local r = fast_tbc(mkCloser("c8", false, true))
				log[#log+1] = "after_c8"
				return r
			end)
			local ok1, y1 = coroutine.resume(co)
			assert(ok1 and y1 == "yield_close:c8")
			local ok2, r2 = coroutine.resume(co)
			assert(ok2 and r2 == 123 and log[1] == "c8" and log[2] == "after_c8")
		end

		-- 9. Unhooked FastFn with ToClose + CallCont yielding inside Lua callee
		do
			log = {}
			local co = coroutine.create(function()
				local r = fast_tbc_callcont(mkCloser("c9"), function()
					local v = coroutine.yield("from_callee")
					return v .. "_ok"
				end)
				log[#log+1] = "after_c9:" .. tostring(r)
				return r
			end)
			local ok1, y1 = coroutine.resume(co)
			assert(ok1 and y1 == "from_callee" and #log == 0)
			local ok2, r2 = coroutine.resume(co, "hello")
			assert(ok2 and r2 == "hello_ok")
			assert(log[1] == "c9" and log[2] == "after_c9:hello_ok")
		end

		-- 10. Hooked vs unhooked FastFn parity (plus enabling return hook mid-call)
		do
			log = {}
			local hits = 0
			debug.sethook(function() hits = hits + 1 end, "cr")
			local r = fast_tbc(mkCloser("c10"))
			debug.sethook()
			assert(r == 123 and hits > 0 and #log == 1 and log[1] == "c10")
		end
	`)
}

func TestLayer2YieldValsRootedAcrossGC(t *testing.T) {
	s := vm.NewState()
	defer s.Close()

	// Yield a fresh table obtained from args[0]() under tight memory limit so
	// setYieldVals triggers emergency GC while growing yieldValsRef.
	makeYielder := func(useCont bool) vm.Value {
		return s.NativeValue(&vm.NativeFunc{
			Name: "yield_fresh_under_gc",
			Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
				fresh, err := st.Call(args[0])
				if err != nil {
					return nil, err
				}
				// Allocate collectable garbage, then cap memory right above current usage
				// so growing yieldValsRef hits checkMemWithRoots emergency GC.
				for range 64 {
					st.NewTable(8, 8)
				}
				st.SetMemoryLimit(st.MemoryUsage() + 16)
				if useCont {
					return st.YieldCont(fresh, func(st2 *vm.State, _ vm.ErrorKind, r []vm.Value) ([]vm.Value, error) {
						st2.SetMemoryLimit(0)
						return r, nil
					})
				}
				return st.Yield(fresh...)
			},
		})
	}
	s.SetGlobal("yield_fresh", makeYielder(false))
	s.SetGlobal("yieldk_fresh", makeYielder(true))
	s.SetGlobal("clear_mem_limit", s.NativeValue(&vm.NativeFunc{
		Name: "clear_mem_limit",
		Fn: func(st *vm.State, _ []vm.Value) ([]vm.Value, error) {
			st.SetMemoryLimit(0)
			return nil, nil
		},
	}))

	mustDoStringL2(t, s, `
		local weak = setmetatable({}, { __mode = "v" })
		local function mkFresh(k)
			return function()
				local t = { tag = k }
				weak[k] = t
				return t
			end
		end

		-- 1. Plain Yield
		local co1 = coroutine.create(function()
			return yield_fresh(mkFresh("y1"))
		end)
		local ok1, r1 = coroutine.resume(co1)
		clear_mem_limit()
		assert(ok1, "co1 resume failed: " .. tostring(r1))
		assert(type(r1) == "table" and r1.tag == "y1" and weak.y1 == r1, "Yield result collected during buffer growth")

		-- 2. YieldCont
		local co2 = coroutine.create(function()
			return yieldk_fresh(mkFresh("y2"))
		end)
		local ok2, r2 = coroutine.resume(co2)
		clear_mem_limit()
		assert(ok2, "co2 resume failed: " .. tostring(r2))
		assert(type(r2) == "table" and r2.tag == "y2" and weak.y2 == r2, "YieldCont result collected during buffer growth")
		local ok3, r3 = coroutine.resume(co2, "done")
		assert(ok3 and r3 == "done")
	`)
}

func TestLayer2NativeCloseNestingLimit(t *testing.T) {
	s := vm.NewState()
	defer s.Close()

	remaining := 500
	var recursiveCloser vm.Value
	recursiveCloser = s.NativeValue(&vm.NativeFunc{
		Name: "recursive_native_close",
		Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
			if remaining > 0 {
				remaining--
				if err := st.ToClose(1, args[0]); err != nil {
					return nil, err
				}
			}
			return nil, nil
		},
	})
	s.SetGlobal("recursive_native_close", recursiveCloser)
	s.SetGlobal("arm_native_tbc", s.NativeValue(&vm.NativeFunc{
		Name: "arm_native_tbc",
		Fn: func(st *vm.State, args []vm.Value) ([]vm.Value, error) {
			return nil, st.ToClose(1, args[0])
		},
	}))

	mustDoStringL2(t, s, `
		local obj = setmetatable({}, { __close = recursive_native_close })
		local co = coroutine.create(function()
			local ok, err = pcall(arm_native_tbc, obj)
			assert(not ok, "expected C stack overflow from recursive native __close")
			assert(tostring(err):find("C stack overflow", 1, true), "unexpected error: " .. tostring(err))
			-- Verify cCallFrames was cleanly balanced after unwind.
			local ok2, r2 = pcall(function() return "recovered" end)
			assert(ok2 and r2 == "recovered")
			return "ok"
		end)
		local ok, res = coroutine.resume(co)
		assert(ok and res == "ok", "coroutine failed: " .. tostring(res))
	`)
	if remaining <= 250 {
		t.Fatalf("expected C stack overflow well before 500 recursions, remaining=%d", remaining)
	}
}

func TestLayer2ProtectedLuaErrorLocationInsideNativeCallback(t *testing.T) {
	s := vm.NewState()
	defer s.Close()

	innerChunk, err := s.LoadChunk([]byte("return nil + 1\n"), "@inner.lua")
	if err != nil {
		t.Fatalf("LoadChunk inner failed: %v", err)
	}
	innerBadSelf, err := s.LoadChunk([]byte("local x = 1; return string.sub(nil, 1)\n"), "@inner_arg.lua")
	if err != nil {
		t.Fatalf("LoadChunk inner_arg failed: %v", err)
	}

	var gotCP, gotCPK, gotArg string
	nativeHost := s.NativeValue(&vm.NativeFunc{
		Name: "native_host",
		Fn: func(st *vm.State, _ []vm.Value) ([]vm.Value, error) {
			_, errVal, ok, abortErr := st.CallProtected(innerChunk, vm.NilValue())
			if abortErr != nil {
				return nil, abortErr
			}
			if ok {
				return nil, fmt.Errorf("expected CallProtected to fail")
			}
			gotCP = st.FormatValue(errVal)

			_, kind, errVal2, abortErr2 := st.CallProtectedKind(innerChunk, vm.NilValue())
			if abortErr2 != nil {
				return nil, abortErr2
			}
			if kind != vm.ErrRun {
				return nil, fmt.Errorf("expected ErrRun, got %v", kind)
			}
			gotCPK = st.FormatValue(errVal2)

			_, errVal3, ok3, abortErr3 := st.CallProtected(innerBadSelf, vm.NilValue())
			if abortErr3 != nil {
				return nil, abortErr3
			}
			if ok3 {
				return nil, fmt.Errorf("expected inner_arg to fail")
			}
			gotArg = st.FormatValue(errVal3)
			return nil, nil
		},
	})

	if _, err := s.Call(nativeHost); err != nil {
		t.Fatalf("s.Call(nativeHost) failed: %v", err)
	}
	want := "inner.lua:1: attempt to perform arithmetic on a nil value"
	if gotCP != want {
		t.Fatalf("CallProtected error = %q, want %q", gotCP, want)
	}
	if gotCPK != want {
		t.Fatalf("CallProtectedKind error = %q, want %q", gotCPK, want)
	}
	if !strings.HasPrefix(gotArg, "inner_arg.lua:1: bad argument #1 to 'sub'") {
		t.Fatalf("inner_arg error = %q, want inner_arg.lua:1 prefix with callee name 'sub'", gotArg)
	}
}
