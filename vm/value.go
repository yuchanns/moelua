package vm

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unsafe"

	"github.com/yuchanns/moelua/compiler"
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
//	7:    StaticNative(bits == 1-based index into the owning State native registry)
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

	tagFirstGC     = tagString
	tagFirstWeakGC = tagClosure
	tagLastGC      = tagThread
)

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

func staticNativeValue(idx uint32) Value {
	return Value{bits: uint64(idx), tag: tagStaticNative}
}

// Userdata is a 48-byte noscan Lua full userdata stored inside State.arena.
// Its Go host payload is bridged via dataRef in State.goRefs and released automatically
// when Lua's Arena GC sweeps the userdata.
type Userdata struct {
	hdr       arena.WorkHeader // 12B: Kind=gcKindUserdata
	self      arena.ObjRef     // 4B: own ObjRef inside State.arena
	dataRef   arena.GoHandle   // 8B: GoRefs handle for Go `any` payload (NullGoHandle if nil)
	metaRef   arena.ObjRef     // 4B: metatable Table ObjRef (NullRef if nil)
	uvalsRef  arena.ObjRef     // 4B: raw Arena []Value for Lua user values (NullRef if nUValues==0)
	gcRefsRef arena.ObjRef     // 4B: raw Arena []Value for internal GC-traced refs (NullRef if nGCRefs==0)
	nUValues  uint32           // 4B
	nGCRefs   uint32           // 4B
	_         uint32
}

const (
	// udFlagInternal marks a full Userdata whose GoRefs payload is owned by the VM
	// itself (e.g. *luaFile or *gmatchState), isolating it from Go host payload APIs.
	udFlagInternal uint8 = 1 << 0
)

func (u *Userdata) isInternal() bool { return u.hdr.Flags&udFlagInternal != 0 }

const (
	_ = uint(48 - unsafe.Sizeof(Userdata{}))
	_ = uint(unsafe.Sizeof(Userdata{}) - 48)
)

const (
	natFlagCollectable uint8 = 1 << 0
	// natFlagInternal marks a VM-owned ArenaNative closure (e.g. coroutine.wrap,
	// io.lines, string.gmatch) whose upvalues must not be accessed by host Upvalue APIs.
	natFlagInternal uint8 = 1 << 1
)

// ArenaNative is a 32-byte noscan Lua C-closure / dynamic native function stored in State.arena.
// The Go *NativeFunc callback descriptor is bridged via goRef in State.goRefs and released
// when Lua's Arena GC sweeps this ArenaNative.
type ArenaNative struct {
	hdr         arena.WorkHeader // 12B: Kind=gcKindNative, Flags=natFlag*
	upvalsRef   arena.ObjRef     // 4B: raw Arena []Value of captured C upvalues
	goRef       arena.GoHandle   // 8B: GoRefs handle for *NativeFunc
	upvalIDsRef arena.ObjRef     // 4B: raw Arena []uint64 of lazy debug.upvalueid tokens
	nUpvals     uint16           // 2B: actual captured upvals length (0..MaxNativeUpvals)
	_           uint16
}

const (
	_ = uint(32 - unsafe.Sizeof(ArenaNative{}))
	_ = uint(unsafe.Sizeof(ArenaNative{}) - 32)
)

func (an *ArenaNative) isCollectable() bool {
	return an != nil && an.hdr.Flags&natFlagCollectable != 0
}

func (an *ArenaNative) isInternal() bool {
	return an.hdr.Flags&natFlagInternal != 0
}

// ErrorKind classifies Lua 5.5.1 errors (matching lua.h LUA_ERR* and lauxlib.h LUA_ERRFILE).
type ErrorKind uint8

const (
	ErrorRuntime ErrorKind = iota + 1 // LUA_ERRRUN: runtime error (including call-depth overflow)
	ErrorSyntax                       // LUA_ERRSYNTAX: syntax, binary chunk, or load mode error
	ErrorMemory                       // LUA_ERRMEM: memory allocation failure (bypasses message handlers)
	ErrorHandler                      // LUA_ERRERR: error while running a message handler (bypasses message handlers)
	ErrorFile                         // LUA_ERRFILE: file open/read error
)

// String returns a concise name for k.
func (k ErrorKind) String() string {
	switch k {
	case ErrorRuntime:
		return "runtime"
	case ErrorSyntax:
		return "syntax"
	case ErrorMemory:
		return "memory"
	case ErrorHandler:
		return "handler"
	case ErrorFile:
		return "file"
	default:
		return "unknown"
	}
}

// LuaError represents a Lua 5.5.1 error carrying an arbitrary Lua Value (table, number,
// boolean, string, userdata, thread, closure, or nil) and its ErrorKind classification.
//
// GC Anchoring Rule: Error() returns a Go string materialized before escaping to Go and
// remains safe across GC and State.Close(). Val follows the same GC Anchoring Rule as any
// other Value returned to Go: it is valid immediately upon return, and callers that retain
// a GC-managed Val across subsequent Lua allocations or CollectGarbage() must anchor it
// with (*State).Ref / (*moelua.State).Pin.
type LuaError struct {
	Val         Value
	cause       error     // underlying Go host error when unreplaced by message handler or __close
	msg         string    // pre-formatted Go string cached when escaping to Go host (safe across GC / State.Close)
	kind        ErrorKind // 0 defaults to ErrorRuntime
	hasMsg      bool
	xpHandled   bool // true while an error is unwinding after its enclosing xpcall handler already ran
	isCallDepth bool // true for call-depth overflow errors (matches compiler.ErrCStackOverflow via Unwrap)
	onStack     bool // true when the error object already sits at th.stack[th.top-1] (ldebug.c:840-853)
}

func (e *LuaError) Error() string {
	if e == nil {
		return ""
	}
	if e.hasMsg {
		return e.msg
	}
	return formatDetachedValue(e.Val)
}

// Kind returns the Lua 5.5.1 error classification of e (defaulting to ErrorRuntime).
func (e *LuaError) Kind() ErrorKind {
	if e == nil || e.kind == 0 {
		return ErrorRuntime
	}
	return e.kind
}

// Value returns the Lua error object carried by e (or NilValue if e is nil).
func (e *LuaError) Value() Value {
	if e == nil {
		return NilValue()
	}
	return e.Val
}

func (e *LuaError) Unwrap() error {
	if e == nil || e.xpHandled {
		return nil
	}
	if e.cause != nil {
		return e.cause
	}
	if e.isCallDepth {
		return compiler.ErrCStackOverflow
	}
	return nil
}

// ErrorKindOf classifies err into its Lua 5.5.1 ErrorKind when applicable.
func ErrorKindOf(err error) (ErrorKind, bool) {
	if err == nil {
		return 0, false
	}
	var le *LuaError
	if errors.As(err, &le) {
		return le.Kind(), true
	}
	var se *compiler.SyntaxError
	if errors.As(err, &se) {
		return ErrorSyntax, true
	}
	var syne syntaxErr
	if errors.As(err, &syne) {
		return ErrorSyntax, true
	}
	var fre loadFileReadErr
	if errors.As(err, &fre) {
		return ErrorFile, true
	}
	if errors.Is(err, compiler.ErrCStackOverflow) {
		return ErrorRuntime, true
	}
	return 0, false
}

func errorKindFromCloseStatus(st closeStatus) ErrorKind {
	switch st {
	case closeErrMem:
		return ErrorMemory
	case closeErrErr:
		return ErrorHandler
	default:
		return ErrorRuntime
	}
}

func NilValue() Value   { return Value{tag: tagNil} }
func FalseValue() Value { return Value{tag: tagFalse} }
func TrueValue() Value  { return Value{tag: tagTrue} }
func BoolValue(b bool) Value {
	if b {
		return Value{tag: tagTrue}
	}
	return Value{tag: tagFalse}
}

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
	return LightUD(uint64(uintptr(p)))
}

// LightUD constructs a non-owning light userdata Value identified by an opaque uint64 token
// (analogous to PUC-Rio lua_pushlightuserdata without storing Go pointers in noscan Values).
// Uses tagLightUD so LightUD(0) equals LightUDValue(nil) and never collides with internal
// debug.upvalueid tokens (tagTokenLightUD).
func LightUD(token uint64) Value {
	return Value{bits: token, tag: tagLightUD}
}

// LightUDTokenValue constructs an internal non-owning light userdata identified by an opaque
// uint64 token without pinning any Go heap pointer (used by debug.upvalueid).
func LightUDTokenValue(id uint64) Value {
	return Value{bits: id, tag: tagTokenLightUD}
}

func (v Value) IsNil() bool   { return v.tag == tagNil }
func (v Value) IsFalse() bool { return v.tag == tagFalse }
func (v Value) IsTrue() bool  { return v.tag == tagTrue }
func (v Value) IsBool() bool  { return v.tag-tagFalse <= 1 }

// ToBool converts v to a Lua boolean (false only for nil and false, matching lua_toboolean).
func (v Value) ToBool() bool { return !v.IsFalsy() }

// IsFalsy reports whether v is nil or false in 1 SUB + 1 CMP.
func (v Value) IsFalsy() bool {
	return v.tag-tagNil <= 1
}

// IsNumber reports whether v is an int64 or float64 in 1 CMP.
func (v Value) IsNumber() bool {
	return v.tag <= 1
}

// CanCoerceString reports whether v is a Lua string or number (matching lua_isstring).
func (v Value) CanCoerceString() bool {
	return v.IsString() || v.IsNumber()
}

func (v Value) IsString() bool       { return v.tag-tagFrozenString <= 1 }
func (v Value) IsFrozenString() bool { return v.tag == tagFrozenString }
func (v Value) IsTable() bool        { return v.tag == tagTable }
func (v Value) IsClosure() bool      { return v.tag == tagClosure }
func (v Value) IsStaticNative() bool { return v.tag == tagStaticNative }
func (v Value) IsDynNative() bool    { return v.tag == tagNative }
func (v Value) IsNative() bool       { return v.tag == tagStaticNative || v.tag == tagNative }
func (v Value) IsThread() bool       { return v.tag == tagThread }
func (v Value) IsUserdata() bool     { return v.tag == tagUserdata }
func (v Value) IsLightUD() bool      { return v.tag-tagLightUD <= 1 }
func (v Value) IsAnyUserdata() bool  { return v.IsUserdata() || v.IsLightUD() }
func (v Value) IsFunction() bool {
	return v.tag == tagClosure || v.tag == tagStaticNative || v.tag == tagNative
}
func (v Value) IsDeadKey() bool { return v.tag == tagDeadKey }

// IsGCObject reports whether v holds a per-State Arena ObjRef managed by State.collector
// (dynamic String, Closure, DynNative, Table, Userdata, or Thread).
func (v Value) IsGCObject() bool {
	return v.tag >= tagFirstGC && v.tag <= tagLastGC
}

// Ref returns the underlying arena.ObjRef stored in v (only meaningful for Arena-backed tags).
func (v Value) Ref() arena.ObjRef {
	return arena.ObjRef(v.bits)
}

func (v Value) staticNativeIdx() uint32 {
	return uint32(v.bits)
}

// AsLightUD returns nil for null/token light userdata.
// Non-nil light userdata identity addresses are exposed via LightUDAddr.
func (v Value) AsLightUD() unsafe.Pointer {
	return nil
}

// LightUDAddr returns the opaque pointer address or token ID of a light userdata Value.
func (v Value) LightUDAddr() uintptr {
	return uintptr(v.bits)
}

// LightUDToken returns the opaque uint64 token of a host light userdata Value
// constructed by LightUD / LightUDValue and true, or (0, false) for non-light-userdata
// values and internal debug.upvalueid tokens (so LightUD(tok) == v holds iff ok is true).
func (v Value) LightUDToken() (uint64, bool) {
	if v.tag != tagLightUD {
		return 0, false
	}
	return v.bits, true
}

func (v Value) formatLightUDAddr() string {
	return fmt.Sprintf("0x%x", v.bits)
}

func (v *Value) SetNil() {
	v.bits = 0
	v.tag = tagNil
}

func (v *Value) SetBool(b bool) {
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
		return v.Float(), true
	}
	if v.IsInt() {
		return float64(v.Int()), true
	}
	return 0, false
}

// NumFloat returns v as float64 when v.IsNumber() is already known to be true.
func (v Value) NumFloat() float64 {
	if v.IsFloat() {
		return v.Float()
	}
	return float64(v.Int())
}

// ToInt converts an int or exact-integer float Value to int64.
func (v Value) ToInt() (int64, bool) {
	if v.IsInt() {
		return v.Int(), true
	}
	if v.IsFloat() {
		return FloatToIntExact(v.Float())
	}
	return 0, false
}

// coerceNumber keeps failed conversions intact for Lua's type-specific errors.
func (s *State) coerceNumber(v Value) Value {
	if !v.IsString() {
		return v
	}
	iv, fv, isInt, ok := luastdlib.StrToNum(s.strVal(v))
	if !ok {
		return v
	}
	if isInt {
		return IntValue(iv)
	}
	return FloatValue(fv)
}

// CoerceFloat converts a number or numeric string to a float.
func (s *State) CoerceFloat(v Value) (float64, bool) {
	return s.coerceNumber(v).ToFloat()
}

// CoerceInt converts a number or numeric string to an exact integer.
func (s *State) CoerceInt(v Value) (int64, bool) {
	return s.coerceNumber(v).ToInt()
}

var valTypeTags = [16]int{
	0:               3, // LUA_TNUMBER (Int/Float)
	1:               3, // LUA_TNUMBER (Float/Int)
	tagNil:          0, // LUA_TNIL
	tagFalse:        1, // LUA_TBOOLEAN
	tagTrue:         1, // LUA_TBOOLEAN
	tagLightUD:      2, // LUA_TLIGHTUSERDATA
	tagTokenLightUD: 2, // LUA_TLIGHTUSERDATA
	tagStaticNative: 6, // LUA_TFUNCTION
	tagFrozenString: 4, // LUA_TSTRING
	tagString:       4, // LUA_TSTRING
	tagClosure:      6, // LUA_TFUNCTION
	tagNative:       6, // LUA_TFUNCTION
	tagTable:        5, // LUA_TTABLE
	tagUserdata:     7, // LUA_TUSERDATA
	tagThread:       8, // LUA_TTHREAD
	tagDeadKey:      0,
}

// ValueType identifies a Lua 5.5.1 value type matching lua.h LUA_T* constants.
type ValueType int8

const (
	TypeNone          ValueType = -1 // LUA_TNONE
	TypeNil           ValueType = 0  // LUA_TNIL
	TypeBoolean       ValueType = 1  // LUA_TBOOLEAN
	TypeLightUserdata ValueType = 2  // LUA_TLIGHTUSERDATA
	TypeNumber        ValueType = 3  // LUA_TNUMBER
	TypeString        ValueType = 4  // LUA_TSTRING
	TypeTable         ValueType = 5  // LUA_TTABLE
	TypeFunction      ValueType = 6  // LUA_TFUNCTION
	TypeUserdata      ValueType = 7  // LUA_TUSERDATA
	TypeThread        ValueType = 8  // LUA_TTHREAD
)

var valueTypeNames = [...]string{
	"no value", // TypeNone (-1)
	"nil",      // TypeNil (0)
	"boolean",  // TypeBoolean (1)
	"userdata", // TypeLightUserdata (2)
	"number",   // TypeNumber (3)
	"string",   // TypeString (4)
	"table",    // TypeTable (5)
	"function", // TypeFunction (6)
	"userdata", // TypeUserdata (7)
	"thread",   // TypeThread (8)
}

// String returns the Lua 5.5.1 type name for t (matching lua_typename / ltm.c:luaT_typenames_).
func (t ValueType) String() string {
	idx := int(t) + 1
	if idx >= 0 && idx < len(valueTypeNames) {
		return valueTypeNames[idx]
	}
	return "no value"
}

// Type returns the Lua 5.5.1 ValueType of v (matching lua_type).
func (v Value) Type() ValueType {
	return ValueType(v.TypeTag())
}

// TypeTag returns the Lua 5.5 numeric type tag (0..8 matching lua.h LUA_T*).
func (v Value) TypeTag() int {
	if v.tag < uint64(len(valTypeTags)) {
		return valTypeTags[v.tag]
	}
	return 7
}

var valTypeNames = [16]string{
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
	if a.tag == b.tag {
		if a.IsFloat() {
			return a.Float() == b.Float()
		}
		return a.bits == b.bits
	}
	if a.IsInt() && b.IsFloat() {
		return eqIntFloat(a.Int(), b.Float())
	}
	if a.IsFloat() && b.IsInt() {
		return eqIntFloat(b.Int(), a.Float())
	}
	return false
}

// RawEqual implements Lua 5.5 rawequal(a, b) for Values owned by this State
// (exact int/float cross-equality, NaN != NaN, and content equality for long strings,
// including frozen template long strings vs dynamic long strings).
func (s *State) RawEqual(a, b Value) bool {
	if a.tag == b.tag {
		if a.IsFloat() {
			return a.Float() == b.Float()
		}
		if a.bits == b.bits {
			return true
		}
		if a.IsString() {
			sa, sb := s.asString(a), s.asString(b)
			if sa.IsShort() && sb.IsShort() {
				return false
			}
			return s.strEq(sa, sb)
		}
		return false
	}
	if a.IsString() && b.IsString() {
		sa, sb := s.asString(a), s.asString(b)
		if sa.IsShort() && sb.IsShort() {
			return false
		}
		return s.strEq(sa, sb)
	}
	if a.IsInt() && b.IsFloat() {
		return eqIntFloat(a.Int(), b.Float())
	}
	if a.IsFloat() && b.IsInt() {
		return eqIntFloat(b.Int(), a.Float())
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

// formatDetachedValue formats a Lua Value without a State context as a last-resort fallback
// for unmaterialized LuaError values. Callers with a State must use (*State).FormatValue.
func formatDetachedValue(v Value) string {
	switch {
	case v.IsNil():
		return "nil"
	case v.IsFalse():
		return "false"
	case v.IsTrue():
		return "true"
	case v.IsInt():
		return strconv.FormatInt(v.Int(), 10)
	case v.IsFloat():
		return FormatFloat(v.Float())
	case v.IsString():
		return fmt.Sprintf("string: 0x%x", v.bits)
	case v.IsTable():
		return fmt.Sprintf("table: 0x%x", v.bits)
	case v.IsClosure(), v.IsNative():
		return fmt.Sprintf("function: 0x%x", v.bits)
	case v.IsThread():
		return fmt.Sprintf("thread: 0x%x", v.bits)
	case v.IsLightUD():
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
		return uintptr(unsafe.Pointer(s.asNative(v)))
	case tagFrozenString:
		if s.intern.frozenArena != nil {
			return uintptr(s.intern.frozenArena.PtrFast(v.Ref()))
		}
		return uintptr(v.bits)
	case tagString, tagClosure, tagNative, tagTable, tagUserdata, tagThread:
		if s.arena != nil {
			return uintptr(s.arena.PtrFast(v.Ref()))
		}
		return uintptr(v.bits)
	default:
		return 0
	}
}

// FormatValue formats a Lua Value owned by this State for tostring() / print() / host diagnostics.
// Returned strings are safely cloned copies independent of Arena lifetime.
func (s *State) FormatValue(v Value) string {
	if s == nil || s.IsClosed() {
		return ""
	}
	switch {
	case v.IsNil():
		return "nil"
	case v.IsFalse():
		return "false"
	case v.IsTrue():
		return "true"
	case v.IsInt():
		return strconv.FormatInt(v.Int(), 10)
	case v.IsFloat():
		return FormatFloat(v.Float())
	case v.IsString():
		return strings.Clone(s.strVal(v))
	case v.IsTable():
		return fmt.Sprintf("table: 0x%x", s.valueAddr(v))
	case v.IsClosure(), v.IsNative():
		return fmt.Sprintf("function: 0x%x", s.valueAddr(v))
	case v.IsThread():
		return fmt.Sprintf("thread: 0x%x", s.valueAddr(v))
	case v.IsLightUD():
		return "userdata: " + v.formatLightUDAddr()
	default:
		return fmt.Sprintf("userdata: 0x%x", s.valueAddr(v))
	}
}
