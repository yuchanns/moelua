package luastdlib

import (
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"testing"
)

func TestStdlibLiveEdgeBranches(t *testing.T) {
	// 1. Pack big-endian >8B negative sign-extension (pack.go) and EncodePackNum coercions/errors.
	sc12 := NewPackScanner(">i12")
	step12, ok, err := sc12.Next()
	if err != nil || !ok {
		t.Fatalf("PackScanner(>i12): ok=%v err=%v", ok, err)
	}
	tmp12, n12, err := EncodePackNum(step12, PackIntVal(-1234567890123))
	if err != nil {
		t.Fatalf("EncodePackNum(>i12): %v", err)
	}
	packed12 := string(tmp12[:n12])
	if got := hex.EncodeToString([]byte(packed12)); got != "fffffffffffffee08e04fb35" {
		t.Fatalf("EncodePackNum(>i12, -1234567890123) = %s, want ffffffffffffffe08e04fb35", got)
	}
	var unpacked []PackValue
	if _, err := UnpackEach(">i12", packed12, 1, func(v PackValue) error { unpacked = append(unpacked, v); return nil }); err != nil || len(unpacked) != 1 || unpacked[0].Int != -1234567890123 {
		t.Fatalf("UnpackEach(>i12) = (%v, %v)", unpacked, err)
	}
	scNum := NewPackScanner("=i4 f d i2 f")
	numArgs := []PackValue{
		PackFloatVal(42.0), PackIntVal(3), PackStringVal("2.5"),
		PackStringVal("20.0"), PackStringVal("0x1.8p+1"),
	}
	var coerced []byte
	for {
		step, ok, err := scNum.Next()
		if err != nil {
			t.Fatalf("PackScanner coercions: %v", err)
		}
		if !ok {
			break
		}
		tmp, n, err := EncodePackNum(step, numArgs[step.ArgIdx])
		if err != nil {
			t.Fatalf("EncodePackNum coercions[%d]: %v", step.ArgIdx, err)
		}
		coerced = append(coerced, tmp[:n]...)
	}
	unpacked = unpacked[:0]
	if _, err := UnpackEach("=i4 f d i2 f", string(coerced), 1, func(v PackValue) error { unpacked = append(unpacked, v); return nil }); err != nil ||
		len(unpacked) != 5 || unpacked[0].Int != 42 || unpacked[1].Flt != 3 || unpacked[2].Flt != 2.5 ||
		unpacked[3].Int != 20 || unpacked[4].Flt != 3 {
		t.Fatalf("UnpackEach coercions = (%v, %v)", unpacked, err)
	}
	for _, tc := range []struct {
		f    string
		arg  PackValue
		want string
	}{
		{"i4", PackFloatVal(1.5), "no integer representation"},
		{"i4", PackStringVal("1.5"), "no integer representation"},
		{"i4", PackStringVal("abc"), "number expected"},
		{"f", PackStringVal("abc"), "number expected"},
		{"d", PackStringVal("abc"), "number expected"},
	} {
		sc := NewPackScanner(tc.f)
		step, ok, err := sc.Next()
		if err != nil || !ok {
			t.Fatalf("PackScanner(%q) ok=%v err=%v", tc.f, ok, err)
		}
		if _, _, err := EncodePackNum(step, tc.arg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("EncodePackNum(%q) want err %q, got %v", tc.f, tc.want, err)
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
		emptyRepl := func() (string, error) { return "", nil }
		cfg := GSubConfig{MaxRepl: len(allBytes) + 1, MaxLen: math.MaxInt32 - 40, GetRepl: emptyRepl}
		_, nLo, _, err := GSubRun(allBytes, "%"+string(tc.cls), cfg)
		_, nHi, _, err2 := GSubRun(allBytes, "%"+string(tc.cls-32), cfg)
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

	// 4. format string-to-%d/%f coercions, ISO C99 %a rounding, %#g decimal point, and NaN sign flags.
	formatEdge := func(tmpl string, args []FormatArg) (string, error) {
		sc := NewFormatScanner(tmpl)
		var out []byte
		for {
			tok, ok := sc.Next()
			if !ok {
				return string(out), nil
			}
			switch tok.Kind {
			case FormatTokLit:
				out = append(out, tok.Lit...)
			case FormatTokPercent:
				out = append(out, '%')
			case FormatTokConv:
				conv, err := sc.ScanConv()
				if err != nil {
					return "", err
				}
				out, err = conv.AppendConv(out, args[conv.ArgIdx])
				if err != nil {
					return "", err
				}
			}
		}
	}
	strArg := func(s string) FormatArg { return FormatArg{Kind: ArgString, Str: s} }
	nan := FloatArg(math.NaN())
	gotFmt, err := formatEdge("%d|%d|%f|%f|%.1a|%.1a|%.0a|%.1a|%.1a|%#.1g|%#.3g|%#.0G|%#.0g|%+f|% f|%+a|% G|%+10f|% 10A", []FormatArg{
		strArg("123"), strArg("45.0"), strArg("8"), strArg("0x1.8p+0"),
		FloatArg(0x1.fcp+0), FloatArg(0x1.f8p+0), FloatArg(0x1.8p+0), FloatArg(0x1.08p+0), FloatArg(0x1.18p+0),
		FloatArg(1.0), FloatArg(1.0), FloatArg(1e6), FloatArg(0.0),
		nan, nan, nan, nan, nan, nan,
	})
	if err != nil {
		t.Fatalf("FormatScanner edge cases: %v", err)
	}
	wantFmt := "123|45|8.000000|1.500000|0x2.0p+0|0x2.0p+0|0x2p+0|0x1.0p+0|0x1.2p+0|1.|1.00|1.E+06|0.|+nan| nan|+nan| NAN|      +nan|       NAN"
	if gotFmt != wantFmt {
		t.Fatalf("FormatScanner edge cases:\n  got:  %q\n  want: %q", gotFmt, wantFmt)
	}
	for _, tc := range []struct {
		spec string
		arg  FormatArg
		want string
	}{
		{"%d", strArg("1.5"), "no integer representation"},
		{"%f", strArg("nope"), "number expected"},
		{"%d", NilArg(), "number expected"},
		{"%f", NilArg(), "number expected"},
	} {
		if _, err := formatEdge(tc.spec, []FormatArg{tc.arg}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("FormatScanner(%q) want err %q, got %v", tc.spec, tc.want, err)
		}
	}
}

func TestGSubRunBoundsOutput(t *testing.T) {
	limitErr := fmt.Errorf("size limit exceeded")
	onGrow := func(n, _ int) ([]byte, error) {
		if n > 2048 {
			return nil, limitErr
		}
		return nil, nil
	}
	src := strings.Repeat("x", 1000)
	if _, _, _, err := GSubRun(src, ".", GSubConfig{
		MaxRepl: len(src) + 1,
		MaxLen:  math.MaxInt32 - 40,
		OnGrow:  onGrow,
		GetRepl: func() (string, error) { return src, nil },
	}); err != limitErr {
		t.Fatalf("GSubRun(template) expected limitErr, got %v", err)
	}
	if _, _, _, err := GSubRun(src, ".", GSubConfig{
		MaxRepl: len(src) + 1,
		MaxLen:  math.MaxInt32 - 40,
		OnGrow:  onGrow,
		Lookup:  func(CaptureVal) (string, bool, error) { return src, true, nil },
	}); err != limitErr {
		t.Fatalf("GSubRun(callback) expected limitErr, got %v", err)
	}
}

func TestPackNULTerminationAndSizeLimit(t *testing.T) {
	sc := NewPackScanner("B\x00B")
	step, ok, err := sc.Next()
	if err != nil || !ok || step.Opt != PackOptUint || step.Size != 1 {
		t.Fatalf("PackScanner NUL termination first step = (%+v, %v, %v)", step, ok, err)
	}
	if _, more, err := sc.Next(); err != nil || more {
		t.Fatalf("PackScanner NUL termination should stop after NUL: more=%v err=%v", more, err)
	}
	sz, err := PackSize("B\x00B")
	if err != nil || sz != 1 {
		t.Fatalf("PackSize NUL termination = (%d, %v), want 1", sz, err)
	}
	var vals []PackValue
	nextPos, err := UnpackEach("B\x00B", "\x2a\x63", 1, func(v PackValue) error {
		vals = append(vals, v)
		return nil
	})
	if err != nil || len(vals) != 1 || vals[0].Int != 42 || nextPos != 2 {
		t.Fatalf("UnpackEach NUL termination = (%v, %d, %v)", vals, nextPos, err)
	}
}
