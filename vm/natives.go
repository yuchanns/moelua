package vm

import (
	"cmp"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/yuchanns/moelua/internal/luastdlib"
)

func (s *State) registerFunc(tbl *Table, name string, intr uint8, fn func(*State, []Value) ([]Value, error)) *NativeFunc {
	if s.memExceeded {
		return nil
	}
	val := s.allocStaticNative(&NativeFunc{Name: name, Fn: fn, Intrinsic: intr})
	tbl.RawSetStr(s, s.intern.Intern(name), val)
	return s.asNative(val)
}

func (s *State) initStdlib() {
	s.OpenLibs(LibAll)
}

// initStringArithMetamethods installs Lua 5.4/5.5 string-to-number arithmetic metamethods
// on the string metatable (stateless so they are safe in the frozen stdlib template).
func (s *State) initStringArithMetamethods(mt *Table) {
	strToNum := func(st *State, v Value) (Value, bool, error) {
		if v.IsNumber() {
			return v, true, nil
		}
		if !v.IsString() {
			return NilValue(), false, nil
		}
		res, err := nativeToNumber(st, []Value{v})
		if err != nil {
			return NilValue(), false, err
		}
		if len(res) == 0 || res[0].IsNil() {
			return NilValue(), false, nil
		}
		return res[0], true, nil
	}
	binArith := func(tm TM, op string, iop func(int64, int64) (int64, error), fop func(float64, float64) float64, floatOnly bool) func(*State, []Value) ([]Value, error) {
		return func(st *State, args []Value) ([]Value, error) {
			a0, a1 := NilValue(), NilValue()
			if len(args) >= 1 {
				a0 = args[0]
			}
			if len(args) >= 2 {
				a1 = args[1]
			}
			n1, ok1, err1 := strToNum(st, a0)
			if err1 != nil {
				return nil, err1
			}
			n2, ok2, err2 := strToNum(st, a1)
			if err2 != nil {
				return nil, err2
			}
			if !ok1 || !ok2 {
				// Per Lua 5.5 lstrlib.c:trymt — if the 2nd operand is NOT a string and has the
				// metamethod, call it and clamp to 1 return value (lua_call(L, 2, 1)).
				if !a1.IsString() {
					if other := st.getTMByObj(a1, tm); !other.IsNil() {
						res, err := st.Call(other, a0, a1)
						if err != nil {
							return nil, err
						}
						if len(res) == 0 {
							return []Value{NilValue()}, nil
						}
						return res[:1], nil
					}
				}
				return nil, fmt.Errorf("attempt to %s a '%s' with a '%s'", op, a0.TypeName(), a1.TypeName())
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
	s.registerFunc(mt, "__add", intrNone, binArith(TMAdd, "add", func(a, b int64) (int64, error) { return a + b, nil }, func(a, b float64) float64 { return a + b }, false))
	s.registerFunc(mt, "__sub", intrNone, binArith(TMSub, "sub", func(a, b int64) (int64, error) { return a - b, nil }, func(a, b float64) float64 { return a - b }, false))
	s.registerFunc(mt, "__mul", intrNone, binArith(TMMul, "mul", func(a, b int64) (int64, error) { return a * b, nil }, func(a, b float64) float64 { return a * b }, false))
	s.registerFunc(mt, "__mod", intrNone, binArith(TMMod, "mod", IntMod, FloatMod, false))
	s.registerFunc(mt, "__pow", intrNone, binArith(TMPow, "pow", nil, math.Pow, true))
	s.registerFunc(mt, "__div", intrNone, binArith(TMDiv, "div", nil, func(a, b float64) float64 { return a / b }, true))
	s.registerFunc(mt, "__idiv", intrNone, binArith(TMIDiv, "idiv", IntDiv, func(a, b float64) float64 { return math.Floor(a / b) }, false))
	s.registerFunc(mt, "__unm", intrNone, func(st *State, args []Value) ([]Value, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("attempt to negate a 'nil' value")
		}
		n, ok, err := strToNum(st, args[0])
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("attempt to negate a '%s' value", args[0].TypeName())
		}
		if n.IsInt() {
			return []Value{IntValue(-n.Int())}, nil
		}
		return []Value{FloatValue(-n.Float())}, nil
	})
}

func nativePrint(s *State, args []Value) ([]Value, error) {
	cancelFn := s.nativeCancelFunc()
	work := 0
	for i, a := range args {
		if i > 0 {
			_, _ = s.out.Write([]byte{'\t'})
		}
		str, err := s.toStringValue(a)
		if err != nil {
			return nil, err
		}
		if err := writeIOStringWithCancel(s.out, str, cancelFn, &work); err != nil {
			return nil, err
		}
	}
	_, _ = s.out.Write([]byte{'\n'})
	return nil, nil
}

func (s *State) toStringValue(v Value) (string, error) {
	if tm := s.getTMByObj(v, TMToString); !tm.IsNil() {
		res, err := s.Call(tm, v)
		if err != nil {
			return "", err
		}
		if len(res) > 0 {
			if res[0].IsString() {
				// Avoid cloning Arena string before checkMem/cancelFn (lauxlib.c:935-940).
				return s.asString(res[0]).Str(), nil
			}
			if res[0].IsNumber() {
				return s.FormatValue(res[0]), nil
			}
		}
		return "", fmt.Errorf("'__tostring' must return a string")
	}
	// Per Lua 5.5 lauxlib.c:luaL_tolstring, numbers, strings, booleans, and nil always
	// format as their primitive representation even if their metatable defines __name.
	if v.IsString() {
		return s.asString(v).Str(), nil
	}
	if v.IsNumber() || v.IsBool() || v.IsNil() {
		return s.FormatValue(v), nil
	}
	if mt := s.getMetatableOf(v); mt != nil {
		if nm := mt.RawGetStr(s, s.intern.Intern("__name")); nm.IsString() {
			if v.IsLightUD() {
				return s.joinStringsWithCancel(s.asString(nm).Str(), ": ", v.formatLightUDAddr())
			}
			return s.joinStringsWithCancel(s.asString(nm).Str(), ": ", fmt.Sprintf("0x%x", s.valueAddr(v)))
		}
	}
	return s.FormatValue(v), nil
}

// checkIntArg mirrors PUC-Rio luaL_checkinteger (lauxlib.c:interror):
// distinguishes "number has no integer representation" from "number expected, got <type>".
func (s *State) checkIntArg(v Value, argNum int, fnName string) (int64, error) {
	n, ok, nonInt, err := s.coerceIntKind(v)
	if err != nil {
		return 0, err
	}
	if !ok {
		if nonInt {
			return 0, fmt.Errorf("bad argument #%d to '%s' (number has no integer representation)", argNum, fnName)
		}
		return 0, fmt.Errorf("bad argument #%d to '%s' (number expected, got %s)", argNum, fnName, s.objTypeName(v))
	}
	return n, nil
}

func nativeAssert(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'assert' (value expected)")
	}
	if args[0].IsFalsy() {
		if len(args) == 1 {
			return nativeError(s, []Value{StringValue(s.intern.Intern("assertion failed!"))})
		}
		return nativeError(s, []Value{args[1]})
	}
	return args, nil
}

func (s *State) errorWhere(level int) string {
	cur := s.cur()
	if level <= 0 || cur == nil {
		return ""
	}
	frames := cur.framesSlice(s.arena)
	target := level - 1
	if cur.nframe > 0 && frames[cur.nframe-1].kind == frameNative {
		target = level
	}
	idx := cur.nframe - 1 - target
	if idx < 0 || idx >= cur.nframe {
		return ""
	}
	cf := &frames[idx]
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
	if len(args) == 0 {
		return nil, &LuaError{Val: NilValue()}
	}
	level := 1
	if len(args) >= 2 && !args[1].IsNil() {
		lv, ok, nonInt, err := s.coerceIntKind(args[1])
		if err != nil {
			return nil, err
		}
		if !ok {
			if nonInt {
				return nil, fmt.Errorf("bad argument #2 to 'error' (number has no integer representation)")
			}
			return nil, fmt.Errorf("bad argument #2 to 'error' (number expected, got %s)", s.objTypeName(args[1]))
		}
		level = int(lv)
	}
	if level > 0 && args[0].IsString() {
		if where := s.errorWhere(level); where != "" {
			msg := s.asString(args[0]).Str()
			joined, err := s.joinStringsWithCancel(where, msg)
			if err != nil {
				return nil, err
			}
			ls, err := s.TryIntern(joined)
			if err != nil {
				return nil, err
			}
			return nil, &LuaError{Val: StringValue(ls)}
		}
	}
	return nil, &LuaError{Val: args[0]}
}

func nativePCall(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'pcall' (value expected)")
	}
	res, errVal, ok, abortErr := s.callProtectedMode(args[0], NilValue(), false, args[1:], false, NilValue())
	if abortErr != nil {
		return nil, abortErr
	}
	if !ok {
		return []Value{FalseValue(), errVal}, nil
	}
	out := make([]Value, 1+len(res))
	out[0] = TrueValue()
	copy(out[1:], res)
	return out, nil
}

func nativeXPCall(s *State, args []Value) ([]Value, error) {
	if len(args) < 2 || !args[1].IsFunction() {
		return nil, fmt.Errorf("bad argument #2 to 'xpcall' (function expected)")
	}
	res, errVal, ok, abortErr := s.callProtectedMode(args[0], args[1], true, args[2:], false, NilValue())
	if abortErr != nil {
		return nil, abortErr
	}
	if !ok {
		return []Value{FalseValue(), errVal}, nil
	}
	out := make([]Value, 1+len(res))
	out[0] = TrueValue()
	copy(out[1:], res)
	return out, nil
}

func nativeType(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'type' (value expected)")
	}
	return []Value{StringValue(s.intern.Intern(args[0].TypeName()))}, nil
}

func nativeToString(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'tostring' (value expected)")
	}
	if tm := s.getTMByObj(args[0], TMToString); !tm.IsNil() {
		res, err := s.Call(tm, args[0])
		if err != nil {
			return nil, err
		}
		if len(res) > 0 {
			if res[0].IsString() {
				// Return the already-interned LuaString directly without cloning or re-interning
				// (matches lauxlib.c:luaL_tolstring and prevents spurious OOM on cached large strings).
				return []Value{res[0]}, nil
			}
			if res[0].IsNumber() {
				ls, err := s.TryIntern(s.FormatValue(res[0]))
				if err != nil {
					return nil, err
				}
				return []Value{StringValue(ls)}, nil
			}
		}
		return nil, fmt.Errorf("'__tostring' must return a string")
	}
	if args[0].IsString() {
		return []Value{args[0]}, nil
	}
	str, err := s.toStringValue(args[0])
	if err != nil {
		return nil, err
	}
	ls, err := s.TryIntern(str)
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
		if v.IsNumber() {
			return []Value{v}, nil
		}
		if !v.IsString() {
			return []Value{NilValue()}, nil
		}
		iv, fv, isInt, ok, err := luastdlib.StrToNumWithCancel(s.asString(v).Str(), s.nativeCancelFunc())
		if err != nil {
			return nil, err
		}
		if !ok {
			return []Value{NilValue()}, nil
		}
		if isInt {
			return []Value{IntValue(iv)}, nil
		}
		return []Value{FloatValue(fv)}, nil
	}
	// Exact Lua 5.5 lbaselib.c:102-105 order:
	// 1) checkinteger(#2), 2) checktype(#1, string), 3) range check 2 <= base <= 36.
	base, ok, nonInt, err := s.coerceIntKind(args[1])
	if err != nil {
		return nil, err
	}
	if !ok {
		if nonInt {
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
	iv, ok, err := luastdlib.StrToIntBaseWithCancel(s.asString(v).Str(), int(base), s.nativeCancelFunc())
	if err != nil {
		return nil, err
	}
	if !ok {
		return []Value{NilValue()}, nil
	}
	return []Value{IntValue(iv)}, nil
}

func nativeSelect(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'select'")
	}
	if args[0].IsString() && strings.HasPrefix(s.asString(args[0]).Str(), "#") {
		return []Value{IntValue(int64(len(args) - 1))}, nil
	}
	idx, ok, err := s.coerceInt(args[0])
	if err != nil {
		return nil, err
	}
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
	if err := s.ensureLookupKeyHash(t, args[1]); err != nil {
		return nil, err
	}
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
	return []Value{args[0]}, nil
}

func nativeRawEqual(s *State, args []Value) ([]Value, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("bad argument to 'rawequal'")
	}
	eq, err := s.rawEqual(args[0], args[1])
	if err != nil {
		return nil, err
	}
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
		return []Value{IntValue(int64(s.asString(args[0]).ByteLen()))}, nil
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
	if mt := t.Metatable(s); mt != nil && !mt.RawGetStr(s, s.intern.Intern("__metatable")).IsNil() {
		return nil, fmt.Errorf("cannot change a protected metatable")
	}
	if args[1].IsNil() {
		s.SetMetatable(t, nil)
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
		return []Value{args[0]}, nil
	}
	s.SetMetatable(t, s.asTable(args[1]))
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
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
	if protected := mt.RawGetStr(s, s.intern.Intern("__metatable")); !protected.IsNil() {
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
	if err := s.ensureLookupKeyHash(t, key); err != nil {
		return nil, err
	}
	k, v, err := t.Next(s, key)
	if err != nil {
		return nil, err
	}
	if k.IsNil() {
		return []Value{NilValue()}, nil
	}
	return []Value{k, v}, nil
}

func nativePairs(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'pairs'")
	}
	if tm := s.getTMByObj(args[0], TMPairs); !tm.IsNil() {
		res, err := s.Call(tm, args[0])
		if err != nil {
			return nil, err
		}
		out := []Value{NilValue(), NilValue(), NilValue(), NilValue()}
		copy(out, res)
		return out, nil
	}
	return []Value{s.NativeValue(s.builtinNext), args[0], NilValue(), NilValue()}, nil
}

func nativeIPairsIter(s *State, args []Value) ([]Value, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("bad arguments to ipairs iterator")
	}
	i, ok, err := s.coerceInt(args[1])
	if err != nil {
		return nil, err
	}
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
	return []Value{s.NativeValue(s.builtinIPairsIter), args[0], IntValue(0)}, nil
}

// --- math ---

func nativeMathFloor(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'floor' (number expected, got no value)")
	}
	if args[0].IsInt() {
		return []Value{args[0]}, nil
	}
	f, ok, err := s.coerceFloat(args[0])
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'floor' (number expected, got %s)", s.objTypeName(args[0]))
	}
	fl := math.Floor(f)
	if i, ok := FloatToIntExact(fl); ok {
		return []Value{IntValue(i)}, nil
	}
	return []Value{FloatValue(fl)}, nil
}

func nativeMathCeil(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'ceil' (number expected, got no value)")
	}
	if args[0].IsInt() {
		return []Value{args[0]}, nil
	}
	f, ok, err := s.coerceFloat(args[0])
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'ceil' (number expected, got %s)", s.objTypeName(args[0]))
	}
	cl := math.Ceil(f)
	if i, ok := FloatToIntExact(cl); ok {
		return []Value{IntValue(i)}, nil
	}
	return []Value{FloatValue(cl)}, nil
}

func nativeMathAbs(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'abs'")
	}
	if args[0].IsInt() {
		x := args[0].Int()
		if x < 0 {
			x = -x
		}
		return []Value{IntValue(x)}, nil
	}
	f, ok, err := s.coerceFloat(args[0])
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'abs' (number expected)")
	}
	return []Value{FloatValue(math.Abs(f))}, nil
}

func nativeMathSqrt(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'sqrt'")
	}
	f, ok, err := s.coerceFloat(args[0])
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'sqrt' (number expected)")
	}
	return []Value{FloatValue(math.Sqrt(f))}, nil
}

func nativeMathSin(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'sin' (number expected, got no value)")
	}
	f, ok, err := s.coerceFloat(args[0])
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'sin' (number expected, got %s)", s.objTypeName(args[0]))
	}
	return []Value{FloatValue(math.Sin(f))}, nil
}

func nativeMathCos(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'cos' (number expected, got no value)")
	}
	f, ok, err := s.coerceFloat(args[0])
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'cos' (number expected, got %s)", s.objTypeName(args[0]))
	}
	return []Value{FloatValue(math.Cos(f))}, nil
}

func nativeMathUnaryFloat(fn func(float64) float64) func(*State, []Value) ([]Value, error) {
	return func(s *State, args []Value) ([]Value, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("bad argument #1 (number expected, got no value)")
		}
		f, ok, err := s.coerceFloat(args[0])
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("bad argument #1 (number expected, got %s)", s.objTypeName(args[0]))
		}
		return []Value{FloatValue(fn(f))}, nil
	}
}

func nativeMathAtan(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'atan' (number expected, got no value)")
	}
	y, ok, err := s.coerceFloat(args[0])
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'atan' (number expected, got %s)", s.objTypeName(args[0]))
	}
	if len(args) >= 2 && !args[1].IsNil() {
		x, ok, err := s.coerceFloat(args[1])
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("bad argument #2 to 'atan' (number expected, got %s)", s.objTypeName(args[1]))
		}
		return []Value{FloatValue(math.Atan2(y, x))}, nil
	}
	return []Value{FloatValue(math.Atan(y))}, nil
}

func nativeMathLog(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'log' (number expected, got no value)")
	}
	x, ok, err := s.coerceFloat(args[0])
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'log' (number expected, got %s)", s.objTypeName(args[0]))
	}
	if len(args) >= 2 && !args[1].IsNil() {
		b, ok, err := s.coerceFloat(args[1])
		if err != nil {
			return nil, err
		}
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
	x, ok1, err := s.coerceFloat(args[0])
	if err != nil {
		return nil, err
	}
	if !ok1 {
		return nil, fmt.Errorf("bad argument #1 to 'fmod' (number expected)")
	}
	y, ok2, err := s.coerceFloat(args[1])
	if err != nil {
		return nil, err
	}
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
	f, ok, err := s.coerceFloat(args[0])
	if err != nil {
		return nil, err
	}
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
	f, ok, err := s.coerceFloat(args[0])
	if err != nil {
		return nil, err
	}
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
	m, ok, err := s.coerceFloat(args[0])
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'ldexp' (number expected, got %s)", s.objTypeName(args[0]))
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("bad argument #2 to 'ldexp' (number expected, got no value)")
	}
	e, err := s.checkIntArg(args[1], 2, "ldexp")
	if err != nil {
		return nil, err
	}
	// Match PUC-Rio lmathlib.c:228: exponent is cast to C int (32-bit).
	return []Value{FloatValue(math.Ldexp(m, int(int32(e))))}, nil
}

func nativeMathMin(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'min' (value expected)")
	}
	cancelFn := s.nativeCancelFunc()
	best := args[0]
	for i, a := range args[1:] {
		if cancelFn != nil && ((i+1)&1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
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
	cancelFn := s.nativeCancelFunc()
	best := args[0]
	for i, a := range args[1:] {
		if cancelFn != nil && ((i+1)&1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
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
	if i, ok := args[0].ToInt(); ok {
		return []Value{IntValue(i)}, nil
	}
	if args[0].IsString() {
		iv, fv, isInt, ok, err := luastdlib.StrToNumWithCancel(s.asString(args[0]).Str(), s.nativeCancelFunc())
		if err != nil {
			return nil, err
		}
		if ok {
			if isInt {
				return []Value{IntValue(iv)}, nil
			}
			if i, ok := FloatToIntExact(fv); ok {
				return []Value{IntValue(i)}, nil
			}
		}
	}
	return []Value{NilValue()}, nil
}

func nativeMathType(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'math.type'")
	}
	if args[0].IsInt() {
		return []Value{StringValue(s.intern.Intern("integer"))}, nil
	}
	if args[0].IsFloat() {
		return []Value{StringValue(s.intern.Intern("float"))}, nil
	}
	return []Value{NilValue()}, nil
}

func nativeMathUlt(s *State, args []Value) ([]Value, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("bad argument #1 to 'ult' (number expected, got no value)")
	}
	a, err := s.checkIntArg(args[0], 1, "ult")
	if err != nil {
		return nil, err
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("bad argument #2 to 'ult' (number expected, got no value)")
	}
	b, err := s.checkIntArg(args[1], 2, "ult")
	if err != nil {
		return nil, err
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
		u, ok, err := s.coerceInt(args[0])
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("bad argument #1 to 'random'")
		}
		if u == 0 {
			return []Value{IntValue(int64(r))}, nil
		}
		lo, hi = 1, u
	} else {
		var ok1, ok2 bool
		var err error
		lo, ok1, err = s.coerceInt(args[0])
		if err != nil {
			return nil, err
		}
		hi, ok2, err = s.coerceInt(args[1])
		if err != nil {
			return nil, err
		}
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

var (
	globalRandSalt    uint64
	globalRandCounter atomic.Uint64
)

func init() {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		globalRandSalt = binary.LittleEndian.Uint64(b[:])
	} else {
		globalRandSalt = uint64(time.Now().UnixNano()) ^ 0x9e3779b97f4a7c15
	}
}

func makeRandomSeed(s *State) uint64 {
	seq := globalRandCounter.Add(1)
	x := globalRandSalt ^ uint64(time.Now().UnixNano()) ^ (seq * 0x9e3779b97f4a7c15) ^ uint64(uintptr(unsafe.Pointer(s)))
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
		v, ok, err := s.coerceInt(args[0])
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("bad argument #1 to 'randomseed' (number expected, got %s)", s.objTypeName(args[0]))
		}
		x = uint64(v)
		if len(args) >= 2 && !args[1].IsNil() {
			v2, ok, err := s.coerceInt(args[1])
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, fmt.Errorf("bad argument #2 to 'randomseed' (number expected, got %s)", s.objTypeName(args[1]))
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
	// Match PUC-Rio ltablib.c:64-70 exact validation order:
	// checkinteger(#1) -> optinteger(#2) -> range(#1) -> range(#2).
	nseq, err := s.checkIntArg(args[0], 1, "create")
	if err != nil {
		return nil, err
	}
	nrec := int64(0)
	if len(args) >= 2 && !args[1].IsNil() {
		nrec, err = s.checkIntArg(args[1], 2, "create")
		if err != nil {
			return nil, err
		}
	}
	if nseq < 0 || nseq > maxCInt {
		return nil, fmt.Errorf("bad argument #1 to 'create' (out of range)")
	}
	if nrec < 0 || nrec > maxCInt {
		return nil, fmt.Errorf("bad argument #2 to 'create' (out of range)")
	}
	if nrec > maxHashSize || nseq > maxArrSize {
		return nil, errTableOverflow
	}
	checkBytes := s.tableCreateCheckBytes(nseq, nrec)
	if err := s.checkMem(checkBytes); err != nil {
		return nil, err
	}
	t := s.NewTable(int(nseq), int(nrec))
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	if t == nil {
		return nil, s.memError()
	}
	s.accountTableCreateDebt(checkBytes)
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
	mt := s.getMetatableOf(v)
	if mt != nil &&
		(what&tabR == 0 || !s.getTM(mt, TMIndex).IsNil()) &&
		(what&tabW == 0 || !s.getTM(mt, TMNewIndex).IsNil()) &&
		(what&tabL == 0 || v.IsString() || !s.getTM(mt, TMLen).IsNil()) {
		return nil
	}
	return s.badArgErr(argNum, globalName, fmt.Sprintf("table expected, got %s", s.objTypeName(v)))
}

func (s *State) tableLen(v Value) (int64, error) {
	if v.IsString() {
		return int64(s.asString(v).ByteLen()), nil
	}
	if v.IsTable() {
		t := s.asTable(v)
		if !t.hasMeta() {
			return t.Len(s), nil
		}
		if tm := s.getTM(t.Metatable(s), TMLen); !tm.IsNil() {
			res, err := s.Call(tm, v, v)
			if err != nil {
				return 0, err
			}
			if len(res) > 0 {
				n, ok, err := s.coerceInt(res[0])
				if err != nil {
					return 0, err
				}
				if ok {
					return n, nil
				}
			}
			return 0, fmt.Errorf("object length is not an integer")
		}
		return t.Len(s), nil
	}
	if tm := s.getTMByObj(v, TMLen); !tm.IsNil() {
		res, err := s.Call(tm, v, v)
		if err != nil {
			return 0, err
		}
		if len(res) > 0 {
			n, ok, err := s.coerceInt(res[0])
			if err != nil {
				return 0, err
			}
			if ok {
				return n, nil
			}
		}
		return 0, fmt.Errorf("object length is not an integer")
	}
	return 0, fmt.Errorf("attempt to get length of a %s value", s.vmTypeName(v))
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
				return fmt.Errorf("attempt to index a %s value", s.vmTypeName(cur))
			}
		}
		if tm.IsFunction() {
			_, err := s.Call(tm, cur, key, val)
			return err
		}
		cur = tm
	}
	return fmt.Errorf("'__newindex' chain too long; possible loop")
}

func nativeTableInsert(s *State, args []Value) ([]Value, error) {
	if len(args) < 1 {
		return nil, s.badArgErr(1, "table.insert", "table expected, got no value")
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
		pos, ok, nonInt, err := s.coerceIntKind(args[1])
		if err != nil {
			return nil, err
		}
		if !ok {
			if nonInt {
				return nil, fmt.Errorf("bad argument #2 to 'insert' (number has no integer representation)")
			}
			return nil, fmt.Errorf("bad argument #2 to 'insert' (number expected, got %s)", s.objTypeName(args[1]))
		}
		if uint64(pos-1) >= uint64(e) {
			return nil, fmt.Errorf("bad argument #2 to 'insert' (position out of bounds)")
		}
		cancelFn := s.nativeCancelFunc()
		var steps int64
		for i := e; i > pos; i-- {
			steps++
			if cancelFn != nil && (steps&1023) == 0 {
				if err := cancelFn(); err != nil {
					return nil, err
				}
			}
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
	pos, ok, nonInt, err := s.coerceIntKind(args[1])
	if err != nil {
		return nil, err
	}
	if !ok {
		if nonInt {
			return nil, fmt.Errorf("bad argument #2 to 'insert' (number has no integer representation)")
		}
		return nil, fmt.Errorf("bad argument #2 to 'insert' (number expected, got %s)", s.objTypeName(args[1]))
	}
	if uint64(pos-1) >= uint64(e) {
		return nil, fmt.Errorf("bad argument #2 to 'insert' (position out of bounds)")
	}
	cancelFn := s.nativeCancelFunc()
	var steps int64
	for i := e; i > pos; i-- {
		steps++
		if cancelFn != nil && (steps&1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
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
		return nil, s.badArgErr(1, "table.remove", "table expected, got no value")
	}
	cancelFn := s.nativeCancelFunc()
	if args[0].IsTable() && !s.asTable(args[0]).hasMeta() {
		t := s.asTable(args[0])
		size := t.Len(s)
		pos := size
		if len(args) >= 2 && !args[1].IsNil() {
			var ok bool
			var err error
			pos, ok, err = s.coerceInt(args[1])
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, fmt.Errorf("bad argument #2 to 'remove' (number expected)")
			}
		}
		if pos != size && uint64(pos-1) > uint64(size) {
			return nil, fmt.Errorf("bad argument #2 to 'remove' (position out of bounds)")
		}
		res := t.RawGetInt(s, pos)
		var steps int64
		for ; pos < size; pos++ {
			steps++
			if cancelFn != nil && (steps&1023) == 0 {
				if err := cancelFn(); err != nil {
					return nil, err
				}
			}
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
		pos, ok, err = s.coerceInt(args[1])
		if err != nil {
			return nil, err
		}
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
	if err := s.ensureStackWithRoots(th, baseTop+4, res, nil); err != nil {
		return nil, err
	}
	th.stackSlice(s.arena)[baseTop] = res
	th.top = baseTop + 1
	defer func() {
		th.stackSlice(s.arena)[baseTop] = NilValue()
		th.top = savedTop
	}()
	var steps int64
	for ; pos < size; pos++ {
		steps++
		if cancelFn != nil && (steps&1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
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
	return []Value{res}, nil
}

func nativeTableConcat(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.badArgErr(1, "table.concat", "table expected, got no value")
	}
	rawFast := args[0].IsTable() && !s.asTable(args[0]).hasMeta()
	var defaultLast int64
	if !rawFast {
		if err := s.checkTab(args[0], tabR|tabL, 1, "table.concat"); err != nil {
			return nil, err
		}
		var err error
		defaultLast, err = s.tableLen(args[0])
		if err != nil {
			return nil, err
		}
	}
	sep := ""
	if len(args) >= 2 && !args[1].IsNil() {
		if !args[1].IsString() && !args[1].IsNumber() {
			return nil, fmt.Errorf("bad argument #2 to 'concat' (string expected)")
		}
		sep = s.FormatValue(args[1])
	}
	i := int64(1)
	if len(args) >= 3 && !args[2].IsNil() {
		var err error
		i, err = s.checkIntArg(args[2], 3, "concat")
		if err != nil {
			return nil, err
		}
	}
	var j int64
	if len(args) >= 4 && !args[3].IsNil() {
		var err error
		j, err = s.checkIntArg(args[3], 4, "concat")
		if err != nil {
			return nil, err
		}
	} else if rawFast {
		j = s.asTable(args[0]).Len(s)
	} else {
		j = defaultLast
	}
	var sb strings.Builder
	var t *Table
	if rawFast {
		t = s.asTable(args[0])
	}
	cancelFn := s.nativeCancelFunc()
	var iterCount int64
	copyWork := 0
	var trackedBuf int64
	defer func() {
		if trackedBuf > 0 {
			s.tempBytes -= trackedBuf
		}
	}()
	for k := i; k <= j; k++ {
		if cancelFn != nil && (iterCount&1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
		iterCount++
		if k > i && sep != "" {
			if s.memLimit > 0 {
				if err := s.checkMem(int64(sb.Len()) + int64(len(sep)) - trackedBuf + 48); err != nil {
					return nil, err
				}
			}
			if err := writeStringWithCancel(&sb, sep, cancelFn, &copyWork); err != nil {
				return nil, err
			}
		}
		var v Value
		if rawFast {
			v = t.RawGetInt(s, k)
		} else {
			if s.memLimit > 0 {
				if cur := int64(sb.Len()); cur > trackedBuf {
					s.tempBytes += cur - trackedBuf
					trackedBuf = cur
				}
			}
			var err error
			v, err = s.tableGetInt(args[0], k)
			if err != nil {
				return nil, err
			}
		}
		if !v.IsString() && !v.IsNumber() {
			return nil, fmt.Errorf("invalid value (%s) at index %d in table for 'concat'", v.TypeName(), k)
		}
		var piece string
		if v.IsString() {
			piece = s.asString(v).Str()
		} else {
			piece = s.FormatValue(v)
		}
		if s.memLimit > 0 {
			if err := s.checkMem(int64(sb.Len()) + int64(len(piece)) - trackedBuf + 48); err != nil {
				return nil, err
			}
		}
		if err := writeStringWithCancel(&sb, piece, cancelFn, &copyWork); err != nil {
			return nil, err
		}
		if k == math.MaxInt64 {
			break
		}
	}
	if trackedBuf > 0 {
		s.tempBytes -= trackedBuf
		trackedBuf = 0
	}
	outStr := sb.String()
	ls, err := s.TryIntern(outStr)
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

func nativeTableMove(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.badArgErr(1, "table.move", "table expected, got no value")
	}
	src := args[0]
	checkMoveInt := func(argIdx int) (int64, error) {
		if argIdx >= len(args) {
			return 0, fmt.Errorf("bad argument #%d to 'move' (number expected, got no value)", argIdx+1)
		}
		v, ok, nonInt, err := s.coerceIntKind(args[argIdx])
		if err != nil {
			return 0, err
		}
		if !ok {
			if nonInt {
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
		cancelFn := s.nativeCancelFunc()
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
		if !rawFast {
			th = s.cur()
			savedTop = th.top
			rootSlot = savedTop
			frames := th.framesSlice(s.arena)
			for fi := range th.nframe {
				cf := &frames[fi]
				if cl := s.frameClosure(cf); cl != nil {
					if end := cf.base + int(s.boundProtoOf(cl).proto.MaxStackSize); end > rootSlot {
						rootSlot = end
					}
				}
			}
			if err := th.ensureStack(s, rootSlot+2); err != nil {
				return nil, err
			}
			defer func() {
				th.stackSlice(s.arena)[rootSlot] = NilValue()
				th.top = savedTop
			}()
		}
		if reverse {
			for i := n - 1; i >= 0; i-- {
				if cancelFn != nil && ((n-1-i)&1023) == 0 {
					if err := cancelFn(); err != nil {
						return nil, err
					}
				}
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
				if cancelFn != nil && (i&1023) == 0 {
					if err := cancelFn(); err != nil {
						return nil, err
					}
				}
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
	}
	return []Value{dst}, nil
}

func nativeTablePack(s *State, args []Value) ([]Value, error) {
	if err := s.checkMem(tablePreallocBytes(int64(len(args)), 1)); err != nil {
		return nil, err
	}
	cancelFn := s.nativeCancelFunc()
	t := s.NewTable(len(args), 1)
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	if t == nil {
		return nil, s.memError()
	}
	mark := s.PinTempMark()
	s.PinTemp(TableValue(t))
	defer s.UnpinTemp(mark)
	for i, a := range args {
		if cancelFn != nil && ((i+1)&1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
		t.RawSetInt(s, int64(i+1), a)
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
	}
	t.RawSetStr(s, s.intern.Intern("n"), IntValue(int64(len(args))))
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(t)}, nil
}

// availableReturnSlots returns the maximum number of return values that can be
// pushed onto the active thread's stack without exceeding PUC-Rio's LUAI_MAXSTACK
// (1,000,000, ldo.c:192) or the thread's remaining stack headroom.
func (s *State) availableReturnSlots() int {
	const luaMaxStack = 1_000_000
	if cur := s.cur(); cur != nil {
		avail := min(luaMaxStack-cur.top, maxStackSlots-cur.top-stackSlack)
		if avail < 0 {
			return 0
		}
		return avail
	}
	return min(maxStackSlots, luaMaxStack)
}

func nativeTableUnpack(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.badArgErr(1, "table.unpack", "table expected, got no value")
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
		var err error
		i, err = s.checkIntArg(args[1], 2, "unpack")
		if err != nil {
			return nil, err
		}
	}
	var j int64
	if len(args) >= 3 && !args[2].IsNil() {
		var err error
		j, err = s.checkIntArg(args[2], 3, "unpack")
		if err != nil {
			return nil, err
		}
	} else if rawFast {
		j = s.asTable(args[0]).Len(s)
	} else {
		j = defaultLen
	}
	if i > j {
		return nil, nil
	}
	// Check unsigned range against active thread's available stack headroom (ltablib.c:214-216)
	// and guard against MaxInt64 - MinInt64 overflow!
	un := uint64(j) - uint64(i)
	maxUnpack := uint64(s.availableReturnSlots())
	if un >= maxUnpack {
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
		cancelFn := s.nativeCancelFunc()
		for k := 0; k < n; k++ {
			if cancelFn != nil && (k&1023) == 0 {
				if err := cancelFn(); err != nil {
					return nil, err
				}
			}
			out[k] = t.RawGetInt(s, i+int64(k))
		}
		return out, nil
	}
	// Root accumulated results on the active thread stack across __index calls so GC
	// cannot prematurely finalize or clear values already unpacked in earlier iterations.
	th := s.cur()
	savedTop := th.top
	baseTop := savedTop
	frames := th.framesSlice(s.arena)
	for fi := range th.nframe {
		cf := &frames[fi]
		if cl := s.frameClosure(cf); cl != nil {
			if end := cf.base + int(s.boundProtoOf(cl).proto.MaxStackSize); end > baseTop {
				baseTop = end
			}
		}
	}
	if err := th.ensureStack(s, baseTop+n+16); err != nil {
		return nil, err
	}
	written := 0
	defer func() {
		if written > 0 {
			fillNil(th.stackSlice(s.arena)[baseTop : baseTop+written])
		}
		th.top = savedTop
	}()
	cancelFn := s.nativeCancelFunc()
	for k := 0; k < n; k++ {
		if cancelFn != nil && (k&1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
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
	return out, nil
}

// sortOrderedCancelable sorts a slice of ordered numeric values in place using introsort
// (median-of-three quicksort + insertion sort + heapsort fallback) while polling cancelFn
// every 1024 comparisons so context timeouts and instruction budgets are enforced promptly.
func sortOrderedCancelable[T cmp.Ordered](a []T, cancelFn func() error) error {
	if len(a) <= 1 {
		return nil
	}
	var steps uint64
	tick := func() error {
		steps++
		if (steps & 1023) == 0 {
			return cancelFn()
		}
		return nil
	}
	insertionSort := func(lo, hi int) error {
		for i := lo + 1; i <= hi; i++ {
			key := a[i]
			j := i - 1
			for j >= lo {
				if err := tick(); err != nil {
					return err
				}
				if !(key < a[j]) {
					break
				}
				a[j+1] = a[j]
				j--
			}
			a[j+1] = key
		}
		return nil
	}
	siftDown := func(lo, root, hi int) error {
		for {
			child := 2*root + 1
			if child > hi {
				return nil
			}
			if child+1 <= hi {
				if err := tick(); err != nil {
					return err
				}
				if a[lo+child] < a[lo+child+1] {
					child++
				}
			}
			if err := tick(); err != nil {
				return err
			}
			if !(a[lo+root] < a[lo+child]) {
				return nil
			}
			a[lo+root], a[lo+child] = a[lo+child], a[lo+root]
			root = child
		}
	}
	heapSort := func(lo, hi int) error {
		n := hi - lo + 1
		for i := n/2 - 1; i >= 0; i-- {
			if err := siftDown(lo, i, n-1); err != nil {
				return err
			}
		}
		for end := n - 1; end > 0; end-- {
			a[lo], a[lo+end] = a[lo+end], a[lo]
			if err := siftDown(lo, 0, end-1); err != nil {
				return err
			}
		}
		return nil
	}
	var introSort func(lo, hi, depth int) error
	introSort = func(lo, hi, depth int) error {
		for hi-lo >= 16 {
			if depth == 0 {
				return heapSort(lo, hi)
			}
			depth--
			mid := lo + (hi-lo)/2
			if a[mid] < a[lo] {
				a[lo], a[mid] = a[mid], a[lo]
			}
			if a[hi] < a[lo] {
				a[lo], a[hi] = a[hi], a[lo]
			}
			if a[hi] < a[mid] {
				a[mid], a[hi] = a[hi], a[mid]
			}
			pivot := a[mid]
			i, j := lo-1, hi+1
			for {
				for {
					i++
					if err := tick(); err != nil {
						return err
					}
					if !(a[i] < pivot) {
						break
					}
				}
				for {
					j--
					if err := tick(); err != nil {
						return err
					}
					if !(pivot < a[j]) {
						break
					}
				}
				if i >= j {
					break
				}
				a[i], a[j] = a[j], a[i]
			}
			if j-lo < hi-j {
				if err := introSort(lo, j, depth); err != nil {
					return err
				}
				lo = j + 1
			} else {
				if err := introSort(j+1, hi, depth); err != nil {
					return err
				}
				hi = j
			}
		}
		return insertionSort(lo, hi)
	}
	return introSort(0, len(a)-1, 2*bits.Len(uint(len(a))))
}

func nativeTableSort(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.badArgErr(1, "table.sort", "table expected, got no value")
	}
	if err := s.checkTab(args[0], tabRW|tabL, 1, "table.sort"); err != nil {
		return nil, err
	}
	hasComp := len(args) >= 2 && !args[1].IsNil()
	cancelFn := s.nativeCancelFunc()
	if args[0].IsTable() && !s.asTable(args[0]).hasMeta() {
		t := s.asTable(args[0])
		n := int(t.Len(s))
		if n <= 1 {
			return nil, nil
		}
		// Fast path: homogeneous int64/float64 array without custom comparator!
		if OptimizeEnabled && !hasComp {
			if t.arrKind == arrInt && int(t.arrLen) == n {
				if cancelFn == nil {
					slices.Sort(t.arrIntSlice(s.arena))
					return nil, nil
				}
				if s.ctx != nil {
					if err := s.ctx.Err(); err != nil {
						s.abortErr = err
						return nil, err
					}
				}
				return nil, sortOrderedCancelable(t.arrIntSlice(s.arena), cancelFn)
			}
			if t.arrKind == arrFloat && int(t.arrLen) == n {
				// Fall back to auxsort when NaN is present so Lua 5.5 comparison semantics match PUC-Rio C Lua.
				fs := t.arrFloatSlice(s.arena)
				if cancelFn != nil && s.ctx != nil {
					if err := s.ctx.Err(); err != nil {
						s.abortErr = err
						return nil, err
					}
				}
				hasNaN := false
				for i, fv := range fs {
					if cancelFn != nil && i > 0 && (i&1023) == 0 {
						if err := cancelFn(); err != nil {
							return nil, err
						}
					}
					if math.IsNaN(fv) {
						hasNaN = true
						break
					}
				}
				if !hasNaN {
					if cancelFn == nil {
						slices.Sort(fs)
						return nil, nil
					}
					return nil, sortOrderedCancelable(fs, cancelFn)
				}
			}
		}
	}
	n64, err := s.tableLen(args[0])
	if err != nil {
		return nil, err
	}
	if n64 >= math.MaxInt32 {
		return nil, fmt.Errorf("array too big")
	}
	n := int(n64)
	if n <= 1 {
		return nil, nil
	}
	if hasComp && !args[1].IsFunction() {
		return nil, s.badArgErr(2, "table.sort", fmt.Sprintf("function expected, got %s", s.objTypeName(args[1])))
	}
	// Root temporary in-flight elements (pivot + 2 operands) on the active thread stack across
	// __index, comparator, and __newindex callbacks (O(1) stack slots, matching PUC-Rio ltablib.c).
	th := s.cur()
	savedTop := th.top
	baseTop := savedTop
	frames := th.framesSlice(s.arena)
	for fi := range th.nframe {
		cf := &frames[fi]
		if cl := s.frameClosure(cf); cl != nil {
			if end := cf.base + int(s.boundProtoOf(cl).proto.MaxStackSize); end > baseTop {
				baseTop = end
			}
		}
	}
	const sortTmpSlots = 3
	if err := th.ensureStack(s, baseTop+sortTmpSlots+16); err != nil {
		return nil, err
	}
	slot0, slot1, slot2 := baseTop, baseTop+1, baseTop+2
	fillNil(th.stackSlice(s.arena)[baseTop : baseTop+sortTmpSlots])
	th.top = baseTop + sortTmpSlots
	th.noteStack(baseTop + sortTmpSlots)
	defer func() {
		st := th.stackSlice(s.arena)
		if baseTop+sortTmpSlots <= len(st) {
			fillNil(st[baseTop : baseTop+sortTmpSlots])
		}
		th.top = savedTop
	}()
	tbl := args[0]
	var cmpSteps uint64
	checkCancel := func() error {
		if cancelFn != nil {
			cmpSteps++
			if (cmpSteps & 1023) == 0 {
				return cancelFn()
			}
		}
		return nil
	}
	getIdx := func(idx int) (Value, error) {
		if err := checkCancel(); err != nil {
			return NilValue(), err
		}
		th.top = baseTop + sortTmpSlots
		return s.tableGetInt(tbl, int64(idx))
	}
	setIdx := func(idx int, v Value) error {
		if err := checkCancel(); err != nil {
			return err
		}
		th.top = baseTop + sortTmpSlots
		return s.tableSetInt(tbl, int64(idx), v)
	}
	comp := func(a, b Value) (bool, error) {
		if err := checkCancel(); err != nil {
			return false, err
		}
		th.top = baseTop + sortTmpSlots
		if hasComp {
			res, err := s.call2OnThread(th, args[1], a, b)
			if err != nil {
				return false, err
			}
			return !res.IsFalsy(), nil
		}
		return s.lessThan(a, b)
	}

	// Exact in-place port of PUC-Rio Lua 5.5 ltablib.c:auxsort / partition / choosePivot.
	const ranLimit = 100
	var pivotRng uint32 = s.intern.seed ^ 0x9e3779b9
	randomizePivot := func() uint32 {
		pivotRng ^= pivotRng << 13
		pivotRng ^= pivotRng >> 17
		pivotRng ^= pivotRng << 5
		if pivotRng == 0 {
			pivotRng = 0x243f6a88
		}
		return pivotRng
	}
	choosePivot := func(lo, up int, rnd uint32) int {
		r4 := uint32(up-lo) / 4
		p := (rnd^uint32(lo)^uint32(up))%(r4*2) + uint32(lo) + r4
		return int(p)
	}
	partition := func(lo, up int) (int, error) {
		i, j := lo, up-1
		for {
			var ai Value
			for {
				i++
				var err error
				ai, err = getIdx(i)
				if err != nil {
					return 0, err
				}
				th.stackSlice(s.arena)[slot1] = ai
				lt, err := comp(ai, th.stackSlice(s.arena)[slot0])
				if err != nil {
					return 0, err
				}
				if !lt {
					break
				}
				if i == up-1 {
					return 0, fmt.Errorf("invalid order function for sorting")
				}
			}
			var aj Value
			for {
				j--
				var err error
				aj, err = getIdx(j)
				if err != nil {
					return 0, err
				}
				th.stackSlice(s.arena)[slot2] = aj
				lt, err := comp(th.stackSlice(s.arena)[slot0], aj)
				if err != nil {
					return 0, err
				}
				if !lt {
					break
				}
				if j < i {
					return 0, fmt.Errorf("invalid order function for sorting")
				}
			}
			if j < i {
				th.stackSlice(s.arena)[slot2] = NilValue()
				if err := setIdx(up-1, ai); err != nil {
					return 0, err
				}
				if err := setIdx(i, th.stackSlice(s.arena)[slot0]); err != nil {
					return 0, err
				}
				th.stackSlice(s.arena)[slot0] = NilValue()
				th.stackSlice(s.arena)[slot1] = NilValue()
				return i, nil
			}
			if err := setIdx(i, aj); err != nil {
				return 0, err
			}
			if err := setIdx(j, ai); err != nil {
				return 0, err
			}
		}
	}
	var auxSort func(lo, up int, rnd uint32) error
	auxSort = func(lo, up int, rnd uint32) error {
		for lo < up {
			aLo, err := getIdx(lo)
			if err != nil {
				return err
			}
			th.stackSlice(s.arena)[slot0] = aLo
			aUp, err := getIdx(up)
			if err != nil {
				return err
			}
			th.stackSlice(s.arena)[slot1] = aUp
			lt, err := comp(aUp, aLo)
			if err != nil {
				return err
			}
			if lt {
				if err := setIdx(lo, aUp); err != nil {
					return err
				}
				if err := setIdx(up, aLo); err != nil {
					return err
				}
			}
			if up-lo == 1 {
				return nil
			}
			var p int
			if up-lo < ranLimit || rnd == 0 {
				p = lo + (up-lo)/2
			} else {
				p = choosePivot(lo, up, rnd)
			}
			aP, err := getIdx(p)
			if err != nil {
				return err
			}
			th.stackSlice(s.arena)[slot0] = aP
			aLo, err = getIdx(lo)
			if err != nil {
				return err
			}
			th.stackSlice(s.arena)[slot1] = aLo
			lt, err = comp(aP, aLo)
			if err != nil {
				return err
			}
			if lt {
				if err := setIdx(p, aLo); err != nil {
					return err
				}
				if err := setIdx(lo, aP); err != nil {
					return err
				}
			} else {
				aUp, err = getIdx(up)
				if err != nil {
					return err
				}
				th.stackSlice(s.arena)[slot1] = aUp
				lt, err = comp(aUp, aP)
				if err != nil {
					return err
				}
				if lt {
					if err := setIdx(p, aUp); err != nil {
						return err
					}
					if err := setIdx(up, aP); err != nil {
						return err
					}
				}
			}
			if up-lo == 2 {
				return nil
			}
			pivot, err := getIdx(p)
			if err != nil {
				return err
			}
			th.stackSlice(s.arena)[slot0] = pivot
			aUp1, err := getIdx(up - 1)
			if err != nil {
				return err
			}
			th.stackSlice(s.arena)[slot1] = aUp1
			if err := setIdx(p, aUp1); err != nil {
				return err
			}
			if err := setIdx(up-1, pivot); err != nil {
				return err
			}
			p, err = partition(lo, up)
			if err != nil {
				return err
			}
			var nSmall int
			if p-lo < up-p {
				if err := auxSort(lo, p-1, rnd); err != nil {
					return err
				}
				nSmall = p - lo
				lo = p + 1
			} else {
				if err := auxSort(p+1, up, rnd); err != nil {
					return err
				}
				nSmall = up - p
				up = p - 1
			}
			if (up-lo)/128 > nSmall {
				rnd = randomizePivot()
			}
		}
		return nil
	}
	if err := auxSort(1, n, 0); err != nil {
		return nil, err
	}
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
	if len(args) == 0 {
		return nil, s.badArgErr(1, "byte", "string expected, got no value")
	}
	var str string
	if args[0].IsString() {
		str = s.asString(args[0]).Str()
	} else if args[0].IsNumber() {
		str = s.FormatValue(args[0])
	} else {
		return nil, s.badArgErr(1, "byte", fmt.Sprintf("string expected, got %s", s.objTypeName(args[0])))
	}
	n := int64(len(str))
	i := int64(1)
	if len(args) >= 2 && !args[1].IsNil() {
		var ok, nonInt bool
		var err error
		i, ok, nonInt, err = s.coerceIntKind(args[1])
		if err != nil {
			return nil, err
		}
		if !ok {
			if nonInt {
				return nil, s.badArgErr(2, "byte", "number has no integer representation")
			}
			return nil, s.badArgErr(2, "byte", fmt.Sprintf("number expected, got %s", s.objTypeName(args[1])))
		}
	}
	if i < 0 {
		i = n + i + 1
	}
	j := i
	if len(args) >= 3 && !args[2].IsNil() {
		var ok, nonInt bool
		var err error
		j, ok, nonInt, err = s.coerceIntKind(args[2])
		if err != nil {
			return nil, err
		}
		if !ok {
			if nonInt {
				return nil, s.badArgErr(3, "byte", "number has no integer representation")
			}
			return nil, s.badArgErr(3, "byte", fmt.Sprintf("number expected, got %s", s.objTypeName(args[2])))
		}
		if j < 0 {
			j = n + j + 1
		}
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
	if j-i >= math.MaxInt32 {
		return nil, fmt.Errorf("string slice too long")
	}
	count := j - i + 1
	if count > int64(s.availableReturnSlots()) {
		return nil, fmt.Errorf("stack overflow (string slice too long)")
	}
	if s.memLimit > 0 {
		if err := s.checkMem(count * 16); err != nil {
			return nil, err
		}
	}
	cancelFn := s.nativeCancelFunc()
	if cancelFn == nil {
		out := make([]Value, count)
		for k := i; k <= j; k++ {
			out[k-i] = IntValue(int64(str[k-1]))
		}
		return out, nil
	}
	out := make([]Value, 0, min(count, 1024))
	var steps int64
	for k := i; k <= j; k++ {
		steps++
		if (steps & 1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
		out = append(out, IntValue(int64(str[k-1])))
	}
	return out, nil
}

func nativeStringChar(s *State, args []Value) ([]Value, error) {
	checkByte := func(i int, a Value) (byte, error) {
		v, ok, nonInt, err := s.coerceIntKind(a)
		if err != nil {
			return 0, err
		}
		if !ok {
			if nonInt {
				return 0, fmt.Errorf("bad argument #%d to 'char' (number has no integer representation)", i+1)
			}
			return 0, fmt.Errorf("bad argument #%d to 'char' (number expected, got %s)", i+1, s.objTypeName(a))
		}
		if v < 0 || v > 255 {
			return 0, fmt.Errorf("bad argument #%d to 'char' (value out of range)", i+1)
		}
		return byte(v), nil
	}
	cancelFn := s.nativeCancelFunc()
	if cancelFn != nil {
		if s.memLimit > 0 {
			if err := s.checkMem(int64(len(args)) + 48); err != nil {
				return nil, err
			}
		}
		buf := make([]byte, 0, min(len(args), 1024))
		for i, a := range args {
			if ((i + 1) & 1023) == 0 {
				if err := cancelFn(); err != nil {
					return nil, err
				}
			}
			b, err := checkByte(i, a)
			if err != nil {
				return nil, err
			}
			buf = append(buf, b)
		}
		ls, err := s.TryIntern(string(buf))
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(ls)}, nil
	}
	if s.memLimit > 0 {
		if err := s.checkMem(int64(len(args)) + 48); err != nil {
			return nil, err
		}
	}
	buf := make([]byte, len(args))
	for i, a := range args {
		b, err := checkByte(i, a)
		if err != nil {
			return nil, err
		}
		buf[i] = b
	}
	ls, err := s.TryIntern(string(buf))
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

// badArgErr mirrors Lua 5.5 lauxlib.c:luaL_argerror: resolves the callee name from the
// immediate Lua call site (handling colon method self adjustments), falling back to
// globalName (e.g. "table.sort") when invoked from a C frame or callback where no
// immediate Lua call-site name exists.
func (s *State) badArgErr(argNum int, globalName, detail string) error {
	name := globalName
	th := s.cur()
	if th != nil && !th.inNativeCallback && th.nframe > 0 {
		frames := th.framesSlice(s.arena)
		idx := th.nframe - 1
		if frames[idx].kind == frameNative {
			idx--
		}
		if idx >= 0 && frames[idx].kind == frameLua {
			if n, nw := s.funcNameFromCallerFrame(&frames[idx]); nw != "" {
				name = n
				if nw == "method" {
					if argNum == 1 {
						return fmt.Errorf("calling '%s' on bad self (%s)", name, detail)
					}
					argNum--
				}
			}
		}
	}
	return fmt.Errorf("bad argument #%d to '%s' (%s)", argNum, name, detail)
}

func nativeStringSub(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.badArgErr(1, "sub", "string expected, got no value")
	}
	var str string
	if args[0].IsString() {
		str = s.asString(args[0]).Str()
	} else if args[0].IsNumber() {
		str = s.FormatValue(args[0])
	} else {
		return nil, s.badArgErr(1, "sub", fmt.Sprintf("string expected, got %s", s.objTypeName(args[0])))
	}
	n := int64(len(str))
	if len(args) < 2 {
		return nil, s.badArgErr(2, "sub", "number expected, got no value")
	}
	i, ok, nonInt, err := s.coerceIntKind(args[1])
	if err != nil {
		return nil, err
	}
	if !ok {
		if nonInt {
			return nil, s.badArgErr(2, "sub", "number has no integer representation")
		}
		return nil, s.badArgErr(2, "sub", fmt.Sprintf("number expected, got %s", s.objTypeName(args[1])))
	}
	if i < 0 {
		i = n + i + 1
	}
	j := n
	if len(args) >= 3 && !args[2].IsNil() {
		j, ok, nonInt, err = s.coerceIntKind(args[2])
		if err != nil {
			return nil, err
		}
		if !ok {
			if nonInt {
				return nil, s.badArgErr(3, "sub", "number has no integer representation")
			}
			return nil, s.badArgErr(3, "sub", fmt.Sprintf("number expected, got %s", s.objTypeName(args[2])))
		}
		if j < 0 {
			j = n + j + 1
		}
	}
	if i < 1 {
		i = 1
	}
	if j > n {
		j = n
	}
	if i > j {
		return []Value{StringValue(s.intern.Intern(""))}, nil
	}
	sub := str[i-1 : j]
	if len(sub) == len(str) && args[0].IsString() {
		return []Value{args[0]}, nil
	}
	if len(sub) > maxShortStringLen && len(sub) < len(str) {
		if s.memLimit > 0 {
			if err := s.checkMem(int64(len(sub)) + 48); err != nil {
				return nil, err
			}
		}
		cloned, err := s.cloneStringWithCancel(sub)
		if err != nil {
			return nil, err
		}
		ls, err := s.TryIntern(cloned)
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(ls)}, nil
	}
	ls, err := s.TryIntern(sub)
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

func nativeStringRep(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'rep' (string expected, got no value)")
	}
	var str string
	if args[0].IsString() {
		str = s.asString(args[0]).Str()
	} else if args[0].IsNumber() {
		str = s.FormatValue(args[0])
	} else {
		return nil, fmt.Errorf("bad argument #1 to 'rep' (string expected, got %s)", s.objTypeName(args[0]))
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("bad argument #2 to 'rep' (number expected, got no value)")
	}
	n, ok, nonInt, err := s.coerceIntKind(args[1])
	if err != nil {
		return nil, err
	}
	if !ok {
		if nonInt {
			return nil, fmt.Errorf("bad argument #2 to 'rep' (number has no integer representation)")
		}
		return nil, fmt.Errorf("bad argument #2 to 'rep' (number expected, got %s)", s.objTypeName(args[1]))
	}
	sep := ""
	if len(args) >= 3 && !args[2].IsNil() {
		if args[2].IsString() {
			sep = s.asString(args[2]).Str()
		} else if args[2].IsNumber() {
			sep = s.FormatValue(args[2])
		} else {
			return nil, fmt.Errorf("bad argument #3 to 'rep' (string expected, got %s)", s.objTypeName(args[2]))
		}
	}
	if n <= 0 {
		return []Value{StringValue(s.intern.Intern(""))}, nil
	}
	l := int64(len(str))
	ls := int64(len(sep))
	if l == 0 && ls == 0 {
		return []Value{StringValue(s.intern.Intern(""))}, nil
	}
	cancelFn := s.nativeCancelFunc()
	if l+ls > 0 {
		if l > math.MaxInt64-ls || (l+ls) > math.MaxInt64/n {
			return nil, luastdlib.ErrStringTooLarge
		}
		totalBytes := n*l + (n-1)*ls
		if totalBytes >= int64(math.MaxInt)-int64(luaStringHeaderSize) {
			return nil, luastdlib.ErrStringTooLarge
		}
		if s.memLimit > 0 {
			if err := s.checkMem(totalBytes + int64(luaStringHeaderSize)); err != nil {
				return nil, err
			}
		}
		if cancelFn != nil {
			const repPollBytes = 262144
			if totalBytes <= repPollBytes {
				if s.ctx != nil {
					if err := s.ctx.Err(); err != nil {
						s.abortErr = err
						return nil, err
					}
				}
				var out string
				if sep == "" {
					out = strings.Repeat(str, int(n))
				} else {
					var sb strings.Builder
					sb.Grow(int(totalBytes))
					for i := int64(0); i < n; i++ {
						if i > 0 {
							sb.WriteString(sep)
						}
						sb.WriteString(str)
					}
					out = sb.String()
				}
				interned, err := s.TryIntern(out)
				if err != nil {
					return nil, err
				}
				return []Value{StringValue(interned)}, nil
			}
			var sb strings.Builder
			var work int64
			writeChunk := func(chunk string) error {
				if len(chunk) == 0 {
					return nil
				}
				for off := 0; off < len(chunk); {
					rem := repPollBytes - int(work&(repPollBytes-1))
					end := min(off+rem, len(chunk))
					sb.WriteString(chunk[off:end])
					work += int64(end - off)
					off = end
					if (work & (repPollBytes - 1)) == 0 {
						if err := cancelFn(); err != nil {
							return err
						}
					}
				}
				return nil
			}
			if sep == "" {
				unit := str
				unitCount := int64(1)
				for int64(len(unit))*2 <= repPollBytes && unitCount*2 <= n {
					unit += unit
					unitCount *= 2
				}
				remCount := n
				for remCount >= unitCount {
					if err := writeChunk(unit); err != nil {
						return nil, err
					}
					remCount -= unitCount
				}
				for remCount > 0 {
					if err := writeChunk(str); err != nil {
						return nil, err
					}
					remCount--
				}
			} else {
				for i := int64(0); i < n; i++ {
					if i > 0 {
						if err := writeChunk(sep); err != nil {
							return nil, err
						}
					}
					if err := writeChunk(str); err != nil {
						return nil, err
					}
				}
			}
			interned, err := s.TryIntern(sb.String())
			if err != nil {
				return nil, err
			}
			return []Value{StringValue(interned)}, nil
		}
	}
	var out string
	if sep == "" {
		out = strings.Repeat(str, int(n))
	} else {
		var sb strings.Builder
		sb.Grow(int(n)*len(str) + int(n-1)*len(sep))
		for i := int64(0); i < n; i++ {
			if i > 0 {
				sb.WriteString(sep)
			}
			sb.WriteString(str)
		}
		out = sb.String()
	}
	interned, err := s.TryIntern(out)
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(interned)}, nil
}

func nativeStringReverse(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || (!args[0].IsString() && !args[0].IsNumber()) {
		return nil, fmt.Errorf("bad argument #1 to 'reverse' (string expected)")
	}
	var str string
	if args[0].IsString() {
		if s.memLimit > 0 {
			raw := s.asString(args[0]).Str()
			mark := s.PinTempMark()
			s.PinTemp(args[0])
			err := s.checkMem(int64(len(raw)) + 48)
			s.UnpinTemp(mark)
			if err != nil {
				return nil, err
			}
		}
		str = s.asString(args[0]).Str()
	} else {
		str = s.FormatValue(args[0])
	}
	if cancelFn := s.nativeCancelFunc(); cancelFn != nil {
		b := make([]byte, 0, min(len(str), 65536))
		for i := len(str) - 1; i >= 0; i-- {
			b = append(b, str[i])
			if (len(b) & 65535) == 0 {
				if err := cancelFn(); err != nil {
					return nil, err
				}
			}
		}
		ls, err := s.TryIntern(string(b))
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(ls)}, nil
	}
	b := []byte(str)
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	ls, err := s.TryIntern(string(b))
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

func nativeStringLower(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || (!args[0].IsString() && !args[0].IsNumber()) {
		return nil, fmt.Errorf("bad argument #1 to 'lower' (string expected)")
	}
	// ASCII-only tolower matching C locale (Lua 5.5 default locale)
	var str string
	if args[0].IsString() {
		if s.memLimit > 0 {
			raw := s.asString(args[0]).Str()
			mark := s.PinTempMark()
			s.PinTemp(args[0])
			err := s.checkMem(int64(len(raw)) + 48)
			s.UnpinTemp(mark)
			if err != nil {
				return nil, err
			}
		}
		str = s.asString(args[0]).Str()
	} else {
		str = s.FormatValue(args[0])
	}
	if cancelFn := s.nativeCancelFunc(); cancelFn != nil {
		b := make([]byte, 0, min(len(str), 65536))
		for i := 0; i < len(str); i++ {
			c := str[i]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			b = append(b, c)
			if ((i + 1) & 65535) == 0 {
				if err := cancelFn(); err != nil {
					return nil, err
				}
			}
		}
		ls, err := s.TryIntern(string(b))
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(ls)}, nil
	}
	b := []byte(str)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	ls, err := s.TryIntern(string(b))
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

func nativeStringUpper(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || (!args[0].IsString() && !args[0].IsNumber()) {
		return nil, fmt.Errorf("bad argument #1 to 'upper' (string expected)")
	}
	var str string
	if args[0].IsString() {
		if s.memLimit > 0 {
			raw := s.asString(args[0]).Str()
			mark := s.PinTempMark()
			s.PinTemp(args[0])
			err := s.checkMem(int64(len(raw)) + 48)
			s.UnpinTemp(mark)
			if err != nil {
				return nil, err
			}
		}
		str = s.asString(args[0]).Str()
	} else {
		str = s.FormatValue(args[0])
	}
	if cancelFn := s.nativeCancelFunc(); cancelFn != nil {
		b := make([]byte, 0, min(len(str), 65536))
		for i := 0; i < len(str); i++ {
			c := str[i]
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			b = append(b, c)
			if ((i + 1) & 65535) == 0 {
				if err := cancelFn(); err != nil {
					return nil, err
				}
			}
		}
		ls, err := s.TryIntern(string(b))
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(ls)}, nil
	}
	b := []byte(str)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - ('a' - 'A')
		}
	}
	ls, err := s.TryIntern(string(b))
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

func nativeOSClock(s *State, _ []Value) ([]Value, error) {
	if cpu, ok := processCPUTime(); ok {
		return []Value{FloatValue(cpu)}, nil
	}
	return []Value{FloatValue(time.Since(s.startTime).Seconds())}, nil
}
