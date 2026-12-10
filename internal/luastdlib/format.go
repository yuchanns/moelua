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
	// Format flag sets matching Lua 5.5.1 lstrlib.c (L_FMTFLAGS*).
	FmtFlagsF = "-+#0 "
	FmtFlagsX = "-#0"
	FmtFlagsI = "-+0 "
	FmtFlagsU = "-0"
	FmtFlagsC = "-"

	fmtScanChars = "-+#0 123456789."
	maxFormatLen = 32
)

// ParsedFormat holds the validated components of a Lua string.format conversion specification.
type ParsedFormat struct {
	FlagMinus bool
	FlagPlus  bool
	FlagHash  bool
	FlagZero  bool
	FlagSpace bool
	Width     int
	HasPrec   bool
	Prec      int
	Spec      byte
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

// CheckAndParseFormat validates form against allowedFlags and allowPrec,
// matching Lua 5.5.1 lstrlib.c:checkformat.
func CheckAndParseFormat(form string, allowedFlags string, allowPrec bool) (ParsedFormat, error) {
	var pf ParsedFormat
	i := 1 // skip '%'
	for i < len(form) && strings.IndexByte(allowedFlags, form[i]) >= 0 {
		switch form[i] {
		case '-':
			pf.FlagMinus = true
		case '+':
			pf.FlagPlus = true
		case '#':
			pf.FlagHash = true
		case '0':
			pf.FlagZero = true
		case ' ':
			pf.FlagSpace = true
		}
		i++
	}
	if i < len(form) && form[i] != '0' {
		pf.Width, i = get2Digits(form, i)
		if i < len(form) && form[i] == '.' && allowPrec {
			pf.HasPrec = true
			i++
			pf.Prec, i = get2Digits(form, i)
		}
	}
	if i >= len(form) || !isAlpha(form[i]) || i != len(form)-1 {
		return pf, fmt.Errorf("invalid conversion specification: '%s'", form)
	}
	pf.Spec = form[i]
	return pf, nil
}

// ScanFormatSpec scans one '%' conversion specification starting at start (just after '%'),
// matching Lua 5.5.1 lstrlib.c:getformat.
func ScanFormatSpec(fmtStr string, start int) (form string, nextPos int, err error) {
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
		return "%" + fmtStr[start:p], p, nil
	}
	specLen := p - start
	if specLen >= maxFormatLen-10 {
		return "", p, errors.New("invalid format (too long)")
	}
	return "%" + fmtStr[start:p], p, nil
}

// FormatWriter is the minimal streaming sink accepted by WriteQuotedString and GSub*To.
type FormatWriter interface {
	WriteByte(byte) error
	WriteString(string) (int, error)
}

// HasZeroByteChunked reports whether s contains a NUL byte, polling cancelFn every 64 KiB.
func HasZeroByteChunked(s string, cancelFn func() error) (bool, error) {
	const scanChunk = 65536
	if cancelFn == nil || len(s) <= scanChunk {
		return strings.IndexByte(s, 0) >= 0, nil
	}
	for off := 0; off < len(s); off += scanChunk {
		if err := cancelFn(); err != nil {
			return false, err
		}
		end := min(len(s), off+scanChunk)
		if strings.IndexByte(s[off:end], 0) >= 0 {
			return true, nil
		}
	}
	return false, nil
}

// WritePadded writes prefix+body padded to width into b.
func WritePadded(b *strings.Builder, prefix, body string, width int, flagMinus, flagZero bool) {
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

// FormatInteger formats integer n according to pf into b.
func FormatInteger(b *strings.Builder, pf ParsedFormat, n int64) {
	var prefix string
	var digits string
	var mag uint64

	switch pf.Spec {
	case 'd', 'i':
		if n < 0 {
			prefix = "-"
			mag = uint64(-n)
		} else {
			if pf.FlagPlus {
				prefix = "+"
			} else if pf.FlagSpace {
				prefix = " "
			}
			mag = uint64(n)
		}
		if mag == 0 && pf.HasPrec && pf.Prec == 0 {
			digits = ""
		} else {
			digits = strconv.FormatUint(mag, 10)
		}
	case 'u':
		mag = uint64(n)
		if mag == 0 && pf.HasPrec && pf.Prec == 0 {
			digits = ""
		} else {
			digits = strconv.FormatUint(mag, 10)
		}
	case 'o':
		mag = uint64(n)
		if mag == 0 && pf.HasPrec && pf.Prec == 0 {
			digits = ""
		} else {
			digits = strconv.FormatUint(mag, 8)
		}
	case 'x', 'X':
		mag = uint64(n)
		if mag == 0 && pf.HasPrec && pf.Prec == 0 {
			digits = ""
		} else {
			digits = strconv.FormatUint(mag, 16)
			if pf.Spec == 'X' {
				digits = strings.ToUpper(digits)
			}
		}
		if pf.FlagHash && mag != 0 {
			if pf.Spec == 'X' {
				prefix = "0X"
			} else {
				prefix = "0x"
			}
		}
	}

	if pf.HasPrec && len(digits) < pf.Prec {
		digits = strings.Repeat("0", pf.Prec-len(digits)) + digits
	}

	// ISO C99: for %#o, increase precision if and only if necessary to force first digit to '0'.
	if pf.Spec == 'o' && pf.FlagHash {
		if len(digits) == 0 || digits[0] != '0' {
			digits = "0" + digits
		}
	}

	// ISO C99: '0' flag is ignored for integer conversions if precision is given.
	zeroPad := pf.FlagZero && !pf.FlagMinus && !pf.HasPrec
	WritePadded(b, prefix, digits, pf.Width, pf.FlagMinus, zeroPad)
}

func formatSpecialFloat(b *strings.Builder, pf ParsedFormat, f float64, upper bool) {
	var body string
	if math.IsNaN(f) {
		var prefix string
		if pf.FlagPlus {
			prefix = "+"
		} else if pf.FlagSpace {
			prefix = " "
		}
		if upper {
			body = "NAN"
		} else {
			body = "nan"
		}
		WritePadded(b, prefix, body, pf.Width, pf.FlagMinus, false)
		return
	}
	var prefix string
	if math.Signbit(f) {
		prefix = "-"
	} else if pf.FlagPlus {
		prefix = "+"
	} else if pf.FlagSpace {
		prefix = " "
	}
	if upper {
		body = "INF"
	} else {
		body = "inf"
	}
	// ISO C99: inf/nan are never zero-padded.
	WritePadded(b, prefix, body, pf.Width, pf.FlagMinus, false)
}

// FormatHexFloat formats f in hexadecimal floating-point (%a/%A) into b.
func FormatHexFloat(b *strings.Builder, pf ParsedFormat, f float64) {
	upper := pf.Spec == 'A'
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
	} else if pf.FlagPlus {
		sign = "+"
	} else if pf.FlagSpace {
		sign = " "
	}
	prefix := sign + hexPrefix

	fbits := math.Float64bits(f) &^ (1 << 63)
	var body strings.Builder

	if fbits == 0 {
		body.WriteByte('0')
		if pf.HasPrec && pf.Prec > 0 {
			body.WriteByte('.')
			for i := 0; i < pf.Prec; i++ {
				body.WriteByte('0')
			}
		} else if pf.FlagHash {
			body.WriteByte('.')
		}
		body.WriteByte(expChar)
		body.WriteString("+0")
		WritePadded(b, prefix, body.String(), pf.Width, pf.FlagMinus, pf.FlagZero && !pf.FlagMinus)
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
	if !pf.HasPrec {
		fracLen = 13
		for fracLen > 0 && nibbles[fracLen-1] == 0 {
			fracLen--
		}
	} else if pf.Prec >= 13 {
		fracLen = 13
		extraZeros = pf.Prec - 13
	} else {
		fracLen = pf.Prec
		remBits := uint(52 - 4*pf.Prec)
		rem := frac52 & ((uint64(1) << remBits) - 1)
		half := uint64(1) << (remBits - 1)
		var lsb byte
		if pf.Prec == 0 {
			lsb = lead & 1
		} else {
			lsb = nibbles[pf.Prec-1] & 1
		}
		if rem > half || (rem == half && lsb != 0) {
			carry := byte(1)
			for k := pf.Prec - 1; k >= 0 && carry > 0; k-- {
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
	if fracLen > 0 || extraZeros > 0 || pf.FlagHash {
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

	WritePadded(b, prefix, body.String(), pf.Width, pf.FlagMinus, pf.FlagZero && !pf.FlagMinus)
}

// FormatDecFloat formats f in decimal floating-point (%f/%e/%E/%g/%G) into b.
func FormatDecFloat(b *strings.Builder, pf ParsedFormat, f float64) {
	upper := pf.Spec == 'E' || pf.Spec == 'G'
	if math.IsNaN(f) || math.IsInf(f, 0) {
		formatSpecialFloat(b, pf, f, upper)
		return
	}

	var prefix string
	if math.Signbit(f) {
		prefix = "-"
		f = math.Copysign(f, 1)
	} else if pf.FlagPlus {
		prefix = "+"
	} else if pf.FlagSpace {
		prefix = " "
	}

	prec := 6
	if pf.HasPrec {
		prec = pf.Prec
	}

	var body string
	switch pf.Spec {
	case 'f':
		body = strconv.FormatFloat(f, 'f', prec, 64)
		if pf.FlagHash && prec == 0 {
			body += "."
		}
	case 'e', 'E':
		body = strconv.FormatFloat(f, pf.Spec, prec, 64)
		if pf.FlagHash && prec == 0 {
			if idx := strings.IndexByte(body, pf.Spec); idx >= 0 {
				body = body[:idx] + "." + body[idx:]
			}
		}
	case 'g', 'G':
		if prec == 0 {
			prec = 1
		}
		if !pf.FlagHash {
			body = strconv.FormatFloat(f, pf.Spec, prec, 64)
		} else {
			// Alternate form for %#g / %#G: keep trailing zeros and decimal point.
			eChar := byte('e')
			if pf.Spec == 'G' {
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

	WritePadded(b, prefix, body, pf.Width, pf.FlagMinus, pf.FlagZero && !pf.FlagMinus)
}

// WriteQuotedString writes s formatted as a Lua %q string literal into w.
func WriteQuotedString(w FormatWriter, s string, checkCancel func() error) error {
	if err := w.WriteByte('"'); err != nil {
		return err
	}
	for i := 0; i < len(s); i++ {
		if checkCancel != nil && (i&4095) == 4095 {
			if err := checkCancel(); err != nil {
				return err
			}
		}
		c := s[i]
		if c == '"' || c == '\\' || c == '\n' {
			if err := w.WriteByte('\\'); err != nil {
				return err
			}
			if err := w.WriteByte(c); err != nil {
				return err
			}
		} else if isCntrl(c) {
			if err := w.WriteByte('\\'); err != nil {
				return err
			}
			if i+1 < len(s) && isDigit(s[i+1]) {
				if err := w.WriteByte('0' + c/100); err != nil {
					return err
				}
				if err := w.WriteByte('0' + (c/10)%10); err != nil {
					return err
				}
				if err := w.WriteByte('0' + c%10); err != nil {
					return err
				}
			} else {
				if _, err := w.WriteString(strconv.Itoa(int(c))); err != nil {
					return err
				}
			}
		} else {
			if err := w.WriteByte(c); err != nil {
				return err
			}
		}
	}
	return w.WriteByte('"')
}
