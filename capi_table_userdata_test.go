package moelua_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/yuchanns/moelua"
)

func TestCAPIGlobalMetamethodsVsRawGlobals(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// Install __index and __newindex on _G to prove GetGlobal/SetGlobal honor metamethods
	// while Globals().GetString / SetString bypass them.
	if _, err := s.DoString(`
		local backing = { virtual_key = 777 }
		setmetatable(_G, {
			__index = function(_, k)
				if k == "err_get" then error("boom-get", 0) end
				return backing[k]
			end,
			__newindex = function(_, k, v)
				if k == "err_set" then error("boom-set", 0) end
				backing[k] = v
			end,
		})
	`); err != nil {
		t.Fatal(err)
	}

	// GetGlobal sees virtual_key via __index; Globals().GetString sees raw nil.
	if v, err := s.GetGlobal("virtual_key"); err != nil || v.Int() != 777 {
		t.Fatalf("GetGlobal('virtual_key') = (%v, %v), want 777", v, err)
	}
	if raw := s.Globals().GetString("virtual_key"); !raw.IsNil() {
		t.Fatalf("Globals().GetString('virtual_key') = %v, want nil", raw)
	}

	// SetGlobal routes through __newindex into backing table.
	if err := s.SetGlobal("intercepted", moelua.Int(1234)); err != nil {
		t.Fatalf("SetGlobal('intercepted') failed: %v", err)
	}
	if raw := s.Globals().GetString("intercepted"); !raw.IsNil() {
		t.Fatalf("SetGlobal bypassed __newindex! raw=%v", raw)
	}
	if v, err := s.GetGlobal("intercepted"); err != nil || v.Int() != 1234 {
		t.Fatalf("GetGlobal('intercepted') = (%v, %v), want 1234", v, err)
	}

	// Metamethod errors propagate cleanly out of GetGlobal, SetGlobal, and RegisterFunc.
	if _, err := s.GetGlobal("err_get"); err == nil || !strings.Contains(err.Error(), "boom-get") {
		t.Fatalf("expected boom-get, got %v", err)
	}
	if err := s.SetGlobal("err_set", moelua.Int(1)); err == nil || !strings.Contains(err.Error(), "boom-set") {
		t.Fatalf("expected boom-set, got %v", err)
	}
	if err := s.RegisterFunc("err_set", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		return nil, nil
	}); err == nil || !strings.Contains(err.Error(), "boom-set") {
		t.Fatalf("expected boom-set from RegisterFunc, got %v", err)
	}
}

func TestCAPIIndexFieldIndexIntPtrAndIterSeq2(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// Metamethod-aware Index / SetIndex / Field / SetField / IndexInt / SetIndexInt.
	res, err := s.DoString(`
		local log = {}
		local store = { base = "from-index", [10] = 1000 }
		local proxy = setmetatable({}, {
			__index = function(_, k)
				log[#log + 1] = "get:" .. tostring(k)
				return store[k]
			end,
			__newindex = function(_, k, v)
				log[#log + 1] = "set:" .. tostring(k) .. "=" .. tostring(v)
				store[k] = v
			end,
		})
		return proxy, log
	`)
	if err != nil {
		t.Fatal(err)
	}
	proxy, logTbl := res[0], s.TableOf(res[1])

	if v, err := s.Field(proxy, "base"); err != nil || s.FormatValue(v) != "from-index" {
		t.Fatalf("Field('base') = (%v, %v)", v, err)
	}
	if err := s.SetField(proxy, "extra", moelua.Int(55)); err != nil {
		t.Fatal(err)
	}
	if v, err := s.Index(proxy, s.String("extra")); err != nil || v.Int() != 55 {
		t.Fatalf("Index('extra') = (%v, %v)", v, err)
	}
	if v, err := s.IndexInt(proxy, 10); err != nil || v.Int() != 1000 {
		t.Fatalf("IndexInt(10) = (%v, %v)", v, err)
	}
	if err := s.SetIndexInt(proxy, 20, moelua.Int(2000)); err != nil {
		t.Fatal(err)
	}
	if v, err := s.IndexInt(proxy, 20); err != nil || v.Int() != 2000 {
		t.Fatalf("IndexInt(20) = (%v, %v)", v, err)
	}
	if err := s.SetIndex(proxy, moelua.Bool(true), s.String("yes")); err != nil {
		t.Fatal(err)
	}
	if v, err := s.Index(proxy, moelua.Bool(true)); err != nil || s.FormatValue(v) != "yes" {
		t.Fatalf("Index(true) = (%v, %v)", v, err)
	}
	if logTbl.Len() != 8 {
		t.Fatalf("expected 8 metamethod log entries, got %d", logTbl.Len())
	}

	// Table.GetPtr / SetPtr raw light-userdata keys.
	tRaw := s.NewTable(0, 4)
	keyObj := new(int64(42))
	ptrVal := moelua.LightUserdataPtr(keyObj)
	ptrAddr, _ := ptrVal.LightUserdata()
	if err := tRaw.SetPtr(ptrAddr, s.String("ptr-val")); err != nil {
		t.Fatal(err)
	}
	if got := tRaw.GetPtr(ptrAddr); s.FormatValue(got) != "ptr-val" {
		t.Fatalf("GetPtr = %v, want ptr-val", got)
	}
	if got := tRaw.Get(ptrVal); s.FormatValue(got) != "ptr-val" {
		t.Fatalf("Get(LightUserdataPtr) = %v, want ptr-val", got)
	}
	if err := tRaw.SetPtr(ptrAddr, moelua.Nil()); err != nil || !tRaw.GetPtr(ptrAddr).IsNil() {
		t.Fatalf("clearing SetPtr failed")
	}

	// Table.All() and Table.Seq() Go 1.27 iter.Seq2 iterators.
	seqRes, err := s.DoString(`return { "a", "b", "c", [5] = "after-hole", k1 = 10, k2 = 20 }`)
	if err != nil {
		t.Fatal(err)
	}
	tbl := s.TableOf(seqRes[0])

	var seqItems []string
	for i, v := range tbl.Seq() {
		if int(i) != len(seqItems)+1 {
			t.Fatalf("Seq index mismatch: got %d want %d", i, len(seqItems)+1)
		}
		seqItems = append(seqItems, s.FormatValue(v))
	}
	if strings.Join(seqItems, ",") != "a,b,c" {
		t.Fatalf("Seq() = %v, want [a b c] (stop at hole)", seqItems)
	}

	// Early break in Seq() and All().
	seqBreaks := 0
	for range tbl.Seq() {
		seqBreaks++
		if seqBreaks == 2 {
			break
		}
	}
	if seqBreaks != 2 {
		t.Fatalf("Seq early break count = %d, want 2", seqBreaks)
	}

	allSeen := map[string]string{}
	for k, v := range tbl.All() {
		allSeen[s.FormatValue(k)] = s.FormatValue(v)
	}
	if len(allSeen) != 6 || allSeen["5"] != "after-hole" || allSeen["k1"] != "10" || allSeen["k2"] != "20" {
		t.Fatalf("All() mismatch: %v", allSeen)
	}
}

func TestCAPIUserdataUserValuesBytesAndGCBarrier(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// 1. Default nuvalue == 1 (aligned with Lua 5.5 lua_newuserdata), explicit 0, and explicit k.
	uDef, err := s.TryNewUserdata("default-uv")
	if err != nil {
		t.Fatal(err)
	}
	if got := s.UserValueCount(uDef); got != 1 {
		t.Fatalf("default UserValueCount = %d, want 1", got)
	}
	if v, ok := s.GetUserValue(uDef, 1); !ok || !v.IsNil() {
		t.Fatalf("initial UV 1 = (%v, %v), want (nil, true)", v, ok)
	}
	if _, ok := s.GetUserValue(uDef, 0); ok {
		t.Fatalf("UV index 0 must be out of range")
	}
	if _, ok := s.GetUserValue(uDef, 2); ok {
		t.Fatalf("UV index 2 must be out of range for nuvalue=1")
	}
	if !s.SetUserValue(uDef, 1, s.String("slot1")) {
		t.Fatalf("SetUserValue(1) failed")
	}
	if v, ok := s.GetUserValue(uDef, 1); !ok || s.FormatValue(v) != "slot1" {
		t.Fatalf("GetUserValue(1) = (%v, %v), want slot1", v, ok)
	}

	uZero := s.NewUserdata("zero-uv", 0)
	if s.UserValueCount(uZero) != 0 || s.SetUserValue(uZero, 1, moelua.Int(1)) {
		t.Fatalf("explicit nuvalue=0 mismatch: count=%d", s.UserValueCount(uZero))
	}

	mt := s.NewTable(0, 1)
	uMulti := s.NewUserdataWithMeta("multi-uv", mt, 4)
	if s.UserValueCount(uMulti) != 4 {
		t.Fatalf("multi UserValueCount = %d, want 4", s.UserValueCount(uMulti))
	}
	for i := 1; i <= 4; i++ {
		if !s.SetUserValue(uMulti, i, moelua.Int(int64(i*10))) {
			t.Fatalf("SetUserValue(%d) failed", i)
		}
	}
	for i := 1; i <= 4; i++ {
		if v, ok := s.GetUserValue(uMulti, i); !ok || v.Int() != int64(i*10) {
			t.Fatalf("GetUserValue(%d) = (%v, %v)", i, v, ok)
		}
	}
	if s.UserValueCount(moelua.Int(5)) != 0 || s.SetUserValue(moelua.Int(5), 1, moelua.Int(1)) {
		t.Fatalf("non-userdata UserValue ops must return 0/false")
	}

	// 2. TryNewUserdataBytes / NewUserdataBytes / UserdataBytes / RawLen.
	uBytes, buf, err := s.TryNewUserdataBytes(16, 2)
	if err != nil {
		t.Fatalf("TryNewUserdataBytes failed: %v", err)
	}
	if len(buf) != 16 || s.RawLen(uBytes) != 16 || s.UserValueCount(uBytes) != 2 {
		t.Fatalf("bytes userdata mismatch: len=%d rawlen=%d uv=%d", len(buf), s.RawLen(uBytes), s.UserValueCount(uBytes))
	}
	copy(buf, []byte("0123456789abcdef"))
	if view, ok := s.UserdataBytes(uBytes); !ok || !bytes.Equal(view, []byte("0123456789abcdef")) {
		t.Fatalf("UserdataBytes = (%q, %v)", view, ok)
	}
	if view2, ok := s.Userdata[[]byte](uBytes); !ok || !bytes.Equal(view2, []byte("0123456789abcdef")) {
		t.Fatalf("Userdata[[]byte] = (%q, %v)", view2, ok)
	}
	if _, ok := s.UserdataBytes(uDef); ok {
		t.Fatalf("UserdataBytes on non-bytes userdata must return false")
	}
	if _, _, err := s.TryNewUserdataBytes(-1); err == nil {
		t.Fatalf("expected error on negative size TryNewUserdataBytes")
	}

	// 3. Write barrier stress under BOTH incremental and generational GC modes.
	for _, mode := range []moelua.GCModeKind{moelua.GCModeIncremental, moelua.GCModeGenerational} {
		s.SetGCMode(mode)
		holder := s.NewUserdata("holder", 2)
		_ = s.SetGlobal("gc_holder", holder)
		// Age holder into black/old generation.
		s.GCCollect()
		s.GCCollect()

		// Advance incremental GC slightly or run minor cycles, then attach fresh young tables.
		if mode == moelua.GCModeIncremental {
			s.GCStep(1)
		}
		young := s.NewTable(0, 2)
		_ = young.SetString("secret", s.String(strings.Repeat("alive-", 10)))
		if !s.SetUserValue(holder, 1, young.Value()) {
			t.Fatalf("SetUserValue failed in mode %v", mode)
		}
		// Force full collection; write barrier must have kept young table + long string alive!
		s.GCCollect()
		s.GCCollect()

		gotYoung, ok := s.GetUserValue(holder, 1)
		if !ok || !gotYoung.IsTable() {
			t.Fatalf("mode %v: user value lost across GC", mode)
		}
		if sv, sok := s.ToString(s.TableOf(gotYoung).GetString("secret")); !sok || sv != strings.Repeat("alive-", 10) {
			t.Fatalf("mode %v: user value content corrupted across GC: (%q, %v)", mode, sv, sok)
		}
	}
}

func TestCAPIClosuresUpvaluesAndWriteBarrier(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// Outside any Go closure, ClosureUpvalue returns None and SetClosureUpvalue returns false.
	if !s.ClosureUpvalue(1).IsNone() || s.SetClosureUpvalue(1, moelua.Int(1)) {
		t.Fatalf("ClosureUpvalue outside closure must return None / false")
	}

	// Stateful 2-upvalue Go closure (counter + prefix), using 1-based ClosureUpvalue / SetClosureUpvalue.
	counterFn, err := s.TryNewClosure("counter", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		if !st.ClosureUpvalue(0).IsNone() || !st.ClosureUpvalue(3).IsNone() {
			return nil, st.Errorf("out-of-range upvalue should be None")
		}
		cur := st.ClosureUpvalue(1).Int()
		prefix, _ := st.ToString(st.ClosureUpvalue(2))
		step := int64(1)
		if len(args) > 0 {
			step = args[0].Int()
		}
		cur += step
		if !st.SetClosureUpvalue(1, moelua.Int(cur)) {
			return nil, st.Errorf("SetClosureUpvalue(1) failed")
		}
		return []moelua.Value{st.PushFString("%s:%I", prefix, cur)}, nil
	}, moelua.Int(10), s.String("cnt"))
	if err != nil {
		t.Fatalf("TryNewClosure failed: %v", err)
	}
	if err := s.SetGlobal("counter", counterFn); err != nil {
		t.Fatal(err)
	}

	// TryNewClosure1 single-return variant.
	adderFn, err := s.TryNewClosure1("adder", func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
		base := st.ClosureUpvalue(1).Int()
		return moelua.Int(base + args[0].Int()), nil
	}, moelua.Int(100))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetGlobal("adder", adderFn); err != nil {
		t.Fatal(err)
	}

	res, err := s.DoString(`return counter(), counter(5), adder(23)`)
	if err != nil {
		t.Fatal(err)
	}
	if s.FormatValue(res[0]) != "cnt:11" || s.FormatValue(res[1]) != "cnt:16" || res[2].Int() != 123 {
		t.Fatalf("closure results = %v", res)
	}

	// Boundary: 255 upvalues succeed, 256 upvalues fail cleanly.
	uv255 := make([]moelua.Value, 255)
	for i := range uv255 {
		uv255[i] = moelua.Int(int64(i + 1))
	}
	fn255, err := s.TryNewClosure1("max_uv", func(st *moelua.State, _ []moelua.Value) (moelua.Value, error) {
		return moelua.Int(st.ClosureUpvalue(1).Int() + st.ClosureUpvalue(255).Int()), nil
	}, uv255...)
	if err != nil {
		t.Fatalf("255 upvalues should succeed: %v", err)
	}
	if v, err := s.Call1(fn255); err != nil || v.Int() != 256 {
		t.Fatalf("255-upvalue call = (%v, %v), want 256", v, err)
	}
	uv256 := append(uv255, moelua.Int(256))
	if _, err := s.TryNewClosure("too_many", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		return nil, nil
	}, uv256...); err == nil {
		t.Fatalf("expected error for 256 upvalues")
	}

	// GC write barrier on SetClosureUpvalue under generational GC.
	s.SetGCMode(moelua.GCModeGenerational)
	boxFn := s.NewClosure1("box", func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
		if len(args) > 0 {
			st.SetClosureUpvalue(1, args[0])
		}
		return st.ClosureUpvalue(1), nil
	}, moelua.Nil())
	_ = s.SetGlobal("box", boxFn)
	s.GCCollect()
	s.GCCollect() // Promote boxFn to old generation.

	fresh := s.NewTable(0, 1)
	_ = fresh.SetString("msg", s.String(strings.Repeat("barrier-", 8)))
	if _, err := s.Call1(boxFn, fresh.Value()); err != nil {
		t.Fatal(err)
	}
	s.GCCollect()
	s.GCCollect()
	out, err := s.Call1(boxFn)
	if err != nil || !out.IsTable() {
		t.Fatalf("boxFn lost upvalue across GC: out=%v err=%v", out, err)
	}
	if sv, ok := s.ToString(s.TableOf(out).GetString("msg")); !ok || sv != strings.Repeat("barrier-", 8) {
		t.Fatalf("boxFn upvalue corrupted: (%q, %v)", sv, ok)
	}
}
