package moelua

import (
	"fmt"
	"strconv"
	"strings"
	"unsafe"

	"github.com/yuchanns/moelua/vm"
)

// ValueType identifies the Lua 5.5.1 basic type tag of a Value (lua.h: LUA_T*).
type ValueType = vm.ValueType

const (
	TypeNone          ValueType = vm.TypeNone          // -1 (LUA_TNONE)
	TypeNil           ValueType = vm.TypeNil           // 0  (LUA_TNIL)
	TypeBoolean       ValueType = vm.TypeBoolean       // 1  (LUA_TBOOLEAN)
	TypeLightUserdata ValueType = vm.TypeLightUserdata // 2  (LUA_TLIGHTUSERDATA)
	TypeNumber        ValueType = vm.TypeNumber        // 3  (LUA_TNUMBER)
	TypeString        ValueType = vm.TypeString        // 4  (LUA_TSTRING)
	TypeTable         ValueType = vm.TypeTable         // 5  (LUA_TTABLE)
	TypeFunction      ValueType = vm.TypeFunction      // 6  (LUA_TFUNCTION)
	TypeUserdata      ValueType = vm.TypeUserdata      // 7  (LUA_TUSERDATA)
	TypeThread        ValueType = vm.TypeThread        // 8  (LUA_TTHREAD)
)

// None returns the sentinel non-value corresponding to LUA_TNONE ("no value").
func None() Value { return vm.NoneValue() }

// LightUserdata creates a Lua light userdata Value holding an opaque uintptr identity.
func LightUserdata(id uintptr) Value { return vm.LightUDAddrValue(id) }

// LightUserdataPtr creates a Lua light userdata Value carrying the address of p.
func LightUserdataPtr[T any](p *T) Value {
	return vm.LightUDAddrValue(uintptr(unsafe.Pointer(p)))
}

// CanCoerceNumber reports whether v is a Lua number or a string convertible to a Lua number
// (matching lua_isnumber).
func (s *State) CanCoerceNumber(v Value) bool {
	if v.IsNumber() {
		return true
	}
	if v.IsString() {
		_, ok := s.vm.StringToNumber(s.vm.AsString(v).Str())
		return ok
	}
	return false
}

// ToNumber converts v to float64 if it is a number or valid decimal/hex numeric string
// (matching lua_tonumberx).
func (s *State) ToNumber(v Value) (float64, bool) {
	if f, ok := v.Float(); ok {
		return f, true
	}
	if v.IsString() {
		if nv, ok := s.vm.StringToNumber(s.vm.AsString(v).Str()); ok {
			return nv.Float()
		}
	}
	return 0, false
}

// ToInteger converts v to int64 if it is an integer, an exact integral float, or a numeric
// string with an exact integer representation (matching lua_tointegerx).
func (s *State) ToInteger(v Value) (int64, bool) {
	if i, ok := v.Int(); ok {
		return i, true
	}
	if v.IsString() {
		if nv, ok := s.vm.StringToNumber(s.vm.AsString(v).Str()); ok {
			return nv.Int()
		}
	}
	return 0, false
}

// CoerceString converts a Lua string or number into a Lua string Value and Go string copy
// (matching lua_tolstring). For numbers, a new Lua string is allocated under memory controls.
// For non-string/non-number values, returns (Nil(), "", false, nil).
func (s *State) CoerceString(v Value) (Value, string, bool, error) {
	if v.IsString() {
		return v, strings.Clone(s.vm.AsString(v).Str()), true, nil
	}
	if v.IsNumber() {
		str, _ := vm.NumberToString(v)
		sv, err := s.String(str)
		if err != nil {
			return Nil(), "", false, err
		}
		return sv, str, true, nil
	}
	return Nil(), "", false, nil
}

// StringView returns a zero-copy Go string view backed directly by v's Lua storage
// (only valid while v remains rooted and s remains open; use ToString for an owned copy).
func (s *State) StringView(v Value) (string, bool) {
	if !v.IsString() {
		return "", false
	}
	return s.vm.AsString(v).Str(), true
}

// ToBytes returns a fresh []byte copy of a Lua string Value, or (nil, false) if v is not a string.
func (s *State) ToBytes(v Value) ([]byte, bool) {
	if !v.IsString() {
		return nil, false
	}
	str := s.vm.AsString(v).Str()
	out := make([]byte, len(str))
	copy(out, str)
	return out, true
}

// RawLen returns the raw length of v without invoking __len metamethods (matching lua_rawlen):
// byte length for strings, border length for tables, byte size for byte-block userdata, and 0 otherwise.
func (s *State) RawLen(v Value) int {
	return s.vm.RawLen(v)
}

// ToGoFunc extracts the host GoFunc associated with v if v is a Go function/closure created
// through State (matching lua_tocfunction). For GoFunc1 wrappers, returns an adapter GoFunc.
func (s *State) ToGoFunc(v Value) (GoFunc, bool) {
	if !v.IsGoFunction() {
		return nil, false
	}
	nf := s.vm.AsNative(v)
	if nf == nil {
		return nil, false
	}
	if fn, ok := nf.HostFn.(GoFunc); ok && fn != nil {
		return fn, true
	}
	if fn1, ok := nf.HostFn.(GoFunc1); ok && fn1 != nil {
		return func(st *State, args []Value) ([]Value, error) {
			r, err := fn1(st, args)
			if err != nil {
				return nil, err
			}
			return []Value{r}, nil
		}, true
	}
	return func(st *State, args []Value) ([]Value, error) {
		return st.Call(v, args...)
	}, true
}

// Userdata extracts the Go payload stored inside full userdata v if assignable to T
// (Go 1.27 generic method). Works for both Go-value userdata and byte-block userdata ([]byte / any).
func (s *State) Userdata[T any](v Value) (T, bool) {
	var zero T
	if !v.IsUserdata() {
		return zero, false
	}
	return s.vm.UserdataData[T](s.vm.AsUserdata(v))
}

// ToPointer returns a stable non-zero identity pointer for tables, functions, threads,
// full userdata, and light userdata (matching lua_topointer). Returns 0 for primitives and strings.
func (s *State) ToPointer(v Value) uintptr {
	return s.vm.ObjectID(v)
}

// ArithOp identifies a Lua 5.5 arithmetic or bitwise operation (lua.h: LUA_OP*).
type ArithOp int

const (
	OpAdd  ArithOp = vm.OpAdd
	OpSub  ArithOp = vm.OpSub
	OpMul  ArithOp = vm.OpMul
	OpMod  ArithOp = vm.OpMod
	OpPow  ArithOp = vm.OpPow
	OpDiv  ArithOp = vm.OpDiv
	OpIDiv ArithOp = vm.OpIDiv
	OpBAnd ArithOp = vm.OpBAnd
	OpBOr  ArithOp = vm.OpBOr
	OpBXor ArithOp = vm.OpBXor
	OpShl  ArithOp = vm.OpShl
	OpShr  ArithOp = vm.OpShr
	OpUnm  ArithOp = vm.OpUnm
	OpBNot ArithOp = vm.OpBNot
)

// Arith evaluates a Lua 5.5 arithmetic or bitwise operation honoring metamethods (lua_arith).
// For unary operations (OpUnm, OpBNot), b is ignored.
func (s *State) Arith(op ArithOp, a, b Value) (Value, error) {
	v, err := s.vm.Arith(int(op), a, b)
	if err != nil {
		return Nil(), s.wrapError(err, ErrRun)
	}
	return v, nil
}

// CompareOp identifies a Lua 5.5 comparison operation (lua.h: LUA_OPEQ/OPLT/OPLE).
type CompareOp int

const (
	OpEq CompareOp = 0
	OpLt CompareOp = 1
	OpLe CompareOp = 2
)

// Compare evaluates a Lua 5.5 relational comparison honoring metamethods (lua_compare).
func (s *State) Compare(op CompareOp, a, b Value) (bool, error) {
	if a.IsNone() || b.IsNone() {
		return false, nil
	}
	var (
		res bool
		err error
	)
	switch op {
	case OpEq:
		res, err = s.vm.Equal(a, b)
	case OpLt:
		res, err = s.vm.LessThan(a, b)
	case OpLe:
		res, err = s.vm.LessEqual(a, b)
	default:
		return false, fmt.Errorf("moelua: invalid CompareOp %d", op)
	}
	if err != nil {
		return false, s.wrapError(err, ErrRun)
	}
	return res, nil
}

// Concat concatenates vals right-to-left honoring __concat metamethods (matching lua_concat).
func (s *State) Concat(vals ...Value) (Value, error) {
	v, err := s.vm.Concat(vals)
	if err != nil {
		return Nil(), s.wrapError(err, ErrRun)
	}
	return v, nil
}

// Len evaluates #v honoring __len metamethods and returning the raw result Value (matching lua_len).
func (s *State) Len(v Value) (Value, error) {
	r, err := s.vm.ValueLen(v)
	if err != nil {
		return Nil(), s.wrapError(err, ErrRun)
	}
	return r, nil
}

// LenInt evaluates #v honoring __len metamethods and converts the result to int64 (luaL_len).
func (s *State) LenInt(v Value) (int64, error) {
	n, err := s.vm.TableLen(v)
	if err != nil {
		return 0, s.wrapError(err, ErrRun)
	}
	return n, nil
}

// ToStringMeta converts v to a Go string honoring __tostring and __name metamethods
// (matching PUC-Rio luaL_tolstring).
func (s *State) ToStringMeta(v Value) (string, error) {
	str, err := s.vm.ToStringValue(v)
	if err != nil {
		return "", s.wrapError(err, ErrRun)
	}
	return strings.Clone(str), nil
}

// FormatNumber formats a numeric Value identically to Lua 5.5 lua_numbertocstring.
func FormatNumber(v Value) (string, bool) {
	return vm.NumberToString(v)
}

// StringToNumber parses str using Lua 5.5 numeral rules (matching lua_stringtonumber).
// On success returns (numValue, len(str)+1); on failure returns (Nil(), 0).
func (s *State) StringToNumber(str string) (Value, int) {
	v, ok := s.vm.StringToNumber(str)
	if !ok {
		return Nil(), 0
	}
	return v, len(str) + 1
}

// Bytes creates a Lua string directly from b without allocating an intermediate Go string,
// honoring State memory controls (matching lua_pushlstring).
func (s *State) Bytes(b []byte) (Value, error) {
	ls, err := s.vm.TryInternBytes(b)
	if err != nil {
		return Nil(), s.wrapError(err, ErrMem)
	}
	return vm.StringValue(ls), nil
}

// ExternalString creates a Lua 5.5 external string backed by buf without copying when len(buf) > 40
// (matching lua_pushexternalstring). For short strings (<= 40 bytes), the bytes are interned and
// release (if non-nil) is called exactly once before returning. For long strings, release is
// invoked once upon GC collection, State.Close, or allocation failure.
func (s *State) ExternalString(buf []byte, release func()) (Value, error) {
	ls, err := s.vm.TryExternalString(buf, release)
	if err != nil {
		return Nil(), s.wrapError(err, ErrMem)
	}
	return vm.StringValue(ls), nil
}

// ExternalStringReadOnly creates a Lua 5.5 external string backed by immutable Go string str
// without copying when len(str) > 40. Short strings (<= 40 bytes) are interned and release (if
// non-nil) is called exactly once before returning.
func (s *State) ExternalStringReadOnly(str string, release func()) (Value, error) {
	ls, err := s.vm.TryExternalStringReadOnly(str, release)
	if err != nil {
		return Nil(), s.wrapError(err, ErrMem)
	}
	return vm.StringValue(ls), nil
}

// encodeLuaUTF8 encodes x into PUC-Rio Lua 5.5 extended UTF-8 (luaO_utf8esc, up to 0x7FFFFFFF).
func encodeLuaUTF8(x uint64) string {
	var buf [8]byte
	if x < 0x80 {
		buf[0] = byte(x)
		return string(buf[:1])
	}
	mfb := uint64(0x3f)
	n := 1
	for {
		buf[8-n] = byte(0x80 | (x & 0x3f))
		x >>= 6
		mfb >>= 1
		n++
		if x <= mfb {
			break
		}
	}
	buf[8-n] = byte((^mfb << 1) | x)
	return string(buf[8-n:])
}

func asInt64Arg(a any) int64 {
	switch v := a.(type) {
	case int:
		return int64(v)
	case int8:
		return int64(v)
	case int16:
		return int64(v)
	case int32:
		return int64(v)
	case int64:
		return v
	case uint:
		return int64(v)
	case uint8:
		return int64(v)
	case uint16:
		return int64(v)
	case uint32:
		return int64(v)
	case uint64:
		return int64(v)
	case float32:
		return int64(v)
	case float64:
		return int64(v)
	case Value:
		if i, ok := v.Int(); ok {
			return i
		}
		return 0
	default:
		return 0
	}
}

func asFloat64Arg(a any) float64 {
	switch v := a.(type) {
	case float64:
		return v
	case float32:
		return float64(v)
	case int:
		return float64(v)
	case int8:
		return float64(v)
	case int16:
		return float64(v)
	case int32:
		return float64(v)
	case int64:
		return float64(v)
	case uint:
		return float64(v)
	case uint8:
		return float64(v)
	case uint16:
		return float64(v)
	case uint32:
		return float64(v)
	case uint64:
		return float64(v)
	case Value:
		if f, ok := v.Float(); ok {
			return f
		}
		return 0
	default:
		return 0
	}
}

// PushFString formats a Lua string using PUC-Rio Lua 5.5 lua_pushfstring specifiers:
// %%, %s, %f, %I, %p, %d, %c, %U. Unknown specifiers are preserved verbatim.
func (s *State) PushFString(format string, args ...any) (Value, error) {
	var sb strings.Builder
	sb.Grow(len(format))
	ai := 0
	nextArg := func() any {
		if ai < len(args) {
			a := args[ai]
			ai++
			return a
		}
		return nil
	}
	for i := 0; i < len(format); i++ {
		if format[i] != '%' || i+1 >= len(format) {
			sb.WriteByte(format[i])
			continue
		}
		i++
		switch format[i] {
		case '%':
			sb.WriteByte('%')
		case 's':
			arg := nextArg()
			switch v := arg.(type) {
			case nil:
				sb.WriteString("(null)")
			case string:
				sb.WriteString(v)
			case []byte:
				sb.Write(v)
			case Value:
				if str, ok := s.StringView(v); ok {
					sb.WriteString(str)
				} else {
					sb.WriteString(s.FormatValue(v))
				}
			default:
				fmt.Fprint(&sb, v)
			}
		case 'f':
			f := asFloat64Arg(nextArg())
			sb.WriteString(vm.FormatFloat(f))
		case 'I':
			sb.WriteString(strconv.FormatInt(asInt64Arg(nextArg()), 10))
		case 'd':
			sb.WriteString(strconv.FormatInt(int64(int32(asInt64Arg(nextArg()))), 10))
		case 'c':
			sb.WriteByte(byte(asInt64Arg(nextArg())))
		case 'U':
			u := uint64(asInt64Arg(nextArg())) & 0x7FFFFFFF
			sb.WriteString(encodeLuaUTF8(u))
		case 'p':
			arg := nextArg()
			var addr uintptr
			switch v := arg.(type) {
			case nil:
				addr = 0
			case uintptr:
				addr = v
			case unsafe.Pointer:
				addr = uintptr(v)
			case Value:
				addr = s.ToPointer(v)
			default:
				fmt.Fprintf(&sb, "%p", v)
				continue
			}
			if addr == 0 {
				sb.WriteString("(null)")
			} else {
				fmt.Fprintf(&sb, "0x%x", addr)
			}
		default:
			sb.WriteByte('%')
			sb.WriteByte(format[i])
		}
	}
	return s.String(sb.String())
}

// ClosureUpvalue reads the 1-based upvalue idx of the currently executing Go closure
// (matching lua_upvalueindex(idx)). Returns None() if outside a Go closure or out of range.
func (s *State) ClosureUpvalue(idx int) Value {
	if idx < 1 {
		return None()
	}
	fn, _ := s.vm.CurrentNativeClosure()
	if fn.IsNil() {
		return None()
	}
	v, ok := s.vm.GetNativeUpvalue(fn, idx)
	if !ok {
		return None()
	}
	return v
}

// SetClosureUpvalue writes val to the 1-based upvalue idx of the currently executing Go closure
// with a GC write barrier. Returns false if outside a Go closure or idx is out of range.
func (s *State) SetClosureUpvalue(idx int, val Value) bool {
	if idx < 1 {
		return false
	}
	fn, _ := s.vm.CurrentNativeClosure()
	if fn.IsNil() {
		return false
	}
	return s.vm.SetNativeUpvalue(fn, idx, val)
}
