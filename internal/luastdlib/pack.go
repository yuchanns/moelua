package luastdlib

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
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

func packGetDetails(h *packHeader, totalSize uint64, fmtStr string, pos int) (opt kOption, size uint64, nToAlign uint64, nextPos int, err error) {
	opt, size, pos, err = packGetOption(h, fmtStr, pos)
	if err != nil {
		return kNop, 0, 0, pos, err
	}
	align := size
	if opt == kPaddAlign {
		if pos >= len(fmtStr) {
			return kNop, 0, 0, pos, &ArgError{Arg: 1, Msg: "invalid next option for option 'X'"}
		}
		opt2, align2, pos2, err2 := packGetOption(h, fmtStr, pos)
		if err2 != nil {
			return kNop, 0, 0, pos2, err2
		}
		if opt2 == kChar || align2 == 0 {
			return kNop, 0, 0, pos2, &ArgError{Arg: 1, Msg: "invalid next option for option 'X'"}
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
			return kNop, 0, 0, pos, &ArgError{Arg: 1, Msg: "format asks for alignment not power of 2"}
		}
		szModA := totalSize & (align - 1)
		nToAlign = (align - szModA) & (align - 1)
	}
	return opt, size, nToAlign, pos, nil
}

func packIntBytes(tmp *[packMaxIntSize]byte, n uint64, isLittle bool, size int, neg bool) {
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

func trimAtNUL(s string) string {
	if idx := strings.IndexByte(s, 0); idx >= 0 {
		return s[:idx]
	}
	return s
}

// PackOpt identifies an actionable step produced by PackScanner.
type PackOpt uint8

const (
	PackOptInt PackOpt = iota
	PackOptUint
	PackOptFloat
	PackOptNumber
	PackOptDouble
	PackOptChar
	PackOptString
	PackOptZstr
	PackOptPadding
	PackOptAlign
)

// PackStep describes one field or padding operation from a Lua string.pack format string.
type PackStep struct {
	Opt      PackOpt
	Size     uint64
	Align    uint64
	ArgIdx   int
	IsLittle bool
}

// PackScanner is a zero-allocation stack pull-parser for Lua 5.5.1 string.pack formats
// matching PUC-Rio lstrlib.c:str_pack order.
type PackScanner struct {
	fmtStr    string
	h         packHeader
	totalSize uint64
	pos       int
	argIdx    int
}

// NewPackScanner initializes a stack PackScanner for fmtStr.
func NewPackScanner(fmtStr string) PackScanner {
	return PackScanner{
		fmtStr: trimAtNUL(fmtStr),
		h:      initPackHeader(),
	}
}

// Next advances to the next actionable step in the format string.
func (sc *PackScanner) Next() (PackStep, bool, error) {
	for sc.pos < len(sc.fmtStr) {
		opt, size, nToAlign, nextPos, err := packGetDetails(&sc.h, sc.totalSize, sc.fmtStr, sc.pos)
		if err != nil {
			return PackStep{}, false, err
		}
		sc.pos = nextPos
		if size > packMaxSize-nToAlign || size+nToAlign > packMaxSize-sc.totalSize {
			return PackStep{}, false, &ArgError{Arg: sc.argIdx + 1, Msg: "result too long"}
		}
		sc.totalSize += nToAlign + size
		switch opt {
		case kNop:
			continue
		case kPaddAlign:
			if nToAlign == 0 {
				continue
			}
			return PackStep{Opt: PackOptAlign, Align: nToAlign}, true, nil
		case kPadding:
			return PackStep{Opt: PackOptPadding, Size: 1, Align: nToAlign}, true, nil
		default:
			curArg := sc.argIdx
			sc.argIdx++
			return PackStep{
				Opt:      PackOpt(opt),
				Size:     size,
				Align:    nToAlign,
				ArgIdx:   curArg,
				IsLittle: sc.h.isLittle,
			}, true, nil
		}
	}
	return PackStep{}, false, nil
}

// AdvanceTotal records variable-length string bytes written by PackOptString or PackOptZstr.
func (sc *PackScanner) AdvanceTotal(extra uint64) error {
	if extra > packMaxSize-sc.totalSize {
		return errors.New("result too long")
	}
	sc.totalSize += extra
	return nil
}

// EncodePackInt validates range and encodes an integer pack field (PackOptInt / PackOptUint)
// into a stack-sized 16-byte buffer without allocating or touching the output buffer.
func EncodePackInt(step PackStep, iv int64) (buf [packMaxIntSize]byte, n int, err error) {
	argNum := step.ArgIdx + 2
	switch step.Opt {
	case PackOptInt:
		if step.Size < packSizeLuaInt {
			lim := int64(1) << (step.Size*8 - 1)
			if iv < -lim || iv >= lim {
				return buf, 0, &ArgError{Arg: argNum, Msg: "integer overflow"}
			}
		}
		packIntBytes(&buf, uint64(iv), step.IsLittle, int(step.Size), iv < 0)
		return buf, int(step.Size), nil
	case PackOptUint:
		if step.Size < packSizeLuaInt && uint64(iv) >= (uint64(1)<<(step.Size*8)) {
			return buf, 0, &ArgError{Arg: argNum, Msg: "unsigned overflow"}
		}
		packIntBytes(&buf, uint64(iv), step.IsLittle, int(step.Size), false)
		return buf, int(step.Size), nil
	default:
		return buf, 0, &ArgError{Arg: argNum, Msg: "invalid option"}
	}
}

// EncodePackFloat encodes a floating-point pack field (PackOptFloat..PackOptDouble) into
// a stack-sized 16-byte buffer without allocating or touching the output buffer.
func EncodePackFloat(step PackStep, f float64) (buf [packMaxIntSize]byte, n int, err error) {
	switch step.Opt {
	case PackOptFloat:
		bits := math.Float32bits(float32(f))
		if step.IsLittle {
			binary.LittleEndian.PutUint32(buf[:4], bits)
		} else {
			binary.BigEndian.PutUint32(buf[:4], bits)
		}
		return buf, 4, nil
	case PackOptNumber, PackOptDouble:
		bits := math.Float64bits(f)
		if step.IsLittle {
			binary.LittleEndian.PutUint64(buf[:8], bits)
		} else {
			binary.BigEndian.PutUint64(buf[:8], bits)
		}
		return buf, 8, nil
	default:
		return buf, 0, &ArgError{Arg: step.ArgIdx + 2, Msg: "invalid option"}
	}
}

// EncodePackStringLen validates and encodes the unsigned length prefix for PackOptString.
func EncodePackStringLen(step PackStep, slen uint64) (buf [packMaxIntSize]byte, n int, err error) {
	if step.Size < packSizeLuaInt && slen >= (uint64(1)<<(step.Size*8)) {
		return buf, 0, fmt.Errorf("bad argument #%d to 'pack' (string length does not fit in given size)", step.ArgIdx+2)
	}
	packIntBytes(&buf, slen, step.IsLittle, int(step.Size), false)
	return buf, int(step.Size), nil
}

// AppendPackZeros appends n zero padding bytes to dst without allocating a temporary slice.
func AppendPackZeros(dst []byte, n int) []byte {
	if n <= 0 {
		return dst
	}
	oldLen := len(dst)
	if cap(dst)-oldLen >= n {
		dst = dst[:oldLen+n]
		clear(dst[oldLen:])
		return dst
	}
	next := make([]byte, oldLen+n, max(cap(dst)*2, oldLen+n))
	copy(next, dst)
	return next
}

// PackSize implements Lua 5.5.1 string.packsize(fmt).
func PackSize(fmtStr string) (int64, error) {
	fmtStr = trimAtNUL(fmtStr)
	h := initPackHeader()
	var totalSize uint64
	pos := 0
	for pos < len(fmtStr) {
		opt, size, nToAlign, nextPos, err := packGetDetails(&h, totalSize, fmtStr, pos)
		if err != nil {
			return 0, err
		}
		pos = nextPos
		if opt == kString || opt == kZstr {
			return 0, &ArgError{Arg: 1, Msg: "variable-length format"}
		}
		if size > packMaxSize-nToAlign {
			return 0, &ArgError{Arg: 1, Msg: "format result too large"}
		}
		step := size + nToAlign
		if totalSize > packMaxSize-step {
			return 0, &ArgError{Arg: 1, Msg: "format result too large"}
		}
		totalSize += step
	}
	return int64(totalSize), nil
}

// ArgError identifies a Lua luaL_argerror / luaL_argcheck error (1-based Arg and detail Msg)
// while keeping Error() equal to Msg for standalone Go callers.
type ArgError struct {
	Arg int
	Msg string
}

func (e *ArgError) Error() string { return e.Msg }

// UnpackEach implements Lua 5.5.1 string.unpack(fmt, s [, pos]), invoking emit(val) for
// each decoded item without allocating an intermediate []PackValue slice. Decoding stops
// immediately if emit returns a non-nil error.
// Returns the 1-based index of the first unread byte.
func UnpackEach(fmtStr, data string, init int64, emit func(PackValue) error) (int64, error) {
	fmtStr = trimAtNUL(fmtStr)
	pos := posrelatI(init, len(data)) - 1
	if pos > len(data) {
		return 0, &ArgError{Arg: 3, Msg: "initial position out of string"}
	}
	h := initPackHeader()
	fpos := 0

	for fpos < len(fmtStr) {
		opt, size, nToAlign, nextPos, err := packGetDetails(&h, uint64(pos), fmtStr, fpos)
		if err != nil {
			return 0, err
		}
		fpos = nextPos
		rem := uint64(len(data) - pos)
		if nToAlign > rem || size > rem-nToAlign {
			return 0, &ArgError{Arg: 2, Msg: "data string too short"}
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
				return 0, &ArgError{Arg: 2, Msg: "data string too short"}
			}
			start := pos + int(size)
			if err := emit(PackStringVal(data[start : start+int(slen)])); err != nil {
				return 0, err
			}
			pos += int(slen)

		case kZstr:
			idx := strings.IndexByte(data[pos:], 0)
			if idx < 0 {
				return 0, &ArgError{Arg: 2, Msg: "unfinished string for format 'z'"}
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
