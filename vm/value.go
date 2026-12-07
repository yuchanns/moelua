package vm

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/luastdlib"
)

// Value is a 16-byte zero-pointer (noscan, ptrdata == 0) tagged Lua 5.5 value.
// Because Value contains zero Go pointers, Go's GC never scans Lua stacks, tables,
// closures, upvalues, or inline caches, and writing Values emits zero Go write barriers.
//
// Tag encoding:
//
//	0, 1: Int / Float (polarity selected by !moeluafloatnil vs moeluafloatnil) -> IsNumber: tag <= 1
//	2:    Nil         (bits == 0)
//	3:    False       (bits == 0) -> IsFalsy: tag-2 <= 1
//	4:    True        (bits == 0) -> IsBool:  tag-3 <= 1
//	5:    LightUD     (bits == opaque pointer address, 0 for nil light userdata)
//	6:    TokenLightUD(bits == non-owning debug.upvalueid token)
//	7:    StaticNative(bits == 1-based index into process-wide immutable staticNatives table)
//	8:    FrozenString(bits == arena.ObjRef in process-wide read-only stdTemplate.strArena)
//	--- Per-State Arena GC-managed ObjRefs (tag >= tagFirstGC && tag <= tagLastGC) ---
//	9:    String      (bits == arena.ObjRef in State.arena, gcKindShortStr / gcKindLongStr)
//	10:   Closure     (bits == arena.ObjRef in State.arena, gcKindClosure)
//	11:   Native      (bits == arena.ObjRef in State.arena, gcKindNative)
//	12:   Table       (bits == arena.ObjRef in State.arena, gcKindTable)
//	13:   Userdata    (bits == arena.ObjRef in State.arena, gcKindUserdata)
//	14:   Thread      (bits == arena.ObjRef in State.arena, gcKindThread)
//	15:   DeadKey     (internal swept hash-tombstone marker; never escapes to Lua)
type Value struct {
	bits uint64
	tag  uint64
}

// Compile-time assertion: sizeof(Value) == 16 bytes.
const (
	_ = uint(16 - unsafe.Sizeof(Value{}))
	_ = uint(unsafe.Sizeof(Value{}) - 16)
)

const (
	tagNil          uint64 = 2
	tagFalse        uint64 = 3
	tagTrue         uint64 = 4
	tagLightUD      uint64 = 5
	tagTokenLightUD uint64 = 6
	tagStaticNative uint64 = 7
	tagFrozenString uint64 = 8
	tagString       uint64 = 9
	tagClosure      uint64 = 10
	tagNative       uint64 = 11
	tagTable        uint64 = 12
	tagUserdata     uint64 = 13
	tagThread       uint64 = 14
	tagDeadKey      uint64 = 15
	tagNone         uint64 = 16

	tagFirstGC     = tagString
	tagFirstWeakGC = tagClosure
	tagLastGC      = tagThread
)

// ValueType identifies the Lua 5.5 value type tag (matching lua.h LUA_T*).
type ValueType int

const (
	TypeNone          ValueType = -1
	TypeNil           ValueType = 0
	TypeBoolean       ValueType = 1
	TypeLightUserdata ValueType = 2
	TypeNumber        ValueType = 3
	TypeString        ValueType = 4
	TypeTable         ValueType = 5
	TypeFunction      ValueType = 6
	TypeUserdata      ValueType = 7
	TypeThread        ValueType = 8
)

// String returns the Lua 5.5 type name for t (matching lua_typename).
func (t ValueType) String() string {
	switch t {
	case TypeNone:
		return "no value"
	case TypeNil:
		return "nil"
	case TypeBoolean:
		return "boolean"
	case TypeLightUserdata, TypeUserdata:
		return "userdata"
	case TypeNumber:
		return "number"
	case TypeString:
		return "string"
	case TypeTable:
		return "table"
	case TypeFunction:
		return "function"
	case TypeThread:
		return "thread"
	default:
		return "no value"
	}
}

// ErrorKind classifies a Lua 5.5 status or error code (matching lua.h LUA_OK..LUA_ERRFILE).
type ErrorKind uint8

const (
	ErrOK     ErrorKind = 0
	ErrYield  ErrorKind = 1
	ErrRun    ErrorKind = 2
	ErrSyntax ErrorKind = 3
	ErrMem    ErrorKind = 4
	ErrErr    ErrorKind = 5
	ErrFile   ErrorKind = 6
)

// String returns the canonical symbolic name of k.
func (k ErrorKind) String() string {
	switch k {
	case ErrOK:
		return "ok"
	case ErrYield:
		return "yield"
	case ErrRun:
		return "runtime error"
	case ErrSyntax:
		return "syntax error"
	case ErrMem:
		return "memory error"
	case ErrErr:
		return "error handler error"
	case ErrFile:
		return "file error"
	default:
		return "unknown error"
	}
}

// GC object kind tags stored in arena.GCHeader.Kind for every Arena-managed VM object.
const (
	gcKindShortStr uint8 = 1
	gcKindLongStr  uint8 = 2
	gcKindTable    uint8 = 3
	gcKindShape    uint8 = 4
	gcKindClosure  uint8 = 5
	gcKindUpvalue  uint8 = 6
	gcKindNative   uint8 = 7
	gcKindUserdata uint8 = 8
	gcKindThread   uint8 = 9
	gcKindProto    uint8 = 10
)

const (
	udFlagBytes uint8 = 1 << 0 // raw Arena byte-block payload stored at bytesRef[0:bytesLen]
	udFlagFile  uint8 = 1 << 1 // stdlib *luaFile payload bridged via dataRef
)

// Userdata is a 48-byte noscan Lua full userdata stored inside State.arena.
// Its Go host payload is bridged via dataRef in State.goRefs (or raw Arena bytes via
// bytesRef/bytesLen when udFlagBytes is set) and released automatically when Lua's Arena
// GC sweeps the userdata.
type Userdata struct {
	hdr       arena.GCHeader // 8B: Kind=gcKindUserdata, Flags=udFlag*
	dataRef   arena.GoHandle // 8B: GoRefs handle for Go `any` payload (NullGoHandle if nil/bytes)
	self      arena.ObjRef   // 4B: own ObjRef inside State.arena
	metaRef   arena.ObjRef   // 4B: metatable Table ObjRef (NullRef if nil)
	uvalsRef  arena.ObjRef   // 4B: raw Arena []Value for Lua user values (NullRef if nUValues==0)
	gcRefsRef arena.ObjRef   // 4B: raw Arena []Value for internal GC-traced refs (NullRef if nGCRefs==0)
	nUValues  uint32         // 4B
	nGCRefs   uint32         // 4B
	bytesRef  arena.ObjRef   // 4B: raw Arena byte-block ObjRef (NullRef unless udFlagBytes)
	bytesLen  uint32         // 4B: exact length of raw Arena byte-block -> 48B exact
}

const (
	_ = uint(48 - unsafe.Sizeof(Userdata{}))
	_ = uint(unsafe.Sizeof(Userdata{}) - 48)
)

const (
	natFlagCollectable uint8 = 1 << 0
)

// ArenaNative is a 32-byte noscan Lua C-closure / dynamic native function stored in State.arena.
// The Go *NativeFunc callback descriptor is bridged via goRef in State.goRefs and released
// when Lua's Arena GC sweeps this ArenaNative.
type ArenaNative struct {
	hdr         arena.GCHeader // 8B: Kind=gcKindNative, Flags=natFlag*
	goRef       arena.GoHandle // 8B: GoRefs handle for *NativeFunc
	self        arena.ObjRef   // 4B: own ObjRef inside State.arena
	upvalsRef   arena.ObjRef   // 4B: raw Arena []Value of captured C upvalues
	upvalIDsRef arena.ObjRef   // 4B: raw Arena []uint64 of lazy debug.upvalueid tokens
	nUpvals     uint16         // 2B: actual captured upvals length
	numUpvals   uint8          // 1B: logical C closure upvalue count
	intrinsic   uint8          // 1B: cached Intrinsic ID
}

const (
	_ = uint(32 - unsafe.Sizeof(ArenaNative{}))
	_ = uint(unsafe.Sizeof(ArenaNative{}) - 32)
)

func (an *ArenaNative) isCollectable() bool {
	return an != nil && an.hdr.Flags&natFlagCollectable != 0
}

// LuaError wraps any Lua Value raised via error(v) so pcall/xpcall preserve non-string errors verbatim.
type LuaError struct {
	Val       Value
	Kind      ErrorKind
	Cause     error
	msg       string // pre-formatted Go string cached when escaping to Go host (safe across GC / State.Close)
	hasMsg    bool
	xpHandled bool // true once an enclosing xpcall message handler has already run for this error
	isMemErr  bool // true for LUA_ERRMEM allocation failures (bypass xpcall message handlers per Lua 5.5 §2.3)
}

// Error formats the Lua error message as a Go string.
func (e *LuaError) Error() string {
	if e.hasMsg {
		return e.msg
	}
	return FormatValue(e.Val)
}

// Unwrap returns the underlying Go cause error, if any.
func (e *LuaError) Unwrap() error {
	return e.Cause
}

// ErrorKind returns the Lua 5.5 ErrorKind classification for e.
func (e *LuaError) ErrorKind() ErrorKind {
	if e.Kind != ErrOK {
		return e.Kind
	}
	if e.isMemErr {
		return ErrMem
	}
	return ErrRun
}

func NoneValue() Value  { return Value{tag: tagNone} }
func NilValue() Value   { return Value{tag: tagNil} }
func FalseValue() Value { return Value{tag: tagFalse} }
func TrueValue() Value  { return Value{tag: tagTrue} }
func BoolValue(b bool) Value {
	if b {
		return Value{tag: tagTrue}
	}
	return Value{tag: tagFalse}
}

func deadKeyValue() Value { return Value{tag: tagDeadKey} }

func StringValue(ls *LuaString) Value {
	if ls == nil {
		return NilValue()
	}
	if ls.IsFixed() {
		return Value{bits: uint64(ls.self), tag: tagFrozenString}
	}
	return Value{bits: uint64(ls.self), tag: tagString}
}

func TableValue(t *Table) Value {
	if t == nil {
		return NilValue()
	}
	return Value{bits: uint64(t.self), tag: tagTable}
}

func ClosureValue(c *Closure) Value {
	if c == nil {
		return NilValue()
	}
	return Value{bits: uint64(c.self), tag: tagClosure}
}

func ArenaNativeValue(an *ArenaNative) Value {
	if an == nil {
		return NilValue()
	}
	return Value{bits: uint64(an.self), tag: tagNative}
}

func ThreadValue(th *Thread) Value {
	if th == nil {
		return NilValue()
	}
	return Value{bits: uint64(th.self), tag: tagThread}
}

func UserdataValue(u *Userdata) Value {
	if u == nil {
		return NilValue()
	}
	return Value{bits: uint64(u.self), tag: tagUserdata}
}

func tableRefValue(ref arena.ObjRef) Value {
	if ref == arena.NullRef {
		return NilValue()
	}
	return Value{bits: uint64(ref), tag: tagTable}
}

func closureRefValue(ref arena.ObjRef) Value {
	if ref == arena.NullRef {
		return NilValue()
	}
	return Value{bits: uint64(ref), tag: tagClosure}
}

func threadRefValue(ref arena.ObjRef) Value {
	if ref == arena.NullRef {
		return NilValue()
	}
	return Value{bits: uint64(ref), tag: tagThread}
}

func userdataRefValue(ref arena.ObjRef) Value {
	if ref == arena.NullRef {
		return NilValue()
	}
	return Value{bits: uint64(ref), tag: tagUserdata}
}

func stringRefValue(ref arena.ObjRef, frozen bool) Value {
	if ref == arena.NullRef {
		return NilValue()
	}
	if frozen {
		return Value{bits: uint64(ref), tag: tagFrozenString}
	}
	return Value{bits: uint64(ref), tag: tagString}
}

func LightUDValue(p unsafe.Pointer) Value {
	return Value{bits: uint64(uintptr(p)), tag: tagLightUD}
}

// LightUDAddrValue constructs a light userdata carrying an opaque uintptr address.
func LightUDAddrValue(addr uintptr) Value {
	return Value{bits: uint64(addr), tag: tagLightUD}
}

// ValueRef returns the raw Arena object reference encoded inside a reference Value.
func ValueRef(v Value) uint32 {
	return uint32(v.bits)
}

// TableRefValue constructs a Table Value from a raw Arena object reference (0 -> NilValue).
func TableRefValue(ref uint32) Value {
	return tableRefValue(arena.ObjRef(ref))
}

// ThreadRefValue constructs a Thread Value from a raw Arena object reference (0 -> NilValue).
func ThreadRefValue(ref uint32) Value {
	return threadRefValue(arena.ObjRef(ref))
}

// LightUDTokenValue constructs a non-owning light userdata identified by an opaque uint64 token
// without pinning any Go heap pointer (used by debug.upvalueid).
func LightUDTokenValue(id uint64) Value {
	return Value{bits: id, tag: tagTokenLightUD}
}

// IsNone reports whether v is the LUA_TNONE "no value" sentinel.
func (v Value) IsNone() bool { return v.tag == tagNone }

// IsNil reports whether v is Lua nil.
func (v Value) IsNil() bool { return v.tag == tagNil }

// IsNoneOrNil reports whether v is either None or nil.
func (v Value) IsNoneOrNil() bool { return v.tag == tagNil || v.tag == tagNone }

func (v Value) isFalse() bool { return v.tag == tagFalse }
func (v Value) isTrue() bool  { return v.tag == tagTrue }

// IsBool reports whether v is a Lua boolean.
func (v Value) IsBool() bool { return v.tag-tagFalse <= 1 }

// Bool returns (b, true) if v is a Lua boolean, or (false, false) otherwise.
func (v Value) Bool() (bool, bool) {
	if v.tag == tagTrue {
		return true, true
	}
	if v.tag == tagFalse {
		return false, true
	}
	return false, false
}

// ToBool converts v to Go bool using Lua truthiness semantics (only nil, none, and false are falsy).
func (v Value) ToBool() bool {
	return v.tag != tagNil && v.tag != tagFalse && v.tag != tagNone
}

// isFalsy reports whether v is nil or false in 1 SUB + 1 CMP.
func (v Value) isFalsy() bool {
	return v.tag-tagNil <= 1
}

// IsNumber reports whether v is an int64 or float64 in 1 CMP.
func (v Value) IsNumber() bool {
	return v.tag <= 1
}

// IsString reports whether v is a Lua string.
func (v Value) IsString() bool { return v.tag-tagFrozenString <= 1 }

// CanCoerceString reports whether v is a Lua string or number coercible to string.
func (v Value) CanCoerceString() bool { return v.IsString() || v.IsNumber() }

func (v Value) isFrozenString() bool { return v.tag == tagFrozenString }

// IsTable reports whether v is a Lua table.
func (v Value) IsTable() bool { return v.tag == tagTable }

func (v Value) isClosure() bool      { return v.tag == tagClosure }
func (v Value) isStaticNative() bool { return v.tag == tagStaticNative }
func (v Value) isDynNative() bool    { return v.tag == tagNative }
func (v Value) isNative() bool       { return v.tag == tagStaticNative || v.tag == tagNative }

// IsGoFunction reports whether v is a Go/native function.
func (v Value) IsGoFunction() bool { return v.tag == tagStaticNative || v.tag == tagNative }

// IsThread reports whether v is a Lua coroutine thread.
func (v Value) IsThread() bool { return v.tag == tagThread }

// IsUserdata reports whether v is a full Lua userdata.
func (v Value) IsUserdata() bool { return v.tag == tagUserdata }

func (v Value) isLightUD() bool { return v.tag-tagLightUD <= 1 }

// IsLightUserdata reports whether v is a Lua light userdata.
func (v Value) IsLightUserdata() bool { return v.tag-tagLightUD <= 1 }

// IsAnyUserdata reports whether v is either a full or light userdata.
func (v Value) IsAnyUserdata() bool { return v.tag == tagUserdata || v.tag-tagLightUD <= 1 }

// IsFunction reports whether v is a Lua closure or Go/native function.
func (v Value) IsFunction() bool {
	return v.tag == tagClosure || v.tag == tagStaticNative || v.tag == tagNative
}
func (v Value) isDeadKey() bool { return v.tag == tagDeadKey }

// LightUserdata returns (addr, true) if v is a light userdata, or (0, false) otherwise.
func (v Value) LightUserdata() (uintptr, bool) {
	if v.tag-tagLightUD <= 1 {
		return uintptr(v.bits), true
	}
	return 0, false
}

// isGCObject reports whether v holds a per-State Arena ObjRef managed by State.collector
// (dynamic String, Closure, DynNative, Table, Userdata, or Thread).
func (v Value) isGCObject() bool {
	return v.tag-tagFirstGC <= tagLastGC-tagFirstGC
}

// ref returns the underlying arena.ObjRef stored in v (only meaningful for Arena-backed tags).
func (v Value) ref() arena.ObjRef {
	return arena.ObjRef(v.bits)
}

func (v Value) staticNativeIdx() uint32 {
	return uint32(v.bits)
}

// lightUDAddr returns the opaque pointer address or token ID of a light userdata Value.
func (v Value) lightUDAddr() uintptr {
	return uintptr(v.bits)
}

func (v Value) formatLightUDAddr() string {
	return fmt.Sprintf("0x%x", v.bits)
}

func (v *Value) setNil() {
	v.bits = 0
	v.tag = tagNil
}

func (v *Value) setBool(b bool) {
	v.bits = 0
	if b {
		v.tag = tagTrue
	} else {
		v.tag = tagFalse
	}
}

// ToFloat converts an int or float Value to float64.
func (v Value) ToFloat() (float64, bool) {
	if v.IsFloat() {
		return v.floatVal(), true
	}
	if v.IsInt() {
		return float64(v.intVal()), true
	}
	return 0, false
}

// numFloat returns v as float64 when v.IsNumber() is already known to be true.
func (v Value) numFloat() float64 {
	if v.IsFloat() {
		return v.floatVal()
	}
	return float64(v.intVal())
}

// ToInt converts an int or exact-integer float Value to int64.
func (v Value) ToInt() (int64, bool) {
	if v.IsInt() {
		return v.intVal(), true
	}
	if v.IsFloat() {
		return FloatToIntExact(v.floatVal())
	}
	return 0, false
}

// CoerceFloat converts an int, float, or numeric string Value to float64 (matching lua_tonumberx).
func (s *State) CoerceFloat(v Value) (float64, bool) {
	if v.IsFloat() {
		return v.floatVal(), true
	}
	if v.IsInt() {
		return float64(v.intVal()), true
	}
	if v.IsString() {
		if i, f, isInt, ok := luastdlib.StrToNum(s.strOf(v)); ok {
			if isInt {
				return float64(i), true
			}
			return f, true
		}
	}
	return 0, false
}

// CoerceInt converts an int, exact-integer float, or numeric string Value to int64 (matching lua_tointegerx).
func (s *State) CoerceInt(v Value) (int64, bool) {
	if v.IsInt() {
		return v.intVal(), true
	}
	if v.IsFloat() {
		return FloatToIntExact(v.floatVal())
	}
	if v.IsString() {
		if i, f, isInt, ok := luastdlib.StrToNum(s.strOf(v)); ok {
			if isInt {
				return i, true
			}
			return FloatToIntExact(f)
		}
	}
	return 0, false
}

var valTypeTags = [17]int{
	0:               3,  // LUA_TNUMBER (Int/Float)
	1:               3,  // LUA_TNUMBER (Float/Int)
	tagNil:          0,  // LUA_TNIL
	tagFalse:        1,  // LUA_TBOOLEAN
	tagTrue:         1,  // LUA_TBOOLEAN
	tagLightUD:      2,  // LUA_TLIGHTUSERDATA
	tagTokenLightUD: 2,  // LUA_TLIGHTUSERDATA
	tagStaticNative: 6,  // LUA_TFUNCTION
	tagFrozenString: 4,  // LUA_TSTRING
	tagString:       4,  // LUA_TSTRING
	tagClosure:      6,  // LUA_TFUNCTION
	tagNative:       6,  // LUA_TFUNCTION
	tagTable:        5,  // LUA_TTABLE
	tagUserdata:     7,  // LUA_TUSERDATA
	tagThread:       8,  // LUA_TTHREAD
	tagDeadKey:      0,
	tagNone:         -1, // LUA_TNONE
}

// typeTag returns the Lua 5.5 numeric type tag (-1..8 matching lua.h LUA_T*).
func (v Value) typeTag() int {
	if v.tag < uint64(len(valTypeTags)) {
		return valTypeTags[v.tag]
	}
	return 7
}

// Type returns the Lua 5.5 ValueType of v.
func (v Value) Type() ValueType {
	return ValueType(v.typeTag())
}

var valTypeNames = [17]string{
	0:               "number",
	1:               "number",
	tagNil:          "nil",
	tagFalse:        "boolean",
	tagTrue:         "boolean",
	tagLightUD:      "userdata",
	tagTokenLightUD: "userdata",
	tagStaticNative: "function",
	tagFrozenString: "string",
	tagString:       "string",
	tagClosure:      "function",
	tagNative:       "function",
	tagTable:        "table",
	tagUserdata:     "userdata",
	tagThread:       "thread",
	tagDeadKey:      "nil",
	tagNone:         "no value",
}

// TypeName returns the Lua 5.5 type(v) string.
func (v Value) TypeName() string {
	if v.tag < uint64(len(valTypeNames)) {
		return valTypeNames[v.tag]
	}
	return "userdata"
}

// RawEqualScalar compares two Values without dereferencing Arena long strings.
// For dynamic long strings, use (*State).RawEqual.
func RawEqual(a, b Value) bool {
	if a.IsNone() || b.IsNone() {
		return false
	}
	if a.tag == b.tag {
		if a.IsFloat() {
			return a.floatVal() == b.floatVal()
		}
		return a.bits == b.bits
	}
	if a.IsInt() && b.IsFloat() {
		return eqIntFloat(a.intVal(), b.floatVal())
	}
	if a.IsFloat() && b.IsInt() {
		return eqIntFloat(b.intVal(), a.floatVal())
	}
	return false
}

// RawEqual implements Lua 5.5 rawequal(a, b) for Values owned by this State
// (exact int/float cross-equality, NaN != NaN, and content equality for long strings,
// including frozen template long strings vs dynamic long strings).
func (s *State) RawEqual(a, b Value) bool {
	if a.IsNone() || b.IsNone() {
		return false
	}
	if a.tag == b.tag {
		if a.IsFloat() {
			return a.floatVal() == b.floatVal()
		}
		if a.bits == b.bits {
			return true
		}
		if a.IsString() {
			sa, sb := s.asString(a), s.asString(b)
			if sa.IsShort() || sb.IsShort() || sa.Len != sb.Len {
				return false
			}
			if (sa.IsFixed() == sb.IsFixed() || s.intern.seed == s.intern.frozenSeed()) &&
				sa.Hash != 0 && sb.Hash != 0 && sa.Hash != sb.Hash {
				return false
			}
			return s.StringOf(sa) == s.StringOf(sb)
		}
		return false
	}
	if a.IsString() && b.IsString() {
		sa, sb := s.asString(a), s.asString(b)
		if sa.IsShort() || sb.IsShort() || sa.Len != sb.Len {
			return false
		}
		if s.intern.seed == s.intern.frozenSeed() &&
			sa.Hash != 0 && sb.Hash != 0 && sa.Hash != sb.Hash {
			return false
		}
		return s.StringOf(sa) == s.StringOf(sb)
	}
	if a.IsInt() && b.IsFloat() {
		return eqIntFloat(a.intVal(), b.floatVal())
	}
	if a.IsFloat() && b.IsInt() {
		return eqIntFloat(b.intVal(), a.floatVal())
	}
	return false
}

// Exact Lua 5.5 numeric bounds for int64 <-> float64 conversion (matching llimits.h / lvm.c).
const (
	minIntAsFloat = -9223372036854775808.0 // -2^63, exact in float64
	maxIntPlusOne = 9223372036854775808.0  // +2^63, exact in float64 (1 past MaxInt64)
)

// FloatToIntExact converts f to int64 iff f has an exact integer value in [MinInt64, MaxInt64].
func FloatToIntExact(f float64) (int64, bool) {
	if math.IsNaN(f) || f < minIntAsFloat || f >= maxIntPlusOne {
		return 0, false
	}
	fl := math.Floor(f)
	if fl != f {
		return 0, false
	}
	return int64(fl), true
}

// FloatToIntFloor converts math.Floor(f) to int64 if in range.
func FloatToIntFloor(f float64) (int64, bool) {
	fl := math.Floor(f)
	if math.IsNaN(fl) || fl < minIntAsFloat || fl >= maxIntPlusOne {
		return 0, false
	}
	return int64(fl), true
}

// FloatToIntCeil converts math.Ceil(f) to int64 if in range.
func FloatToIntCeil(f float64) (int64, bool) {
	cl := math.Ceil(f)
	if math.IsNaN(cl) || cl < minIntAsFloat || cl >= maxIntPlusOne {
		return 0, false
	}
	return int64(cl), true
}

func eqIntFloat(i int64, f float64) bool {
	fi, ok := FloatToIntExact(f)
	return ok && i == fi
}

// LTIntFloat implements exact Lua 5.5 LTintfloat (lvm.c) without precision loss for 64-bit ints.
func LTIntFloat(i int64, f float64) bool {
	if math.IsNaN(f) {
		return false
	}
	if f >= maxIntPlusOne {
		return true
	}
	if f < minIntAsFloat {
		return false
	}
	fl := math.Floor(f)
	fi := int64(fl)
	if i < fi {
		return true
	}
	if i > fi {
		return false
	}
	return f > fl
}

// LEIntFloat implements exact Lua 5.5 LEintfloat (lvm.c).
func LEIntFloat(i int64, f float64) bool {
	if math.IsNaN(f) {
		return false
	}
	if f >= maxIntPlusOne {
		return true
	}
	if f < minIntAsFloat {
		return false
	}
	fl := math.Floor(f)
	fi := int64(fl)
	return i <= fi
}

// LTFloatInt implements exact Lua 5.5 LTfloatint (lvm.c): f < i.
func LTFloatInt(f float64, i int64) bool {
	if math.IsNaN(f) {
		return false
	}
	if f < minIntAsFloat {
		return true
	}
	if f >= maxIntPlusOne {
		return false
	}
	cl := math.Ceil(f)
	if cl >= maxIntPlusOne {
		return false
	}
	return int64(cl) < i || (int64(cl) == i && f < cl)
}

// LEFloatInt implements exact Lua 5.5 LEfloatint (lvm.c): f <= i.
func LEFloatInt(f float64, i int64) bool {
	if math.IsNaN(f) {
		return false
	}
	if f < minIntAsFloat {
		return true
	}
	if f >= maxIntPlusOne {
		return false
	}
	cl := math.Ceil(f)
	if cl >= maxIntPlusOne {
		return false
	}
	return int64(cl) <= i
}

// IntDiv implements Lua 5.5 floor integer division (//) with explicit div-by-zero check.
func IntDiv(m, n int64) (int64, error) {
	if n == 0 {
		return 0, fmt.Errorf("attempt to divide by zero")
	}
	if n == -1 {
		return -m, nil
	}
	q := m / n
	if (m^n) < 0 && m%n != 0 {
		q--
	}
	return q, nil
}

// IntMod implements Lua 5.5 floor integer modulo (%) with explicit mod-by-zero check.
func IntMod(m, n int64) (int64, error) {
	if n == 0 {
		return 0, fmt.Errorf("attempt to perform 'n%%0'")
	}
	if n == -1 {
		return 0, nil
	}
	r := m % n
	if r != 0 && (r^n) < 0 {
		r += n
	}
	return r, nil
}

// FloatMod implements Lua 5.5 float modulo: a - floor(a/b)*b.
func FloatMod(a, b float64) float64 {
	m := math.Mod(a, b)
	if m != 0 && (m > 0) != (b > 0) {
		m += b
	}
	return m
}

// ShiftLeft implements Lua 5.5 bitwise left shift (handles negative and >=64 counts safely).
func ShiftLeft(x, y int64) int64 {
	if y < 0 {
		if y <= -64 {
			return 0
		}
		return int64(uint64(x) >> uint(-y))
	}
	if y >= 64 {
		return 0
	}
	return int64(uint64(x) << uint(y))
}

// ShiftRight implements Lua 5.5 bitwise logical right shift.
func ShiftRight(x, y int64) int64 {
	if y < 0 {
		if y <= -64 {
			return 0
		}
		return int64(uint64(x) << uint(-y))
	}
	if y >= 64 {
		return 0
	}
	return int64(uint64(x) >> uint(y))
}

// FormatFloat implements Lua 5.5 round-trip float formatting (lobject.c:tostringbuffFloat).
func FormatFloat(f float64) string {
	return luastdlib.FormatFloat(f)
}

// FormatValue formats a scalar or non-string Lua Value without a State context.
// For string Values (stored in per-State Arena storage), use (*State).FormatValue(v).
func FormatValue(v Value) string {
	switch {
	case v.IsNone():
		return "no value"
	case v.IsNil():
		return "nil"
	case v.isFalse():
		return "false"
	case v.isTrue():
		return "true"
	case v.IsInt():
		return strconv.FormatInt(v.intVal(), 10)
	case v.IsFloat():
		return FormatFloat(v.floatVal())
	case v.IsString():
		return fmt.Sprintf("string: 0x%x", v.bits)
	case v.IsTable():
		return fmt.Sprintf("table: 0x%x", v.bits)
	case v.isClosure(), v.isNative():
		return fmt.Sprintf("function: 0x%x", v.bits)
	case v.IsThread():
		return fmt.Sprintf("thread: 0x%x", v.bits)
	case v.isLightUD():
		return "userdata: " + v.formatLightUDAddr()
	default:
		return fmt.Sprintf("userdata: 0x%x", v.bits)
	}
}

// valueAddr returns a deterministic unique pointer-like uintptr for %p / tostring() formatting.
func (s *State) valueAddr(v Value) uintptr {
	switch v.tag {
	case tagLightUD, tagTokenLightUD:
		return uintptr(v.bits)
	case tagStaticNative:
		return uintptr(unsafe.Pointer(lookupStaticNative(v.staticNativeIdx())))
	case tagFrozenString:
		if fa := s.intern.frozenArena(); fa != nil {
			return uintptr(fa.PtrFast(v.ref()))
		}
		return uintptr(v.bits)
	case tagString, tagClosure, tagNative, tagTable, tagUserdata, tagThread:
		if s.arena != nil {
			return uintptr(s.arena.PtrFast(v.ref()))
		}
		return uintptr(v.bits)
	default:
		return 0
	}
}

// FormatValue formats a Lua Value owned by this State for tostring() / print() / host diagnostics.
// Returned strings are safely cloned copies independent of Arena lifetime.
func (s *State) FormatValue(v Value) string {
	switch {
	case v.IsNone():
		return "no value"
	case v.IsNil():
		return "nil"
	case v.isFalse():
		return "false"
	case v.isTrue():
		return "true"
	case v.IsInt():
		return strconv.FormatInt(v.intVal(), 10)
	case v.IsFloat():
		return FormatFloat(v.floatVal())
	case v.IsString():
		return strings.Clone(s.strOf(v))
	case v.IsTable():
		return fmt.Sprintf("table: 0x%x", s.valueAddr(v))
	case v.isClosure(), v.isNative():
		return fmt.Sprintf("function: 0x%x", s.valueAddr(v))
	case v.IsThread():
		return fmt.Sprintf("thread: 0x%x", s.valueAddr(v))
	case v.isLightUD():
		return "userdata: " + v.formatLightUDAddr()
	default:
		return fmt.Sprintf("userdata: 0x%x", s.valueAddr(v))
	}
}
