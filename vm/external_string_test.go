package vm

import (
	"strings"
	"testing"
)

func TestExternalStringVMInvariants(t *testing.T) {
	s := NewTestState()
	defer s.Close()
	if err := s.CollectFull(); err != nil {
		t.Fatal(err)
	}
	baseExtra := s.extraMemBytes

	// 1. External strings use gcKindLongStr, report IsExternal(), keep inlineStr() empty while
	// StringData exposes bytes, and match hashStr across frozen template & dynamic strings.
	for _, sample := range []string{"", "tostring", "__mode", strings.Repeat("c", 40), strings.Repeat("d", 41)} {
		reg, err := s.InternKey(sample)
		if err != nil {
			t.Fatal(err)
		}
		ext, err := s.NewExternalString([]byte(sample), nil)
		if err != nil {
			t.Fatal(err)
		}
		if ext.IsShort() || !ext.IsExternal() || s.StringData(ext) != sample || ext.inlineStr() != "" {
			t.Fatalf("len=%d: short=%v ext=%v data=%q str=%q", len(sample), ext.IsShort(), ext.IsExternal(), s.StringData(ext), ext.inlineStr())
		}
		if got, want := s.hashStr(ext), s.hashStr(reg); got != want {
			t.Fatalf("len=%d: hashStr(ext)=%#x != hashStr(reg)=%#x", len(sample), got, want)
		}
	}

	// 2. extraMemBytes bills only the GoRefs wrapper (0 for empty unowned) and returns to baseline.
	if err := s.CollectFull(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewExternalString(nil, nil); err != nil || s.extraMemBytes != baseExtra {
		t.Fatalf("empty unowned: err=%v extra=%d want=%d", err, s.extraMemBytes, baseExtra)
	}
	if _, err := s.NewExternalString(make([]byte, 256<<10), func([]byte) {}); err != nil || s.extraMemBytes != baseExtra+externalStringGoBytes {
		t.Fatalf("big external: err=%v extra=%d want=%d", err, s.extraMemBytes, baseExtra+externalStringGoBytes)
	}
	if err := s.CollectFull(); err != nil || s.extraMemBytes != baseExtra {
		t.Fatalf("extraMemBytes leaked: err=%v extra=%d want=%d", err, s.extraMemBytes, baseExtra)
	}

	// 3. Table key normalization (ltable.c:1171-1178 / lstring.c:344): lookup of an absent
	// short external key does not intern; writing nil/non-nil interns short external keys
	// before nil-skip/insertion; long external keys stay external.
	tbl, err := s.NewTable(0, 4)
	if err != nil {
		t.Fatal(err)
	}
	const absentKey = "never_interned_ext_del_key"
	extAbsent, err := s.NewExternalString([]byte(absentKey), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !tbl.RawGetStr(s, extAbsent).IsNil() {
		t.Fatalf("expected nil lookup for absent key")
	}
	if _, ok := s.LookupString(absentKey); ok {
		t.Fatalf("looking up absent short external key interned %q", absentKey)
	}
	if err := tbl.RawSetStr(s, extAbsent, NilValue()); err != nil {
		t.Fatal(err)
	}
	if ls, ok := s.LookupString(absentKey); !ok || !ls.IsShort() || ls.IsExternal() {
		t.Fatalf("writing nil to absent short external key did not intern %q (ok=%v)", absentKey, ok)
	}
	if k0, _, err := tbl.Next(s, NilValue()); err != nil || !k0.IsNil() {
		t.Fatalf("writing nil inserted absent key into table: k=%v err=%v", k0, err)
	}
	extShort, err := s.NewExternalString([]byte("short_ext_tbl_key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tbl.RawSetStr(s, extShort, IntValue(7)); err != nil {
		t.Fatal(err)
	}
	if k1, v1, err := tbl.Next(s, NilValue()); err != nil || !k1.IsString() || v1.Int() != 7 || !s.AsString(k1).IsShort() || s.AsString(k1).IsExternal() {
		t.Fatalf("short key normalization failed: k=%v v=%v err=%v", k1, v1, err)
	}
	tbl2, err := s.NewTable(0, 4)
	if err != nil {
		t.Fatal(err)
	}
	extLong, err := s.NewExternalString([]byte(strings.Repeat("L", 64)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tbl2.RawSetStr(s, extLong, IntValue(9)); err != nil {
		t.Fatal(err)
	}
	if k2, v2, err := tbl2.Next(s, NilValue()); err != nil || !k2.IsString() || v2.Int() != 9 || s.AsString(k2).IsShort() || !s.AsString(k2).IsExternal() {
		t.Fatalf("long key preservation failed: k=%v v=%v err=%v", k2, v2, err)
	}

	// 4. ToStringValue and Unprotected().ToStringValue return owned copies detached from external buffers.
	ext, err := s.NewExternalString([]byte("blue"), func(b []byte) { copy(b, "red!") })
	if err != nil {
		t.Fatal(err)
	}
	got1, err := s.ToStringValue(StringValue(ext))
	if err != nil {
		t.Fatal(err)
	}
	got2, err := s.Unprotected().ToStringValue(StringValue(ext))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CollectFull(); err != nil {
		t.Fatal(err)
	}
	if got1 != "blue" || got2 != "blue" {
		t.Fatalf("ToStringValue aliased released external buffer: got1=%q got2=%q", got1, got2)
	}
}
