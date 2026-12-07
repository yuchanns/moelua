package luastdlib

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// LP64 native sizes matching Lua 5.5.1 on 64-bit POSIX platforms.
const (
	packSizeChar   = 1
	packSizeShort  = 2
	packSizeInt    = 4
	packSizeLong   = 8
	packSizeSizeT  = 8
	packSizeLuaInt = 8
	packSizeFloat  = 4
	packSizeDouble = 8
	packSizeLuaNum = 8
	packMaxAlign   = 8
	packMaxIntSize = 16
	packPadByte    = 0x00
	packMaxSize    = uint64(math.MaxInt64)
)

var nativeLittleEndian = detectNativeLittleEndian()

func detectNativeLittleEndian() bool {
	var buf [2]byte
	binary.NativeEndian.PutUint16(buf[:], 1)
	return buf[0] == 1
}

// PackKind identifies the value kind used by Pack and Unpack.
type PackKind uint8

const (
	PackInt PackKind = iota
	PackFloat
	PackString
)

// PackValue represents a value passed to Pack or returned by Unpack.
type PackValue struct {
	Kind PackKind
	Int  int64
	Flt  float64
	Str  string
}

// PackIntVal constructs an integer PackValue.
func PackIntVal(v int64) PackValue { return PackValue{Kind: PackInt, Int: v} }

// PackFloatVal constructs a floating-point PackValue.
func PackFloatVal(v float64) PackValue { return PackValue{Kind: PackFloat, Flt: v} }

// PackStringVal constructs a string PackValue.
func PackStringVal(v string) PackValue { return PackValue{Kind: PackString, Str: v} }

type packHeader struct {
	isLittle bool
	maxAlign uint64
}

func initPackHeader() packHeader {
	return packHeader{
		isLittle: nativeLittleEndian,
		maxAlign: 1,
	}
}

type kOption uint8

const (
	kInt kOption = iota
	kUint
	kFloat
	kNumber
	kDouble
	kChar
	kString
	kZstr
	kPadding
	kPaddAlign
	kNop
)

func packGetNum(fmtStr string, pos int, df uint64) (uint64, int, bool) {
	if pos >= len(fmtStr) || !isDigit(fmtStr[pos]) {
		return df, pos, true
	}
	var a uint64
	for pos < len(fmtStr) && isDigit(fmtStr[pos]) && a <= (packMaxSize-9)/10 {
		a = a*10 + uint64(fmtStr[pos]-'0')
		pos++
	}
	return a, pos, false
}

func packGetNumLimit(fmtStr string, pos int, df uint64) (uint64, int, error) {
	sz, pos, _ := packGetNum(fmtStr, pos, df)
	if sz == 0 || sz > packMaxIntSize {
		return 0, pos, fmt.Errorf("integral size (%d) out of limits [1,%d]", sz, packMaxIntSize)
	}
	return sz, pos, nil
}

func packGetOption(h *packHeader, fmtStr string, pos int) (kOption, uint64, int, error) {
	opt := fmtStr[pos]
	pos++
	switch opt {
	case 'b':
		return kInt, packSizeChar, pos, nil
	case 'B':
		return kUint, packSizeChar, pos, nil
	case 'h':
		return kInt, packSizeShort, pos, nil
	case 'H':
		return kUint, packSizeShort, pos, nil
	case 'l':
		return kInt, packSizeLong, pos, nil
	case 'L':
		return kUint, packSizeLong, pos, nil
	case 'j':
		return kInt, packSizeLuaInt, pos, nil
	case 'J':
		return kUint, packSizeLuaInt, pos, nil
	case 'T':
		return kUint, packSizeSizeT, pos, nil
	case 'f':
		return kFloat, packSizeFloat, pos, nil
	case 'n':
		return kNumber, packSizeLuaNum, pos, nil
	case 'd':
		return kDouble, packSizeDouble, pos, nil
	case 'i':
		sz, np, err := packGetNumLimit(fmtStr, pos, packSizeInt)
		return kInt, sz, np, err
	case 'I':
		sz, np, err := packGetNumLimit(fmtStr, pos, packSizeInt)
		return kUint, sz, np, err
	case 's':
		sz, np, err := packGetNumLimit(fmtStr, pos, packSizeSizeT)
		return kString, sz, np, err
	case 'c':
		sz, np, isDef := packGetNum(fmtStr, pos, 0)
		if isDef {
			return kChar, 0, np, errors.New("missing size for format option 'c'")
		}
		return kChar, sz, np, nil
	case 'z':
		return kZstr, 0, pos, nil
	case 'x':
		return kPadding, 1, pos, nil
	case 'X':
		return kPaddAlign, 0, pos, nil
	case ' ':
		return kNop, 0, pos, nil
	case '<':
		h.isLittle = true
		return kNop, 0, pos, nil
	case '>':
		h.isLittle = false
		return kNop, 0, pos, nil
	case '=':
		h.isLittle = nativeLittleEndian
		return kNop, 0, pos, nil
	case '!':
		sz, np, err := packGetNumLimit(fmtStr, pos, packMaxAlign)
		if err != nil {
			return kNop, 0, np, err
		}
		h.maxAlign = sz
		return kNop, 0, np, nil
	default:
		return kNop, 0, pos, fmt.Errorf("invalid format option '%c'", opt)
	}
}

func isPow2(x uint64) bool {
	return (x & (x - 1)) == 0
}

func packGetDetails(h *packHeader, totalSize uint64, fmtStr string, pos int, fnName string) (opt kOption, size uint64, nToAlign uint64, nextPos int, err error) {
	opt, size, pos, err = packGetOption(h, fmtStr, pos)
	if err != nil {
		return kNop, 0, 0, pos, err
	}
	align := size
	if opt == kPaddAlign {
		if pos >= len(fmtStr) {
			return kNop, 0, 0, pos, fmt.Errorf("bad argument #1 to '%s' (invalid next option for option 'X')", fnName)
		}
		opt2, align2, pos2, err2 := packGetOption(h, fmtStr, pos)
		if err2 != nil {
			return kNop, 0, 0, pos2, err2
		}
		if opt2 == kChar || align2 == 0 {
			return kNop, 0, 0, pos2, fmt.Errorf("bad argument #1 to '%s' (invalid next option for option 'X')", fnName)
		}
		align = align2
		pos = pos2
	}
	if align <= 1 || opt == kChar {
		nToAlign = 0
	} else {
		if align > h.maxAlign {
			align = h.maxAlign
		}
		if !isPow2(align) {
			return kNop, 0, 0, pos, fmt.Errorf("bad argument #1 to '%s' (format asks for alignment not power of 2)", fnName)
		}
		szModA := totalSize & (align - 1)
		nToAlign = (align - szModA) & (align - 1)
	}
	return opt, size, nToAlign, pos, nil
}

func packIntBytes(buf *strings.Builder, n uint64, isLittle bool, size int, neg bool) {
	var tmp [packMaxIntSize]byte
	if isLittle {
		tmp[0] = byte(n)
		for i := 1; i < size; i++ {
			n >>= 8
			tmp[i] = byte(n)
		}
		if neg && size > packSizeLuaInt {
			for i := packSizeLuaInt; i < size; i++ {
				tmp[i] = 0xFF
			}
		}
	} else {
		tmp[size-1] = byte(n)
		for i := 1; i < size; i++ {
			n >>= 8
			tmp[size-1-i] = byte(n)
		}
		if neg && size > packSizeLuaInt {
			for i := packSizeLuaInt; i < size; i++ {
				tmp[size-1-i] = 0xFF
			}
		}
	}
	_, _ = buf.Write(tmp[:size])
}

func unpackIntBytes(data string, isLittle bool, size int, isSigned bool) (int64, error) {
	limit := size
	if limit > packSizeLuaInt {
		limit = packSizeLuaInt
	}
	var res uint64
	for i := limit - 1; i >= 0; i-- {
		res <<= 8
		if isLittle {
			res |= uint64(data[i])
		} else {
			res |= uint64(data[size-1-i])
		}
	}
	if size < packSizeLuaInt {
		if isSigned {
			mask := uint64(1) << (size*8 - 1)
			res = (res ^ mask) - mask
		}
	} else if size > packSizeLuaInt {
		var mask byte
		if isSigned && int64(res) < 0 {
			mask = 0xFF
		}
		for i := limit; i < size; i++ {
			var b byte
			if isLittle {
				b = data[i]
			} else {
				b = data[size-1-i]
			}
			if b != mask {
				return 0, fmt.Errorf("%d-byte integer does not fit into Lua Integer", size)
			}
		}
	}
	return int64(res), nil
}

func packArgToInt(v PackValue, argIdx int, cancelFn func() error) (int64, error) {
	switch v.Kind {
	case PackInt:
		return v.Int, nil
	case PackFloat:
		if i, ok := floatToInt(v.Flt); ok {
			return i, nil
		}
		return 0, fmt.Errorf("bad argument #%d to 'pack' (number has no integer representation)", argIdx)
	case PackString:
		iv, fv, isInt, ok, err := StrToNumWithCancel(v.Str, cancelFn)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, fmt.Errorf("bad argument #%d to 'pack' (number expected)", argIdx)
		}
		if isInt {
			return iv, nil
		}
		if i, ok := floatToInt(fv); ok {
			return i, nil
		}
		return 0, fmt.Errorf("bad argument #%d to 'pack' (number has no integer representation)", argIdx)
	default:
		return 0, fmt.Errorf("bad argument #%d to 'pack' (number expected)", argIdx)
	}
}

func packArgToFloat(v PackValue, argIdx int, cancelFn func() error) (float64, error) {
	switch v.Kind {
	case PackFloat:
		return v.Flt, nil
	case PackInt:
		return float64(v.Int), nil
	case PackString:
		iv, fv, isInt, ok, err := StrToNumWithCancel(v.Str, cancelFn)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, fmt.Errorf("bad argument #%d to 'pack' (number expected)", argIdx)
		}
		if isInt {
			return float64(iv), nil
		}
		return fv, nil
	default:
		return 0, fmt.Errorf("bad argument #%d to 'pack' (number expected)", argIdx)
	}
}

func packArgToString(v PackValue, argIdx int) (string, error) {
	switch v.Kind {
	case PackString:
		return v.Str, nil
	case PackInt:
		return strconv.FormatInt(v.Int, 10), nil
	case PackFloat:
		return FormatFloat(v.Flt), nil
	default:
		return "", fmt.Errorf("bad argument #%d to 'pack' (string expected)", argIdx)
	}
}

// packCancelChunk bounds the bytes scanned or copied between cancelFn polls.
const packCancelChunk = 65536

var packZeroChunk [packCancelChunk]byte

// trimAtNUL truncates a format string at its first NUL (luaL_checkstring + C string
// semantics), polling cancelFn between 64 KiB scan chunks.
func trimAtNUL(s string, cancelFn func() error) (string, error) {
	idx, err := indexByteChunked(s, 0, cancelFn)
	if err != nil {
		return "", err
	}
	if idx >= 0 {
		return s[:idx], nil
	}
	return s, nil
}

func indexByteChunked(s string, c byte, cancelFn func() error) (int, error) {
	if cancelFn == nil || len(s) <= packCancelChunk {
		return strings.IndexByte(s, c), nil
	}
	for off := 0; off < len(s); off += packCancelChunk {
		if err := cancelFn(); err != nil {
			return -1, err
		}
		end := min(len(s), off+packCancelChunk)
		if idx := strings.IndexByte(s[off:end], c); idx >= 0 {
			return off + idx, nil
		}
	}
	return -1, nil
}

// writePadChunked appends n LUAL_PACKPADBYTE bytes from a static zero block,
// polling cancelFn between 64 KiB chunks.
func writePadChunked(b *strings.Builder, n uint64, cancelFn func() error) error {
	for n > 0 {
		if cancelFn != nil && n > packCancelChunk {
			if err := cancelFn(); err != nil {
				return err
			}
		}
		k := min(n, packCancelChunk)
		_, _ = b.Write(packZeroChunk[:k])
		n -= k
	}
	return nil
}

// Pack implements Lua 5.5.1 string.pack(fmt, v1, v2, ...).
func Pack(fmtStr string, args ...PackValue) (string, error) {
	return PackWithLimits(fmtStr, nil, args...)
}

// PackWithLimits implements Lua 5.5.1 string.pack with an optional output size-limit
// callback invoked before appending any bytes to the output buffer.
func PackWithLimits(fmtStr string, checkSize func(int64) error, args ...PackValue) (string, error) {
	return PackWithControls(fmtStr, checkSize, nil, args...)
}

// PackWithControls implements Lua 5.5.1 string.pack with optional output size-limit
// and cooperative cancellation callbacks polled during format scanning.
func PackWithControls(fmtStr string, checkSize func(int64) error, cancelFn func() error, args ...PackValue) (string, error) {
	fmtStr, err := trimAtNUL(fmtStr, cancelFn)
	if err != nil {
		return "", err
	}
	h := initPackHeader()
	var buf strings.Builder
	var totalSize uint64
	argIdx := 0
	pos := 0
	var steps int64

	for pos < len(fmtStr) {
		steps++
		if cancelFn != nil && (steps&1023) == 0 {
			if err := cancelFn(); err != nil {
				return "", err
			}
		}
		opt, size, nToAlign, nextPos, err := packGetDetails(&h, totalSize, fmtStr, pos, "pack")
		if err != nil {
			return "", err
		}
		pos = nextPos
		if size > packMaxSize-nToAlign || size+nToAlign > packMaxSize-totalSize {
			return "", fmt.Errorf("bad argument #%d to 'pack' (result too long)", argIdx+1)
		}
		// Kchar copies then pads through luaL_prepbuffsize (lauxlib.c:561), which
		// reserves room for the final '\0' and rejects sz >= MAX_SIZE - B->n
		// before any allocation or memory-limit charge.
		if opt == kChar && size > 0 && size >= packMaxSize-totalSize-nToAlign {
			return "", ErrStringTooLarge
		}
		nextTotal := totalSize + nToAlign + size
		if nextTotal > totalSize && checkSize != nil {
			if err := checkSize(int64(nextTotal)); err != nil {
				return "", err
			}
		}
		totalSize = nextTotal
		if err := writePadChunked(&buf, nToAlign, cancelFn); err != nil {
			return "", err
		}

		switch opt {
		case kPadding:
			buf.WriteByte(packPadByte)
			continue
		case kPaddAlign, kNop:
			continue
		}

		if argIdx >= len(args) {
			switch opt {
			case kChar, kString, kZstr:
				return "", fmt.Errorf("bad argument #%d to 'pack' (string expected, got no value)", argIdx+2)
			default:
				return "", fmt.Errorf("bad argument #%d to 'pack' (number expected, got no value)", argIdx+2)
			}
		}
		v := args[argIdx]
		argNum := argIdx + 2
		argIdx++

		switch opt {
		case kInt:
			n, err := packArgToInt(v, argNum, cancelFn)
			if err != nil {
				return "", err
			}
			if size < packSizeLuaInt {
				lim := int64(1) << (size*8 - 1)
				if n < -lim || n >= lim {
					return "", fmt.Errorf("bad argument #%d to 'pack' (integer overflow)", argNum)
				}
			}
			packIntBytes(&buf, uint64(n), h.isLittle, int(size), n < 0)

		case kUint:
			n, err := packArgToInt(v, argNum, cancelFn)
			if err != nil {
				return "", err
			}
			if size < packSizeLuaInt {
				if uint64(n) >= (uint64(1) << (size * 8)) {
					return "", fmt.Errorf("bad argument #%d to 'pack' (unsigned overflow)", argNum)
				}
			}
			packIntBytes(&buf, uint64(n), h.isLittle, int(size), false)

		case kFloat:
			f, err := packArgToFloat(v, argNum, cancelFn)
			if err != nil {
				return "", err
			}
			bits := math.Float32bits(float32(f))
			var tmp [4]byte
			if h.isLittle {
				binary.LittleEndian.PutUint32(tmp[:], bits)
			} else {
				binary.BigEndian.PutUint32(tmp[:], bits)
			}
			_, _ = buf.Write(tmp[:])

		case kNumber, kDouble:
			f, err := packArgToFloat(v, argNum, cancelFn)
			if err != nil {
				return "", err
			}
			bits := math.Float64bits(f)
			var tmp [8]byte
			if h.isLittle {
				binary.LittleEndian.PutUint64(tmp[:], bits)
			} else {
				binary.BigEndian.PutUint64(tmp[:], bits)
			}
			_, _ = buf.Write(tmp[:])

		case kChar:
			s, err := packArgToString(v, argNum)
			if err != nil {
				return "", err
			}
			if uint64(len(s)) > size {
				return "", fmt.Errorf("bad argument #%d to 'pack' (string longer than given size)", argNum)
			}
			if err := writeStringChunked(&buf, s, cancelFn); err != nil {
				return "", err
			}
			if err := writePadChunked(&buf, size-uint64(len(s)), cancelFn); err != nil {
				return "", err
			}

		case kString:
			s, err := packArgToString(v, argNum)
			if err != nil {
				return "", err
			}
			slen := uint64(len(s))
			if size < packSizeLuaInt && slen >= (uint64(1)<<(size*8)) {
				return "", fmt.Errorf("bad argument #%d to 'pack' (string length does not fit in given size)", argNum)
			}
			if slen > 0 && slen >= packMaxSize-totalSize {
				return "", ErrStringTooLarge
			}
			if slen > 0 && checkSize != nil {
				if err := checkSize(int64(totalSize + slen)); err != nil {
					return "", err
				}
			}
			packIntBytes(&buf, slen, h.isLittle, int(size), false)
			if err := writeStringChunked(&buf, s, cancelFn); err != nil {
				return "", err
			}
			totalSize += slen

		case kZstr:
			s, err := packArgToString(v, argNum)
			if err != nil {
				return "", err
			}
			if hasZero, err := hasZeroByteChunked(s, cancelFn); err != nil {
				return "", err
			} else if hasZero {
				return "", fmt.Errorf("bad argument #%d to 'pack' (string contains zeros)", argNum)
			}
			slen := uint64(len(s)) + 1
			if slen >= packMaxSize-totalSize {
				return "", ErrStringTooLarge
			}
			if checkSize != nil {
				if err := checkSize(int64(totalSize + slen)); err != nil {
					return "", err
				}
			}
			if err := writeStringChunked(&buf, s, cancelFn); err != nil {
				return "", err
			}
			buf.WriteByte(0)
			totalSize += slen
		}
	}
	return buf.String(), nil
}

// PackSize implements Lua 5.5.1 string.packsize(fmt).
func PackSize(fmtStr string) (int64, error) {
	return PackSizeWithCancel(fmtStr, nil)
}

// PackSizeWithCancel implements Lua 5.5.1 string.packsize(fmt), polling cancelFn
// periodically while scanning the format string (including no-output options).
func PackSizeWithCancel(fmtStr string, cancelFn func() error) (int64, error) {
	fmtStr, err := trimAtNUL(fmtStr, cancelFn)
	if err != nil {
		return 0, err
	}
	h := initPackHeader()
	var totalSize uint64
	pos := 0
	var steps int64
	for pos < len(fmtStr) {
		steps++
		if cancelFn != nil && (steps&1023) == 0 {
			if err := cancelFn(); err != nil {
				return 0, err
			}
		}
		opt, size, nToAlign, nextPos, err := packGetDetails(&h, totalSize, fmtStr, pos, "packsize")
		if err != nil {
			return 0, err
		}
		pos = nextPos
		if opt == kString || opt == kZstr {
			return 0, errors.New("bad argument #1 to 'packsize' (variable-length format)")
		}
		if size > packMaxSize-nToAlign {
			return 0, errors.New("bad argument #1 to 'packsize' (format result too large)")
		}
		step := size + nToAlign
		if totalSize > packMaxSize-step {
			return 0, errors.New("bad argument #1 to 'packsize' (format result too large)")
		}
		totalSize += step
	}
	return int64(totalSize), nil
}

// UnpackEach implements Lua 5.5.1 string.unpack(fmt, s [, pos]), invoking emit(val) for
// each decoded item without allocating an intermediate []PackValue slice. Decoding stops
// immediately if emit returns a non-nil error.
// Returns the 1-based index of the first unread byte.
func UnpackEach(fmtStr, data string, init int64, emit func(PackValue) error) (int64, error) {
	return UnpackEachWithCancel(fmtStr, data, init, nil, emit)
}

// UnpackEachWithCancel is like UnpackEach, additionally polling cancelFn periodically
// while scanning the format string (including options that emit no values).
func UnpackEachWithCancel(fmtStr, data string, init int64, cancelFn func() error, emit func(PackValue) error) (int64, error) {
	fmtStr, err := trimAtNUL(fmtStr, cancelFn)
	if err != nil {
		return 0, err
	}
	pos := posrelatI(init, len(data)) - 1
	if pos > len(data) {
		return 0, errors.New("bad argument #3 to 'unpack' (initial position out of string)")
	}
	h := initPackHeader()
	fpos := 0
	var steps int64

	for fpos < len(fmtStr) {
		steps++
		if cancelFn != nil && (steps&1023) == 0 {
			if err := cancelFn(); err != nil {
				return 0, err
			}
		}
		opt, size, nToAlign, nextPos, err := packGetDetails(&h, uint64(pos), fmtStr, fpos, "unpack")
		if err != nil {
			return 0, err
		}
		fpos = nextPos
		rem := uint64(len(data) - pos)
		if nToAlign > rem || size > rem-nToAlign {
			return 0, errors.New("bad argument #2 to 'unpack' (data string too short)")
		}
		pos += int(nToAlign)

		switch opt {
		case kInt, kUint:
			val, err := unpackIntBytes(data[pos:pos+int(size)], h.isLittle, int(size), opt == kInt)
			if err != nil {
				return 0, err
			}
			if err := emit(PackIntVal(val)); err != nil {
				return 0, err
			}

		case kFloat:
			var bits uint32
			if h.isLittle {
				bits = binary.LittleEndian.Uint32([]byte(data[pos : pos+4]))
			} else {
				bits = binary.BigEndian.Uint32([]byte(data[pos : pos+4]))
			}
			if err := emit(PackFloatVal(float64(math.Float32frombits(bits)))); err != nil {
				return 0, err
			}

		case kNumber, kDouble:
			var bits uint64
			if h.isLittle {
				bits = binary.LittleEndian.Uint64([]byte(data[pos : pos+8]))
			} else {
				bits = binary.BigEndian.Uint64([]byte(data[pos : pos+8]))
			}
			if err := emit(PackFloatVal(math.Float64frombits(bits))); err != nil {
				return 0, err
			}

		case kChar:
			if err := emit(PackStringVal(data[pos : pos+int(size)])); err != nil {
				return 0, err
			}

		case kString:
			rawLen, err := unpackIntBytes(data[pos:pos+int(size)], h.isLittle, int(size), false)
			if err != nil {
				return 0, err
			}
			slen := uint64(rawLen)
			avail := uint64(len(data) - pos - int(size))
			if slen > avail {
				return 0, errors.New("bad argument #2 to 'unpack' (data string too short)")
			}
			start := pos + int(size)
			if err := emit(PackStringVal(data[start : start+int(slen)])); err != nil {
				return 0, err
			}
			pos += int(slen)

		case kZstr:
			idx, err := indexByteChunked(data[pos:], 0, cancelFn)
			if err != nil {
				return 0, err
			}
			if idx < 0 {
				return 0, errors.New("bad argument #2 to 'unpack' (unfinished string for format 'z')")
			}
			if err := emit(PackStringVal(data[pos : pos+idx])); err != nil {
				return 0, err
			}
			pos += idx + 1

		case kPaddAlign, kPadding, kNop:
			// no value pushed
		}
		pos += int(size)
	}
	return int64(pos) + 1, nil
}

// Unpack implements Lua 5.5.1 string.unpack(fmt, s [, pos]).
// init is a 1-based Lua byte position (negative counts from end; 0 clips to 1).
// Returns the unpacked values and the 1-based index of the first unread byte.
func Unpack(fmtStr, data string, init int64) ([]PackValue, int64, error) {
	var results []PackValue
	nextPos, err := UnpackEach(fmtStr, data, init, func(pv PackValue) error {
		results = append(results, pv)
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return results, nextPos, nil
}
