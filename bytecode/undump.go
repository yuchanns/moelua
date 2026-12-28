package bytecode

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"unsafe"
)

// Lua 5.5.1 binary header constants (matching lundump.h / lua.h).
const (
	luaSignature = "\x1bLua"
	luacVersion  = 0x55 // 5*16 + 5
	luacFormat   = 0
	luacData     = "\x19\x93\r\n\x1a\n"
	luacInt      = int64(-0x5678)
	luacInst     = uint32(0x12345678)
	luacNum      = float64(-370.5)
	maxShortLen  = 40

	// Tag constants matching lobject.h makevariant(t, v).
	luaVNil    = 0x00 // makevariant(0, 0)
	luaVFalse  = 0x01 // makevariant(1, 0)
	luaVTrue   = 0x11 // makevariant(1, 1)
	luaVNumInt = 0x03 // makevariant(3, 0)
	luaVNumFlt = 0x13 // makevariant(3, 1)
	luaVShrStr = 0x04 // makevariant(4, 0)
	luaVLngStr = 0x14 // makevariant(4, 1)
)

type byteReadReader interface {
	io.Reader
	io.ByteReader
}

var isLittleEndian = func() bool {
	var v uint16 = 1
	return *(*byte)(unsafe.Pointer(&v)) == 1
}()

type loader struct {
	data     []byte         // slice fast path (br == nil)
	br       byteReadReader // streaming path (br != nil)
	off      int
	fixed    bool              // Lua 5.5 fixed-buffer ('B') mode: zero-copy Code/LineInfo/AbsLineInfo/strings
	strings  []string          // 1-indexed saved strings for Lua 5.5 deduplication
	checkMem func(int64) error // optional incremental memory budget check
	memUsed  int64
	scratch  [64]byte
}

// Undump parses a PUC-Rio Lua 5.5.1 binary chunk (as produced by luac 5.5.1 or string.dump)
// and verifies it before returning an immutable Proto tree.
func Undump(data []byte) (*Proto, error) {
	return undumpWithLoader(&loader{data: data})
}

// UndumpWithLimit parses and verifies a PUC-Rio Lua 5.5.1 binary chunk from data,
// invoking checkMem(totalBytes) before allocating decoded Proto buffers when checkMem != nil.
func UndumpWithLimit(data []byte, checkMem func(int64) error) (*Proto, error) {
	return undumpWithLoader(&loader{data: data, checkMem: checkMem})
}

// UndumpFixed parses and verifies a PUC-Rio Lua 5.5.1 binary chunk in Lua 5.5 fixed-buffer
// ('B') mode (matching lundump.c with fixed=1). Code, LineInfo, AbsLineInfo (when aligned on
// little-endian hosts), and long string payloads (> 40 bytes) alias data directly without
// copying, while short strings (<= 40 bytes) are copied per lundump.c:163-174; data must
// remain immutable for the lifetime of the returned Proto and any closures/values bound to it.
func UndumpFixed(data []byte) (*Proto, error) {
	return undumpWithLoader(&loader{data: data, fixed: true})
}

// UndumpFixedWithLimit is like UndumpFixed, invoking checkMem(totalBytes) before allocating
// non-fixed Proto metadata buffers when checkMem != nil.
func UndumpFixedWithLimit(data []byte, checkMem func(int64) error) (*Proto, error) {
	return undumpWithLoader(&loader{data: data, fixed: true, checkMem: checkMem})
}

// UndumpReader streams and verifies a PUC-Rio Lua 5.5.1 binary chunk from r without
// materializing the entire input buffer in memory first.
func UndumpReader(r io.Reader) (*Proto, error) {
	return UndumpReaderWithLimit(r, nil)
}

// UndumpReaderWithLimit streams and verifies a PUC-Rio Lua 5.5.1 binary chunk from r,
// invoking checkMem(totalBytes) before growing decoded Proto buffers when checkMem != nil.
func UndumpReaderWithLimit(r io.Reader, checkMem func(int64) error) (*Proto, error) {
	if r == nil {
		return nil, fmt.Errorf("undump: nil reader")
	}
	var initMem int64
	br, ok := r.(byteReadReader)
	if !ok {
		if checkMem != nil {
			if err := checkMem(4096); err != nil {
				return nil, err
			}
			initMem = 4096
		}
		br = bufio.NewReaderSize(r, 4096)
	}
	return undumpWithLoader(&loader{br: br, checkMem: checkMem, memUsed: initMem})
}

// FormatError is a structured PUC-Rio Lua 5.5.1 binary-chunk format error carrying the
// canonical lundump.c reason string (e.g., "truncated chunk", "truncated fixed buffer").
type FormatError struct {
	Reason string
	Detail string
}

func (e *FormatError) Error() string {
	if e.Detail != "" {
		return "undump: " + e.Reason + " " + e.Detail
	}
	return "undump: " + e.Reason
}

func formatErr(reason, detail string) error {
	return &FormatError{Reason: reason, Detail: detail}
}

func formatErrf(reason, format string, args ...any) error {
	return &FormatError{Reason: reason, Detail: fmt.Sprintf(format, args...)}
}

func undumpWithLoader(l *loader) (*Proto, error) {
	if err := l.checkHeader(); err != nil {
		return nil, err
	}
	nup, err := l.readByte()
	if err != nil {
		return nil, err
	}
	p, err := l.readFunction()
	if err != nil {
		return nil, err
	}
	if int(nup) != len(p.Upvalues) {
		return nil, formatErrf("corrupted chunk", "root upvalue count mismatch (%d != %d)", nup, len(p.Upvalues))
	}
	if err := VerifyWithLimit(p, func(extra int64) error {
		if l.checkMem == nil {
			return nil
		}
		return l.checkMem(l.memUsed + extra)
	}); err != nil {
		return nil, err
	}
	return p, nil
}

func (l *loader) accountMem(delta int64) error {
	if l.checkMem == nil || delta <= 0 {
		return nil
	}
	if err := l.checkMem(l.memUsed + delta); err != nil {
		return err
	}
	l.memUsed += delta
	return nil
}

func (l *loader) adjustMem(delta int64) error {
	if l.checkMem == nil || delta == 0 {
		return nil
	}
	next := max(l.memUsed+delta, 0)
	if delta > 0 {
		if err := l.checkMem(next); err != nil {
			return err
		}
	} else {
		_ = l.checkMem(next)
	}
	l.memUsed = next
	return nil
}

func growUndumpSlice[T any](l *loader, s []T, add, initCap, maxTotal int) ([]T, error) {
	need := len(s) + add
	if need <= cap(s) {
		return s, nil
	}
	newCap := max(cap(s)*2, need, min(initCap, maxTotal))
	if newCap > maxTotal {
		newCap = maxTotal
	}
	var zero T
	elemBytes := int64(unsafe.Sizeof(zero))
	if err := l.accountMem(int64(newCap-cap(s)) * elemBytes); err != nil {
		return s, err
	}
	next := make([]T, len(s), newCap)
	copy(next, s)
	return next, nil
}

func (l *loader) readByte() (byte, error) {
	if l.br == nil {
		if l.off >= len(l.data) {
			return 0, formatErrf("truncated chunk", "at offset %d", l.off)
		}
		b := l.data[l.off]
		l.off++
		return b, nil
	}
	b, err := l.br.ReadByte()
	if err != nil {
		if err == io.EOF {
			return 0, formatErrf("truncated chunk", "at offset %d", l.off)
		}
		return 0, err
	}
	l.off++
	return b, nil
}

func (l *loader) readBytes(n int) ([]byte, error) {
	b, _, err := l.readBytesTracked(n)
	return b, err
}

// readBytesTracked reads n bytes from slice or stream, returning both the byte slice and
// the transient heap buffer capacity charged to l.memUsed (0 for slice/scratch fast paths)
// so callers that copy out of the staging buffer can release its transient bytes immediately.
func (l *loader) readBytesTracked(n int) ([]byte, int64, error) {
	if l.br == nil {
		if n < 0 || n > len(l.data)-l.off {
			return nil, 0, formatErrf("truncated chunk", "reading %d bytes at offset %d", n, l.off)
		}
		b := l.data[l.off : l.off+n]
		l.off += n
		return b, 0, nil
	}
	if n < 0 {
		return nil, 0, formatErrf("truncated chunk", "reading %d bytes at offset %d", n, l.off)
	}
	if n == 0 {
		return nil, 0, nil
	}
	if n <= len(l.scratch) {
		got, err := io.ReadFull(l.br, l.scratch[:n])
		l.off += got
		if err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return nil, 0, formatErrf("truncated chunk", "reading %d bytes at offset %d", n, l.off)
			}
			return nil, 0, err
		}
		return l.scratch[:n], 0, nil
	}
	// Stream large byte blocks in bounded 32 KiB chunks directly into the growing staging
	// slice so truncated/corrupted streams declaring huge lengths fail at EOF without
	// pre-allocating gigabytes or escaping a separate 32 KiB scratch array.
	const maxChunk = 32768
	if n <= maxChunk {
		if err := l.accountMem(int64(n)); err != nil {
			return nil, 0, err
		}
		out := make([]byte, n)
		got, err := io.ReadFull(l.br, out)
		l.off += got
		if err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return nil, 0, formatErrf("truncated chunk", "reading %d bytes at offset %d", n, l.off)
			}
			return nil, 0, err
		}
		return out, int64(cap(out)), nil
	}
	capCur := maxChunk
	if err := l.accountMem(int64(capCur)); err != nil {
		return nil, 0, err
	}
	out := make([]byte, 0, capCur)
	rem := n
	for rem > 0 {
		want := min(rem, maxChunk)
		if len(out)+want > capCur {
			newCap := min(max(capCur*2, len(out)+want), n)
			if err := l.accountMem(int64(newCap - capCur)); err != nil {
				return nil, 0, err
			}
			next := make([]byte, len(out), newCap)
			copy(next, out)
			out = next
			capCur = newCap
		}
		cur := len(out)
		got, err := io.ReadFull(l.br, out[cur:cur+want])
		out = out[:cur+got]
		l.off += got
		if err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return nil, 0, formatErrf("truncated chunk", "reading %d bytes at offset %d", n, l.off)
			}
			return nil, 0, err
		}
		rem -= got
	}
	return out, int64(capCur), nil
}

func (l *loader) readAlign(align int) error {
	pad := align - (l.off % align)
	if pad < align {
		_, err := l.readBytes(pad)
		return err
	}
	return nil
}

// readVarint decodes Lua 5.5.1's big-endian continuation-bit varint (lundump.c:loadVarint).
// Note: bit 7 == 1 means MORE bytes follow; bit 7 == 0 terminates!
func (l *loader) readVarint(limit uint64) (uint64, error) {
	var x uint64
	lim := limit >> 7
	for {
		b, err := l.readByte()
		if err != nil {
			return 0, err
		}
		if x > lim {
			return 0, formatErrf("integer overflow", "at offset %d", l.off)
		}
		x = (x << 7) | uint64(b&0x7f)
		if (b & 0x80) == 0 {
			return x, nil
		}
	}
}

func (l *loader) readInt() (int, error) {
	v, err := l.readVarint(math.MaxInt32)
	return int(v), err
}

func (l *loader) readSize() (int, error) {
	v, err := l.readVarint(math.MaxInt)
	return int(v), err
}

// readInteger decodes Lua 5.5.1's ZigZag-encoded varint signed int64 (lundump.c:loadInteger).
func (l *loader) readInteger() (int64, error) {
	cx, err := l.readVarint(math.MaxUint64)
	if err != nil {
		return 0, err
	}
	if (cx & 1) != 0 {
		return int64(^(cx >> 1)), nil
	}
	return int64(cx >> 1), nil
}

func (l *loader) readNumber() (float64, error) {
	b, err := l.readBytes(8)
	if err != nil {
		return 0, err
	}
	return math.Float64frombits(binary.LittleEndian.Uint64(b)), nil
}

func (l *loader) checkHeader() error {
	sig, err := l.readBytes(len(luaSignature))
	if err != nil {
		return err
	}
	if string(sig) != luaSignature {
		return formatErr("not a binary chunk", "")
	}
	ver, err := l.readByte()
	if err != nil {
		return err
	}
	if ver != luacVersion {
		return formatErrf("version mismatch", "(got 0x%02x, want 0x%02x)", ver, luacVersion)
	}
	format, err := l.readByte()
	if err != nil {
		return err
	}
	if format != luacFormat {
		return formatErrf("format mismatch", "(got %d)", format)
	}
	ld, err := l.readBytes(len(luacData))
	if err != nil {
		return err
	}
	if string(ld) != luacData {
		return formatErr("corrupted chunk", "LUAC_DATA")
	}
	// int (4 bytes on LP64)
	intSz, err := l.readByte()
	if err != nil {
		return err
	}
	if intSz != 4 {
		return formatErrf("int size mismatch", "(got %d)", intSz)
	}
	ib, err := l.readBytes(4)
	if err != nil {
		return err
	}
	if int32(binary.LittleEndian.Uint32(ib)) != int32(luacInt) {
		return formatErr("int format mismatch", "")
	}
	// Instruction (4 bytes)
	instSz, err := l.readByte()
	if err != nil {
		return err
	}
	if instSz != 4 {
		return formatErrf("instruction size mismatch", "(got %d)", instSz)
	}
	instb, err := l.readBytes(4)
	if err != nil {
		return err
	}
	if binary.LittleEndian.Uint32(instb) != luacInst {
		return formatErr("instruction format mismatch", "")
	}
	// lua_Integer (8 bytes)
	lintSz, err := l.readByte()
	if err != nil {
		return err
	}
	if lintSz != 8 {
		return formatErrf("Lua integer size mismatch", "(got %d)", lintSz)
	}
	lib, err := l.readBytes(8)
	if err != nil {
		return err
	}
	if int64(binary.LittleEndian.Uint64(lib)) != luacInt {
		return formatErr("Lua integer format mismatch", "")
	}
	// lua_Number (8 bytes)
	lnumSz, err := l.readByte()
	if err != nil {
		return err
	}
	if lnumSz != 8 {
		return formatErrf("Lua number size mismatch", "(got %d)", lnumSz)
	}
	lnb, err := l.readBytes(8)
	if err != nil {
		return err
	}
	if math.Float64frombits(binary.LittleEndian.Uint64(lnb)) != luacNum {
		return formatErr("Lua number format mismatch", "")
	}
	return nil
}

// readString decodes Lua 5.5.1's deduplicated string format (lundump.c:loadString).
// Returns (str, ok, err); ok == false means NULL string.
func (l *loader) readString() (string, bool, error) {
	size, err := l.readSize()
	if err != nil {
		return "", false, err
	}
	if size == 0 {
		idx, err := l.readVarint(math.MaxUint64)
		if err != nil {
			return "", false, err
		}
		if idx == 0 {
			return "", false, nil
		}
		if idx > uint64(len(l.strings)) {
			return "", false, formatErrf("invalid string index", "%d (have %d)", idx, len(l.strings))
		}
		return l.strings[idx-1], true, nil
	}
	slen := size - 1
	strSlotBytes := int64(unsafe.Sizeof(""))
	// Match PUC-Rio lundump.c:163-173: short strings (<= 40 B) always go through loadVector
	// ("truncated chunk") and are copied; only long strings (> 40 B) in fixed mode use getaddr
	// ("truncated fixed buffer") and alias caller-owned fixed memory directly.
	if l.fixed && slen > maxShortLen {
		if size > len(l.data)-l.off {
			return "", false, formatErrf("truncated fixed buffer", "reading %d string bytes at offset %d", size, l.off)
		}
		raw := l.data[l.off : l.off+size]
		l.off += size
		if err := l.accountMem(strSlotBytes); err != nil {
			return "", false, err
		}
		s := unsafe.String(&raw[0], slen)
		l.strings = append(l.strings, s)
		return s, true, nil
	}
	// Lua 5.5.1 writes slen + 1 bytes including trailing '\0'.
	raw, rawCap, err := l.readBytesTracked(slen + 1)
	if err != nil {
		return "", false, err
	}
	// Account the retained Go string + l.strings table slot across the transient peak
	// while raw is still live, then immediately release rawCap once string(raw[:slen]) is copied.
	if l.checkMem != nil {
		if err := l.checkMem(l.memUsed + int64(slen) + strSlotBytes); err != nil {
			return "", false, err
		}
	}
	s := string(raw[:slen])
	l.strings = append(l.strings, s)
	if err := l.adjustMem(int64(slen) + strSlotBytes - rawCap); err != nil {
		return "", false, err
	}
	return s, true, nil
}

func (l *loader) readFunction() (*Proto, error) {
	if err := l.accountMem(int64(unsafe.Sizeof(Proto{}))); err != nil {
		return nil, err
	}
	p := &Proto{}
	var err error
	if p.LineDefined, err = l.readInt(); err != nil {
		return nil, err
	}
	if p.LastLineDefined, err = l.readInt(); err != nil {
		return nil, err
	}
	if p.NumParams, err = l.readByte(); err != nil {
		return nil, err
	}
	flag, err := l.readByte()
	if err != nil {
		return nil, err
	}
	p.Flag = flag &^ PFFixed
	if l.fixed {
		p.Flag |= PFFixed
		p.fixedMask |= fixedStrings
	}
	if p.MaxStackSize, err = l.readByte(); err != nil {
		return nil, err
	}

	// Code
	ncode, err := l.readInt()
	if err != nil {
		return nil, err
	}
	if err := l.readAlign(4); err != nil {
		return nil, err
	}
	if l.br == nil {
		if ncode > (len(l.data)-l.off)/4 {
			if l.fixed {
				return nil, formatErrf("truncated fixed buffer", "reading %d instructions", ncode)
			}
			return nil, formatErrf("truncated chunk", "reading %d instructions", ncode)
		}
		if ncode > 0 {
			codeBytes, err := l.readBytes(ncode * 4)
			if err != nil {
				return nil, err
			}
			if l.fixed && isLittleEndian && uintptr(unsafe.Pointer(&codeBytes[0]))%4 == 0 {
				p.Code = unsafe.Slice((*Instruction)(unsafe.Pointer(&codeBytes[0])), ncode)
				p.fixedMask |= fixedCode
			} else {
				if err := l.accountMem(int64(ncode) * 4); err != nil {
					return nil, err
				}
				p.Code = make([]Instruction, ncode)
				for i := range ncode {
					p.Code[i] = Instruction(binary.LittleEndian.Uint32(codeBytes[i*4 : i*4+4]))
				}
			}
		}
	} else if ncode > 0 {
		const batchInsts = 16 // fits in l.scratch (64 B) with zero heap escape
		rem := ncode
		for rem > 0 {
			cnt := min(rem, batchInsts)
			if p.Code, err = growUndumpSlice(l, p.Code, cnt, 16, ncode); err != nil {
				return nil, err
			}
			got, rerr := io.ReadFull(l.br, l.scratch[:cnt*4])
			l.off += got
			if rerr != nil {
				if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
					return nil, formatErrf("truncated chunk", "reading %d instructions", ncode)
				}
				return nil, rerr
			}
			for i := range cnt {
				p.Code = append(p.Code, Instruction(binary.LittleEndian.Uint32(l.scratch[i*4:i*4+4])))
			}
			rem -= cnt
		}
	}

	// Constants
	nconst, err := l.readInt()
	if err != nil {
		return nil, err
	}
	const constStructBytes = int64(unsafe.Sizeof(Constant{}))
	if l.br == nil {
		if nconst > len(l.data)-l.off {
			return nil, formatErrf("truncated chunk", "reading %d constants", nconst)
		}
		if err := l.accountMem(int64(nconst) * constStructBytes); err != nil {
			return nil, err
		}
		p.Consts = make([]Constant, nconst)
	}
	for i := range nconst {
		tag, err := l.readByte()
		if err != nil {
			return nil, err
		}
		if l.br != nil {
			if p.Consts, err = growUndumpSlice(l, p.Consts, 1, 16, nconst); err != nil {
				return nil, err
			}
		}
		var c Constant
		switch tag {
		case luaVNil:
			c = Constant{Kind: ConstNil}
		case luaVFalse:
			c = Constant{Kind: ConstFalse}
		case luaVTrue:
			c = Constant{Kind: ConstTrue}
		case luaVNumFlt:
			f, err := l.readNumber()
			if err != nil {
				return nil, err
			}
			c = Constant{Kind: ConstFloat, Float: f}
		case luaVNumInt:
			iv, err := l.readInteger()
			if err != nil {
				return nil, err
			}
			c = Constant{Kind: ConstInt, Int: iv}
		case luaVShrStr, luaVLngStr:
			s, ok, err := l.readString()
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, formatErr("bad format for constant string", "")
			}
			c = Constant{
				Kind:    ConstString,
				Str:     s,
				IsShort: len(s) <= maxShortLen,
			}
		default:
			return nil, formatErrf("invalid constant", "tag 0x%02x", tag)
		}
		if l.br == nil {
			p.Consts[i] = c
		} else {
			p.Consts = append(p.Consts, c)
		}
	}

	// Upvalues
	nup, err := l.readInt()
	if err != nil {
		return nil, err
	}
	const upvalStructBytes = int64(unsafe.Sizeof(UpvalDesc{}))
	if l.br == nil {
		if nup > (len(l.data)-l.off)/3 {
			return nil, formatErrf("truncated chunk", "reading %d upvalues", nup)
		}
		if err := l.accountMem(int64(nup) * upvalStructBytes); err != nil {
			return nil, err
		}
		p.Upvalues = make([]UpvalDesc, nup)
	}
	for i := range nup {
		var uv UpvalDesc
		if uv.InStack, err = l.readByte(); err != nil {
			return nil, err
		}
		if uv.Idx, err = l.readByte(); err != nil {
			return nil, err
		}
		if uv.Kind, err = l.readByte(); err != nil {
			return nil, err
		}
		if l.br == nil {
			p.Upvalues[i] = uv
		} else {
			if p.Upvalues, err = growUndumpSlice(l, p.Upvalues, 1, 8, nup); err != nil {
				return nil, err
			}
			p.Upvalues = append(p.Upvalues, uv)
		}
	}

	// Sub-protos
	np, err := l.readInt()
	if err != nil {
		return nil, err
	}
	const protoPtrBytes = int64(unsafe.Sizeof((*Proto)(nil)))
	if l.br == nil {
		if np > len(l.data)-l.off {
			return nil, formatErrf("truncated chunk", "reading %d protos", np)
		}
		if err := l.accountMem(int64(np) * protoPtrBytes); err != nil {
			return nil, err
		}
		p.Protos = make([]*Proto, np)
	}
	for i := range np {
		sub, err := l.readFunction()
		if err != nil {
			return nil, err
		}
		if l.br == nil {
			p.Protos[i] = sub
		} else {
			if p.Protos, err = growUndumpSlice(l, p.Protos, 1, 8, np); err != nil {
				return nil, err
			}
			p.Protos = append(p.Protos, sub)
		}
	}

	// Source
	src, hasSrc, err := l.readString()
	if err != nil {
		return nil, err
	}
	p.Source = src
	p.NoSource = !hasSrc

	// Debug info
	nline, err := l.readInt()
	if err != nil {
		return nil, err
	}
	if nline > 0 {
		if l.br == nil {
			if nline > len(l.data)-l.off {
				if l.fixed {
					return nil, formatErrf("truncated fixed buffer", "reading %d lineinfo bytes", nline)
				}
				return nil, formatErrf("truncated chunk", "reading %d lineinfo bytes", nline)
			}
			lb, err := l.readBytes(nline)
			if err != nil {
				return nil, err
			}
			if l.fixed {
				p.LineInfo = unsafe.Slice((*int8)(unsafe.Pointer(&lb[0])), nline)
				p.fixedMask |= fixedLineInfo
			} else {
				if err := l.accountMem(int64(nline)); err != nil {
					return nil, err
				}
				p.LineInfo = make([]int8, nline)
				for i, b := range lb {
					p.LineInfo[i] = int8(b)
				}
			}
		} else {
			const batchLines = 64 // fits in l.scratch (64 B) with zero heap escape
			rem := nline
			for rem > 0 {
				cnt := min(rem, batchLines)
				if p.LineInfo, err = growUndumpSlice(l, p.LineInfo, cnt, 64, nline); err != nil {
					return nil, err
				}
				got, rerr := io.ReadFull(l.br, l.scratch[:cnt])
				l.off += got
				if rerr != nil {
					if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
						return nil, formatErrf("truncated chunk", "reading %d lineinfo bytes", nline)
					}
					return nil, rerr
				}
				for i := range cnt {
					p.LineInfo = append(p.LineInfo, int8(l.scratch[i]))
				}
				rem -= cnt
			}
		}
	}
	nabs, err := l.readInt()
	if err != nil {
		return nil, err
	}
	if nabs > 0 {
		if err := l.readAlign(4); err != nil {
			return nil, err
		}
		if l.br == nil {
			if nabs > (len(l.data)-l.off)/8 {
				if l.fixed {
					return nil, formatErrf("truncated fixed buffer", "reading %d abslineinfo entries", nabs)
				}
				return nil, formatErrf("truncated chunk", "reading %d abslineinfo entries", nabs)
			}
			ab, err := l.readBytes(nabs * 8)
			if err != nil {
				return nil, err
			}
			if l.fixed && isLittleEndian && uintptr(unsafe.Pointer(&ab[0]))%4 == 0 {
				p.AbsLineInfo = unsafe.Slice((*AbsLineInfo)(unsafe.Pointer(&ab[0])), nabs)
				p.fixedMask |= fixedAbsLineInfo
			} else {
				if err := l.accountMem(int64(nabs) * 8); err != nil {
					return nil, err
				}
				p.AbsLineInfo = make([]AbsLineInfo, nabs)
				for i := range nabs {
					p.AbsLineInfo[i] = AbsLineInfo{
						PC:   int32(binary.LittleEndian.Uint32(ab[i*8 : i*8+4])),
						Line: int32(binary.LittleEndian.Uint32(ab[i*8+4 : i*8+8])),
					}
				}
			}
		} else {
			const batchAbs = 8 // 64 B fits in l.scratch with zero heap escape
			rem := nabs
			for rem > 0 {
				cnt := min(rem, batchAbs)
				if p.AbsLineInfo, err = growUndumpSlice(l, p.AbsLineInfo, cnt, 8, nabs); err != nil {
					return nil, err
				}
				got, rerr := io.ReadFull(l.br, l.scratch[:cnt*8])
				l.off += got
				if rerr != nil {
					if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
						return nil, formatErrf("truncated chunk", "reading %d abslineinfo entries", nabs)
					}
					return nil, rerr
				}
				for i := range cnt {
					p.AbsLineInfo = append(p.AbsLineInfo, AbsLineInfo{
						PC:   int32(binary.LittleEndian.Uint32(l.scratch[i*8 : i*8+4])),
						Line: int32(binary.LittleEndian.Uint32(l.scratch[i*8+4 : i*8+8])),
					})
				}
				rem -= cnt
			}
		}
	}
	nloc, err := l.readInt()
	if err != nil {
		return nil, err
	}
	const locVarStructBytes = int64(unsafe.Sizeof(LocVar{}))
	if l.br == nil {
		if nloc > len(l.data)-l.off {
			return nil, formatErrf("truncated chunk", "reading %d locals", nloc)
		}
		if err := l.accountMem(int64(nloc) * locVarStructBytes); err != nil {
			return nil, err
		}
		p.LocVars = make([]LocVar, nloc)
	}
	for i := range nloc {
		name, hasStr, err := l.readString()
		if err != nil {
			return nil, err
		}
		startPC, err := l.readInt()
		if err != nil {
			return nil, err
		}
		endPC, err := l.readInt()
		if err != nil {
			return nil, err
		}
		lv := LocVar{Name: name, EmptyName: hasStr && name == "", StartPC: startPC, EndPC: endPC}
		if l.br == nil {
			p.LocVars[i] = lv
		} else {
			if p.LocVars, err = growUndumpSlice(l, p.LocVars, 1, 8, nloc); err != nil {
				return nil, err
			}
			p.LocVars = append(p.LocVars, lv)
		}
	}
	nupNames, err := l.readInt()
	if err != nil {
		return nil, err
	}
	if nupNames != 0 {
		// Match PUC-Rio lundump.c:loadDebug: any non-zero count means len(p.Upvalues) names follow.
		nupNames = len(p.Upvalues)
		for i := range nupNames {
			name, hasStr, err := l.readString()
			if err != nil {
				return nil, err
			}
			p.Upvalues[i].Name = name
			p.Upvalues[i].EmptyName = hasStr && name == ""
		}
	}
	return p, nil
}
