package luastdlib

import (
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"testing"
)

func TestStdlibLiveEdgeBranches(t *testing.T) {
	// 1. Pack big-endian >8B negative sign-extension (pack.go:241) and packArgTo* coercions/errors.
	packed12, err := PackWithLimits(">i12", nil, PackIntVal(-1234567890123))
	if err != nil {
		t.Fatalf("PackWithLimits(>i12): %v", err)
	}
	if got := hex.EncodeToString([]byte(packed12)); got != "fffffffffffffee08e04fb35" {
		t.Fatalf("PackWithLimits(>i12, -1234567890123) = %s, want ffffffffffffffe08e04fb35", got)
	}
	var unpacked []PackValue
	if _, err := UnpackEach(">i12", packed12, 1, func(v PackValue) error { unpacked = append(unpacked, v); return nil }); err != nil || len(unpacked) != 1 || unpacked[0].Int != -1234567890123 {
		t.Fatalf("UnpackEach(>i12) = (%v, %v)", unpacked, err)
	}
	coerced, err := PackWithLimits("=i4 f d c5 z i2 f", nil,
		PackFloatVal(42.0), PackIntVal(3), PackStringVal("2.5"),
		PackIntVal(12345), PackFloatVal(1.5), PackStringVal("20.0"), PackStringVal("0x1.8p+1"))
	if err != nil {
		t.Fatalf("PackWithLimits coercions: %v", err)
	}
	unpacked = unpacked[:0]
	if _, err := UnpackEach("=i4 f d c5 z i2 f", coerced, 1, func(v PackValue) error { unpacked = append(unpacked, v); return nil }); err != nil ||
		len(unpacked) != 7 || unpacked[0].Int != 42 || unpacked[1].Flt != 3 || unpacked[2].Flt != 2.5 ||
		unpacked[3].Str != "12345" || unpacked[4].Str != "1.5" || unpacked[5].Int != 20 || unpacked[6].Flt != 3 {
		t.Fatalf("UnpackEach coercions = (%v, %v)", unpacked, err)
	}
	for _, tc := range []struct {
		f    string
		args []PackValue
		want string
	}{
		{"i4", nil, "value expected"},
		{"i4", []PackValue{PackFloatVal(1.5)}, "no integer representation"},
		{"i4", []PackValue{PackStringVal("1.5")}, "no integer representation"},
		{"i4", []PackValue{PackStringVal("abc")}, "number expected"},
		{"f", []PackValue{PackStringVal("abc")}, "number expected"},
		{"d", []PackValue{PackStringVal("abc")}, "number expected"},
	} {
		if _, err := PackWithLimits(tc.f, nil, tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("PackWithLimits(%q) want err %q, got %v", tc.f, tc.want, err)
		}
	}

	// 2. Pattern matching >32 captures error, position backref non-match (CAP_POSITION cast to size_t in PUC-Rio), and 256-byte ctype class complements.
	if _, _, err := Match("a", strings.Repeat("(", MaxCaptures+1)+"a"+strings.Repeat(")", MaxCaptures+1), 1); err == nil || !strings.Contains(err.Error(), "too many captures") {
		t.Fatalf("Match >MaxCaptures err = %v", err)
	}
	if _, ok, err := Match("a", "()%1", 1); err != nil || ok {
		t.Fatalf("Match position backref = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	var allBytesBuf [256]byte
	for i := range allBytesBuf {
		allBytesBuf[i] = byte(i)
	}
	allBytes := string(allBytesBuf[:])
	for _, tc := range []struct {
		cls   byte
		count int
	}{
		{'a', 52}, {'c', 33}, {'d', 10}, {'g', 94}, {'l', 26}, {'p', 32},
		{'s', 6}, {'u', 26}, {'w', 62}, {'x', 22}, {'z', 1},
	} {
		_, nLo, err := GSubStringWithLimits(allBytes, "%"+string(tc.cls), "", -1, nil)
		_, nHi, err2 := GSubStringWithLimits(allBytes, "%"+string(tc.cls-32), "", -1, nil)
		if err != nil || err2 != nil || nLo != tc.count || nLo+nHi != 256 {
			t.Fatalf("ctype %%%c/%%%c counts = (%d, %d) errs=(%v, %v), want (%d, %d)",
				tc.cls, tc.cls-32, nLo, nHi, err, err2, tc.count, 256-tc.count)
		}
	}

	// 3. numstr invalid base, hex-float subnormal/carry-to-Inf rounding, and Go strconv traps.
	if _, ok := StrToIntBase("10", 1); ok {
		t.Fatalf("StrToIntBase base 1 should fail")
	}
	if _, ok := StrToIntBase("10", 37); ok {
		t.Fatalf("StrToIntBase base 37 should fail")
	}
	if _, f, isInt, ok := StrToNum("0x1.0000000000001p-1075"); !ok || isInt || f != math.SmallestNonzeroFloat64 {
		t.Fatalf("subnormal ties-up = (%v, %v, %v)", f, isInt, ok)
	}
	if _, f, isInt, ok := StrToNum("0x1p-1075"); !ok || isInt || f != 0 || math.Signbit(f) {
		t.Fatalf("subnormal ties-to-even zero = (%v, %v, %v)", f, isInt, ok)
	}
	if _, f, isInt, ok := StrToNum("0x1.fffffffffffff8p+1023"); !ok || isInt || !math.IsInf(f, 1) {
		t.Fatalf("hex carry-to-Inf = (%v, %v, %v)", f, isInt, ok)
	}
	for _, bad := range []string{"1_000", "0x1_0p0", "+inf", "-inf", "infinity", "-nan", "0x.p1"} {
		if _, _, _, ok := StrToNum(bad); ok {
			t.Fatalf("StrToNum(%q) unexpectedly succeeded", bad)
		}
	}

	// 4. format string-to-%d/%f coercions, ISO C99 round-to-nearest-even %a carry, and %#g decimal point.
	gotFmt, err := FormatWithLimits("%d|%d|%f|%f|%.1a|%.1a|%.0a|%.1a|%.1a|%#.1g|%#.3g|%#.0G|%#.0g", []FormatArg{
		StringArg("123"), StringArg("45.0"), StringArg("8"), StringArg("0x1.8p+0"),
		FloatArg(0x1.fcp+0), FloatArg(0x1.f8p+0), FloatArg(0x1.8p+0), FloatArg(0x1.08p+0), FloatArg(0x1.18p+0),
		FloatArg(1.0), FloatArg(1.0), FloatArg(1e6), FloatArg(0.0),
	}, nil)
	if err != nil {
		t.Fatalf("FormatWithLimits edge cases: %v", err)
	}
	wantFmt := "123|45|8.000000|1.500000|0x2.0p+0|0x2.0p+0|0x2p+0|0x1.0p+0|0x1.2p+0|1.|1.00|1.E+06|0."
	if gotFmt != wantFmt {
		t.Fatalf("FormatWithLimits edge cases:\n  got:  %q\n  want: %q", gotFmt, wantFmt)
	}
	for _, tc := range []struct {
		spec string
		arg  FormatArg
		want string
	}{
		{"%d", StringArg("1.5"), "no integer representation"},
		{"%f", StringArg("nope"), "number expected"},
		{"%d", NilArg(), "number expected"},
		{"%f", NilArg(), "number expected"},
	} {
		if _, err := FormatWithLimits(tc.spec, []FormatArg{tc.arg}, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("FormatWithLimits(%q) want err %q, got %v", tc.spec, tc.want, err)
		}
	}
}

func TestFormatNaNSignFlags(t *testing.T) {
	nan := math.NaN()
	got, err := Format("%+f|% f|%+a|% G|%+10f|% 10A", []FormatArg{
		FloatArg(nan), FloatArg(nan), FloatArg(nan), FloatArg(nan), FloatArg(nan), FloatArg(nan),
	})
	if err != nil {
		t.Fatalf("Format NaN sign flags err: %v", err)
	}
	want := "+nan| nan|+nan| NAN|      +nan|       NAN"
	if got != want {
		t.Fatalf("Format NaN sign flags:\n  got:  %q\n  want: %q", got, want)
	}
}

func TestGSubWithLimitsBoundsOutput(t *testing.T) {
	limitErr := fmt.Errorf("size limit exceeded")
	checkSize := func(n int64) error {
		if n > 2048 {
			return limitErr
		}
		return nil
	}
	src := strings.Repeat("x", 1000)
	if _, _, err := GSubStringWithLimits(src, ".", src, -1, checkSize); err != limitErr {
		t.Fatalf("GSubStringWithLimits expected limitErr, got %v", err)
	}
	if _, _, err := GSubTableWithLimits(src, ".", func(CaptureVal) (string, bool, error) {
		return src, true, nil
	}, -1, checkSize); err != limitErr {
		t.Fatalf("GSubTableWithLimits expected limitErr, got %v", err)
	}
	if _, _, err := GSubWithLimits(src, ".", func([]CaptureVal) (string, bool, error) {
		return src, true, nil
	}, -1, checkSize); err != limitErr {
		t.Fatalf("GSubWithLimits expected limitErr, got %v", err)
	}
}

func TestFormatLazyToString(t *testing.T) {
	called := 0
	arg := FormatArg{
		Kind: ArgPointer,
		Ptr:  0x1234,
		ToString: func() (string, error) {
			called++
			return "custom", nil
		},
	}
	if got, err := Format("plain", []FormatArg{arg}); err != nil || got != "plain" || called != 0 {
		t.Fatalf("plain format invoked ToString: got=%q err=%v called=%d", got, err, called)
	}
	if got, err := Format("%p", []FormatArg{arg}); err != nil || got != "0x1234" || called != 0 {
		t.Fatalf("%%p format invoked ToString: got=%q err=%v called=%d", got, err, called)
	}
	if got, err := Format("%s", []FormatArg{arg}); err != nil || got != "custom" || called != 1 {
		t.Fatalf("%%s format failed lazy ToString: got=%q err=%v called=%d", got, err, called)
	}
}

func TestPackNULTerminationAndSizeLimit(t *testing.T) {
	packed, err := Pack("B\x00B", PackIntVal(42), PackIntVal(99))
	if err != nil || packed != "\x2a" {
		t.Fatalf("Pack NUL termination = (%x, %v), want 2a", packed, err)
	}
	sz, err := PackSize("B\x00B")
	if err != nil || sz != 1 {
		t.Fatalf("PackSize NUL termination = (%d, %v), want 1", sz, err)
	}
	vals, nextPos, err := Unpack("B\x00B", "\x2a\x63", 1)
	if err != nil || len(vals) != 1 || vals[0].Int != 42 || nextPos != 2 {
		t.Fatalf("Unpack NUL termination = (%v, %d, %v)", vals, nextPos, err)
	}

	limitErr := fmt.Errorf("pack limit exceeded")
	if _, err := PackWithLimits("c1073741824", func(n int64) error {
		if n > 4096 {
			return limitErr
		}
		return nil
	}, PackStringVal("")); err != limitErr {
		t.Fatalf("PackWithLimits huge c-format expected limitErr, got %v", err)
	}
}
