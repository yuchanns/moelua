package moelua_test

import (
	"bytes"
	"math"
	"strings"
	"testing"
	"unsafe"

	"github.com/yuchanns/moelua"
)

func TestCAPIValueConstructorsAndPredicates(t *testing.T) {
	none := moelua.None()
	if !none.IsNone() || !none.IsNoneOrNil() || none.IsNil() || none.ToBool() {
		t.Fatalf("None predicates broken")
	}
	if none.Type() != moelua.TypeNone || none.TypeName() != "no value" || moelua.TypeNone.String() != "no value" {
		t.Fatalf("None type = (%v, %q)", none.Type(), none.TypeName())
	}

	nilV := moelua.Nil()
	if !nilV.IsNil() || !nilV.IsNoneOrNil() || nilV.IsNone() || nilV.ToBool() || nilV.Type() != moelua.TypeNil {
		t.Fatalf("Nil predicates broken")
	}

	fV := moelua.Bool(false)
	tV := moelua.Bool(true)
	if !fV.IsBool() || fV.ToBool() {
		t.Fatalf("false predicates broken")
	}
	if b, ok := fV.Bool(); !ok || b {
		t.Fatalf("false.Bool() = (%v, %v)", b, ok)
	}
	if !tV.IsBool() || !tV.ToBool() {
		t.Fatalf("true predicates broken")
	}
	if b, ok := tV.Bool(); !ok || !b {
		t.Fatalf("true.Bool() = (%v, %v)", b, ok)
	}
	if _, ok := moelua.Int(1).Bool(); ok {
		t.Fatalf("Int(1).Bool() should return ok=false")
	}

	iV := moelua.Int(-99)
	if !iV.IsNumber() || !iV.IsInt() || iV.IsFloat() || !iV.CanCoerceString() || !iV.ToBool() {
		t.Fatalf("Int predicates broken")
	}
	if iv, ok := iV.Int(); !ok || iv != -99 {
		t.Fatalf("Int() = (%d, %v)", iv, ok)
	}
	if _, ok := iV.Float(); ok {
		t.Fatalf("Int.Float() must return false")
	}
	if fv, ok := iV.ToFloat(); !ok || fv != -99.0 {
		t.Fatalf("Int.ToFloat() = (%v, %v)", fv, ok)
	}

	flV := moelua.Float(42.0)
	if !flV.IsNumber() || !flV.IsFloat() || flV.IsInt() {
		t.Fatalf("Float predicates broken")
	}
	if fv, ok := flV.Float(); !ok || fv != 42.0 {
		t.Fatalf("Float() = (%v, %v)", fv, ok)
	}
	if _, ok := flV.Int(); ok {
		t.Fatalf("Float.Int() must return false")
	}
	if iv, ok := flV.ToInt(); !ok || iv != 42 {
		t.Fatalf("Float(42.0).ToInt() = (%d, %v)", iv, ok)
	}
	if _, ok := moelua.Float(3.5).ToInt(); ok {
		t.Fatalf("Float(3.5).ToInt() should return false")
	}

	var dummy int
	lud1 := moelua.LightUserdata(0x123456)
	lud2 := moelua.LightUserdataPtr(unsafe.Pointer(&dummy))
	if !lud1.IsLightUserdata() || !lud1.IsAnyUserdata() || lud1.IsUserdata() || lud1.Type() != moelua.TypeLightUserdata {
		t.Fatalf("LightUserdata predicates broken")
	}
	if addr, ok := lud1.LightUserdata(); !ok || addr != 0x123456 {
		t.Fatalf("LightUserdata() = (%#x, %v)", addr, ok)
	}
	if addr, ok := lud2.LightUserdata(); !ok || addr != uintptr(unsafe.Pointer(&dummy)) {
		t.Fatalf("LightUserdataPtr() mismatch")
	}
}

func TestCAPIExternalStringsAndPushFString(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// 1. Short external string (<= 40 bytes) invokes release immediately during creation.
	shortReleased := 0
	sv, err := s.ExternalString([]byte("short-ext"), func() { shortReleased++ })
	if err != nil {
		t.Fatalf("ExternalString(short): %v", err)
	}
	if shortReleased != 1 {
		t.Fatalf("short external string release count = %d, want 1", shortReleased)
	}
	if got, ok := s.ToString(sv); !ok || got != "short-ext" {
		t.Fatalf("ToString(short) = (%q, %v)", got, ok)
	}
	if view, ok := s.StringView(sv); !ok || view != "short-ext" {
		t.Fatalf("StringView(short) = (%q, %v)", view, ok)
	}
	if _, ok := s.StringView(moelua.Int(7)); ok {
		t.Fatalf("StringView(Int) must return false")
	}

	// 2. Empty external string.
	emptyReleased := 0
	ev, err := s.ExternalString(nil, func() { emptyReleased++ })
	if err != nil || emptyReleased != 1 {
		t.Fatalf("ExternalString(empty): err=%v released=%d", err, emptyReleased)
	}
	if got, ok := s.ToString(ev); !ok || got != "" {
		t.Fatalf("empty external string = (%q, %v)", got, ok)
	}

	// 3. Long external string (> 40 bytes) is released by GC WITHOUT requiring State.Close().
	longBuf := bytes.Repeat([]byte("ext-long-"), 12) // 108 bytes
	longReleased := 0
	lv, err := s.ExternalString(longBuf, func() { longReleased++ })
	if err != nil {
		t.Fatalf("ExternalString(long): %v", err)
	}
	if longReleased != 0 {
		t.Fatalf("long external string released prematurely")
	}
	if got, ok := s.ToBytes(lv); !ok || !bytes.Equal(got, longBuf) {
		t.Fatalf("ToBytes(long) mismatch")
	}
	if err := s.SetGlobal("tmp_ext", lv); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DoString(`assert(#tmp_ext == 108 and tmp_ext:sub(1, 9) == "ext-long-")`); err != nil {
		t.Fatalf("Lua read of external string failed: %v", err)
	}
	if err := s.SetGlobal("tmp_ext", moelua.Nil()); err != nil {
		t.Fatal(err)
	}
	if err := s.CollectGarbage(); err != nil {
		t.Fatal(err)
	}
	if longReleased != 1 {
		t.Fatalf("long external string release after GC = %d, want 1 (must not wait for Close)", longReleased)
	}

	// 4. Read-only external string and release on State.Close().
	roReleased := 0
	s2 := moelua.New()
	roText := strings.Repeat("readonly-data-", 8)
	rov, err := s2.ExternalStringReadOnly(roText, func() { roReleased++ })
	if err != nil {
		t.Fatalf("ExternalStringReadOnly: %v", err)
	}
	if err := s2.SetGlobal("keep_ro", rov); err != nil {
		t.Fatal(err)
	}
	if roReleased != 0 {
		t.Fatalf("roReleased before Close = %d, want 0", roReleased)
	}
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}
	if roReleased != 1 {
		t.Fatalf("roReleased after Close = %d, want 1", roReleased)
	}

	// 5. External string inside NewTemplate materializes cleanly across clones.
	tmplReleased := 0
	tmpl, err := moelua.NewTemplate(func(st *moelua.State) error {
		v, err := st.ExternalString([]byte(strings.Repeat("T", 64)), func() { tmplReleased++ })
		if err != nil {
			return err
		}
		return st.SetGlobal("tmpl_ext", v)
	}, moelua.WithLibs(moelua.LibSafe))
	if err != nil {
		t.Fatalf("NewTemplate with external string: %v", err)
	}
	cl := tmpl.NewState()
	defer cl.Close()
	if _, err := cl.DoString(`assert(tmpl_ext == string.rep("T", 64))`); err != nil {
		t.Fatalf("cloned external string check failed: %v", err)
	}

	// 6. PushFString specifiers (%%, %s, %d, %I, %f, %c, %p, %U including 31-bit UTF-8).
	tbl, err := s.NewTable(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	pf, err := s.PushFString("%%|%s|%s|%d|%I|%f|%c|%c|%p|%p|%U|%U",
		"abc", nil, -42, int64(1234567890123), 2.5, 'A', 255, tbl.Value(), nil, 0x1F600, 0x7FFFFFFF)
	if err != nil {
		t.Fatalf("PushFString: %v", err)
	}
	gotPF, ok := s.ToBytes(pf)
	if !ok {
		t.Fatalf("PushFString result not string")
	}
	wantPrefix := "%|abc|(null)|-42|1234567890123|2.5|A|\xff|" +
		"0x" // followed by hex pointer
	if !bytes.HasPrefix(gotPF, []byte(wantPrefix)) {
		t.Fatalf("PushFString prefix mismatch:\ngot:  %q\nwant: %q", gotPF, wantPrefix)
	}
	// Extended 31-bit UTF-8 encoding of 0x7FFFFFFF is 6 bytes: 0xFD 0xBF 0xBF 0xBF 0xBF 0xBF.
	wantSuffix := []byte("|0x0|\xf0\x9f\x98\x80|\xfd\xbf\xbf\xbf\xbf\xbf")
	if !bytes.HasSuffix(gotPF, wantSuffix) {
		t.Fatalf("PushFString suffix mismatch:\ngot:  %x\nwant: %x", gotPF[len(gotPF)-len(wantSuffix):], wantSuffix)
	}
}

func TestCAPIStringConversionsArithCompareConcatLen(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// StringToNumber / FormatNumber / CoerceInt / CoerceFloat / CoerceString / ToStringMeta.
	vInt, ok, err := s.StringToNumber("  0x2a  ")
	if err != nil || !ok || !vInt.IsInt() {
		t.Fatalf("StringToNumber(0x2a) = (%v, %v, %v)", vInt, ok, err)
	}
	if n, _ := vInt.Int(); n != 42 {
		t.Fatalf("StringToNumber(0x2a) = %d, want 42", n)
	}
	vFlt, ok, err := s.StringToNumber(" 3.25e1 ")
	if err != nil || !ok || !vFlt.IsFloat() {
		t.Fatalf("StringToNumber(3.25e1) = (%v, %v, %v)", vFlt, ok, err)
	}
	if f, _ := vFlt.Float(); f != 32.5 {
		t.Fatalf("StringToNumber(3.25e1) = %v, want 32.5", f)
	}
	if _, ok, err := s.StringToNumber("not-a-num"); err != nil || ok {
		t.Fatalf("StringToNumber(invalid) = (%v, %v)", ok, err)
	}

	if fn, ok := s.FormatNumber(moelua.Int(100)); !ok || fn != "100" {
		t.Fatalf("FormatNumber(100) = (%q, %v)", fn, ok)
	}
	if fn, ok := s.FormatNumber(moelua.Float(2.0)); !ok || fn != "2.0" {
		t.Fatalf("FormatNumber(2.0) = (%q, %v)", fn, ok)
	}
	if _, ok := s.FormatNumber(moelua.Nil()); ok {
		t.Fatalf("FormatNumber(nil) should be false")
	}

	numStr, _ := s.String("123")
	if !s.CanCoerceNumber(moelua.Int(5)) || !s.CanCoerceNumber(moelua.Float(1.5)) || !s.CanCoerceNumber(numStr) {
		t.Fatalf("CanCoerceNumber rejected valid numeric values")
	}
	nonNumStr, _ := s.String("not-numeric")
	if s.CanCoerceNumber(nonNumStr) || s.CanCoerceNumber(moelua.Nil()) || s.CanCoerceNumber(moelua.Bool(true)) {
		t.Fatalf("CanCoerceNumber accepted non-numeric value")
	}
	if iv, ok := s.CoerceInt(numStr); !ok || iv != 123 {
		t.Fatalf("CoerceInt('123') = (%d, %v)", iv, ok)
	}
	fltStr, _ := s.String("3.5")
	if _, ok := s.CoerceInt(fltStr); ok {
		t.Fatalf("CoerceInt('3.5') must fail")
	}
	if fv, ok := s.CoerceFloat(fltStr); !ok || fv != 3.5 {
		t.Fatalf("CoerceFloat('3.5') = (%v, %v)", fv, ok)
	}
	if cs, ok := s.CoerceString(moelua.Int(77)); !ok || cs != "77" {
		t.Fatalf("CoerceString(77) = (%q, %v)", cs, ok)
	}

	// ToGoFunc extracts callable GoFunc for GoFunc, GoFunc1, and stdlib builtins, and rejects Lua closures.
	goF, err := s.NewFunc("gf", func(_ *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		a, _ := args[0].Int()
		return []moelua.Value{moelua.Int(a + 1)}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if extracted, ok := s.ToGoFunc(goF); !ok {
		t.Fatalf("ToGoFunc(NewFunc) returned false")
	} else if out, err := extracted(s, []moelua.Value{moelua.Int(41)}); err != nil || len(out) != 1 {
		t.Fatalf("extracted GoFunc call failed: (%v, %v)", out, err)
	} else if n, _ := out[0].Int(); n != 42 {
		t.Fatalf("extracted GoFunc = %d, want 42", n)
	}
	goF1, err := s.NewFunc1("gf1", func(_ *moelua.State, args []moelua.Value) (moelua.Value, error) {
		a, _ := args[0].Int()
		return moelua.Int(a * 2), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if extracted1, ok := s.ToGoFunc(goF1); !ok {
		t.Fatalf("ToGoFunc(NewFunc1) returned false")
	} else if out, err := extracted1(s, []moelua.Value{moelua.Int(21)}); err != nil || len(out) != 1 {
		t.Fatalf("extracted GoFunc1 call failed: (%v, %v)", out, err)
	} else if n, _ := out[0].Int(); n != 42 {
		t.Fatalf("extracted GoFunc1 = %d, want 42", n)
	}
	mathTbl, err := s.GetGlobal("math")
	if err != nil {
		t.Fatal(err)
	}
	absFn, err := s.Field(mathTbl, "abs")
	if err != nil {
		t.Fatal(err)
	}
	if extractedStd, ok := s.ToGoFunc(absFn); !ok {
		t.Fatalf("ToGoFunc(math.abs) returned false")
	} else if out, err := extractedStd(s, []moelua.Value{moelua.Int(-9)}); err != nil || len(out) != 1 {
		t.Fatalf("extracted math.abs call failed: (%v, %v)", out, err)
	} else if n, _ := out[0].Int(); n != 9 {
		t.Fatalf("extracted math.abs(-9) = %d, want 9", n)
	}
	luaClo, err := s.DoString(`return function() return 1 end`)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.ToGoFunc(luaClo[0]); ok {
		t.Fatalf("ToGoFunc(Lua closure) must return false")
	}
	if _, ok := s.ToGoFunc(moelua.Int(1)); ok {
		t.Fatalf("ToGoFunc(Int) must return false")
	}

	resMeta, err := s.DoString(`return setmetatable({}, { __tostring = function() return "custom-str" end }), setmetatable({}, { __name = "NamedBox" })`)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.ToStringMeta(resMeta[0]); err != nil || got != "custom-str" {
		t.Fatalf("ToStringMeta(__tostring) = (%q, %v)", got, err)
	}
	if got, err := s.ToStringMeta(resMeta[1]); err != nil || !strings.HasPrefix(got, "NamedBox: 0x") {
		t.Fatalf("ToStringMeta(__name) = (%q, %v)", got, err)
	}

	// All 14 ArithOp operations on numbers.
	arithCases := []struct {
		op     moelua.ArithOp
		a, b   moelua.Value
		wantI  int64
		wantF  float64
		isFlt  bool
	}{
		{moelua.OpAdd, moelua.Int(10), moelua.Int(5), 15, 0, false},
		{moelua.OpSub, moelua.Int(10), moelua.Int(3), 7, 0, false},
		{moelua.OpMul, moelua.Int(6), moelua.Int(7), 42, 0, false},
		{moelua.OpMod, moelua.Int(17), moelua.Int(5), 2, 0, false},
		{moelua.OpPow, moelua.Int(2), moelua.Int(10), 0, 1024.0, true},
		{moelua.OpDiv, moelua.Int(7), moelua.Int(2), 0, 3.5, true},
		{moelua.OpIDiv, moelua.Int(7), moelua.Int(2), 3, 0, false},
		{moelua.OpBAnd, moelua.Int(0xF0), moelua.Int(0x3C), 0x30, 0, false},
		{moelua.OpBOr, moelua.Int(0xF0), moelua.Int(0x0F), 0xFF, 0, false},
		{moelua.OpBXor, moelua.Int(0xFF), moelua.Int(0x0F), 0xF0, 0, false},
		{moelua.OpShl, moelua.Int(1), moelua.Int(5), 32, 0, false},
		{moelua.OpShr, moelua.Int(64), moelua.Int(2), 16, 0, false},
		{moelua.OpUnm, moelua.Int(19), moelua.Nil(), -19, 0, false},
		{moelua.OpBNot, moelua.Int(0), moelua.Nil(), -1, 0, false},
	}
	for _, tc := range arithCases {
		got, err := s.Arith(tc.op, tc.a, tc.b)
		if err != nil {
			t.Fatalf("Arith(%v) failed: %v", tc.op, err)
		}
		if tc.isFlt {
			if fv, ok := got.Float(); !ok || math.Abs(fv-tc.wantF) > 1e-12 {
				t.Fatalf("Arith(%v) = %v, want float %v", tc.op, got, tc.wantF)
			}
		} else {
			if iv, ok := got.Int(); !ok || iv != tc.wantI {
				t.Fatalf("Arith(%v) = %v, want int %d", tc.op, got, tc.wantI)
			}
		}
	}

	// Arith metamethod (__add).
	vecRes, err := s.DoString(`
		local mt = { __add = function(a, b) return a.x + b.x end }
		return setmetatable({x=11}, mt), setmetatable({x=31}, mt)
	`)
	if err != nil {
		t.Fatal(err)
	}
	sumV, err := s.Arith(moelua.OpAdd, vecRes[0], vecRes[1])
	if err != nil {
		t.Fatalf("Arith(__add): %v", err)
	}
	if n, _ := sumV.Int(); n != 42 {
		t.Fatalf("Arith(__add) = %d, want 42", n)
	}

	// Compare: None() returns (false, nil); RawEqual(None(), None()) is false;
	// Lua 5.5 CmpLE does NOT fall back to __lt when __le is absent.
	for _, op := range []moelua.CompareOp{moelua.CmpEQ, moelua.CmpLT, moelua.CmpLE} {
		if ok, err := s.Compare(op, moelua.None(), moelua.None()); err != nil || ok {
			t.Fatalf("Compare(%v, None, None) = (%v, %v), want (false, nil)", op, ok, err)
		}
	}
	if s.RawEqual(moelua.None(), moelua.None()) {
		t.Fatalf("RawEqual(None, None) must be false")
	}
	ordRes, err := s.DoString(`
		local mtOnlyLT = { __lt = function(a, b) return a.v < b.v end }
		local mtFull = {
			__eq = function(a, b) return a.v == b.v end,
			__lt = function(a, b) return a.v < b.v end,
			__le = function(a, b) return a.v <= b.v end,
		}
		return setmetatable({v=1}, mtOnlyLT), setmetatable({v=2}, mtOnlyLT),
		       setmetatable({v=5}, mtFull), setmetatable({v=5}, mtFull)
	`)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Compare(moelua.CmpLT, ordRes[0], ordRes[1]); err != nil || !ok {
		t.Fatalf("CmpLT with __lt = (%v, %v), want (true, nil)", ok, err)
	}
	if _, err := s.Compare(moelua.CmpLE, ordRes[0], ordRes[1]); err == nil {
		t.Fatalf("Lua 5.5 CmpLE without __le must raise compare error (no __lt fallback)")
	}
	if ok, err := s.Compare(moelua.CmpEQ, ordRes[2], ordRes[3]); err != nil || !ok {
		t.Fatalf("CmpEQ with __eq = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := s.Compare(moelua.CmpLE, ordRes[2], ordRes[3]); err != nil || !ok {
		t.Fatalf("CmpLE with __le = (%v, %v), want (true, nil)", ok, err)
	}

	// Concat: 0 -> "", 1 -> same, N right-to-left with __concat.
	c0, err := s.Concat()
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := s.ToString(c0); !ok || got != "" {
		t.Fatalf("Concat() = (%q, %v), want ('', true)", got, ok)
	}
	c1, err := s.Concat(moelua.Int(99))
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := c1.Int(); !ok || n != 99 {
		t.Fatalf("Concat(99) = %v, want 99", c1)
	}
	ccRes, err := s.DoString(`
		order = {}
		local mt = {
			__concat = function(a, b)
				local sa = type(a) == "table" and a.s or tostring(a)
				local sb = type(b) == "table" and b.s or tostring(b)
				order[#order+1] = sa .. "+" .. sb
				return setmetatable({s = "(" .. sa .. sb .. ")"}, getmetatable(a) or getmetatable(b))
			end
		}
		return setmetatable({s="A"}, mt), setmetatable({s="B"}, mt), setmetatable({s="C"}, mt)
	`)
	if err != nil {
		t.Fatal(err)
	}
	c3, err := s.Concat(ccRes[0], ccRes[1], ccRes[2])
	if err != nil {
		t.Fatalf("Concat 3: %v", err)
	}
	tblC3, ok := s.TableOf(c3)
	if !ok {
		t.Fatalf("expected table from __concat, got %v", c3)
	}
	if got, _ := s.ToString(tblC3.GetString("s")); got != "(A(BC))" {
		t.Fatalf("right-to-left Concat = %q, want '(A(BC))'", got)
	}

	// Len vs RawLen (string, table with __len, byte-block userdata).
	lenRes, err := s.DoString(`return setmetatable({1, 2}, { __len = function() return "len-str" end })`)
	if err != nil {
		t.Fatal(err)
	}
	if s.RawLen(lenRes[0]) != 2 {
		t.Fatalf("RawLen(tbl) = %d, want 2", s.RawLen(lenRes[0]))
	}
	lv, err := s.Len(lenRes[0])
	if err != nil {
		t.Fatalf("State.Len: %v", err)
	}
	if got, _ := s.ToString(lv); got != "len-str" {
		t.Fatalf("State.Len(__len) = %q, want 'len-str'", got)
	}
	tblLen, _ := s.TableOf(lenRes[0])
	if rawL := tblLen.Len(); rawL != 2 {
		t.Fatalf("Table.Len (raw) = %d, want 2", rawL)
	}
	udB, buf, err := s.NewUserdataBytes(24)
	if err != nil || len(buf) != 24 {
		t.Fatalf("NewUserdataBytes(24): len=%d err=%v", len(buf), err)
	}
	if s.RawLen(udB) != 24 {
		t.Fatalf("RawLen(NewUserdataBytes(24)) = %d, want 24", s.RawLen(udB))
	}
}
