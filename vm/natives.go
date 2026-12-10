package vm

import (
	"cmp"
	"fmt"
	"math"
	"math/bits"
	"math/rand/v2"
	"slices"
	"strings"
	"time"
)

func (s *State) registerFunc(tbl *Table, name string, intr uint8, fn func(*State, []Value) ([]Value, error)) *NativeFunc {
	if s.memExceeded {
		return nil
	}
	nf := &NativeFunc{Name: name, Fn: fn, Intrinsic: intr, Collectable: true}
	val := s.NativeValue(nf)
	tbl.RawSetStr(s, s.intern.Intern(name), val)
	return nf
}

func strArithToNum(st *State, v Value) (Value, bool, error) {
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

func strArithTryMT(st *State, a, b Value, tm TM, op string) ([]Value, error) {
	// Per Lua 5.5 lstrlib.c:trymt — if the 2nd operand is NOT a string and has the metamethod, call it.
	if !b.IsString() {
		if other := st.getTMByObj(b, tm); !other.IsNil() {
			res, err := st.Call(other, a, b)
			if err != nil {
				return nil, err
			}
			if len(res) == 0 {
				return []Value{NilValue()}, nil
			}
			return []Value{res[0]}, nil
		}
	}
	return nil, st.Errorf("attempt to %s a '%s' with a '%s'", op, a.TypeName(), b.TypeName())
}

// strArithOperands mirrors lstrlib.c:arith's `tonum(L, 1) && tonum(L, 2)` stack behavior:
// missing arguments default to nil (per lua_settop(L, 2) in trymt), and when called directly
// with only 1 argument and tonum(L, 1) succeeds, the pushed number lands in stack slot 2 so
// tonum(L, 2) reads that same number.
func strArithOperands(st *State, args []Value) (a, b, n1, n2 Value, ok bool, err error) {
	a, b = NilValue(), NilValue()
	if len(args) >= 1 {
		a = args[0]
	}
	if len(args) >= 2 {
		b = args[1]
	}
	var ok1 bool
	n1, ok1, err = strArithToNum(st, a)
	if err != nil || !ok1 {
		return a, b, NilValue(), NilValue(), false, err
	}
	if len(args) == 1 {
		return a, n1, n1, n1, true, nil
	}
	var ok2 bool
	n2, ok2, err = strArithToNum(st, b)
	if err != nil || !ok2 {
		return a, b, NilValue(), NilValue(), false, err
	}
	return a, b, n1, n2, true, nil
}

func makeStrBinArith(tm TM, op string, iop func(int64, int64) (int64, error), fop func(float64, float64) float64, floatOnly bool) func(*State, []Value) ([]Value, error) {
	return func(st *State, args []Value) ([]Value, error) {
		a, b, n1, n2, ok, err := strArithOperands(st, args)
		if err != nil {
			return nil, err
		}
		if !ok {
			return strArithTryMT(st, a, b, tm, op)
		}
		if !floatOnly && BothInt(n1, n2) {
			r, err := iop(n1.intVal(), n2.intVal())
			if err != nil {
				return nil, st.runError(err.Error())
			}
			return []Value{IntValue(r)}, nil
		}
		f1, _ := n1.toFloat()
		f2, _ := n2.toFloat()
		return []Value{FloatValue(fop(f1, f2))}, nil
	}
}

func nativeStrUnm(st *State, args []Value) ([]Value, error) {
	a, b, _, n2, ok, err := strArithOperands(st, args)
	if err != nil {
		return nil, err
	}
	if !ok {
		return strArithTryMT(st, a, b, TMUnm, "unm")
	}
	if n2.isInt() {
		return []Value{IntValue(-n2.intVal())}, nil
	}
	return []Value{FloatValue(-n2.floatVal())}, nil
}

// initStringArithMetamethods installs Lua 5.4/5.5 string-to-number arithmetic metamethods
// on the string metatable (stateless so they are safe in the frozen stdlib template).
func (s *State) initStringArithMetamethods(mt *Table) {
	s.registerStdFunc(mt, stdBuiltinStrAdd)
	s.registerStdFunc(mt, stdBuiltinStrSub)
	s.registerStdFunc(mt, stdBuiltinStrMul)
	s.registerStdFunc(mt, stdBuiltinStrMod)
	s.registerStdFunc(mt, stdBuiltinStrPow)
	s.registerStdFunc(mt, stdBuiltinStrDiv)
	s.registerStdFunc(mt, stdBuiltinStrIDiv)
	s.registerStdFunc(mt, stdBuiltinStrUnm)
}

func nativePrint(s *State, args []Value) ([]Value, error) {
	out := s.output()
	cancelFn := s.nativeCancelFunc()
	work := 0
	for i, a := range args {
		if i > 0 {
			_, _ = out.Write([]byte{'\t'})
		}
		sv, err := s.ToStringMeta(a)
		if err != nil {
			return nil, err
		}
		if err := writeIOStringWithCancel(out, s.strOf(sv), cancelFn, &work); err != nil {
			return nil, err
		}
	}
	_, _ = out.Write([]byte{'\n'})
	return nil, nil
}

func nativeAssert(s *State, args []Value) ([]Value, error) {
	if err := s.CheckAny(args, 1); err != nil {
		return nil, err
	}
	if args[0].isFalsy() {
		if len(args) == 1 {
			return nativeError(s, []Value{StringValue(s.intern.Intern("assertion failed!"))})
		}
		return nativeError(s, []Value{args[1]})
	}
	return args, nil
}

func nativeError(s *State, args []Value) ([]Value, error) {
	setErrorFrameTop := func(errVal Value) {
		// Match PUC-Rio lbaselib.c:luaB_error (lua_settop(L, 1)): leave errVal at slot 1
		// so dead-coroutine debug.getlocal(co, 0, 1) returns "(C temporary)", errVal (RC12),
		// while callXPCallHandler reuses slot 1 (L->top-1) matching ldebug.c:844-847 (RC19).
		if th := s.cur(); th != nil && th.nframe > 0 {
			cf := &th.framesSlice(s.arena)[th.nframe-1]
			if cf.kind == frameNative {
				if st := th.stackSlice(s.arena); cf.base < len(st) {
					st[cf.base] = errVal
					th.top = cf.base + 1
				}
			}
		}
	}
	if len(args) == 0 {
		setErrorFrameTop(NilValue())
		return nil, &LuaError{Val: NilValue()}
	}
	lv, err := s.OptInt(args, 2, 1)
	if err != nil {
		return nil, err
	}
	level := int(int32(lv))
	if level > 0 && args[0].IsString() {
		if where := s.Where(level); where != "" {
			msg := s.strOf(args[0])
			joined, err := s.joinStringsWithCancel(where, msg)
			if err != nil {
				return nil, err
			}
			ls, err := s.TryIntern(joined)
			if err != nil {
				return nil, err
			}
			v := StringValue(ls)
			setErrorFrameTop(v)
			return nil, &LuaError{Val: v}
		}
	}
	setErrorFrameTop(args[0])
	return nil, &LuaError{Val: args[0]}
}

func nativePCall(s *State, args []Value) ([]Value, error) {
	if err := s.CheckAny(args, 1); err != nil {
		return nil, err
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
	if err := s.CheckType(args, 2, TypeFunction); err != nil {
		return nil, err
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
	if err := s.CheckAny(args, 1); err != nil {
		return nil, err
	}
	return []Value{StringValue(s.intern.Intern(args[0].TypeName()))}, nil
}

func nativeToString(s *State, args []Value) ([]Value, error) {
	if err := s.CheckAny(args, 1); err != nil {
		return nil, err
	}
	sv, err := s.ToStringMeta(args[0])
	if err != nil {
		return nil, err
	}
	return []Value{sv}, nil
}

func nativeToNumber(s *State, args []Value) ([]Value, error) {
	if len(args) <= 1 || args[1].IsNil() {
		if err := s.CheckAny(args, 1); err != nil {
			return nil, err
		}
		v := args[0]
		if v.IsNumber() {
			return []Value{v}, nil
		}
		if !v.IsString() {
			return []Value{NilValue()}, nil
		}
		iv, fv, isInt, ok, err := s.strToNum(s.strOf(v))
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
	base, err := s.CheckInt(args, 2)
	if err != nil {
		return nil, err
	}
	if err := s.CheckType(args, 1, TypeString); err != nil {
		return nil, err
	}
	if err := s.ArgCheck(2 <= base && base <= 36, 2, "base out of range"); err != nil {
		return nil, err
	}
	iv, ok, err := s.strToIntBase(s.strOf(args[0]), int(base))
	if err != nil {
		return nil, err
	}
	if !ok {
		return []Value{NilValue()}, nil
	}
	return []Value{IntValue(iv)}, nil
}

func nativeSelect(s *State, args []Value) ([]Value, error) {
	if len(args) > 0 && args[0].IsString() && strings.HasPrefix(s.strOf(args[0]), "#") {
		return []Value{IntValue(int64(len(args) - 1))}, nil
	}
	idx, err := s.CheckInt(args, 1)
	if err != nil {
		return nil, err
	}
	n := int64(len(args) - 1)
	if idx < 0 {
		idx = n + idx + 1
	}
	if err := s.ArgCheck(idx >= 1, 1, "index out of range"); err != nil {
		return nil, err
	}
	if idx > n {
		return nil, nil
	}
	return args[idx:], nil
}

func nativeRawGet(s *State, args []Value) ([]Value, error) {
	if err := s.CheckType(args, 1, TypeTable); err != nil {
		return nil, err
	}
	if err := s.CheckAny(args, 2); err != nil {
		return nil, err
	}
	t := s.asTable(args[0])
	if err := s.ensureLookupKeyHash(t, args[1]); err != nil {
		return nil, err
	}
	return []Value{t.RawGet(s, args[1])}, nil
}

func nativeRawSet(s *State, args []Value) ([]Value, error) {
	if err := s.CheckType(args, 1, TypeTable); err != nil {
		return nil, err
	}
	if err := s.CheckAny(args, 2); err != nil {
		return nil, err
	}
	if err := s.CheckAny(args, 3); err != nil {
		return nil, err
	}
	if err := s.asTable(args[0]).RawSet(s, args[1], args[2]); err != nil {
		return nil, err
	}
	return []Value{args[0]}, nil
}

func nativeRawEqual(s *State, args []Value) ([]Value, error) {
	if err := s.CheckAny(args, 1); err != nil {
		return nil, err
	}
	if err := s.CheckAny(args, 2); err != nil {
		return nil, err
	}
	eq, err := s.rawEqual(args[0], args[1])
	if err != nil {
		return nil, err
	}
	return []Value{BoolValue(eq)}, nil
}

func nativeRawLen(s *State, args []Value) ([]Value, error) {
	v := argAt(args, 1)
	if err := s.ArgExpected(v.IsTable() || v.IsString(), args, 1, "table or string"); err != nil {
		return nil, err
	}
	if v.IsTable() {
		return []Value{IntValue(s.asTable(v).Len(s))}, nil
	}
	return []Value{IntValue(int64(s.strLen(s.asString(v))))}, nil
}

func nativeSetMetatable(s *State, args []Value) ([]Value, error) {
	if err := s.CheckType(args, 1, TypeTable); err != nil {
		return nil, err
	}
	// Per Lua 5.5 lbaselib.c:luaB_setmetatable: check argument #2 type BEFORE checking __metatable protection.
	arg2 := argAt(args, 2)
	if err := s.ArgExpected(arg2.IsNil() || arg2.IsTable(), args, 2, "nil or table"); err != nil {
		return nil, err
	}
	t := s.asTable(args[0])
	if mt := t.Metatable(s); mt != nil && !mt.RawGetStr(s, s.intern.Intern("__metatable")).IsNil() {
		return nil, s.Errorf("cannot change a protected metatable")
	}
	if arg2.IsNil() {
		s.SetMetatable(t, nil)
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
		return []Value{args[0]}, nil
	}
	s.SetMetatable(t, s.asTable(arg2))
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{args[0]}, nil
}

func nativeGetMetatable(s *State, args []Value) ([]Value, error) {
	if err := s.CheckAny(args, 1); err != nil {
		return nil, err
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
	if err := s.CheckType(args, 1, TypeTable); err != nil {
		return nil, err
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
	if err := s.CheckAny(args, 1); err != nil {
		return nil, err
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
	return []Value{staticNativeValue(stdBuiltinNext.staticIdx), args[0], NilValue(), NilValue()}, nil
}

func nativeIPairsIter(s *State, args []Value) ([]Value, error) {
	i, err := s.CheckInt(args, 2)
	if err != nil {
		return nil, err
	}
	ni := i + 1
	target := NilValue()
	if len(args) >= 1 {
		target = args[0]
	}
	var v Value
	if target.IsTable() {
		t := s.asTable(target)
		v = t.RawGetInt(s, ni)
		if v.IsNil() && t.hasMeta() {
			v, err = s.finishGet(target, IntValue(ni))
			if err != nil {
				return nil, err
			}
		}
	} else {
		v, err = s.finishGet(target, IntValue(ni))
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
	if err := s.CheckAny(args, 1); err != nil {
		return nil, err
	}
	return []Value{staticNativeValue(stdBuiltinIPairsIter.staticIdx), args[0], IntValue(0)}, nil
}

// --- math ---

func nativeMathFloor(s *State, args []Value) ([]Value, error) {
	if len(args) > 0 && args[0].isInt() {
		return []Value{args[0]}, nil
	}
	f, err := s.CheckNumber(args, 1)
	if err != nil {
		return nil, err
	}
	fl := math.Floor(f)
	if i, ok := FloatToIntExact(fl); ok {
		return []Value{IntValue(i)}, nil
	}
	return []Value{FloatValue(fl)}, nil
}

func nativeMathCeil(s *State, args []Value) ([]Value, error) {
	if len(args) > 0 && args[0].isInt() {
		return []Value{args[0]}, nil
	}
	f, err := s.CheckNumber(args, 1)
	if err != nil {
		return nil, err
	}
	cl := math.Ceil(f)
	if i, ok := FloatToIntExact(cl); ok {
		return []Value{IntValue(i)}, nil
	}
	return []Value{FloatValue(cl)}, nil
}

func nativeMathAbs(s *State, args []Value) ([]Value, error) {
	if len(args) > 0 && args[0].isInt() {
		x := args[0].intVal()
		if x < 0 {
			x = -x
		}
		return []Value{IntValue(x)}, nil
	}
	f, err := s.CheckNumber(args, 1)
	if err != nil {
		return nil, err
	}
	return []Value{FloatValue(math.Abs(f))}, nil
}

func nativeMathSqrt(s *State, args []Value) ([]Value, error) {
	f, err := s.CheckNumber(args, 1)
	if err != nil {
		return nil, err
	}
	return []Value{FloatValue(math.Sqrt(f))}, nil
}

func nativeMathSin(s *State, args []Value) ([]Value, error) {
	f, err := s.CheckNumber(args, 1)
	if err != nil {
		return nil, err
	}
	return []Value{FloatValue(math.Sin(f))}, nil
}

func nativeMathCos(s *State, args []Value) ([]Value, error) {
	f, err := s.CheckNumber(args, 1)
	if err != nil {
		return nil, err
	}
	return []Value{FloatValue(math.Cos(f))}, nil
}

func nativeMathUnaryFloat(fn func(float64) float64) func(*State, []Value) ([]Value, error) {
	return func(s *State, args []Value) ([]Value, error) {
		f, err := s.CheckNumber(args, 1)
		if err != nil {
			return nil, err
		}
		return []Value{FloatValue(fn(f))}, nil
	}
}

func nativeMathAtan(s *State, args []Value) ([]Value, error) {
	y, err := s.CheckNumber(args, 1)
	if err != nil {
		return nil, err
	}
	if len(args) >= 2 && !args[1].IsNil() {
		x, err := s.CheckNumber(args, 2)
		if err != nil {
			return nil, err
		}
		return []Value{FloatValue(math.Atan2(y, x))}, nil
	}
	return []Value{FloatValue(math.Atan(y))}, nil
}

func nativeMathLog(s *State, args []Value) ([]Value, error) {
	x, err := s.CheckNumber(args, 1)
	if err != nil {
		return nil, err
	}
	if len(args) >= 2 && !args[1].IsNil() {
		b, err := s.CheckNumber(args, 2)
		if err != nil {
			return nil, err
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
	if len(args) >= 2 && BothInt(args[0], args[1]) {
		b := args[1].intVal()
		if err := s.ArgCheck(b != 0, 2, "zero"); err != nil {
			return nil, err
		}
		if b == -1 {
			return []Value{IntValue(0)}, nil
		}
		return []Value{IntValue(args[0].intVal() % b)}, nil
	}
	x, err := s.CheckNumber(args, 1)
	if err != nil {
		return nil, err
	}
	y, err := s.CheckNumber(args, 2)
	if err != nil {
		return nil, err
	}
	return []Value{FloatValue(math.Mod(x, y))}, nil
}

func nativeMathModf(s *State, args []Value) ([]Value, error) {
	if len(args) > 0 && args[0].isInt() {
		return []Value{args[0], FloatValue(0)}, nil
	}
	f, err := s.CheckNumber(args, 1)
	if err != nil {
		return nil, err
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
	f, err := s.CheckNumber(args, 1)
	if err != nil {
		return nil, err
	}
	m, e := math.Frexp(f)
	return []Value{FloatValue(m), IntValue(int64(e))}, nil
}

func nativeMathLdexp(s *State, args []Value) ([]Value, error) {
	m, err := s.CheckNumber(args, 1)
	if err != nil {
		return nil, err
	}
	e, err := s.CheckInt(args, 2)
	if err != nil {
		return nil, err
	}
	return []Value{FloatValue(math.Ldexp(m, int(e)))}, nil
}

func nativeMathMin(s *State, args []Value) ([]Value, error) {
	if err := s.CheckAny(args, 1); err != nil {
		return nil, err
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
	if err := s.CheckAny(args, 1); err != nil {
		return nil, err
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
	if err := s.CheckAny(args, 1); err != nil {
		return nil, err
	}
	if i, ok := args[0].toInt(); ok {
		return []Value{IntValue(i)}, nil
	}
	if args[0].IsString() {
		iv, fv, isInt, ok, err := s.strToNum(s.strOf(args[0]))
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
	if err := s.CheckAny(args, 1); err != nil {
		return nil, err
	}
	if args[0].isInt() {
		return []Value{StringValue(s.intern.Intern("integer"))}, nil
	}
	if args[0].IsFloat() {
		return []Value{StringValue(s.intern.Intern("float"))}, nil
	}
	return []Value{NilValue()}, nil
}

func nativeMathUlt(s *State, args []Value) ([]Value, error) {
	a, err := s.CheckInt(args, 1)
	if err != nil {
		return nil, err
	}
	b, err := s.CheckInt(args, 2)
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
	var lo, hi int64
	switch len(args) {
	case 1:
		u, err := s.CheckInt(args, 1)
		if err != nil {
			return nil, err
		}
		if u == 0 {
			return []Value{IntValue(int64(r))}, nil
		}
		lo, hi = 1, u
	case 2:
		var err error
		lo, err = s.CheckInt(args, 1)
		if err != nil {
			return nil, err
		}
		hi, err = s.CheckInt(args, 2)
		if err != nil {
			return nil, err
		}
	default:
		return nil, s.Errorf("wrong number of arguments")
	}
	if err := s.ArgCheck(lo <= hi, 1, "interval is empty"); err != nil {
		return nil, err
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

func makeRandomSeed(_ *State) uint64 {
	return rand.Uint64()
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
		v, err := s.CheckInt(args, 1)
		if err != nil {
			return nil, err
		}
		v2, err := s.OptInt(args, 2, 0)
		if err != nil {
			return nil, err
		}
		x = uint64(v)
		y = uint64(v2)
	}
	s.seedRNG(x, y)
	return []Value{IntValue(int64(x)), IntValue(int64(y))}, nil
}

// --- table ---

func nativeTableCreate(s *State, args []Value) ([]Value, error) {
	const maxCInt = (1 << 31) - 1
	nseq, err := s.CheckInt(args, 1)
	if err != nil {
		return nil, err
	}
	if err := s.ArgCheck(0 <= nseq && nseq <= maxCInt, 1, "out of range"); err != nil {
		return nil, err
	}
	nrec, err := s.OptInt(args, 2, 0)
	if err != nil {
		return nil, err
	}
	if err := s.ArgCheck(0 <= nrec && nrec <= maxCInt, 2, "out of range"); err != nil {
		return nil, err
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

// checkTab mirrors Lua 5.5 ltablib.c:checktab, verifying that args[narg-1] is a table or
// has a metatable defining the required raw metamethods (strings satisfy tabL natively).
func (s *State) checkTab(args []Value, narg int, what int) error {
	v := argAt(args, narg)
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
	return s.TypeErrorVal(narg, v, "table")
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
	return s.finishSet(v, IntValue(idx), val)
}

func nativeTableInsert(s *State, args []Value) ([]Value, error) {
	if len(args) > 0 && args[0].IsTable() && !s.asTable(args[0]).hasMeta() {
		if len(args) < 2 || len(args) > 3 {
			return nil, s.Errorf("wrong number of arguments to 'insert'")
		}
		t := s.asTable(args[0])
		e := t.Len(s) + 1
		if len(args) == 2 {
			t.RawSetInt(s, e, args[1])
			return nil, s.ConsumeMemErr()
		}
		pos, err := s.CheckInt(args, 2)
		if err != nil {
			return nil, err
		}
		if err := s.ArgCheck(uint64(pos-1) < uint64(e), 2, "position out of bounds"); err != nil {
			return nil, err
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
	if err := s.checkTab(args, 1, tabRW|tabL); err != nil {
		return nil, err
	}
	n, err := s.LenInt(args[0])
	if err != nil {
		return nil, err
	}
	if len(args) < 2 || len(args) > 3 {
		return nil, s.Errorf("wrong number of arguments to 'insert'")
	}
	e := n + 1
	if len(args) == 2 {
		return nil, s.tableSetInt(args[0], e, args[1])
	}
	pos, err := s.CheckInt(args, 2)
	if err != nil {
		return nil, err
	}
	if err := s.ArgCheck(uint64(pos-1) < uint64(e), 2, "position out of bounds"); err != nil {
		return nil, err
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
	cancelFn := s.nativeCancelFunc()
	if len(args) > 0 && args[0].IsTable() && !s.asTable(args[0]).hasMeta() {
		t := s.asTable(args[0])
		size := t.Len(s)
		pos, err := s.OptInt(args, 2, size)
		if err != nil {
			return nil, err
		}
		if pos != size {
			if err := s.ArgCheck(uint64(pos-1) <= uint64(size), 2, "position out of bounds"); err != nil {
				return nil, err
			}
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
	if err := s.checkTab(args, 1, tabRW|tabL); err != nil {
		return nil, err
	}
	size, err := s.LenInt(args[0])
	if err != nil {
		return nil, err
	}
	pos, err := s.OptInt(args, 2, size)
	if err != nil {
		return nil, err
	}
	if pos != size {
		if err := s.ArgCheck(uint64(pos-1) <= uint64(size), 2, "position out of bounds"); err != nil {
			return nil, err
		}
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
	rawFast := len(args) > 0 && args[0].IsTable() && !s.asTable(args[0]).hasMeta()
	var defaultLast int64
	if !rawFast {
		if err := s.checkTab(args, 1, tabR|tabL); err != nil {
			return nil, err
		}
		var err error
		defaultLast, err = s.LenInt(args[0])
		if err != nil {
			return nil, err
		}
	}
	sep, err := s.OptString(args, 2, "")
	if err != nil {
		return nil, err
	}
	i, err := s.OptInt(args, 3, 1)
	if err != nil {
		return nil, err
	}
	if rawFast && (len(args) < 4 || args[3].IsNil()) {
		defaultLast = s.asTable(args[0]).Len(s)
	}
	j, err := s.OptInt(args, 4, defaultLast)
	if err != nil {
		return nil, err
	}
	var b Buffer
	b.init(s)
	defer b.Close()
	var t *Table
	if rawFast {
		t = s.asTable(args[0])
	}
	cancelFn := s.nativeCancelFunc()
	var iterCount int64
	for k := i; k <= j; k++ {
		if cancelFn != nil && (iterCount&1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
		iterCount++
		if k > i && sep != "" {
			if _, err := b.WriteString(sep); err != nil {
				return nil, err
			}
		}
		var v Value
		if rawFast {
			v = t.RawGetInt(s, k)
		} else {
			var err error
			v, err = s.tableGetInt(args[0], k)
			if err != nil {
				return nil, err
			}
		}
		if !v.IsString() && !v.IsNumber() {
			return nil, s.Errorf("invalid value (%s) at index %d in table for 'concat'", v.TypeName(), k)
		}
		if err := b.AddValue(v); err != nil {
			return nil, err
		}
		if k == math.MaxInt64 {
			break
		}
	}
	v, err := b.Result()
	if err != nil {
		return nil, err
	}
	return []Value{v}, nil
}

func nativeTableMove(s *State, args []Value) ([]Value, error) {
	// Exact ltablib.c:tmove order: check integer args #2, #3, #4 BEFORE checktab(1) and checktab(tt).
	f, err := s.CheckInt(args, 2)
	if err != nil {
		return nil, err
	}
	e, err := s.CheckInt(args, 3)
	if err != nil {
		return nil, err
	}
	tpos, err := s.CheckInt(args, 4)
	if err != nil {
		return nil, err
	}
	dstArg := 1
	if len(args) >= 5 && !args[4].IsNil() {
		dstArg = 5
	}
	if err := s.checkTab(args, 1, tabR); err != nil {
		return nil, err
	}
	if err := s.checkTab(args, dstArg, tabW); err != nil {
		return nil, err
	}
	src := args[0]
	dst := args[dstArg-1]
	if e >= f {
		if err := s.ArgCheck(f > 0 || e < math.MaxInt64+f, 3, "too many elements to move"); err != nil {
			return nil, err
		}
		n := e - f + 1
		if err := s.ArgCheck(tpos <= math.MaxInt64-n+1, 4, "destination wrap around"); err != nil {
			return nil, err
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

func nativeTableUnpack(s *State, args []Value) ([]Value, error) {
	rawFast := len(args) > 0 && args[0].IsTable() && !s.asTable(args[0]).hasMeta()
	var defaultLen int64
	if !rawFast {
		if err := s.checkTab(args, 1, tabR|tabL); err != nil {
			return nil, err
		}
		var err error
		defaultLen, err = s.LenInt(args[0])
		if err != nil {
			return nil, err
		}
	}
	i, err := s.OptInt(args, 2, 1)
	if err != nil {
		return nil, err
	}
	if rawFast && (len(args) < 3 || args[2].IsNil()) {
		defaultLen = s.asTable(args[0]).Len(s)
	}
	j, err := s.OptInt(args, 3, defaultLen)
	if err != nil {
		return nil, err
	}
	if i > j {
		return nil, nil
	}
	// Check unsigned range and active thread stack budget (LUAI_MAXSTACK, RC26).
	un := uint64(j) - uint64(i)
	if un >= uint64(maxStackSlots) {
		return nil, s.Errorf("too many results to unpack")
	}
	n := int(un) + 1
	if s.memCtrl {
		if err := s.checkMem(int64(n) * 16); err != nil {
			return nil, err
		}
	}
	if err := s.checkStackErr(n, "too many results to unpack"); err != nil {
		return nil, err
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
	if err := s.checkTab(args, 1, tabRW|tabL); err != nil {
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
	n64, err := s.LenInt(args[0])
	if err != nil {
		return nil, err
	}
	if n64 <= 1 {
		return nil, nil
	}
	if err := s.ArgCheck(n64 < math.MaxInt32, 1, "array too big"); err != nil {
		return nil, err
	}
	n := int(n64)
	if hasComp {
		if err := s.CheckType(args, 2, TypeFunction); err != nil {
			return nil, err
		}
	}
	// Root temporary in-flight elements right after table.sort's 2 arg slots (tbl, comp)
	// matching PUC-Rio ltablib.c:lua_settop(L, 2) + lua_geti stack layout (RC12 gl.C & sl.C).
	th := s.cur()
	savedTop := th.top
	sortBase := -1
	baseTop := s.liveStackTop(th)
	if th.nframe > 0 {
		if cf := &th.framesSlice(s.arena)[th.nframe-1]; cf.kind == frameNative {
			sortBase = cf.base
			baseTop = sortBase + 2
		}
	}
	const sortTmpSlots = 3
	if err := th.ensureStack(s, baseTop+sortTmpSlots+16); err != nil {
		return nil, err
	}
	if sortBase >= 0 && len(args) < 2 {
		th.stackSlice(s.arena)[sortBase+1] = NilValue()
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
	curTbl := func() Value {
		if sortBase >= 0 {
			return th.stackSlice(s.arena)[sortBase]
		}
		return args[0]
	}
	curComp := func() Value {
		if sortBase >= 0 {
			return th.stackSlice(s.arena)[sortBase+1]
		}
		return args[1]
	}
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
		return s.tableGetInt(curTbl(), int64(idx))
	}
	setIdx := func(idx int, v Value) error {
		if err := checkCancel(); err != nil {
			return err
		}
		th.top = baseTop + sortTmpSlots
		return s.tableSetInt(curTbl(), int64(idx), v)
	}
	comp := func(a, b Value, liveSlots int) (bool, error) {
		if err := checkCancel(); err != nil {
			return false, err
		}
		th.top = baseTop + liveSlots
		if hasComp {
			res, err := s.call2OnThread(th, curComp(), a, b)
			if err != nil {
				return false, err
			}
			return !res.isFalsy(), nil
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
				lt, err := comp(ai, th.stackSlice(s.arena)[slot0], 2)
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
				lt, err := comp(th.stackSlice(s.arena)[slot0], aj, 3)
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
			lt, err := comp(aUp, aLo, 2)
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
			lt, err = comp(aP, aLo, 2)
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
				lt, err = comp(aUp, aP, 2)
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

// strPosRelatI mirrors lstrlib.c:posrelatI (negative counts from end; clips to [1, inf)).
func strPosRelatI(pos int64, l int) uint64 {
	if pos > 0 {
		return uint64(pos)
	}
	if pos == 0 || pos < -int64(l) {
		return 1
	}
	return uint64(int64(l) + pos + 1)
}

// strClampEndPos mirrors lstrlib.c:getendpos (clips to [0, l]).
func strClampEndPos(pos int64, l int) uint64 {
	if pos > int64(l) {
		return uint64(l)
	}
	if pos >= 0 {
		return uint64(pos)
	}
	if pos < -int64(l) {
		return 0
	}
	return uint64(int64(l) + pos + 1)
}

func nativeStringLen(s *State, args []Value) ([]Value, error) {
	str, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	return []Value{IntValue(int64(len(str)))}, nil
}

func nativeStringByte(s *State, args []Value) ([]Value, error) {
	str, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	l := len(str)
	pi, err := s.OptInt(args, 2, 1)
	if err != nil {
		return nil, err
	}
	posi := strPosRelatI(pi, l)
	pe, err := s.OptInt(args, 3, pi)
	if err != nil {
		return nil, err
	}
	pose := strClampEndPos(pe, l)
	if posi > pose {
		return nil, nil
	}
	if pose-posi >= uint64(math.MaxInt32) {
		return nil, s.auxError("string slice too long")
	}
	count := int(pose-posi) + 1
	if count > maxStackSlots {
		return nil, s.auxError("stack overflow (string slice too long)")
	}
	if err := s.CheckStackMsg(count, "string slice too long"); err != nil {
		return nil, err
	}
	if s.memCtrl {
		if err := s.checkMem(int64(count) * 16); err != nil {
			return nil, err
		}
	}
	cancelFn := s.nativeCancelFunc()
	if cancelFn == nil {
		out := make([]Value, count)
		base := int(posi) - 1
		for k := range count {
			out[k] = IntValue(int64(str[base+k]))
		}
		return out, nil
	}
	out := make([]Value, 0, min(count, 1024))
	base := int(posi) - 1
	for k := range count {
		if ((k + 1) & 1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
		out = append(out, IntValue(int64(str[base+k])))
	}
	return out, nil
}

func nativeStringChar(s *State, args []Value) ([]Value, error) {
	var b Buffer
	b.init(s)
	defer b.Close()
	p, err := b.PrepSize(len(args))
	if err != nil {
		return nil, err
	}
	cancelFn := s.nativeCancelFunc()
	for i := range args {
		if cancelFn != nil && ((i+1)&1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
		v, err := s.CheckInt(args, i+1)
		if err != nil {
			return nil, err
		}
		if err := s.ArgCheck(uint64(v) <= 255, i+1, "value out of range"); err != nil {
			return nil, err
		}
		p[i] = byte(v)
	}
	v, err := b.ResultSize(len(args))
	if err != nil {
		return nil, err
	}
	return []Value{v}, nil
}

func nativeStringSub(s *State, args []Value) ([]Value, error) {
	str, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	l := len(str)
	pi, err := s.CheckInt(args, 2)
	if err != nil {
		return nil, err
	}
	start := strPosRelatI(pi, l)
	pe, err := s.OptInt(args, 3, -1)
	if err != nil {
		return nil, err
	}
	end := strClampEndPos(pe, l)
	if start > end {
		return []Value{StringValue(s.intern.Intern(""))}, nil
	}
	sub := str[start-1 : end]
	if len(sub) == l && args[0].IsString() {
		return []Value{args[0]}, nil
	}
	if len(sub) > maxShortStringLen && len(sub) < l {
		if s.memCtrl {
			if err := s.checkMem(stringAllocBytes(int64(len(sub)))); err != nil {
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
	str, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	n, err := s.CheckInt(args, 2)
	if err != nil {
		return nil, err
	}
	sep, err := s.OptString(args, 3, "")
	if err != nil {
		return nil, err
	}
	if n <= 0 {
		return []Value{StringValue(s.intern.Intern(""))}, nil
	}
	l := uint64(len(str))
	ls := uint64(len(sep))
	if l+ls < l || l+ls > uint64(maxLuaSize)/uint64(n) {
		return nil, s.auxError("resulting string too large")
	}
	totallen := uint64(n)*(l+ls) - ls
	if totallen == 0 {
		return []Value{StringValue(s.intern.Intern(""))}, nil
	}
	var b Buffer
	b.init(s)
	defer b.Close()
	p, err := b.PrepSize(int(totallen))
	if err != nil {
		return nil, err
	}
	cancelFn := s.nativeCancelFunc()
	if cancelFn == nil {
		if ls == 0 {
			written := copy(p, str)
			for written < len(p) {
				written += copy(p[written:], p[:written])
			}
		} else {
			off := 0
			for i := int64(0); i < n-1; i++ {
				off += copy(p[off:], str)
				off += copy(p[off:], sep)
			}
			copy(p[off:], str)
		}
	} else {
		const repPollBytes = 262144
		if len(p) <= repPollBytes {
			if s.ctx != nil {
				if cerr := s.ctx.Err(); cerr != nil {
					s.abortErr = cerr
					return nil, cerr
				}
			}
		}
		off := 0
		work := 0
		writePart := func(chunk string) error {
			for pos := 0; pos < len(chunk); {
				rem := repPollBytes - (work & (repPollBytes - 1))
				end := min(pos+rem, len(chunk))
				off += copy(p[off:], chunk[pos:end])
				work += end - pos
				pos = end
				if (work & (repPollBytes - 1)) == 0 {
					if cerr := cancelFn(); cerr != nil {
						return cerr
					}
				}
			}
			return nil
		}
		if ls == 0 {
			written := 0
			for written < len(p) {
				if written == 0 {
					if err := writePart(str); err != nil {
						return nil, err
					}
					written = off
					continue
				}
				step := min(written, min(len(p)-written, repPollBytes))
				copy(p[written:written+step], p[:step])
				written += step
				work += step
				if work >= repPollBytes {
					work -= repPollBytes
					if cerr := cancelFn(); cerr != nil {
						return nil, cerr
					}
				}
			}
		} else {
			for i := int64(0); i < n-1; i++ {
				if err := writePart(str); err != nil {
					return nil, err
				}
				if err := writePart(sep); err != nil {
					return nil, err
				}
			}
			if err := writePart(str); err != nil {
				return nil, err
			}
		}
	}
	v, err := b.ResultSize(int(totallen))
	if err != nil {
		return nil, err
	}
	return []Value{v}, nil
}

func nativeStringReverse(s *State, args []Value) ([]Value, error) {
	str, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	last := len(str) - 1
	return s.mapStringChunks(args[0], str, func(dst []byte, off int) {
		for i := range dst {
			dst[i] = str[last-off-i]
		}
	})
}

// nativeStringLower and nativeStringUpper map ASCII only, as the C locale does
// (Lua 5.5 default).
func nativeStringLower(s *State, args []Value) ([]Value, error) {
	str, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	return s.mapStringChunks(args[0], str, func(dst []byte, off int) {
		for i := range dst {
			c := str[off+i]
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			dst[i] = c
		}
	})
}

func nativeStringUpper(s *State, args []Value) ([]Value, error) {
	str, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	return s.mapStringChunks(args[0], str, func(dst []byte, off int) {
		for i := range dst {
			c := str[off+i]
			if 'a' <= c && c <= 'z' {
				c -= 'a' - 'A'
			}
			dst[i] = c
		}
	})
}

// mapStringChunks builds a len(src)-byte result in a vm.Buffer by calling fill on
// successive 64 KiB windows (off is the window's offset), polling cancellation between
// windows, and returning the resulting Lua string.
func (s *State) mapStringChunks(srcVal Value, src string, fill func(dst []byte, off int)) ([]Value, error) {
	if s.memCtrl && srcVal.IsString() {
		mark := s.PinTempMark()
		s.PinTemp(srcVal)
		defer s.UnpinTemp(mark)
	}
	var b Buffer
	b.init(s)
	defer b.Close()
	dst, err := b.PrepSize(len(src))
	if err != nil {
		return nil, err
	}
	cancelFn := s.nativeCancelFunc()
	for off := 0; off < len(dst); off += strCloneCancelChunk {
		if cancelFn != nil && off > 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
		fill(dst[off:min(off+strCloneCancelChunk, len(dst))], off)
	}
	v, err := b.ResultSize(len(src))
	if err != nil {
		return nil, err
	}
	return []Value{v}, nil
}

func nativeOSClock(s *State, _ []Value) ([]Value, error) {
	if cpu, ok := processCPUTime(); ok {
		return []Value{FloatValue(cpu)}, nil
	}
	return []Value{FloatValue(time.Since(s.startTime).Seconds())}, nil
}
