package vm

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/luastdlib"
)

// --- Unified Lua 5.5.1 conversions & formatting (lapi.c / lobject.c / lauxlib.c) ---

// IsNumber reports whether v is a number or a string convertible to a Lua numeral
// (matching lua_isnumber). It does not mutate v.
func (s *State) IsNumber(v Value) bool {
	if s.IsClosed() {
		return false
	}
	if v.IsNumber() {
		return true
	}
	if !v.IsString() {
		return false
	}
	_, _, _, ok := luastdlib.StrToNum(s.strVal(v))
	return ok
}

// ToNumber converts a Lua number or numeric string to float64 (matching lua_tonumberx).
// It does not mutate v.
func (s *State) ToNumber(v Value) (float64, bool) {
	if s.IsClosed() {
		return 0, false
	}
	return s.CoerceFloat(v)
}

// ToInteger converts a Lua number or numeric string to an exact int64 (matching lua_tointegerx).
// Non-integer floats and out-of-range strings return (0, false). It does not mutate v.
func (s *State) ToInteger(v Value) (int64, bool) {
	if s.IsClosed() {
		return 0, false
	}
	return s.CoerceInt(v)
}

// FormatNumber formats an int or float Value into Lua 5.5.1's canonical decimal string
// without allocating in the Lua VM or triggering GC (matching lua_numbertocstring).
func (s *State) FormatNumber(v Value) (string, bool) {
	if v.IsInt() {
		return strconv.FormatInt(v.Int(), 10), true
	}
	if v.IsFloat() {
		return FormatFloat(v.Float()), true
	}
	return "", false
}

// StringToNumber parses the entire Go string str as a Lua 5.5.1 numeral without allocating
// in the Lua VM (analogous to lua_stringtonumber, except that Go strings are length-delimited
// rather than NUL-terminated so embedded NUL bytes are rejected instead of ignored).
// Returns an integer Value when str parses as an integer, a float Value when it parses as
// a float, or (NilValue, false) on mismatch.
func (s *State) StringToNumber(str string) (Value, bool) {
	iv, fv, isInt, ok := luastdlib.StrToNum(str)
	if !ok {
		return NilValue(), false
	}
	if isInt {
		return IntValue(iv), true
	}
	return FloatValue(fv), true
}

// ToPointer returns a unique non-zero identifier for reference Lua values (strings, tables,
// functions, threads, full userdata, and non-null light userdata) and 0 for nil, booleans,
// numbers, and null light userdata (matching lua_topointer).
func (s *State) ToPointer(v Value) uintptr {
	if s.IsClosed() {
		return 0
	}
	return s.valueAddr(v)
}

// CoerceString implements lua_tolstring for Go hosts: returns (v, cloned, true, nil) for
// strings without VM allocation, converts numbers into an Arena-backed Lua string with
// memory accounting and GC pacing, and returns (NilValue, "", false, nil) for other types.
func (s *State) CoerceString(v Value) (Value, string, bool, error) {
	if s.IsClosed() {
		return NilValue(), "", false, ErrStateClosed
	}
	if v.IsString() {
		return v, strings.Clone(s.strVal(v)), true, nil
	}
	if !v.IsNumber() {
		return NilValue(), "", false, nil
	}
	b := s.enterHostBoundary()
	ls, err := s.internNumberKey(v)
	if err != nil {
		return NilValue(), "", false, b.fail(s, err)
	}
	sv := StringValue(ls)
	if err := s.GCCheckHostVal(sv); err != nil {
		return NilValue(), "", false, b.fail(s, err)
	}
	b.restore()
	return sv, strings.Clone(s.strOf(ls)), true, nil
}

// finishLuaStringGC runs pending GC pacing for a freshly produced Lua string Value
// (matching lua_pushlstring / lua_pushstring / lua_pushfstring's trailing luaC_checkGC).
func (s *State) finishLuaStringGC(ls *LuaString, r1 Value) (Value, error) {
	sv := StringValue(ls)
	if s.collector != nil && s.collector.NeedsStep() {
		return s.gcStepOnNativeSlot(sv, r1, false)
	}
	return sv, nil
}

// finishToLString mirrors the trailing `return lua_tolstring(L, -1, len)` of
// lauxlib.c:969 (luaL_tolstring) after a result value has been produced and GC-checked:
//   - string -> returns (sv, strVal(sv), nil)
//   - number -> coerces in-place to a Lua string with GC pacing
//   - non-string, non-number -> preserves sv unchanged and returns "" (matching NULL, *len=0).
func (s *State) finishToLString(sv Value) (Value, string, error) {
	if sv.IsString() {
		return sv, s.strVal(sv), nil
	}
	if sv.IsNumber() {
		ls, err := s.internNumberKey(sv)
		if err != nil {
			return NilValue(), "", err
		}
		nv, err := s.finishLuaStringGC(ls, NilValue())
		if err != nil {
			return NilValue(), "", err
		}
		if nv.IsString() {
			return nv, s.strVal(nv), nil
		}
		return nv, "", nil
	}
	return sv, "", nil
}

func (s *State) toStringMetaLiteral(lit string) (Value, string, error) {
	ls, err := s.InternKey(lit)
	if err != nil {
		return NilValue(), "", err
	}
	if s.collector != nil && s.collector.NeedsStep() {
		sv, gerr := s.gcStepOnNativeSlot(StringValue(ls), NilValue(), false)
		if gerr != nil {
			return NilValue(), "", gerr
		}
		return s.finishToLString(sv)
	}
	return StringValue(ls), s.strOf(ls), nil
}

//go:noinline
func (s *State) toStringMetaObject(liveV Value, argSlot int) (Value, string, error) {
	// Default: check strict string mt.__name (NUL-truncated per C %s), then format "%s: %p"
	// through fstrBuff (matching lauxlib.c:958-966 lua_pushfstring("%s: %p", kind, ptr)).
	nm := NilValue()
	if mt := s.getMetatableOf(liveV); mt != nil {
		var merr error
		nm, merr = s.getMetafieldIn(liveV, mt, "__name")
		if merr != nil {
			return NilValue(), "", merr
		}
		if argSlot >= 0 {
			liveV = s.nativeArgSlot(argSlot, liveV)
		}
	}
	kind := liveV.TypeName()
	if nm.IsString() {
		kind = cStringPrefix(s.strVal(nm))
	}
	var addrBuf [20]byte
	ptrBytes := formatPtrBytes(addrBuf[:0], s.valueAddr(liveV))
	var pin tempPin
	if len(kind)+2+len(ptrBytes) > bufVFSSize && nm.IsGCObject() {
		pin = s.pinTempValues(nm, NilValue(), NilValue())
	}
	var space [bufVFSSize]byte
	bf := fstrBuff{s: s, b: space[:0]}
	bf.appendString(kind)
	bf.appendString(": ")
	bf.appendBytes(ptrBytes)
	ls, _, err := bf.intern(false)
	pin.unpin(s)
	if err != nil {
		return NilValue(), "", err
	}
	sv, gerr := s.finishLuaStringGC(ls, NilValue())
	if gerr != nil {
		return NilValue(), "", gerr
	}
	return s.finishToLString(sv)
}

//go:noinline
func (s *State) toStringMetaFinishGC(ls *LuaString) (Value, error) {
	sv, gerr := s.gcStepOnNativeSlot(StringValue(ls), NilValue(), false)
	if gerr != nil {
		return NilValue(), gerr
	}
	sv, _, err := s.finishToLString(sv)
	return sv, err
}

//go:noinline
func (s *State) toStringMetaSlow(v Value, argSlot int) (Value, error) {
	if mt := s.getMetatableOf(v); mt != nil {
		res, liveV, ok, err := s.callToStringMetaSlot(v, mt, argSlot)
		if err != nil {
			return NilValue(), err
		}
		if ok {
			if res.IsString() {
				return res, nil
			}
			if res.IsNumber() {
				sv, _, ferr := s.finishToLString(res)
				return sv, ferr
			}
			return NilValue(), s.errorf("'__tostring' must return a string")
		}
		v = liveV
	}
	if v.IsString() {
		return v, nil
	}
	if v.IsNumber() {
		ls, err := s.internNumberKey(v)
		if err != nil {
			return NilValue(), err
		}
		if s.collector != nil && s.collector.NeedsStep() {
			return s.toStringMetaFinishGC(ls)
		}
		return StringValue(ls), nil
	}
	if v.IsNil() {
		sv, _, err := s.toStringMetaLiteral("nil")
		return sv, err
	}
	if v.IsBool() {
		if v.IsTrue() {
			sv, _, err := s.toStringMetaLiteral("true")
			return sv, err
		}
		sv, _, err := s.toStringMetaLiteral("false")
		return sv, err
	}
	sv, _, err := s.toStringMetaObject(v, argSlot)
	return sv, err
}

func (s *State) hasNumberMeta() bool {
	return s.typeMetaRefs[TypeNumber] != arena.NullRef
}

func (s *State) toStringMetaNumber(v Value) (Value, error) {
	var ls *LuaString
	var err error
	if v.IsInt() {
		if i := v.Int(); uint64(i) < 100 {
			if i < 10 {
				ls, err = s.InternKey(smallIntDigits[i*2+1 : i*2+2])
			} else {
				ls, err = s.InternKey(smallIntDigits[i*2 : i*2+2])
			}
		} else {
			ls, err = s.internNumberKeySlow(v)
		}
	} else {
		ls, err = s.internNumberKeySlow(v)
	}
	if err != nil {
		return NilValue(), err
	}
	if s.collector != nil && s.collector.NeedsStep() {
		return s.toStringMetaFinishGC(ls)
	}
	return StringValue(ls), nil
}

// toStringMetaVal is the unified value-producing entry point of PUC-Rio lauxlib.c:935-970
// (luaL_tolstring), handling the common no-metatable numeric fast path before delegating
// metatables, literals, objects, and GC steps to toStringMetaSlow.
func (s *State) toStringMetaVal(v Value, argSlot int) (Value, error) {
	if v.IsNumber() && !s.hasNumberMeta() {
		return s.toStringMetaNumber(v)
	}
	return s.toStringMetaSlow(v, argSlot)
}

// toStringMeta is the single unified implementation of PUC-Rio lauxlib.c:935-970
// (luaL_tolstring), shared by print, tostring, string.format (%s / %q), (*State).ToStringMeta,
// (*State).ToStringValue, and Unprotected.ToStringValue.
//
// When argSlot >= 0, live native argument slots are re-read after any GC/metafield step.
// Every non-string result (including default "table/function/thread/userdata: 0x..." objects)
// allocates/interns a Lua string through State's memory ledger and runs GC pacing, matching
// lbaselib.c:25-35 + lauxlib.c:935-970 under tight memory limits.
func (s *State) toStringMeta(v Value, argSlot int) (Value, string, error) {
	sv, err := s.toStringMetaVal(v, argSlot)
	if err != nil {
		return NilValue(), "", err
	}
	if sv.IsString() {
		return sv, s.strVal(sv), nil
	}
	return sv, "", nil
}

// ToStringMeta converts v to a Lua string Value and cloned Go string honoring __tostring
// and __name metamethods (matching lauxlib.c:luaL_tolstring).
func (s *State) ToStringMeta(v Value) (Value, string, error) {
	if s.IsClosed() {
		return NilValue(), "", ErrStateClosed
	}
	b := s.enterHostBoundary()
	sv, str, err := s.toStringMeta(v, -1)
	if err != nil {
		return NilValue(), "", b.fail(s, err)
	}
	b.restore()
	return sv, strings.Clone(str), nil
}

// --- lua_pushfstring / luaO_pushvfstring (lobject.c:495-671) ---

// Match PUC-Rio lobject.c:484 BUFVFS = LUA_IDSIZE (60) + LUA_N2SBUFFSZ (64) + 95 = 219.
const bufVFSSize = 60 + 64 + 95

type fstrSpill struct {
	buf  tempByteBuf
	temp tempMemTracker
}

type fstrBuff struct {
	s       *State
	b       []byte
	spill   *fstrSpill // lazily allocated only when formatting exceeds bufVFSSize
	errKind uint8      // 0 = ok, 1 = memerr, 2 = length overflow
}

func (bf *fstrBuff) release() {
	if bf.spill != nil {
		bf.spill.buf.release(bf.s)
		bf.spill = nil
	}
}

func (bf *fstrBuff) growFor(addLen int) bool {
	maxHalf := uint64(maxLuaStringLen) / 2
	if uint64(addLen) > maxHalf-uint64(len(bf.b)) {
		return false
	}
	// Match PUC-Rio lobject.c:561-574 (addstr2buff): buffsize + slen for exact LUA_ERRMEM
	// parity, routed through tempByteBuf.growTo (MemoryResource + emergency-GC retry).
	newCap := cap(bf.b) + addLen
	if bf.spill == nil {
		sp := &fstrSpill{}
		sp.buf.temp = &sp.temp
		if err := sp.buf.growTo(bf.s, newCap); err != nil {
			bf.errKind = 1
			return true
		}
		sp.buf.buf = append(sp.buf.buf, bf.b...)
		bf.spill = sp
		bf.b = sp.buf.buf
		return true
	}
	bf.spill.buf.buf = bf.b
	if err := bf.spill.buf.growTo(bf.s, newCap); err != nil {
		bf.errKind = 1
		return true
	}
	bf.b = bf.spill.buf.buf
	return true
}

func (bf *fstrBuff) appendBytes(p []byte) {
	if bf.errKind != 0 || len(p) == 0 {
		return
	}
	left := cap(bf.b) - len(bf.b)
	if len(p) > left {
		if !bf.growFor(len(p)) {
			bf.b = append(bf.b, p[:left]...)
			bf.errKind = 2
			return
		}
		if bf.errKind != 0 {
			return
		}
	}
	bf.b = append(bf.b, p...)
}

func (bf *fstrBuff) appendString(str string) {
	if bf.errKind != 0 || len(str) == 0 {
		return
	}
	left := cap(bf.b) - len(bf.b)
	if len(str) > left {
		if !bf.growFor(len(str)) {
			bf.b = append(bf.b, str[:left]...)
			bf.errKind = 2
			return
		}
		if bf.errKind != 0 {
			return
		}
	}
	bf.b = append(bf.b, str...)
}

func (bf *fstrBuff) appendByte(c byte) {
	var one [1]byte
	one[0] = c
	bf.appendBytes(one[:])
}

func (bf *fstrBuff) finishBytes() ([]byte, error) {
	switch bf.errKind {
	case 1:
		return nil, bf.s.memError()
	case 2:
		if cap(bf.b)-len(bf.b) < 3 {
			copy(bf.b[len(bf.b)-3:], "...")
		} else {
			bf.b = append(bf.b, '.', '.', '.')
		}
	}
	return bf.b, nil
}

// intern implements PUC-Rio lobject.c:528-545 (pushbuff + clearbuff): intern the LuaString
// while bf is still allocated (temp + MemoryResource live), copy Go string if requested
// before FreeExternal, then release bf before any post-intern luaC_checkGC.
func (bf *fstrBuff) intern(wantGoStr bool) (*LuaString, string, error) {
	raw, err := bf.finishBytes()
	if err != nil {
		bf.release()
		return nil, "", err
	}
	ls, err := bf.s.InternKey(unsafe.String(unsafe.SliceData(raw), len(raw)))
	var goStr string
	if err == nil && wantGoStr {
		goStr = string(raw)
	}
	bf.release()
	if err != nil {
		return nil, "", err
	}
	return ls, goStr, nil
}

func formatPtrBytes(buf []byte, ptr uintptr) []byte {
	buf = append(buf, '0', 'x')
	return strconv.AppendUint(buf, uint64(ptr), 16)
}

func argToInt64(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int64:
		return x
	case int32:
		return int64(x)
	case int16:
		return int64(x)
	case int8:
		return int64(x)
	case uint:
		return int64(x)
	case uint64:
		return int64(x)
	case uint32:
		return int64(x)
	case uint16:
		return int64(x)
	case uint8:
		return int64(x)
	case uintptr:
		return int64(x)
	case Value:
		if i, ok := x.ToInt(); ok {
			return i
		}
	}
	return 0
}

func argToFloat64(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case int32:
		return float64(x)
	case uint:
		return float64(x)
	case uint64:
		return float64(x)
	case Value:
		if f, ok := x.ToFloat(); ok {
			return f
		}
	}
	return 0
}

func (s *State) formatFString(format string, wantGoStr bool, args ...any) (*LuaString, string, error) {
	format = cStringPrefix(format)
	var mark int
	pinned := false
	if s.allocCanFail() && len(args) > 0 {
		var pinBuf [8]Value
		var pinVals []Value
		for _, a := range args {
			if v, ok := a.(Value); ok && v.IsGCObject() {
				if pinVals == nil {
					pinVals = pinBuf[:0]
				}
				pinVals = append(pinVals, v)
			}
		}
		if len(pinVals) > 0 {
			mark = s.PinTempMark()
			if err := s.PinTemp(pinVals...); err != nil {
				s.UnpinTemp(mark)
				return nil, "", err
			}
			pinned = true
		}
	}
	if pinned {
		defer s.UnpinTemp(mark)
	}
	var space [bufVFSSize]byte
	bf := fstrBuff{s: s, b: space[:0]}
	argIdx := 0
	nextArg := func() any {
		if argIdx < len(args) {
			v := args[argIdx]
			argIdx++
			return v
		}
		return nil
	}
	var numBuf [64]byte
	for i := 0; i < len(format); {
		pct := strings.IndexByte(format[i:], '%')
		if pct < 0 {
			bf.appendString(format[i:])
			break
		}
		if pct > 0 {
			bf.appendString(format[i : i+pct])
		}
		i += pct + 1
		if i >= len(format) {
			bf.appendByte('%')
			break
		}
		spec := format[i]
		i++
		switch spec {
		case '%':
			bf.appendByte('%')
		case 's':
			a := nextArg()
			switch x := a.(type) {
			case nil:
				bf.appendString("(null)")
			case string:
				bf.appendString(cStringPrefix(x))
			case []byte:
				bf.appendString(cStringPrefix(string(x)))
			default:
				bf.appendString(cStringPrefix(fmt.Sprint(x)))
			}
		case 'c':
			bf.appendByte(byte(argToInt64(nextArg())))
		case 'd':
			n := int32(argToInt64(nextArg()))
			bf.appendBytes(strconv.AppendInt(numBuf[:0], int64(n), 10))
		case 'I':
			n := argToInt64(nextArg())
			bf.appendBytes(strconv.AppendInt(numBuf[:0], n, 10))
		case 'f':
			f := argToFloat64(nextArg())
			bf.appendString(FormatFloat(f))
		case 'p':
			a := nextArg()
			var ptr uintptr
			switch x := a.(type) {
			case nil:
				ptr = 0
			case uintptr:
				ptr = x
			case unsafe.Pointer:
				ptr = uintptr(x)
			case Value:
				ptr = s.valueAddr(x)
			default:
				ptr = uintptr(argToInt64(x))
			}
			// Deterministic Go formatting ("0x0" for nil/zero pointers, "0x<hex>" otherwise);
			// C lua_pushfstring delegates to libc snprintf("%p", p) while Lua string.format("%p", nil)
			// special-cases "(null)" in internal/luastdlib/format.go.
			bf.appendBytes(formatPtrBytes(numBuf[:0], ptr))
		case 'U':
			u := uint32(argToInt64(nextArg()))
			bf.appendBytes(luastdlib.AppendUTF8Esc(numBuf[:0], u))
		default:
			bf.appendByte('%')
			bf.appendByte(spec)
		}
	}
	return bf.intern(wantGoStr)
}

// FormatString formats a Lua string using PUC-Rio lua_pushfstring / luaO_pushvfstring
// specifiers (%%, %s, %c, %d, %I, %f, %p, %U; unknown %X kept verbatim) with VM memory
// accounting and GC pacing. Format and %s arguments stop at the first NUL byte per C strings;
// %c emits raw bytes without NUL truncation. Zero pointers under %p format deterministically
// as "0x0" (distinct from C lua_pushfstring's libc-dependent snprintf("%p", NULL) and
// Lua string.format("%p", nil)'s "(null)").
func (s *State) FormatString(format string, args ...any) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	b := s.enterHostBoundary()
	ls, _, err := s.formatFString(format, false, args...)
	if err != nil {
		return NilValue(), b.fail(s, err)
	}
	sv, err := s.finishLuaStringGC(ls, NilValue())
	if err != nil {
		return NilValue(), b.fail(s, err)
	}
	b.restore()
	return sv, nil
}

// --- Unified Lua 5.5.1 Diagnostics & Check / Opt (lauxlib.c) ---

// Where returns the "short_src:line: " prefix for the Lua frame at level (0 = current frame,
// 1 = immediate caller), or "" if no Lua frame with line info exists at level (matching luaL_where).
func (s *State) Where(level int) string {
	if s.IsClosed() || level < 0 {
		return ""
	}
	cur := s.cur()
	if cur == nil {
		return ""
	}
	idx := s.visibleFrameAt(cur, level)
	if idx < 0 {
		return ""
	}
	cf := &cur.framesSlice(s.arena)[idx]
	if cf.kind != frameLua {
		return ""
	}
	cl := s.frameClosure(cf)
	if cl == nil {
		return ""
	}
	p := s.boundProtoOf(cl).proto
	pc := cf.pc
	if !cf.atCurrentPC && pc > 0 {
		pc--
	}
	line := getFuncLine(p, pc)
	if line <= 0 {
		return ""
	}
	src := p.Source
	if p.NoSource {
		src = "=?"
	}
	return fmt.Sprintf("%s:%d: ", shortSrc(src), line)
}

func (s *State) errorWhere(level int) string {
	if level <= 0 {
		return ""
	}
	return s.Where(level)
}

// errorf formats a Lua runtime error prefixed with Where(1) (matching luaL_error:
// luaL_where + lua_pushvfstring + lua_concat + lua_error) for internal VM/stdlib and
// host Errorf callers.
func (s *State) errorf(format string, args ...any) error {
	where := s.Where(1)
	ls, bodyMsg, err := s.formatFString(format, where == "", args...)
	if err != nil {
		return err
	}
	th := s.cur()
	isNativeTop := false
	if th != nil && th.nframe > 0 {
		frames := th.framesSlice(s.arena)
		if idx := s.visibleFrameAt(th, 0); idx >= 0 && frames[idx].kind != frameLua {
			isNativeTop = true
		}
	}
	return s.finishLuaError(th, isNativeTop, where, ls, bodyMsg, nativeArgErr{})
}

// Errorf formats a Lua runtime error prefixed with Where(1) using lua_pushfstring
// specifiers (matching lauxlib.c:luaL_error).
func (s *State) Errorf(format string, args ...any) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	return s.errorf(format, args...)
}

type nativeArgErr struct {
	metaVal    Value
	detailVal  Value
	errStr     *LuaString
	lookupSlot string
	msg        string
	hasLookup  bool
}

func (s *State) finishLuaError(th *Thread, isNativeTop bool, where string, ls *LuaString, bodyMsg string, d nativeArgErr) error {
	fullMsg := bodyMsg
	if where != "" {
		pin := s.pinTempValues(StringValue(ls), d.metaVal, d.detailVal)
		joined, jerr := s.joinStrings(where, s.strOf(ls))
		if jerr == nil {
			ls, jerr = s.InternKey(joined)
			fullMsg = joined
		}
		pin.unpin(s)
		if jerr != nil {
			return jerr
		}
	}
	if isNativeTop {
		d.errStr = ls
		d.msg = fullMsg
		return s.pushNativeArgErr(th, d)
	}
	sv := StringValue(ls)
	if err := s.gcCheckWithVal(sv); err != nil {
		return err
	}
	if s.isMemErrString(sv) {
		return s.memError()
	}
	return &LuaError{Val: sv, msg: fullMsg, hasMsg: true}
}

func (s *State) argErr(argNum int, detail string, detailVal, metaVal Value) error {
	cdetail := cStringPrefix(detail)
	th := s.cur()
	idx := -1
	if th != nil && th.nframe > 0 {
		idx = s.visibleFrameAt(th, 0)
	}
	var numBuf [24]byte
	if idx < 0 {
		// Match lauxlib.c:174-175: when there is no active stack frame, omit "to '...'".
		var pin tempPin
		if detailVal.IsGCObject() || metaVal.IsGCObject() {
			pin = s.pinTempValues(detailVal, metaVal, NilValue())
		}
		var space [bufVFSSize]byte
		bf := fstrBuff{s: s, b: space[:0]}
		bf.appendString("bad argument #")
		bf.appendBytes(strconv.AppendInt(numBuf[:0], int64(int32(argNum)), 10))
		bf.appendString(" (")
		bf.appendString(cdetail)
		bf.appendByte(')')
		ls, msg, err := bf.intern(true)
		pin.unpin(s)
		if err != nil {
			return err
		}
		return s.finishLuaError(nil, false, "", ls, msg, nativeArgErr{})
	}
	frames := th.framesSlice(s.arena)
	cf := &frames[idx]
	isNativeTop := cf.kind != frameLua
	extra := int(cf.extraArgs)
	argword := "argument"
	errData := nativeArgErr{
		metaVal:   metaVal,
		detailVal: detailVal,
	}
	n, nw := s.funcNameFromCall(th, idx)
	name := ""
	if nw != "" {
		name = cStringPrefix(n)
	} else {
		var fnVal Value
		if cf.kind == frameLua {
			if cl := s.frameClosure(cf); cl != nil {
				fnVal = ClosureValue(cl)
			}
		} else {
			fnVal = cf.nativeFn
		}
		if gn, ok := s.findGlobalFuncName(fnVal); ok {
			name = cStringPrefix(gn)
			errData.lookupSlot = gn
			errData.hasLookup = true
		} else {
			name = "?"
		}
	}
	badSelf := false
	if argNum <= extra {
		argword = "extra argument"
	} else {
		argNum -= extra
		if nw == "method" {
			argNum--
			if argNum == 0 {
				badSelf = true
			}
		}
	}
	where := s.Where(1)
	var pin tempPin
	if detailVal.IsGCObject() || metaVal.IsGCObject() {
		pin = s.pinTempValues(detailVal, metaVal, NilValue())
	}
	var space [bufVFSSize]byte
	bf := fstrBuff{s: s, b: space[:0]}
	if badSelf {
		bf.appendString("calling '")
		bf.appendString(name)
		bf.appendString("' on bad self (")
		bf.appendString(cdetail)
		bf.appendByte(')')
	} else {
		bf.appendString("bad ")
		bf.appendString(argword)
		bf.appendString(" #")
		bf.appendBytes(strconv.AppendInt(numBuf[:0], int64(int32(argNum)), 10))
		bf.appendString(" to '")
		bf.appendString(name)
		bf.appendString("' (")
		bf.appendString(cdetail)
		bf.appendByte(')')
	}
	ls, bodyMsg, err := bf.intern(where == "")
	pin.unpin(s)
	if err != nil {
		return err
	}
	return s.finishLuaError(th, isNativeTop, where, ls, bodyMsg, errData)
}

func (s *State) pushNativeArgErr(th *Thread, d nativeArgErr) error {
	extraSlots := 1
	if !d.metaVal.IsNil() {
		extraSlots++
	}
	if !d.detailVal.IsNil() {
		extraSlots++
	}
	if d.hasLookup {
		extraSlots++
	}
	errVal := StringValue(d.errStr)
	pin := s.pinTempValues(d.metaVal, d.detailVal, errVal)
	err := th.ensureStack(s, th.top+extraSlots+4)
	pin.unpin(s)
	if err != nil {
		return err
	}
	if !d.metaVal.IsNil() {
		th.stackSlice(s.arena)[th.top] = d.metaVal
		th.top++
	}
	if !d.detailVal.IsNil() {
		th.stackSlice(s.arena)[th.top] = d.detailVal
		th.top++
	}
	if d.hasLookup {
		pin2 := s.pinTempValues(errVal, NilValue(), NilValue())
		ls, ierr := s.InternKey(d.lookupSlot)
		pin2.unpin(s)
		if ierr != nil {
			return ierr
		}
		th.stackSlice(s.arena)[th.top] = StringValue(ls)
		th.top++
	}
	slot := th.top
	th.stackSlice(s.arena)[slot] = errVal
	th.top = slot + 1
	th.noteStack(th.top)
	if gerr := s.gcCheckAtCur(); gerr != nil {
		return gerr
	}
	msg := d.msg
	if st := th.stackSlice(s.arena); slot < len(st) && st[slot] != errVal {
		errVal = st[slot]
		msg = s.FormatValue(errVal)
	}
	if s.isMemErrString(errVal) {
		return &LuaError{Val: errVal, msg: "not enough memory", hasMsg: true, kind: ErrorMemory, onStack: true}
	}
	return &LuaError{Val: errVal, msg: msg, hasMsg: true, onStack: true}
}

// typeArgErr mirrors lauxlib.c:197-208 (luaL_typeerror): formats "%s expected, got %s"
// through fstrBuff and passes the interned detail string to argErr.
//
//go:noinline
func (s *State) typeArgErr(argNum int, expected string, v Value, hasArg bool) error {
	typeArg := "no value"
	metaVal := NilValue()
	if hasArg {
		var err error
		typeArg, metaVal, err = s.objTypeNameVal(v)
		if err != nil {
			return err
		}
	}
	cexp := cStringPrefix(expected)
	var pin tempPin
	if metaVal.IsGCObject() {
		pin = s.pinTempValues(metaVal, NilValue(), NilValue())
	}
	var space [bufVFSSize]byte
	bf := fstrBuff{s: s, b: space[:0]}
	bf.appendString(cexp)
	bf.appendString(" expected, got ")
	bf.appendString(typeArg)
	detailLS, _, err := bf.intern(false)
	pin.unpin(s)
	if err != nil {
		return err
	}
	return s.argErr(argNum, s.strOf(detailLS), StringValue(detailLS), metaVal)
}

// badArgErr mirrors lauxlib.c:171-194 (luaL_argerror).
//
//go:noinline
func (s *State) badArgErr(argNum int, detail string) error {
	return s.argErr(argNum, detail, NilValue(), NilValue())
}

// ArgError formats a Lua 5.5.1 bad-argument error for 1-based argument narg, resolving
// the callee name from the active call frame (matching lauxlib.c:luaL_argerror).
func (s *State) ArgError(narg int, extraMsg string) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	return s.argErr(narg, extraMsg, NilValue(), NilValue())
}

// argsAliasNativeFrame reports whether args directly aliases the active native frame's
// argument slice on the current thread stack (including a retired stack in deferredStacks
// after a nested call or finalizer grew the thread stack).
func (s *State) argsAliasNativeFrame(args []Value) bool {
	if len(args) == 0 {
		return false
	}
	if th := s.cur(); th != nil && th.nframe > 0 {
		frames := th.framesSlice(s.arena)
		if cf := &frames[th.nframe-1]; cf.kind == frameNative {
			argPtr := &args[0]
			st := th.stackSlice(s.arena)
			if cf.base < len(st) && argPtr == &st[cf.base] {
				return true
			}
			if th.deferredStacks != arena.NullRef {
				return s.argsAliasDeferredStack(th, cf.base, argPtr)
			}
		}
	}
	return false
}

//go:noinline
func (s *State) argsAliasDeferredStack(th *Thread, base int, argPtr *Value) bool {
	a := s.arena
	for ref, n := th.deferredStacks, int(th.deferredStackLen); ref != arena.NullRef; {
		next, nextLen := deferredStackNext(a, ref, n)
		if base < n {
			old := arena.SliceFast[Value](a, ref, 0, n)
			if argPtr == &old[base] {
				return true
			}
		}
		ref, n = next, nextLen
	}
	return false
}

// liveArg returns the live value for 0-based argument idx in args. When args aliases the
// active native frame's argument slice (including a relocated stack in deferredStacks), it
// reads from the live frame stack in a single lookup so debug.setlocal mutations take effect;
// when args is a caller-constructed slice, it reads args[idx] directly.
func (s *State) liveArg(args []Value, idx int) Value {
	if len(args) > 0 {
		if th := s.cur(); th != nil && th.nframe > 0 {
			frames := th.framesSlice(s.arena)
			if cf := &frames[th.nframe-1]; cf.kind == frameNative {
				argPtr := &args[0]
				st := th.stackSlice(s.arena)
				aliased := (cf.base < len(st) && argPtr == &st[cf.base]) ||
					(th.deferredStacks != arena.NullRef && s.argsAliasDeferredStack(th, cf.base, argPtr))
				if aliased {
					if slot := cf.base + idx; slot >= cf.base && slot < th.top && slot < len(st) {
						return st[slot]
					}
				}
			}
		}
	}
	return args[idx]
}

// Fast entry-point argument checks for internal VM/stdlib natives invoked directly with the
// live frame slice before any GC or Lua callback has run. Failure paths share the exact same
// diagnostic and validation machinery as the public Check* / Opt* methods.

//go:noinline
func (s *State) nativeArgTypeErr(args []Value, narg int, want ValueType) error {
	if narg < 1 || narg > len(args) {
		return s.typeArgErr(narg, want.String(), NilValue(), false)
	}
	return s.typeArgErr(narg, want.String(), args[narg-1], true)
}

func (s *State) nativeArgAny(args []Value, narg int) (Value, error) {
	if narg < 1 || narg > len(args) {
		return NilValue(), s.badArgErr(narg, "value expected")
	}
	return args[narg-1], nil
}

func (s *State) nativeArgType(args []Value, narg int, want ValueType) (Value, error) {
	if narg < 1 || narg > len(args) || args[narg-1].Type() != want {
		return NilValue(), s.nativeArgTypeErr(args, narg, want)
	}
	return args[narg-1], nil
}

func (s *State) nativeArgNum(args []Value, narg int) (float64, error) {
	if narg < 1 || narg > len(args) {
		return 0, s.typeArgErr(narg, "number", NilValue(), false)
	}
	return s.checkNumberVal(args[narg-1], narg)
}

func (s *State) nativeArgInt(args []Value, narg int) (int64, error) {
	if narg < 1 || narg > len(args) {
		return 0, s.typeArgErr(narg, "number", NilValue(), false)
	}
	return s.checkIntVal(args[narg-1], narg)
}

func (s *State) nativeOptInt(args []Value, narg int, def int64) (int64, error) {
	if narg < 1 || narg > len(args) {
		return def, nil
	}
	v := args[narg-1]
	if v.IsNil() {
		return def, nil
	}
	return s.checkIntVal(v, narg)
}

// checkNumberVal validates v as a Lua number or numeric string for 1-based argument narg.
func (s *State) checkNumberVal(v Value, narg int) (float64, error) {
	if v.IsFloat() {
		return v.Float(), nil
	}
	if v.IsInt() {
		return float64(v.Int()), nil
	}
	if f, ok := s.CoerceFloat(v); ok {
		return f, nil
	}
	return 0, s.typeArgErr(narg, "number", v, true)
}

// checkStringVal converts argument v to a Lua string (coercing numbers), writing the
// coerced string back to the active native frame only when args aliases that frame.
func (s *State) checkStringVal(args []Value, narg int, v Value) (strArg, error) {
	if v.IsString() {
		return strArg{str: s.strVal(v), val: v, present: true}, nil
	}
	if v.IsNumber() {
		slotIdx := -1
		if s.argsAliasNativeFrame(args) {
			slotIdx = narg - 1
		}
		return s.coerceArgString(slotIdx, v, NilValue(), NilValue())
	}
	return strArg{}, s.typeArgErr(narg, "string", v, true)
}

// TypeError formats a Lua 5.5.1 type mismatch error for 1-based argument narg in args
// (matching lauxlib.c:luaL_typeerror).
func (s *State) TypeError(args []Value, narg int, tname string) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	if narg >= 1 && narg <= len(args) {
		v := s.liveArg(args, narg-1)
		return s.typeArgErr(narg, tname, v, true)
	}
	return s.typeArgErr(narg, tname, NilValue(), false)
}

// ArgCheck raises ArgError(narg, extraMsg) when cond is false (matching luaL_argcheck).
func (s *State) ArgCheck(cond bool, narg int, extraMsg string) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	if cond {
		return nil
	}
	return s.ArgError(narg, extraMsg)
}

// ArgExpected raises TypeError(args, narg, tname) when cond is false (matching luaL_argexpected).
func (s *State) ArgExpected(cond bool, args []Value, narg int, tname string) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	if cond {
		return nil
	}
	return s.TypeError(args, narg, tname)
}

// CheckAny verifies that 1-based argument narg is present (even if nil) and returns it
// (matching luaL_checkany).
func (s *State) CheckAny(args []Value, narg int) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	if narg < 1 || narg > len(args) {
		return NilValue(), s.ArgError(narg, "value expected")
	}
	return s.liveArg(args, narg-1), nil
}

// CheckType verifies that 1-based argument narg has exact Lua type want and returns it
// (matching luaL_checktype).
func (s *State) CheckType(args []Value, narg int, want ValueType) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	if narg < 1 || narg > len(args) {
		return NilValue(), s.typeArgErr(narg, want.String(), NilValue(), false)
	}
	v := s.liveArg(args, narg-1)
	if v.Type() != want {
		return NilValue(), s.typeArgErr(narg, want.String(), v, true)
	}
	return v, nil
}

// CheckString validates 1-based argument narg as a Lua string or number (coercing numbers
// with VM memory accounting and GC pacing) and returns a safe cloned Go string
// (matching luaL_checklstring).
func (s *State) CheckString(args []Value, narg int) (string, error) {
	if s.IsClosed() {
		return "", ErrStateClosed
	}
	if narg < 1 || narg > len(args) {
		return "", s.typeArgErr(narg, "string", NilValue(), false)
	}
	res, err := s.checkStringVal(args, narg, s.liveArg(args, narg-1))
	if err != nil {
		return "", err
	}
	return strings.Clone(res.str), nil
}

// OptString returns def when 1-based argument narg is missing or nil, otherwise CheckString
// (matching luaL_optlstring).
func (s *State) OptString(args []Value, narg int, def string) (string, error) {
	if s.IsClosed() {
		return "", ErrStateClosed
	}
	if narg < 1 || narg > len(args) {
		return def, nil
	}
	v := s.liveArg(args, narg-1)
	if v.IsNil() {
		return def, nil
	}
	res, err := s.checkStringVal(args, narg, v)
	if err != nil {
		return "", err
	}
	return strings.Clone(res.str), nil
}

// CheckNumber validates 1-based argument narg as a Lua number or numeric string
// (matching luaL_checknumber).
func (s *State) CheckNumber(args []Value, narg int) (float64, error) {
	if s.IsClosed() {
		return 0, ErrStateClosed
	}
	if narg < 1 || narg > len(args) {
		return 0, s.typeArgErr(narg, "number", NilValue(), false)
	}
	return s.checkNumberVal(s.liveArg(args, narg-1), narg)
}

// OptNumber returns def when 1-based argument narg is missing or nil, otherwise CheckNumber
// (matching luaL_optnumber).
func (s *State) OptNumber(args []Value, narg int, def float64) (float64, error) {
	if s.IsClosed() {
		return 0, ErrStateClosed
	}
	if narg < 1 || narg > len(args) {
		return def, nil
	}
	v := s.liveArg(args, narg-1)
	if v.IsNil() {
		return def, nil
	}
	return s.checkNumberVal(v, narg)
}

// CheckInt validates 1-based argument narg as an exact Lua integer (matching luaL_checkinteger).
func (s *State) CheckInt(args []Value, narg int) (int64, error) {
	if s.IsClosed() {
		return 0, ErrStateClosed
	}
	if narg < 1 || narg > len(args) {
		return 0, s.typeArgErr(narg, "number", NilValue(), false)
	}
	return s.checkIntVal(s.liveArg(args, narg-1), narg)
}

// OptInt returns def when 1-based argument narg is missing or nil, otherwise CheckInt
// (matching luaL_optinteger).
func (s *State) OptInt(args []Value, narg int, def int64) (int64, error) {
	if s.IsClosed() {
		return 0, ErrStateClosed
	}
	if narg < 1 || narg > len(args) {
		return def, nil
	}
	v := s.liveArg(args, narg-1)
	if v.IsNil() {
		return def, nil
	}
	return s.checkIntVal(v, narg)
}

func (s *State) matchOption(narg int, name string, nameVal Value, opts []string) (int, error) {
	cname := cStringPrefix(name)
	for i, opt := range opts {
		if cname == cStringPrefix(opt) {
			return i, nil
		}
	}
	var pin tempPin
	if nameVal.IsGCObject() && len(cname)+17 > bufVFSSize {
		pin = s.pinTempValues(nameVal, NilValue(), NilValue())
	}
	var space [bufVFSSize]byte
	bf := fstrBuff{s: s, b: space[:0]}
	bf.appendString("invalid option '")
	bf.appendString(cname)
	bf.appendByte('\'')
	detailLS, _, err := bf.intern(false)
	pin.unpin(s)
	if err != nil {
		return -1, err
	}
	return -1, s.argErr(narg, s.strOf(detailLS), StringValue(detailLS), NilValue())
}

// CheckOption validates required 1-based argument narg against opts and returns its 0-based
// index (matching lauxlib.c:luaL_checkoption with def == NULL). Numbers are coerced to strings
// and embedded NUL bytes terminate comparison on both sides per C strcmp.
func (s *State) CheckOption(args []Value, narg int, opts []string) (int, error) {
	if s.IsClosed() {
		return -1, ErrStateClosed
	}
	if narg < 1 || narg > len(args) {
		return -1, s.typeArgErr(narg, "string", NilValue(), false)
	}
	res, err := s.checkStringVal(args, narg, s.liveArg(args, narg-1))
	if err != nil {
		return -1, err
	}
	return s.matchOption(narg, res.str, res.val, opts)
}

// OptOption validates optional 1-based argument narg against opts, substituting def
// (including "") when narg is missing or nil, and returns its 0-based index (matching
// lauxlib.c:luaL_checkoption with non-NULL def). Numbers are coerced to strings and embedded
// NUL bytes terminate comparison on both sides per C strcmp.
func (s *State) OptOption(args []Value, narg int, def string, opts []string) (int, error) {
	if s.IsClosed() {
		return -1, ErrStateClosed
	}
	if narg < 1 || narg > len(args) {
		return s.matchOption(narg, def, NilValue(), opts)
	}
	v := s.liveArg(args, narg-1)
	if v.IsNil() {
		return s.matchOption(narg, def, NilValue(), opts)
	}
	res, err := s.checkStringVal(args, narg, v)
	if err != nil {
		return -1, err
	}
	return s.matchOption(narg, res.str, res.val, opts)
}

// wrapStdlibArgErr converts a structured *luastdlib.ArgError into a Lua ArgError/TypeError
// formatted against the active call frame (resolving callee name, :method self, extraargs,
// and mt.__name).
func (s *State) wrapStdlibArgErr(args []Value, err error) error {
	var ae *luastdlib.ArgError
	if errors.As(err, &ae) {
		if ae.Kind == luastdlib.ArgErrType {
			return s.TypeError(args, ae.Arg, ae.Msg)
		}
		return s.ArgError(ae.Arg, ae.Msg)
	}
	return err
}

// RawMetatableByName retrieves a named metatable registered in the Lua registry
// (matching luaL_getmetatable), or nil if none exists.
func (s *State) RawMetatableByName(name string) *Table {
	if s.IsClosed() {
		return nil
	}
	ls, ok := s.LookupString(name)
	if !ok {
		return nil
	}
	if existing := s.Registry().RawGetStr(s, ls); existing.IsTable() {
		return s.asTable(existing)
	}
	return nil
}

// TestUserdata checks whether v is a full userdata whose metatable equals the registry
// metatable registered under name and whose Go payload is assignable to T
// (matching luaL_testudata).
func (s *State) TestUserdata[T any](v Value, name string) (T, bool) {
	var zero T
	if s.IsClosed() {
		return zero, false
	}
	u := s.AsUserdata(v)
	uMeta := s.UserdataMeta(u)
	if uMeta == nil || uMeta != s.RawMetatableByName(name) {
		return zero, false
	}
	return s.UserdataData[T](u)
}

// CheckUserdata validates 1-based argument narg as a full userdata carrying registry metatable
// name and a payload assignable to T (matching luaL_checkudata), raising TypeError on mismatch.
func (s *State) CheckUserdata[T any](args []Value, narg int, name string) (T, error) {
	var zero T
	if s.IsClosed() {
		return zero, ErrStateClosed
	}
	if narg >= 1 && narg <= len(args) {
		v := s.liveArg(args, narg-1)
		if data, ok := s.TestUserdata[T](v, name); ok {
			return data, nil
		}
		return zero, s.typeArgErr(narg, name, v, true)
	}
	return zero, s.typeArgErr(narg, name, NilValue(), false)
}
