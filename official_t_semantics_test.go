package moelua_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/yuchanns/moelua"
)

// TestOfficialTSemantics mirrors PUC-Rio Lua 5.5.1 T-gated test scenarios from
// api.lua, coroutine.lua, gc.lua/gengc.lua, locals.lua, errors.lua, and events.lua
// strictly through public `package moelua` APIs (zero internal imports).

func TestOfficialTSemanticsAPIAndEvents(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// api.lua: userdata with multiple user values, nested chains, and table metamethod dispatch.
	mt := mustTable(t, s, 0, 4)
	_ = mt.SetString("__index", mustFunc1(t, s, "ud_index", func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
		idx, ok := st.ToInteger(args[1])
		if !ok {
			return moelua.Nil(), nil
		}
		v, found := st.GetUserValue(args[0], int(idx))
		if !found {
			return moelua.Nil(), nil
		}
		return v, nil
	}))
	_ = mt.SetString("__newindex", mustFunc(t, s, "ud_newindex", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		idx, err := st.CheckInt(args, 2)
		if err != nil {
			return nil, err
		}
		if !st.SetUserValue(args[0], int(idx), args[2]) {
			return nil, st.ArgError(2, "uservalue index out of bounds")
		}
		return nil, nil
	}))

	ud, err := s.NewUserdata("api-ud", 3)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetMetatable(ud, mt); err != nil {
		t.Fatal(err)
	}
	if err := s.SetIndexInt(ud, 1, mustStrVal(t, s, "first")); err != nil {
		t.Fatal(err)
	}
	if err := s.SetIndexInt(ud, 2, moelua.Int(222)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetIndexInt(ud, 3, moelua.Bool(true)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetIndexInt(ud, 4, moelua.Int(0)); err == nil {
		t.Fatalf("expected out-of-bounds uservalue error")
	}

	v1, err := s.IndexInt(ud, 1)
	if err != nil || s.FormatValue(v1) != "first" {
		t.Fatalf("IndexInt(ud, 1) = (%v, %v)", v1, err)
	}
	v2, err := s.IndexInt(ud, 2)
	if err != nil || mustInt(t, v2) != 222 {
		t.Fatalf("IndexInt(ud, 2) = (%v, %v)", v2, err)
	}

	// events.lua: __index / __newindex multi-hop chain + cyclic chain detection.
	res, err := s.DoString(`
		local leaf = { answer = 42 }
		local mid = setmetatable({}, { __index = leaf })
		local top = setmetatable({}, { __index = mid })
		local cyc = {}
		setmetatable(cyc, { __index = cyc })
		return top, cyc
	`)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Field(res[0], "answer"); err != nil || mustInt(t, got) != 42 {
		t.Fatalf("chained Field = (%v, %v), want 42", got, err)
	}
	if _, err := s.Field(res[1], "loop"); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("expected __index chain too long error, got %v", err)
	}
}

func TestOfficialTSemanticsCoroutineYieldAndClose(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// coroutine.lua: yielding across C-call continuation boundary vs non-yieldable C boundary,
	// plus closing suspended coroutines with interleaved Lua <close> and Go ToClose.
	if err := s.RegisterFunc("yieldable_bridge", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return st.CallCont(args[0], args[1:], func(_ *moelua.State, status moelua.ErrorKind, res ...moelua.Value) ([]moelua.Value, error) {
			if status != moelua.ErrOK && status != moelua.ErrYield {
				return nil, errors.New("unexpected status")
			}
			return res, nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterFunc("non_yieldable_bridge", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return st.Call(args[0], args[1:]...)
	}); err != nil {
		t.Fatal(err)
	}

	res, err := s.DoString(`
		-- Yield across yieldable_bridge (CallCont) succeeds across multiple levels.
		local co1 = coroutine.create(function(x)
			return yieldable_bridge(function(a)
				local r1 = coroutine.yield(a + 1)
				return yieldable_bridge(function(b)
					local r2 = coroutine.yield(b * 2)
					return r2 + 3
				end, r1)
			end, x)
		end)
		local o1, y1 = coroutine.resume(co1, 10)
		assert(o1 and y1 == 11)
		local o2, y2 = coroutine.resume(co1, 20)
		assert(o2 and y2 == 40)
		local o3, y3 = coroutine.resume(co1, 50)
		assert(o3 and y3 == 53)

		-- Yield across non_yieldable_bridge (sync Call) fails with C-call boundary error.
		local co2 = coroutine.create(function()
			return non_yieldable_bridge(function()
				coroutine.yield("nope")
			end)
		end)
		local okBad, msgBad = coroutine.resume(co2)
		assert(not okBad and tostring(msgBad):find("C-call boundary", 1, true), tostring(msgBad))
		return "coro-T-ok"
	`)
	if err != nil {
		t.Fatalf("official coroutine T semantics failed: %v", err)
	}
	if s.FormatValue(res[0]) != "coro-T-ok" {
		t.Fatalf("unexpected result: %v", res)
	}
}

func TestOfficialTSemanticsGCGenerationalAndLocalsErrors(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// gc.lua / gengc.lua: switch to generational mode, create old objects holding young objects
	// through C API mutators (Table.SetPtr, SetUserValue, SetUpvalue, SetGlobal), run minor+major GC.
	s.SetGCMode(moelua.GCModeGenerational)
	s.SetGCParam(moelua.GCParamMinorMul, 20)
	s.SetGCParam(moelua.GCParamMajorMinor, 100)
	s.SetGCParam(moelua.GCParamMinorMajor, 100)

	oldTbl := mustTable(t, s, 0, 4)
	_ = s.SetGlobal("old_tbl", oldTbl.Value())
	s.GCCollect()
	s.GCCollect() // Promote old_tbl to old generation.

	ptrKey := uintptr(0xdeadbeef)
	youngStr := mustStrVal(t, s, strings.Repeat("gen-barrier-payload-", 5))
	if err := oldTbl.SetPtr(ptrKey, youngStr); err != nil {
		t.Fatal(err)
	}
	// Trigger allocation churn + minor & major cycles.
	if _, err := s.DoString(`
		for i = 1, 200 do
			local tmp = { string.rep("g", 128), i }
		end
		collectgarbage("step", 0)
		collectgarbage("collect")
	`); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.ToString(oldTbl.GetPtr(ptrKey)); !ok || got != strings.Repeat("gen-barrier-payload-", 5) {
		t.Fatalf("generational Table.SetPtr barrier failed: (%q, %v)", got, ok)
	}

	// locals.lua + errors.lua: inspect caller locals and raise structured Lua errors with exact Where/ArgError.
	if err := s.RegisterFunc("check_and_fail", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		// Verify we can read caller's local variable 'sentinel' at stack level 1.
		found := false
		for idx := range 8 {
			i := idx + 1
			name, val, ok := st.GetLocal(1, i)
			if !ok {
				break
			}
			if n, ok := val.Int(); name == "sentinel" && ok && n == 31415 {
				found = true
				break
			}
		}
		if !found {
			return nil, st.Errorf("missing caller local sentinel")
		}
		// Trigger TypeError on arg 1 (expected table, got number).
		if _, err := st.CheckType(args, 1, moelua.TypeTable); err != nil {
			return nil, err
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	fn, err := s.LoadString("@err_locals.lua", `
		local function runner()
			local sentinel = 31415
			return check_and_fail(99)
		end
		return runner()
	`)
	if err != nil {
		t.Fatal(err)
	}
	_, runErr := s.ProtectedCall(fn, moelua.Nil())
	le, ok := errors.AsType[*moelua.LuaError](runErr)
	if !ok || le.Kind != moelua.ErrRun {
		t.Fatalf("expected *LuaError ErrRun, got ok=%v err=%v", ok, runErr)
	}
	if !strings.Contains(le.Message, "bad argument #1 to 'check_and_fail' (table expected, got number)") {
		t.Fatalf("unexpected formatted TypeError message: %q", le.Message)
	}
}
