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
	PackSizeLuaInt = 8
	packSizeFloat  = 4
	packSizeDouble = 8
	packSizeLuaNum = 8
	packMaxAlign   = 8
	PackMaxIntSize = 16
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

// PackArgError represents an argument error (matching C luaL_argerror(L, Arg, Msg)).
type PackArgError struct {
	Arg int
	Msg string
}

func (e *PackArgError) Error() string {
	return e.Msg
}

// PackHeader holds endianness and alignment state while parsing a pack/unpack format string.
type PackHeader struct {
	IsLittle bool
	MaxAlign uint64
}

// NewPackHeader initializes a PackHeader with native endianness and maxalign=1.
func NewPackHeader() PackHeader {
	return PackHeader{
		IsLittle: nativeLittleEndian,
		MaxAlign: 1,
	}
}

// PackOpt identifies a single parsed Lua 5.5.1 pack/unpack format option.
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
	PackOptPaddAlign
	PackOptNop
)

// PosRelatI converts a 1-based Lua position (negative counts from end, 0 clips to 1)
// matching lstrlib.c:posrelatI.
func PosRelatI(pos int64, l int) int {
	return posrelatI(pos, l)
}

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
	if sz == 0 || sz > PackMaxIntSize {
		return 0, pos, fmt.Errorf("integral size (%d) out of limits [1,%d]", int32(sz), PackMaxIntSize)
	}
	return sz, pos, nil
}

func packGetOption(h *PackHeader, fmtStr string, pos int) (PackOpt, uint64, int, error) {
	opt := fmtStr[pos]
	pos++
	switch opt {
	case 'b':
		return PackOptInt, packSizeChar, pos, nil
	case 'B':
		return PackOptUint, packSizeChar, pos, nil
	case 'h':
		return PackOptInt, packSizeShort, pos, nil
	case 'H':
		return PackOptUint, packSizeShort, pos, nil
	case 'l':
		return PackOptInt, packSizeLong, pos, nil
	case 'L':
		return PackOptUint, packSizeLong, pos, nil
	case 'j':
		return PackOptInt, PackSizeLuaInt, pos, nil
	case 'J':
		return PackOptUint, PackSizeLuaInt, pos, nil
	case 'T':
		return PackOptUint, packSizeSizeT, pos, nil
	case 'f':
		return PackOptFloat, packSizeFloat, pos, nil
	case 'n':
		return PackOptNumber, packSizeLuaNum, pos, nil
	case 'd':
		return PackOptDouble, packSizeDouble, pos, nil
	case 'i':
		sz, np, err := packGetNumLimit(fmtStr, pos, packSizeInt)
		return PackOptInt, sz, np, err
	case 'I':
		sz, np, err := packGetNumLimit(fmtStr, pos, packSizeInt)
		return PackOptUint, sz, np, err
	case 's':
		sz, np, err := packGetNumLimit(fmtStr, pos, packSizeSizeT)
		return PackOptString, sz, np, err
	case 'c':
		sz, np, isDef := packGetNum(fmtStr, pos, 0)
		if isDef {
			return PackOptChar, 0, np, errors.New("missing size for format option 'c'")
		}
		return PackOptChar, sz, np, nil
	case 'z':
		return PackOptZstr, 0, pos, nil
	case 'x':
		return PackOptPadding, 1, pos, nil
	case 'X':
		return PackOptPaddAlign, 0, pos, nil
	case ' ':
		return PackOptNop, 0, pos, nil
	case '<':
		h.IsLittle = true
		return PackOptNop, 0, pos, nil
	case '>':
		h.IsLittle = false
		return PackOptNop, 0, pos, nil
	case '=':
		h.IsLittle = nativeLittleEndian
		return PackOptNop, 0, pos, nil
	case '!':
		sz, np, err := packGetNumLimit(fmtStr, pos, packMaxAlign)
		if err != nil {
			return PackOptNop, 0, np, err
		}
		h.MaxAlign = sz
		return PackOptNop, 0, np, nil
	default:
		return PackOptNop, 0, pos, fmt.Errorf("invalid format option '%c'", opt)
	}
}

func isPow2(x uint64) bool {
	return (x & (x - 1)) == 0
}

// PackGetDetails parses the next pack/unpack option and computes its alignment padding,
// matching lstrlib.c:getdetails. Argument errors return *PackArgError (Arg=1).
func PackGetDetails(h *PackHeader, totalSize uint64, fmtStr string, pos int) (opt PackOpt, size uint64, nToAlign uint64, nextPos int, err error) {
	opt, size, pos, err = packGetOption(h, fmtStr, pos)
	if err != nil {
		return PackOptNop, 0, 0, pos, err
	}
	align := size
	if opt == PackOptPaddAlign {
		if pos >= len(fmtStr) {
			return PackOptNop, 0, 0, pos, &PackArgError{Arg: 1, Msg: "invalid next option for option 'X'"}
		}
		opt2, align2, pos2, err2 := packGetOption(h, fmtStr, pos)
		if err2 != nil {
			return PackOptNop, 0, 0, pos2, err2
		}
		if opt2 == PackOptChar || align2 == 0 {
			return PackOptNop, 0, 0, pos2, &PackArgError{Arg: 1, Msg: "invalid next option for option 'X'"}
		}
		align = align2
		pos = pos2
	}
	if align <= 1 || opt == PackOptChar {
		nToAlign = 0
	} else {
		if align > h.MaxAlign {
			align = h.MaxAlign
		}
		if !isPow2(align) {
			return PackOptNop, 0, 0, pos, &PackArgError{Arg: 1, Msg: "format asks for alignment not power of 2"}
		}
		szModA := totalSize & (align - 1)
		nToAlign = (align - szModA) & (align - 1)
	}
	return opt, size, nToAlign, pos, nil
}

// EncodePackInt writes n in size bytes into dst (len(dst) >= size), matching lstrlib.c:packint.
func EncodePackInt(dst []byte, n uint64, isLittle bool, size int, neg bool) {
	if isLittle {
		dst[0] = byte(n)
		for i := 1; i < size; i++ {
			n >>= 8
			dst[i] = byte(n)
		}
		if neg && size > PackSizeLuaInt {
			for i := PackSizeLuaInt; i < size; i++ {
				dst[i] = 0xFF
			}
		}
	} else {
		dst[size-1] = byte(n)
		for i := 1; i < size; i++ {
			n >>= 8
			dst[size-1-i] = byte(n)
		}
		if neg && size > PackSizeLuaInt {
			for i := PackSizeLuaInt; i < size; i++ {
				dst[size-1-i] = 0xFF
			}
		}
	}
}

// DecodePackInt unpacks a size-byte integer from data, matching lstrlib.c:unpackint.
func DecodePackInt(data string, isLittle bool, size int, isSigned bool) (int64, error) {
	limit := min(size, PackSizeLuaInt)
	var res uint64
	for i := limit - 1; i >= 0; i-- {
		res <<= 8
		if isLittle {
			res |= uint64(data[i])
		} else {
			res |= uint64(data[size-1-i])
		}
	}
	if size < PackSizeLuaInt {
		if isSigned {
			mask := uint64(1) << (size*8 - 1)
			res = (res ^ mask) - mask
		}
	} else if size > PackSizeLuaInt {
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

// PackSizeWithCancel implements Lua 5.5.1 string.packsize(fmt), polling cancelFn
// periodically while scanning the format string (including no-output options).
func PackSizeWithCancel(fmtStr string, cancelFn func() error) (int64, error) {
	fmtStr = trimAtNUL(fmtStr)
	h := NewPackHeader()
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
		opt, size, nToAlign, nextPos, err := PackGetDetails(&h, totalSize, fmtStr, pos)
		if err != nil {
			return 0, err
		}
		pos = nextPos
		if opt == PackOptString || opt == PackOptZstr {
			return 0, &PackArgError{Arg: 1, Msg: "variable-length format"}
		}
		if size > packMaxSize-nToAlign {
			return 0, &PackArgError{Arg: 1, Msg: "format result too large"}
		}
		step := size + nToAlign
		if totalSize > packMaxSize-step {
			return 0, &PackArgError{Arg: 1, Msg: "format result too large"}
		}
		totalSize += step
	}
	return int64(totalSize), nil
}
