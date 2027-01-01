package vm

import (
	"fmt"
	"strconv"
	"strings"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

// Type identifies a Lua 5.5.1 basic value type (matching lua.h LUA_T*).
type Type uint8

const (
	TypeNil           Type = 0 // LUA_TNIL
	TypeBoolean       Type = 1 // LUA_TBOOLEAN
	TypeLightUserdata Type = 2 // LUA_TLIGHTUSERDATA
	TypeNumber        Type = 3 // LUA_TNUMBER
	TypeString        Type = 4 // LUA_TSTRING
	TypeTable         Type = 5 // LUA_TTABLE
	TypeFunction      Type = 6 // LUA_TFUNCTION
	TypeUserdata      Type = 7 // LUA_TUSERDATA
	TypeThread        Type = 8 // LUA_TTHREAD
)

var luaTypeNames = [...]string{
	TypeNil:           "nil",
	TypeBoolean:       "boolean",
	TypeLightUserdata: "userdata",
	TypeNumber:        "number",
	TypeString:        "string",
	TypeTable:         "table",
	TypeFunction:      "function",
	TypeUserdata:      "userdata",
	TypeThread:        "thread",
}

// String returns Lua 5.5.1's lua_typename(L, t) string (e.g. "nil", "number", "userdata").
func (t Type) String() string {
	if int(t) < len(luaTypeNames) {
		return luaTypeNames[t]
	}
	return "no value"
}

// --- Lenient value conversions (lua_tonumberx, lua_tointegerx, lua_stringtonumber) ---

// ToNumber converts a number or numeric Lua string to float64 (matching PUC-Rio lua_tonumberx).
func (s *State) ToNumber(v Value) (float64, bool) {
	if s.IsClosed() {
		return 0, false
	}
	return s.coerceNumber(v).ToFloat()
}

// ToInteger converts a number or numeric Lua string to an exact int64 (matching PUC-Rio lua_tointegerx).
func (s *State) ToInteger(v Value) (int64, bool) {
	if s.IsClosed() {
		return 0, false
	}
	return s.coerceNumber(v).ToInt()
}

// StringToNumber parses str up to its first NUL byte as a Lua 5.5.1 numeral into an
// integer or float Value (matching PUC-Rio lua_stringtonumber / lapi.c:381).
// Lua string values passed to ToNumber/ToInteger require full-length numerals without
// NUL truncation (matching lvm.c:91-99 and lbaselib.c:92).
func (s *State) StringToNumber(str string) (Value, bool) {
	if s.IsClosed() {
		return NilValue(), false
	}
	return parseLuaNumVal(cStringPrefix(str))
}

// --- Unified stringification (luaL_tolstring) ---

// callToStringMetaSlot mirrors lauxlib.c:897-967 (luaL_callmeta "__tostring"): checks
// __tostring on the initial value's metatable, then re-reads the live native argument
// slot (when argSlot >= 0) after getMetafieldTMIn's GC check before invoking __tostring
// or returning the updated live value for fallback formatting.
func (s *State) callToStringMetaSlot(v Value, argSlot int) (Value, Value, bool, error) {
	mt := s.getMetatableOf(v)
	if mt == nil {
		return NilValue(), v, false, nil
	}
	tm, err := s.getMetafieldTMIn(v, mt, TMToString)
	if err != nil {
		return NilValue(), v, true, err
	}
	if argSlot >= 0 {
		v = s.nativeArgSlot(argSlot, v)
	}
	if tm.IsNil() {
		return NilValue(), v, false, nil
	}
	var arg [1]Value
	arg[0] = v
	res, err := s.call1OnThreadMode(s.cur(), tm, arg[:], false)
	if err != nil {
		return NilValue(), v, true, err
	}
	return res, v, true, nil
}

// internPushStrRooted interns raw into State.arena (charging MemoryLimit / MemoryResource
// and GC debt) and runs luaC_checkGC if due while keeping the new string and r1 rooted,
// matching lua_pushstring / lua_pushfstring in lauxlib.c:luaL_tolstring.
func (s *State) internPushStrRooted(raw string, r1, r2 Value) (string, Value, error) {
	var pin tempPin
	if s.allocCanFail() {
		pin = s.pinTempValues(r1, r2, NilValue())
	}
	ls, err := s.InternKey(raw)
	pin.unpin(s)
	if err != nil {
		return "", NilValue(), err
	}
	if s.collector != nil && s.collector.NeedsStep() {
		return s.gcStepCoercedStr(ls, r1)
	}
	return s.strOf(ls), StringValue(ls), nil
}

// toStringSlot mirrors lauxlib.c:935-970 (luaL_tolstring), serving as the single shared
// implementation for tostring(), print(), string.format("%s"), and host ToStringValue.
// Every non-string result is materialized as a real Lua string in State.arena (charging
// MemoryLimit / MemoryResource and running luaC_checkGC), and returns (str, val, err)
// where val is the Lua string Value root.
func (s *State) toStringSlot(v Value, argSlot int) (string, Value, error) {
	res, liveV, ok, err := s.callToStringMetaSlot(v, argSlot)
	if err != nil {
		return "", NilValue(), err
	}
	if ok {
		if res.IsString() {
			return s.strVal(res), res, nil
		}
		if res.IsNumber() {
			str, nv, _, cerr := s.coerceValStringRooted(res, NilValue())
			return str, nv, cerr
		}
		target := errPushFrame
		if argSlot < 0 {
			target = errReturnOnly
		}
		return "", NilValue(), s.finishLuaError("'__tostring' must return a string", target, nativeArgErr{metaVal: res, hasMeta: true})
	}
	if liveV.IsString() {
		return s.strVal(liveV), liveV, nil
	}
	if liveV.IsNumber() {
		str, nv, _, cerr := s.coerceValStringRooted(liveV, NilValue())
		return str, nv, cerr
	}
	if liveV.IsNil() {
		return s.internPushStrRooted("nil", NilValue(), NilValue())
	}
	if liveV.IsBool() {
		if liveV.IsTrue() {
			return s.internPushStrRooted("true", NilValue(), NilValue())
		}
		return s.internPushStrRooted("false", NilValue(), NilValue())
	}
	nm := NilValue()
	if mt := s.getMetatableOf(liveV); mt != nil {
		var pin tempPin
		if argSlot < 0 && s.allocCanFail() {
			pin = s.pinTempValues(liveV, TableValue(mt), NilValue())
		}
		var merr error
		nm, merr = s.getMetafieldIn(liveV, mt, "__name")
		pin.unpin(s)
		if merr != nil {
			return "", NilValue(), merr
		}
		if argSlot >= 0 {
			liveV = s.nativeArgSlot(argSlot, liveV)
		}
	}
	kind := liveV.TypeName()
	if nm.IsString() {
		kind = cStringPrefix(s.strVal(nm))
	}
	var sufBuf [24]byte
	suf := append(sufBuf[:0], ':', ' ', '0', 'x')
	suf = strconv.AppendUint(suf, uint64(s.valueAddr(liveV)), 16)
	var stackBuf [256]byte
	if len(kind)+len(suf) <= len(stackBuf) {
		n := copy(stackBuf[:], kind)
		n += copy(stackBuf[n:], suf)
		raw := unsafe.String(&stackBuf[0], n)
		return s.internPushStrRooted(raw, nm, liveV)
	}
	var pin tempPin
	if s.allocCanFail() {
		pin = s.pinTempValues(nm, liveV, NilValue())
	}
	joined, jerr := s.joinStrings(kind, unsafe.String(&suf[0], len(suf)))
	pin.unpin(s)
	if jerr != nil {
		return "", NilValue(), jerr
	}
	return s.internPushStrRooted(joined, nm, liveV)
}

func (s *State) toStringValue(v Value) (string, error) {
	str, _, err := s.toStringSlot(v, -1)
	if err != nil {
		return "", err
	}
	return strings.Clone(str), nil
}

// ToStringValue converts v to an owned Go string honoring __tostring / __name metamethods
// (matching PUC-Rio luaL_tolstring without consulting global _G.tostring). Returned strings
// are cloned copies independent of Lua GC, external string release, or State.Close.
func (s *State) ToStringValue(v Value) (string, error) {
	if s.IsClosed() {
		return "", ErrStateClosed
	}
	b := s.enterHostBoundary()
	str, err := s.toStringValue(v)
	if err != nil {
		return "", b.fail(s, err)
	}
	b.restore()
	return str, nil
}

// --- Active native argument resolution ---

// sliceSlotBase reports whether slice lies within backing[minIdx:] and returns its
// starting index in backing. Only compares uintptr addresses (never casts back to pointer).
//
//go:noinline
func sliceSlotBase(slice, backing []Value, minIdx int) (int, bool) {
	n := len(backing)
	if len(slice) == 0 || minIdx < 0 || minIdx >= n {
		return 0, false
	}
	p := uintptr(unsafe.Pointer(unsafe.SliceData(slice)))
	start := uintptr(unsafe.Pointer(&backing[minIdx]))
	elem := unsafe.Sizeof(Value{})
	end := start + uintptr(n-minIdx)*elem
	if p < start || p >= end || (p-start)%elem != 0 {
		return 0, false
	}
	base := minIdx + int((p-start)/elem)
	if base+len(slice) > n {
		return 0, false
	}
	return base, true
}

// argsAreCurrentFrame reports whether args is backed by the currently active native frame's
// live stack at or above cf.base (or a retired stack deferred while this frame is active),
// returning the owning Thread and args's starting stack slot index.
func (s *State) argsAreCurrentFrame(args []Value) (*Thread, int, bool) {
	if len(args) == 0 {
		return nil, 0, false
	}
	th := s.cur()
	if th == nil || th.nframe == 0 {
		return nil, 0, false
	}
	frames := th.framesSlice(s.arena)
	cf := &frames[th.nframe-1]
	if cf.kind != frameNative {
		return nil, 0, false
	}
	st := th.stackSlice(s.arena)
	if cf.base >= 0 && cf.base < len(st) {
		if unsafe.SliceData(args) == &st[cf.base] && len(args) <= len(st)-cf.base {
			return th, cf.base, true
		}
		if base, ok := sliceSlotBase(args, st, cf.base); ok {
			return th, base, true
		}
	}
	if th.deferredStacks != arena.NullRef {
		if base, ok := th.argsInDeferred(s.arena, cf.base, args); ok {
			return th, base, true
		}
	}
	return nil, 0, false
}

type argSlot struct {
	val     Value
	slot    int
	present bool
}

// hostArgSlot resolves 1-based argument arg in args once, checking whether args belongs
// to the active native frame so host Check/Opt methods pick up live slot updates without
// redundant frame checks or clobbering enclosing frames or preceding TBC slots.
func (s *State) hostArgSlot(args []Value, arg int) argSlot {
	if arg < 1 || arg > len(args) {
		return argSlot{val: NilValue(), slot: -1}
	}
	idx := arg - 1
	if th, base, ok := s.argsAreCurrentFrame(args); ok {
		if slot := base + idx; slot >= base && slot < th.top {
			return argSlot{val: th.stackSlice(s.arena)[slot], slot: slot, present: true}
		}
	}
	return argSlot{val: args[idx], slot: -1, present: true}
}

// LiveArg returns the live value at 0-based index idx in args, re-reading the active native
// frame's stack slot when args belongs to that frame (picking up debug.setlocal mutations
// across prior GC or callbacks) and falling back to args[idx] for synthetic slices.
func (s *State) LiveArg(args []Value, idx int) Value {
	return s.hostArgSlot(args, idx+1).val
}

// --- Error diagnostics (luaL_where, luaL_error, luaL_argerror, luaL_typeerror) ---

func (s *State) errorWhere(level int) string {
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
	if line > 0 {
		return fmt.Sprintf("%s:%d: ", shortSrc(p.Source), line)
	}
	return ""
}

// Where returns the Lua source location prefix ("short_src:line: ") for call frame level,
// or "" if unavailable or s is closed (matching PUC-Rio luaL_where).
func (s *State) Where(level int) string {
	if s.IsClosed() {
		return ""
	}
	return s.errorWhere(level)
}

type errTarget uint8

const (
	errReturnOnly errTarget = iota
	errPushFrame
)

// Errorf formats a Lua runtime error prefixed with Where(1) using Go fmt.Sprintf
// (preserving embedded NUL bytes in Go string arguments, unlike C luaL_error's
// NUL-terminated %s) and interns it as a *LuaError without mutating the active frame.
func (s *State) Errorf(format string, args ...any) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	return s.finishLuaError(fmt.Sprintf(format, args...), errReturnOnly, nativeArgErr{})
}

func (s *State) pushLuaErrorString(msg string) error {
	return s.finishLuaError(msg, errPushFrame, nativeArgErr{})
}

type nativeArgErr struct {
	metaVal    Value
	detailSlot string
	lookupSlot string
	hasMeta    bool
	hasDetail  bool
	hasLookup  bool
}

// pushNativeArgErrSlots pushes pending mt.__name (metaVal) and detailSlot onto the
// active frameNative stack (matching lauxlib.c:197-208 luaL_typeerror -> lua_pushfstring),
// clearing hasMeta/hasDetail so finishLuaError does not push them a second time.
// When checkGC is true and detailSlot was pushed, runs luaC_checkGC immediately before
// global function name lookup (matching lapi.c:598-605).
func (s *State) pushNativeArgErrSlots(th *Thread, d *nativeArgErr, extraSlots int, extraRoot Value, checkGC bool) error {
	pushedDetail := false
	need := th.top + extraSlots + 4
	rootVal := NilValue()
	if d.hasMeta {
		need++
		rootVal = d.metaVal
	}
	if d.hasDetail {
		need++
	}
	if err := th.ensureStackWithRoots2(s, need, rootVal, extraRoot, nil); err != nil {
		return err
	}
	if d.hasMeta {
		th.stackSlice(s.arena)[th.top] = d.metaVal
		th.top++
		d.hasMeta = false
	}
	if d.hasDetail {
		var pinMark int
		if s.allocCanFail() && !extraRoot.IsNil() {
			pinMark = s.PinTempMark()
			if err := s.PinTemp(extraRoot); err != nil {
				s.UnpinTemp(pinMark)
				return err
			}
		}
		ls, err := s.InternKey(d.detailSlot)
		if s.allocCanFail() && !extraRoot.IsNil() {
			s.UnpinTemp(pinMark)
		}
		if err != nil {
			return err
		}
		th.stackSlice(s.arena)[th.top] = StringValue(ls)
		th.top++
		d.hasDetail = false
		pushedDetail = true
	}
	th.noteStack(th.top)
	if checkGC && pushedDetail {
		if gerr := s.gcCheckAtCur(); gerr != nil {
			return gerr
		}
	}
	return nil
}

func (s *State) finishLuaError(msg string, target errTarget, d nativeArgErr) error {
	where := s.errorWhere(1)
	th := s.cur()
	isNativeTop := target == errPushFrame && th != nil && th.nframe > 0 && th.framesSlice(s.arena)[th.nframe-1].kind != frameLua
	if isNativeTop {
		// Match PUC-Rio lauxlib.c:220-246 (luaL_error -> luaL_where -> lua_pushvfstring
		// -> lua_concat(L, 2) -> lua_error): expose any pending arg-error slots, push
		// where + GC check, push msg + GC check, then concatenate via real lua_concat.
		extraSlots := 2
		if d.hasLookup {
			extraSlots++
		}
		if d.hasMeta || d.hasDetail {
			if err := s.pushNativeArgErrSlots(th, &d, extraSlots, NilValue(), false); err != nil {
				return err
			}
		} else if err := th.ensureStack(s, th.top+extraSlots); err != nil {
			return err
		}
		if d.hasLookup {
			ls, err := s.InternKey(d.lookupSlot)
			if err != nil {
				return err
			}
			th.stackSlice(s.arena)[th.top] = StringValue(ls)
			th.top++
		}
		whereSlot := th.top
		wls, err := s.InternKey(where)
		if err != nil {
			return err
		}
		th.stackSlice(s.arena)[whereSlot] = StringValue(wls)
		th.top = whereSlot + 1
		th.noteStack(th.top)
		if gerr := s.gcCheckAtCur(); gerr != nil {
			return gerr
		}
		mls, err := s.InternKey(msg)
		if err != nil {
			return err
		}
		msgVal := StringValue(mls)
		if err := th.ensureStackWithRoots(s, whereSlot+2, msgVal, nil); err != nil {
			return err
		}
		th.stackSlice(s.arena)[whereSlot+1] = msgVal
		th.top = whereSlot + 2
		th.noteStack(th.top)
		if gerr := s.gcCheckAtCur(); gerr != nil {
			return gerr
		}
		if cerr := s.concatRangeOnStack(th, whereSlot, 2); cerr != nil {
			return cerr
		}
		errVal := th.stackSlice(s.arena)[whereSlot]
		kind := ErrorRuntime
		if s.isMemErrString(errVal) {
			kind = ErrorMemory
		}
		return &LuaError{Val: errVal, kind: kind, onStack: true}
	}
	if d.hasMeta && d.metaVal.IsGCObject() {
		// Root d.metaVal across joinStrings (which checks MemoryLimit and may trigger
		// emergency GC) before returning the host error.
		metaPin := s.pinTempValues(d.metaVal, NilValue(), NilValue())
		defer metaPin.unpin(s)
	}
	fullMsg := msg
	if where != "" {
		var jerr error
		fullMsg, jerr = s.joinStrings(where, msg)
		if jerr != nil {
			return jerr
		}
	}
	ls, err := s.InternKey(fullMsg)
	if err != nil {
		return err
	}
	errVal := StringValue(ls)
	if gerr := s.gcCheckWithVal(errVal); gerr != nil {
		return gerr
	}
	kind := ErrorRuntime
	if s.isMemErrString(errVal) {
		kind = ErrorMemory
	}
	return &LuaError{Val: errVal, msg: fullMsg, hasMsg: true, kind: kind, onStack: false}
}

// typeArgErrMode mirrors Lua 5.5 lauxlib.c:197-208 (luaL_typeerror): looks up mt.__name
// and formats "<expected> expected, got <actual>", delegating to argErr.
func (s *State) typeArgErrMode(argNum int, expected string, v Value, hasArg bool, target errTarget) error {
	typeArg := "no value"
	metaVal := NilValue()
	if hasArg {
		var err error
		typeArg, metaVal, err = s.objTypeNameVal(v)
		if err != nil {
			return err
		}
	}
	detail := expected + " expected, got " + typeArg
	return s.argErr(argNum, detail, target, nativeArgErr{
		metaVal:    metaVal,
		detailSlot: detail,
		hasMeta:    !metaVal.IsNil(),
		hasDetail:  true,
	})
}

func (s *State) typeArgErr(argNum int, expected string, v Value, hasArg bool) error {
	return s.typeArgErrMode(argNum, expected, v, hasArg, errPushFrame)
}

func (s *State) badArgErr(argNum int, detail string) error {
	return s.argErr(argNum, detail, errPushFrame, nativeArgErr{})
}

// ArgError raises a standard Lua 5.5.1 argument error for 1-based argument arg
// without mutating the active frame's stack top (matching PUC-Rio luaL_argerror;
// msg follows C-string NUL-prefix semantics per lauxlib.c:186 + lobject.c:603-606).
func (s *State) ArgError(arg int, msg string) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	return s.argErr(arg, cStringPrefix(msg), errReturnOnly, nativeArgErr{})
}

// TypeError raises a standard Lua 5.5.1 type error for 1-based argument arg in args
// expecting expected without mutating the active frame's stack top (matching luaL_typeerror;
// expected follows C-string NUL-prefix semantics per lauxlib.c:205 + lobject.c:603-606).
func (s *State) TypeError(args []Value, arg int, expected string) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	slot := s.hostArgSlot(args, arg)
	return s.typeArgErrMode(arg, cStringPrefix(expected), slot.val, slot.present, errReturnOnly)
}

func (s *State) argErr(argNum int, detail string, target errTarget, errData nativeArgErr) error {
	th := s.cur()
	if th == nil || th.nframe == 0 {
		// Match lauxlib.c:174-175: no active stack frame -> "bad argument #%d (%s)".
		return s.finishLuaError(fmt.Sprintf("bad argument #%d (%s)", argNum, detail), target, nativeArgErr{})
	}
	frames := th.framesSlice(s.arena)
	idx := th.nframe - 1
	cf := &frames[idx]
	isNativeTop := cf.kind != frameLua
	frameTarget := errReturnOnly
	if target == errPushFrame && isNativeTop {
		frameTarget = errPushFrame
	}
	if frameTarget == errPushFrame && (errData.hasMeta || errData.hasDetail) {
		// Match lauxlib.c:197-208 + lapi.c:598-605 (luaL_typeerror -> lua_pushfstring ->
		// luaL_argerror): expose mt.__name and detail string and run luaC_checkGC BEFORE
		// entering any luaL_argerror branch (named, method bad-self, or global lookup).
		if err := s.pushNativeArgErrSlots(th, &errData, 0, cf.nativeFn, true); err != nil {
			return err
		}
		if th.nframe == 0 {
			return s.finishLuaError(fmt.Sprintf("bad argument #%d (%s)", argNum, detail), target, nativeArgErr{})
		}
		frames = th.framesSlice(s.arena)
		idx = th.nframe - 1
		cf = &frames[idx]
		isNativeTop = cf.kind != frameLua
	}
	extra := int(cf.extraArgs)
	name := ""
	hasName := false
	n, nw := s.funcNameFromCall(th, idx)
	if nw != "" {
		name = n
		hasName = true
	}
	argword := "argument"
	if argNum <= extra {
		argword = "extra argument"
	} else {
		argNum -= extra
		if nw == "method" {
			argNum--
			if argNum == 0 {
				msg := fmt.Sprintf("calling '%s' on bad self (%s)", name, detail)
				return s.finishLuaError(msg, frameTarget, errData)
			}
		}
	}
	if !hasName {
		if isNativeTop {
			gnRes, err := s.findGlobalFuncName(cf.nativeFn, target == errReturnOnly, false)
			if err != nil {
				return err
			}
			if gnRes.found {
				name = cStringPrefix(gnRes.name)
				errData.lookupSlot = gnRes.name
				errData.hasLookup = true
			} else {
				name = "?"
			}
		} else {
			name = "?"
		}
	}
	msg := fmt.Sprintf("bad %s #%d to '%s' (%s)", argword, argNum, name, detail)
	return s.finishLuaError(msg, frameTarget, errData)
}

// --- Shared Check / Opt validation core (used by both stdlib and public host API) ---

func (s *State) stdlibArgSlot(args []Value, idx int) argSlot {
	if idx < 0 || idx >= len(args) {
		return argSlot{val: NilValue()}
	}
	return argSlot{val: s.nativeArgSlot(idx, args[idx]), present: true}
}

func (s *State) checkAnySlot(slot argSlot, argNum int, target errTarget) (Value, error) {
	if !slot.present {
		return NilValue(), s.argErr(argNum, "value expected", target, nativeArgErr{})
	}
	return slot.val, nil
}

func (s *State) checkTypeSlot(slot argSlot, argNum int, typ Type, target errTarget) (Value, error) {
	if !slot.present {
		return NilValue(), s.typeArgErrMode(argNum, typ.String(), NilValue(), false, target)
	}
	if slot.val.Type() != typ {
		return NilValue(), s.typeArgErrMode(argNum, typ.String(), slot.val, true, target)
	}
	return slot.val, nil
}

func (s *State) checkNumValMode(v Value, argNum int, target errTarget, box *luaBufBox) (float64, error) {
	if v.IsNumber() {
		return v.numFloat(), nil
	}
	if f, ok := s.coerceNumber(v).ToFloat(); ok {
		return f, nil
	}
	if box != nil {
		if err := box.ensureSlot(s); err != nil {
			return 0, err
		}
	}
	return 0, s.typeArgErrMode(argNum, "number", v, true, target)
}

func (s *State) checkNumSlot(slot argSlot, argNum int, target errTarget) (float64, error) {
	if !slot.present {
		return 0, s.typeArgErrMode(argNum, "number", NilValue(), false, target)
	}
	return s.checkNumValMode(slot.val, argNum, target, nil)
}

func (s *State) optNumSlot(slot argSlot, argNum int, def float64, target errTarget) (float64, error) {
	if !slot.present || slot.val.IsNil() {
		return def, nil
	}
	return s.checkNumValMode(slot.val, argNum, target, nil)
}

func (s *State) checkIntValMode(v Value, argNum int, target errTarget, box *luaBufBox) (int64, error) {
	if v.IsInt() {
		return v.Int(), nil
	}
	number := s.coerceNumber(v)
	iv, ok := number.ToInt()
	if !ok {
		if box != nil {
			if err := box.ensureSlot(s); err != nil {
				return 0, err
			}
		}
		if number.IsFloat() {
			return 0, s.argErr(argNum, "number has no integer representation", target, nativeArgErr{})
		}
		return 0, s.typeArgErrMode(argNum, "number", v, true, target)
	}
	return iv, nil
}

func (s *State) checkIntSlot(slot argSlot, argNum int, target errTarget) (int64, error) {
	if !slot.present {
		return 0, s.typeArgErrMode(argNum, "number", NilValue(), false, target)
	}
	return s.checkIntValMode(slot.val, argNum, target, nil)
}

func (s *State) optIntSlot(slot argSlot, argNum int, def int64, target errTarget) (int64, error) {
	if !slot.present || slot.val.IsNil() {
		return def, nil
	}
	return s.checkIntValMode(slot.val, argNum, target, nil)
}

func (s *State) invalidOptionErr(argNum int, name string, target errTarget) error {
	// Match lauxlib.c:375 (lua_pushfstring(L, "invalid option '%s'", name) before luaL_argerror).
	detail := fmt.Sprintf("invalid option '%s'", name)
	return s.argErr(argNum, detail, target, nativeArgErr{detailSlot: detail, hasDetail: true})
}

func (s *State) matchOption(argNum int, raw string, options []string, target errTarget) (int, error) {
	// Match lauxlib.c:366-376 (strcmp(name, lst[i])): compare C-string prefixes on both sides.
	name := cStringPrefix(raw)
	for i, opt := range options {
		if cStringPrefix(opt) == name {
			return i, nil
		}
	}
	return -1, s.invalidOptionErr(argNum, name, target)
}

// --- Internal stdlib argument helpers (0-based idx, zero-copy views) ---

func (s *State) checkAnyArg(args []Value, idx int) (Value, error) {
	return s.checkAnySlot(s.stdlibArgSlot(args, idx), idx+1, errPushFrame)
}

func (s *State) checkTypeArg(args []Value, idx int, typ Type) (Value, error) {
	return s.checkTypeSlot(s.stdlibArgSlot(args, idx), idx+1, typ, errPushFrame)
}

func (s *State) checkNumArg(args []Value, idx int) (float64, error) {
	return s.checkNumSlot(s.stdlibArgSlot(args, idx), idx+1, errPushFrame)
}

func (s *State) optNumArg(args []Value, idx int, def float64) (float64, error) {
	return s.optNumSlot(s.stdlibArgSlot(args, idx), idx+1, def, errPushFrame)
}

func (s *State) checkIntArg(args []Value, idx int) (int64, error) {
	return s.checkIntSlot(s.stdlibArgSlot(args, idx), idx+1, errPushFrame)
}

func (s *State) optIntArg(args []Value, idx int, def int64) (int64, error) {
	return s.optIntSlot(s.stdlibArgSlot(args, idx), idx+1, def, errPushFrame)
}

func (s *State) checkIntVal(v Value, argNum int) (int64, error) {
	return s.checkIntValMode(v, argNum, errPushFrame, nil)
}

func (s *State) checkIntValBox(v Value, argNum int, box *luaBufBox) (int64, error) {
	return s.checkIntValMode(v, argNum, errPushFrame, box)
}

func (s *State) checkNumValBox(v Value, argNum int, box *luaBufBox) (float64, error) {
	return s.checkNumValMode(v, argNum, errPushFrame, box)
}

// firstStringArg resolves argument #1 directly at native entry (before any GC or Lua
// callback has run), avoiding redundant frame-stack lookups on the common string path.
func (s *State) firstStringArg(args []Value) (strArg, error) {
	if len(args) == 0 {
		return strArg{}, s.typeArgErr(1, "string", NilValue(), false)
	}
	return s.resolveStringArg(args[0], 0, errPushFrame, NilValue(), NilValue())
}

func (s *State) checkStringArgRes(args []Value, idx int) (strArg, error) {
	slot := s.stdlibArgSlot(args, idx)
	if !slot.present {
		return strArg{}, s.typeArgErr(idx+1, "string", NilValue(), false)
	}
	return s.resolveStringArg(slot.val, idx, errPushFrame, NilValue(), NilValue())
}

func (s *State) checkStringArg(args []Value, idx int) (string, error) {
	res, err := s.checkStringArgRes(args, idx)
	return res.str, err
}

func (s *State) checkOptionArg(args []Value, idx int, options []string) (int, error) {
	str, err := s.checkStringArg(args, idx)
	if err != nil {
		return -1, err
	}
	return s.matchOption(idx+1, str, options, errPushFrame)
}

func (s *State) optOptionArg(args []Value, idx int, def string, options []string) (int, error) {
	res, err := s.optStringArg(args, idx, def, true, NilValue(), NilValue())
	if err != nil {
		return -1, err
	}
	return s.matchOption(idx+1, res.str, options, errPushFrame)
}

// --- Public host Check / Opt methods on *State (1-based arg, safe for native & synthetic args) ---

// CheckAny verifies that 1-based argument arg is present in args (even if nil) and returns
// its live Value, or raises "value expected" (matching PUC-Rio luaL_checkany).
func (s *State) CheckAny(args []Value, arg int) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	return s.checkAnySlot(s.hostArgSlot(args, arg), arg, errReturnOnly)
}

// CheckType verifies that 1-based argument arg in args has basic Lua type typ and returns
// its live Value (matching PUC-Rio luaL_checktype).
func (s *State) CheckType(args []Value, arg int, typ Type) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	return s.checkTypeSlot(s.hostArgSlot(args, arg), arg, typ, errReturnOnly)
}

// CheckNumber verifies that 1-based argument arg in args is a number or numeric string and
// returns it as float64 (matching PUC-Rio luaL_checknumber).
func (s *State) CheckNumber(args []Value, arg int) (float64, error) {
	if s.IsClosed() {
		return 0, ErrStateClosed
	}
	return s.checkNumSlot(s.hostArgSlot(args, arg), arg, errReturnOnly)
}

// OptNumber returns def if 1-based argument arg in args is absent or nil; otherwise behaves
// like CheckNumber (matching PUC-Rio luaL_optnumber).
func (s *State) OptNumber(args []Value, arg int, def float64) (float64, error) {
	if s.IsClosed() {
		return 0, ErrStateClosed
	}
	return s.optNumSlot(s.hostArgSlot(args, arg), arg, def, errReturnOnly)
}

// CheckInteger verifies that 1-based argument arg in args is an integer or converts to an
// exact int64, distinguishing "number has no integer representation" from non-numbers
// (matching PUC-Rio luaL_checkinteger).
func (s *State) CheckInteger(args []Value, arg int) (int64, error) {
	if s.IsClosed() {
		return 0, ErrStateClosed
	}
	return s.checkIntSlot(s.hostArgSlot(args, arg), arg, errReturnOnly)
}

// OptInteger returns def if 1-based argument arg in args is absent or nil; otherwise behaves
// like CheckInteger (matching PUC-Rio luaL_optinteger).
func (s *State) OptInteger(args []Value, arg int, def int64) (int64, error) {
	if s.IsClosed() {
		return 0, ErrStateClosed
	}
	return s.optIntSlot(s.hostArgSlot(args, arg), arg, def, errReturnOnly)
}

// CheckString verifies that 1-based argument arg in args is a string or number (coercing
// numbers into Lua strings on the active frame slot per lua_tolstring) and returns an owned
// Go string copy (matching PUC-Rio luaL_checklstring).
func (s *State) CheckString(args []Value, arg int) (string, error) {
	if s.IsClosed() {
		return "", ErrStateClosed
	}
	slot := s.hostArgSlot(args, arg)
	if !slot.present {
		return "", s.typeArgErrMode(arg, "string", NilValue(), false, errReturnOnly)
	}
	res, err := s.resolveStringArgAt(slot.val, arg, slot.slot, errReturnOnly, NilValue(), NilValue())
	if err != nil {
		return "", err
	}
	return strings.Clone(res.str), nil
}

// OptString returns def if 1-based argument arg in args is absent or nil; otherwise behaves
// like CheckString (matching PUC-Rio luaL_optlstring).
func (s *State) OptString(args []Value, arg int, def string) (string, error) {
	if s.IsClosed() {
		return "", ErrStateClosed
	}
	slot := s.hostArgSlot(args, arg)
	if !slot.present || slot.val.IsNil() {
		return def, nil
	}
	res, err := s.resolveStringArgAt(slot.val, arg, slot.slot, errReturnOnly, NilValue(), NilValue())
	if err != nil {
		return "", err
	}
	return strings.Clone(res.str), nil
}

// CheckOption checks that 1-based argument arg in args is a string (or number) matching an
// element of options (up to first NUL byte on both sides per C strcmp) and returns its
// 0-based index without copying the input string (matching luaL_checkoption, def == NULL).
func (s *State) CheckOption(args []Value, arg int, options []string) (int, error) {
	if s.IsClosed() {
		return -1, ErrStateClosed
	}
	slot := s.hostArgSlot(args, arg)
	if !slot.present {
		return -1, s.typeArgErrMode(arg, "string", NilValue(), false, errReturnOnly)
	}
	res, err := s.resolveStringArgAt(slot.val, arg, slot.slot, errReturnOnly, NilValue(), NilValue())
	if err != nil {
		return -1, err
	}
	return s.matchOption(arg, res.str, options, errReturnOnly)
}

// OptOption behaves like CheckOption, using def when 1-based argument arg is absent or nil
// (matching PUC-Rio luaL_checkoption with def != NULL).
func (s *State) OptOption(args []Value, arg int, def string, options []string) (int, error) {
	if s.IsClosed() {
		return -1, ErrStateClosed
	}
	slot := s.hostArgSlot(args, arg)
	str := def
	if slot.present && !slot.val.IsNil() {
		res, err := s.resolveStringArgAt(slot.val, arg, slot.slot, errReturnOnly, NilValue(), NilValue())
		if err != nil {
			return -1, err
		}
		str = res.str
	}
	return s.matchOption(arg, str, options, errReturnOnly)
}
