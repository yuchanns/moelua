package moelua

import (
	"strings"
	"unsafe"

	"github.com/yuchanns/moelua/vm"
)

// Value is a 16-byte zero-pointer tagged Lua 5.5 value.
//
// GC Anchoring Rule: Go variables holding a Value pointing to a Lua table, closure,
// userdata, or coroutine are invisible to MoeLua's per-State Lua GC tracer. If a Go
// value must survive Lua execution or CollectGarbage without being reachable from Lua
// globals or tables, anchor it with (*State).Pin(v) and call (*Handle).Release when done.
type Value = vm.Value

// ValueType identifies the Lua 5.5 value type tag (matching lua.h LUA_T*).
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

// LightUserdataPtr constructs a Lua light userdata carrying an unsafe.Pointer address.
func LightUserdataPtr(p unsafe.Pointer) Value { return vm.LightUDValue(p) }

// String interns or allocates str as a Lua string Value owned by s.
func (s *State) String(str string) (Value, error) {
	ls, err := s.vm.TryIntern(str)
	if err != nil {
		return vm.NilValue(), err
	}
	return vm.StringValue(ls), nil
}

// Bytes interns or allocates a copy of b as a Lua string Value owned by s.
func (s *State) Bytes(b []byte) (Value, error) {
	ls, err := s.vm.TryInternBytes(b)
	if err != nil {
		return vm.NilValue(), err
	}
	return vm.StringValue(ls), nil
}

// ExternalString creates a Lua string backed by buf (matching lua_pushexternalstring).
// Strings up to 40 bytes are interned immediately and release (if non-nil) is invoked
// before returning. Longer strings reference buf without copying until Lua GC collects
// the string, at which point release (if non-nil) is invoked once.
func (s *State) ExternalString(buf []byte, release func()) (Value, error) {
	return s.vm.TryExternalString(buf, release)
}

// ExternalStringReadOnly creates a Lua string backed by an immutable Go string without
// copying when len(str) > 40 bytes (matching lua_pushexternalstring for static/immutable text).
func (s *State) ExternalStringReadOnly(str string, release func()) (Value, error) {
	return s.vm.TryExternalStringReadOnly(str, release)
}

// PushFString formats a Lua string using PUC-Rio Lua 5.5 specifiers (%%, %s, %f, %I,
// %p, %d, %c, %U), matching lua_pushfstring.
func (s *State) PushFString(format string, args ...any) (Value, error) {
	return s.vm.PushFString(format, args...)
}

// ToString returns a cloned Go string if v is a Lua string, or ("", false) otherwise.
func (s *State) ToString(v Value) (string, bool) {
	if !v.IsString() {
		return "", false
	}
	return strings.Clone(s.vm.StringOf(s.vm.AsString(v))), true
}

// StringView returns a zero-copy read-only Go string view into s's Arena if v is a Lua string,
// or ("", false) otherwise. The returned string is only valid while v remains alive in s and
// before s.Close() is called; use ToString when the string must outlive the State or GC.
func (s *State) StringView(v Value) (string, bool) {
	if !v.IsString() {
		return "", false
	}
	return s.vm.StringOf(s.vm.AsString(v)), true
}

// ToBytes returns a copied byte slice if v is a Lua string, or (nil, false) otherwise.
func (s *State) ToBytes(v Value) ([]byte, bool) {
	if !v.IsString() {
		return nil, false
	}
	return []byte(s.vm.StringOf(s.vm.AsString(v))), true
}

// CoerceString returns a cloned Go string if v is a Lua string or number
// (matching lua_tolstring without mutating stack slots).
func (s *State) CoerceString(v Value) (string, bool) {
	return s.vm.CoerceString(v)
}

// ToStringMeta converts v to a Go string honoring __tostring and __name metamethods
// (matching luaL_tolstring).
func (s *State) ToStringMeta(v Value) (string, error) {
	return s.vm.ToStringValue(v)
}

// FormatValue formats any Lua Value owned by s without invoking metamethods.
func (s *State) FormatValue(v Value) string {
	return s.vm.FormatValue(v)
}

// FormatNumber converts a numeric Value to its Lua 5.5 string representation
// (matching lua_numbertocstring).
func (s *State) FormatNumber(v Value) (string, bool) {
	return s.vm.FormatNumber(v)
}

// StringToNumber parses str as a Lua 5.5 numeral (matching lua_stringtonumber).
func (s *State) StringToNumber(str string) (Value, bool, error) {
	return s.vm.StringToNumber(str)
}

// CanCoerceNumber reports whether v is a number or a string convertible to a Lua 5.5 number
// (matching lua_isnumber).
func (s *State) CanCoerceNumber(v Value) bool {
	_, ok := s.vm.CoerceFloat(v)
	return ok
}

// ToGoFunc extracts a callable GoFunc if v is a Go/native function (matching lua_tocfunction),
// returning (nil, false) for Lua closures or non-functions.
func (s *State) ToGoFunc(v Value) (GoFunc, bool) {
	nf := s.vm.AsNative(v)
	if nf == nil {
		return nil, false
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

// CoerceInt converts an integer, exact-integer float, or numeric string Value to int64
// (matching lua_tointegerx).
func (s *State) CoerceInt(v Value) (int64, bool) {
	return s.vm.CoerceInt(v)
}

// CoerceFloat converts an integer, float, or numeric string Value to float64
// (matching lua_tonumberx).
func (s *State) CoerceFloat(v Value) (float64, bool) {
	return s.vm.CoerceFloat(v)
}

// NewUserdata creates a full Lua userdata carrying arbitrary Go data with optional
// user-value slot count nuvalue (defaults to 0), matching lua_newuserdatauv.
func (s *State) NewUserdata(data any, nuvalue ...int) (Value, error) {
	nuv := 0
	if len(nuvalue) > 0 {
		nuv = nuvalue[0]
	}
	return s.vm.TryNewUserdata(data, nuv)
}

// NewUserdataBytes creates a full Lua userdata backed by a zeroed contiguous Arena
// byte slice of length size with optional user-value slot count nuvalue (defaults to 0),
// matching lua_newuserdatauv with zero GoRefs allocation.
func (s *State) NewUserdataBytes(size int, nuvalue ...int) (Value, []byte, error) {
	nuv := 0
	if len(nuvalue) > 0 {
		nuv = nuvalue[0]
	}
	return s.vm.TryNewUserdataBytes(size, nuv)
}

// UserValueCount returns the number of associated user-value slots on full userdata u,
// or 0 if u is not a full userdata.
func (s *State) UserValueCount(u Value) int {
	if !u.IsUserdata() {
		return 0
	}
	return len(s.vm.UserdataUValues(s.vm.AsUserdata(u)))
}

// UserValue returns the 1-based user value n of full userdata v (matching lua_getiuservalue).
func (s *State) UserValue(v Value, n int) (Value, bool) {
	if !v.IsUserdata() || n < 1 {
		return vm.NilValue(), false
	}
	uvals := s.vm.UserdataUValues(s.vm.AsUserdata(v))
	if n > len(uvals) {
		return vm.NilValue(), false
	}
	return uvals[n-1], true
}

// SetUserValue updates the 1-based user value n of full userdata v (matching lua_setiuservalue).
func (s *State) SetUserValue(v Value, n int, val Value) bool {
	if !v.IsUserdata() || n < 1 {
		return false
	}
	u := s.vm.AsUserdata(v)
	if n > len(s.vm.UserdataUValues(u)) {
		return false
	}
	s.vm.SetUserdataUValue(u, n-1, val)
	return true
}

func (s *State) userdataPayload[T any](u *vm.Userdata) (T, bool) {
	var out T
	if p, isBytes := any(&out).(*[]byte); isBytes {
		if b, ok := s.vm.UserdataBytes(u); ok {
			*p = b
			return out, true
		}
	}
	return s.vm.UserdataData[T](u)
}

// Userdata extracts the Go payload stored on full userdata v if present and assignable to T.
// When T is []byte and v was created by NewUserdataBytes, returns the backing Arena slice
// directly with zero heap allocation.
func (s *State) Userdata[T any](v Value) (T, bool) {
	var zero T
	if !v.IsUserdata() {
		return zero, false
	}
	return s.userdataPayload[T](s.vm.AsUserdata(v))
}

// TestUserdata verifies that v is a full userdata whose metatable equals the registry
// metatable named tname (matching luaL_testudata) and extracts its payload as T.
// When T is []byte on a byte-block userdata, executes with zero heap allocation.
func (s *State) TestUserdata[T any](v Value, tname string) (T, bool) {
	var zero T
	if !v.IsUserdata() {
		return zero, false
	}
	mt, ok := s.GetMetatableByName(tname)
	if !ok || s.vm.GetMetatableOf(v) != s.vm.TableByRef(mt.ref) {
		return zero, false
	}
	return s.userdataPayload[T](s.vm.AsUserdata(v))
}

// CheckUserdata verifies that 1-based argument arg in args is a full userdata with
// registry metatable tname and payload T (matching luaL_checkudata), returning a Lua
// type error on mismatch. Executes with zero heap allocation on success for []byte.
func (s *State) CheckUserdata[T any](args []Value, arg int, tname string) (T, error) {
	v := argAt(args, arg)
	if data, ok := s.TestUserdata[T](v, tname); ok {
		return data, nil
	}
	var zero T
	return zero, s.TypeError(arg, v, tname)
}

// Handle is a 32-byte value-type GC root anchoring a Lua Value in its owning State.
// While pinned, Lua's per-State GC treats the value as reachable. Call Release when done.
type Handle struct {
	s    *State
	val  Value
	slot uint32
	gen  uint32
}

const (
	_ = uint(32 - unsafe.Sizeof(Handle{}))
	_ = uint(unsafe.Sizeof(Handle{}) - 32)
)

// Pin anchors v as a live GC root in s until Handle.Release is called.
func (s *State) Pin(v Value) Handle {
	slot, gen := s.vm.Pin(v)
	return Handle{s: s, val: v, slot: slot, gen: gen}
}

// Value returns the anchored Lua Value, or Nil() if already released.
func (h Handle) Value() Value {
	if h.s == nil || h.slot == 0 || !h.s.vm.IsPinned(h.slot, h.gen) {
		return vm.NilValue()
	}
	return h.val
}

// Release unpins the Handle so its Lua value may be collected when otherwise unreachable.
// Calling Release multiple times is safe and idempotent.
func (h *Handle) Release() {
	if h == nil || h.s == nil || h.slot == 0 {
		return
	}
	h.s.vm.Unpin(h.slot, h.gen)
	h.slot = 0
	h.gen = 0
	h.val = vm.NilValue()
}
