package moelua_test

import (
	"bytes"
	"testing"

	"github.com/yuchanns/moelua"
)

func TestCAPITableRawVsMetamethodsSubtableSetFuncsRefIter(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// 1. Raw Table methods vs metamethod-aware State Index/SetIndex/Field/SetField/IndexInt/SetIndexInt/Len.
	res, err := s.DoString(`
		writes = {}
		local backing = { k = 10, [1] = 100 }
		local t = setmetatable({}, {
			__index = function(_, k) return backing[k] and (backing[k] + 1) or nil end,
			__newindex = function(_, k, v) writes[k] = v end,
			__len = function() return 77 end,
		})
		return t
	`)
	if err != nil {
		t.Fatal(err)
	}
	tbl, ok := s.TableOf(res[0])
	if !ok {
		t.Fatalf("TableOf failed")
	}
	if !tbl.GetString("k").IsNil() || tbl.Len() != 0 {
		t.Fatalf("raw Table ops should bypass metamethods")
	}
	if v, err := s.Field(res[0], "k"); err != nil {
		t.Fatal(err)
	} else if n, _ := v.Int(); n != 11 {
		t.Fatalf("State.Field('k') = %d, want 11", n)
	}
	if v, err := s.IndexInt(res[0], 1); err != nil {
		t.Fatal(err)
	} else if n, _ := v.Int(); n != 101 {
		t.Fatalf("State.IndexInt(1) = %d, want 101", n)
	}
	if lv, err := s.Len(res[0]); err != nil {
		t.Fatal(err)
	} else if l, _ := lv.Int(); l != 77 {
		t.Fatalf("State.Len() = %d, want 77", l)
	}
	if err := s.SetField(res[0], "added", moelua.Int(9)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetIndexInt(res[0], 2, moelua.Int(22)); err != nil {
		t.Fatal(err)
	}
	kKey, _ := s.String("dyn")
	if err := s.SetIndex(res[0], kKey, moelua.Int(33)); err != nil {
		t.Fatal(err)
	}
	if !tbl.GetString("added").IsNil() {
		t.Fatalf("State.SetField should have invoked __newindex instead of raw writing")
	}
	if _, err := s.DoString(`assert(writes.added == 9 and writes[2] == 22 and writes.dyn == 33)`); err != nil {
		t.Fatalf("__newindex writes check failed: %v", err)
	}

	// Metamethod-aware indexing on non-table values: userdata with __index/__newindex and string metatable.
	udTarget, err := s.NewUserdata("ud-target")
	if err != nil {
		t.Fatal(err)
	}
	udStore := make(map[string]int64)
	udMT, _, err := s.NewMetatable("moelua.IndexedUD")
	if err != nil {
		t.Fatal(err)
	}
	idxFn, err := s.NewFunc1("ud_index", func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
		k, _ := st.CoerceString(args[1])
		return moelua.Int(udStore[k]), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	newIdxFn, err := s.NewFunc1("ud_newindex", func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
		k, _ := st.CoerceString(args[1])
		v, _ := args[2].Int()
		udStore[k] = v
		return moelua.Nil(), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = udMT.SetString("__index", idxFn)
	_ = udMT.SetString("__newindex", newIdxFn)
	if err := s.SetMetatable(udTarget, udMT); err != nil {
		t.Fatal(err)
	}
	if err := s.SetField(udTarget, "score", moelua.Int(88)); err != nil {
		t.Fatalf("SetField(userdata): %v", err)
	}
	if err := s.SetIndexInt(udTarget, 5, moelua.Int(500)); err != nil {
		t.Fatalf("SetIndexInt(userdata): %v", err)
	}
	kUD, _ := s.String("custom")
	if err := s.SetIndex(udTarget, kUD, moelua.Int(77)); err != nil {
		t.Fatalf("SetIndex(userdata): %v", err)
	}
	if v, err := s.Field(udTarget, "score"); err != nil {
		t.Fatalf("Field(userdata): %v", err)
	} else if n, _ := v.Int(); n != 88 {
		t.Fatalf("Field(userdata, 'score') = %d, want 88", n)
	}
	if v, err := s.IndexInt(udTarget, 5); err != nil {
		t.Fatalf("IndexInt(userdata): %v", err)
	} else if n, _ := v.Int(); n != 500 {
		t.Fatalf("IndexInt(userdata, 5) = %d, want 500", n)
	}
	if v, err := s.Index(udTarget, kUD); err != nil {
		t.Fatalf("Index(userdata): %v", err)
	} else if n, _ := v.Int(); n != 77 {
		t.Fatalf("Index(userdata, 'custom') = %d, want 77", n)
	}
	// Primitive string value with standard string metatable (__index = string).
	strTarget, _ := s.String("hello")
	upperFn, err := s.Field(strTarget, "upper")
	if err != nil || !upperFn.IsFunction() {
		t.Fatalf("State.Field(string, 'upper') = (%v, %v), want function", upperFn, err)
	}
	if upRes, err := s.Call1(upperFn, strTarget); err != nil {
		t.Fatal(err)
	} else if got, _ := s.ToString(upRes); got != "HELLO" {
		t.Fatalf("upper('hello') = %q, want HELLO", got)
	}

	// Table.GetPtr / SetPtr (lua_rawgetp / lua_rawsetp).
	const ptrKey uintptr = 0xfeedface
	if err := tbl.SetPtr(ptrKey, moelua.Int(909)); err != nil {
		t.Fatalf("SetPtr: %v", err)
	}
	if got, ok := tbl.GetPtr(ptrKey).Int(); !ok || got != 909 {
		t.Fatalf("GetPtr = (%d, %v), want (909, true)", got, ok)
	}
	if got, ok := tbl.Get(moelua.LightUserdata(ptrKey)).Int(); !ok || got != 909 {
		t.Fatalf("Get(LightUserdata) mismatch with SetPtr: (%d, %v)", got, ok)
	}
	if err := tbl.SetPtr(ptrKey, moelua.Nil()); err != nil {
		t.Fatalf("SetPtr(nil): %v", err)
	}
	if !tbl.GetPtr(ptrKey).IsNil() {
		t.Fatalf("GetPtr after delete should be nil")
	}

	// 2. Subtable, SetFuncs, and NewLib (Func, Func1, placeholder false, shared upvalues).
	root, err := s.NewTable(0, 2)
	if err != nil {
		t.Fatal(err)
	}
	sub, existed, err := root.Subtable("mod")
	if err != nil || existed || sub.IsZero() {
		t.Fatalf("Subtable first call = (%v, %v, %v)", sub, existed, err)
	}
	sub2, existed2, err := root.Subtable("mod")
	if err != nil || !existed2 || sub2.Value() != sub.Value() {
		t.Fatalf("Subtable second call mismatch")
	}
	entries := []moelua.FuncEntry{
		{
			Name: "multi",
			Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
				uv, _ := st.CurrentUpvalue(1)
				base, _ := uv.Int()
				x, _ := args[0].Int()
				return []moelua.Value{moelua.Int(base + x), moelua.Int(base - x)}, nil
			},
		},
		{
			Name: "fast",
			Func1: func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
				uv, _ := st.CurrentUpvalue(1)
				base, _ := uv.Int()
				x, _ := args[0].Int()
				return moelua.Int(base * x), nil
			},
		},
		{Name: "placeholder"},
	}
	if err := sub.SetFuncs(entries, moelua.Int(10)); err != nil {
		t.Fatalf("SetFuncs: %v", err)
	}
	libTbl, err := s.NewLib(entries, moelua.Int(20))
	if err != nil {
		t.Fatalf("NewLib: %v", err)
	}
	if err := s.SetGlobal("root", root.Value()); err != nil {
		t.Fatal(err)
	}
	if err := s.SetGlobal("mylib", libTbl.Value()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DoString(`
		local a, b = root.mod.multi(3)
		assert(a == 13 and b == 7)
		assert(root.mod.fast(4) == 40)
		assert(root.mod.placeholder == false)
		local c, d = mylib.multi(5)
		assert(c == 25 and d == 15)
		assert(mylib.fast(3) == 60)
		assert(mylib.placeholder == false)
	`); err != nil {
		t.Fatalf("SetFuncs/NewLib verification failed: %v", err)
	}

	// 3. Lua 5.5 Ref / Unref (free-list head MUST be at t[1], NOT t[0]).
	refTbl, err := s.NewTable(0, 4)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := refTbl.Ref(moelua.Nil()); err != nil || r != moelua.RefNil {
		t.Fatalf("Ref(Nil) = (%d, %v), want (RefNil, nil)", r, err)
	}
	if r, err := refTbl.Ref(moelua.None()); err != nil || r != moelua.RefNil {
		t.Fatalf("Ref(None) = (%d, %v), want (RefNil, nil)", r, err)
	}
	vA, _ := s.String("A")
	vB, _ := s.String("B")
	vC, _ := s.String("C")
	r1, err := refTbl.Ref(vA)
	if err != nil || r1 != 2 {
		t.Fatalf("first Ref = (%d, %v), want (2, nil) since Lua 5.5 reserves t[1]", r1, err)
	}
	if !refTbl.GetInt(0).IsNil() {
		t.Fatalf("Lua 5.5 Ref must NOT use t[0]")
	}
	if head, ok := refTbl.GetInt(1).Int(); !ok || head != 0 {
		t.Fatalf("t[1] free-list head = (%d, %v), want (0, true)", head, ok)
	}
	r2, err := refTbl.Ref(vB)
	if err != nil || r2 != 3 {
		t.Fatalf("second Ref = (%d, %v), want (3, nil)", r2, err)
	}
	refTbl.Unref(r1)
	refTbl.Unref(moelua.NoRef)
	refTbl.Unref(moelua.RefNil)
	if head, ok := refTbl.GetInt(1).Int(); !ok || head != int64(r1) {
		t.Fatalf("after Unref(%d), t[1] = (%d, %v), want %d", r1, head, ok, r1)
	}
	r3, err := refTbl.Ref(vC)
	if err != nil || r3 != r1 {
		t.Fatalf("reused Ref = (%d, %v), want %d", r3, err, r1)
	}
	if got, _ := s.ToString(refTbl.GetInt(int64(r3))); got != "C" {
		t.Fatalf("refTbl[%d] = %q, want C", r3, got)
	}

	// 4. All() and Seq() Go iter.Seq2 range iterators (including early break).
	iterRes, err := s.DoString(`return { 10, 20, 30, [5] = 50, x = "hi" }`)
	if err != nil {
		t.Fatal(err)
	}
	itTbl, _ := s.TableOf(iterRes[0])
	allCount := 0
	for range itTbl.All() {
		allCount++
	}
	if allCount != 5 {
		t.Fatalf("All() yielded %d entries, want 5", allCount)
	}
	var seqVals []int64
	for i, v := range itTbl.Seq() {
		iv, _ := v.Int()
		seqVals = append(seqVals, i*100+iv)
	}
	if len(seqVals) != 3 || seqVals[0] != 110 || seqVals[1] != 220 || seqVals[2] != 330 {
		t.Fatalf("Seq() = %v, want [110 220 330]", seqVals)
	}
	// Early break on Seq().
	stoppedAt := int64(0)
	for i := range itTbl.Seq() {
		stoppedAt = i
		if i == 2 {
			break
		}
	}
	if stoppedAt != 2 {
		t.Fatalf("Seq early break stoppedAt = %d, want 2", stoppedAt)
	}
}

func TestCAPIUserdataUValuesBytesAndMetatables(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// Default nuvalue == 0.
	ud0, err := s.NewUserdata("hello")
	if err != nil {
		t.Fatal(err)
	}
	if s.UserValueCount(ud0) != 0 || s.UserValueCount(moelua.Int(1)) != 0 {
		t.Fatalf("UserValueCount(ud0/int) = (%d, %d), want (0, 0)", s.UserValueCount(ud0), s.UserValueCount(moelua.Int(1)))
	}
	if _, ok := s.UserValue(ud0, 1); ok {
		t.Fatalf("default nuvalue=0 should reject UserValue(1)")
	}
	if s.SetUserValue(ud0, 1, moelua.Int(1)) {
		t.Fatalf("default nuvalue=0 should reject SetUserValue(1)")
	}
	if payload, ok := s.Userdata[string](ud0); !ok || payload != "hello" {
		t.Fatalf("Userdata[string] = (%q, %v)", payload, ok)
	}

	// Custom nuvalue == 2 keeps attached tables alive across GC.
	ud2, err := s.NewUserdata("with-uvals", 2)
	if err != nil {
		t.Fatal(err)
	}
	if s.UserValueCount(ud2) != 2 {
		t.Fatalf("UserValueCount(ud2) = %d, want 2", s.UserValueCount(ud2))
	}
	pin := s.Pin(ud2)
	defer pin.Release()

	uvTbl, err := s.NewTable(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	_ = uvTbl.SetString("alive", moelua.Int(999))
	if !s.SetUserValue(ud2, 1, uvTbl.Value()) || !s.SetUserValue(ud2, 2, moelua.Int(55)) {
		t.Fatalf("SetUserValue(1/2) failed")
	}
	if s.SetUserValue(ud2, 3, moelua.Int(1)) || s.SetUserValue(ud2, 0, moelua.Int(1)) {
		t.Fatalf("out-of-bounds SetUserValue must return false")
	}
	if err := s.CollectGarbage(); err != nil {
		t.Fatal(err)
	}
	gotUV1, ok := s.UserValue(ud2, 1)
	if !ok || !gotUV1.IsTable() {
		t.Fatalf("UserValue(1) after GC = (%v, %v)", gotUV1, ok)
	}
	tUV1, _ := s.TableOf(gotUV1)
	if n, _ := tUV1.GetString("alive").Int(); n != 999 {
		t.Fatalf("uvalue table corrupted after GC: %d", n)
	}

	// NewUserdataBytes + SetMetatableByName + TestUserdata[[]byte] + CheckUserdata[[]byte].
	mt, created, err := s.NewMetatable("moelua.ByteBuf")
	if err != nil || !created {
		t.Fatalf("NewMetatable: %v %v", created, err)
	}
	_ = mt
	udB, slice, err := s.NewUserdataBytes(16, 1)
	if err != nil || len(slice) != 16 || s.UserValueCount(udB) != 1 {
		t.Fatalf("NewUserdataBytes(16, 1): len=%d nuv=%d err=%v", len(slice), s.UserValueCount(udB), err)
	}
	copy(slice, "0123456789abcdef")
	if err := s.SetMetatableByName(udB, "moelua.ByteBuf"); err != nil {
		t.Fatalf("SetMetatableByName: %v", err)
	}
	gotB, ok := s.Userdata[[]byte](udB)
	if !ok || !bytes.Equal(gotB, []byte("0123456789abcdef")) {
		t.Fatalf("Userdata[[]byte] = (%q, %v)", gotB, ok)
	}
	gotTB, ok := s.TestUserdata[[]byte](udB, "moelua.ByteBuf")
	if !ok || !bytes.Equal(gotTB, []byte("0123456789abcdef")) {
		t.Fatalf("TestUserdata[[]byte] = (%q, %v)", gotTB, ok)
	}
	gotCB, err := s.CheckUserdata[[]byte]([]moelua.Value{udB}, 1, "moelua.ByteBuf")
	if err != nil || !bytes.Equal(gotCB, []byte("0123456789abcdef")) {
		t.Fatalf("CheckUserdata[[]byte] = (%q, %v)", gotCB, err)
	}
	// Clearing metatable via SetMetatable(v, Table{}).
	if err := s.SetMetatable(udB, moelua.Table{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.GetMetatable(udB); ok {
		t.Fatalf("expected cleared metatable")
	}
	if _, err := s.CheckUserdata[[]byte]([]moelua.Value{udB}, 1, "moelua.ByteBuf"); err == nil {
		t.Fatalf("CheckUserdata should fail after metatable cleared")
	}

	// Stale Handle generation check after Pin/Release slot reuse.
	t1, _ := s.NewTable(0, 0)
	t2, _ := s.NewTable(0, 0)
	h1 := s.Pin(t1.Value())
	h1Copy := h1 // value copy sharing the same slot/gen
	h1.Release()
	h2 := s.Pin(t2.Value())
	defer h2.Release()
	if !h1Copy.Value().IsNil() {
		t.Fatalf("stale Handle copy should return Nil after slot recycled with newer generation")
	}
	if h2.Value() != t2.Value() {
		t.Fatalf("new Handle h2 should remain valid")
	}
}

func TestCAPIZeroAllocHotPaths(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	if _, _, err := s.NewMetatable("moelua.ZeroAllocBuf"); err != nil {
		t.Fatal(err)
	}
	udB, _, err := s.NewUserdataBytes(32)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetMetatableByName(udB, "moelua.ZeroAllocBuf"); err != nil {
		t.Fatal(err)
	}
	pinUD := s.Pin(udB)
	defer pinUD.Release()

	fnRes, err := s.DoString(`return function(a, b) return a + b end`)
	if err != nil {
		t.Fatal(err)
	}
	luaFn := fnRes[0]
	pinFn := s.Pin(luaFn)
	defer pinFn.Release()

	if err := s.RegisterFunc1("go_add1", func(_ *moelua.State, args []moelua.Value) (moelua.Value, error) {
		a, _ := args[0].Int()
		return moelua.Int(a + 1), nil
	}); err != nil {
		t.Fatal(err)
	}
	goLoopRes, err := s.DoString(`return function() local r = go_add1(41); return r end`)
	if err != nil {
		t.Fatal(err)
	}
	goLoopFn := goLoopRes[0]
	pinGo := s.Pin(goLoopFn)
	defer pinGo.Release()

	argsBuf := []moelua.Value{udB}
	assertZero := func(name string, fn func()) {
		t.Helper()
		if allocs := testing.AllocsPerRun(500, fn); allocs != 0 {
			t.Fatalf("%s allocated %.2f allocs/op, want 0", name, allocs)
		}
	}

	assertZero("Globals()", func() {
		g := s.Globals()
		if g.IsZero() {
			t.Fatal("zero globals")
		}
	})
	assertZero("Pin+Release", func() {
		h := s.Pin(udB)
		h.Release()
	})
	assertZero("Call1(LuaFn)", func() {
		v, err := s.Call1(luaFn, moelua.Int(20), moelua.Int(22))
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := v.Int(); n != 42 {
			t.Fatalf("got %d", n)
		}
	})
	assertZero("Call1(Lua->GoFunc1)", func() {
		v, err := s.Call1(goLoopFn)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := v.Int(); n != 42 {
			t.Fatalf("got %d", n)
		}
	})
	assertZero("Userdata[[]byte]", func() {
		b, ok := s.Userdata[[]byte](udB)
		if !ok || len(b) != 32 {
			t.Fatal("bad userdata bytes")
		}
	})
	assertZero("TestUserdata[[]byte]", func() {
		b, ok := s.TestUserdata[[]byte](udB, "moelua.ZeroAllocBuf")
		if !ok || len(b) != 32 {
			t.Fatal("bad test userdata bytes")
		}
	})
	assertZero("CheckUserdata[[]byte]", func() {
		b, err := s.CheckUserdata[[]byte](argsBuf, 1, "moelua.ZeroAllocBuf")
		if err != nil || len(b) != 32 {
			t.Fatalf("bad check userdata bytes: %v", err)
		}
	})
}
