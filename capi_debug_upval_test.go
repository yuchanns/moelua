package moelua_test

import (
	"strings"
	"testing"

	"github.com/yuchanns/moelua"
)

func TestCAPIDebugStackAndFuncInfo(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// Outside Lua execution, StackDepth == 0 and HasStack(0) == false.
	if s.StackDepth() != 0 || s.HasStack(0) {
		t.Fatalf("idle stack: depth=%d has0=%v", s.StackDepth(), s.HasStack(0))
	}

	var capturedDepth int
	var capturedOuter *moelua.DebugInfo
	var capturedTail *moelua.DebugInfo
	var capturedLocalName string
	var capturedLocalVal int64
	var capturedVararg1 string
	var capturedVararg2 string
	var invalidWhatOK bool

	if err := s.RegisterFunc1("inspect_stack", func(st *moelua.State, _ []moelua.Value) (moelua.Value, error) {
		capturedDepth = st.StackDepth()
		if !st.HasStack(0) || !st.HasStack(1) || !st.HasStack(2) || st.HasStack(100) {
			return moelua.Nil(), st.Errorf("HasStack mismatch at depth %d", capturedDepth)
		}

		// Level 1 = caller 'inner' (a tail-called vararg function).
		info1, ok1 := st.GetStackInfo(1, "nSlutrfL")
		if !ok1 || info1 == nil {
			return moelua.Nil(), st.Errorf("GetStackInfo(1) failed")
		}
		capturedTail = info1

		// Level 2 = 'outer'.
		info2, ok2 := st.GetStackInfo(2, "nSlutrfL")
		if !ok2 || info2 == nil {
			return moelua.Nil(), st.Errorf("GetStackInfo(2) failed")
		}
		capturedOuter = info2

		// Invalid what flag returns false.
		_, invalidWhatOK = st.GetStackInfo(1, "Z")

		// Inspect and mutate local variable in level 1 ('x').
		ln, lv, lok := st.GetLocal(1, 1)
		if !lok {
			return moelua.Nil(), st.Errorf("GetLocal(1, 1) failed")
		}
		capturedLocalName = ln
		capturedLocalVal = lv.Int()
		if setName, sok := st.SetLocal(1, 1, moelua.Int(999)); !sok || setName != "x" {
			return moelua.Nil(), st.Errorf("SetLocal(1, 1) = (%q, %v)", setName, sok)
		}

		// Inspect and mutate varargs via negative indices (-1, -2).
		vn1, vv1, vok1 := st.GetLocal(1, -1)
		vn2, vv2, vok2 := st.GetLocal(1, -2)
		if !vok1 || !vok2 || vn1 != "(vararg)" || vn2 != "(vararg)" {
			return moelua.Nil(), st.Errorf("vararg GetLocal failed: (%q,%v) (%q,%v)", vn1, vok1, vn2, vok2)
		}
		capturedVararg1, _ = st.ToString(vv1)
		capturedVararg2, _ = st.ToString(vv2)
		if sname, sok := st.SetLocal(1, -2, st.String("VA2_MOD")); !sok || sname != "(vararg)" {
			return moelua.Nil(), st.Errorf("vararg SetLocal(-2) failed: (%q, %v)", sname, sok)
		}

		return moelua.Bool(true), nil
	}); err != nil {
		t.Fatal(err)
	}

	res, err := s.DoStringNamed("@dbg_test.lua", `
		local up = 123
		local function inner(x, ...)
			assert(inspect_stack())
			local a, b = ...
			return x, a, b, up
		end
		local function trampoline(x, ...)
			return inner(x, ...)
		end
		local function outer()
			local r1, r2, r3, r4 = trampoline(42, "VA1", "VA2")
			return r1, r2, r3, r4
		end
		local r1, r2, r3, r4 = outer()
		return r1, r2, r3, r4
	`)
	if err != nil {
		t.Fatalf("debug script failed: %v", err)
	}
	if len(res) != 4 || res[0].Int() != 999 || s.FormatValue(res[1]) != "VA1" || s.FormatValue(res[2]) != "VA2_MOD" || res[3].Int() != 123 {
		t.Fatalf("unexpected mutated results: %v", res)
	}
	if invalidWhatOK {
		t.Fatalf("expected invalid what 'Z' to return false")
	}
	if capturedDepth < 3 {
		t.Fatalf("StackDepth = %d, want >= 3", capturedDepth)
	}
	if capturedLocalName != "x" || capturedLocalVal != 42 || capturedVararg1 != "VA1" || capturedVararg2 != "VA2" {
		t.Fatalf("captured locals mismatch: %q=%d varargs=(%q,%q)", capturedLocalName, capturedLocalVal, capturedVararg1, capturedVararg2)
	}
	if capturedTail == nil || !capturedTail.IsTailCall || !capturedTail.IsVararg || capturedTail.NParams != 1 || capturedTail.NUps != 2 {
		t.Fatalf("inner DebugInfo mismatch: %+v", capturedTail)
	}
	if capturedTail.What != "Lua" || capturedTail.Source != "@dbg_test.lua" || !strings.Contains(capturedTail.ShortSrc, "dbg_test.lua") || capturedTail.CurrentLine <= 0 || capturedTail.LineDefined <= 0 || capturedTail.LastLineDefined < capturedTail.LineDefined {
		t.Fatalf("inner source/line fields mismatch: %+v", capturedTail)
	}
	if !capturedTail.Func.IsFunction() || len(capturedTail.ActiveLines) == 0 || capturedTail.ValidLines == nil {
		t.Fatalf("inner Func/ActiveLines/ValidLines missing: %+v", capturedTail)
	}
	if capturedOuter == nil || capturedOuter.Name != "outer" || capturedOuter.NameWhat != "local" {
		t.Fatalf("outer DebugInfo mismatch: %+v", capturedOuter)
	}

	// GetFuncInfo & GetFuncParam on a Lua function value directly.
	fnRes, err := s.DoStringNamed("=param_src", `
		local z = 10
		return function(alpha, beta, ...)
			return alpha + beta + z
		end
	`)
	if err != nil {
		t.Fatal(err)
	}
	fn := fnRes[0]
	fi, ok := s.GetFuncInfo(fn, ">SufL")
	if !ok || fi == nil || fi.NParams != 2 || !fi.IsVararg || fi.NUps != 1 || fi.ShortSrc != "param_src" || len(fi.ActiveLines) == 0 || fi.ValidLines == nil {
		t.Fatalf("GetFuncInfo mismatch: ok=%v fi=%+v", ok, fi)
	}
	if p1, ok := s.GetFuncParam(fn, 1); !ok || p1 != "alpha" {
		t.Fatalf("GetFuncParam(1) = (%q, %v)", p1, ok)
	}
	if p2, ok := s.GetFuncParam(fn, 2); !ok || p2 != "beta" {
		t.Fatalf("GetFuncParam(2) = (%q, %v)", p2, ok)
	}
	if _, ok := s.GetFuncParam(fn, 3); ok {
		t.Fatalf("GetFuncParam(3) should return false")
	}
}

func TestCAPIUpvaluesAndJoinWithGCBarrier(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// Lua closures: GetUpvalue, SetUpvalue, UpvalueID, UpvalueJoin.
	res, err := s.DoString(`
		local function make_pair(init)
			local secret = init
			local function get() return secret end
			local function set(v) secret = v end
			return get, set
		end
		local g1, s1 = make_pair(10)
		local g2, s2 = make_pair(20)
		return g1, s1, g2, s2
	`)
	if err != nil {
		t.Fatal(err)
	}
	g1, s1Fn, g2 := res[0], res[1], res[2]

	name1, val1, ok1 := s.GetUpvalue(g1, 1)
	if !ok1 || name1 != "secret" || val1.Int() != 10 {
		t.Fatalf("GetUpvalue(g1, 1) = (%q, %v, %v)", name1, val1, ok1)
	}
	idG1, ok := s.UpvalueID(g1, 1)
	idS1, ok2 := s.UpvalueID(s1Fn, 1)
	idG2, ok3 := s.UpvalueID(g2, 1)
	if !ok || !ok2 || !ok3 || idG1 == 0 || idG1 != idS1 || idG1 == idG2 {
		t.Fatalf("UpvalueID mismatch: g1=%#x s1=%#x g2=%#x", idG1, idS1, idG2)
	}

	// Join g2's upvalue #1 to share g1's upvalue #1!
	if !s.UpvalueJoin(g2, 1, g1, 1) {
		t.Fatalf("UpvalueJoin failed")
	}
	idG2After, _ := s.UpvalueID(g2, 1)
	if idG2After != idG1 {
		t.Fatalf("after UpvalueJoin, g2 id=%#x != g1 id=%#x", idG2After, idG1)
	}
	if _, err := s.Call1(s1Fn, moelua.Int(777)); err != nil {
		t.Fatal(err)
	}
	if v, err := s.Call1(g2); err != nil || v.Int() != 777 {
		t.Fatalf("g2() after UpvalueJoin = (%v, %v), want 777", v, err)
	}

	// SetUpvalue on Lua closure + generational GC write barrier.
	// Root g1 before SetGCMode since switching to generational mode runs a GC cycle.
	_ = s.SetGlobal("g1_keep", g1)
	s.SetGCMode(moelua.GCModeGenerational)
	s.GCCollect()
	s.GCCollect()
	fresh := s.NewTable(0, 1)
	_ = fresh.SetString("k", s.String(strings.Repeat("uv-barrier-", 6)))
	if nm, ok := s.SetUpvalue(g1, 1, fresh.Value()); !ok || nm != "secret" {
		t.Fatalf("SetUpvalue(g1, 1) = (%q, %v)", nm, ok)
	}
	s.GCCollect()
	s.GCCollect()
	got, err := s.Call1(g1)
	if err != nil || !got.IsTable() || s.FormatValue(s.TableOf(got).GetString("k")) != strings.Repeat("uv-barrier-", 6) {
		t.Fatalf("SetUpvalue lost object across generational GC: got=%v err=%v", got, err)
	}

	// Go closure GetUpvalue / SetUpvalue (name is "") and UpvalueID.
	goCl := s.NewClosure1("gocl", func(st *moelua.State, _ []moelua.Value) (moelua.Value, error) {
		return st.ClosureUpvalue(1), nil
	}, moelua.Int(55))
	gn, gv, gok := s.GetUpvalue(goCl, 1)
	if !gok || gn != "" || gv.Int() != 55 {
		t.Fatalf("GetUpvalue(goCl, 1) = (%q, %v, %v)", gn, gv, gok)
	}
	if gid, ok := s.UpvalueID(goCl, 1); !ok || gid == 0 {
		t.Fatalf("UpvalueID(goCl, 1) = (%#x, %v)", gid, ok)
	}
	if gn2, ok := s.SetUpvalue(goCl, 1, moelua.Int(88)); !ok || gn2 != "" {
		t.Fatalf("SetUpvalue(goCl, 1) = (%q, %v)", gn2, ok)
	}
	if out, err := s.Call1(goCl); err != nil || out.Int() != 88 {
		t.Fatalf("goCl() after SetUpvalue = (%v, %v), want 88", out, err)
	}
}

func TestCAPIHostHookInspectClearAndCoroutineInheritance(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	if fn, mask, cnt := s.HostHook(); fn != nil || mask != 0 || cnt != 0 {
		t.Fatalf("initial HostHook = (%v, %v, %d)", fn, mask, cnt)
	}

	var mainHits int
	hook := func(st *moelua.State, ev moelua.HookEvent, _ int) error {
		if ev == moelua.HookLine {
			// Verify DebugInfo.Event reflects HookLine during hook execution.
			if info, ok := st.GetStackInfo(0, "l"); ok && info.Event != moelua.HookLine {
				return st.Errorf("expected Event=%v, got %v", moelua.HookLine, info.Event)
			}
			mainHits++
		}
		return nil
	}

	s.SetHostHook(hook, moelua.HookMaskLine|moelua.HookMaskCount, 5)
	gotFn, gotMask, gotCount := s.HostHook()
	if gotFn == nil || gotMask != (moelua.HookMaskLine|moelua.HookMaskCount) || gotCount != 5 {
		t.Fatalf("HostHook() = (fn!=nil:%v, mask=%v, count=%d)", gotFn != nil, gotMask, gotCount)
	}
	if s.HookMask() != (moelua.HookMaskLine|moelua.HookMaskCount) || s.HookCount() != 5 {
		t.Fatalf("HookMask/HookCount = (%v, %d)", s.HookMask(), s.HookCount())
	}

	if _, err := s.DoString("local a = 1\nlocal b = a + 2\nreturn b"); err != nil {
		t.Fatal(err)
	}
	if mainHits < 3 {
		t.Fatalf("expected >= 3 line hook hits, got %d", mainHits)
	}

	// New thread inherits host hook from creating state.
	fnRes, err := s.DoString(`return function() local x = 1; local y = x + 1; return y end`)
	if err != nil {
		t.Fatal(err)
	}
	co, err := s.NewThread(fnRes[0])
	if err != nil {
		t.Fatal(err)
	}
	coFn, coMask, coCnt := co.HostHook()
	if coFn == nil || coMask != (moelua.HookMaskLine|moelua.HookMaskCount) || coCnt != 5 {
		t.Fatalf("coroutine did not inherit HostHook: fn!=nil:%v mask=%v cnt=%d", coFn != nil, coMask, coCnt)
	}

	// ClearHostHook clears both main and coroutine independently.
	co.ClearHostHook()
	if f, m, c := co.HostHook(); f != nil || m != 0 || c != 0 {
		t.Fatalf("co.ClearHostHook failed: (%v, %v, %d)", f != nil, m, c)
	}
	s.ClearHostHook()
	if f, m, c := s.HostHook(); f != nil || m != 0 || c != 0 || s.HookMask() != 0 || s.HookCount() != 0 {
		t.Fatalf("s.ClearHostHook failed")
	}
}
