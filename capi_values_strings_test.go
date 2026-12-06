package moelua_test

import (
	"bytes"
	"errors"
	"math"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yuchanns/moelua"
)

func isMemErr(err error) bool {
	le, ok := errors.AsType[*moelua.LuaError](err)
	return ok && le.Kind == moelua.ErrMem
}

func isSyntaxErr(err error) bool {
	le, ok := errors.AsType[*moelua.LuaError](err)
	return ok && le.Kind == moelua.ErrSyntax
}

func TestCAPIValuePredicatesAndConversions(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	luaFnRes, err := s.DoString(`return function(x) return x + 1 end`)
	if err != nil {
		t.Fatal(err)
	}
	luaFn := luaFnRes[0]
	goFn := mustFunc(t, s, "go_echo", func(_ *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return args, nil
	})
	tbl := mustTable(t, s, 0, 2)
	_ = tbl.SetInt(1, moelua.Int(10))
	_ = tbl.SetInt(2, moelua.Int(20))
	type udPayload struct{ tag string }
	payload := new(udPayload{tag: "hello-ud"})
	fullUD, err := s.NewUserdata(payload)
	if err != nil {
		t.Fatal(err)
	}
	sentinel := new(int64(999))
	lightUD := moelua.LightUserdataPtr(sentinel)
	th, err := s.NewThread()
	if err != nil {
		t.Fatal(err)
	}
	strVal := mustStrVal(t, s, "42")
	longStr := mustStrVal(t, s, strings.Repeat("ab", 30))

	// Tag predicates across every Lua value kind.
	if !moelua.None().IsNone() || moelua.Nil().IsNone() {
		t.Fatalf("IsNone mismatch")
	}
	if !moelua.Nil().IsNil() || moelua.Nil().ToBool() {
		t.Fatalf("Nil predicates mismatch")
	}
	if b, ok := moelua.Bool(false).Bool(); !ok || b || moelua.Bool(false).ToBool() {
		t.Fatalf("Bool(false) mismatch")
	}
	if b, ok := moelua.Bool(true).Bool(); !ok || !b || !moelua.Bool(true).ToBool() {
		t.Fatalf("Bool(true) mismatch")
	}
	if _, ok := moelua.Int(0).Bool(); ok || !moelua.Int(0).ToBool() {
		t.Fatalf("Int(0) must be truthy in Lua and not a boolean")
	}
	if !moelua.Int(5).IsInt() || !moelua.Int(5).IsNumber() || moelua.Int(5).IsFloat() || !moelua.Int(5).CanCoerceString() {
		t.Fatalf("Int predicates mismatch")
	}
	if !moelua.Float(1.5).IsFloat() || !moelua.Float(1.5).IsNumber() || moelua.Float(1.5).IsInt() || !moelua.Float(1.5).CanCoerceString() {
		t.Fatalf("Float predicates mismatch")
	}
	if !strVal.IsString() || !strVal.CanCoerceString() || tbl.Value().CanCoerceString() {
		t.Fatalf("CanCoerceString mismatch")
	}
	if !luaFn.IsFunction() || luaFn.IsGoFunction() {
		t.Fatalf("Lua closure function predicates mismatch")
	}
	if !goFn.IsFunction() || !goFn.IsGoFunction() {
		t.Fatalf("Go function predicates mismatch")
	}
	if !fullUD.IsUserdata() || fullUD.IsLightUserdata() || !fullUD.IsAnyUserdata() {
		t.Fatalf("full userdata predicates mismatch")
	}
	if fullUD.Type() != moelua.TypeUserdata || lightUD.Type() != moelua.TypeLightUserdata {
		t.Fatalf("userdata ValueType mismatch")
	}
	if !lightUD.IsLightUserdata() || lightUD.IsUserdata() || !lightUD.IsAnyUserdata() {
		t.Fatalf("light userdata predicates mismatch")
	}
	if ptr, ok := lightUD.LightUserdata(); !ok || ptr == 0 {
		t.Fatalf("LightUserdata() = (%#x, %v)", ptr, ok)
	}
	if !th.Value().IsThread() {
		t.Fatalf("IsThread mismatch")
	}

	// *State numeric & string conversions.
	if !s.CanCoerceNumber(moelua.Int(7)) || !s.CanCoerceNumber(strVal) || !s.CanCoerceNumber(mustStrVal(t, s, "  0x1.8p1 ")) || s.CanCoerceNumber(mustStrVal(t, s, "nope")) {
		t.Fatalf("CanCoerceNumber mismatch")
	}
	if f, ok := s.ToNumber(mustStrVal(t, s, " 0x1.8p2 ")); !ok || f != 6.0 {
		t.Fatalf("ToNumber hex float = (%v, %v), want (6, true)", f, ok)
	}
	if f, ok := s.ToNumber(moelua.Int(-12)); !ok || f != -12 {
		t.Fatalf("ToNumber int = (%v, %v)", f, ok)
	}
	if _, ok := s.ToNumber(mustStrVal(t, s, "12x")); ok {
		t.Fatalf("ToNumber must reject trailing junk")
	}

	if n, ok := s.ToInteger(moelua.Float(42.0)); !ok || n != 42 {
		t.Fatalf("ToInteger(42.0) = (%d, %v)", n, ok)
	}
	if _, ok := s.ToInteger(moelua.Float(42.5)); ok {
		t.Fatalf("ToInteger(42.5) must fail")
	}
	if _, ok := s.ToInteger(moelua.Float(1e30)); ok {
		t.Fatalf("ToInteger(1e30) must fail")
	}
	if n, ok := s.ToInteger(mustStrVal(t, s, " 0x2a ")); !ok || n != 42 {
		t.Fatalf("ToInteger(' 0x2a ') = (%d, %v)", n, ok)
	}
	if n, ok := s.ToInteger(mustStrVal(t, s, "10.0")); !ok || n != 10 {
		t.Fatalf("ToInteger('10.0') = (%d, %v)", n, ok)
	}
	if _, ok := s.ToInteger(mustStrVal(t, s, "10.25")); ok {
		t.Fatalf("ToInteger('10.25') must fail")
	}

	// CoerceString on int, float, existing string, non-convertible.
	coercedVal, coercedStr, ok, err := s.CoerceString(moelua.Int(1234))
	if err != nil || !ok || !coercedVal.IsString() || coercedStr != "1234" {
		t.Fatalf("CoerceString(1234) = (%v, %q, %v, %v)", coercedVal, coercedStr, ok, err)
	}
	coercedVal2, coercedStr2, ok, err := s.CoerceString(moelua.Float(2.5))
	if err != nil || !ok || !coercedVal2.IsString() || coercedStr2 != "2.5" {
		t.Fatalf("CoerceString(2.5) = (%v, %q, %v, %v)", coercedVal2, coercedStr2, ok, err)
	}
	if _, _, ok, err := s.CoerceString(tbl.Value()); err != nil || ok {
		t.Fatalf("CoerceString(table) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	// StringView, ToBytes (with embedded NUL), RawLen.
	rawBytes := []byte{'a', 0, 'b', 0xff, 'z'}
	binStr, err := s.Bytes(rawBytes)
	if err != nil {
		t.Fatal(err)
	}
	if sv, ok := s.StringView(binStr); !ok || len(sv) != len(rawBytes) || sv != string(rawBytes) {
		t.Fatalf("StringView mismatch: (%q, %v)", sv, ok)
	}
	if gotB, ok := s.ToBytes(binStr); !ok || !bytes.Equal(gotB, rawBytes) {
		t.Fatalf("ToBytes mismatch: (%x, %v)", gotB, ok)
	}
	if s.RawLen(binStr) != len(rawBytes) || s.RawLen(longStr) != 60 || s.RawLen(tbl.Value()) != 2 || s.RawLen(moelua.Int(9)) != 0 {
		t.Fatalf("RawLen mismatch: bin=%d long=%d tbl=%d int=%d", s.RawLen(binStr), s.RawLen(longStr), s.RawLen(tbl.Value()), s.RawLen(moelua.Int(9)))
	}

	// RawLen bypasses __len metamethod on tables.
	mt := mustTable(t, s, 0, 1)
	_ = mt.SetString("__len", mustFunc1(t, s, "len", func(_ *moelua.State, _ []moelua.Value) (moelua.Value, error) {
		return moelua.Int(999), nil
	}))
	_ = tbl.SetMetatable(mt)
	if s.RawLen(tbl.Value()) != 2 {
		t.Fatalf("RawLen must bypass __len, got %d", s.RawLen(tbl.Value()))
	}

	// ToGoFunc round-trip & Userdata[T] generic extraction.
	if gf, ok := s.ToGoFunc(goFn); !ok || gf == nil {
		t.Fatalf("ToGoFunc(goFn) failed")
	} else {
		out, err := gf(s, []moelua.Value{moelua.Int(77)})
		if err != nil || len(out) != 1 || mustInt(t, out[0]) != 77 {
			t.Fatalf("invoked ToGoFunc returned (%v, %v)", out, err)
		}
	}
	if _, ok := s.ToGoFunc(luaFn); ok {
		t.Fatalf("ToGoFunc(luaFn) should return false")
	}
	if gotUD, ok := s.Userdata[*udPayload](fullUD); !ok || gotUD != payload || gotUD.tag != "hello-ud" {
		t.Fatalf("Userdata[*udPayload] = (%v, %v)", gotUD, ok)
	}
	if _, ok := s.Userdata[string](fullUD); ok {
		t.Fatalf("Userdata[string] must reject *udPayload")
	}

	// ToPointer matches string.format("%p", v) for every reference type and is 0 for primitives/strings.
	for _, refVal := range []moelua.Value{tbl.Value(), luaFn, goFn, fullUD, lightUD, th.Value()} {
		p := s.ToPointer(refVal)
		if p == 0 {
			t.Fatalf("ToPointer(%v) = 0, want non-zero", refVal.TypeName())
		}
		fmtStr, err := s.PushFString("%p", refVal)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.SetGlobal("_probe_v", refVal)
		res, err := s.DoString(`return string.format("%p", _probe_v)`)
		if err != nil {
			t.Fatal(err)
		}
		a, _ := s.ToString(fmtStr)
		b, _ := s.ToString(res[0])
		if a != b {
			t.Fatalf("%%p mismatch for %s: PushFString=%q string.format=%q", refVal.TypeName(), a, b)
		}
	}
	for _, nonPtr := range []moelua.Value{moelua.Nil(), moelua.Bool(true), moelua.Int(1), moelua.Float(1.5), strVal, longStr} {
		if p := s.ToPointer(nonPtr); p != 0 {
			t.Fatalf("ToPointer(%v) = %#x, want 0", nonPtr.TypeName(), p)
		}
	}

	// FormatNumber & StringToNumber.
	if fs, ok := moelua.FormatNumber(moelua.Int(-42)); !ok || fs != "-42" {
		t.Fatalf("FormatNumber(-42) = (%q, %v)", fs, ok)
	}
	if fs, ok := moelua.FormatNumber(moelua.Float(3.0)); !ok || fs != "3.0" {
		t.Fatalf("FormatNumber(3.0) = (%q, %v)", fs, ok)
	}
	if _, ok := moelua.FormatNumber(strVal); ok {
		t.Fatalf("FormatNumber(string) must return false")
	}
	if v, n := s.StringToNumber(" -123 "); n == 0 || !v.IsInt() || mustInt(t, v) != -123 {
		t.Fatalf("StringToNumber('-123') = (%v, %d)", v, n)
	}
	if v, n := s.StringToNumber(" 0x1.4p3 "); n == 0 || !v.IsFloat() {
		t.Fatalf("StringToNumber('0x1.4p3') = (%v, %d)", v, n)
	} else if f, ok := v.Float(); !ok || f != 10.0 {
		t.Fatalf("StringToNumber('0x1.4p3') = (%v, %d)", v, n)
	}
	if _, n := s.StringToNumber("12abc"); n != 0 {
		t.Fatalf("StringToNumber('12abc') = %d, want 0", n)
	}

	// RawEqual edge cases (NaN, int/float, bypass __eq).
	if s.RawEqual(moelua.Float(math.NaN()), moelua.Float(math.NaN())) {
		t.Fatalf("RawEqual(NaN, NaN) must be false")
	}
	if !s.RawEqual(moelua.Int(5), moelua.Float(5.0)) {
		t.Fatalf("RawEqual(5, 5.0) must be true")
	}
}

func TestCAPIArithCompareConcatLen(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// All 14 ArithOp on numeric operands.
	cases := []struct {
		name string
		op   moelua.ArithOp
		a, b moelua.Value
		want moelua.Value
	}{
		{"add", moelua.OpAdd, moelua.Int(10), moelua.Int(32), moelua.Int(42)},
		{"sub", moelua.OpSub, moelua.Int(50), moelua.Int(8), moelua.Int(42)},
		{"mul", moelua.OpMul, moelua.Int(6), moelua.Int(7), moelua.Int(42)},
		{"mod", moelua.OpMod, moelua.Int(47), moelua.Int(5), moelua.Int(2)},
		{"pow", moelua.OpPow, moelua.Int(2), moelua.Int(10), moelua.Float(1024)},
		{"div", moelua.OpDiv, moelua.Int(7), moelua.Int(2), moelua.Float(3.5)},
		{"idiv", moelua.OpIDiv, moelua.Int(7), moelua.Int(2), moelua.Int(3)},
		{"band", moelua.OpBAnd, moelua.Int(0b1101), moelua.Int(0b1011), moelua.Int(0b1001)},
		{"bor", moelua.OpBOr, moelua.Int(0b1100), moelua.Int(0b0011), moelua.Int(0b1111)},
		{"bxor", moelua.OpBXor, moelua.Int(0b1100), moelua.Int(0b1010), moelua.Int(0b0110)},
		{"shl", moelua.OpShl, moelua.Int(3), moelua.Int(4), moelua.Int(48)},
		{"shr", moelua.OpShr, moelua.Int(48), moelua.Int(4), moelua.Int(3)},
		{"unm", moelua.OpUnm, moelua.Int(42), moelua.Nil(), moelua.Int(-42)},
		{"bnot", moelua.OpBNot, moelua.Int(0), moelua.Nil(), moelua.Int(-1)},
	}
	for _, tc := range cases {
		got, err := s.Arith(tc.op, tc.a, tc.b)
		if err != nil {
			t.Fatalf("Arith(%s) failed: %v", tc.name, err)
		}
		if !s.RawEqual(got, tc.want) || got.IsInt() != tc.want.IsInt() {
			t.Fatalf("Arith(%s) = %v (int=%v), want %v (int=%v)", tc.name, got, got.IsInt(), tc.want, tc.want.IsInt())
		}
	}

	// Metamethod dispatch for Arith, Compare, Concat, and Len (including non-int __len).
	res, err := s.DoString(`
		local mt = {
			__add = function(a, b) return a.v + b.v + 100 end,
			__unm = function(a) return -a.v * 10 end,
			__bnot = function(a) return ~a.v end,
			__eq = function(a, b) return a.v == b.v end,
			__lt = function(a, b) return a.v < b.v end,
			__le = function(a, b) return a.v <= b.v end,
			__concat = function(a, b) return tostring(a.v) .. "+" .. tostring(b.v) end,
			__len = function(a) return "len:" .. tostring(a.v) end,
		}
		return setmetatable({v = 5}, mt), setmetatable({v = 5}, mt), setmetatable({v = 9}, mt)
	`)
	if err != nil {
		t.Fatal(err)
	}
	a, a2, b := res[0], res[1], res[2]

	if sum, err := s.Arith(moelua.OpAdd, a, b); err != nil || mustInt(t, sum) != 114 {
		t.Fatalf("Arith __add = (%v, %v), want 114", sum, err)
	}
	if neg, err := s.Arith(moelua.OpUnm, a, moelua.Nil()); err != nil || mustInt(t, neg) != -50 {
		t.Fatalf("Arith __unm = (%v, %v), want -50", neg, err)
	}
	if bn, err := s.Arith(moelua.OpBNot, a, moelua.Nil()); err != nil || mustInt(t, bn) != ^int64(5) {
		t.Fatalf("Arith __bnot = (%v, %v), want %d", bn, err, ^int64(5))
	}
	if eq, err := s.Compare(moelua.OpEq, a, a2); err != nil || !eq {
		t.Fatalf("Compare(OpEq) __eq = (%v, %v), want true", eq, err)
	}
	if s.RawEqual(a, a2) {
		t.Fatalf("RawEqual must ignore __eq for distinct tables")
	}
	if lt, err := s.Compare(moelua.OpLt, a, b); err != nil || !lt {
		t.Fatalf("Compare(OpLt) = (%v, %v), want true", lt, err)
	}
	if le, err := s.Compare(moelua.OpLe, a, a2); err != nil || !le {
		t.Fatalf("Compare(OpLe) = (%v, %v), want true", le, err)
	}
	if _, err := s.Compare(moelua.OpLt, mustStrVal(t, s, "a"), moelua.Int(1)); err == nil {
		t.Fatalf("expected error comparing string < int")
	}

	// Concat: 0 args -> "", 1 arg -> unchanged, multi-arg + metamethod.
	if empty, err := s.Concat(); err != nil {
		t.Fatalf("Concat() error: %v", err)
	} else if str, ok := s.ToString(empty); !ok || str != "" {
		t.Fatalf("Concat() = (%q, %v), want empty string", str, ok)
	}
	if one, err := s.Concat(moelua.Int(7)); err != nil || !s.RawEqual(one, moelua.Int(7)) {
		t.Fatalf("Concat(7) = (%v, %v), want 7", one, err)
	}
	if joined, err := s.Concat(mustStrVal(t, s, "n="), moelua.Int(42), mustStrVal(t, s, "!")); err != nil {
		t.Fatalf("Concat multi error: %v", err)
	} else if str, _ := s.ToString(joined); str != "n=42!" {
		t.Fatalf("Concat multi = %q, want n=42!", str)
	}
	if ccMeta, err := s.Concat(a, b); err != nil {
		t.Fatalf("Concat __concat error: %v", err)
	} else if str, _ := s.ToString(ccMeta); str != "5+9" {
		t.Fatalf("Concat __concat = %q, want 5+9", str)
	}

	// Len returns raw __len result (even non-integer string).
	if lv, err := s.Len(a); err != nil {
		t.Fatalf("Len __len error: %v", err)
	} else if str, ok := s.ToString(lv); !ok || str != "len:5" {
		t.Fatalf("Len __len = (%q, %v), want len:5", str, ok)
	}
}

func TestCAPIPushFStringSpecifiers(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	tbl := mustTable(t, s, 0, 0)
	v, err := s.PushFString(
		"pct=%% s=%s f=%f I=%I d=%d c=%c U=%U U2=%U p0=%p p1=%p unk=%q",
		"hi", 2.5, int64(1<<40), -7, byte('Z'), rune('中'), rune(0x1f600), nil, tbl.Value(),
	)
	if err != nil {
		t.Fatalf("PushFString failed: %v", err)
	}
	got, ok := s.ToString(v)
	if !ok {
		t.Fatalf("expected string value")
	}
	wantPrefix := "pct=% s=hi f=2.5 I=1099511627776 d=-7 c=Z U=中 U2=😀 p0=(null) p1=0x"
	if !strings.HasPrefix(got, wantPrefix) || !strings.HasSuffix(got, " unk=%q") {
		t.Fatalf("PushFString = %q, want prefix %q and suffix %q", got, wantPrefix, " unk=%q")
	}

	if v2, err := s.PushFString("%s:%d", "ok", 9); err != nil {
		t.Fatal(err)
	} else if sv, _ := s.ToString(v2); sv != "ok:9" {
		t.Fatalf("PushFString = %q, want ok:9", sv)
	}
	sMem := moelua.New(moelua.WithMemoryLimit(4096))
	defer sMem.Close()
	if _, err := sMem.PushFString("%s", strings.Repeat("A", 16384)); !isMemErr(err) {
		t.Fatalf("expected memory error from PushFString, got %v", err)
	}
}

func TestCAPIExternalStringsLifecycleAndTemplateIsolation(t *testing.T) {
	t.Run("ShortStringInternedAndReleasedImmediately", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()

		var releases atomic.Int64
		buf := []byte("short-external-<=40-bytes")
		v, err := s.ExternalString(buf, func() { releases.Add(1) })
		if err != nil {
			t.Fatalf("ExternalString short failed: %v", err)
		}
		if releases.Load() != 1 {
			t.Fatalf("short external string must call release exactly once before return, got %d", releases.Load())
		}
		// Mutating original buffer must NOT affect the interned short string.
		buf[0] = 'X'
		if got, _ := s.ToString(v); got != "short-external-<=40-bytes" {
			t.Fatalf("interned short string was aliased: %q", got)
		}

		// Duplicate hit also calls release once.
		var dupRel atomic.Int64
		v2, err := s.ExternalStringReadOnly("short-external-<=40-bytes", func() { dupRel.Add(1) })
		if err != nil || !s.RawEqual(v, v2) || dupRel.Load() != 1 {
			t.Fatalf("duplicate short external string: err=%v eq=%v rel=%d", err, s.RawEqual(v, v2), dupRel.Load())
		}

		// OOM on short external string STILL calls release exactly once.
		sMem := moelua.New(moelua.WithMemoryLimit(1))
		defer sMem.Close()
		var oomRel atomic.Int64
		if _, err := sMem.ExternalString([]byte("brand-new-short-oom-str"), func() { oomRel.Add(1) }); !isMemErr(err) {
			t.Fatalf("expected ErrMem, got %v", err)
		}
		if oomRel.Load() != 1 {
			t.Fatalf("OOM short external string release count = %d, want 1", oomRel.Load())
		}
	})

	t.Run("LongStringZeroCopyGCCloseAndOOM", func(t *testing.T) {
		s := moelua.New()

		// 1. Long external string with release callback: alive while referenced, released once on GC.
		var gcReleases atomic.Int64
		payload := []byte(strings.Repeat("ext-zero-copy-", 8)) // 112 bytes > 40
		v, err := s.ExternalString(payload, func() { gcReleases.Add(1) })
		if err != nil {
			t.Fatalf("ExternalString long failed: %v", err)
		}
		h := s.Pin(v)
		if gcReleases.Load() != 0 {
			t.Fatalf("long external string released while pinned")
		}
		if sv, ok := s.StringView(v); !ok || sv != string(payload) {
			t.Fatalf("StringView mismatch")
		}
		if err := s.SetGlobal("ext_s", v); err != nil {
			t.Fatal(err)
		}
		res, err := s.DoString(`return #ext_s, ext_s == string.rep("ext-zero-copy-", 8), string.sub(ext_s, 1, 3)`)
		if err != nil {
			t.Fatal(err)
		}
		if mustInt(t, res[0]) != int64(len(payload)) || !isTrue(res[1]) || s.FormatValue(res[2]) != "ext" {
			t.Fatalf("Lua ops on external string failed: %v", res)
		}

		// Drop all references and collect: release must fire exactly once.
		_ = s.SetGlobal("ext_s", moelua.Nil())
		h.Release()
		s.GCCollect()
		s.GCCollect()
		if gcReleases.Load() != 1 {
			t.Fatalf("long external string release after GC = %d, want 1", gcReleases.Load())
		}

		// 2. Fixed external string (release == nil) works cleanly.
		fixed := strings.Repeat("fixed-ro-", 10)
		fv, err := s.ExternalStringReadOnly(fixed, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := s.ToString(fv); got != fixed {
			t.Fatalf("fixed external string mismatch")
		}

		// 3. Live external string with release callback is released exactly once on State.Close().
		var closeReleases atomic.Int64
		liveV, err := s.ExternalStringReadOnly(strings.Repeat("on-close-", 10), func() { closeReleases.Add(1) })
		if err != nil {
			t.Fatal(err)
		}
		_ = s.SetGlobal("live_ext", liveV)
		if closeReleases.Load() != 0 {
			t.Fatalf("released before Close")
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
		if closeReleases.Load() != 1 {
			t.Fatalf("live external string release after Close = %d, want 1", closeReleases.Load())
		}
		// Idempotent second Close must NOT double-release.
		_ = s.Close()
		if closeReleases.Load() != 1 {
			t.Fatalf("second Close double-released external string: %d", closeReleases.Load())
		}

		// 4. OOM on long external string calls release exactly once.
		sMem := moelua.New(moelua.WithMemoryLimit(4096))
		defer sMem.Close()
		var oomRel atomic.Int64
		big := bytes.Repeat([]byte{'Q'}, 32768)
		if _, err := sMem.ExternalString(big, func() { oomRel.Add(1) }); !isMemErr(err) {
			t.Fatalf("expected ErrMem on huge external string, got %v", err)
		}
		if oomRel.Load() != 1 {
			t.Fatalf("OOM long external string release count = %d, want 1", oomRel.Load())
		}
	})

	t.Run("TemplateIsolationNoDoubleRelease", func(t *testing.T) {
		var relCount atomic.Int64
		wantStr := strings.Repeat("tmpl-ext-str-", 8)
		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			v, err := s.ExternalString([]byte(wantStr), func() { relCount.Add(1) })
			if err != nil {
				return err
			}
			return s.SetGlobal("T_EXT", v)
		})
		if err != nil {
			t.Fatalf("NewTemplate with external string failed: %v", err)
		}
		// Template setup state was closed -> original release fired at most once (and must not fire per clone).
		afterBuild := relCount.Load()
		if afterBuild > 1 {
			t.Fatalf("unexpected release count after NewTemplate: %d", afterBuild)
		}

		for range 5 {
			st := tmpl.NewState()
			gv, err := st.GetGlobal("T_EXT")
			if err != nil {
				st.Close()
				t.Fatal(err)
			}
			if got, ok := st.ToString(gv); !ok || got != wantStr {
				st.Close()
				t.Fatalf("cloned T_EXT = (%q, %v), want %q", got, ok, wantStr)
			}
			_ = st.Close()
		}
		if relCount.Load() != afterBuild {
			t.Fatalf("clones triggered extra releases: before=%d after=%d", afterBuild, relCount.Load())
		}
	})
}

func TestCAPINoneSafetyAndBitwiseAndFStringRegressions(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// IsNoneOrNil (lua_isnoneornil).
	if !moelua.None().IsNoneOrNil() || !moelua.Nil().IsNoneOrNil() || moelua.Bool(false).IsNoneOrNil() {
		t.Fatalf("IsNoneOrNil contract mismatch")
	}

	// None() must never panic on metatable / table / compare / close operations and must not leak into tables.
	if s.GetMetatable(moelua.None()) != nil {
		t.Fatalf("GetMetatable(None()) must be nil")
	}
	if err := s.SetMetatable(moelua.None(), mustTable(t, s, 0, 0)); err != nil {
		t.Fatalf("SetMetatable(None()) error: %v", err)
	}
	if eq, err := s.Compare(moelua.OpEq, moelua.None(), moelua.None()); err != nil || eq {
		t.Fatalf("Compare(OpEq, None, None) = (%v, %v), want (false, nil)", eq, err)
	}
	tbl := mustTable(t, s, 0, 0)
	if err := tbl.Set(moelua.None(), moelua.Int(1)); err == nil {
		t.Fatalf("Table.Set(None(), ...) must fail")
	}
	kStr := mustStrVal(t, s, "k")
	if err := tbl.Set(kStr, moelua.None()); err != nil {
		t.Fatalf("Table.Set(k, None()) failed: %v", err)
	}
	if !tbl.Get(kStr).IsNil() {
		t.Fatalf("None() stored into table must normalize to nil")
	}
	if ref, err := tbl.Ref(moelua.None()); err != nil || ref != moelua.RefNil {
		t.Fatalf("Table.Ref(None()) = (%d, %v), want (RefNil, nil)", ref, err)
	}
	if err := s.CloseValue(moelua.None(), moelua.Nil()); err != nil {
		t.Fatalf("CloseValue(None()) failed: %v", err)
	}

	// Bitwise error priority: (1.5 & "foo") reports non-number operand before "no integer representation".
	if _, err := s.Arith(moelua.OpBAnd, moelua.Float(1.5), mustStrVal(t, s, "foo")); err == nil || !strings.Contains(err.Error(), "bitwise operation on a string") {
		t.Fatalf("Arith(OpBAnd, 1.5, 'foo') = %v, want bitwise operation on string", err)
	}

	// PushFString %f with int32 / uint16.
	v, err := s.PushFString("%f|%f", int32(42), uint16(7))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ToString(v); got != "42.0|7.0" {
		t.Fatalf("PushFString %%f int32/uint16 = %q, want '42.0|7.0'", got)
	}
}
