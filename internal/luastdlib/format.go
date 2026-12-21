package luastdlib

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"strconv"
	"strings"
)

const (
	fmtFlagsF = "-+#0 "
	fmtFlagsX = "-#0"
	fmtFlagsI = "-+0 "
	fmtFlagsU = "-0"
	fmtFlagsC = "-"

	fmtScanChars = "-+#0 123456789."
	maxFormatLen = 32
)

// FormatArgKind identifies the Lua type of an argument passed to Format.
type FormatArgKind uint8

const (
	ArgNil FormatArgKind = iota
	ArgBool
	ArgInt
	ArgFloat
	ArgString
	ArgPointer
)

// FormatArg represents a typed Lua value for Format.
type FormatArg struct {
	Kind FormatArgKind
	Bool bool
	Int  int64
	Flt  float64
	Str  string
	Ptr  uintptr // 0 represents NULL ("(null)")
}

// Convenience constructors for FormatArg.
func NilArg() FormatArg            { return FormatArg{Kind: ArgNil} }
func BoolArg(b bool) FormatArg     { return FormatArg{Kind: ArgBool, Bool: b} }
func IntArg(v int64) FormatArg     { return FormatArg{Kind: ArgInt, Int: v} }
func FloatArg(v float64) FormatArg { return FormatArg{Kind: ArgFloat, Flt: v} }

type parsedFormat struct {
	flagMinus bool
	flagPlus  bool
	flagHash  bool
	flagZero  bool
	flagSpace bool
	width     int
	hasPrec   bool
	prec      int
	spec      byte
}

func get2Digits(s string, pos int) (int, int) {
	val := 0
	if pos < len(s) && isDigit(s[pos]) {
		val = int(s[pos] - '0')
		pos++
		if pos < len(s) && isDigit(s[pos]) {
			val = val*10 + int(s[pos]-'0')
			pos++
		}
	}
	return val, pos
}

func checkAndParseFormat(form string, allowedFlags string, allowPrec bool) (parsedFormat, error) {
	var pf parsedFormat
	i := 1 // skip '%'
	for i < len(form) && strings.IndexByte(allowedFlags, form[i]) >= 0 {
		switch form[i] {
		case '-':
			pf.flagMinus = true
		case '+':
			pf.flagPlus = true
		case '#':
			pf.flagHash = true
		case '0':
			pf.flagZero = true
		case ' ':
			pf.flagSpace = true
		}
		i++
	}
	if i < len(form) && form[i] != '0' {
		pf.width, i = get2Digits(form, i)
		if i < len(form) && form[i] == '.' && allowPrec {
			pf.hasPrec = true
			i++
			pf.prec, i = get2Digits(form, i)
		}
	}
	if i >= len(form) || !isAlpha(form[i]) || i != len(form)-1 {
		return pf, fmt.Errorf("invalid conversion specification: '%s'", form)
	}
	pf.spec = form[i]
	return pf, nil
}

func scanFormatSpec(fmtStr string, start int) (form string, nextPos int, err error) {
	// start points right after '%'
	p := start
	for p < len(fmtStr) && strings.IndexByte(fmtScanChars, fmtStr[p]) >= 0 {
		p++
	}
	// include the conversion specifier character (if present)
	if p < len(fmtStr) {
		p++
	} else {
		specLen := (p - start) + 1
		if specLen >= maxFormatLen-10 {
			return "", p, errors.New("invalid format (too long)")
		}
		return fmtStr[start-1 : p], p, nil
	}
	specLen := p - start
	if specLen >= maxFormatLen-10 {
		return "", p, errors.New("invalid format (too long)")
	}
	return fmtStr[start-1 : p], p, nil
}

func formatArgToInt(arg FormatArg, argIdx int) (int64, error) {
	switch arg.Kind {
	case ArgInt:
		return arg.Int, nil
	case ArgFloat:
		if i, ok := floatToInt(arg.Flt); ok {
			return i, nil
		}
		return 0, fmt.Errorf("bad argument #%d to 'format' (number has no integer representation)", argIdx)
	case ArgString:
		if i, ok := StrToInt(arg.Str); ok {
			return i, nil
		}
		if f, ok := StrToFloat(arg.Str); ok {
			if i, ok := floatToInt(f); ok {
				return i, nil
			}
			return 0, fmt.Errorf("bad argument #%d to 'format' (number has no integer representation)", argIdx)
		}
		return 0, fmt.Errorf("bad argument #%d to 'format' (number expected)", argIdx)
	default:
		return 0, fmt.Errorf("bad argument #%d to 'format' (number expected)", argIdx)
	}
}

func formatArgToFloat(arg FormatArg, argIdx int) (float64, error) {
	switch arg.Kind {
	case ArgFloat:
		return arg.Flt, nil
	case ArgInt:
		return float64(arg.Int), nil
	case ArgString:
		if i, f, isInt, ok := StrToNum(arg.Str); ok {
			if isInt {
				return float64(i), nil
			}
			return f, nil
		}
		return 0, fmt.Errorf("bad argument #%d to 'format' (number expected)", argIdx)
	default:
		return 0, fmt.Errorf("bad argument #%d to 'format' (number expected)", argIdx)
	}
}

func writePadded(b *strings.Builder, prefix, body string, width int, flagMinus, flagZero bool) {
	total := len(prefix) + len(body)
	pad := width - total
	if pad <= 0 {
		b.WriteString(prefix)
		b.WriteString(body)
		return
	}
	if flagMinus {
		b.WriteString(prefix)
		b.WriteString(body)
		for i := 0; i < pad; i++ {
			b.WriteByte(' ')
		}
		return
	}
	if flagZero {
		b.WriteString(prefix)
		for i := 0; i < pad; i++ {
			b.WriteByte('0')
		}
		b.WriteString(body)
		return
	}
	for i := 0; i < pad; i++ {
		b.WriteByte(' ')
	}
	b.WriteString(prefix)
	b.WriteString(body)
}

func formatSpecialFloat(b *strings.Builder, pf parsedFormat, f float64, upper bool) {
	var body string
	if math.IsNaN(f) {
		var prefix string
		if pf.flagPlus {
			prefix = "+"
		} else if pf.flagSpace {
			prefix = " "
		}
		if upper {
			body = "NAN"
		} else {
			body = "nan"
		}
		writePadded(b, prefix, body, pf.width, pf.flagMinus, false)
		return
	}
	var prefix string
	if math.Signbit(f) {
		prefix = "-"
	} else if pf.flagPlus {
		prefix = "+"
	} else if pf.flagSpace {
		prefix = " "
	}
	if upper {
		body = "INF"
	} else {
		body = "inf"
	}
	// ISO C99: inf/nan are never zero-padded.
	writePadded(b, prefix, body, pf.width, pf.flagMinus, false)
}

func formatHexFloat(b *strings.Builder, pf parsedFormat, f float64) {
	upper := pf.spec == 'A'
	if math.IsNaN(f) || math.IsInf(f, 0) {
		formatSpecialFloat(b, pf, f, upper)
		return
	}

	hexDigits := "0123456789abcdef"
	hexPrefix := "0x"
	expChar := byte('p')
	if upper {
		hexDigits = "0123456789ABCDEF"
		hexPrefix = "0X"
		expChar = 'P'
	}

	var sign string
	if math.Signbit(f) {
		sign = "-"
	} else if pf.flagPlus {
		sign = "+"
	} else if pf.flagSpace {
		sign = " "
	}
	prefix := sign + hexPrefix

	fbits := math.Float64bits(f) &^ (1 << 63)
	var body strings.Builder

	if fbits == 0 {
		body.WriteByte('0')
		if pf.hasPrec && pf.prec > 0 {
			body.WriteByte('.')
			for i := 0; i < pf.prec; i++ {
				body.WriteByte('0')
			}
		} else if pf.flagHash {
			body.WriteByte('.')
		}
		body.WriteByte(expChar)
		body.WriteString("+0")
		writePadded(b, prefix, body.String(), pf.width, pf.flagMinus, pf.flagZero && !pf.flagMinus)
		return
	}

	rawExp := int(fbits >> 52)
	rawFrac := fbits & ((1 << 52) - 1)
	var exp int
	var frac52 uint64
	if rawExp == 0 {
		// Subnormal: normalize leading 1 to bit 52 (per ISO C99 §7.21.6.1 ¶8, leading digit
		// for subnormals is implementation-defined; normalizing matches macOS/BSD C Lua 5.5.1
		// and Go's strconv.FormatFloat(..., 'x')).
		shift := bits.LeadingZeros64(rawFrac) - 11
		mant := rawFrac << shift
		exp = -1022 - shift
		frac52 = mant & ((1 << 52) - 1)
	} else {
		exp = rawExp - 1023
		frac52 = rawFrac
	}

	lead := byte(1)
	var nibbles [13]byte
	for k := 0; k < 13; k++ {
		nibbles[k] = byte((frac52 >> (48 - 4*k)) & 0xF)
	}

	var fracLen int
	var extraZeros int
	if !pf.hasPrec {
		fracLen = 13
		for fracLen > 0 && nibbles[fracLen-1] == 0 {
			fracLen--
		}
	} else if pf.prec >= 13 {
		fracLen = 13
		extraZeros = pf.prec - 13
	} else {
		fracLen = pf.prec
		remBits := uint(52 - 4*pf.prec)
		rem := frac52 & ((uint64(1) << remBits) - 1)
		half := uint64(1) << (remBits - 1)
		var lsb byte
		if pf.prec == 0 {
			lsb = lead & 1
		} else {
			lsb = nibbles[pf.prec-1] & 1
		}
		if rem > half || (rem == half && lsb != 0) {
			carry := byte(1)
			for k := pf.prec - 1; k >= 0 && carry > 0; k-- {
				v := nibbles[k] + carry
				if v >= 16 {
					nibbles[k] = 0
					carry = 1
				} else {
					nibbles[k] = v
					carry = 0
				}
			}
			if carry > 0 {
				lead++
			}
		}
	}

	body.WriteByte(hexDigits[lead])
	if fracLen > 0 || extraZeros > 0 || pf.flagHash {
		body.WriteByte('.')
		for k := 0; k < fracLen; k++ {
			body.WriteByte(hexDigits[nibbles[k]])
		}
		for k := 0; k < extraZeros; k++ {
			body.WriteByte('0')
		}
	}
	body.WriteByte(expChar)
	if exp >= 0 {
		body.WriteByte('+')
		body.WriteString(strconv.Itoa(exp))
	} else {
		body.WriteString(strconv.Itoa(exp))
	}

	writePadded(b, prefix, body.String(), pf.width, pf.flagMinus, pf.flagZero && !pf.flagMinus)
}

func formatDecFloat(b *strings.Builder, pf parsedFormat, f float64) {
	upper := pf.spec == 'E' || pf.spec == 'G'
	if math.IsNaN(f) || math.IsInf(f, 0) {
		formatSpecialFloat(b, pf, f, upper)
		return
	}

	var prefix string
	if math.Signbit(f) {
		prefix = "-"
		f = math.Copysign(f, 1)
	} else if pf.flagPlus {
		prefix = "+"
	} else if pf.flagSpace {
		prefix = " "
	}

	prec := 6
	if pf.hasPrec {
		prec = pf.prec
	}

	var body string
	switch pf.spec {
	case 'f':
		body = strconv.FormatFloat(f, 'f', prec, 64)
		if pf.flagHash && prec == 0 {
			body += "."
		}
	case 'e', 'E':
		body = strconv.FormatFloat(f, pf.spec, prec, 64)
		if pf.flagHash && prec == 0 {
			if idx := strings.IndexByte(body, pf.spec); idx >= 0 {
				body = body[:idx] + "." + body[idx:]
			}
		}
	case 'g', 'G':
		if prec == 0 {
			prec = 1
		}
		if !pf.flagHash {
			body = strconv.FormatFloat(f, pf.spec, prec, 64)
		} else {
			// Alternate form for %#g / %#G: keep trailing zeros and decimal point.
			eChar := byte('e')
			if pf.spec == 'G' {
				eChar = 'E'
			}
			// Format in %e with prec-1 fractional digits to determine rounded exponent.
			eForm := strconv.FormatFloat(f, eChar, prec-1, 64)
			eIdx := strings.IndexByte(eForm, eChar)
			expVal, _ := strconv.Atoi(eForm[eIdx+1:])
			if expVal < -4 || expVal >= prec {
				if prec == 1 {
					body = eForm[:eIdx] + "." + eForm[eIdx:]
				} else {
					body = eForm
				}
			} else {
				fPrec := prec - 1 - expVal
				body = strconv.FormatFloat(f, 'f', fPrec, 64)
				if fPrec == 0 {
					body += "."
				}
			}
		}
	}

	writePadded(b, prefix, body, pf.width, pf.flagMinus, pf.flagZero && !pf.flagMinus)
}

// ScanQuotedRun returns the length of the next contiguous run in s[pos:] that
// requires no %q escaping, or 0 if s[pos] must be escaped.
func ScanQuotedRun(s string, pos int) int {
	i := pos
	for i < len(s) {
		c := s[i]
		if c == '"' || c == '\\' || c == '\n' || isCntrl(c) {
			break
		}
		i++
	}
	return i - pos
}

// AppendQuotedEscape appends the Lua 5.5.1 %q escape sequence for s[pos] into dst
// (2..4 bytes, zero heap allocation when dst has capacity).
func AppendQuotedEscape(dst []byte, s string, pos int) []byte {
	c := s[pos]
	if c == '"' || c == '\\' || c == '\n' {
		return append(dst, '\\', c)
	}
	dst = append(dst, '\\')
	if (pos+1 < len(s) && isDigit(s[pos+1])) || c >= 100 {
		return append(dst, '0'+c/100, '0'+(c/10)%10, '0'+c%10)
	}
	if c >= 10 {
		return append(dst, '0'+c/10, '0'+c%10)
	}
	return append(dst, '0'+c)
}

func appendLiteralNonString(dst []byte, arg FormatArg, argIdx int) ([]byte, error) {
	switch arg.Kind {
	case ArgInt:
		if arg.Int == math.MinInt64 {
			return append(dst, "0x8000000000000000"...), nil
		}
		return strconv.AppendInt(dst, arg.Int, 10), nil
	case ArgFloat:
		f := arg.Flt
		switch {
		case math.IsInf(f, 1):
			return append(dst, "1e9999"...), nil
		case math.IsInf(f, -1):
			return append(dst, "-1e9999"...), nil
		case math.IsNaN(f):
			return append(dst, "(0/0)"...), nil
		default:
			var b strings.Builder
			formatHexFloat(&b, parsedFormat{spec: 'a'}, f)
			return append(dst, b.String()...), nil
		}
	case ArgBool:
		if arg.Bool {
			return append(dst, "true"...), nil
		}
		return append(dst, "false"...), nil
	case ArgNil:
		return append(dst, "nil"...), nil
	default:
		return dst, fmt.Errorf("bad argument #%d to 'format' (value has no literal form)", argIdx)
	}
}

func appendPadded(dst []byte, prefix string, body []byte, width int, flagMinus, flagZero bool) []byte {
	pad := width - (len(prefix) + len(body))
	if pad <= 0 {
		dst = append(dst, prefix...)
		return append(dst, body...)
	}
	if flagMinus {
		dst = append(dst, prefix...)
		dst = append(dst, body...)
		for range pad {
			dst = append(dst, ' ')
		}
		return dst
	}
	if flagZero {
		dst = append(dst, prefix...)
		for range pad {
			dst = append(dst, '0')
		}
		return append(dst, body...)
	}
	for range pad {
		dst = append(dst, ' ')
	}
	dst = append(dst, prefix...)
	return append(dst, body...)
}

func appendPaddedStr(dst []byte, prefix, body string, width int, flagMinus, flagZero bool) []byte {
	pad := width - (len(prefix) + len(body))
	if pad <= 0 {
		dst = append(dst, prefix...)
		return append(dst, body...)
	}
	if flagMinus {
		dst = append(dst, prefix...)
		dst = append(dst, body...)
		for range pad {
			dst = append(dst, ' ')
		}
		return dst
	}
	if flagZero {
		dst = append(dst, prefix...)
		for range pad {
			dst = append(dst, '0')
		}
		return append(dst, body...)
	}
	for range pad {
		dst = append(dst, ' ')
	}
	dst = append(dst, prefix...)
	return append(dst, body...)
}

func appendInteger(dst []byte, pf parsedFormat, n int64) []byte {
	var prefix string
	var mag uint64
	var digitBuf [64]byte
	var digits []byte

	switch pf.spec {
	case 'd', 'i':
		if n < 0 {
			prefix = "-"
			mag = uint64(-n)
		} else {
			if pf.flagPlus {
				prefix = "+"
			} else if pf.flagSpace {
				prefix = " "
			}
			mag = uint64(n)
		}
		if !(mag == 0 && pf.hasPrec && pf.prec == 0) {
			digits = strconv.AppendUint(digitBuf[:0], mag, 10)
		}
	case 'u':
		mag = uint64(n)
		if !(mag == 0 && pf.hasPrec && pf.prec == 0) {
			digits = strconv.AppendUint(digitBuf[:0], mag, 10)
		}
	case 'o':
		mag = uint64(n)
		if !(mag == 0 && pf.hasPrec && pf.prec == 0) {
			digits = strconv.AppendUint(digitBuf[:0], mag, 8)
		}
	case 'x', 'X':
		mag = uint64(n)
		if !(mag == 0 && pf.hasPrec && pf.prec == 0) {
			digits = strconv.AppendUint(digitBuf[:0], mag, 16)
			if pf.spec == 'X' {
				for i, c := range digits {
					if c >= 'a' && c <= 'f' {
						digits[i] = c - ('a' - 'A')
					}
				}
			}
		}
		if pf.flagHash && mag != 0 {
			if pf.spec == 'X' {
				prefix = "0X"
			} else {
				prefix = "0x"
			}
		}
	}

	needZeros := 0
	if pf.hasPrec && len(digits) < pf.prec {
		needZeros = pf.prec - len(digits)
	}
	// ISO C99: for %#o, increase precision if and only if necessary to force first digit to '0'.
	if pf.spec == 'o' && pf.flagHash && needZeros == 0 && (len(digits) == 0 || digits[0] != '0') {
		needZeros = 1
	}

	// ISO C99: '0' flag is ignored for integer conversions if precision is given.
	zeroPad := pf.flagZero && !pf.flagMinus && !pf.hasPrec
	if needZeros == 0 {
		return appendPadded(dst, prefix, digits, pf.width, pf.flagMinus, zeroPad)
	}
	totalLen := len(prefix) + needZeros + len(digits)
	pad := pf.width - totalLen
	if pad > 0 && !pf.flagMinus {
		for range pad {
			dst = append(dst, ' ')
		}
	}
	dst = append(dst, prefix...)
	for range needZeros {
		dst = append(dst, '0')
	}
	dst = append(dst, digits...)
	if pad > 0 && pf.flagMinus {
		for range pad {
			dst = append(dst, ' ')
		}
	}
	return dst
}

// Format implements Lua 5.5.1 string.format(fmtStr, args...).
const (
	// FormatMaxItem mirrors PUC-Rio lstrlib.c:1099 (MAX_ITEM = 120), reserved on
	// luaL_Buffer before consuming each format conversion argument.
	FormatMaxItem = 120
	// FormatMaxItemF mirrors PUC-Rio lstrlib.c:1088 (MAX_ITEMF = 110 + DBL_MAX_10_EXP).
	FormatMaxItemF = 110 + 308
)

// FormatTokenKind classifies a step produced by FormatScanner.
type FormatTokenKind uint8

const (
	FormatTokLit FormatTokenKind = iota
	FormatTokPercent
	FormatTokConv
)

// FormatToken describes the next piece of a Lua format string.
type FormatToken struct {
	Kind FormatTokenKind
	Lit  string // populated for FormatTokLit
}

// FormatScanner is a zero-allocation stack pull-scanner over a Lua string.format
// template matching PUC-Rio lstrlib.c:str_format order.
type FormatScanner struct {
	fmtStr string
	pos    int
	argIdx int
}

// NewFormatScanner initializes a stack FormatScanner for fmtStr.
func NewFormatScanner(fmtStr string) FormatScanner {
	return FormatScanner{fmtStr: fmtStr}
}

// Next returns the next literal chunk, escaped '%', or conversion marker ('%').
// For FormatTokConv, the caller prepares FormatMaxItem, checks argument count, and
// then calls ScanConv to parse the conversion specification.
func (sc *FormatScanner) Next() (FormatToken, bool) {
	if sc.pos >= len(sc.fmtStr) {
		return FormatToken{}, false
	}
	if sc.fmtStr[sc.pos] != lEsc {
		start := sc.pos
		for sc.pos < len(sc.fmtStr) && sc.fmtStr[sc.pos] != lEsc {
			sc.pos++
		}
		return FormatToken{Kind: FormatTokLit, Lit: sc.fmtStr[start:sc.pos]}, true
	}
	sc.pos++ // skip '%'
	if sc.pos < len(sc.fmtStr) && sc.fmtStr[sc.pos] == lEsc {
		sc.pos++
		return FormatToken{Kind: FormatTokPercent}, true
	}
	return FormatToken{Kind: FormatTokConv}, true
}

// NextArgIdx returns the 0-based index of the next conversion argument.
func (sc *FormatScanner) NextArgIdx() int { return sc.argIdx }

// ParsedConv holds a validated Lua format conversion specification without allocating.
type ParsedConv struct {
	Form   string
	Spec   byte
	ArgIdx int
	pf     parsedFormat
}

// ScanConv parses and validates the conversion specification following a FormatTokConv token.
func (sc *FormatScanner) ScanConv() (ParsedConv, error) {
	curArg := sc.argIdx
	sc.argIdx++
	form, nextPos, err := scanFormatSpec(sc.fmtStr, sc.pos)
	if err != nil {
		return ParsedConv{}, err
	}
	sc.pos = nextPos
	if len(form) < 2 {
		return ParsedConv{}, fmt.Errorf("invalid conversion '%s' to 'format'", form)
	}
	spec := form[len(form)-1]
	conv := ParsedConv{Form: form, Spec: spec, ArgIdx: curArg}
	switch spec {
	case 'c':
		conv.pf, err = checkAndParseFormat(form, fmtFlagsC, false)
	case 'd', 'i':
		conv.pf, err = checkAndParseFormat(form, fmtFlagsI, true)
	case 'u':
		conv.pf, err = checkAndParseFormat(form, fmtFlagsU, true)
	case 'o', 'x', 'X':
		conv.pf, err = checkAndParseFormat(form, fmtFlagsX, true)
	case 'a', 'A':
		conv.pf, err = checkAndParseFormat(form, fmtFlagsF, true)
	case 'f', 'e', 'E', 'g', 'G':
		conv.pf, err = checkAndParseFormat(form, fmtFlagsF, true)
	case 'p':
		conv.pf, err = checkAndParseFormat(form, fmtFlagsC, false)
	case 'q':
		if len(form) != 2 {
			return ParsedConv{}, errors.New("specifier '%q' cannot have modifiers")
		}
	case 's':
		// Validated after ArgToString when modifiers are present (matching lstrlib.c:1357-1371).
	default:
		return ParsedConv{}, fmt.Errorf("invalid conversion '%s' to 'format'", form)
	}
	if err != nil {
		return ParsedConv{}, err
	}
	return conv, nil
}

// PrepareString validates a '%s' conversion against s and returns the sliced string,
// parsed flags, and exact byte reservation required before calling AppendFormattedString.
func (c ParsedConv) PrepareString(s string) (out string, pf parsedFormat, extra int, err error) {
	if len(c.Form) == 2 {
		return s, pf, len(s), nil
	}
	if strings.IndexByte(s, 0) >= 0 {
		return "", pf, 0, fmt.Errorf("bad argument #%d to 'format' (string contains zeros)", c.ArgIdx+2)
	}
	pf, err = checkAndParseFormat(c.Form, fmtFlagsC, true)
	if err != nil {
		return "", pf, 0, err
	}
	if pf.hasPrec && pf.prec < len(s) {
		s = s[:pf.prec]
	}
	return s, pf, max(len(s), pf.width), nil
}

// AppendFormattedString appends a prepared '%s' conversion directly to dst without allocating.
func AppendFormattedString(dst []byte, s string, pf parsedFormat, hasMods bool) []byte {
	if !hasMods {
		return append(dst, s...)
	}
	return appendPaddedStr(dst, "", s, pf.width, pf.flagMinus, false)
}

// AppendConv formats a non-'s' (and non-string '%q') conversion for arg directly into dst.
func (c ParsedConv) AppendConv(dst []byte, arg FormatArg) ([]byte, error) {
	argNum := c.ArgIdx + 2
	switch c.Spec {
	case 'c':
		n, err := formatArgToInt(arg, argNum)
		if err != nil {
			return dst, err
		}
		var ch [1]byte
		ch[0] = byte(n)
		return appendPadded(dst, "", ch[:], c.pf.width, c.pf.flagMinus, false), nil
	case 'd', 'i', 'u', 'o', 'x', 'X':
		n, err := formatArgToInt(arg, argNum)
		if err != nil {
			return dst, err
		}
		return appendInteger(dst, c.pf, n), nil
	case 'a', 'A':
		f, err := formatArgToFloat(arg, argNum)
		if err != nil {
			return dst, err
		}
		var b strings.Builder
		formatHexFloat(&b, c.pf, f)
		return append(dst, b.String()...), nil
	case 'f', 'e', 'E', 'g', 'G':
		f, err := formatArgToFloat(arg, argNum)
		if err != nil {
			return dst, err
		}
		var b strings.Builder
		formatDecFloat(&b, c.pf, f)
		return append(dst, b.String()...), nil
	case 'p':
		var buf [20]byte
		var ps []byte
		if (arg.Kind == ArgPointer || arg.Kind == ArgString) && arg.Ptr != 0 {
			buf[0], buf[1] = '0', 'x'
			ps = strconv.AppendUint(buf[:2], uint64(arg.Ptr), 16)
		} else {
			ps = append(buf[:0], "(null)"...)
		}
		return appendPadded(dst, "", ps, c.pf.width, c.pf.flagMinus, false), nil
	case 'q':
		return appendLiteralNonString(dst, arg, argNum)
	default:
		return dst, fmt.Errorf("invalid conversion '%s' to 'format'", c.Form)
	}
}
