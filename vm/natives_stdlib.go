package vm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/internal/luastdlib"
)

func captureToValue(s *State, c luastdlib.CaptureVal, srcLen int) (Value, error) {
	if c.IsPos {
		return IntValue(c.Pos), nil
	}
	str := c.Str
	if len(str) > maxShortStringLen && len(str) < srcLen {
		var err error
		str, err = s.cloneStringWithCancel(str)
		if err != nil {
			return NilValue(), err
		}
	}
	ls, err := s.TryIntern(str)
	if err != nil {
		return NilValue(), err
	}
	return StringValue(ls), nil
}

// capturesToValuesRooted converts pattern captures into Lua Values, rooting accumulated
// values on the active thread stack whenever a memory limit is active and multiple captures
// are converted so emergency GC during a later capture still accounts for earlier strings.
func (s *State) capturesToValuesRooted(caps []luastdlib.CaptureVal, srcLen int, prefix ...Value) ([]Value, error) {
	total := len(prefix) + len(caps)
	if total == 0 {
		return nil, nil
	}
	if len(caps) == 0 {
		// Pure integer/index return (e.g. string.find without captures) performs zero Lua heap
		// allocations and writes directly to the caller's existing stack frame (lstrlib.c).
		return prefix, nil
	}
	if s.memCtrl && len(caps) > 1 {
		th := s.cur()
		savedTop := th.top
		baseTop := savedTop
		frames := th.framesSlice(s.arena)
		for fi := range th.nframe {
			cf := &frames[fi]
			if cl := s.frameClosure(cf); cl != nil {
				if end := cf.base + int(s.boundProtoOf(cl).maxStack); end > baseTop {
					baseTop = end
				}
			}
		}
		if err := s.ensureStackWithRoots(th, baseTop+total+2, NilValue(), prefix); err != nil {
			return nil, err
		}
		written := 0
		defer func() {
			if written > 0 {
				fillNil(th.stackSlice(s.arena)[baseTop : baseTop+written])
			}
			th.top = savedTop
		}()
		for _, pv := range prefix {
			th.stackSlice(s.arena)[baseTop+written] = pv
			written++
		}
		th.top = baseTop + written
		for _, c := range caps {
			cv, cerr := captureToValue(s, c, srcLen)
			if cerr != nil {
				return nil, cerr
			}
			th.stackSlice(s.arena)[baseTop+written] = cv
			written++
			th.top = baseTop + written
		}
		out := make([]Value, written)
		copy(out, th.stackSlice(s.arena)[baseTop:baseTop+written])
		return out, nil
	}
	out := make([]Value, total)
	copy(out, prefix)
	for i, c := range caps {
		cv, cerr := captureToValue(s, c, srcLen)
		if cerr != nil {
			return nil, cerr
		}
		out[len(prefix)+i] = cv
	}
	return out, nil
}

func nativeStringFind(s *State, args []Value) ([]Value, error) {
	str, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	pat, err := s.CheckString(args, 2)
	if err != nil {
		return nil, err
	}
	initInt, err := s.OptInt(args, 3, 1)
	if err != nil {
		return nil, err
	}
	plain := len(args) >= 4 && !args[3].isFalsy()
	start, end, caps, found, err := luastdlib.FindWithCancel(str, pat, int(initInt), plain, s.nativeCancelFunc())
	if err != nil {
		return nil, err
	}
	if !found {
		return []Value{NilValue()}, nil
	}
	return s.capturesToValuesRooted(caps, len(str), IntValue(int64(start)), IntValue(int64(end)))
}

func nativeStringMatch(s *State, args []Value) ([]Value, error) {
	str, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	pat, err := s.CheckString(args, 2)
	if err != nil {
		return nil, err
	}
	initInt, err := s.OptInt(args, 3, 1)
	if err != nil {
		return nil, err
	}
	caps, found, err := luastdlib.MatchWithCancel(str, pat, int(initInt), s.nativeCancelFunc())
	if err != nil {
		return nil, err
	}
	if !found {
		return []Value{NilValue()}, nil
	}
	return s.capturesToValuesRooted(caps, len(str))
}

// gmatchState is the Go payload of the gmatch iterator's state userdata (upvalue #3).
type gmatchState struct {
	it     *luastdlib.GMatchIter
	srcLen int
}

func nativeStringGMatch(s *State, args []Value) ([]Value, error) {
	str, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	pat, err := s.CheckString(args, 2)
	if err != nil {
		return nil, err
	}
	initInt, err := s.OptInt(args, 3, 1)
	if err != nil {
		return nil, err
	}
	var strVal Value
	var pinIDs []int
	defer func() {
		for _, id := range pinIDs {
			s.Unref(id)
		}
	}()
	if args[0].IsString() {
		strVal = args[0]
	} else {
		ls, ierr := s.TryIntern(str)
		if ierr != nil {
			return nil, ierr
		}
		strVal = StringValue(ls)
		str = s.StringOf(ls)
		if s.memCtrl {
			pinIDs = append(pinIDs, s.Ref(strVal))
		}
	}
	var patVal Value
	if args[1].IsString() {
		patVal = args[1]
	} else {
		ls, ierr := s.TryIntern(pat)
		if ierr != nil {
			return nil, ierr
		}
		patVal = StringValue(ls)
		pat = s.StringOf(ls)
		if s.memCtrl {
			pinIDs = append(pinIDs, s.Ref(patVal))
		}
	}
	if err := s.checkMem(s.gmatchPreallocBytes()); err != nil {
		return nil, err
	}
	it := luastdlib.GMatchWithCancel(str, pat, int(initInt), s.dynamicNativeCancelFunc())
	// Trace subject and pattern through immutable internal gcRefs so extracting upvalue #3
	// via debug.getupvalue(iter, 3) still accounts for both retained strings under memLimit
	// without exposing or allowing mutation via debug.getuservalue/setuservalue.
	stateUD, uerr := s.TryNewUserdata(&gmatchState{it: it, srcLen: len(str)}, 0)
	if uerr != nil {
		return nil, uerr
	}
	if err := s.SetUserdataGCRefs(s.asUserdata(stateUD), []Value{strVal, patVal}); err != nil {
		return nil, s.memError()
	}
	var selfVal Value
	fn := &NativeFunc{
		Name:        "gmatch_iter",
		NumUpvals:   3,
		Collectable: true,
		upvals:      []Value{strVal, patVal, stateUD},
		Fn: func(s *State, _ []Value) ([]Value, error) {
			var gs *gmatchState
			if uv, ok := s.nativeUpvalGet(selfVal, 2); ok && uv.IsUserdata() {
				gs, _ = s.UserdataData[*gmatchState](s.asUserdata(uv))
			}
			if gs == nil {
				return nil, fmt.Errorf("bad gmatch iterator state")
			}
			caps, ok, err := gs.it.Next()
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, nil
			}
			return s.capturesToValuesRooted(caps, gs.srcLen)
		},
	}
	val, nerr := s.allocDynNative(fn)
	if nerr != nil {
		return nil, s.memError()
	}
	selfVal = val
	return []Value{val}, nil
}

func nativeStringGSub(s *State, args []Value) ([]Value, error) {
	str, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	pat, err := s.CheckString(args, 2)
	if err != nil {
		return nil, err
	}
	// lstrlib.c:958-966 checks arg #4 (max_s) BEFORE arg #3 (replacement type).
	maxS, err := s.OptInt(args, 4, int64(len(str))+1)
	if err != nil {
		return nil, err
	}
	repl := argAt(args, 3)
	okRepl := repl.IsString() || repl.IsNumber() || repl.IsFunction() || repl.IsTable()
	if err := s.ArgExpected(okRepl, args, 3, "string/function/table"); err != nil {
		return nil, err
	}
	maxRepl := len(str) + 1
	if maxS <= 0 {
		maxRepl = 0
	} else if maxS < int64(maxRepl) {
		maxRepl = int(maxS)
	}

	if s.memCtrl && args[0].IsString() {
		mark := s.PinTempMark()
		s.PinTemp(args[0])
		defer s.UnpinTemp(mark)
	}
	var b Buffer
	b.init(s)
	defer b.Close()

	var count int
	var changed bool
	cancelFn := s.nativeCancelFunc()
	switch {
	case repl.IsString() || repl.IsNumber():
		var replStr string
		if repl.IsString() {
			replStr = s.strOf(repl)
		} else {
			replStr = s.FormatValue(repl)
		}
		count, changed, err = luastdlib.GSubStringTo(&b, str, pat, replStr, maxRepl, cancelFn)
	case repl.IsTable():
		count, changed, err = luastdlib.GSubTableTo(&b, str, pat, func(key luastdlib.CaptureVal) (string, bool, error) {
			kv, kerr := captureToValue(s, key, len(str))
			if kerr != nil {
				return "", false, kerr
			}
			var val Value
			t := s.asTable(repl)
			if herr := s.ensureLookupKeyHash(t, kv); herr != nil {
				return "", false, herr
			}
			val = t.RawGet(s, kv)
			if val.IsNil() && t.hasMeta() {
				var gerr error
				val, gerr = s.finishGet(repl, kv)
				if gerr != nil {
					return "", false, gerr
				}
			}
			if val.isFalsy() {
				return "", false, nil
			}
			if val.IsString() || val.IsNumber() {
				return s.FormatValue(val), true, nil
			}
			return "", false, s.auxErrorf("invalid replacement value (a %s)", val.TypeName())
		}, maxRepl, cancelFn)
	case repl.IsFunction():
		// Match PUC-Rio lstrlib.c:str_gsub (luaL_buffinit pushes a buffer placeholder userdata
		// right after gsub's arguments so debug.getlocal sees the 4th temporary slot, RC12 gl.Cstr).
		th := s.cur()
		savedTop := th.top
		bufSlot := -1
		if th.nframe > 0 {
			if cf := &th.framesSlice(s.arena)[th.nframe-1]; cf.kind == frameNative {
				bufSlot = cf.base + len(args)
				if serr := th.ensureStack(s, bufSlot+4); serr != nil {
					return nil, serr
				}
				th.stackSlice(s.arena)[bufSlot] = LightUDValue(nil)
				th.top = bufSlot + 1
			}
		}
		defer func() {
			if bufSlot >= 0 {
				if st := th.stackSlice(s.arena); bufSlot < len(st) {
					st[bufSlot] = NilValue()
				}
				th.top = savedTop
			}
		}()
		count, changed, err = luastdlib.GSubTo(&b, str, pat, func(caps []luastdlib.CaptureVal) (string, bool, error) {
			if bufSlot >= 0 {
				th.top = bufSlot + 1
			}
			cargs, cerr := s.capturesToValuesRooted(caps, len(str))
			if cerr != nil {
				return "", false, cerr
			}
			res, cerr := s.Call(repl, cargs...)
			if cerr != nil {
				return "", false, cerr
			}
			if len(res) == 0 || res[0].isFalsy() {
				return "", false, nil
			}
			if res[0].IsString() || res[0].IsNumber() {
				return s.FormatValue(res[0]), true, nil
			}
			return "", false, s.auxErrorf("invalid replacement value (a %s)", res[0].TypeName())
		}, maxRepl, cancelFn)
	}
	if err != nil {
		return nil, err
	}
	if !changed {
		if args[0].IsString() {
			return []Value{args[0], IntValue(int64(count))}, nil
		}
		ls, ierr := s.TryIntern(str)
		if ierr != nil {
			return nil, ierr
		}
		return []Value{StringValue(ls), IntValue(int64(count))}, nil
	}
	v, err := b.Result()
	if err != nil {
		return nil, err
	}
	return []Value{v, IntValue(int64(count))}, nil
}

func (s *State) translatePackErr(err error) error {
	if isUncatchableErr(err) {
		return err
	}
	var le *LuaError
	if errors.As(err, &le) {
		return err
	}
	var pae *luastdlib.PackArgError
	if errors.As(err, &pae) {
		return s.ArgError(pae.Arg, pae.Msg)
	}
	return s.Errorf("%s", err.Error())
}

func clearCancel(dst []byte, cancelFn func() error) error {
	if cancelFn == nil || len(dst) <= strCloneCancelChunk {
		clear(dst)
		return nil
	}
	for len(dst) > 0 {
		n := min(len(dst), strCloneCancelChunk)
		clear(dst[:n])
		dst = dst[n:]
		if err := cancelFn(); err != nil {
			return err
		}
	}
	return nil
}

func nativeStringPack(s *State, args []Value) ([]Value, error) {
	fmtStr, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	cancelFn := s.nativeCancelFunc()
	if cancelFn != nil {
		if nul, cerr := indexByteWithCancel(fmtStr, 0, cancelFn); cerr != nil {
			return nil, cerr
		} else if nul >= 0 {
			fmtStr = fmtStr[:nul]
		}
	} else {
		fmtStr = CutAtNUL(fmtStr)
	}

	// lstrlib.c:1624 pushes a nil sentinel right after arguments to separate them
	// from the string buffer, so the first missing pack argument reports "got nil".
	var packArgsBuf [16]Value
	var packArgs []Value
	if len(args) < len(packArgsBuf) {
		packArgs = packArgsBuf[:len(args)+1]
	} else {
		packArgs = make([]Value, len(args)+1)
	}
	copy(packArgs, args)
	packArgs[len(args)] = NilValue()

	var b Buffer
	b.init(s)
	defer b.Close()

	h := luastdlib.NewPackHeader()
	arg := 1
	var totalSize uint64
	pos := 0
	var steps int64

	for pos < len(fmtStr) {
		steps++
		if cancelFn != nil && (steps&1023) == 0 {
			if cerr := cancelFn(); cerr != nil {
				return nil, cerr
			}
		}
		opt, size, nToAlign, nextPos, derr := luastdlib.PackGetDetails(&h, totalSize, fmtStr, pos)
		if derr != nil {
			return nil, s.translatePackErr(derr)
		}
		pos = nextPos
		if err := s.ArgCheck(size <= uint64(maxLuaSize)-nToAlign && size+nToAlign <= uint64(maxLuaSize)-totalSize, arg, "result too long"); err != nil {
			return nil, err
		}
		totalSize += nToAlign + size
		for range nToAlign {
			if err := b.WriteByte(0); err != nil {
				return nil, err
			}
		}
		arg++
		switch opt {
		case luastdlib.PackOptInt:
			n, err := s.CheckInt(packArgs, arg)
			if err != nil {
				return nil, err
			}
			if size < luastdlib.PackSizeLuaInt {
				lim := int64(1) << (size*8 - 1)
				if err := s.ArgCheck(-lim <= n && n < lim, arg, "integer overflow"); err != nil {
					return nil, err
				}
			}
			dst, err := b.PrepSize(int(size))
			if err != nil {
				return nil, err
			}
			luastdlib.EncodePackInt(dst, uint64(n), h.IsLittle, int(size), n < 0)
			b.CommitSize(int(size))

		case luastdlib.PackOptUint:
			n, err := s.CheckInt(packArgs, arg)
			if err != nil {
				return nil, err
			}
			if size < luastdlib.PackSizeLuaInt {
				if err := s.ArgCheck(uint64(n) < (uint64(1)<<(size*8)), arg, "unsigned overflow"); err != nil {
					return nil, err
				}
			}
			dst, err := b.PrepSize(int(size))
			if err != nil {
				return nil, err
			}
			luastdlib.EncodePackInt(dst, uint64(n), h.IsLittle, int(size), false)
			b.CommitSize(int(size))

		case luastdlib.PackOptFloat:
			f, err := s.CheckNumber(packArgs, arg)
			if err != nil {
				return nil, err
			}
			dst, err := b.PrepSize(4)
			if err != nil {
				return nil, err
			}
			bits := math.Float32bits(float32(f))
			if h.IsLittle {
				binary.LittleEndian.PutUint32(dst, bits)
			} else {
				binary.BigEndian.PutUint32(dst, bits)
			}
			b.CommitSize(4)

		case luastdlib.PackOptNumber, luastdlib.PackOptDouble:
			f, err := s.CheckNumber(packArgs, arg)
			if err != nil {
				return nil, err
			}
			dst, err := b.PrepSize(8)
			if err != nil {
				return nil, err
			}
			bits := math.Float64bits(f)
			if h.IsLittle {
				binary.LittleEndian.PutUint64(dst, bits)
			} else {
				binary.BigEndian.PutUint64(dst, bits)
			}
			b.CommitSize(8)

		case luastdlib.PackOptChar:
			str, err := s.CheckString(packArgs, arg)
			if err != nil {
				return nil, err
			}
			if err := s.ArgCheck(uint64(len(str)) <= size, arg, "string longer than given size"); err != nil {
				return nil, err
			}
			if _, err := b.WriteString(str); err != nil {
				return nil, err
			}
			if pad := size - uint64(len(str)); pad > 0 {
				dst, err := b.PrepSize(int(pad))
				if err != nil {
					return nil, err
				}
				if err := clearCancel(dst, cancelFn); err != nil {
					return nil, err
				}
				b.CommitSize(int(pad))
			}

		case luastdlib.PackOptString:
			str, err := s.CheckString(packArgs, arg)
			if err != nil {
				return nil, err
			}
			slen := uint64(len(str))
			if err := s.ArgCheck(size >= luastdlib.PackSizeLuaInt || slen < (uint64(1)<<(size*8)), arg, "string length does not fit in given size"); err != nil {
				return nil, err
			}
			dst, err := b.PrepSize(int(size))
			if err != nil {
				return nil, err
			}
			luastdlib.EncodePackInt(dst, slen, h.IsLittle, int(size), false)
			b.CommitSize(int(size))
			if _, err := b.WriteString(str); err != nil {
				return nil, err
			}
			totalSize += slen

		case luastdlib.PackOptZstr:
			str, err := s.CheckString(packArgs, arg)
			if err != nil {
				return nil, err
			}
			var nul int
			if cancelFn != nil {
				nul, err = indexByteWithCancel(str, 0, cancelFn)
				if err != nil {
					return nil, err
				}
			} else {
				nul = strings.IndexByte(str, 0)
			}
			if err := s.ArgCheck(nul < 0, arg, "string contains zeros"); err != nil {
				return nil, err
			}
			if _, err := b.WriteString(str); err != nil {
				return nil, err
			}
			if err := b.WriteByte(0); err != nil {
				return nil, err
			}
			totalSize += uint64(len(str)) + 1

		case luastdlib.PackOptPadding:
			if err := b.WriteByte(0); err != nil {
				return nil, err
			}
			arg--
		case luastdlib.PackOptPaddAlign, luastdlib.PackOptNop:
			arg--
		}
	}
	v, err := b.Result()
	if err != nil {
		return nil, err
	}
	return []Value{v}, nil
}

func nativeStringUnpack(s *State, args []Value) ([]Value, error) {
	fmtStr, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	data, err := s.CheckString(args, 2)
	if err != nil {
		return nil, err
	}
	initPos, err := s.OptInt(args, 3, 1)
	if err != nil {
		return nil, err
	}
	cancelFn := s.nativeCancelFunc()
	if cancelFn != nil {
		if nul, cerr := indexByteWithCancel(fmtStr, 0, cancelFn); cerr != nil {
			return nil, cerr
		} else if nul >= 0 {
			fmtStr = fmtStr[:nul]
		}
	} else {
		fmtStr = CutAtNUL(fmtStr)
	}
	startPos := luastdlib.PosRelatI(initPos, len(data)) - 1
	if err := s.ArgCheck(startPos <= len(data), 3, "initial position out of string"); err != nil {
		return nil, err
	}

	runUnpack := func(emit func(luastdlib.PackValue) error) (int64, error) {
		h := luastdlib.NewPackHeader()
		pos := startPos
		fpos := 0
		var steps int64
		for fpos < len(fmtStr) {
			steps++
			if cancelFn != nil && (steps&1023) == 0 {
				if cerr := cancelFn(); cerr != nil {
					return 0, cerr
				}
			}
			opt, size, nToAlign, nextPos, derr := luastdlib.PackGetDetails(&h, uint64(pos), fmtStr, fpos)
			if derr != nil {
				return 0, s.translatePackErr(derr)
			}
			fpos = nextPos
			rem := uint64(len(data) - pos)
			if err := s.ArgCheck(nToAlign <= rem && size <= rem-nToAlign, 2, "data string too short"); err != nil {
				return 0, err
			}
			pos += int(nToAlign)

			switch opt {
			case luastdlib.PackOptInt, luastdlib.PackOptUint:
				val, derr := luastdlib.DecodePackInt(data[pos:pos+int(size)], h.IsLittle, int(size), opt == luastdlib.PackOptInt)
				if derr != nil {
					return 0, s.translatePackErr(derr)
				}
				if err := emit(luastdlib.PackIntVal(val)); err != nil {
					return 0, err
				}

			case luastdlib.PackOptFloat:
				var bits uint32
				if h.IsLittle {
					bits = binary.LittleEndian.Uint32([]byte(data[pos : pos+4]))
				} else {
					bits = binary.BigEndian.Uint32([]byte(data[pos : pos+4]))
				}
				if err := emit(luastdlib.PackFloatVal(float64(math.Float32frombits(bits)))); err != nil {
					return 0, err
				}

			case luastdlib.PackOptNumber, luastdlib.PackOptDouble:
				var bits uint64
				if h.IsLittle {
					bits = binary.LittleEndian.Uint64([]byte(data[pos : pos+8]))
				} else {
					bits = binary.BigEndian.Uint64([]byte(data[pos : pos+8]))
				}
				if err := emit(luastdlib.PackFloatVal(math.Float64frombits(bits))); err != nil {
					return 0, err
				}

			case luastdlib.PackOptChar:
				if err := emit(luastdlib.PackStringVal(data[pos : pos+int(size)])); err != nil {
					return 0, err
				}

			case luastdlib.PackOptString:
				rawLen, derr := luastdlib.DecodePackInt(data[pos:pos+int(size)], h.IsLittle, int(size), false)
				if derr != nil {
					return 0, s.translatePackErr(derr)
				}
				slen := uint64(rawLen)
				avail := uint64(len(data) - pos - int(size))
				if err := s.ArgCheck(slen <= avail, 2, "data string too short"); err != nil {
					return 0, err
				}
				start := pos + int(size)
				if err := emit(luastdlib.PackStringVal(data[start : start+int(slen)])); err != nil {
					return 0, err
				}
				pos += int(slen)

			case luastdlib.PackOptZstr:
				var idx int
				if cancelFn != nil {
					var cerr error
					idx, cerr = indexByteWithCancel(data[pos:], 0, cancelFn)
					if cerr != nil {
						return 0, cerr
					}
				} else {
					idx = strings.IndexByte(data[pos:], 0)
				}
				if err := s.ArgCheck(idx >= 0, 2, "unfinished string for format 'z'"); err != nil {
					return 0, err
				}
				if err := emit(luastdlib.PackStringVal(data[pos : pos+idx])); err != nil {
					return 0, err
				}
				pos += idx + 1

			case luastdlib.PackOptPaddAlign, luastdlib.PackOptPadding, luastdlib.PackOptNop:
			}
			pos += int(size)
		}
		return int64(pos) + 1, nil
	}

	// Pass 1: validate format/data and count decoded outputs with zero slice allocations,
	// enforcing stack limits, memLimit, and cancellation controls before allocating.
	var count int64
	var strBytes int64
	nextPos, err := runUnpack(func(pv luastdlib.PackValue) error {
		count++
		if count >= int64(maxStackSlots) {
			return s.auxError("stack overflow (too many results)")
		}
		if err := s.CheckStackMsg(int(count)+1, "too many results"); err != nil {
			return err
		}
		if s.memCtrl {
			checkNow := (count & 63) == 0
			if pv.Kind == luastdlib.PackString {
				if _, exists := s.intern.lookupExistingShort(pv.Str); !exists {
					strBytes += stringAllocBytes(int64(len(pv.Str)))
					checkNow = true
				}
			}
			if checkNow {
				if err := s.checkMem((count+1)*16 + strBytes); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if s.memCtrl {
		if err := s.checkMem((count+1)*16 + strBytes); err != nil {
			return nil, err
		}
	}
	// Pass 2: fill a single exact-sized []Value slice (rooting on the active thread stack
	// when strings are interned under a memory limit so emergency GC recounts earlier strings).
	nOut := int(count) + 1
	if s.memCtrl && strBytes > 0 {
		th := s.cur()
		savedTop := th.top
		baseTop := savedTop
		frames := th.framesSlice(s.arena)
		for fi := range th.nframe {
			cf := &frames[fi]
			if cl := s.frameClosure(cf); cl != nil {
				if end := cf.base + int(s.boundProtoOf(cl).maxStack); end > baseTop {
					baseTop = end
				}
			}
		}
		if err := th.ensureStack(s, baseTop+nOut+2); err != nil {
			return nil, err
		}
		written := 0
		defer func() {
			if written > 0 {
				fillNil(th.stackSlice(s.arena)[baseTop : baseTop+written])
			}
			th.top = savedTop
		}()
		_, err = runUnpack(func(pv luastdlib.PackValue) error {
			var v Value
			switch pv.Kind {
			case luastdlib.PackInt:
				v = IntValue(pv.Int)
			case luastdlib.PackFloat:
				v = FloatValue(pv.Flt)
			case luastdlib.PackString:
				str := pv.Str
				if len(str) > maxShortStringLen && len(str) < len(data) {
					var cerr error
					str, cerr = s.cloneStringWithCancel(str)
					if cerr != nil {
						return cerr
					}
				}
				ls, ierr := s.TryIntern(str)
				if ierr != nil {
					return ierr
				}
				v = StringValue(ls)
			}
			th.stackSlice(s.arena)[baseTop+written] = v
			written++
			th.top = baseTop + written
			return nil
		})
		if err != nil {
			return nil, err
		}
		th.stackSlice(s.arena)[baseTop+written] = IntValue(nextPos)
		written++
		th.top = baseTop + written
		out := make([]Value, written)
		copy(out, th.stackSlice(s.arena)[baseTop:baseTop+written])
		return out, nil
	}
	out := make([]Value, nOut)
	idx := 0
	_, err = runUnpack(func(pv luastdlib.PackValue) error {
		switch pv.Kind {
		case luastdlib.PackInt:
			out[idx] = IntValue(pv.Int)
		case luastdlib.PackFloat:
			out[idx] = FloatValue(pv.Flt)
		case luastdlib.PackString:
			str := pv.Str
			if len(str) > maxShortStringLen && len(str) < len(data) {
				var cerr error
				str, cerr = s.cloneStringWithCancel(str)
				if cerr != nil {
					return cerr
				}
			}
			ls, ierr := s.TryIntern(str)
			if ierr != nil {
				return ierr
			}
			out[idx] = StringValue(ls)
		}
		idx++
		return nil
	})
	if err != nil {
		return nil, err
	}
	out[idx] = IntValue(nextPos)
	return out, nil
}

func nativeStringPackSize(s *State, args []Value) ([]Value, error) {
	fmtStr, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	cancelFn := s.nativeCancelFunc()
	if cancelFn != nil {
		if nul, cerr := indexByteWithCancel(fmtStr, 0, cancelFn); cerr != nil {
			return nil, cerr
		} else if nul >= 0 {
			fmtStr = fmtStr[:nul]
		}
	}
	sz, err := luastdlib.PackSizeWithCancel(fmtStr, cancelFn)
	if err != nil {
		return nil, s.translatePackErr(err)
	}
	return []Value{IntValue(sz)}, nil
}

func nativeStringFormatStdlib(s *State, args []Value) ([]Value, error) {
	fmtStr, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	cancelFn := s.nativeCancelFunc()
	var b Buffer
	b.init(s)
	defer b.Close()

	var scratch strings.Builder
	arg := 1
	top := len(args)
	i := 0
	for i < len(fmtStr) {
		if cancelFn != nil && i > 0 && (i&4095) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
		if fmtStr[i] != '%' {
			if err := b.WriteByte(fmtStr[i]); err != nil {
				return nil, err
			}
			i++
			continue
		}
		i++
		if i < len(fmtStr) && fmtStr[i] == '%' {
			if err := b.WriteByte('%'); err != nil {
				return nil, err
			}
			i++
			continue
		}
		// lstrlib.c:1302-1303: check missing argument before scanning spec.
		arg++
		if arg > top {
			return nil, s.ArgError(arg, "no value")
		}
		form, nextPos, ferr := luastdlib.ScanFormatSpec(fmtStr, i)
		if ferr != nil {
			return nil, s.auxError(ferr.Error())
		}
		i = nextPos
		spec := byte(0)
		if len(form) >= 2 {
			spec = form[len(form)-1]
		}
		switch spec {
		case 'c':
			pf, err := luastdlib.CheckAndParseFormat(form, luastdlib.FmtFlagsC, false)
			if err != nil {
				return nil, s.auxError(err.Error())
			}
			n, err := s.CheckInt(args, arg)
			if err != nil {
				return nil, err
			}
			scratch.Reset()
			luastdlib.WritePadded(&scratch, "", string([]byte{byte(n)}), pf.Width, pf.FlagMinus, false)
			if _, err := b.WriteString(scratch.String()); err != nil {
				return nil, err
			}

		case 'd', 'i', 'u', 'o', 'x', 'X':
			// lstrlib.c:1320-1321: checkinteger before checkformat.
			n, err := s.CheckInt(args, arg)
			if err != nil {
				return nil, err
			}
			var flags string
			switch spec {
			case 'd', 'i':
				flags = luastdlib.FmtFlagsI
			case 'u':
				flags = luastdlib.FmtFlagsU
			default:
				flags = luastdlib.FmtFlagsX
			}
			pf, err := luastdlib.CheckAndParseFormat(form, flags, true)
			if err != nil {
				return nil, s.auxError(err.Error())
			}
			scratch.Reset()
			luastdlib.FormatInteger(&scratch, pf, n)
			if _, err := b.WriteString(scratch.String()); err != nil {
				return nil, err
			}

		case 'a', 'A':
			// lstrlib.c:1327-1330: checkformat before checknumber.
			pf, err := luastdlib.CheckAndParseFormat(form, luastdlib.FmtFlagsF, true)
			if err != nil {
				return nil, s.auxError(err.Error())
			}
			f, err := s.CheckNumber(args, arg)
			if err != nil {
				return nil, err
			}
			scratch.Reset()
			luastdlib.FormatHexFloat(&scratch, pf, f)
			if _, err := b.WriteString(scratch.String()); err != nil {
				return nil, err
			}

		case 'f', 'e', 'E', 'g', 'G':
			// lstrlib.c:1337-1338: checknumber before checkformat.
			f, err := s.CheckNumber(args, arg)
			if err != nil {
				return nil, err
			}
			pf, err := luastdlib.CheckAndParseFormat(form, luastdlib.FmtFlagsF, true)
			if err != nil {
				return nil, s.auxError(err.Error())
			}
			scratch.Reset()
			luastdlib.FormatDecFloat(&scratch, pf, f)
			if _, err := b.WriteString(scratch.String()); err != nil {
				return nil, err
			}

		case 'p':
			pf, err := luastdlib.CheckAndParseFormat(form, luastdlib.FmtFlagsC, false)
			if err != nil {
				return nil, s.auxError(err.Error())
			}
			v := args[arg-1]
			var ps string
			if addr := s.valueAddr(v); addr != 0 {
				ps = "0x" + strconv.FormatUint(uint64(addr), 16)
			} else {
				ps = "(null)"
			}
			scratch.Reset()
			luastdlib.WritePadded(&scratch, "", ps, pf.Width, pf.FlagMinus, false)
			if _, err := b.WriteString(scratch.String()); err != nil {
				return nil, err
			}

		case 'q':
			if len(form) != 2 {
				return nil, s.auxError("specifier '%q' cannot have modifiers")
			}
			if cancelFn != nil {
				if err := cancelFn(); err != nil {
					return nil, err
				}
			}
			v := args[arg-1]
			switch {
			case v.IsString():
				var mark int
				if s.memCtrl {
					mark = s.PinTempMark()
					s.PinTemp(v)
				}
				err := luastdlib.WriteQuotedString(&b, s.strOf(v), cancelFn)
				if s.memCtrl {
					s.UnpinTemp(mark)
				}
				if err != nil {
					return nil, err
				}
			case v.isInt():
				n := v.intVal()
				if n == math.MinInt64 {
					if _, err := b.WriteString("0x8000000000000000"); err != nil {
						return nil, err
					}
				} else {
					if _, err := b.WriteString(strconv.FormatInt(n, 10)); err != nil {
						return nil, err
					}
				}
			case v.IsFloat():
				f := v.floatVal()
				switch {
				case math.IsInf(f, 1):
					if _, err := b.WriteString("1e9999"); err != nil {
						return nil, err
					}
				case math.IsInf(f, -1):
					if _, err := b.WriteString("-1e9999"); err != nil {
						return nil, err
					}
				case math.IsNaN(f):
					if _, err := b.WriteString("(0/0)"); err != nil {
						return nil, err
					}
				default:
					scratch.Reset()
					luastdlib.FormatHexFloat(&scratch, luastdlib.ParsedFormat{Spec: 'a'}, f)
					if _, err := b.WriteString(scratch.String()); err != nil {
						return nil, err
					}
				}
			case v.IsNil(), v.IsBool():
				sv, err := s.ToStringMeta(v)
				if err != nil {
					return nil, err
				}
				if err := b.AddValue(sv); err != nil {
					return nil, err
				}
			default:
				return nil, s.ArgError(arg, "value has no literal form")
			}

		case 's':
			sv, err := s.ToStringMeta(args[arg-1])
			if err != nil {
				return nil, err
			}
			var mark int
			if s.memCtrl {
				mark = s.PinTempMark()
				s.PinTemp(sv)
			}
			str := s.strOf(sv)
			var werr error
			if len(form) == 2 {
				_, werr = b.WriteString(str)
			} else {
				var hasZero bool
				hasZero, werr = luastdlib.HasZeroByteChunked(str, cancelFn)
				if werr == nil {
					werr = s.ArgCheck(!hasZero, arg, "string contains zeros")
				}
				var pf luastdlib.ParsedFormat
				if werr == nil {
					pf, werr = luastdlib.CheckAndParseFormat(form, luastdlib.FmtFlagsC, true)
					if werr != nil {
						werr = s.auxError(werr.Error())
					}
				}
				if werr == nil {
					if pf.HasPrec && pf.Prec < len(str) {
						str = str[:pf.Prec]
					}
					pad := pf.Width - len(str)
					if pad <= 0 {
						_, werr = b.WriteString(str)
					} else if pf.FlagMinus {
						_, werr = b.WriteString(str)
						for k := 0; werr == nil && k < pad; k++ {
							werr = b.WriteByte(' ')
						}
					} else {
						for k := 0; werr == nil && k < pad; k++ {
							werr = b.WriteByte(' ')
						}
						if werr == nil {
							_, werr = b.WriteString(str)
						}
					}
				}
			}
			if s.memCtrl {
				s.UnpinTemp(mark)
			}
			if werr != nil {
				return nil, werr
			}

		default:
			return nil, s.auxErrorf("invalid conversion '%s' to 'format'", CutAtNUL(form))
		}
	}
	v, err := b.Result()
	if err != nil {
		return nil, err
	}
	return []Value{v}, nil
}

// --- utf8 library ---

func nativeUTF8Char(s *State, args []Value) ([]Value, error) {
	cancelFn := s.nativeCancelFunc()
	var buf Buffer
	buf.init(s)
	defer buf.Close()
	var tmp [8]byte
	for i := range args {
		if cancelFn != nil && ((i+1)&1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
		cp, err := s.CheckInt(args, i+1)
		if err != nil {
			return nil, err
		}
		if err := s.ArgCheck(uint64(cp) <= uint64(luastdlib.MaxUTF), i+1, "value out of range"); err != nil {
			return nil, err
		}
		encoded := luastdlib.AppendUTF8Esc(tmp[:0], uint32(cp))
		if _, err := buf.Write(encoded); err != nil {
			return nil, err
		}
	}
	v, err := buf.Result()
	if err != nil {
		return nil, err
	}
	return []Value{v}, nil
}

func nativeUTF8Codepoint(s *State, args []Value) ([]Value, error) {
	str, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	rawI, err := s.OptInt(args, 2, 1)
	if err != nil {
		return nil, err
	}
	posi := luastdlib.UPosrelat(rawI, len(str))
	rawJ, err := s.OptInt(args, 3, posi)
	if err != nil {
		return nil, err
	}
	pose := luastdlib.UPosrelat(rawJ, len(str))
	lax := len(args) >= 4 && !args[3].isFalsy()
	if err := s.ArgCheck(posi >= 1, 2, "out of bounds"); err != nil {
		return nil, err
	}
	if err := s.ArgCheck(pose <= int64(len(str)), 3, "out of bounds"); err != nil {
		return nil, err
	}
	if posi > pose {
		return nil, nil
	}
	if pose-posi >= math.MaxInt32 {
		return nil, s.Errorf("string slice too long")
	}
	// Pass 1: validate UTF-8 and count codepoints with zero allocations, stopping early
	// before any slice allocation if the final []Value result would exceed memLimit.
	cancelFn := s.nativeCancelFunc()
	var count int64
	if err := luastdlib.CodepointEach(str, posi, pose, lax, func(_ int64) error {
		count++
		if count > int64(maxStackSlots) {
			return s.auxError("stack overflow (string slice too long)")
		}
		if err := s.checkStackErr(int(count), "stack overflow (string slice too long)"); err != nil {
			return err
		}
		if cancelFn != nil && (count&1023) == 0 {
			if cerr := cancelFn(); cerr != nil {
				return cerr
			}
		}
		if s.memCtrl && count&63 == 0 {
			if err := s.checkMem(count * 16); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, nil
	}
	if s.memCtrl {
		if err := s.checkMem(count * 16); err != nil {
			return nil, err
		}
	}
	// Pass 2: fill a single exact-sized []Value slice with no transient []int64 allocation.
	out := make([]Value, 0, count)
	if err := luastdlib.CodepointEach(str, posi, pose, lax, func(cp int64) error {
		out = append(out, IntValue(cp))
		if cancelFn != nil && (len(out)&1023) == 0 {
			if cerr := cancelFn(); cerr != nil {
				return cerr
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

func nativeUTF8Len(s *State, args []Value) ([]Value, error) {
	str, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	i, err := s.OptInt(args, 2, 1)
	if err != nil {
		return nil, err
	}
	j, err := s.OptInt(args, 3, -1)
	if err != nil {
		return nil, err
	}
	lax := len(args) >= 4 && !args[3].isFalsy()
	posi := luastdlib.UPosrelat(i, len(str))
	posj := luastdlib.UPosrelat(j, len(str))
	if err := s.ArgCheck(1 <= posi && posi-1 <= int64(len(str)), 2, "initial position out of bounds"); err != nil {
		return nil, err
	}
	if err := s.ArgCheck(posj-1 < int64(len(str)), 3, "final position out of bounds"); err != nil {
		return nil, err
	}
	cnt, errPos, err := luastdlib.LenWithCancel(str, i, j, lax, s.nativeCancelFunc())
	if err != nil {
		return nil, err
	}
	if errPos > 0 {
		return []Value{NilValue(), IntValue(errPos)}, nil
	}
	return []Value{IntValue(cnt)}, nil
}

var (
	utf8CodesStrictIter = initStaticNative(&NativeFunc{
		Name: "utf8_codes_iter",
		Fn:   makeUTF8CodesIterFn(false),
	})
	utf8CodesLaxIter = initStaticNative(&NativeFunc{
		Name: "utf8_codes_iter",
		Fn:   makeUTF8CodesIterFn(true),
	})
)

func makeUTF8CodesIterFn(lax bool) func(*State, []Value) ([]Value, error) {
	return func(s *State, iargs []Value) ([]Value, error) {
		sv, err := s.CheckString(iargs, 1)
		if err != nil {
			return nil, err
		}
		var pos int64
		if len(iargs) >= 2 {
			if n, ok, cerr := s.coerceInt(iargs[1]); cerr != nil {
				return nil, cerr
			} else if ok {
				pos = n
			}
		}
		nextPos, cp, ok, err := luastdlib.NextWithCancel(sv, pos, lax, s.nativeCancelFunc())
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, nil
		}
		return []Value{IntValue(nextPos), IntValue(cp)}, nil
	}
}

func nativeUTF8Codes(s *State, args []Value) ([]Value, error) {
	str, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	if err := s.ArgCheck(len(str) == 0 || !luastdlib.IsUTF8Cont(str[0]), 1, "invalid UTF-8 code"); err != nil {
		return nil, err
	}
	lax := len(args) >= 2 && !args[1].isFalsy()
	var strVal Value
	if args[0].IsString() {
		strVal = args[0]
	} else {
		ls, ierr := s.TryIntern(str)
		if ierr != nil {
			return nil, ierr
		}
		strVal = StringValue(ls)
	}
	iter := utf8CodesStrictIter
	if lax {
		iter = utf8CodesLaxIter
	}
	return []Value{s.NativeValue(iter), strVal, IntValue(0)}, nil
}

// nativeUTF8Offset implements Lua 5.5.1 two-return utf8.offset(s, n [, i]) -> start, end!
func nativeUTF8Offset(s *State, args []Value) ([]Value, error) {
	str, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	n, err := s.CheckInt(args, 2)
	if err != nil {
		return nil, err
	}
	defI := int64(1)
	if n < 0 {
		defI = int64(len(str)) + 1
	}
	rawI, err := s.OptInt(args, 3, defI)
	if err != nil {
		return nil, err
	}
	posi := luastdlib.UPosrelat(rawI, len(str))
	if err := s.ArgCheck(1 <= posi && posi-1 <= int64(len(str)), 3, "position out of bounds"); err != nil {
		return nil, err
	}
	start, end, found, err := luastdlib.OffsetWithCancel(str, n, rawI, s.nativeCancelFunc())
	if err != nil {
		return nil, err
	}
	if !found {
		return []Value{NilValue()}, nil
	}
	return []Value{IntValue(start), IntValue(end)}, nil
}

func nativeStringDump(s *State, args []Value) ([]Value, error) {
	if err := s.ArgCheck(len(args) > 0 && args[0].isClosure(), 1, "Lua function expected"); err != nil {
		return nil, err
	}
	strip := len(args) >= 2 && !args[1].isFalsy()
	p := s.boundProtoOf(s.asClosure(args[0])).proto
	if err := s.checkPreCancel(); err != nil {
		return nil, err
	}
	var b Buffer
	b.init(s)
	defer b.Close()
	if err := bytecode.DumpTo(&b, p, strip); err != nil {
		return nil, err
	}
	v, err := b.Result()
	if err != nil {
		return nil, err
	}
	return []Value{v}, nil
}

// Unused math import guard if needed
var _ = math.IsNaN
