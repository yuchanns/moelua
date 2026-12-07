package moelua_test

import (
	"strings"
	"testing"

	"github.com/yuchanns/moelua"
)

func TestCAPIDebugIntrospectionAndLocals(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	var inspected struct {
		depth      int
		has0       bool
		has99      bool
		infoName   string
		infoWhat   string
		infoLine   int
		where      string
		localName  string
		localVal   int64
		varargVal  int64
		mutatedOk  bool
	}
	if err := s.RegisterFunc("inspect_caller", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		inspected.depth = st.StackDepth()
		inspected.has0 = st.HasStack(0)
		inspected.has99 = st.HasStack(99)
		info, ok, err := st.GetStackInfo(1, "nSlut")
		if err != nil || !ok {
			return nil, st.Errorf("GetStackInfo(1): ok=%v err=%v", ok, err)
		}
		inspected.infoName = info.Name
		inspected.infoWhat = info.What
		inspected.infoLine = info.CurrentLine
		inspected.where = st.Where(1)

		// Invalid what flag returns error.
		if _, _, err := st.GetStackInfo(1, "Z"); err == nil {
			return nil, st.Errorf("expected invalid what error")
		}

		// Inspect & mutate local variable in caller frame (level 1).
		name, val, ok := st.GetLocal(1, 1)
		if ok {
			inspected.localName = name
			inspected.localVal, _ = val.Int()
			if setName, setOK := st.SetLocal(1, 1, moelua.Int(777)); setOK && setName == name {
				inspected.mutatedOk = true
			}
		}
		// Inspect first hidden vararg (-1) in caller frame.
		if _, vval, vok := st.GetLocal(1, -1); vok {
			inspected.varargVal, _ = vval.Int()
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	res, err := s.DoString(`
		local function target(a, ...)
			inspect_caller()
			return a
		end
		local r = target(12, 88, 99)
		return r
	`, "=debug_probe.lua")
	if err != nil {
		t.Fatalf("debug probe failed: %v", err)
	}
	if got, _ := res[0].Int(); got != 777 {
		t.Fatalf("SetLocal did not mutate caller local: got %d, want 777", got)
	}
	if inspected.depth < 2 || !inspected.has0 || inspected.has99 {
		t.Fatalf("stack depth/has mismatch: depth=%d has0=%v has99=%v", inspected.depth, inspected.has0, inspected.has99)
	}
	if inspected.infoName != "target" || inspected.infoWhat != "Lua" || inspected.infoLine <= 0 {
		t.Fatalf("GetStackInfo mismatch: %+v", inspected)
	}
	if !strings.HasPrefix(inspected.where, "debug_probe.lua:") {
		t.Fatalf("Where(1) = %q, want prefix debug_probe.lua:", inspected.where)
	}
	if inspected.localName != "a" || inspected.localVal != 12 || !inspected.mutatedOk || inspected.varargVal != 88 {
		t.Fatalf("GetLocal/SetLocal mismatch: %+v", inspected)
	}

	// GetFuncInfo and GetFuncParam on Lua closure & stripped chunk (NoSource).
	fnRes, err := s.DoString(`return function(first, second, ...) return first + second end`, "=fn_info.lua")
	if err != nil {
		t.Fatal(err)
	}
	fi, err := s.GetFuncInfo(fnRes[0], "Su")
	if err != nil {
		t.Fatalf("GetFuncInfo: %v", err)
	}
	if fi.What != "Lua" || fi.NumParams != 2 || !fi.IsVararg || fi.ShortSrc != "fn_info.lua" {
		t.Fatalf("GetFuncInfo mismatch: %+v", fi)
	}
	if p1, ok := s.GetFuncParam(fnRes[0], 1); !ok || p1 != "first" {
		t.Fatalf("GetFuncParam(1) = (%q, %v)", p1, ok)
	}
	if p2, ok := s.GetFuncParam(fnRes[0], 2); !ok || p2 != "second" {
		t.Fatalf("GetFuncParam(2) = (%q, %v)", p2, ok)
	}
	if _, ok := s.GetFuncParam(fnRes[0], 3); ok {
		t.Fatalf("GetFuncParam(3) should return false")
	}

	// Stripped binary chunk (strip=true) exercises NoSource path in Where and GetFuncInfo.
	stripped, err := s.Dump(fnRes[0], true)
	if err != nil {
		t.Fatalf("Dump(strip=true): %v", err)
	}
	strippedFn, err := s.LoadBytes("=ignored", stripped, moelua.LoadModeBinary)
	if err != nil {
		t.Fatalf("LoadBytes stripped: %v", err)
	}
	sfi, err := s.GetFuncInfo(strippedFn, "S")
	if err != nil {
		t.Fatalf("GetFuncInfo(stripped): %v", err)
	}
	if sfi.Source != "=?" || sfi.ShortSrc != "?" {
		t.Fatalf("stripped chunk Source/ShortSrc = (%q, %q), want (=?, ?)", sfi.Source, sfi.ShortSrc)
	}
}

func TestCAPIUpvaluesAndClosures(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// Outside any Go closure call, CurrentUpvalue/SetCurrentUpvalue return false.
	if _, ok := s.CurrentUpvalue(1); ok || s.SetCurrentUpvalue(1, moelua.Int(1)) {
		t.Fatalf("CurrentUpvalue outside Go closure must return false")
	}

	// Go closure with mutable upvalue via CurrentUpvalue / SetCurrentUpvalue + GetUpvalue / SetUpvalue.
	counterFn, err := s.NewFunc1("counter", func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
		cur, ok := st.CurrentUpvalue(1)
		if !ok {
			return moelua.Nil(), st.Errorf("missing upvalue 1")
		}
		iv, _ := cur.Int()
		step := int64(1)
		if len(args) > 0 {
			step, _ = args[0].Int()
		}
		next := iv + step
		st.SetCurrentUpvalue(1, moelua.Int(next))
		return moelua.Int(next), nil
	}, moelua.Int(10))
	if err != nil {
		t.Fatalf("NewFunc1 with upval: %v", err)
	}
	if err := s.SetGlobal("counter", counterFn); err != nil {
		t.Fatal(err)
	}
	// Inspect & update Go closure upvalue externally via GetUpvalue / SetUpvalue / UpvalueID.
	if _, v, ok := s.GetUpvalue(counterFn, 1); !ok {
		t.Fatalf("GetUpvalue(go closure, 1) failed")
	} else if n, _ := v.Int(); n != 10 {
		t.Fatalf("initial Go upvalue = %d, want 10", n)
	}
	if id, ok := s.UpvalueID(counterFn, 1); !ok || id == 0 {
		t.Fatalf("UpvalueID(go closure, 1) = (%#x, %v)", id, ok)
	}
	if _, err := s.DoString(`assert(counter() == 11 and counter(5) == 16)`); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.SetUpvalue(counterFn, 1, moelua.Int(100)); !ok {
		t.Fatalf("SetUpvalue(go closure, 1) failed")
	}
	if _, err := s.DoString(`assert(counter() == 101)`); err != nil {
		t.Fatal(err)
	}

	// >255 upvalues rejected cleanly.
	tooMany := make([]moelua.Value, 256)
	for i := range tooMany {
		tooMany[i] = moelua.Int(int64(i))
	}
	if _, err := s.NewFunc("too_many", func(*moelua.State, []moelua.Value) ([]moelua.Value, error) { return nil, nil }, tooMany...); err == nil {
		t.Fatalf("NewFunc with 256 upvalues should fail")
	}

	// Lua closures: GetUpvalue, SetUpvalue, UpvalueID, UpvalueJoin.
	res, err := s.DoString(`
		local function make(v)
			return function(nv)
				if nv ~= nil then v = nv end
				return v
			end
		end
		return make(10), make(20)
	`)
	if err != nil {
		t.Fatal(err)
	}
	f1, f2 := res[0], res[1]
	name1, val1, ok1 := s.GetUpvalue(f1, 1)
	if !ok1 || name1 != "v" {
		t.Fatalf("GetUpvalue(f1, 1) = (%q, %v, %v)", name1, val1, ok1)
	}
	if n, _ := val1.Int(); n != 10 {
		t.Fatalf("f1 upvalue = %d, want 10", n)
	}
	id1, ok := s.UpvalueID(f1, 1)
	id2, ok2 := s.UpvalueID(f2, 1)
	if !ok || !ok2 || id1 == 0 || id2 == 0 || id1 == id2 {
		t.Fatalf("distinct upvalue IDs expected: id1=%#x id2=%#x", id1, id2)
	}
	if err := s.UpvalueJoin(f1, 1, f2, 1); err != nil {
		t.Fatalf("UpvalueJoin: %v", err)
	}
	id1After, _ := s.UpvalueID(f1, 1)
	if id1After != id2 {
		t.Fatalf("after UpvalueJoin, id1=%#x != id2=%#x", id1After, id2)
	}
	// Mutating via f1 is now observed by f2!
	if _, err := s.Call1(f1, moelua.Int(555)); err != nil {
		t.Fatal(err)
	}
	got2, err := s.Call1(f2)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := got2.Int(); n != 555 {
		t.Fatalf("after UpvalueJoin f2() = %d, want 555", n)
	}
}

func TestCAPIHostHookGetterAndThreadDebug(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	if active, mask, count := s.HostHook(); active || mask != 0 || count != 0 {
		t.Fatalf("initial HostHook = (%v, %v, %d)", active, mask, count)
	}
	lineHits := 0
	s.SetHostHook(func(_ *moelua.State, ev moelua.HookEvent, _ int) error {
		if ev == moelua.HookLine {
			lineHits++
		}
		return nil
	}, moelua.HookMaskLine|moelua.HookMaskCount, 5)
	if active, mask, count := s.HostHook(); !active || mask != (moelua.HookMaskLine|moelua.HookMaskCount) || count != 5 {
		t.Fatalf("active HostHook = (%v, %v, %d)", active, mask, count)
	}
	if _, err := s.DoString("local a = 1\nlocal b = a + 2\nreturn b"); err != nil {
		t.Fatal(err)
	}
	if lineHits < 2 {
		t.Fatalf("expected >= 2 line hook hits, got %d", lineHits)
	}
	s.SetHostHook(nil, 0, 0)
	if active, mask, count := s.HostHook(); active || mask != 0 || count != 0 {
		t.Fatalf("cleared HostHook = (%v, %v, %d)", active, mask, count)
	}

	// Per-Thread SetHostHook + ErrHookYield + Thread.GetStackInfo/GetLocal/SetLocal.
	fnRes, err := s.DoString(`return function()
		local x = 10
		local y = x + 5
		return x + y
	end`)
	if err != nil {
		t.Fatal(err)
	}
	th, err := s.NewThread(fnRes[0])
	if err != nil {
		t.Fatal(err)
	}
	yieldedOnce := false
	th.SetHostHook(func(_ *moelua.State, ev moelua.HookEvent, _ int) error {
		if ev == moelua.HookLine && !yieldedOnce {
			yieldedOnce = true
			return moelua.ErrHookYield
		}
		return nil
	}, moelua.HookMaskLine, 0)
	if active, mask, _ := th.HostHook(); !active || mask != moelua.HookMaskLine {
		t.Fatalf("th.HostHook = (%v, %v)", active, mask)
	}
	_, status, err := th.Resume()
	if err != nil || status != moelua.ThreadSuspended {
		t.Fatalf("hook yield Resume = (status=%v, err=%v)", status, err)
	}
	if info, ok, err := th.GetStackInfo(0, "Sl"); err != nil || !ok || info.What != "Lua" {
		t.Fatalf("th.GetStackInfo(0) = (%+v, %v, %v)", info, ok, err)
	}
	th.SetHostHook(nil, 0, 0)
	out, status, err := th.Resume()
	if err != nil || status != moelua.ThreadDead || len(out) != 1 {
		t.Fatalf("post-hook Resume = (%v, %v, %v)", out, status, err)
	}
	if n, _ := out[0].Int(); n != 25 {
		t.Fatalf("coroutine result = %d, want 25", n)
	}
}
