package vm

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"strings"
	"time"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/luastdlib"
)

func (s *State) registerStaticFunc(tbl *Table, nf *NativeFunc) {
	if s.memExceeded {
		return
	}
	val := s.allocStaticNative(nf)
	if val.IsNil() {
		return
	}
	str1, err := s.InternKey(nf.Name)
	if err != nil {
		s.memExceeded = true
		return
	}
	tbl.rawSetStr(s, str1, val)
}

func (s *State) registerStaticFuncs(tbl *Table, funcs []NativeFunc) {
	for i := range funcs {
		if s.memExceeded {
			return
		}
		s.registerStaticFunc(tbl, &funcs[i])
	}
}

func (s *State) setStaticFunc(obj Value, nf *NativeFunc) error {
	val, err := s.staticNative(nf)
	if err != nil {
		return err
	}
	return s.tableSetField(obj, nf.Name, val)
}

func (s *State) setStaticFuncs(obj Value, funcs []NativeFunc) error {
	for i := range funcs {
		if err := s.setStaticFunc(obj, &funcs[i]); err != nil {
			return err
		}
	}
	return nil
}

// makeStringArith mirrors PUC-Rio lstrlib.c:arith / trymt for string arithmetic metamethods,
// preserving stack-top semantics when called directly with 1 or 2 arguments (lstrlib.c:259-296).
func makeStringArith(op ArithOp, name string) func(*State, []Value) ([]Value, error) {
	tm := TMAdd + TM(op)
	return func(st *State, args []Value) ([]Value, error) {
		a, b := NilValue(), NilValue()
		if len(args) > 0 {
			a = args[0]
		}
		if len(args) > 1 {
			b = args[1]
		}
		// Match lstrlib.c:291: tonum(L, 1) pushes n1 at slot 2 when only 1 argument was passed,
		// so tonum(L, 2) reads that newly pushed n1; lua_arith(L, LUA_OPUNM) then negates top (n2).
		n1 := st.coerceNumber(a)
		if n1.IsNumber() {
			n2 := n1
			if len(args) != 1 {
				n2 = st.coerceNumber(b)
			}
			if n2.IsNumber() {
				if op == ArithUnm {
					n1 = n2
				}
				res, err := st.arith(op, n1, n2)
				if err != nil {
					return nil, err
				}
				return []Value{res}, nil
			}
		}
		if !b.IsString() {
			if mt := st.getMetatableOf(b); mt != nil {
				other, gerr := st.getMetafieldTMIn(b, mt, tm)
				if gerr != nil {
					return nil, gerr
				}
				if !other.IsNil() {
					res, err := st.call1Meta2(other, a, b)
					if err != nil {
						return nil, err
					}
					return []Value{res}, nil
				}
			}
		}
		return nil, fmt.Errorf("attempt to %s a '%s' with a '%s'", name, a.TypeName(), b.TypeName())
	}
}

var stdStringMetaFuncs = [...]NativeFunc{
	{Name: "__add", Fn: makeStringArith(ArithAdd, "add")},
	{Name: "__sub", Fn: makeStringArith(ArithSub, "sub")},
	{Name: "__mul", Fn: makeStringArith(ArithMul, "mul")},
	{Name: "__mod", Fn: makeStringArith(ArithMod, "mod")},
	{Name: "__pow", Fn: makeStringArith(ArithPow, "pow")},
	{Name: "__div", Fn: makeStringArith(ArithDiv, "div")},
	{Name: "__idiv", Fn: makeStringArith(ArithIDiv, "idiv")},
	{Name: "__unm", Fn: makeStringArith(ArithUnm, "unm")},
}

// initStringArithMetamethods installs Lua 5.4/5.5 string-to-number arithmetic metamethods
// on the string metatable (stateless so they are safe in the frozen stdlib template).
func (s *State) initStringArithMetamethods(mt *Table) {
	s.registerStaticFuncs(mt, stdStringMetaFuncs[:])
}

func isTerminalPrintWriter(w io.Writer) bool {
	if w == io.Discard {
		return true
	}
	switch w.(type) {
	case *os.File, *bytes.Buffer, *strings.Builder:
		return true
	default:
		return false
	}
}

func (s *State) hasNoStringToString() bool {
	return s.stringMetaRef == arena.NullRef ||
		arena.AsSmall[Table](s.arena, s.stringMetaRef).RawGetStr(s, s.intern.tms[TMToString]).IsNil()
}

func nativePrint(s *State, args []Value) ([]Value, error) {
	w := s.out
	bufW, isBuf := w.(*bufio.Writer)
	terminal := !isBuf && isTerminalPrintWriter(w)
	noStrMeta := s.hasNoStringToString()
	mayHaveRunLua := false
	for i := range args {
		a := args[i]
		if mayHaveRunLua {
			a = s.nativeArgSlot(i, a)
			noStrMeta = s.hasNoStringToString()
		}
		var str string
		var val Value
		if noStrMeta && a.IsString() && !s.gcNeedsCheck() {
			str = s.strVal(a)
			val = a
		} else {
			var err error
			str, val, err = s.toStringSlot(a, i)
			if err != nil {
				return nil, err
			}
			mayHaveRunLua = true
		}
		if isBuf {
			need := len(str)
			if i > 0 {
				need++
			}
			if bufW.Available() >= need {
				if i > 0 {
					_ = bufW.WriteByte('\t')
				}
				_, _ = bufW.WriteString(str)
				continue
			}
		} else if terminal {
			if w != io.Discard {
				if i > 0 {
					_, _ = io.WriteString(w, "\t")
				}
				s.writeLuaOutput(w, str)
			}
			continue
		}
		var pin tempPin
		if val.IsGCObject() {
			pin = s.pinTempValues(val, NilValue(), NilValue())
		}
		if i > 0 {
			if isBuf {
				_ = s.writeBufioOutput(bufW, "\t")
			} else {
				_, _ = io.WriteString(w, "\t")
			}
			if s.IsClosed() || s.closeDeferred {
				pin.unpin(s)
				return nil, ErrStateClosed
			}
		}
		s.writeLuaOutput(w, str)
		pin.unpin(s)
		if s.IsClosed() || s.closeDeferred {
			return nil, ErrStateClosed
		}
		mayHaveRunLua = true
	}
	if isBuf {
		_ = s.writeBufioOutput(bufW, "\n")
	} else if w != io.Discard {
		_, _ = io.WriteString(w, "\n")
	}
	return nil, nil
}

// setNativeFrameTop mirrors lua_settop(L, n) on the active frameNative,
// clearing truncated slots or nil-padding upward while preserving stack headroom
// and updating the high-water mark so dead-coroutine inspection, return hooks,
// and GC observe the exact Lua 5.5 stack boundary.
func (s *State) setNativeFrameTop(n int) error {
	th := s.cur()
	if th == nil || th.nframe == 0 {
		return nil
	}
	cf := &th.framesSlice(s.arena)[th.nframe-1]
	if cf.kind != frameNative {
		return nil
	}
	newTop := cf.base + n
	if err := th.ensureStack(s, newTop+4); err != nil {
		return err
	}
	st := th.stackSlice(s.arena)
	if th.top > newTop {
		if end := min(th.top, len(st)); newTop < end {
			fillNil(st[newTop:end])
		}
	} else if th.top < newTop {
		fillNil(st[th.top:newTop])
	}
	th.top = newTop
	th.noteStack(newTop)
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
		return nil, s.badArgErr(1, "value expected")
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

func nativeError(s *State, args []Value) ([]Value, error) {
	lv, err := s.optIntArg(args, 1, 1)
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
	if err := s.setNativeFrameTop(1); err != nil {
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
	v, err := s.checkAnyArg(args, 0)
	if err != nil {
		return nil, err
	}
	str4, err := s.Intern(v.TypeName())
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(str4)}, nil
}

func nativeToString(s *State, args []Value) ([]Value, error) {
	v, err := s.checkAnyArg(args, 0)
	if err != nil {
		return nil, err
	}
	_, val, err := s.toStringSlot(v, 0)
	if err != nil {
		return nil, err
	}
	return []Value{val}, nil
}

func nativeToNumber(s *State, args []Value) ([]Value, error) {
	if len(args) < 2 || args[1].IsNil() {
		if len(args) == 0 {
			return nil, s.badArgErr(1, "value expected")
		}
		v := args[0]
		if v.IsNumber() {
			return []Value{v}, nil
		}
		n := s.coerceNumber(v)
		if !n.IsNumber() {
			n = NilValue()
		}
		return []Value{n}, nil
	}
	// Exact Lua 5.5 lbaselib.c:102-105 order:
	// 1) checkinteger(#2), 2) checktype(#1, string), 3) range check 2 <= base <= 36.
	base, err := s.checkIntArg(args, 1)
	if err != nil {
		return nil, err
	}
	v, err := s.checkTypeArg(args, 0, TypeString)
	if err != nil {
		return nil, err
	}
	if base < 2 || base > 36 {
		return nil, s.badArgErr(2, "base out of range")
	}
	iv, ok := luastdlib.StrToIntBase(s.strVal(v), int(base))
	if !ok {
		return []Value{NilValue()}, nil
	}
	return []Value{IntValue(iv)}, nil
}

func nativeSelect(s *State, args []Value) ([]Value, error) {
	if len(args) >= 1 && args[0].IsString() && strings.HasPrefix(s.strVal(args[0]), "#") {
		return []Value{IntValue(int64(len(args) - 1))}, nil
	}
	idx, err := s.checkIntArg(args, 0)
	if err != nil {
		return nil, err
	}
	n := int64(len(args) - 1)
	if idx < 0 {
		idx = n + idx + 1
	}
	if idx < 1 {
		return nil, s.badArgErr(1, "index out of range")
	}
	if idx > n {
		return nil, nil
	}
	s.setNativeRetSlot(int(idx))
	return args[idx:], nil
}

func nativeRawGet(s *State, args []Value) ([]Value, error) {
	tblVal, err := s.checkTypeArg(args, 0, TypeTable)
	if err != nil {
		return nil, err
	}
	keyVal, err := s.checkAnyArg(args, 1)
	if err != nil {
		return nil, err
	}
	t := s.asTable(tblVal)
	s.setNativeRetSlot(1)
	return []Value{t.RawGet(s, keyVal)}, nil
}

func nativeRawSet(s *State, args []Value) ([]Value, error) {
	tblVal, err := s.checkTypeArg(args, 0, TypeTable)
	if err != nil {
		return nil, err
	}
	keyVal, err := s.checkAnyArg(args, 1)
	if err != nil {
		return nil, err
	}
	val, err := s.checkAnyArg(args, 2)
	if err != nil {
		return nil, err
	}
	if err := s.asTable(tblVal).RawSet(s, keyVal, val); err != nil {
		return nil, err
	}
	s.setNativeRetSlot(0)
	return []Value{tblVal}, nil
}

func nativeRawEqual(s *State, args []Value) ([]Value, error) {
	a, err := s.checkAnyArg(args, 0)
	if err != nil {
		return nil, err
	}
	b, err := s.checkAnyArg(args, 1)
	if err != nil {
		return nil, err
	}
	return []Value{BoolValue(s.RawEqual(a, b))}, nil
}

func nativeRawLen(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.typeArgErr(1, "table or string", NilValue(), false)
	}
	if args[0].IsTable() {
		return []Value{IntValue(s.asTable(args[0]).Len(s))}, nil
	}
	if args[0].IsString() {
		return []Value{IntValue(int64(s.asString(args[0]).Len))}, nil
	}
	return nil, s.typeArgErr(1, "table or string", args[0], true)
}

func nativeSetMetatable(s *State, args []Value) ([]Value, error) {
	tblVal, err := s.checkTypeArg(args, 0, TypeTable)
	if err != nil {
		return nil, err
	}
	// Per Lua 5.5 lbaselib.c:luaB_setmetatable: check argument #2 type BEFORE checking __metatable protection.
	if len(args) < 2 {
		return nil, s.typeArgErr(2, "nil or table", NilValue(), false)
	}
	if !args[1].IsNil() && !args[1].IsTable() {
		return nil, s.typeArgErr(2, "nil or table", args[1], true)
	}
	t := s.asTable(tblVal)
	if mt := t.Metatable(s); mt != nil {
		prot, err := s.getMetafieldIn(tblVal, mt, "__metatable")
		if err != nil {
			return nil, err
		}
		if !prot.IsNil() {
			return nil, fmt.Errorf("cannot change a protected metatable")
		}
	}
	if args[1].IsNil() {
		s.setMetatable(t, nil)
		if err := s.consumeMemErr(); err != nil {
			return nil, err
		}
		s.setNativeRetSlot(0)
		return []Value{tblVal}, nil
	}
	s.setMetatable(t, s.asTable(args[1]))
	if err := s.consumeMemErr(); err != nil {
		return nil, err
	}
	s.setNativeRetSlot(0)
	return []Value{tblVal}, nil
}

func nativeGetMetatable(s *State, args []Value) ([]Value, error) {
	v, err := s.checkAnyArg(args, 0)
	if err != nil {
		return nil, err
	}
	mt := s.getMetatableOf(v)
	if mt == nil {
		return []Value{NilValue()}, nil
	}
	protected, err := s.getMetafieldIn(v, mt, "__metatable")
	if err != nil {
		return nil, err
	}
	if !protected.IsNil() {
		return []Value{protected}, nil
	}
	return []Value{TableValue(mt)}, nil
}

func nativeNext(s *State, args []Value) ([]Value, error) {
	tblVal, err := s.checkTypeArg(args, 0, TypeTable)
	if err != nil {
		return nil, err
	}
	key := NilValue()
	if len(args) >= 2 {
		key = args[1]
	}
	t := s.asTable(tblVal)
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
	i, err := s.checkIntArg(args, 1)
	if err != nil {
		return nil, err
	}
	ni := i + 1
	obj := NilValue()
	if len(args) >= 1 {
		obj = args[0]
	}
	v, err := s.tableGetInt(obj, ni)
	if err != nil {
		return nil, err
	}
	if v.IsNil() {
		return []Value{NilValue()}, nil
	}
	return []Value{IntValue(ni), v}, nil
}

func nativeIPairs(s *State, args []Value) ([]Value, error) {
	v, err := s.checkAnyArg(args, 0)
	if err != nil {
		return nil, err
	}
	native2, err := s.staticNative(stdIPairsIter)
	if err != nil {
		return nil, err
	}
	return []Value{native2, v, IntValue(0)}, nil
}

// --- math ---

func nativeMathFloor(s *State, args []Value) ([]Value, error) {
	if len(args) > 0 && args[0].IsInt() {
		return []Value{args[0]}, nil
	}
	f, err := s.checkNumArg(args, 0)
	if err != nil {
		return nil, err
	}
	fl := math.Floor(f)
	if i, ok := floatToIntExact(fl); ok {
		return []Value{IntValue(i)}, nil
	}
	return []Value{FloatValue(fl)}, nil
}

func nativeMathCeil(s *State, args []Value) ([]Value, error) {
	if len(args) > 0 && args[0].IsInt() {
		return []Value{args[0]}, nil
	}
	f, err := s.checkNumArg(args, 0)
	if err != nil {
		return nil, err
	}
	cl := math.Ceil(f)
	if i, ok := floatToIntExact(cl); ok {
		return []Value{IntValue(i)}, nil
	}
	return []Value{FloatValue(cl)}, nil
}

func nativeMathAbs(s *State, args []Value) ([]Value, error) {
	if len(args) > 0 && args[0].IsInt() {
		x := args[0].Int()
		if x < 0 {
			x = -x
		}
		return []Value{IntValue(x)}, nil
	}
	f, err := s.checkNumArg(args, 0)
	if err != nil {
		return nil, err
	}
	return []Value{FloatValue(math.Abs(f))}, nil
}

func nativeMathSqrt(s *State, args []Value) ([]Value, error) {
	f, err := s.checkNumArg(args, 0)
	if err != nil {
		return nil, err
	}
	return []Value{FloatValue(math.Sqrt(f))}, nil
}

func nativeMathSin(s *State, args []Value) ([]Value, error) {
	f, err := s.checkNumArg(args, 0)
	if err != nil {
		return nil, err
	}
	return []Value{FloatValue(math.Sin(f))}, nil
}

func nativeMathCos(s *State, args []Value) ([]Value, error) {
	f, err := s.checkNumArg(args, 0)
	if err != nil {
		return nil, err
	}
	return []Value{FloatValue(math.Cos(f))}, nil
}

func nativeMathUnaryFloat(fn func(float64) float64) func(*State, []Value) ([]Value, error) {
	return func(s *State, args []Value) ([]Value, error) {
		f, err := s.checkNumArg(args, 0)
		if err != nil {
			return nil, err
		}
		return []Value{FloatValue(fn(f))}, nil
	}
}

func nativeMathAtan(s *State, args []Value) ([]Value, error) {
	y, err := s.checkNumArg(args, 0)
	if err != nil {
		return nil, err
	}
	x, err := s.optNumArg(args, 1, 1.0)
	if err != nil {
		return nil, err
	}
	if len(args) < 2 || args[1].IsNil() {
		return []Value{FloatValue(math.Atan(y))}, nil
	}
	return []Value{FloatValue(math.Atan2(y, x))}, nil
}

func nativeMathLog(s *State, args []Value) ([]Value, error) {
	x, err := s.checkNumArg(args, 0)
	if err != nil {
		return nil, err
	}
	if len(args) >= 2 && !args[1].IsNil() {
		b, err := s.checkNumArg(args, 1)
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
	if len(args) >= 2 && bothInt(args[0], args[1]) {
		b := args[1].Int()
		if b == 0 {
			return nil, s.badArgErr(2, "zero")
		}
		if b == -1 {
			return []Value{IntValue(0)}, nil
		}
		return []Value{IntValue(args[0].Int() % b)}, nil
	}
	x, err := s.checkNumArg(args, 0)
	if err != nil {
		return nil, err
	}
	y, err := s.checkNumArg(args, 1)
	if err != nil {
		return nil, err
	}
	return []Value{FloatValue(math.Mod(x, y))}, nil
}

func nativeMathModf(s *State, args []Value) ([]Value, error) {
	if len(args) > 0 && args[0].IsInt() {
		return []Value{args[0], FloatValue(0)}, nil
	}
	f, err := s.checkNumArg(args, 0)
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
	if i, ok := floatToIntExact(ip); ok {
		return []Value{IntValue(i), FloatValue(fp)}, nil
	}
	return []Value{FloatValue(ip), FloatValue(fp)}, nil
}

func nativeMathFrexp(s *State, args []Value) ([]Value, error) {
	f, err := s.checkNumArg(args, 0)
	if err != nil {
		return nil, err
	}
	m, e := math.Frexp(f)
	return []Value{FloatValue(m), IntValue(int64(e))}, nil
}

func nativeMathLdexp(s *State, args []Value) ([]Value, error) {
	m, err := s.checkNumArg(args, 0)
	if err != nil {
		return nil, err
	}
	e, err := s.checkIntArg(args, 1)
	if err != nil {
		return nil, err
	}
	return []Value{FloatValue(math.Ldexp(m, int(e)))}, nil
}

func nativeMathMin(s *State, args []Value) ([]Value, error) {
	best, err := s.checkAnyArg(args, 0)
	if err != nil {
		return nil, err
	}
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
	best, err := s.checkAnyArg(args, 0)
	if err != nil {
		return nil, err
	}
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
	v, err := s.checkAnyArg(args, 0)
	if err != nil {
		return nil, err
	}
	if i, ok := s.ToInteger(v); ok {
		return []Value{IntValue(i)}, nil
	}
	return []Value{NilValue()}, nil
}

func nativeMathType(s *State, args []Value) ([]Value, error) {
	v, err := s.checkAnyArg(args, 0)
	if err != nil {
		return nil, err
	}
	if v.IsInt() {
		str7, err := s.Intern("integer")
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(str7)}, nil
	}
	if v.IsFloat() {
		str8, err := s.Intern("float")
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(str8)}, nil
	}
	return []Value{NilValue()}, nil
}

func nativeMathUlt(s *State, args []Value) ([]Value, error) {
	a, err := s.checkIntArg(args, 0)
	if err != nil {
		return nil, err
	}
	b, err := s.checkIntArg(args, 1)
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
		return nil, s.pushLuaErrorString("wrong number of arguments")
	}
	var lo, hi int64
	if len(args) == 1 {
		u, err := s.checkIntArg(args, 0)
		if err != nil {
			return nil, err
		}
		if u == 0 {
			return []Value{IntValue(int64(r))}, nil
		}
		lo, hi = 1, u
	} else {
		var err error
		lo, err = s.checkIntArg(args, 0)
		if err != nil {
			return nil, err
		}
		hi, err = s.checkIntArg(args, 1)
		if err != nil {
			return nil, err
		}
	}
	if lo > hi {
		return nil, s.badArgErr(1, "interval is empty")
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
		v, err := s.checkIntArg(args, 0)
		if err != nil {
			return nil, err
		}
		v2, err := s.optIntArg(args, 1, 0)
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
	nseq, err := s.checkIntArg(args, 0)
	if err != nil {
		return nil, err
	}
	nrec, err := s.optIntArg(args, 1, 0)
	if err != nil {
		return nil, err
	}
	if nseq < 0 || nseq > maxCInt {
		return nil, s.badArgErr(1, "out of range")
	}
	if nrec < 0 || nrec > maxCInt {
		return nil, s.badArgErr(2, "out of range")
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

// nativeStackView caches the active frameNative's live stack slice, base index,
// and resolved source/destination *Table pointers across table loops. Fast-path
// table accesses run no Lua callbacks and reuse the cached pointers; any Lua
// metamethod callback or GC finalizer clears srcTab/dstTab so the next access
// refreshes Thread.stack (on stackGen change) and re-reads/re-resolves the live
// argument slot without reusing pointers across GC or Arena page recycling.
type nativeStackView struct {
	s          *State
	th         *Thread
	st         []Value
	base       int
	stackGen   uint32
	srcVal     Value
	srcTab     *Table
	dstIdx     int
	dstVal     Value
	dstTab     *Table
	frameWrite bool
}

func (s *State) openNativeStackView(dstIdx int) nativeStackView {
	th := s.cur()
	base := th.framesSlice(s.arena)[th.nframe-1].base
	return nativeStackView{
		s:        s,
		th:       th,
		st:       th.stackSlice(s.arena),
		base:     base,
		stackGen: th.stackGen,
		dstIdx:   dstIdx,
	}
}

func (s *State) nativeFrameArgs() []Value {
	th := s.cur()
	base := th.framesSlice(s.arena)[th.nframe-1].base
	return th.stackSlice(s.arena)[base:th.top]
}

func (sv *nativeStackView) refresh() {
	if sv.th.stackGen != sv.stackGen {
		sv.refreshSlow()
	}
}

//go:noinline
func (sv *nativeStackView) refreshSlow() {
	sv.st = sv.th.stackSlice(sv.s.arena)
	sv.stackGen = sv.th.stackGen
}

func (sv *nativeStackView) arg(idx int) Value {
	return sv.st[sv.base+idx]
}

func (sv nativeStackView) args() []Value {
	return sv.st[sv.base:sv.th.top]
}

func (sv *nativeStackView) getSrcInt(key int64) (Value, error) {
	t := sv.srcTab
	if t == nil {
		sv.refresh()
		obj := sv.st[sv.base]
		sv.srcVal = obj
		if !obj.IsTable() {
			v, called, err := sv.s.finishGetStep(obj, IntValue(key), true)
			if err != nil {
				return NilValue(), err
			}
			if called {
				sv.dstTab = nil
			}
			return v, nil
		}
		t = sv.s.asTable(obj)
		sv.srcTab = t
	}
	v := t.RawGetInt(sv.s, key)
	if !v.IsNil() || !t.hasMeta() {
		return v, nil
	}
	v, called, err := sv.s.finishGetStep(sv.srcVal, IntValue(key), true)
	if err != nil {
		return NilValue(), err
	}
	if called {
		sv.srcTab = nil
		sv.dstTab = nil
	}
	return v, nil
}

func (sv *nativeStackView) setDstInt(key int64, val Value) error {
	t := sv.dstTab
	if t == nil {
		sv.refresh()
		obj := sv.st[sv.base+sv.dstIdx]
		sv.dstVal = obj
		if !obj.IsTable() {
			exposeTh, mode := sv.th, setRootExpose
			if sv.frameWrite {
				exposeTh, mode = nil, setRootFrame
			}
			called, err := sv.s.finishSetStep(obj, IntValue(key), val, exposeTh, mode)
			if err != nil {
				return err
			}
			if called {
				sv.srcTab = nil
			}
			return nil
		}
		t = sv.s.asTable(obj)
		sv.dstTab = t
	}
	if t.trySetExistingInt(sv.s, key, val) {
		return sv.s.consumeMemErr()
	}
	if !t.hasMeta() {
		return sv.s.rawSetIntPinned(sv.dstVal, t, key, val)
	}
	exposeTh, mode := sv.th, setRootExpose
	if sv.frameWrite {
		exposeTh, mode = nil, setRootFrame
	}
	called, err := sv.s.finishSetStep(sv.dstVal, IntValue(key), val, exposeTh, mode)
	if err != nil {
		return err
	}
	if called {
		sv.srcTab = nil
		sv.dstTab = nil
	}
	return nil
}

func (s *State) checkTabField(th *Thread, mtSlot int, tm TM) (bool, error) {
	slot, err := pushNativeSlot(s, th, StringValue(s.intern.tms[tm]), NilValue())
	if err != nil {
		return false, err
	}
	if s.gcCheckOp() {
		if err := s.gcStepNow(th.top); err != nil {
			return false, err
		}
	}
	st := th.stackSlice(s.arena)
	var mf Value
	if mtVal := st[mtSlot]; mtVal.IsTable() {
		mf = s.asTable(mtVal).RawGet(s, st[slot])
	}
	st[slot] = mf
	return !mf.IsNil(), nil
}

// checkTab mirrors Lua 5.5 ltablib.c:checktab, pushing the metatable and checked
// metamethod keys/results onto the active native frame's stack so __gc finalizers
// and debug.getlocal observe the exact C stack state. On success the pushed slots
// are popped; on failure they remain on the stack and the live argument slot is
// re-checked as a table (matching luaL_checktype).
func (s *State) checkTab(v Value, what int, argNum int) error {
	if v.IsTable() {
		return nil
	}
	isStr := v.IsString()
	if mt := s.getMetatableOf(v); mt != nil {
		th := s.cur()
		savedTop, err := pushNativeSlot(s, th, TableValue(mt), NilValue())
		if err != nil {
			return err
		}

		ok := true
		if what&tabR != 0 {
			ok, err = s.checkTabField(th, savedTop, TMIndex)
			if err != nil {
				return err
			}
		}
		if ok && what&tabW != 0 {
			ok, err = s.checkTabField(th, savedTop, TMNewIndex)
			if err != nil {
				return err
			}
		}
		if ok && what&tabL != 0 && !isStr {
			ok, err = s.checkTabField(th, savedTop, TMLen)
			if err != nil {
				return err
			}
		}
		if ok {
			st := th.stackSlice(s.arena)
			if th.top > savedTop {
				fillNil(st[savedTop:th.top])
				th.top = savedTop
			}
			return nil
		}
		cur := s.nativeArgSlot(argNum-1, v)
		if cur.IsTable() {
			return nil
		}
		return s.typeArgErr(argNum, "table", cur, true)
	}
	return s.typeArgErr(argNum, "table", v, true)
}

func nativeTableInsert(s *State, args []Value) ([]Value, error) {
	if len(args) < 1 {
		return nil, s.typeArgErr(1, "table", NilValue(), false)
	}
	if args[0].IsTable() && !s.asTable(args[0]).hasMeta() {
		if len(args) < 2 || len(args) > 3 {
			return nil, s.pushLuaErrorString("wrong number of arguments to 'insert'")
		}
		t := s.asTable(args[0])
		e := t.Len(s) + 1
		if len(args) == 2 {
			t.rawSetInt(s, e, args[1])
			if err := s.consumeMemErr(); err != nil {
				return nil, err
			}
			s.setNativeRetSlot(1)
			return nil, nil
		}
		pos, err := s.checkIntArg(args, 1)
		if err != nil {
			return nil, err
		}
		if uint64(pos-1) >= uint64(e) {
			return nil, s.badArgErr(2, "position out of bounds")
		}
		for i := e; i > pos; i-- {
			t.rawSetInt(s, i, t.RawGetInt(s, i-1))
			if err := s.consumeMemErr(); err != nil {
				return nil, err
			}
		}
		t.rawSetInt(s, pos, args[2])
		if err := s.consumeMemErr(); err != nil {
			return nil, err
		}
		s.setNativeRetSlot(2)
		return nil, nil
	}
	tab := args[0]
	if !tab.IsTable() {
		if err := s.checkTab(tab, tabRW|tabL, 1); err != nil {
			return nil, err
		}
		tab = s.nativeArgSlot(0, tab)
	}
	n, err := s.tableLenMode(tab, true)
	if err != nil {
		return nil, err
	}
	sv := s.openNativeStackView(0)
	args = sv.args()
	if len(args) < 2 || len(args) > 3 {
		return nil, s.pushLuaErrorString("wrong number of arguments to 'insert'")
	}
	e := n + 1
	if len(args) == 2 {
		sv.frameWrite = true
		if err := sv.setDstInt(e, args[1]); err != nil {
			return nil, err
		}
		s.setNativeRetSlot(1)
		return nil, nil
	}
	pos, err := s.checkIntArg(args, 1)
	if err != nil {
		return nil, err
	}
	if uint64(pos-1) >= uint64(e) {
		return nil, s.badArgErr(2, "position out of bounds")
	}
	for i := e; i > pos; i-- {
		v, err := sv.getSrcInt(i - 1)
		if err != nil {
			return nil, err
		}
		if err := sv.setDstInt(i, v); err != nil {
			return nil, err
		}
	}
	sv.refresh()
	sv.frameWrite = true
	if err := sv.setDstInt(pos, sv.arg(2)); err != nil {
		return nil, err
	}
	s.setNativeRetSlot(2)
	return nil, nil
}

func nativeTableRemove(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.typeArgErr(1, "table", NilValue(), false)
	}
	if args[0].IsTable() && !s.asTable(args[0]).hasMeta() {
		t := s.asTable(args[0])
		size := t.Len(s)
		pos, err := s.optIntArg(args, 1, size)
		if err != nil {
			return nil, err
		}
		if pos != size && uint64(pos-1) > uint64(size) {
			return nil, s.badArgErr(2, "position out of bounds")
		}
		res := t.RawGetInt(s, pos)
		for ; pos < size; pos++ {
			t.rawSetInt(s, pos, t.RawGetInt(s, pos+1))
			if err := s.consumeMemErr(); err != nil {
				return nil, err
			}
		}
		t.rawSetInt(s, pos, NilValue())
		if err := s.consumeMemErr(); err != nil {
			return nil, err
		}
		return []Value{res}, nil
	}
	tab := args[0]
	if !tab.IsTable() {
		if err := s.checkTab(tab, tabRW|tabL, 1); err != nil {
			return nil, err
		}
		tab = s.nativeArgSlot(0, tab)
	}
	size, err := s.tableLenMode(tab, true)
	if err != nil {
		return nil, err
	}
	sv := s.openNativeStackView(0)
	args = sv.args()
	pos, err := s.optIntArg(args, 1, size)
	if err != nil {
		return nil, err
	}
	if pos != size && uint64(pos-1) > uint64(size) {
		return nil, s.badArgErr(2, "position out of bounds")
	}
	res, err := sv.getSrcInt(pos)
	if err != nil {
		return nil, err
	}
	// Root res on the active thread stack across subsequent __index/__newindex callbacks
	// so GC cannot prematurely finalize or clear the removed value before return.
	sv.refresh()
	savedTop := sv.th.top
	resSlot := savedTop
	if resSlot >= len(sv.st) {
		if err := sv.th.ensureStackWithRoots(s, resSlot+4, res, nil); err != nil {
			return nil, err
		}
		sv.refresh()
	}
	sv.st[resSlot] = res
	sv.th.top = resSlot + 1
	sv.th.noteStack(resSlot + 1)
	for ; pos < size; pos++ {
		v, err := sv.getSrcInt(pos + 1)
		if err != nil {
			return nil, err
		}
		if err := sv.setDstInt(pos, v); err != nil {
			return nil, err
		}
	}
	if err := sv.setDstInt(pos, NilValue()); err != nil {
		return nil, err
	}
	sv.refresh()
	res = sv.st[resSlot]
	sv.st[resSlot] = NilValue()
	sv.th.top = savedTop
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
func (m *concatMem) growAndAppend(out []byte, str string, addVal bool) ([]byte, error) {
	addLen := len(str)
	need := len(out) + addLen
	if need > m.logicalCap {
		nextCap, ok := luastdlib.NextBufferSize(m.logicalCap, len(out), addLen, maxLuaStringLen)
		if !ok {
			return nil, fmt.Errorf("resulting string too large")
		}
		prevGC := m.box.gcRan
		var (
			nb  []byte
			err error
		)
		if addVal {
			nb, err = m.box.growAddValue(m.s, nextCap, len(out), m.sepVal, m.extraVal)
		} else {
			nb, err = m.box.grow(m.s, nextCap, len(out), m.sepVal, NilValue())
		}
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

func (m *concatMem) appendStr(out []byte, str string, addVal bool) ([]byte, error) {
	need := len(out) + len(str)
	if need <= cap(out) && need <= m.logicalCap {
		return append(out, str...), nil
	}
	return m.growAndAppend(out, str, addVal)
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
	m.extraVal = StringValue(ls)
	return s.strOf(ls), nil
}

func nativeTableConcat(s *State, args []Value) (Value, error) {
	if len(args) == 0 {
		return NilValue(), s.typeArgErr(1, "table", NilValue(), false)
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
			defaultLast, err = s.tableLenMode(tab, true)
			if err != nil {
				return NilValue(), err
			}
			args = s.nativeFrameArgs()
			tab = args[0]
		}
	} else {
		mayMutate = true
		if err = s.checkTab(tab, tabR|tabL, 1); err != nil {
			return NilValue(), err
		}
		tab = s.nativeArgSlot(0, tab)
		defaultLast, err = s.tableLenMode(tab, true)
		if err != nil {
			return NilValue(), err
		}
		args = s.nativeFrameArgs()
		tab = args[0]
	}
	sep := ""
	cm := concatMem{s: s, logicalCap: luastdlib.LuaBufferSize}
	if len(args) >= 2 {
		sepRes, serr := s.optStringArg(args, 1, "", mayMutate, tab, NilValue())
		if serr != nil {
			return NilValue(), serr
		}
		sep = sepRes.str
		cm.sepVal = sepRes.val
		if sepRes.gcRan {
			args = s.nativeFrameArgs()
			tab = args[0]
		}
	}
	i := int64(1)
	if len(args) >= 3 {
		i, err = s.optIntArg(args, 2, 1)
		if err != nil {
			return NilValue(), err
		}
	}
	j := defaultLast
	if len(args) >= 4 {
		j, err = s.optIntArg(args, 3, defaultLast)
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
							out, err = cm.growAndAppend(out, piece, true)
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
							if ls != nil && cm.extraVal.IsNil() {
								cm.extraVal = StringValue(ls)
							}
							out, err = cm.growAndAppend(out, nbStr, true)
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
						out, err = cm.growAndAppend(out, sep, false)
						if err != nil {
							goto failConcat
						}
					}
				}
				if cm.gcRan {
					cm.gcRan = false
					if cur < j {
						curTab := s.nativeArgSlot(0, TableValue(t))
						if !curTab.IsTable() {
							cur++
							goto generalLoop
						}
						t = s.asTable(curTab)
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
		out, err = cm.concatGeneral(out, cur, j, sep)
		if err != nil {
			goto failConcat
		}
	}

finishConcat:
	{
		cm.box.releaseTemp(s)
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
			return NilValue(), cm.box.fail(s, err)
		}
		return cm.box.pushResult(s, StringValue(ls))
	}

failConcat:
	return NilValue(), cm.box.fail(s, err)
}

//go:noinline
func (cm *concatMem) concatGeneral(out []byte, cur, j int64, sep string) ([]byte, error) {
	s := cm.s
	if err := cm.box.ensureSlot(s); err != nil {
		return nil, err
	}
	sv := s.openNativeStackView(0)
	for k := cur; k <= j; k++ {
		cm.extraVal = NilValue()
		v, err := sv.getSrcInt(k)
		if err != nil {
			return nil, err
		}
		if v.IsString() {
			cm.extraVal = v
			out, err = cm.appendStr(out, s.strVal(v), true)
			if err != nil {
				return nil, err
			}
		} else if v.IsNumber() {
			raw, nv, gcRan, err := s.coerceValStringRooted(v, cm.sepVal)
			if err != nil {
				return nil, err
			}
			if gcRan {
				sv.srcTab = nil
			}
			cm.extraVal = nv
			out, err = cm.appendStr(out, raw, true)
			if err != nil {
				return nil, err
			}
		} else {
			// Match ltablib.c:160-169 (addfield): lua_geti left the failing element on stack above the buffer.
			return nil, s.finishLuaError(fmt.Sprintf("invalid value (%s) at index %d in table for 'concat'", v.TypeName(), k), errPushFrame, nativeArgErr{metaVal: v, hasMeta: true})
		}
		cm.extraVal = NilValue()
		if k < j && sep != "" {
			out, err = cm.appendStr(out, sep, false)
			if err != nil {
				return nil, err
			}
		}
		if cm.gcRan {
			cm.gcRan = false
			sv.srcTab = nil
		}
		if k == math.MaxInt64 {
			break
		}
	}
	return out, nil
}

func nativeTableMove(s *State, args []Value) ([]Value, error) {
	f, err := s.checkIntArg(args, 1)
	if err != nil {
		return nil, err
	}
	e, err := s.checkIntArg(args, 2)
	if err != nil {
		return nil, err
	}
	tpos, err := s.checkIntArg(args, 3)
	if err != nil {
		return nil, err
	}
	src := args[0]
	dst := src
	dstArg := 1
	if len(args) >= 5 && !args[4].IsNil() {
		dst = args[4]
		dstArg = 5
	}
	if !src.IsTable() {
		if err := s.checkTab(src, tabR, 1); err != nil {
			return nil, err
		}
		src = s.nativeArgSlot(0, src)
		dst = s.nativeArgSlot(dstArg-1, dst)
	}
	if !dst.IsTable() {
		if err := s.checkTab(dst, tabW, dstArg); err != nil {
			return nil, err
		}
		src = s.nativeArgSlot(0, src)
		dst = s.nativeArgSlot(dstArg-1, dst)
	}
	if e >= f {
		if f <= 0 && e >= math.MaxInt64+f {
			return nil, s.badArgErr(3, "too many elements to move")
		}
		n := e - f + 1
		if tpos > math.MaxInt64-n+1 {
			return nil, s.badArgErr(4, "destination wrap around")
		}
		if src.IsTable() && !s.asTable(src).hasMeta() && dst.IsTable() && !s.asTable(dst).hasMeta() {
			srcT, dstT := s.asTable(src), s.asTable(dst)
			start, end, step := int64(0), n, int64(1)
			if tpos > f && tpos <= e && (dstArg == 1 || src == dst) {
				start, end, step = n-1, -1, -1
			}
			for i := start; i != end; i += step {
				dstT.rawSetInt(s, tpos+i, srcT.RawGetInt(s, f+i))
				if err := s.consumeMemErr(); err != nil {
					return nil, err
				}
			}
			return []Value{dst}, nil
		}
		reverse := false
		if tpos > f && tpos <= e {
			if dstArg == 1 {
				reverse = true
			} else {
				eq, err := s.equalValuesMode(src, dst, true)
				if err != nil {
					return nil, err
				}
				reverse = eq
			}
		}
		sv := s.openNativeStackView(dstArg - 1)
		start, end, step := int64(0), n, int64(1)
		if reverse {
			start, end, step = n-1, -1, -1
		}
		for i := start; i != end; i += step {
			v, err := sv.getSrcInt(f + i)
			if err != nil {
				return nil, err
			}
			if err := sv.setDstInt(tpos+i, v); err != nil {
				return nil, err
			}
		}
		sv.refresh()
		return []Value{sv.arg(sv.dstIdx)}, nil
	}
	return []Value{dst}, nil
}

func nativeTablePack(s *State, args []Value) ([]Value, error) {
	t, err := s.NewTable(len(args), 1)
	if err != nil {
		return nil, err
	}
	for i, a := range args {
		t.rawSetInt(s, int64(i+1), a)
		if err := s.consumeMemErr(); err != nil {
			return nil, err
		}
	}
	if err := s.rawSetStrVal(t, "n", IntValue(int64(len(args)))); err != nil {
		return nil, err
	}
	return []Value{TableValue(t)}, nil
}

func (s *State) unpackRange(args []Value, th *Thread, defaultLen int64) (int64, int, error) {
	i, err := s.optIntArg(args, 1, 1)
	if err != nil {
		return 0, 0, err
	}
	j := defaultLen
	if len(args) >= 3 && !args[2].IsNil() {
		j, err = s.checkIntArg(args, 2)
		if err != nil {
			return 0, 0, err
		}
	}
	if i > j {
		return 0, 0, nil
	}
	// Check unsigned range to guard against MaxInt64 - MinInt64 overflow, then verify
	// against the active thread's remaining stack space (third_party/lua/ltablib.c:213-216).
	un := uint64(j) - uint64(i)
	if un >= math.MaxInt32 || !th.checkStack(int(un+1)) {
		return 0, 0, fmt.Errorf("too many results to unpack")
	}
	n := int(un) + 1
	if s.memLimit > 0 {
		if err := s.checkMem(int64(n) * 16); err != nil {
			return 0, 0, err
		}
	}
	return i, n, nil
}

func nativeTableUnpack(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.typeArgErr(1, "table", NilValue(), false)
	}
	tab := args[0]
	if tab.IsTable() && !s.asTable(tab).hasMeta() {
		t := s.asTable(tab)
		var defaultLen int64
		if len(args) < 3 || args[2].IsNil() {
			defaultLen = t.Len(s)
		}
		i, n, err := s.unpackRange(args, s.cur(), defaultLen)
		if err != nil || n == 0 {
			return nil, err
		}
		out := make([]Value, n)
		for k := 0; k < n; k++ {
			out[k] = t.RawGetInt(s, i+int64(k))
		}
		return out, nil
	}
	if !tab.IsTable() {
		if err := s.checkTab(tab, tabR|tabL, 1); err != nil {
			return nil, err
		}
		tab = s.nativeArgSlot(0, tab)
	}
	defaultLen, err := s.tableLenMode(tab, true)
	if err != nil {
		return nil, err
	}
	sv := s.openNativeStackView(0)
	args = sv.args()
	i, n, err := s.unpackRange(args, sv.th, defaultLen)
	if err != nil || n == 0 {
		return nil, err
	}
	// Root accumulated results on the active thread stack across __index calls so GC
	// cannot prematurely finalize or clear values already unpacked in earlier iterations.
	savedTop := sv.th.top
	baseTop := savedTop
	if err := sv.th.ensureStack(s, baseTop+n+16); err != nil {
		return nil, err
	}
	sv.refresh()
	for k := 0; k < n; k++ {
		v, err := sv.getSrcInt(i + int64(k))
		if err != nil {
			return nil, err
		}
		sv.refresh()
		if baseTop+k >= len(sv.st) {
			if err := sv.th.ensureStackWithRoots(s, baseTop+n+16, v, nil); err != nil {
				return nil, err
			}
			sv.refresh()
		}
		sv.st[baseTop+k] = v
		sv.th.top = baseTop + k + 1
	}
	sv.th.noteStack(baseTop + n)
	out := make([]Value, n)
	copy(out, sv.st[baseTop:baseTop+n])
	fillNil(sv.st[baseTop : baseTop+n])
	sv.th.top = savedTop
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
		if v := t.RawGetInt(sr.s, int64(idx)); !v.IsNil() || !t.hasMeta() {
			sr.st[top] = v
			sr.th.top = top + 1
			return nil
		}
	}
	v, _, err := sr.s.finishGetStep(tbl, IntValue(int64(idx)), true)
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
			if t.arrKind == arrFloat && val.IsFloat() {
				if t.isProto() {
					sr.s.onProtoMutate(t)
				}
				t.arrFloatSlice(sr.s.arena)[idx-1] = val.Float()
				sr.th.top = top - 1
				return nil
			}
		}
		if t.trySetExistingInt(sr.s, int64(idx), val) {
			if err := sr.s.consumeMemErr(); err != nil {
				return err
			}
			sr.th.top = top - 1
			return nil
		}
		if !t.hasMeta() {
			if err := sr.s.rawSetIntPinned(tbl, t, int64(idx), val); err != nil {
				return err
			}
			sr.refresh()
			sr.th.top = top - 1
			return nil
		}
	}
	if _, err := sr.s.finishSetStep(tbl, IntValue(int64(idx)), val, nil, setRootFrame); err != nil {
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
		if a.IsFloat() && b.IsFloat() {
			return a.Float() < b.Float(), nil
		}
		lt, err := sr.s.lessThanMode(a, b, true)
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

const sortRanLimit = 100

func sortPivotSeed(s *State) uint32 {
	return s.intern.seed ^ 0x9e3779b9
}

func nextSortPivotRng(rng *uint32) uint32 {
	r := *rng
	r ^= r << 13
	r ^= r >> 17
	r ^= r << 5
	if r == 0 {
		r = 0x243f6a88
	}
	*rng = r
	return r
}

func chooseSortPivot(lo, up int, rnd uint32) int {
	r4 := uint32(up-lo) / 4
	return int((rnd^uint32(lo)^uint32(up))%(r4*2) + uint32(lo) + r4)
}

func selectSortPivot(lo, up int, rnd uint32) int {
	if up-lo < sortRanLimit || rnd == 0 {
		return lo + (up-lo)/2
	}
	return chooseSortPivot(lo, up, rnd)
}

func sortPartitionImbalanced(lo, up, nSmall int) bool {
	return (up-lo)/128 > nSmall
}

func updateSortPivotRnd(lo, up, nSmall int, rnd uint32, rng *uint32) uint32 {
	if sortPartitionImbalanced(lo, up, nSmall) {
		return nextSortPivotRng(rng)
	}
	return rnd
}

type sortNumber interface {
	~int64 | ~float64
}

type sortSpan struct {
	lo      int32
	up      int32
	rnd     uint32
	needRng bool
}

func sortNumSmall3[T sortNumber](a []T, lo, up int) {
	vLo, vUp := a[lo], a[up]
	if vUp < vLo {
		a[lo], a[up] = vUp, vLo
		vLo, vUp = vUp, vLo
	}
	if up-lo == 2 {
		mid := lo + 1
		vMid := a[mid]
		if vMid < vLo {
			a[mid], a[lo] = vLo, vMid
		} else if vUp < vMid {
			a[mid], a[up] = vUp, vMid
		}
	}
}

func sortNumPartition[T sortNumber](a []T, lo, up int, pivot T) int {
	i, j := lo, up-1
	for {
		var vi, vj T
		for {
			i++
			vi = a[i]
			if !(vi < pivot) {
				break
			}
		}
		for {
			j--
			vj = a[j]
			if !(pivot < vj) {
				break
			}
		}
		if j < i {
			a[up-1], a[i] = vi, pivot
			return i
		}
		a[i], a[j] = vj, vi
	}
}

// auxSortNumSmall sorts dense numeric slices of length 2..8 using PUC-Rio
// ltablib.c:auxsort without allocating or zeroing the O(log n) partition stack
// (for len(a) <= 8 the smaller partition is always <= 3 elements and handled
// inline, and span < sortRanLimit so pivot randomization never triggers).
func auxSortNumSmall[T sortNumber](a []T) {
	lo, up := 0, len(a)-1
	for lo < up {
		vLo, vUp := a[lo], a[up]
		if vUp < vLo {
			a[lo], a[up] = vUp, vLo
			vLo, vUp = vUp, vLo
		}
		if up-lo == 1 {
			return
		}
		p := lo + (up-lo)/2
		vMid := a[p]
		if vMid < vLo {
			a[p], a[lo] = vLo, vMid
			vMid = vLo
		} else if vUp < vMid {
			a[p], a[up] = vUp, vMid
			vMid = vUp
		}
		if up-lo == 2 {
			return
		}
		a[p], a[up-1] = a[up-1], vMid
		p = sortNumPartition(a, lo, up, vMid)
		var smallLo, smallUp int
		if p-lo < up-p {
			smallLo, smallUp = lo, p-1
			lo = p + 1
		} else {
			smallLo, smallUp = p+1, up
			up = p - 1
		}
		if smallUp-smallLo >= 1 {
			sortNumSmall3(a, smallLo, smallUp)
		}
	}
}

// auxSortNum executes the PUC-Rio Lua 5.5.1 ltablib.c:auxsort / partition
// algorithm on dense numeric arrays (arrInt / arrFloat, len(a) > 8) without
// Value boxing. Because Go's `<` on int64/float64 matches Lua 5.5 LTnum
// (including IEEE-754 NaN returning false and -0.0/+0.0 comparing equal),
// comparisons, pivots, swaps, and final element placement match
// tableSorter.auxSort under the same pivot sequence (and match C Lua 5.5.1
// bit-for-bit on deterministic partitions before pivot randomization).
func auxSortNum[T sortNumber](a []T, seed uint32) {
	var stack [30]sortSpan
	sp := 0
	lo, up := 0, len(a)-1
	var rnd uint32
	rng := seed
	for {
		for lo < up {
			vLo, vUp := a[lo], a[up]
			if vUp < vLo {
				a[lo], a[up] = vUp, vLo
				vLo, vUp = vUp, vLo
			}
			if up-lo == 1 {
				break
			}
			p := selectSortPivot(lo+1, up+1, rnd) - 1
			vMid := a[p]
			if vMid < vLo {
				a[p], a[lo] = vLo, vMid
				vMid = vLo
			} else if vUp < vMid {
				a[p], a[up] = vUp, vMid
				vMid = vUp
			}
			if up-lo == 2 {
				break
			}
			pivot := vMid
			a[p], a[up-1] = a[up-1], pivot
			p = sortNumPartition(a, lo, up, pivot)
			var smallLo, smallUp, largeLo, largeUp, nSmall int
			if p-lo < up-p {
				smallLo, smallUp = lo, p-1
				nSmall = p - lo
				largeLo, largeUp = p+1, up
			} else {
				smallLo, smallUp = p+1, up
				nSmall = up - p
				largeLo, largeUp = lo, p-1
			}
			if smallUp-smallLo <= 2 {
				if smallUp-smallLo >= 1 {
					sortNumSmall3(a, smallLo, smallUp)
				}
				lo, up = largeLo, largeUp
				rnd = updateSortPivotRnd(lo, up, nSmall, rnd, &rng)
			} else {
				stack[sp] = sortSpan{
					lo:      int32(largeLo),
					up:      int32(largeUp),
					rnd:     rnd,
					needRng: sortPartitionImbalanced(largeLo, largeUp, nSmall),
				}
				sp++
				lo, up = smallLo, smallUp
			}
		}
		if sp == 0 {
			return
		}
		sp--
		f := stack[sp]
		lo, up, rnd = int(f.lo), int(f.up), f.rnd
		if f.needRng {
			rnd = nextSortPivotRng(&rng)
		}
	}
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
		p := selectSortPivot(lo, up, rnd)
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
		rnd = updateSortPivotRnd(lo, up, nSmall, rnd, &sr.pivotRng)
	}
	return nil
}

func nativeTableSort(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, s.typeArgErr(1, "table", NilValue(), false)
	}
	tab := args[0]
	var n64 int64
	if tab.IsTable() && !s.asTable(tab).hasMeta() {
		t := s.asTable(tab)
		n64 = t.Len(s)
		if n64 <= 1 {
			return nil, nil
		}
		if n64 >= math.MaxInt32 {
			return nil, s.badArgErr(1, "array too big")
		}
		if len(args) < 2 || args[1].IsNil() {
			th := s.cur()
			if int64(t.arrLen) == n64 && (t.arrKind == arrInt || t.arrKind == arrFloat) &&
				(th.hookMask&HookMaskRet == 0 || th.inHook || th.suppressHook) {
				if t.isProto() {
					s.onProtoMutate(t)
				}
				if t.arrKind == arrInt {
					sInt := t.arrIntSlice(s.arena)
					if n64 <= 8 {
						auxSortNumSmall(sInt)
					} else {
						auxSortNum(sInt, sortPivotSeed(s))
					}
				} else {
					sFloat := t.arrFloatSlice(s.arena)
					if n64 <= 8 {
						auxSortNumSmall(sFloat)
					} else {
						auxSortNum(sFloat, sortPivotSeed(s))
					}
				}
				return nil, nil
			}
		}
	} else {
		if err := s.checkTab(tab, tabRW|tabL, 1); err != nil {
			return nil, err
		}
		tab = s.nativeArgSlot(0, tab)
		var err error
		n64, err = s.tableLenMode(tab, true)
		if err != nil {
			return nil, err
		}
		if n64 <= 1 {
			return nil, nil
		}
		if n64 >= math.MaxInt32 {
			return nil, s.badArgErr(1, "array too big")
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
			return nil, s.typeArgErr(2, "function", comp, true)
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
		pivotRng: sortPivotSeed(s),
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
	str, err := s.checkStringArg(args, 0)
	if err != nil {
		return nil, err
	}
	return []Value{IntValue(int64(len(str)))}, nil
}

func nativeStringByte(s *State, args []Value) ([]Value, error) {
	str, err := s.checkStringArg(args, 0)
	if err != nil {
		return nil, err
	}
	n := int64(len(str))
	rawI, err := s.optIntArg(args, 1, 1)
	if err != nil {
		return nil, err
	}
	i := rawI
	if i < 0 {
		i = n + i + 1
	}
	j, err := s.optIntArg(args, 2, rawI)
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
		v, cerr := s.checkIntValBox(a, i+1, &box)
		if cerr != nil {
			return NilValue(), box.fail(s, cerr)
		}
		if v < 0 || v > 255 {
			return NilValue(), box.failBadArg(s, i+1, "value out of range")
		}
		buf[i] = byte(v)
	}
	return box.finishBytes(s, buf)
}

func nativeStringSub(s *State, args []Value) ([]Value, error) {
	origShort := len(args) > 0 && args[0].IsString() && s.asString(args[0]).IsShort()
	str, err := s.checkStringArg(args, 0)
	if err != nil {
		return nil, err
	}
	n := int64(len(str))
	i, err := s.checkIntArg(args, 1)
	if err != nil {
		return nil, err
	}
	if i < 0 {
		i = n + i + 1
	}
	j, err := s.optIntArg(args, 2, -1)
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
	strRes, err := s.firstStringArg(args)
	if err != nil {
		return NilValue(), err
	}
	var n int64
	if !strRes.gcRan && len(args) >= 2 && args[1].IsInt() {
		n = args[1].Int()
	} else {
		n, err = s.checkIntArg(args, 1)
		if err != nil {
			return NilValue(), err
		}
	}
	var sepRes strArg
	if len(args) >= 3 {
		sepRes, err = s.optStringArg(args, 2, "", strRes.gcRan, strRes.val, NilValue())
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
	if totalBytes <= 64 {
		var stackBuf [64]byte
		nBytes := int(totalBytes)
		buf := stackBuf[:nBytes]
		fillRepeatedBytes(buf, str, sep, n)
		var outStr string
		if nBytes > 0 {
			outStr = unsafe.String(unsafe.SliceData(buf), nBytes)
		}
		ls, err := s.Intern(outStr)
		if err != nil {
			return NilValue(), err
		}
		if !s.gcNeedsCheck() {
			return StringValue(ls), nil
		}
		var box luaBufBox
		return box.pushResultSlow(s, StringValue(ls))
	}
	// Match lstrlib.c:150-161 (luaL_buffinitsize + luaL_pushresultsize): expand the
	// buffer box (running pending GC before accounting totalBytes) before building out.
	box := luaBufBox{noScratch: totalBytes > maxShortStringLen && !s.allocCanFail()}
	boxBuf, err := box.initSize(s, totalBytes, strRes.val, sepRes.val)
	if err != nil {
		return NilValue(), box.fail(s, err)
	}
	var stackBuf [64]byte
	var buf []byte
	var directLS *LuaString
	if totalBytes > 0 {
		nBytes := int(totalBytes)
		buf, directLS, err = box.prepareDirectBytes(s, nBytes, boxBuf, &stackBuf)
		if err != nil {
			return NilValue(), box.fail(s, err)
		}
		fillRepeatedBytes(buf, str, sep, n)
	}
	return box.finishDirectBytes(s, directLS, buf)
}

func fillRepeatedBytes(buf []byte, str, sep string, n int64) {
	nBytes := len(buf)
	if nBytes == 0 {
		return
	}
	if sep == "" {
		var written int
		if len(str) == 1 && nBytes >= 16 {
			b0 := str[0]
			for i := range 16 {
				buf[i] = b0
			}
			written = 16
		} else {
			written = copy(buf, str)
		}
		for written < nBytes {
			written += copy(buf[written:], buf[:written])
		}
		return
	}
	pos := copy(buf, str)
	for i := int64(1); i < n; i++ {
		pos += copy(buf[pos:], sep)
		pos += copy(buf[pos:], str)
	}
}

// prepareDirectBytes reserves a sized output slice for fixed-length string builders
// (rep/reverse/lower/upper): uses the custom-resource box buffer when present, stackBuf
// for short strings, or writes directly into a fresh long Arena LuaString on default heap
// (zero Go heap allocation and single copy).
func (b *luaBufBox) prepareDirectBytes(s *State, nBytes int, boxBuf []byte, stackBuf *[64]byte) ([]byte, *LuaString, error) {
	if boxBuf != nil {
		return boxBuf[:nBytes], nil, nil
	}
	if nBytes <= len(stackBuf) {
		return stackBuf[:nBytes], nil, nil
	}
	if !s.allocCanFail() {
		b.releaseTemp(s)
		ls, dst, err := s.intern.allocLongHeader(nil, nBytes)
		if err != nil {
			return nil, nil, s.memError()
		}
		s.armGCCheck()
		return dst, ls, nil
	}
	return make([]byte, nBytes), nil, nil
}

func (b *luaBufBox) finishDirectBytes(s *State, directLS *LuaString, buf []byte) (Value, error) {
	if directLS != nil {
		return b.pushResult(s, StringValue(directLS))
	}
	return b.finishBytes(s, buf)
}

func nativeStringReverse(s *State, args []Value) (Value, error) {
	strRes, err := s.firstStringArg(args)
	if err != nil {
		return NilValue(), err
	}
	str := strRes.str
	box := luaBufBox{noScratch: len(str) > maxShortStringLen && !s.allocCanFail()}
	boxBuf, err := box.initSize(s, int64(len(str)), strRes.val, NilValue())
	if err != nil {
		return NilValue(), box.fail(s, err)
	}
	var stackBuf [64]byte
	b, directLS, err := box.prepareDirectBytes(s, len(str), boxBuf, &stackBuf)
	if err != nil {
		return NilValue(), box.fail(s, err)
	}
	for i, j := 0, len(str)-1; i < len(str); i, j = i+1, j-1 {
		b[i] = str[j]
	}
	return box.finishDirectBytes(s, directLS, b)
}

func nativeStringLower(s *State, args []Value) (Value, error) {
	// ASCII-only tolower matching C locale (Lua 5.5 default locale)
	strRes, err := s.firstStringArg(args)
	if err != nil {
		return NilValue(), err
	}
	str := strRes.str
	box := luaBufBox{noScratch: len(str) > maxShortStringLen && !s.allocCanFail()}
	boxBuf, err := box.initSize(s, int64(len(str)), strRes.val, NilValue())
	if err != nil {
		return NilValue(), box.fail(s, err)
	}
	var stackBuf [64]byte
	b, directLS, err := box.prepareDirectBytes(s, len(str), boxBuf, &stackBuf)
	if err != nil {
		return NilValue(), box.fail(s, err)
	}
	for i := range len(str) {
		c := str[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b[i] = c
	}
	return box.finishDirectBytes(s, directLS, b)
}

func nativeStringUpper(s *State, args []Value) (Value, error) {
	strRes, err := s.firstStringArg(args)
	if err != nil {
		return NilValue(), err
	}
	str := strRes.str
	box := luaBufBox{noScratch: len(str) > maxShortStringLen && !s.allocCanFail()}
	boxBuf, err := box.initSize(s, int64(len(str)), strRes.val, NilValue())
	if err != nil {
		return NilValue(), box.fail(s, err)
	}
	var stackBuf [64]byte
	b, directLS, err := box.prepareDirectBytes(s, len(str), boxBuf, &stackBuf)
	if err != nil {
		return NilValue(), box.fail(s, err)
	}
	for i := range len(str) {
		c := str[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		b[i] = c
	}
	return box.finishDirectBytes(s, directLS, b)
}

func nativeOSClock(s *State, _ []Value) ([]Value, error) {
	if cpu, ok := processCPUTime(); ok {
		return []Value{FloatValue(cpu)}, nil
	}
	return []Value{FloatValue(time.Since(s.startTime).Seconds())}, nil
}
