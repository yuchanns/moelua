package moelua

import (
	"strings"
	"unsafe"

	"github.com/yuchanns/moelua/vm"
)

// Value is a 16-byte zero-pointer tagged Lua 5.5.1 value.
//
// GC Anchoring Rule: Go variables holding a Value pointing to a Lua table, closure,
// userdata, or coroutine are invisible to MoeLua's per-State Lua GC tracer. If a Go
// value must survive Lua execution or GCCollect without being reachable from Lua globals
// or tables, anchor it with (*State).Pin(v) and call Handle.Release when done.
type Value = vm.Value

// ValueType identifies the Lua 5.5.1 value type tag (matching lua.h LUA_T*).
type ValueType = vm.ValueType

const (
	TypeNone          ValueType = vm.TypeNone
	TypeNil           ValueType = vm.TypeNil
	TypeBoolean       ValueType = vm.TypeBoolean
	TypeLightUserdata ValueType = vm.TypeLightUserdata
	TypeNumber        ValueType = vm.TypeNumber
	TypeString        ValueType = vm.TypeString
	TypeTable         ValueType = vm.TypeTable
	TypeFunction      ValueType = vm.TypeFunction
	TypeUserdata      ValueType = vm.TypeUserdata
	TypeThread        ValueType = vm.TypeThread
)

// None returns the Lua "no value" sentinel (matching LUA_TNONE).
func None() Value { return vm.NoneValue() }

// Nil returns the Lua nil value.
func Nil() Value { return vm.NilValue() }

// Bool returns a Lua boolean value.
func Bool(b bool) Value { return vm.BoolValue(b) }

// Int returns a Lua 64-bit integer value.
func Int(i int64) Value { return vm.IntValue(i) }

// Float returns a Lua 64-bit floating-point value.
func Float(f float64) Value { return vm.FloatValue(f) }

// LightUserdata constructs a Lua light userdata carrying an opaque address or token.
func LightUserdata(addr uintptr) Value { return vm.LightUDAddrValue(addr) }

// LightUserdataPtr constructs a Lua light userdata carrying a typed Go pointer address.
func LightUserdataPtr[T any](p *T) Value { return vm.LightUDValue(unsafe.Pointer(p)) }

// String interns or allocates str as a Lua string Value owned by s.
func (s *State) String(str string) (Value, error) {
	ls, err := s.vm.TryIntern(str)
	if err != nil {
		return vm.NilValue(), s.notifyPanic(err)
	}
	return vm.StringValue(ls), nil
}

// Bytes interns or allocates a copy of b as a Lua string Value owned by s without
// creating a temporary Go string copy.
func (s *State) Bytes(b []byte) (Value, error) {
	ls, err := s.vm.TryInternBytes(b)
	if err != nil {
		return vm.NilValue(), s.notifyPanic(err)
	}
	return vm.StringValue(ls), nil
}

// ExternalString creates a zero-copy external Lua string backed by buf (matching PUC-Rio
// Lua 5.5.1 lua_pushexternalstring). External strings of any length (including 0B and <=40B)
// remain external until collected by Lua GC or State.Close, at which point release (if non-nil)
// is invoked once. Only the 32B header counts toward GCCount(); full payload bytes count toward
// MemoryUsage()/SetMemoryLimit/AllocHook. If header allocation fails with ErrMem, release is
// called once before returning the error.
func (s *State) ExternalString(buf []byte, release func()) (Value, error) {
	v, err := s.vm.TryExternalString(buf, release)
	return v, s.notifyPanic(err)
}

// ExternalStringReadOnly creates a zero-copy external Lua string backed by an immutable
// Go string str (matching lua_pushexternalstring for read-only/static text).
func (s *State) ExternalStringReadOnly(str string, release func()) (Value, error) {
	v, err := s.vm.TryExternalStringReadOnly(str, release)
	return v, s.notifyPanic(err)
}

// PushFString formats a Lua string supporting PUC-Rio Lua 5.5.1 specifiers
// (%%, %s, %f, %I, %p, %d, %c, %U), matching lua_pushfstring.
func (s *State) PushFString(format string, args ...any) (Value, error) {
	v, err := s.vm.PushFString(format, args...)
	return v, s.notifyPanic(err)
}

// CanCoerceNumber reports whether v is a number or a string convertible to a Lua 5.5.1
// number (matching lua_isnumber).
func (s *State) CanCoerceNumber(v Value) bool {
	_, ok := s.vm.CoerceFloat(v)
	return ok
}

// ToNumber converts an integer, float, or numeric string Value to float64 (matching lua_tonumberx).
func (s *State) ToNumber(v Value) (float64, bool) {
	return s.vm.CoerceFloat(v)
}

// ToInteger converts an integer, exact-integer float, or numeric string Value to int64
// (matching lua_tointegerx).
func (s *State) ToInteger(v Value) (int64, bool) {
	return s.vm.CoerceInt(v)
}

// ToString returns a safe cloned Go string copy if v is a Lua string, or ("", false) otherwise.
func (s *State) ToString(v Value) (string, bool) {
	sv, ok := s.vm.StringView(v)
	if !ok {
		return "", false
	}
	return strings.Clone(sv), true
}

// CoerceString converts a Lua string or number to a Lua string Value and safe cloned Go string
// (matching lua_tolstring). Returns (Nil(), "", false, nil) for non-string/non-number values.
func (s *State) CoerceString(v Value) (Value, string, bool, error) {
	sv, str, ok, err := s.vm.CoerceString(v)
	return sv, str, ok, s.notifyPanic(err)
}

// StringView returns a zero-copy read-only Go string view into s's Arena if v is a Lua string,
// or ("", false) otherwise. The view is only valid while v remains alive in s and before s.Close().
func (s *State) StringView(v Value) (string, bool) {
	return s.vm.StringView(v)
}

// ToBytes returns an owned byte slice copy if v is a Lua string, or (nil, false) otherwise.
func (s *State) ToBytes(v Value) ([]byte, bool) {
	sv, ok := s.vm.StringView(v)
	if !ok {
		return nil, false
	}
	return []byte(sv), true
}

// RawLen returns the raw length of a string (bytes), table (#t without __len), or byte-block
// userdata (allocated byte length), or 0 for other types (matching lua_rawlen).
func (s *State) RawLen(v Value) int {
	return s.vm.RawLen(v)
}

// RawEqual implements Lua 5.5.1 rawequal(a, b) without invoking metamethods (matching lua_rawequal).
func (s *State) RawEqual(a, b Value) bool {
	return s.vm.RawEqual(a, b)
}

// ToGoFunc extracts a callable GoFunc if v is a Go/native function (matching lua_tocfunction),
// returning (nil, false) for Lua closures or non-functions.
func (s *State) ToGoFunc(v Value) (GoFunc, bool) {
	if !v.IsGoFunction() {
		return nil, false
	}
	nf := s.vm.AsNative(v)
	if nf == nil {
		return nil, false
	}
	if gf, ok := nf.HostFn.(GoFunc); ok && gf != nil {
		return gf, true
	}
	if nf.FastFn != nil {
		fast := nf.FastFn
		return func(st *State, args []Value) ([]Value, error) {
			rv, err := fast(&st.vm, args)
			if err != nil {
				return nil, err
			}
			return []Value{rv}, nil
		}, true
	}
	if nf.Fn != nil {
		fn := nf.Fn
		return func(st *State, args []Value) ([]Value, error) {
			return fn(&st.vm, args)
		}, true
	}
	return nil, false
}

// FormatValue formats any Lua Value owned by s as a Go string without invoking metamethods.
func (s *State) FormatValue(v Value) string {
	return s.vm.FormatValue(v)
}

// FormatNumber converts a numeric Value to its Lua 5.5.1 string representation
// (matching lua_numbertocstring). Returns ("", false) for non-numbers.
func (s *State) FormatNumber(v Value) (string, bool) {
	return s.vm.FormatNumber(v)
}

// StringToNumber parses str as a Lua 5.5.1 numeral (matching lua_stringtonumber).
// Returns (value, len(str)+1) on success, or (Nil(), 0) on failure.
func (s *State) StringToNumber(str string) (Value, int) {
	return s.vm.StringToNumber(str)
}

// ToStringMeta converts any Lua value to a Lua string Value honoring __tostring and __name
// metamethods (matching lauxlib.c:luaL_tolstring).
func (s *State) ToStringMeta(v Value) (Value, error) {
	sv, err := s.vm.ToStringMeta(v)
	return sv, s.notifyPanic(err)
}

// Arith performs one of the 14 Lua 5.5.1 arithmetic or bitwise operations honoring metamethods
// (matching lua_arith). For OpUnm and OpBNot, b is ignored.
func (s *State) Arith(op ArithOp, a, b Value) (Value, error) {
	v, err := s.vm.Arith(op, a, b)
	return v, s.notifyPanic(err)
}

// Compare performs one of the 3 Lua 5.5.1 comparisons (OpEq, OpLt, OpLe) honoring metamethods
// (matching lua_compare).
func (s *State) Compare(op CompareOp, a, b Value) (bool, error) {
	ok, err := s.vm.Compare(op, a, b)
	return ok, s.notifyPanic(err)
}

// Concat concatenates vals right-to-left honoring __concat metamethods (matching lua_concat).
// Returns "" for 0 values and vals[0] unchanged for 1 value.
func (s *State) Concat(vals ...Value) (Value, error) {
	v, err := s.vm.Concat(vals...)
	return v, s.notifyPanic(err)
}

// Len returns the Lua length (#v) of v honoring __len metamethods (matching lua_len).
func (s *State) Len(v Value) (Value, error) {
	lv, err := s.vm.Len(v)
	return lv, s.notifyPanic(err)
}

// LenInt returns the Lua integer length of v honoring __len (matching luaL_len).
func (s *State) LenInt(v Value) (int64, error) {
	n, err := s.vm.LenInt(v)
	return n, s.notifyPanic(err)
}

// NewUserdata allocates a full noscan Lua userdata carrying Go data with optional nuvalue
// Lua user-value slots (default 0, matching lua_newuserdatauv).
func (s *State) NewUserdata(data any, nuvalue ...int) (Value, error) {
	nuv := 0
	if len(nuvalue) > 0 {
		nuv = nuvalue[0]
	}
	v, err := s.vm.TryNewUserdata(data, nuv)
	return v, s.notifyPanic(err)
}

// NewUserdataBytes allocates a full noscan Lua userdata backed by a zeroed contiguous Arena
// byte block of length size with optional nuvalue Lua user-value slots (default 0, zero GoRefs
// allocation, matching lua_newuserdatauv).
func (s *State) NewUserdataBytes(size int, nuvalue ...int) (Value, []byte, error) {
	nuv := 0
	if len(nuvalue) > 0 {
		nuv = nuvalue[0]
	}
	v, b, err := s.vm.TryNewUserdataBytes(size, nuv)
	return v, b, s.notifyPanic(err)
}

// UserValueCount returns the number of Lua user-value slots attached to full userdata u (0 if not userdata).
func (s *State) UserValueCount(u Value) int {
	return s.vm.UserValueCount(u)
}

// GetUserValue returns the 1-based n-th user value of full userdata u (matching lua_getiuservalue).
func (s *State) GetUserValue(u Value, n int) (Value, bool) {
	return s.vm.GetUserValue(u, n)
}

// SetUserValue assigns val to the 1-based n-th user value of full userdata u with GC write barrier
// (matching lua_setiuservalue). Returns false if u is not userdata or n is out of range.
func (s *State) SetUserValue(u Value, n int, val Value) bool {
	return s.vm.SetUserValue(u, n, val)
}

func extractUserdata[T any](s *State, u *vm.Userdata) (T, bool) {
	var zero T
	if dst, isBytes := any(&zero).(*[]byte); isBytes {
		if b, ok := s.vm.UserdataBytes(u); ok {
			*dst = b
			return zero, true
		}
		return s.vm.UserdataData[T](u)
	}
	if v, ok := s.vm.UserdataData[T](u); ok {
		return v, true
	}
	if b, ok := s.vm.UserdataBytes(u); ok {
		if tv, ok := any(b).(T); ok {
			return tv, true
		}
	}
	return zero, false
}

// Userdata extracts the Go payload (or zero-copy Arena []byte slice for byte-block userdata)
// from full userdata v if present and assignable to T (matching lua_touserdata).
func (s *State) Userdata[T any](v Value) (T, bool) {
	var zero T
	if !v.IsUserdata() {
		return zero, false
	}
	return extractUserdata[T](s, s.vm.AsUserdata(v))
}

// TestUserdata verifies that v is a full userdata whose metatable equals registry[tname]
// and extracts its payload as T (matching lauxlib.c:luaL_testudata). For T = []byte, returns
// the Arena byte slice directly with zero allocation.
func (s *State) TestUserdata[T any](v Value, tname string) (T, bool) {
	var zero T
	u, ok := s.vm.TestUserdataRaw(v, tname)
	if !ok {
		return zero, false
	}
	return extractUserdata[T](s, u)
}

// CheckUserdata validates 1-based argument narg as a full userdata with registry metatable
// tname and extracts its payload as T (matching lauxlib.c:luaL_checkudata).
func (s *State) CheckUserdata[T any](args []Value, narg int, tname string) (T, error) {
	var zero T
	u, err := s.vm.CheckUserdataRaw(args, narg, tname)
	if err != nil {
		return zero, s.notifyPanic(err)
	}
	v, ok := extractUserdata[T](s, u)
	if !ok {
		return zero, s.TypeError(args, narg, tname)
	}
	return v, nil
}
