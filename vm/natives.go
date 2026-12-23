package vm

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strings"
	"time"
	"unsafe"

	"github.com/yuchanns/moelua/internal/luastdlib"
)

func (s *State) registerStaticFunc(tbl *Table, nf *NativeFunc) *NativeFunc {
	if s.memExceeded {
		return nil
	}
	val := s.allocStaticNative(nf)
	if val.IsNil() {
		return nil
	}
	str1, err := s.InternKey(nf.Name)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	tbl.RawSetStr(s, str1, val)
	return s.asNative(val)
}

func (s *State) registerStaticFuncs(tbl *Table, funcs []NativeFunc) {
	for i := range funcs {
		if s.memExceeded {
			return
		}
		s.registerStaticFunc(tbl, &funcs[i])
	}
}

func makeStringBinArith(tm TM, op string, iop func(int64, int64) (int64, error), fop func(float64, float64) float64, floatOnly bool) func(*State, []Value) ([]Value, error) {
	return func(st *State, args []Value) ([]Value, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("attempt to %s", op)
		}
		n1, n2 := st.coerceNumber(args[0]), st.coerceNumber(args[1])
		if !n1.IsNumber() || !n2.IsNumber() {
			// Per Lua 5.5 lstrlib.c:trymt — if the 2nd operand is NOT a string and has the metamethod, call it!
			if !args[1].IsString() {
				if mt := st.getMetatableOf(args[1]); mt != nil {
					other, gerr := st.getMetafieldTMIn(args[1], mt, tm)
					if gerr != nil {
						return nil, gerr
					}
					if !other.IsNil() {
						return st.callUnprotected(other, args[0], args[1])
					}
				}
			}
			return nil, fmt.Errorf("attempt to %s a '%s' with a '%s'", op, args[0].TypeName(), args[1].TypeName())
		}
		if !floatOnly && BothInt(n1, n2) {
			r, err := iop(n1.Int(), n2.Int())
			if err != nil {
				return nil, err
			}
			return []Value{IntValue(r)}, nil
		}
		f1, _ := n1.ToFloat()
		f2, _ := n2.ToFloat()
		return []Value{FloatValue(fop(f1, f2))}, nil
	}
}

func nativeStringUnm(st *State, args []Value) ([]Value, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("attempt to negate a 'nil' value")
	}
	n := st.coerceNumber(args[0])
	if !n.IsNumber() {
		return nil, fmt.Errorf("attempt to negate a '%s' value", args[0].TypeName())
	}
	if n.IsInt() {
		return []Value{IntValue(-n.Int())}, nil
	}
	return []Value{FloatValue(-n.Float())}, nil
}

var stdStringMetaFuncs = [...]NativeFunc{
	{Name: "__add", Fn: makeStringBinArith(TMAdd, "add", func(a, b int64) (int64, error) { return a + b, nil }, func(a, b float64) float64 { return a + b }, false)},
	{Name: "__sub", Fn: makeStringBinArith(TMSub, "sub", func(a, b int64) (int64, error) { return a - b, nil }, func(a, b float64) float64 { return a - b }, false)},
	{Name: "__mul", Fn: makeStringBinArith(TMMul, "mul", func(a, b int64) (int64, error) { return a * b, nil }, func(a, b float64) float64 { return a * b }, false)},
	{Name: "__mod", Fn: makeStringBinArith(TMMod, "mod", IntMod, FloatMod, false)},
	{Name: "__pow", Fn: makeStringBinArith(TMPow, "pow", nil, math.Pow, true)},
	{Name: "__div", Fn: makeStringBinArith(TMDiv, "div", nil, func(a, b float64) float64 { return a / b }, true)},
	{Name: "__idiv", Fn: makeStringBinArith(TMIDiv, "idiv", IntDiv, func(a, b float64) float64 { return math.Floor(a / b) }, false)},
	{Name: "__unm", Fn: nativeStringUnm},
}

// initStringArithMetamethods installs Lua 5.4/5.5 string-to-number arithmetic metamethods
// on the string metatable (stateless so they are safe in the frozen stdlib template).
func (s *State) initStringArithMetamethods(mt *Table) {
	s.registerStaticFuncs(mt, stdStringMetaFuncs[:])
}

func nativePrint(s *State, args []Value) ([]Value, error) {
	for i := range args {
		if i > 0 {
			_, _ = s.out.Write([]byte{'\t'})
		}
		str, _, err := s.toStringSlot(s.liveNativeArg(args, i, i > 0), i)
		if err != nil {
			return nil, err
		}
		writeLuaOutput(s.out, str)
	}
	_, _ = s.out.Write([]byte{'\n'})
	return nil, nil
}

func (s *State) formatDefaultToString(v Value) (string, error) {
	// Per Lua 5.5 lauxlib.c:luaL_tolstring, numbers, strings, booleans, and nil always
	// format as their primitive representation even if their metatable defines __name.
	if v.IsNumber() || v.IsString() || v.IsBool() || v.IsNil() {
		return s.FormatValue(v), nil
	}
	if mt := s.getMetatableOf(v); mt != nil {
		nm, err := s.getMetafieldIn(v, mt, "__name")
		if err != nil {
			return "", err
		}
		if nm.IsString() {
			if v.IsLightUD() {
				return s.joinStrings(s.strVal(nm), ": ", v.formatLightUDAddr())
			}
			return s.joinStrings(s.strVal(nm), ": ", fmt.Sprintf("0x%x", s.valueAddr(v)))
		}
	}
	return s.FormatValue(v), nil
}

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

func (s *State) toStringValue(v Value) (string, error) {
	str, root, err := s.toStringSlot(v, -1)
	if err != nil {
		return "", err
	}
	if root.IsString() {
		return strings.Clone(str), nil
	}
	return str, nil
}

// toStringSlot mirrors lauxlib.c:897-967 (luaL_tolstring), sharing callToStringMetaSlot
// with tostring, print, format %s, and host CallToStringMeta. It returns the string bytes
// along with the underlying Lua string Value root (when str borrows Arena or external memory)
// so callers that may trigger GC before consuming str can keep it rooted.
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
		return "", NilValue(), fmt.Errorf("'__tostring' must return a string")
	}
	if liveV.IsString() {
		return s.strVal(liveV), liveV, nil
	}
	if liveV.IsNumber() {
		str, nv, _, cerr := s.coerceValStringRooted(liveV, NilValue())
		return str, nv, cerr
	}
	str, err := s.formatDefaultToString(liveV)
	if err != nil {
		return "", NilValue(), err
	}
	if err := s.gcCheckWithVal(liveV); err != nil {
		return "", NilValue(), err
	}
	return str, NilValue(), nil
}

// shrinkNativeFrameTop mirrors lua_settop(L, keep) on the active frameNative,
// clearing slots above cf.base+keep so dead-coroutine inspection and GC see the
// exact Lua 5.5 stack boundary.
func (s *State) shrinkNativeFrameTop(keep int) error {
	th := s.cur()
	if th == nil || th.nframe == 0 {
		return nil
	}
	frames := th.framesSlice(s.arena)
	cf := &frames[th.nframe-1]
	if cf.kind != frameNative {
		return nil
	}
	newTop := cf.base + keep
	if err := th.ensureStack(s, newTop+4); err != nil {
		return err
	}
	st := th.stackSlice(s.arena)
	if th.top > newTop {
		fillNil(st[newTop:min(th.top, len(st))])
	} else if th.top < newTop {
		fillNil(st[th.top:newTop])
	}
	th.top = newTop
	return nil
}

// setNativeRetSlot adjusts th.top to cf.base+slot on the active frameNative when
// HookMaskRet is enabled so finishNativeReturnHook exposes the exact Lua 5.5
// ftransfer slot and popped argument boundary (zero cost when unhooked).
func (s *State) setNativeRetSlot(slot int) {
	th := s.cur()
	if th == nil || th.hookMask&HookMaskRet == 0 || th.inHook || th.suppressHook || th.nframe == 0 {
		return
	}
	frames := th.framesSlice(s.arena)
	cf := &frames[th.nframe-1]
	if cf.kind != frameNative {
		return
	}
	th.top = cf.base + slot
}

func nativeAssert(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.badArgErr(1, "assert", "value expected")
	}
	if args[0].IsFalsy() {
		// Match lbaselib.c:432-436: remove the condition from slot 1, push "assertion failed!"
		// (running luaC_checkGC while slot 1 already holds the user message if supplied),
		// keep only slot 1, and delegate to nativeError.
		if th := s.cur(); th != nil && th.nframe > 0 {
			frames := th.framesSlice(s.arena)
			if cf := &frames[th.nframe-1]; cf.kind == frameNative && th.top > cf.base {
				st := th.stackSlice(s.arena)
				if th.top > cf.base+1 {
					copy(st[cf.base:th.top-1], st[cf.base+1:th.top])
				}
				th.top--
				st[th.top] = NilValue()
				defMsg, err := s.InternKey("assertion failed!")
				if err != nil {
					return nil, err
				}
				defVal := StringValue(defMsg)
				if err := s.ensureStackWithRoots(th, th.top+1, defVal, nil); err != nil {
					return nil, err
				}
				th.stackSlice(s.arena)[th.top] = defVal
				th.top++
				th.noteStack(th.top)
				if err := s.gcCheckAtCur(); err != nil {
					return nil, err
				}
				msg := s.nativeArgSlot(0, defVal)
				return nativeError(s, []Value{msg})
			}
		}
		defMsg, err := s.InternKey("assertion failed!")
		if err != nil {
			return nil, err
		}
		defVal := StringValue(defMsg)
		if err := s.gcCheckWithVal(defVal); err != nil {
			return nil, err
		}
		msg := defVal
		if len(args) > 1 {
			msg = args[1]
		}
		return nativeError(s, []Value{msg})
	}
	s.setNativeRetSlot(0)
	return args, nil
}

func (s *State) errorWhere(level int) string {
	cur := s.cur()
	if level <= 0 || cur == nil {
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

func nativeError(s *State, args []Value) ([]Value, error) {
	lv, err := s.optIntArg(args, 1, 1, "error")
	if err != nil {
		return nil, err
	}
	level := int(lv)
	// Match lbaselib.c:118 (lua_settop(L, 1)): discard level and any excess arguments immediately
	// so dead-coroutine inspection and GC never retain arguments beyond slot 1.
	msgVal := NilValue()
	if len(args) > 0 {
		msgVal = args[0]
	}
	if err := s.shrinkNativeFrameTop(1); err != nil {
		return nil, err
	}
	if th := s.cur(); th != nil && th.nframe > 0 {
		frames := th.framesSlice(s.arena)
		if cf := &frames[th.nframe-1]; cf.kind == frameNative {
			th.stackSlice(s.arena)[cf.base] = msgVal
		}
	}
	// Match lbaselib.c:119-123: for any string with level > 0, always push the
	// concatenated where..msg onto slot 2 even when luaL_where(L, level) is empty.
	if level > 0 && msgVal.IsString() {
		if where := s.errorWhere(level); where != "" {
			msg := s.strVal(msgVal)
			joined, err := s.joinStrings(where, msg)
			if err != nil {
				return nil, err
			}
			ls, err := s.InternKey(joined)
			if err != nil {
				return nil, err
			}
			msgVal = StringValue(ls)
		}
		checked := false
		if th := s.cur(); th != nil && th.nframe > 0 {
			frames := th.framesSlice(s.arena)
			if cf := &frames[th.nframe-1]; cf.kind == frameNative {
				if err := s.ensureStackWithRoots(th, cf.base+2+4, msgVal, nil); err != nil {
					return nil, err
				}
				th.stackSlice(s.arena)[cf.base+1] = msgVal
				th.top = cf.base + 2
				th.noteStack(th.top)
				if err := s.gcCheckAtCur(); err != nil {
					return nil, err
				}
				checked = true
			}
		}
		if !checked {
			if err := s.gcCheckWithVal(msgVal); err != nil {
				return nil, err
			}
		}
	}
	if s.isMemErrString(msgVal) {
		return nil, &LuaError{Val: msgVal, kind: ErrorMemory, onStack: true}
	}
	return nil, &LuaError{Val: msgVal, onStack: true}
}

func nativeType(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'type' (value expected)")
	}
	str4, err := s.Intern(args[0].TypeName())
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(str4)}, nil
}

func nativeToString(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'tostring' (value expected)")
	}
	res, v, ok, err := s.callToStringMetaSlot(args[0], 0)
	if err != nil {
		return nil, err
	}
	if ok {
		if res.IsString() {
			return []Value{res}, nil
		}
		if res.IsNumber() {
			ls, err := s.Intern(s.FormatValue(res))
			if err != nil {
				return nil, err
			}
			return []Value{StringValue(ls)}, nil
		}
		return nil, fmt.Errorf("'__tostring' must return a string")
	}
	if v.IsString() {
		return []Value{v}, nil
	}
	str, err := s.formatDefaultToString(v)
	if err != nil {
		return nil, err
	}
	ls, err := s.Intern(str)
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

func nativeToNumber(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'tonumber' (value expected)")
	}
	v := args[0]
	if len(args) == 1 || args[1].IsNil() {
		n := s.coerceNumber(v)
		if !n.IsNumber() {
			n = NilValue()
		}
		return []Value{n}, nil
	}
	// Exact Lua 5.5 lbaselib.c:102-105 order:
	// 1) checkinteger(#2), 2) checktype(#1, string), 3) range check 2 <= base <= 36.
	number := s.coerceNumber(args[1])
	base, ok := number.ToInt()
	if !ok {
		if number.IsFloat() {
			return nil, fmt.Errorf("bad argument #2 to 'tonumber' (number has no integer representation)")
		}
		return nil, fmt.Errorf("bad argument #2 to 'tonumber' (number expected, got %s)", s.objTypeName(args[1]))
	}
	if !v.IsString() {
		return nil, fmt.Errorf("bad argument #1 to 'tonumber' (string expected, got %s)", s.objTypeName(v))
	}
	if base < 2 || base > 36 {
		return nil, fmt.Errorf("bad argument #2 to 'tonumber' (base out of range)")
	}
	iv, ok := luastdlib.StrToIntBase(s.strVal(v), int(base))
	if !ok {
		return []Value{NilValue()}, nil
	}
	return []Value{IntValue(iv)}, nil
}

func nativeSelect(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'select'")
	}
	if args[0].IsString() && strings.HasPrefix(s.strVal(args[0]), "#") {
		return []Value{IntValue(int64(len(args) - 1))}, nil
	}
	idx, ok := s.CoerceInt(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'select' (number expected)")
	}
	n := int64(len(args) - 1)
	if idx < 0 {
		idx = n + idx + 1
	}
	if idx < 1 {
		return nil, fmt.Errorf("bad argument #1 to 'select' (index out of range)")
	}
	if idx > n {
		return nil, nil
	}
	s.setNativeRetSlot(int(idx))
	return args[idx:], nil
}

func nativeRawGet(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || !args[0].IsTable() {
		got := "no value"
		if len(args) >= 1 {
			got = s.objTypeName(args[0])
		}
		return nil, fmt.Errorf("bad argument #1 to 'rawget' (table expected, got %s)", got)
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("bad argument #2 to 'rawget' (value expected)")
	}
	t := s.asTable(args[0])
	s.setNativeRetSlot(1)
	return []Value{t.RawGet(s, args[1])}, nil
}

func nativeRawSet(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || !args[0].IsTable() {
		got := "no value"
		if len(args) >= 1 {
			got = s.objTypeName(args[0])
		}
		return nil, fmt.Errorf("bad argument #1 to 'rawset' (table expected, got %s)", got)
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("bad argument #2 to 'rawset' (value expected)")
	}
	if len(args) < 3 {
		return nil, fmt.Errorf("bad argument #3 to 'rawset' (value expected)")
	}
	if err := s.asTable(args[0]).RawSet(s, args[1], args[2]); err != nil {
		return nil, err
	}
	s.setNativeRetSlot(0)
	return []Value{args[0]}, nil
}

func nativeRawEqual(s *State, args []Value) ([]Value, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("bad argument to 'rawequal'")
	}
	eq := s.RawEqual(args[0], args[1])
	return []Value{BoolValue(eq)}, nil
}

func nativeRawLen(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'rawlen'")
	}
	if args[0].IsTable() {
		return []Value{IntValue(s.asTable(args[0]).Len(s))}, nil
	}
	if args[0].IsString() {
		return []Value{IntValue(int64(s.asString(args[0]).Len))}, nil
	}
	return nil, fmt.Errorf("bad argument #1 to 'rawlen' (table or string expected)")
}

func nativeSetMetatable(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || !args[0].IsTable() {
		got := "no value"
		if len(args) >= 1 {
			got = s.objTypeName(args[0])
		}
		return nil, fmt.Errorf("bad argument #1 to 'setmetatable' (table expected, got %s)", got)
	}
	// Per Lua 5.5 lbaselib.c:luaB_setmetatable: check argument #2 type BEFORE checking __metatable protection.
	if len(args) < 2 || (!args[1].IsNil() && !args[1].IsTable()) {
		got := "no value"
		if len(args) >= 2 {
			got = s.objTypeName(args[1])
		}
		return nil, fmt.Errorf("bad argument #2 to 'setmetatable' (nil or table expected, got %s)", got)
	}
	t := s.asTable(args[0])
	if mt := t.Metatable(s); mt != nil {
		prot, err := s.getMetafieldIn(args[0], mt, "__metatable")
		if err != nil {
			return nil, err
		}
		if !prot.IsNil() {
			return nil, fmt.Errorf("cannot change a protected metatable")
		}
	}
	if args[1].IsNil() {
		s.SetMetatable(t, nil)
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
		s.setNativeRetSlot(0)
		return []Value{args[0]}, nil
	}
	s.SetMetatable(t, s.asTable(args[1]))
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	s.setNativeRetSlot(0)
	return []Value{args[0]}, nil
}

func nativeGetMetatable(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'getmetatable'")
	}
	mt := s.getMetatableOf(args[0])
	if mt == nil {
		return []Value{NilValue()}, nil
	}
	protected, err := s.getMetafieldIn(args[0], mt, "__metatable")
	if err != nil {
		return nil, err
	}
	if !protected.IsNil() {
		return []Value{protected}, nil
	}
	return []Value{TableValue(mt)}, nil
}

func nativeNext(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || !args[0].IsTable() {
		return nil, fmt.Errorf("bad argument #1 to 'next' (table expected)")
	}
	key := NilValue()
	if len(args) >= 2 {
		key = args[1]
	}
	t := s.asTable(args[0])
	k, v, err := t.Next(s, key)
	if err != nil {
		return nil, err
	}
	s.setNativeRetSlot(1)
	if k.IsNil() {
		return []Value{NilValue()}, nil
	}
	return []Value{k, v}, nil
}

func nativeIPairsIter(s *State, args []Value) ([]Value, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("bad arguments to ipairs iterator")
	}
	i, ok := s.CoerceInt(args[1])
	if !ok {
		return nil, fmt.Errorf("bad argument #2 to ipairs iterator (integer expected)")
	}
	ni := i + 1
	var v Value
	if args[0].IsTable() {
		t := s.asTable(args[0])
		v = t.RawGetInt(s, ni)
		if v.IsNil() && t.hasMeta() {
			var err error
			v, err = s.finishGet(args[0], IntValue(ni))
			if err != nil {
				return nil, err
			}
		}
	} else {
		var err error
		v, err = s.finishGet(args[0], IntValue(ni))
		if err != nil {
			return nil, err
		}
	}
	if v.IsNil() {
		return []Value{NilValue()}, nil
	}
	return []Value{IntValue(ni), v}, nil
}

func nativeIPairs(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'ipairs'")
	}
	native2, err := s.NewNative(s.builtinIPairsIter)
	if err != nil {
		return nil, err
	}
	return []Value{native2, args[0], IntValue(0)}, nil
}

// --- math ---

func nativeMathFloor(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.typeArgErr(1, "floor", "number", NilValue(), false)
	}
	if args[0].IsInt() {
		return []Value{args[0]}, nil
	}
	f, ok := s.CoerceFloat(args[0])
	if !ok {
		return nil, s.typeArgErr(1, "floor", "number", args[0], true)
	}
	fl := math.Floor(f)
	if i, ok := FloatToIntExact(fl); ok {
		return []Value{IntValue(i)}, nil
	}
	return []Value{FloatValue(fl)}, nil
}

func nativeMathCeil(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.typeArgErr(1, "ceil", "number", NilValue(), false)
	}
	if args[0].IsInt() {
		return []Value{args[0]}, nil
	}
	f, ok := s.CoerceFloat(args[0])
	if !ok {
		return nil, s.typeArgErr(1, "ceil", "number", args[0], true)
	}
	cl := math.Ceil(f)
	if i, ok := FloatToIntExact(cl); ok {
		return []Value{IntValue(i)}, nil
	}
	return []Value{FloatValue(cl)}, nil
}

func nativeMathAbs(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.typeArgErr(1, "abs", "number", NilValue(), false)
	}
	if args[0].IsInt() {
		x := args[0].Int()
		if x < 0 {
			x = -x
		}
		return []Value{IntValue(x)}, nil
	}
	f, ok := s.CoerceFloat(args[0])
	if !ok {
		return nil, s.typeArgErr(1, "abs", "number", args[0], true)
	}
	return []Value{FloatValue(math.Abs(f))}, nil
}

func nativeMathSqrt(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.typeArgErr(1, "sqrt", "number", NilValue(), false)
	}
	f, ok := s.CoerceFloat(args[0])
	if !ok {
		return nil, s.typeArgErr(1, "sqrt", "number", args[0], true)
	}
	return []Value{FloatValue(math.Sqrt(f))}, nil
}

func nativeMathSin(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'sin' (number expected, got no value)")
	}
	f, ok := s.CoerceFloat(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'sin' (number expected, got %s)", s.objTypeName(args[0]))
	}
	return []Value{FloatValue(math.Sin(f))}, nil
}

func nativeMathCos(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'cos' (number expected, got no value)")
	}
	f, ok := s.CoerceFloat(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'cos' (number expected, got %s)", args[0].TypeName())
	}
	return []Value{FloatValue(math.Cos(f))}, nil
}

func nativeMathUnaryFloat(fn func(float64) float64) func(*State, []Value) ([]Value, error) {
	return func(s *State, args []Value) ([]Value, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("bad argument #1 (number expected, got no value)")
		}
		f, ok := s.CoerceFloat(args[0])
		if !ok {
			return nil, fmt.Errorf("bad argument #1 (number expected, got %s)", args[0].TypeName())
		}
		return []Value{FloatValue(fn(f))}, nil
	}
}

func nativeMathAtan(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'atan' (number expected, got no value)")
	}
	y, ok := s.CoerceFloat(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'atan' (number expected, got %s)", args[0].TypeName())
	}
	if len(args) >= 2 && !args[1].IsNil() {
		x, ok := s.CoerceFloat(args[1])
		if !ok {
			return nil, fmt.Errorf("bad argument #2 to 'atan' (number expected, got %s)", args[1].TypeName())
		}
		return []Value{FloatValue(math.Atan2(y, x))}, nil
	}
	return []Value{FloatValue(math.Atan(y))}, nil
}

func nativeMathLog(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'log' (number expected, got no value)")
	}
	x, ok := s.CoerceFloat(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'log' (number expected, got %s)", s.objTypeName(args[0]))
	}
	if len(args) >= 2 && !args[1].IsNil() {
		b, ok := s.CoerceFloat(args[1])
		if !ok {
			return nil, fmt.Errorf("bad argument #2 to 'log' (number expected, got %s)", s.objTypeName(args[1]))
		}
		if b == 2.0 {
			return []Value{FloatValue(math.Log2(x))}, nil
		}
		if b == 10.0 {
			r := math.Log10(x)
			if !math.IsNaN(r) && !math.IsInf(r, 0) {
				if ri := math.Round(r); ri >= -308 && ri <= 308 && math.Pow10(int(ri)) == x {
					r = ri
				}
			}
			return []Value{FloatValue(r)}, nil
		}
		return []Value{FloatValue(math.Log(x) / math.Log(b))}, nil
	}
	return []Value{FloatValue(math.Log(x))}, nil
}

func nativeMathFmod(s *State, args []Value) ([]Value, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("bad argument #1 to 'fmod' (number expected, got no value)")
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("bad argument #2 to 'fmod' (number expected, got no value)")
	}
	if BothInt(args[0], args[1]) {
		b := args[1].Int()
		if b == 0 {
			return nil, fmt.Errorf("bad argument #2 to 'fmod' (zero)")
		}
		if b == -1 {
			return []Value{IntValue(0)}, nil
		}
		return []Value{IntValue(args[0].Int() % b)}, nil
	}
	x, ok1 := s.CoerceFloat(args[0])
	if !ok1 {
		return nil, fmt.Errorf("bad argument #1 to 'fmod' (number expected)")
	}
	y, ok2 := s.CoerceFloat(args[1])
	if !ok2 {
		return nil, fmt.Errorf("bad argument #2 to 'fmod' (number expected)")
	}
	return []Value{FloatValue(math.Mod(x, y))}, nil
}

func nativeMathModf(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'modf' (number expected, got no value)")
	}
	if args[0].IsInt() {
		return []Value{args[0], FloatValue(0)}, nil
	}
	f, ok := s.CoerceFloat(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'modf' (number expected)")
	}
	if math.IsInf(f, 0) {
		return []Value{FloatValue(f), FloatValue(0)}, nil
	}
	ip, fp := math.Modf(f)
	if f == ip {
		fp = 0
	}
	if i, ok := FloatToIntExact(ip); ok {
		return []Value{IntValue(i), FloatValue(fp)}, nil
	}
	return []Value{FloatValue(ip), FloatValue(fp)}, nil
}

func nativeMathFrexp(s *State, args []Value) ([]Value, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("bad argument #1 to 'frexp' (number expected, got no value)")
	}
	f, ok := s.CoerceFloat(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'frexp' (number expected)")
	}
	m, e := math.Frexp(f)
	return []Value{FloatValue(m), IntValue(int64(e))}, nil
}

func nativeMathLdexp(s *State, args []Value) ([]Value, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("bad argument #1 to 'ldexp' (number expected, got no value)")
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("bad argument #2 to 'ldexp' (number expected, got no value)")
	}
	m, ok := s.CoerceFloat(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'ldexp' (number expected)")
	}
	e, ok := s.CoerceInt(args[1])
	if !ok {
		return nil, fmt.Errorf("bad argument #2 to 'ldexp' (number expected)")
	}
	return []Value{FloatValue(math.Ldexp(m, int(e)))}, nil
}

func nativeMathMin(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'min' (value expected)")
	}
	best := args[0]
	for _, a := range args[1:] {
		lt, err := s.lessThan(a, best)
		if err != nil {
			return nil, err
		}
		if lt {
			best = a
		}
	}
	return []Value{best}, nil
}

func nativeMathMax(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'max' (value expected)")
	}
	best := args[0]
	for _, a := range args[1:] {
		lt, err := s.lessThan(best, a)
		if err != nil {
			return nil, err
		}
		if lt {
			best = a
		}
	}
	return []Value{best}, nil
}

func nativeMathToInteger(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'tointeger' (value expected)")
	}
	if i, ok := s.CoerceInt(args[0]); ok {
		return []Value{IntValue(i)}, nil
	}
	return []Value{NilValue()}, nil
}

func nativeMathType(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'math.type'")
	}
	if args[0].IsInt() {
		str7, err := s.Intern("integer")
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(str7)}, nil
	}
	if args[0].IsFloat() {
		str8, err := s.Intern("float")
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(str8)}, nil
	}
	return []Value{NilValue()}, nil
}

func nativeMathUlt(s *State, args []Value) ([]Value, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("bad argument #1 to 'ult' (number expected, got no value)")
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("bad argument #2 to 'ult' (number expected, got no value)")
	}
	a, ok1 := s.CoerceInt(args[0])
	if !ok1 {
		return nil, fmt.Errorf("bad argument #1 to 'ult' (number expected)")
	}
	b, ok2 := s.CoerceInt(args[1])
	if !ok2 {
		return nil, fmt.Errorf("bad argument #2 to 'ult' (number expected)")
	}
	return []Value{BoolValue(uint64(a) < uint64(b))}, nil
}

func (s *State) nextRand() uint64 {
	res := bits.RotateLeft64(s.rng[1]*5, 7) * 9
	t := s.rng[1] << 17
	s.rng[2] ^= s.rng[0]
	s.rng[3] ^= s.rng[1]
	s.rng[1] ^= s.rng[2]
	s.rng[0] ^= s.rng[3]
	s.rng[2] ^= t
	s.rng[3] = bits.RotateLeft64(s.rng[3], 45)
	return res
}

func nativeMathRandom(s *State, args []Value) ([]Value, error) {
	r := s.nextRand()
	if len(args) == 0 {
		// 53-bit double in [0, 1)
		return []Value{FloatValue(float64(r>>11) * (1.0 / (1 << 53)))}, nil
	}
	if len(args) > 2 {
		return nil, fmt.Errorf("wrong number of arguments to 'random'")
	}
	var lo, hi int64
	if len(args) == 1 {
		u, ok := s.CoerceInt(args[0])
		if !ok {
			return nil, fmt.Errorf("bad argument #1 to 'random'")
		}
		if u == 0 {
			return []Value{IntValue(int64(r))}, nil
		}
		lo, hi = 1, u
	} else {
		var ok1, ok2 bool

		lo, ok1 = s.CoerceInt(args[0])
		hi, ok2 = s.CoerceInt(args[1])
		if !ok1 || !ok2 {
			return nil, fmt.Errorf("bad arguments to 'random'")
		}
	}
	if lo > hi {
		return nil, fmt.Errorf("bad argument to 'random' (interval is empty)")
	}
	// Exact PUC-Rio Lua 5.5 lmathlib.c:project unbiased rejection sampling over [0..n].
	n := uint64(hi) - uint64(lo)
	if n == ^uint64(0) {
		return []Value{IntValue(int64(r + uint64(lo)))}, nil
	}
	lim := n
	for sh := uint(1); (lim & (lim + 1)) != 0; sh *= 2 {
		lim |= lim >> sh
	}
	for {
		p := r & lim
		if p <= n {
			return []Value{IntValue(lo + int64(p))}, nil
		}
		r = s.nextRand()
	}
}

var globalRandSalt uint64

func init() {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		globalRandSalt = binary.LittleEndian.Uint64(b[:])
	} else {
		globalRandSalt = uint64(time.Now().UnixNano()) ^ 0x9e3779b97f4a7c15
	}
}

func makeRandomSeed(s *State) uint64 {
	x := globalRandSalt ^ uint64(time.Now().UnixNano()) ^ uint64(uintptr(unsafe.Pointer(s)))
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

func (s *State) seedRNG(x, y uint64) {
	s.rng = [4]uint64{x, 0xff, y, 0}
	for range 16 {
		s.nextRand()
	}
}

func nativeMathRandomSeed(s *State, args []Value) ([]Value, error) {
	var x, y uint64
	if len(args) == 0 {
		x = makeRandomSeed(s)
		y = s.nextRand()
	} else {
		v, ok := s.CoerceInt(args[0])
		if !ok {
			return nil, fmt.Errorf("bad argument #1 to 'randomseed' (number expected, got %s)", args[0].TypeName())
		}
		x = uint64(v)
		if len(args) >= 2 && !args[1].IsNil() {
			v2, ok := s.CoerceInt(args[1])
			if !ok {
				return nil, fmt.Errorf("bad argument #2 to 'randomseed' (number expected, got %s)", args[1].TypeName())
			}
			y = uint64(v2)
		}
	}
	s.seedRNG(x, y)
	return []Value{IntValue(int64(x)), IntValue(int64(y))}, nil
}

// --- table ---

func nativeTableCreate(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'create' (number expected, got no value)")
	}
	const maxCInt = (1 << 31) - 1
	nseq, ok := s.CoerceInt(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'create' (number expected)")
	}
	if nseq < 0 || nseq > maxCInt {
		return nil, fmt.Errorf("bad argument #1 to 'create' (out of range)")
	}
	nrec := int64(0)
	if len(args) >= 2 && !args[1].IsNil() {
		nrec, ok = s.CoerceInt(args[1])
		if !ok {
			return nil, fmt.Errorf("bad argument #2 to 'create' (number expected)")
		}
		if nrec < 0 || nrec > maxCInt {
			return nil, fmt.Errorf("bad argument #2 to 'create' (out of range)")
		}
	}
	t, err := s.NewTable(int(nseq), int(nrec))
	if err != nil {
		return nil, err
	}
	return []Value{TableValue(t)}, nil
}

const (
	tabR  = 1
	tabW  = 2
	tabL  = 4
	tabRW = tabR | tabW
)

// checkTab mirrors Lua 5.5 ltablib.c:checktab, verifying that v is a table or
// has a metatable defining the required raw metamethods (strings satisfy tabL natively).
func (s *State) checkTab(v Value, what int, argNum int, globalName string) error {
	if v.IsTable() {
		return nil
	}
	if mt := s.getMetatableOf(v); mt != nil {
		ok := true
		if what&tabR != 0 {
			mf, err := s.getMetafieldTMIn(v, mt, TMIndex)
			if err != nil {
				return err
			}
			ok = !mf.IsNil()
		}
		if ok && what&tabW != 0 {
			mf, err := s.getMetafieldTMIn(v, mt, TMNewIndex)
			if err != nil {
				return err
			}
			ok = !mf.IsNil()
		}
		if ok && what&tabL != 0 && !v.IsString() {
			mf, err := s.getMetafieldTMIn(v, mt, TMLen)
			if err != nil {
				return err
			}
			ok = !mf.IsNil()
		}
		if ok {
			return nil
		}
	}
	return s.typeArgErr(argNum, globalName, "table", v, true)
}

func (s *State) tableLen(v Value) (int64, error) {
	if v.IsString() {
		return int64(s.asString(v).Len), nil
	}
	if v.IsTable() {
		t := s.asTable(v)
		if !t.hasMeta() {
			return t.Len(s), nil
		}
		if tm := s.getTM(t.Metatable(s), TMLen); !tm.IsNil() {
			res, err := s.callUnprotected(tm, v, v)
			if err != nil {
				return 0, err
			}
			if len(res) > 0 {
				n, ok := s.CoerceInt(res[0])
				if ok {
					return n, nil
				}
			}
			return 0, fmt.Errorf("object length is not an integer")
		}
		return t.Len(s), nil
	}
	if tm := s.getTMByObj(v, TMLen); !tm.IsNil() {
		res, err := s.callUnprotected(tm, v, v)
		if err != nil {
			return 0, err
		}
		if len(res) > 0 {
			n, ok := s.CoerceInt(res[0])
			if ok {
				return n, nil
			}
		}
		return 0, fmt.Errorf("object length is not an integer")
	}
	return 0, fmt.Errorf("attempt to get length of a %s value", v.TypeName())
}

func (s *State) tableGetInt(v Value, idx int64) (Value, error) {
	if v.IsTable() {
		t := s.asTable(v)
		r := t.RawGetInt(s, idx)
		if !r.IsNil() || !t.hasMeta() {
			return r, nil
		}
	}
	return s.finishGet(v, IntValue(idx))
}

func (s *State) tableSetInt(v Value, idx int64, val Value) error {
	if v.IsTable() {
		t := s.asTable(v)
		if !t.RawGetInt(s, idx).IsNil() || !t.hasMeta() || s.getTM(t.Metatable(s), TMNewIndex).IsNil() {
			t.RawSetInt(s, idx, val)
			return s.ConsumeMemErr()
		}
	}
	cur := v
	key := IntValue(idx)
	for loop := 0; loop < 2000; loop++ {
		var tm Value
		if cur.IsTable() {
			t := s.asTable(cur)
			if loop > 0 && !t.RawGet(s, key).IsNil() {
				return t.RawSet(s, key, val)
			}
			tm = s.getTM(t.Metatable(s), TMNewIndex)
			if tm.IsNil() {
				return t.RawSet(s, key, val)
			}
		} else {
			tm = s.getTMByObj(cur, TMNewIndex)
			if tm.IsNil() {
				return fmt.Errorf("attempt to index a %s value", cur.TypeName())
			}
		}
		if tm.IsFunction() {
			_, err := s.callUnprotected(tm, cur, key, val)
			return err
		}
		cur = tm
	}
	return fmt.Errorf("'__newindex' chain too long; possible loop")
}

func nativeTableInsert(s *State, args []Value) ([]Value, error) {
	if len(args) < 1 {
		return nil, s.typeArgErr(1, "table.insert", "table", NilValue(), false)
	}
	if args[0].IsTable() && !s.asTable(args[0]).hasMeta() {
		if len(args) < 2 || len(args) > 3 {
			return nil, fmt.Errorf("wrong number of arguments to 'insert'")
		}
		t := s.asTable(args[0])
		e := t.Len(s) + 1
		if len(args) == 2 {
			t.RawSetInt(s, e, args[1])
			return nil, s.ConsumeMemErr()
		}
		number := s.coerceNumber(args[1])
		pos, ok := number.ToInt()
		if !ok {
			if number.IsFloat() {
				return nil, fmt.Errorf("bad argument #2 to 'insert' (number has no integer representation)")
			}
			return nil, fmt.Errorf("bad argument #2 to 'insert' (number expected, got %s)", s.objTypeName(args[1]))
		}
		if uint64(pos-1) >= uint64(e) {
			return nil, fmt.Errorf("bad argument #2 to 'insert' (position out of bounds)")
		}
		for i := e; i > pos; i-- {
			t.RawSetInt(s, i, t.RawGetInt(s, i-1))
			if err := s.ConsumeMemErr(); err != nil {
				return nil, err
			}
		}
		t.RawSetInt(s, pos, args[2])
		return nil, s.ConsumeMemErr()
	}
	if err := s.checkTab(args[0], tabRW|tabL, 1, "table.insert"); err != nil {
		return nil, err
	}
	n, err := s.tableLen(args[0])
	if err != nil {
		return nil, err
	}
	if len(args) < 2 || len(args) > 3 {
		return nil, fmt.Errorf("wrong number of arguments to 'insert'")
	}
	e := n + 1
	if len(args) == 2 {
		return nil, s.tableSetInt(args[0], e, args[1])
	}
	number := s.coerceNumber(args[1])
	pos, ok := number.ToInt()
	if !ok {
		if number.IsFloat() {
			return nil, fmt.Errorf("bad argument #2 to 'insert' (number has no integer representation)")
		}
		return nil, fmt.Errorf("bad argument #2 to 'insert' (number expected, got %s)", s.objTypeName(args[1]))
	}
	if uint64(pos-1) >= uint64(e) {
		return nil, fmt.Errorf("bad argument #2 to 'insert' (position out of bounds)")
	}
	for i := e; i > pos; i-- {
		v, err := s.tableGetInt(args[0], i-1)
		if err != nil {
			return nil, err
		}
		if err := s.tableSetInt(args[0], i, v); err != nil {
			return nil, err
		}
	}
	return nil, s.tableSetInt(args[0], pos, args[2])
}

func nativeTableRemove(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.typeArgErr(1, "table.remove", "table", NilValue(), false)
	}
	if args[0].IsTable() && !s.asTable(args[0]).hasMeta() {
		t := s.asTable(args[0])
		size := t.Len(s)
		pos := size
		if len(args) >= 2 && !args[1].IsNil() {
			var ok bool

			pos, ok = s.CoerceInt(args[1])
			if !ok {
				return nil, fmt.Errorf("bad argument #2 to 'remove' (number expected)")
			}
		}
		if pos != size && uint64(pos-1) > uint64(size) {
			return nil, fmt.Errorf("bad argument #2 to 'remove' (position out of bounds)")
		}
		res := t.RawGetInt(s, pos)
		for ; pos < size; pos++ {
			t.RawSetInt(s, pos, t.RawGetInt(s, pos+1))
			if err := s.ConsumeMemErr(); err != nil {
				return nil, err
			}
		}
		t.RawSetInt(s, pos, NilValue())
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
		return []Value{res}, nil
	}
	if err := s.checkTab(args[0], tabRW|tabL, 1, "table.remove"); err != nil {
		return nil, err
	}
	size, err := s.tableLen(args[0])
	if err != nil {
		return nil, err
	}
	pos := size
	if len(args) >= 2 && !args[1].IsNil() {
		var ok bool
		pos, ok = s.CoerceInt(args[1])
		if !ok {
			return nil, fmt.Errorf("bad argument #2 to 'remove' (number expected)")
		}
	}
	if pos != size && uint64(pos-1) > uint64(size) {
		return nil, fmt.Errorf("bad argument #2 to 'remove' (position out of bounds)")
	}
	res, err := s.tableGetInt(args[0], pos)
	if err != nil {
		return nil, err
	}
	// Root res on the active thread stack across subsequent __index/__newindex callbacks
	// so GC cannot prematurely finalize or clear the removed value before return.
	th := s.cur()
	savedTop := th.top
	baseTop := s.luaFrameTop(th)
	if err := s.ensureStackWithRoots(th, baseTop+4, res, nil); err != nil {
		return nil, err
	}
	th.stackSlice(s.arena)[baseTop] = res
	th.top = baseTop + 1
	okRet := false
	defer func() {
		if okRet {
			th.stackSlice(s.arena)[baseTop] = NilValue()
			th.top = savedTop
		}
	}()
	for ; pos < size; pos++ {
		th.top = baseTop + 1
		v, err := s.tableGetInt(args[0], pos+1)
		if err != nil {
			return nil, err
		}
		th.top = baseTop + 1
		if err := s.tableSetInt(args[0], pos, v); err != nil {
			return nil, err
		}
	}
	th.top = baseTop + 1
	if err := s.tableSetInt(args[0], pos, NilValue()); err != nil {
		return nil, err
	}
	okRet = true
	return []Value{res}, nil
}

const smallDigits = "0001020304050607080910111213141516171819" +
	"2021222324252627282930313233343536373839" +
	"4041424344454647484950515253545556575859" +
	"6061626364656667686970717273747576777879" +
	"8081828384858687888990919293949596979899"

// formatIntBufSlow formats n in base 10 into buf without heap allocation for integers
// outside the inline 0..99 fast path.
//
//go:noinline
func formatIntBufSlow(buf *[20]byte, n int64) string {
	neg := n < 0
	u := uint64(n)
	if neg {
		u = -u
	}
	pos := len(buf)
	for u >= 100 {
		q := u / 100
		r := (u - q*100) * 2
		u = q
		pos -= 2
		buf[pos] = smallDigits[r]
		buf[pos+1] = smallDigits[r+1]
	}
	if u >= 10 {
		r := u * 2
		pos -= 2
		buf[pos] = smallDigits[r]
		buf[pos+1] = smallDigits[r+1]
	} else {
		pos--
		buf[pos] = byte('0' + u)
	}
	if neg {
		pos--
		buf[pos] = '-'
	}
	return unsafe.String(&buf[pos], len(buf)-pos)
}

// concatMem mirrors Lua 5.5.1's luaL_Buffer logical growth (LuaBufferSize + NextBufferSize),
// Temporary accounting, and first-box GC check (lauxlib.c:530-645) while keeping the
// physical stackBuf slice unescaped on the caller's stack for short outputs.
type concatMem struct {
	s          *State
	box        luaBufBox
	sepVal     Value
	extraVal   Value
	logicalCap int
	gcRan      bool
}

func adoptLuaBuf(out, nb []byte) []byte {
	if len(nb) < len(out) {
		copy(nb[:len(out)], out)
	}
	return nb[:len(out):cap(nb)]
}

//go:noinline
func (m *concatMem) growAndAppend(out []byte, str string) ([]byte, error) {
	addLen := len(str)
	need := len(out) + addLen
	if need > m.logicalCap {
		nextCap, ok := luastdlib.NextBufferSize(m.logicalCap, len(out), addLen, maxLuaStringLen)
		if !ok {
			return nil, fmt.Errorf("resulting string too large")
		}
		prevGC := m.box.gcRan
		nb, err := m.box.grow(m.s, nextCap, len(out), m.sepVal, m.extraVal)
		if err != nil {
			return nil, err
		}
		if m.box.gcRan && !prevGC {
			m.gcRan = true
		}
		m.logicalCap = nextCap
		if nb != nil {
			return append(adoptLuaBuf(out, nb), str...), nil
		}
		next := make([]byte, len(out), nextCap)
		copy(next, out)
		return append(next, str...), nil
	}
	physCap := min(max(cap(out)*2, need), m.logicalCap)
	next := make([]byte, len(out), physCap)
	copy(next, out)
	return append(next, str...), nil
}

func (m *concatMem) appendStr(out []byte, str string) ([]byte, error) {
	if len(out)+len(str) <= cap(out) {
		return append(out, str...), nil
	}
	return m.growAndAppend(out, str)
}

//go:noinline
func (m *concatMem) appendIntSlow(nbStr string, ls *LuaString, h uint32) (string, error) {
	s := m.s
	if ls == nil {
		var err error
		ls, err = s.intern.internMiss(nil, nbStr, h)
		if err != nil {
			return "", err
		}
	}
	if s.collector != nil && s.collector.NeedsStep() {
		if err := m.box.ensureSlot(s); err != nil {
			return "", err
		}
		str, nv, err := s.gcStepCoercedStr(ls, m.sepVal)
		if err != nil {
			return "", err
		}
		m.gcRan = true
		m.extraVal = nv
		return str, nil
	}
	return s.strOf(ls), nil
}

func nativeTableConcat(s *State, args []Value) (Value, error) {
	if len(args) == 0 {
		return NilValue(), s.typeArgErr(1, "table.concat", "table", NilValue(), false)
	}
	tab := args[0]
	var defaultLast int64
	var err error
	mayMutate := false
	if tab.IsTable() {
		if t := s.asTable(tab); !t.hasMeta() {
			defaultLast = t.Len(s)
		} else {
			mayMutate = true
			defaultLast, err = s.tableLen(tab)
			if err != nil {
				return NilValue(), err
			}
			tab = s.nativeArgSlot(0, tab)
		}
	} else {
		mayMutate = true
		if err = s.checkTab(tab, tabR|tabL, 1, "table.concat"); err != nil {
			return NilValue(), err
		}
		tab = s.nativeArgSlot(0, tab)
		defaultLast, err = s.tableLen(tab)
		if err != nil {
			return NilValue(), err
		}
		tab = s.nativeArgSlot(0, tab)
	}
	sep := ""
	cm := concatMem{s: s, logicalCap: luastdlib.LuaBufferSize}
	if len(args) >= 2 {
		sepRes, serr := s.optStringArg(args, 1, "", "table.concat", mayMutate, tab, NilValue())
		if serr != nil {
			return NilValue(), serr
		}
		sep = sepRes.str
		cm.sepVal = sepRes.val
		if sepRes.gcRan {
			tab = s.nativeArgSlot(0, tab)
		}
	}
	i := int64(1)
	if len(args) >= 3 {
		i, err = s.optIntArg(args, 2, 1, "table.concat")
		if err != nil {
			return NilValue(), err
		}
	}
	j := defaultLast
	if len(args) >= 4 {
		j, err = s.optIntArg(args, 3, defaultLast, "table.concat")
		if err != nil {
			return NilValue(), err
		}
	}
	var stackBuf [64]byte
	var numBuf [20]byte
	out := stackBuf[:0]
	cur := i

	// Unified fast path for plain dense tables without metatables (both arrInt and
	// arrGeneric): hoists the Arena array slice once, shares inline integer/string
	// handling with zero per-element call overhead, appends sep after each element
	// (ltablib.c:175-182), and refreshes slot 1 + slice immediately if GC runs.
	if cur <= j && cur >= 1 && tab.IsTable() {
		if t := s.asTable(tab); !t.hasMeta() && uint64(j) <= uint64(t.arrLen) &&
			((OptimizeEnabled && t.arrKind == arrInt) || !OptimizeEnabled || t.arrKind == arrGeneric) {
			isIntArr := OptimizeEnabled && t.arrKind == arrInt
			var ints []int64
			var vals []Value
			if isIntArr {
				ints = t.arrIntSlice(s.arena)
			} else {
				vals = t.arrValSlice(s.arena)
			}
			col := s.collector
			si := &s.intern
			for ; cur <= j; cur++ {
				var n int64
				isStr := false
				if isIntArr {
					n = ints[cur-1]
				} else {
					v := vals[cur-1]
					if v.IsString() {
						cm.extraVal = v
						piece := s.strVal(v)
						if len(out)+len(piece) <= cap(out) {
							out = append(out, piece...)
						} else {
							out, err = cm.growAndAppend(out, piece)
							if err != nil {
								goto failConcat
							}
						}
						isStr = true
					} else if v.IsInt() {
						n = v.Int()
					} else {
						goto generalLoop
					}
				}
				if !isStr {
					var nbStr string
					start := len(out)
					appended := false
					if uint64(n) < 10 {
						if start+1 <= cap(out) {
							out = append(out, byte('0'+n))
							nbStr = unsafe.String(&out[start], 1)
							appended = true
						} else {
							numBuf[0] = byte('0' + n)
							nbStr = unsafe.String(&numBuf[0], 1)
						}
					} else if uint64(n) < 100 {
						idx := n * 2
						if start+2 <= cap(out) {
							out = append(out, smallDigits[idx], smallDigits[idx+1])
							nbStr = unsafe.String(&out[start], 2)
							appended = true
						} else {
							numBuf[0], numBuf[1] = smallDigits[idx], smallDigits[idx+1]
							nbStr = unsafe.String(&numBuf[0], 2)
						}
					} else {
						nbStr = formatIntBufSlow(&numBuf, n)
					}
					ls, h := si.findShort(nbStr, true)
					if ls == nil || (col != nil && col.NeedsStep()) {
						if appended {
							out = out[:start]
							appended = false
						}
						nbStr, err = cm.appendIntSlow(nbStr, ls, h)
						if err != nil {
							goto failConcat
						}
					}
					if !appended {
						if len(out)+len(nbStr) <= cap(out) {
							out = append(out, nbStr...)
						} else {
							out, err = cm.growAndAppend(out, nbStr)
							if err != nil {
								goto failConcat
							}
						}
					}
				}
				cm.extraVal = NilValue()
				if cur < j && sep != "" {
					if len(out)+len(sep) <= cap(out) {
						out = append(out, sep...)
					} else {
						out, err = cm.growAndAppend(out, sep)
						if err != nil {
							goto failConcat
						}
					}
				}
				if cm.gcRan {
					cm.gcRan = false
					tab = s.nativeArgSlot(0, tab)
					if cur < j {
						if !tab.IsTable() {
							cur++
							goto generalLoop
						}
						t = s.asTable(tab)
						if t.hasMeta() || uint64(j) > uint64(t.arrLen) ||
							(isIntArr && t.arrKind != arrInt) ||
							(!isIntArr && OptimizeEnabled && t.arrKind != arrGeneric) {
							cur++
							goto generalLoop
						}
						if isIntArr {
							ints = t.arrIntSlice(s.arena)
						} else {
							vals = t.arrValSlice(s.arena)
						}
					}
				}
			}
			goto finishConcat
		}
	}

generalLoop:
	if cur <= j {
		if err = cm.box.ensureSlot(s); err != nil {
			goto failConcat
		}
	}
	for k := cur; k <= j; k++ {
		cm.extraVal = NilValue()
		var v Value
		v, err = s.tableGetInt(tab, k)
		if err != nil {
			goto failConcat
		}
		tab = s.nativeArgSlot(0, tab)
		if v.IsString() {
			cm.extraVal = v
			out, err = cm.appendStr(out, s.strVal(v))
			if err != nil {
				goto failConcat
			}
		} else if v.IsNumber() {
			var (
				raw   string
				nv    Value
				gcRan bool
			)
			raw, nv, gcRan, err = s.coerceValStringRooted(v, cm.sepVal)
			if err != nil {
				goto failConcat
			}
			if gcRan {
				tab = s.nativeArgSlot(0, tab)
			}
			cm.extraVal = nv
			out, err = cm.appendStr(out, raw)
			if err != nil {
				goto failConcat
			}
		} else {
			err = fmt.Errorf("invalid value (%s) at index %d in table for 'concat'", v.TypeName(), k)
			goto failConcat
		}
		cm.extraVal = NilValue()
		if k < j && sep != "" {
			out, err = cm.appendStr(out, sep)
			if err != nil {
				goto failConcat
			}
		}
		if cm.gcRan {
			cm.gcRan = false
			tab = s.nativeArgSlot(0, tab)
		}
		if k == math.MaxInt64 {
			break
		}
	}

finishConcat:
	{
		cm.box.temp.release(s)
		var outStr string
		if len(out) > 0 {
			outStr = unsafe.String(unsafe.SliceData(out), len(out))
		}
		var ls *LuaString
		if len(outStr) <= maxShortStringLen {
			s.armGCCheck()
			var h uint32
			if ls, h = s.intern.findShort(outStr, true); ls == nil {
				ls, err = s.intern.internMiss(nil, outStr, h)
			}
		} else {
			ls, err = s.Intern(outStr)
		}
		cm.box.freeResBuf(s)
		if err != nil {
			cm.box.release(s)
			return NilValue(), err
		}
		return cm.box.pushResult(s, StringValue(ls))
	}

failConcat:
	return NilValue(), cm.box.fail(s, err)
}

func nativeTableMove(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.typeArgErr(1, "table.move", "table", NilValue(), false)
	}
	src := args[0]
	checkMoveInt := func(argIdx int) (int64, error) {
		if argIdx >= len(args) {
			return 0, fmt.Errorf("bad argument #%d to 'move' (number expected, got no value)", argIdx+1)
		}
		number := s.coerceNumber(args[argIdx])
		v, ok := number.ToInt()
		if !ok {
			if number.IsFloat() {
				return 0, fmt.Errorf("bad argument #%d to 'move' (number has no integer representation)", argIdx+1)
			}
			return 0, fmt.Errorf("bad argument #%d to 'move' (number expected, got %s)", argIdx+1, s.objTypeName(args[argIdx]))
		}
		return v, nil
	}
	f, err := checkMoveInt(1)
	if err != nil {
		return nil, err
	}
	e, err := checkMoveInt(2)
	if err != nil {
		return nil, err
	}
	tpos, err := checkMoveInt(3)
	if err != nil {
		return nil, err
	}
	dst := src
	dstArg := 1
	if len(args) >= 5 && !args[4].IsNil() {
		dst = args[4]
		dstArg = 5
	}
	if err := s.checkTab(src, tabR, 1, "table.move"); err != nil {
		return nil, err
	}
	if err := s.checkTab(dst, tabW, dstArg, "table.move"); err != nil {
		return nil, err
	}
	if e >= f {
		if f <= 0 && e >= math.MaxInt64+f {
			return nil, fmt.Errorf("bad argument #3 to 'move' (too many elements to move)")
		}
		n := e - f + 1
		if tpos > math.MaxInt64-n+1 {
			return nil, fmt.Errorf("bad argument #4 to 'move' (destination wrap around)")
		}
		rawFast := src.IsTable() && !s.asTable(src).hasMeta() && dst.IsTable() && !s.asTable(dst).hasMeta()
		reverse := false
		if tpos > f && tpos <= e {
			eq, err := s.equalValues(src, dst)
			if err != nil {
				return nil, err
			}
			reverse = eq
		}
		var rootSlot int
		var savedTop int
		var th *Thread
		okRet := false
		if !rawFast {
			th = s.cur()
			savedTop = th.top
			rootSlot = s.luaFrameTop(th)
			if err := th.ensureStack(s, rootSlot+2); err != nil {
				return nil, err
			}
			defer func() {
				if okRet {
					th.stackSlice(s.arena)[rootSlot] = NilValue()
					th.top = savedTop
				}
			}()
		}
		if reverse {
			for i := n - 1; i >= 0; i-- {
				if rawFast {
					s.asTable(dst).RawSetInt(s, tpos+i, s.asTable(src).RawGetInt(s, f+i))
					if err := s.ConsumeMemErr(); err != nil {
						return nil, err
					}
				} else {
					v, err := s.tableGetInt(src, f+i)
					if err != nil {
						return nil, err
					}
					th.stackSlice(s.arena)[rootSlot] = v
					th.top = rootSlot + 1
					if err := s.tableSetInt(dst, tpos+i, v); err != nil {
						return nil, err
					}
				}
			}
		} else {
			for i := int64(0); i < n; i++ {
				if rawFast {
					s.asTable(dst).RawSetInt(s, tpos+i, s.asTable(src).RawGetInt(s, f+i))
					if err := s.ConsumeMemErr(); err != nil {
						return nil, err
					}
				} else {
					v, err := s.tableGetInt(src, f+i)
					if err != nil {
						return nil, err
					}
					th.stackSlice(s.arena)[rootSlot] = v
					th.top = rootSlot + 1
					if err := s.tableSetInt(dst, tpos+i, v); err != nil {
						return nil, err
					}
				}
			}
		}
		okRet = true
	}
	return []Value{dst}, nil
}

func nativeTablePack(s *State, args []Value) ([]Value, error) {
	t, err := s.NewTable(len(args), 1)
	if err != nil {
		return nil, err
	}
	for i, a := range args {
		t.RawSetInt(s, int64(i+1), a)
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
	}
	if err := s.rawSetStrVal(t, "n", IntValue(int64(len(args)))); err != nil {
		return nil, err
	}
	return []Value{TableValue(t)}, nil
}

func nativeTableUnpack(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.typeArgErr(1, "table.unpack", "table", NilValue(), false)
	}
	rawFast := args[0].IsTable() && !s.asTable(args[0]).hasMeta()
	var defaultLen int64
	if !rawFast {
		if err := s.checkTab(args[0], tabR|tabL, 1, "table.unpack"); err != nil {
			return nil, err
		}
		var err error
		defaultLen, err = s.tableLen(args[0])
		if err != nil {
			return nil, err
		}
	}
	i := int64(1)
	if len(args) >= 2 && !args[1].IsNil() {
		var ok bool

		i, ok = s.CoerceInt(args[1])
		if !ok {
			return nil, fmt.Errorf("bad argument #2 to 'unpack' (number expected)")
		}
	}
	var j int64
	if len(args) >= 3 && !args[2].IsNil() {
		var ok bool

		j, ok = s.CoerceInt(args[2])
		if !ok {
			return nil, fmt.Errorf("bad argument #3 to 'unpack' (number expected)")
		}
	} else if rawFast {
		j = s.asTable(args[0]).Len(s)
	} else {
		j = defaultLen
	}
	if i > j {
		return nil, nil
	}
	// Check unsigned range to guard against MaxInt64 - MinInt64 overflow, then verify
	// against the active thread's remaining stack space (third_party/lua/ltablib.c:213-216).
	un := uint64(j) - uint64(i)
	if un >= math.MaxInt32 || !s.cur().checkStack(int(un+1)) {
		return nil, fmt.Errorf("too many results to unpack")
	}
	n := int(un) + 1
	if s.memLimit > 0 {
		if err := s.checkMem(int64(n) * 16); err != nil {
			return nil, err
		}
	}
	if rawFast {
		out := make([]Value, n)
		t := s.asTable(args[0])
		for k := 0; k < n; k++ {
			out[k] = t.RawGetInt(s, i+int64(k))
		}
		return out, nil
	}
	// Root accumulated results on the active thread stack across __index calls so GC
	// cannot prematurely finalize or clear values already unpacked in earlier iterations.
	th := s.cur()
	savedTop := th.top
	baseTop := s.luaFrameTop(th)
	if err := th.ensureStack(s, baseTop+n+16); err != nil {
		return nil, err
	}
	written := 0
	okRet := false
	defer func() {
		if okRet {
			if written > 0 {
				fillNil(th.stackSlice(s.arena)[baseTop : baseTop+written])
			}
			th.top = savedTop
		}
	}()
	for k := 0; k < n; k++ {
		th.top = baseTop + k
		v, err := s.tableGetInt(args[0], i+int64(k))
		if err != nil {
			return nil, err
		}
		th.stackSlice(s.arena)[baseTop+k] = v
		written = k + 1
		th.top = baseTop + written
	}
	out := make([]Value, n)
	copy(out, th.stackSlice(s.arena)[baseTop:baseTop+n])
	okRet = true
	return out, nil
}

// tableSorter executes PUC-Rio Lua 5.5 ltablib.c:auxsort / partition directly on the
// active table.sort frame stack with zero closure allocations, refreshing its cached
// stack slice only if a callback reallocates Thread.stack.
type tableSorter struct {
	s        *State
	th       *Thread
	st       []Value
	stackGen uint32
	tblSlot  int
	compSlot int
	pivotRng uint32
}

func (sr *tableSorter) refresh() {
	if sr.th.stackGen != sr.stackGen {
		sr.st = sr.th.stackSlice(sr.s.arena)
		sr.stackGen = sr.th.stackGen
	}
}

func (sr *tableSorter) pushGet(idx int) error {
	top := sr.th.top
	tbl := sr.st[sr.tblSlot]
	if tbl.IsTable() {
		t := sr.s.asTable(tbl)
		if !t.hasMeta() && idx >= 1 && idx <= int(t.arrLen) {
			if v := t.arrAt(sr.s.arena, idx-1); !v.IsNil() {
				sr.st[top] = v
				sr.th.top = top + 1
				return nil
			}
		}
	}
	v, err := sr.s.tableGetInt(tbl, int64(idx))
	if err != nil {
		return err
	}
	sr.refresh()
	sr.st[top] = v
	sr.th.top = top + 1
	return nil
}

func (sr *tableSorter) popSet(idx int) error {
	top := sr.th.top
	tbl := sr.st[sr.tblSlot]
	val := sr.st[top-1]
	if tbl.IsTable() {
		t := sr.s.asTable(tbl)
		if !t.hasMeta() && idx >= 1 && idx <= int(t.arrLen) && !val.IsNil() {
			if t.arrKind == arrGeneric {
				if t.isProto() {
					sr.s.onProtoMutate(t)
				}
				t.arrValSlice(sr.s.arena)[idx-1] = val
				sr.s.barrierTableVal(t, val)
				sr.th.top = top - 1
				return nil
			}
			if t.arrKind == arrInt && val.IsInt() {
				if t.isProto() {
					sr.s.onProtoMutate(t)
				}
				t.arrIntSlice(sr.s.arena)[idx-1] = val.Int()
				sr.th.top = top - 1
				return nil
			}
		}
	}
	if err := sr.s.tableSetInt(tbl, int64(idx), val); err != nil {
		return err
	}
	sr.refresh()
	sr.th.top = top - 1
	return nil
}

func (sr *tableSorter) set2(i, j int) error {
	if err := sr.popSet(i); err != nil {
		return err
	}
	return sr.popSet(j)
}

func (sr *tableSorter) sortComp(relA, relB int) (bool, error) {
	top := sr.th.top
	a := sr.st[top+relA]
	b := sr.st[top+relB]
	cfn := sr.st[sr.compSlot]
	if cfn.IsNil() {
		if a.IsString() && b.IsString() {
			return sr.s.strVal(a) < sr.s.strVal(b), nil
		}
		if a.IsInt() && b.IsInt() {
			return a.Int() < b.Int(), nil
		}
		lt, err := sr.s.lessThan(a, b)
		sr.refresh()
		return lt, err
	}
	res, err := sr.s.call2Unprotected(sr.th, cfn, a, b)
	sr.refresh()
	if err != nil {
		return false, err
	}
	return !res.IsFalsy(), nil
}

func (sr *tableSorter) randomizePivot() uint32 {
	sr.pivotRng ^= sr.pivotRng << 13
	sr.pivotRng ^= sr.pivotRng >> 17
	sr.pivotRng ^= sr.pivotRng << 5
	if sr.pivotRng == 0 {
		sr.pivotRng = 0x243f6a88
	}
	return sr.pivotRng
}

func chooseSortPivot(lo, up int, rnd uint32) int {
	r4 := uint32(up-lo) / 4
	return int((rnd^uint32(lo)^uint32(up))%(r4*2) + uint32(lo) + r4)
}

func (sr *tableSorter) partition(lo, up int) (int, error) {
	i, j := lo, up-1
	for {
		for {
			i++
			if err := sr.pushGet(i); err != nil {
				return 0, err
			}
			lt, err := sr.sortComp(-1, -2)
			if err != nil {
				return 0, err
			}
			if !lt {
				break
			}
			if i == up-1 {
				return 0, fmt.Errorf("invalid order function for sorting")
			}
			sr.th.top--
		}
		for {
			j--
			if err := sr.pushGet(j); err != nil {
				return 0, err
			}
			lt, err := sr.sortComp(-3, -1)
			if err != nil {
				return 0, err
			}
			if !lt {
				break
			}
			if j < i {
				return 0, fmt.Errorf("invalid order function for sorting")
			}
			sr.th.top--
		}
		if j < i {
			sr.th.top--
			if err := sr.set2(up-1, i); err != nil {
				return 0, err
			}
			return i, nil
		}
		if err := sr.set2(i, j); err != nil {
			return 0, err
		}
	}
}

func (sr *tableSorter) auxSort(lo, up int, rnd uint32) error {
	const ranLimit = 100
	for lo < up {
		if err := sr.pushGet(lo); err != nil {
			return err
		}
		if err := sr.pushGet(up); err != nil {
			return err
		}
		lt, err := sr.sortComp(-1, -2)
		if err != nil {
			return err
		}
		if lt {
			if err := sr.set2(lo, up); err != nil {
				return err
			}
		} else {
			sr.th.top -= 2
		}
		if up-lo == 1 {
			return nil
		}
		var p int
		if up-lo < ranLimit || rnd == 0 {
			p = lo + (up-lo)/2
		} else {
			p = chooseSortPivot(lo, up, rnd)
		}
		if err := sr.pushGet(p); err != nil {
			return err
		}
		if err := sr.pushGet(lo); err != nil {
			return err
		}
		lt, err = sr.sortComp(-2, -1)
		if err != nil {
			return err
		}
		if lt {
			if err := sr.set2(p, lo); err != nil {
				return err
			}
		} else {
			sr.th.top--
			if err := sr.pushGet(up); err != nil {
				return err
			}
			lt, err = sr.sortComp(-1, -2)
			if err != nil {
				return err
			}
			if lt {
				if err := sr.set2(p, up); err != nil {
					return err
				}
			} else {
				sr.th.top -= 2
			}
		}
		if up-lo == 2 {
			return nil
		}
		// Match ltablib.c:375-378: geti(p), pushvalue(-1) (duplicate Pivot), geti(up-1), set2(p, up-1).
		if err := sr.pushGet(p); err != nil {
			return err
		}
		top := sr.th.top
		sr.st[top] = sr.st[top-1]
		sr.th.top = top + 1
		if err := sr.pushGet(up - 1); err != nil {
			return err
		}
		if err := sr.set2(p, up-1); err != nil {
			return err
		}
		p, err = sr.partition(lo, up)
		if err != nil {
			return err
		}
		var nSmall int
		if p-lo < up-p {
			if err := sr.auxSort(lo, p-1, rnd); err != nil {
				return err
			}
			nSmall = p - lo
			lo = p + 1
		} else {
			if err := sr.auxSort(p+1, up, rnd); err != nil {
				return err
			}
			nSmall = up - p
			up = p - 1
		}
		if (up-lo)/128 > nSmall {
			rnd = sr.randomizePivot()
		}
	}
	return nil
}

func nativeTableSort(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.typeArgErr(1, "table.sort", "table", NilValue(), false)
	}
	if err := s.checkTab(args[0], tabRW|tabL, 1, "table.sort"); err != nil {
		return nil, err
	}
	var n64 int64
	if args[0].IsTable() && !s.asTable(args[0]).hasMeta() {
		t := s.asTable(args[0])
		n64 = t.Len(s)
		if n64 <= 1 {
			return nil, nil
		}
		if n64 >= math.MaxInt32 {
			return nil, s.badArgErr(1, "table.sort", "array too big")
		}
		// Fast path: homogeneous int64/float64 array without custom comparator!
		thFast := s.cur()
		hasComp := len(args) >= 2 && !args[1].IsNil()
		if OptimizeEnabled && !hasComp && (thFast.hookMask&HookMaskRet == 0 || thFast.inHook || thFast.suppressHook) {
			if t.arrKind == arrInt && int64(t.arrLen) == n64 {
				slices.Sort(t.arrIntSlice(s.arena))
				return nil, nil
			}
			if t.arrKind == arrFloat && int64(t.arrLen) == n64 {
				// Fall back to auxsort when NaN is present so Lua 5.5 comparison semantics match PUC-Rio C Lua.
				fs := t.arrFloatSlice(s.arena)
				hasNaN := false
				for _, fv := range fs {
					if math.IsNaN(fv) {
						hasNaN = true
						break
					}
				}
				if !hasNaN {
					slices.Sort(fs)
					return nil, nil
				}
			}
		}
	} else {
		var err error
		n64, err = s.tableLen(args[0])
		if err != nil {
			return nil, err
		}
		if n64 >= math.MaxInt32 {
			return nil, s.badArgErr(1, "table.sort", "array too big")
		}
		if n64 <= 1 {
			return nil, nil
		}
	}
	n := int(n64)
	// Match PUC-Rio ltablib.c:397-407: inspect live slot 2 AFTER aux_getn (in case __len
	// mutated arg 2 via debug.setlocal or reallocated the stack), then lua_settop(L, 2).
	th := s.cur()
	cf := &th.framesSlice(s.arena)[th.nframe-1]
	tblSlot := cf.base
	compSlot := cf.base + 1
	baseTop := cf.base + 2
	if th.top > compSlot {
		if comp := th.stackSlice(s.arena)[compSlot]; !comp.IsNil() && !comp.IsFunction() {
			return nil, s.typeArgErr(2, "table.sort", "function", comp, true)
		}
	}
	if err := th.ensureStack(s, baseTop+3+16); err != nil {
		return nil, err
	}
	st := th.stackSlice(s.arena)
	if th.top <= compSlot {
		st[compSlot] = NilValue()
	} else if th.top > baseTop {
		fillNil(st[baseTop:min(th.top, len(st))])
	}
	th.top = baseTop
	th.noteStack(baseTop + 3)

	sr := tableSorter{
		s:        s,
		th:       th,
		st:       st,
		stackGen: th.stackGen,
		tblSlot:  tblSlot,
		compSlot: compSlot,
		pivotRng: s.intern.seed ^ 0x9e3779b9,
	}
	if err := sr.auxSort(1, n, 0); err != nil {
		return nil, err
	}
	// Clear the 3 reusable sort operand slots once on clean exit (matching lua_pop(L, k)
	// semantics during the sort without per-pop zeroing overhead).
	sr.refresh()
	fillNil(sr.st[baseTop : baseTop+3])
	th.top = baseTop
	return nil, nil
}

// --- string ---

func nativeStringLen(s *State, args []Value) ([]Value, error) {
	str, err := s.checkStringArg(args, 0, "len")
	if err != nil {
		return nil, err
	}
	return []Value{IntValue(int64(len(str)))}, nil
}

func nativeStringByte(s *State, args []Value) ([]Value, error) {
	str, err := s.checkStringArg(args, 0, "byte")
	if err != nil {
		return nil, err
	}
	n := int64(len(str))
	rawI, err := s.optIntArg(args, 1, 1, "byte")
	if err != nil {
		return nil, err
	}
	i := rawI
	if i < 0 {
		i = n + i + 1
	}
	j, err := s.optIntArg(args, 2, rawI, "byte")
	if err != nil {
		return nil, err
	}
	if j < 0 {
		j = n + j + 1
	}
	if i < 1 {
		i = 1
	}
	if j > n {
		j = n
	}
	if i > j {
		return nil, nil
	}
	count := j - i + 1
	if err := s.cur().checkStackErr(count, "string slice too long"); err != nil {
		return nil, err
	}
	if s.memLimit > 0 {
		if err := s.checkMem(count * 16); err != nil {
			return nil, err
		}
	}
	out := make([]Value, count)
	for k := i; k <= j; k++ {
		out[k-i] = IntValue(int64(str[k-1]))
	}
	return out, nil
}

func nativeStringChar(s *State, args []Value) (Value, error) {
	var box luaBufBox
	boxBuf, err := box.initSize(s, int64(len(args)), NilValue(), NilValue())
	if err != nil {
		return NilValue(), box.fail(s, err)
	}
	var stackBuf [64]byte
	var buf []byte
	if boxBuf != nil {
		buf = boxBuf[:len(args)]
	} else if len(args) <= len(stackBuf) {
		buf = stackBuf[:len(args)]
	} else {
		buf = make([]byte, len(args))
	}
	for i, a := range args {
		if box.gcRan {
			a = s.nativeArgSlot(i, a)
		}
		var v int64
		if a.IsInt() {
			v = a.Int()
		} else {
			number := s.coerceNumber(a)
			var ok bool
			v, ok = number.ToInt()
			if !ok {
				if number.IsFloat() {
					return NilValue(), box.fail(s, fmt.Errorf("bad argument #%d to 'char' (number has no integer representation)", i+1))
				}
				return NilValue(), box.fail(s, fmt.Errorf("bad argument #%d to 'char' (number expected, got %s)", i+1, s.objTypeName(a)))
			}
		}
		if v < 0 || v > 255 {
			return NilValue(), box.fail(s, fmt.Errorf("bad argument #%d to 'char' (value out of range)", i+1))
		}
		buf[i] = byte(v)
	}
	return box.finishBytes(s, buf)
}

// checkIntArg mirrors lauxlib.c:440-455 (luaL_checkinteger / interror): reads the live
// argument slot idx (0-based), distinguishes non-integer numbers from non-numbers, and
// delegates to badArgErr / typeArgErr.
func (s *State) checkIntArg(args []Value, idx int, fnName string) (int64, error) {
	if idx >= len(args) {
		return 0, s.typeArgErr(idx+1, fnName, "number", NilValue(), false)
	}
	return s.checkIntVal(s.nativeArgSlot(idx, args[idx]), idx+1, fnName)
}

// optIntArg mirrors lauxlib.c:458-461 (luaL_optinteger): reads the live argument slot idx
// (0-based) before checking for nil so debug.setlocal mutations during prior coercions or GC
// take effect, returning def when absent or nil.
func (s *State) optIntArg(args []Value, idx int, def int64, fnName string) (int64, error) {
	if idx >= len(args) {
		return def, nil
	}
	v := s.nativeArgSlot(idx, args[idx])
	if v.IsNil() {
		return def, nil
	}
	return s.checkIntVal(v, idx+1, fnName)
}

func (s *State) checkIntVal(v Value, argNum int, fnName string) (int64, error) {
	if v.IsInt() {
		return v.Int(), nil
	}
	number := s.coerceNumber(v)
	iv, ok := number.ToInt()
	if !ok {
		if number.IsFloat() {
			return 0, s.badArgErr(argNum, fnName, "number has no integer representation")
		}
		return 0, s.typeArgErr(argNum, fnName, "number", v, true)
	}
	return iv, nil
}

// typeArgErr mirrors Lua 5.5 lauxlib.c:197-208 (luaL_typeerror): looks up mt.__name
// (leaving any non-nil metafield on the active native frame per luaL_getmetafield),
// pushes the "<expected> expected, got <actual>" detail slot, and delegates to argErr.
func (s *State) typeArgErr(argNum int, globalName, expected string, v Value, hasArg bool) error {
	typeArg := "no value"
	metaVal := NilValue()
	if hasArg {
		var err error
		typeArg, metaVal, err = s.objTypeNameVal(v)
		if err != nil {
			return err
		}
	}
	return s.argErr(argNum, globalName, expected+" expected, got "+typeArg, metaVal, true)
}

// badArgErr mirrors Lua 5.5 lauxlib.c:171-194 (luaL_argerror): resolves the callee name
// from the live top frame (handling extra __call arguments and colon method self
// adjustments), falling back to registry._LOADED/_G lookup or "?" when unbound, and
// pushes the active error slots onto the native frame.
func (s *State) badArgErr(argNum int, globalName, detail string) error {
	return s.argErr(argNum, globalName, detail, NilValue(), false)
}

type nativeArgErr struct {
	metaVal    Value
	detailSlot string
	lookupSlot string
	msg        string
	hasDetail  bool
	hasLookup  bool
}

func (s *State) argErr(argNum int, globalName, detail string, metaVal Value, hasDetail bool) error {
	name := globalName
	hasName := false
	argword := "argument"
	errData := nativeArgErr{
		metaVal:    metaVal,
		detailSlot: detail,
		hasDetail:  hasDetail,
	}
	isNativeTop := false
	th := s.cur()
	if th != nil && th.nframe > 0 {
		frames := th.framesSlice(s.arena)
		idx := th.nframe - 1
		cf := &frames[idx]
		isNativeTop = cf.kind != frameLua
		extra := int(cf.extraArgs)
		n, nw := s.funcNameFromCall(th, idx)
		if nw != "" {
			name = cStringPrefix(n)
			hasName = true
		} else if cf.kind != frameLua {
			if gn, ok := s.findGlobalFuncName(cf.nativeFn); ok {
				name = cStringPrefix(gn)
				hasName = true
				errData.lookupSlot = gn
				errData.hasLookup = true
			} else {
				name = "?"
				hasName = true
			}
		}
		if argNum <= extra {
			argword = "extra argument"
		} else {
			argNum -= extra
			if nw == "method" {
				argNum--
				if argNum == 0 {
					errData.msg = fmt.Sprintf("calling '%s' on bad self (%s)", name, detail)
					if !isNativeTop {
						return fmt.Errorf("%s", errData.msg)
					}
					return s.pushNativeArgErr(th, errData)
				}
			}
		}
	}
	if !hasName && name == "" {
		name = "?"
	}
	errData.msg = fmt.Sprintf("bad %s #%d to '%s' (%s)", argword, argNum, name, detail)
	if !isNativeTop || th == nil {
		return fmt.Errorf("%s", errData.msg)
	}
	return s.pushNativeArgErr(th, errData)
}

func (s *State) pushNativeArgErr(th *Thread, d nativeArgErr) error {
	where := s.errorWhere(1)
	fullMsg := d.msg
	if where != "" {
		var jerr error
		fullMsg, jerr = s.joinStrings(where, d.msg)
		if jerr != nil {
			return jerr
		}
	}
	extraSlots := 1
	if !d.metaVal.IsNil() {
		extraSlots++
	}
	if d.hasDetail {
		extraSlots++
	}
	if d.hasLookup {
		extraSlots++
	}
	if err := s.ensureStackWithRoots(th, th.top+extraSlots+4, d.metaVal, nil); err != nil {
		return err
	}
	if !d.metaVal.IsNil() {
		th.stackSlice(s.arena)[th.top] = d.metaVal
		th.top++
	}
	if d.hasDetail {
		ls, err := s.InternKey(d.detailSlot)
		if err != nil {
			return err
		}
		th.stackSlice(s.arena)[th.top] = StringValue(ls)
		th.top++
	}
	if d.hasLookup {
		ls, err := s.InternKey(d.lookupSlot)
		if err != nil {
			return err
		}
		th.stackSlice(s.arena)[th.top] = StringValue(ls)
		th.top++
	}
	ls, err := s.InternKey(fullMsg)
	if err != nil {
		return err
	}
	errVal := StringValue(ls)
	th.stackSlice(s.arena)[th.top] = errVal
	th.top++
	th.noteStack(th.top)
	if gerr := s.gcCheckAtCur(); gerr != nil {
		return gerr
	}
	return &LuaError{Val: errVal, onStack: true}
}

func nativeStringSub(s *State, args []Value) ([]Value, error) {
	origShort := len(args) > 0 && args[0].IsString() && s.asString(args[0]).IsShort()
	str, err := s.checkStringArg(args, 0, "sub")
	if err != nil {
		return nil, err
	}
	n := int64(len(str))
	i, err := s.checkIntArg(args, 1, "sub")
	if err != nil {
		return nil, err
	}
	if i < 0 {
		i = n + i + 1
	}
	j, err := s.optIntArg(args, 2, -1, "sub")
	if err != nil {
		return nil, err
	}
	if j < 0 {
		j = n + j + 1
	}
	if i < 1 {
		i = 1
	}
	if j > n {
		j = n
	}
	if i > j {
		str10, err := s.Intern("")
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(str10)}, nil
	}
	sub := str[i-1 : j]
	// Match lstrlib.c:85-94 (lua_pushlstring): interned short strings can return
	// themselves directly; external and long strings allocate a normal Lua string
	// so external backing detaches and MemoryLimit / MemoryResource apply.
	if len(sub) == len(str) && origShort {
		s.armGCCheck()
		return []Value{args[0]}, nil
	}
	ls, err := s.Intern(sub)
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

func nativeStringRep(s *State, args []Value) (Value, error) {
	strRes, err := s.firstStringArg(args, "rep")
	if err != nil {
		return NilValue(), err
	}
	var n int64
	if !strRes.gcRan && len(args) >= 2 && args[1].IsInt() {
		n = args[1].Int()
	} else {
		n, err = s.checkIntArg(args, 1, "rep")
		if err != nil {
			return NilValue(), err
		}
	}
	var sepRes strArg
	if len(args) >= 3 {
		sepRes, err = s.optStringArg(args, 2, "", "rep", strRes.gcRan, strRes.val, NilValue())
		if err != nil {
			return NilValue(), err
		}
	}
	str := strRes.str
	sep := sepRes.str
	l := int64(len(str))
	ls := int64(len(sep))
	// Match lstrlib.c:143-145: push literal "" directly (without luaL_Buffer) when
	// n <= 0 or both input and separator are empty.
	if n <= 0 || (l == 0 && ls == 0) {
		str11, err := s.Intern("")
		if err != nil {
			return NilValue(), err
		}
		return StringValue(str11), nil
	}
	const maxRepSize = int64(maxLuaStringLen)
	// Check both products before evaluating them, then check their sum by
	// subtraction. maxRepSize also leaves room for the Lua string header
	// and arena alignment, so the complete allocation fits in an int.
	// This is a representation bound, not a memory quota or a promise that
	// Go can allocate the result. MemoryLimit is checked separately; Go
	// allocation-size panics and fatal OOM are not translated here.
	if n > maxRepSize || (l > 0 && n > maxRepSize/l) || (ls > 0 && n-1 > maxRepSize/ls) || n*l > maxRepSize-(n-1)*ls {
		return NilValue(), fmt.Errorf("resulting string too large")
	}
	totalBytes := n*l + (n-1)*ls
	// Match lstrlib.c:150-161 (luaL_buffinitsize + luaL_pushresultsize): expand the
	// buffer box (running pending GC before accounting totalBytes) before building out.
	var box luaBufBox
	boxBuf, err := box.initSize(s, totalBytes, strRes.val, sepRes.val)
	if err != nil {
		box.release(s)
		return NilValue(), err
	}
	var stackBuf [64]byte
	var buf []byte
	if totalBytes > 0 {
		nBytes := int(totalBytes)
		if boxBuf != nil {
			buf = boxBuf[:nBytes]
		} else if nBytes <= len(stackBuf) {
			buf = stackBuf[:nBytes]
		} else {
			buf = make([]byte, nBytes)
		}
		if sep == "" {
			written := copy(buf, str)
			for written < nBytes {
				written += copy(buf[written:], buf[:written])
			}
		} else {
			pos := copy(buf, str)
			for i := int64(1); i < n; i++ {
				pos += copy(buf[pos:], sep)
				pos += copy(buf[pos:], str)
			}
		}
	}
	return box.finishBytes(s, buf)
}

func nativeStringReverse(s *State, args []Value) (Value, error) {
	strRes, err := s.firstStringArg(args, "reverse")
	if err != nil {
		return NilValue(), err
	}
	str := strRes.str
	var box luaBufBox
	boxBuf, err := box.initSize(s, int64(len(str)), strRes.val, NilValue())
	if err != nil {
		box.release(s)
		return NilValue(), err
	}
	var stackBuf [64]byte
	var b []byte
	if boxBuf != nil {
		b = boxBuf[:len(str)]
	} else if len(str) <= len(stackBuf) {
		b = stackBuf[:len(str)]
	} else {
		b = make([]byte, len(str))
	}
	for i, j := 0, len(str)-1; i < len(str); i, j = i+1, j-1 {
		b[i] = str[j]
	}
	return box.finishBytes(s, b)
}

func nativeStringLower(s *State, args []Value) (Value, error) {
	// ASCII-only tolower matching C locale (Lua 5.5 default locale)
	strRes, err := s.firstStringArg(args, "lower")
	if err != nil {
		return NilValue(), err
	}
	str := strRes.str
	var box luaBufBox
	boxBuf, err := box.initSize(s, int64(len(str)), strRes.val, NilValue())
	if err != nil {
		box.release(s)
		return NilValue(), err
	}
	var stackBuf [64]byte
	var b []byte
	if boxBuf != nil {
		b = boxBuf[:len(str)]
	} else if len(str) <= len(stackBuf) {
		b = stackBuf[:len(str)]
	} else {
		b = make([]byte, len(str))
	}
	for i := range len(str) {
		c := str[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b[i] = c
	}
	return box.finishBytes(s, b)
}

func nativeStringUpper(s *State, args []Value) (Value, error) {
	strRes, err := s.firstStringArg(args, "upper")
	if err != nil {
		return NilValue(), err
	}
	str := strRes.str
	var box luaBufBox
	boxBuf, err := box.initSize(s, int64(len(str)), strRes.val, NilValue())
	if err != nil {
		box.release(s)
		return NilValue(), err
	}
	var stackBuf [64]byte
	var b []byte
	if boxBuf != nil {
		b = boxBuf[:len(str)]
	} else if len(str) <= len(stackBuf) {
		b = stackBuf[:len(str)]
	} else {
		b = make([]byte, len(str))
	}
	for i := range len(str) {
		c := str[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		b[i] = c
	}
	return box.finishBytes(s, b)
}

func nativeOSClock(s *State, _ []Value) ([]Value, error) {
	if cpu, ok := processCPUTime(); ok {
		return []Value{FloatValue(cpu)}, nil
	}
	elapsed := max(time.Since(processStartTime).Nanoseconds()-s.startMonoNs, 0)
	return []Value{FloatValue(float64(elapsed) / float64(time.Second))}, nil
}
