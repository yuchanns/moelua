package luastdlib

import "errors"

const (
	// MaxUnicode is the maximum strict Unicode scalar value (U+10FFFF).
	MaxUnicode uint32 = 0x10FFFF
	// MaxUTF is the maximum extended UTF-8 value supported by Lua 5.4/5.5 (0x7FFFFFFF).
	MaxUTF uint32 = 0x7FFFFFFF

	// CharPattern matches UTF8PATT in Lua 5.5.1 lutf8lib.c.
	CharPattern = "[\x00-\x7f\xc2-\xfd][\x80-\xbf]*"
)

var (
	errInvalidUTF8      = errors.New("invalid UTF-8 code")
	errUTF8ContByte     = errors.New("initial position is a continuation byte")
	errUTF8PosOutBounds = errors.New("position out of bounds")
	errUTF8InitBounds   = errors.New("initial position out of bounds")
	errUTF8FinalBounds  = errors.New("final position out of bounds")
	errUTF8OutOfBounds  = errors.New("out of bounds")
)

var utf8Limits = [6]uint32{
	^uint32(0),
	0x80,
	0x800,
	0x10000,
	0x200000,
	0x4000000,
}

// IsUTF8Cont reports whether b is a UTF-8 continuation byte (0x80..0xBF).
func IsUTF8Cont(b byte) bool {
	return isUTF8Cont(b)
}

func isUTF8Cont(b byte) bool {
	return (b & 0xC0) == 0x80
}

// UPosrelat mirrors u_posrelat in lutf8lib.c.
func UPosrelat(pos int64, length int) int64 {
	return uPosrelat(pos, length)
}

// uPosrelat mirrors u_posrelat in lutf8lib.c.
func uPosrelat(pos int64, length int) int64 {
	if pos >= 0 {
		return pos
	}
	if uint64(0)-uint64(pos) > uint64(length) {
		return 0
	}
	return int64(length) + pos + 1
}

// utf8Decode mirrors utf8_decode in lutf8lib.c.
func utf8Decode(s string, pos int, strict bool) (val uint32, next int, ok bool) {
	if pos >= len(s) {
		return 0, pos, false
	}
	c := uint32(s[pos])
	var res uint32
	if c < 0x80 {
		res = c
	} else if c >= 0xFE {
		return 0, pos, false
	} else {
		count := 0
		for ; (c & 0x40) != 0; c <<= 1 {
			count++
			if pos+count >= len(s) {
				return 0, pos, false
			}
			cc := s[pos+count]
			if !isUTF8Cont(cc) {
				return 0, pos, false
			}
			res = (res << 6) | uint32(cc&0x3F)
		}
		res |= (c & 0x7F) << (count * 5)
		if res > MaxUTF || res < utf8Limits[count] {
			return 0, pos, false
		}
		pos += count
	}
	if strict {
		if res > MaxUnicode || (0xD800 <= res && res <= 0xDFFF) {
			return 0, pos, false
		}
	}
	return res, pos + 1, true
}

// AppendUTF8Esc mirrors luaO_utf8esc in lobject.c.
func AppendUTF8Esc(dst []byte, x uint32) []byte {
	if x < 0x80 {
		return append(dst, byte(x))
	}
	var buff [8]byte
	n := 1
	mfb := uint32(0x3F)
	for {
		buff[8-n] = byte(0x80 | (x & 0x3F))
		n++
		x >>= 6
		mfb >>= 1
		if x <= mfb {
			break
		}
	}
	buff[8-n] = byte((^mfb << 1) | x)
	return append(dst, buff[8-n:]...)
}

// CodepointEach implements Lua 5.5.1 utf8.codepoint(s [, i [, j [, lax]]]),
// invoking emit(codepoint) for each decoded character in [i, j] without allocating
// an intermediate []int64 slice. Decoding stops immediately if emit returns an error.
func CodepointEach(s string, i, j int64, lax bool, emit func(cp int64) error) error {
	posi := uPosrelat(i, len(s))
	pose := uPosrelat(j, len(s))
	if posi < 1 {
		return errUTF8OutOfBounds
	}
	if pose > int64(len(s)) {
		return errUTF8OutOfBounds
	}
	if posi > pose {
		return nil
	}
	pos := int(posi - 1)
	se := int(pose)
	for pos < se {
		code, next, ok := utf8Decode(s, pos, !lax)
		if !ok {
			return errInvalidUTF8
		}
		if err := emit(int64(code)); err != nil {
			return err
		}
		pos = next
	}
	return nil
}

// LenWithCancel implements Lua 5.5.1 utf8.len while polling cancelFn every 1024
// decoded characters when cancelFn != nil.
func LenWithCancel(s string, i, j int64, lax bool, cancelFn func() error) (count int64, errPos int64, err error) {
	posi := uPosrelat(i, len(s))
	posj := uPosrelat(j, len(s))
	if posi < 1 || posi-1 > int64(len(s)) {
		return 0, 0, errUTF8InitBounds
	}
	posi--
	if posj-1 >= int64(len(s)) {
		return 0, 0, errUTF8FinalBounds
	}
	posj--
	var n int64
	for posi <= posj {
		if cancelFn != nil && n > 0 && (n&1023) == 0 {
			if cerr := cancelFn(); cerr != nil {
				return 0, 0, cerr
			}
		}
		_, next, ok := utf8Decode(s, int(posi), !lax)
		if !ok {
			return 0, posi + 1, nil
		}
		posi = int64(next)
		n++
	}
	return n, 0, nil
}

// NextWithCancel implements the iteration step of Lua 5.5.1 utf8.codes(s [, lax])
// while polling cancelFn every 1024 skipped continuation bytes when cancelFn != nil.
func NextWithCancel(s string, pos int64, lax bool, cancelFn func() error) (nextPos int64, cp int64, ok bool, err error) {
	n := uint64(pos)
	slen := uint64(len(s))
	if n < slen {
		var steps uint64
		for n < slen && isUTF8Cont(s[n]) {
			n++
			steps++
			if cancelFn != nil && (steps&1023) == 0 {
				if cerr := cancelFn(); cerr != nil {
					return 0, 0, false, cerr
				}
			}
		}
	}
	if n >= slen {
		return 0, 0, false, nil
	}
	code, endIdx, valid := utf8Decode(s, int(n), !lax)
	if !valid || (endIdx < len(s) && isUTF8Cont(s[endIdx])) {
		return 0, 0, false, errInvalidUTF8
	}
	return int64(n) + 1, int64(code), true, nil
}

// OffsetWithCancel implements Lua 5.5.1 utf8.offset while polling cancelFn every 1024
// scanned bytes when cancelFn != nil.
func OffsetWithCancel(s string, n int64, i int64, cancelFn func() error) (start int64, end int64, ok bool, err error) {
	length := int64(len(s))
	posi := uPosrelat(i, len(s))
	if posi < 1 || posi-1 > length {
		return 0, 0, false, errUTF8PosOutBounds
	}
	posi--

	var steps uint64
	if n == 0 {
		for posi > 0 && posi < length && isUTF8Cont(s[posi]) {
			steps++
			if cancelFn != nil && (steps&1023) == 0 {
				if cerr := cancelFn(); cerr != nil {
					return 0, 0, false, cerr
				}
			}
			posi--
		}
	} else {
		if posi < length && isUTF8Cont(s[posi]) {
			return 0, 0, false, errUTF8ContByte
		}
		if n < 0 {
			for n < 0 && posi > 0 {
				for {
					posi--
					steps++
					if cancelFn != nil && (steps&1023) == 0 {
						if cerr := cancelFn(); cerr != nil {
							return 0, 0, false, cerr
						}
					}
					if posi <= 0 || !isUTF8Cont(s[posi]) {
						break
					}
				}
				n++
			}
		} else {
			n-- // do not move for 1st character
			for n > 0 && posi < length {
				for {
					posi++
					steps++
					if cancelFn != nil && (steps&1023) == 0 {
						if cerr := cancelFn(); cerr != nil {
							return 0, 0, false, cerr
						}
					}
					if posi >= length || !isUTF8Cont(s[posi]) {
						break
					}
				}
				n--
			}
		}
	}

	if n != 0 {
		return 0, 0, false, nil
	}

	start = posi + 1
	if posi < length && (s[posi]&0x80) != 0 {
		if isUTF8Cont(s[posi]) {
			return 0, 0, false, errUTF8ContByte
		}
		for posi+1 < length && isUTF8Cont(s[posi+1]) {
			posi++
			steps++
			if cancelFn != nil && (steps&1023) == 0 {
				if cerr := cancelFn(); cerr != nil {
					return 0, 0, false, cerr
				}
			}
		}
	}
	end = posi + 1
	return start, end, true, nil
}
