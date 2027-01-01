package vm

import (
	"errors"
	"fmt"
	"math"
	"unsafe"
)

// ArithOp identifies a Lua 5.5.1 arithmetic or bitwise operation (matching lua.h LUA_OP*).
type ArithOp uint8

const (
	ArithAdd  ArithOp = iota // LUA_OPADD (+)
	ArithSub                 // LUA_OPSUB (-)
	ArithMul                 // LUA_OPMUL (*)
	ArithMod                 // LUA_OPMOD (%)
	ArithPow                 // LUA_OPPOW (^)
	ArithDiv                 // LUA_OPDIV (/)
	ArithIDiv                // LUA_OPIDIV (//)
	ArithBAnd                // LUA_OPBAND (&)
	ArithBOr                 // LUA_OPBOR (|)
	ArithBXor                // LUA_OPBXOR (~)
	ArithShl                 // LUA_OPSHL (<<)
	ArithShr                 // LUA_OPSHR (>>)
	ArithUnm                 // LUA_OPUNM (unary -)
	ArithBNot                // LUA_OPBNOT (unary ~)
)

var arithOpNames = [...]string{
	ArithAdd:  "add",
	ArithSub:  "sub",
	ArithMul:  "mul",
	ArithMod:  "mod",
	ArithPow:  "pow",
	ArithDiv:  "div",
	ArithIDiv: "idiv",
	ArithBAnd: "band",
	ArithBOr:  "bor",
	ArithBXor: "bxor",
	ArithShl:  "shl",
	ArithShr:  "shr",
	ArithUnm:  "unm",
	ArithBNot: "bnot",
}

// String returns a concise name for op.
func (op ArithOp) String() string {
	if int(op) < len(arithOpNames) {
		return arithOpNames[op]
	}
	return fmt.Sprintf("ArithOp(%d)", op)
}

// CompareOp identifies a Lua 5.5.1 comparison operation (matching lua.h LUA_OP*).
type CompareOp uint8

const (
	CompareEQ CompareOp = iota // LUA_OPEQ (==)
	CompareLT                  // LUA_OPLT (<)
	CompareLE                  // LUA_OPLE (<=)
)

var compareOpNames = [...]string{
	CompareEQ: "eq",
	CompareLT: "lt",
	CompareLE: "le",
}

// String returns a concise name for op.
func (op CompareOp) String() string {
	if int(op) < len(compareOpNames) {
		return compareOpNames[op]
	}
	return fmt.Sprintf("CompareOp(%d)", op)
}

func (s *State) call1Unprotected2(fn, a, b Value) (Value, error) {
	var args [2]Value
	args[0], args[1] = a, b
	return s.call1OnThreadMode(s.cur(), fn, args[:], false)
}

func (s *State) callUnprotected3(fn, a, b, c Value) error {
	var args [3]Value
	args[0], args[1], args[2] = a, b, c
	_, err := s.call1OnThreadMode(s.cur(), fn, args[:], false)
	return err
}

func (s *State) call1Meta2(fn, a, b Value) (Value, error) {
	mark, ok := s.tryPinCallOperands(a, b)
	if !ok {
		var err error
		mark, err = s.pinCallOperandsSlow(fn, NilValue(), a, b, NilValue())
		if err != nil {
			return NilValue(), err
		}
	}
	res, err := s.call1Unprotected2(fn, a, b)
	s.UnpinTemp(mark)
	return res, err
}

func (s *State) rawSetPinned(obj Value, t *Table, key, val Value) error {
	mark := s.PinTempMark()
	if err := s.PinTemp(obj, key, val); err != nil {
		s.UnpinTemp(mark)
		return err
	}
	err := t.RawSet(s, key, val)
	s.UnpinTemp(mark)
	return err
}

func (s *State) rawSetStrPinned(obj Value, t *Table, key *LuaString, val Value) error {
	if !s.allocCanFail() {
		return t.RawSetStr(s, key, val)
	}
	mark := s.PinTempMark()
	if err := s.PinTemp(obj, StringValue(key), val); err != nil {
		s.UnpinTemp(mark)
		return err
	}
	err := t.RawSetStr(s, key, val)
	s.UnpinTemp(mark)
	return err
}

func (s *State) rawSetIntPinned(obj Value, t *Table, idx int64, val Value) error {
	if !s.allocCanFail() {
		return t.RawSetInt(s, idx, val)
	}
	mark := s.PinTempMark()
	if err := s.PinTemp(obj, val); err != nil {
		s.UnpinTemp(mark)
		return err
	}
	err := t.RawSetInt(s, idx, val)
	s.UnpinTemp(mark)
	return err
}

// --- Shared metamethod chain walkers (used by host/stdlib and yieldable VM opcodes) ---

type indexKind uint8

const (
	indexResolved indexKind = iota // val holds the resolved result (including nil on missing __index)
	indexCallTM                    // invoke fnTM(fnObj, key)
	indexTypeErr                   // errObj is a non-table lacking __index (errAt0 iff loop == 0)
	indexTooLong                   // exceeded MAXTAGLOOP (2000)
)

type indexStep struct {
	val    Value
	fnTM   Value
	fnObj  Value
	errObj Value
	kind   indexKind
	errAt0 bool
}

// walkIndexChain walks up to 2000 __index hops (lvm.c:luaV_finishget) after the caller's
// initial raw lookup on obj missed. It never allocates or invokes Lua code.
func (s *State) walkIndexChain(obj, key Value) indexStep {
	cur := obj
	for loop := range 2000 {
		var tm Value
		if cur.IsTable() {
			tm = s.getTM(s.asTable(cur).Metatable(s), TMIndex)
			if tm.IsNil() {
				return indexStep{val: NilValue(), kind: indexResolved}
			}
		} else {
			tm = s.getTMByObj(cur, TMIndex)
			if tm.IsNil() {
				return indexStep{errObj: cur, kind: indexTypeErr, errAt0: loop == 0}
			}
		}
		if tm.IsFunction() {
			return indexStep{fnTM: tm, fnObj: cur, kind: indexCallTM}
		}
		cur = tm
		if cur.IsTable() {
			if v := s.asTable(cur).RawGet(s, key); !v.IsNil() {
				return indexStep{val: v, kind: indexResolved}
			}
		}
	}
	return indexStep{kind: indexTooLong}
}

type newIndexKind uint8

const (
	newIndexDone    newIndexKind = iota // existing slot updated in place (caller checks consumeMemErr)
	newIndexRawSet                      // insert absent key into target table (no __newindex)
	newIndexCallTM                      // invoke fnTM(fnObj, key, val)
	newIndexTypeErr                     // errObj is a non-table lacking __newindex (errAt0 iff loop == 0)
	newIndexTooLong                     // exceeded MAXTAGLOOP (2000)
)

type newIndexStep struct {
	target *Table
	fnTM   Value
	fnObj  Value
	errObj Value
	kind   newIndexKind
	errAt0 bool
}

// walkNewIndexChain walks up to 2000 __newindex hops (lvm.c:luaV_finishset) after the
// caller's initial existing-key check on obj missed. It never allocates or triggers GC:
// existing typed-array slots return newIndexRawSet so callers root receiver and target
// before any array promotion.
func (s *State) walkNewIndexChain(obj, key, val, firstTM Value) newIndexStep {
	cur := obj
	for loop := range 2000 {
		var tm Value
		if loop == 0 && !firstTM.IsNil() {
			tm = firstTM
		} else if cur.IsTable() {
			t := s.asTable(cur)
			tm = s.getTM(t.Metatable(s), TMNewIndex)
			if tm.IsNil() {
				return newIndexStep{target: t, kind: newIndexRawSet}
			}
		} else {
			tm = s.getTMByObj(cur, TMNewIndex)
			if tm.IsNil() {
				return newIndexStep{errObj: cur, kind: newIndexTypeErr, errAt0: loop == 0}
			}
		}
		if tm.IsFunction() {
			return newIndexStep{fnTM: tm, fnObj: cur, kind: newIndexCallTM}
		}
		cur = tm
		if cur.IsTable() {
			t := s.asTable(cur)
			if OptimizeEnabled && t.arrKind != arrGeneric && t.arrKind != arrEmpty && key.IsNumber() {
				var (
					idx int64
					ok  bool
				)
				if key.IsInt() {
					idx, ok = key.Int(), true
				} else {
					idx, ok = floatToIntExact(key.Float())
				}
				if ok && idx >= 1 && uint64(idx-1) < uint64(t.arrLen) {
					return newIndexStep{target: t, kind: newIndexRawSet}
				}
			}
			if t.trySetExisting(s, key, val) {
				return newIndexStep{kind: newIndexDone}
			}
		}
	}
	return newIndexStep{kind: newIndexTooLong}
}

// --- Normal (metamethod-aware) indexing: lua_gettable / lua_getfield / lua_geti ---

func (s *State) tableGet(obj, key Value) (Value, error) {
	if obj.IsTable() {
		t := s.asTable(obj)
		v := t.RawGet(s, key)
		if !v.IsNil() || !t.hasMeta() {
			return v, nil
		}
	}
	return s.finishGet(obj, key)
}

func (s *State) finishGetExposed(obj, key Value) (Value, error) {
	var th *Thread
	var slot int
	var err error
	if cur := s.cur(); cur != nil && cur.nframe > 0 &&
		(cur.framesSlice(s.arena)[cur.nframe-1].kind == frameNative || cur.inHook) {
		slot, err = pushNativeSlot(s, cur, key, NilValue())
		if err != nil {
			return NilValue(), err
		}
		th = cur
	}
	v, err := s.finishGet(obj, key)
	if err == nil && th != nil {
		popNativeSlot(s, th, slot, key)
	}
	return v, err
}

func (s *State) tableGetStrMode(obj Value, key *LuaString, expose bool) (Value, error) {
	if obj.IsTable() {
		t := s.asTable(obj)
		v := t.RawGetStr(s, key)
		if !v.IsNil() || !t.hasMeta() {
			return v, nil
		}
	}
	if expose {
		return s.finishGetExposed(obj, StringValue(key))
	}
	return s.finishGet(obj, StringValue(key))
}

func (s *State) tableGetStr(obj Value, key *LuaString) (Value, error) {
	return s.tableGetStrMode(obj, key, false)
}

// tableGetStrExposed mirrors PUC-Rio lapi.c:670-681 (lua_getfield/auxgetstr) for internal
// stdlib callers: plain tables take the zero-overhead raw fast path, while metamethod
// lookups inside a frameNative expose key on the active native stack across finishGet.
func (s *State) tableGetStrExposed(obj Value, key *LuaString) (Value, error) {
	return s.tableGetStrMode(obj, key, true)
}

type tableFieldGetMode uint8

const (
	tableFieldGetNormal tableFieldGetMode = iota
	tableFieldGetNoAllocMiss
	tableFieldGetExposed
)

func (s *State) tableGetFieldMode(obj Value, key string, mode tableFieldGetMode) (Value, error) {
	expose := mode == tableFieldGetExposed
	if obj.IsTable() {
		t := s.asTable(obj)
		if mode != tableFieldGetNormal && !t.hasMeta() {
			if ls, ok := s.LookupString(key); ok {
				return t.RawGetStr(s, ls), nil
			}
			return NilValue(), nil
		}
		if len(key) <= maxShortStringLen {
			if ls, _ := s.intern.findShort(key, true); ls != nil {
				return s.tableGetStrMode(obj, ls, expose)
			}
		}
	}
	mark := s.PinTempMark()
	if err := s.PinTemp(obj); err != nil {
		s.UnpinTemp(mark)
		return NilValue(), err
	}
	ls, err := s.InternKey(key)
	s.UnpinTemp(mark)
	if err != nil {
		return NilValue(), err
	}
	return s.tableGetStrMode(obj, ls, expose)
}

func (s *State) tableGetField(obj Value, key string) (Value, error) {
	return s.tableGetFieldMode(obj, key, tableFieldGetNormal)
}

// tableGetFieldNoAllocMiss reads obj[key] via normal metamethod-aware table access,
// returning nil without interning key when obj is a plain table without a metatable
// and key is not yet interned.
func (s *State) tableGetFieldNoAllocMiss(obj Value, key string) (Value, error) {
	return s.tableGetFieldMode(obj, key, tableFieldGetNoAllocMiss)
}

// tableGetFieldExposed is tableGetStrExposed for a Go string key, avoiding interning when
// obj is a plain table without a metatable and key is not yet interned.
func (s *State) tableGetFieldExposed(obj Value, key string) (Value, error) {
	return s.tableGetFieldMode(obj, key, tableFieldGetExposed)
}

func (s *State) tableGetInt(obj Value, idx int64) (Value, error) {
	if obj.IsTable() {
		t := s.asTable(obj)
		v := t.RawGetInt(s, idx)
		if !v.IsNil() || !t.hasMeta() {
			return v, nil
		}
	}
	return s.finishGet(obj, IntValue(idx))
}

// finishGet implements PUC-Rio lvm.c:luaV_finishget for non-yieldable host and stdlib reads.
// Callers must already have checked the raw fast path when obj.IsTable().
func (s *State) finishGet(obj, key Value) (Value, error) {
	v, _, err := s.finishGetStep(obj, key, false)
	return v, err
}

func (s *State) finishGetStep(obj, key Value, rootedObj bool) (Value, bool, error) {
	step := s.walkIndexChain(obj, key)
	switch step.kind {
	case indexResolved:
		return step.val, false, nil
	case indexCallTM:
		if rootedObj {
			res, cerr := s.call1Unprotected2(step.fnTM, step.fnObj, key)
			return res, true, cerr
		}
		// Keep caller operands rooted across the metamethod call (matching PUC-Rio
		// lapi.c:707-742) without extending the lifetime of weak forwarding targets
		// (step.fnObj) or step.fnTM past frame entry.
		mark, ok := s.tryPinCallOperands(obj, key)
		if !ok {
			var err error
			mark, err = s.pinCallOperandsSlow(step.fnTM, step.fnObj, obj, key, NilValue())
			if err != nil {
				return NilValue(), false, err
			}
		}
		res, cerr := s.call1Unprotected2(step.fnTM, step.fnObj, key)
		s.UnpinTemp(mark)
		return res, true, cerr
	case indexTypeErr:
		return NilValue(), false, s.nativeRunError(s.cur(), fmt.Sprintf("attempt to index a %s value", s.vmObjTypeName(step.errObj)))
	default:
		return NilValue(), false, s.nativeRunError(s.cur(), "'__index' chain too long; possible loop")
	}
}

// --- Normal (metamethod-aware) assignment: lua_settable / lua_setfield / lua_seti ---

type tableStrSetMode uint8

const (
	tableStrSetNormal tableStrSetMode = iota
	tableStrSetExposeKey
	tableStrSetExposeValAndKey
)

func (s *State) finishSetExposed(obj, key, val Value, mode tableStrSetMode) error {
	var th *Thread
	var valSlot, keySlot int
	var err error
	if mode == tableStrSetExposeValAndKey {
		th, valSlot, err = s.pushCurNativeSlot(val)
		if err != nil {
			return err
		}
		if th != nil {
			_, keySlot, err = s.pushCurNativeSlot(key)
			if err != nil {
				return err
			}
		}
	} else {
		th, keySlot, err = s.pushCurNativeSlot(key)
		if err != nil {
			return err
		}
	}
	err = s.finishSet(obj, key, val)
	if err == nil && th != nil {
		popNativeSlot(s, th, keySlot, key)
		if mode == tableStrSetExposeValAndKey {
			popNativeSlot(s, th, valSlot, val)
		}
	}
	return err
}

// tableSetStrMode mirrors PUC-Rio lapi.c:860-875 (lua_setfield/auxsetstr): on plain tables
// or existing keys it takes the raw fast path; on metatable misses tableStrSetExposeKey /
// tableStrSetExposeValAndKey expose the corresponding slots on the active frameNative stack.
func (s *State) tableSetStrMode(obj Value, key *LuaString, val Value, mode tableStrSetMode) error {
	if obj.IsTable() {
		t := s.asTable(obj)
		if _, ok := t.trySetExistingStr(s, key, val); ok {
			return nil
		}
		if !t.hasMeta() {
			return s.rawSetStrPinned(obj, t, key, val)
		}
	}
	if mode != tableStrSetNormal {
		return s.finishSetExposed(obj, StringValue(key), val, mode)
	}
	return s.finishSet(obj, StringValue(key), val)
}

func (s *State) tableSetStr(obj Value, key *LuaString, val Value) error {
	return s.tableSetStrMode(obj, key, val, tableStrSetNormal)
}

func (s *State) tableSetField(obj Value, key string, val Value) error {
	if obj.IsTable() && len(key) <= maxShortStringLen {
		if ls, _ := s.intern.findShort(key, true); ls != nil {
			t := s.asTable(obj)
			if _, hit := t.trySetExistingStr(s, ls, val); hit {
				return nil
			}
			if !t.hasMeta() {
				return s.rawSetStrPinned(obj, t, ls, val)
			}
			return s.finishSet(obj, StringValue(ls), val)
		}
	}
	mark := s.PinTempMark()
	if err := s.PinTemp(obj, val); err != nil {
		s.UnpinTemp(mark)
		return err
	}
	ls, err := s.InternKey(key)
	s.UnpinTemp(mark)
	if err != nil {
		return err
	}
	return s.tableSetStr(obj, ls, val)
}

type setRootMode uint8

const (
	setRootHost   setRootMode = iota // pin caller operands (obj, key, val) across Lua __newindex
	setRootFrame                     // obj and val already live in active frameNative slots (sort popSet, insert final write)
	setRootExpose                    // obj lives in active frameNative; expose val at exposeTh.top across __newindex / errors
)

// finishSet implements PUC-Rio lvm.c:luaV_finishset for non-yieldable host and stdlib writes.
// Callers must already have attempted an existing-key update when obj.IsTable().
func (s *State) finishSet(obj, key, val Value) error {
	_, err := s.finishSetStep(obj, key, val, nil, setRootHost)
	return err
}

// finishSetStep executes finishSet and reports whether a Lua __newindex metamethod
// was invoked. Operand rooting follows mode: setRootHost pins caller operands via
// tryPinCallOperands / pinCallOperandsSlow; setRootFrame relies on existing frameNative
// slots; setRootExpose exposes val at exposeTh.top across Lua __newindex calls and
// before type/loop errors (matching PUC-Rio lapi.c:908-923 lua_seti), popping only
// on clean return.
func (s *State) finishSetStep(obj, key, val Value, exposeTh *Thread, mode setRootMode) (bool, error) {
	step := s.walkNewIndexChain(obj, key, val, NilValue())
	switch step.kind {
	case newIndexDone:
		return false, s.consumeMemErr()
	case newIndexRawSet:
		if !s.allocCanFail() && key.IsInt() {
			return false, step.target.RawSetInt(s, key.Int(), val)
		}
		// Anchor target table (possibly fetched from a weak metatable, lvm.c:328-346) plus
		// original receiver, key, and val across RawSet / emergency GC.
		targetVal := TableValue(step.target)
		if targetVal == obj {
			return false, s.rawSetPinned(obj, step.target, key, val)
		}
		mark := s.PinTempMark()
		if err := s.PinTemp(obj, targetVal, key, val); err != nil {
			s.UnpinTemp(mark)
			return false, err
		}
		err := step.target.RawSet(s, key, val)
		s.UnpinTemp(mark)
		return false, err
	case newIndexCallTM:
		switch mode {
		case setRootFrame:
			return true, s.callUnprotected3(step.fnTM, step.fnObj, key, val)
		case setRootExpose:
			var slot int
			if exposeTh.top < exposeTh.stackLen {
				slot = exposeTh.top
				exposeTh.stackSlice(s.arena)[slot] = val
				exposeTh.top = slot + 1
				exposeTh.noteStack(slot + 1)
			} else {
				// Protect transient dispatch targets and operands across stack growth
				// inside pushNativeSlot, then release before entering the Lua callback
				// so active Lua references govern their lifetime (lvm.c:356-360).
				mark := s.PinTempMark()
				if err := s.PinTemp(step.fnTM, step.fnObj, key, val); err != nil {
					s.UnpinTemp(mark)
					return true, err
				}
				var err error
				slot, err = pushNativeSlot(s, exposeTh, val, NilValue())
				s.UnpinTemp(mark)
				if err != nil {
					return true, err
				}
			}
			cerr := s.callUnprotected3(step.fnTM, step.fnObj, key, val)
			if cerr == nil {
				popNativeSlot(s, exposeTh, slot, val)
			}
			return true, cerr
		default:
			mark, ok := s.tryPinCallOperands(obj, key)
			if ok && val.IsGCObject() {
				if int(s.tempRoots.len) < len(s.tempRoots.inline) {
					s.tempRoots.inline[s.tempRoots.len] = val.Ref()
					s.tempRoots.len++
				} else {
					s.tempRoots.len = int32(mark)
					ok = false
				}
			}
			if !ok {
				var err error
				mark, err = s.pinCallOperandsSlow(step.fnTM, step.fnObj, obj, key, val)
				if err != nil {
					return true, err
				}
			}
			cerr := s.callUnprotected3(step.fnTM, step.fnObj, key, val)
			s.UnpinTemp(mark)
			return true, cerr
		}
	case newIndexTypeErr:
		if mode == setRootExpose {
			if _, err := pushNativeSlot(s, exposeTh, val, step.errObj); err != nil {
				return true, err
			}
		}
		return false, s.nativeRunError(s.cur(), fmt.Sprintf("attempt to index a %s value", s.vmObjTypeName(step.errObj)))
	default:
		if mode == setRootExpose {
			if _, err := pushNativeSlot(s, exposeTh, val, NilValue()); err != nil {
				return true, err
			}
		}
		return false, s.nativeRunError(s.cur(), "'__newindex' chain too long; possible loop")
	}
}

// --- Arithmetic: lua_arith / luaO_rawarith / luaO_arith ---

// rawArith implements PUC-Rio lobject.c:luaO_rawarith.
// It returns (res, true, err) when raw numeric operands apply (including integer division/modulo
// by zero errors, which never fall back to metamethods), or (nil, false, nil) to try metamethods.
func rawArith(op ArithOp, a, b Value) (Value, bool, error) {
	switch op {
	case ArithBAnd, ArithBOr, ArithBXor, ArithShl, ArithShr, ArithBNot:
		i1, ok1 := a.ToInt()
		i2, ok2 := b.ToInt()
		if !ok1 || !ok2 {
			return NilValue(), false, nil
		}
		switch op {
		case ArithBAnd:
			return IntValue(i1 & i2), true, nil
		case ArithBOr:
			return IntValue(i1 | i2), true, nil
		case ArithBXor:
			return IntValue(i1 ^ i2), true, nil
		case ArithShl:
			return IntValue(shiftLeft(i1, i2)), true, nil
		case ArithShr:
			return IntValue(shiftRight(i1, i2)), true, nil
		default: // ArithBNot
			return IntValue(^i1), true, nil
		}
	case ArithDiv, ArithPow:
		f1, ok1 := a.ToFloat()
		f2, ok2 := b.ToFloat()
		if !ok1 || !ok2 {
			return NilValue(), false, nil
		}
		if op == ArithDiv {
			return FloatValue(f1 / f2), true, nil
		}
		return FloatValue(math.Pow(f1, f2)), true, nil
	default:
		if bothInt(a, b) {
			i1, i2 := a.Int(), b.Int()
			switch op {
			case ArithAdd:
				return IntValue(i1 + i2), true, nil
			case ArithSub:
				return IntValue(i1 - i2), true, nil
			case ArithMul:
				return IntValue(i1 * i2), true, nil
			case ArithMod:
				r, err := intMod(i1, i2)
				return IntValue(r), true, err
			case ArithIDiv:
				r, err := intDiv(i1, i2)
				return IntValue(r), true, err
			default: // ArithUnm
				return IntValue(-i1), true, nil
			}
		}
		if a.IsNumber() && b.IsNumber() {
			f1, f2 := a.numFloat(), b.numFloat()
			switch op {
			case ArithAdd:
				return FloatValue(f1 + f2), true, nil
			case ArithSub:
				return FloatValue(f1 - f2), true, nil
			case ArithMul:
				return FloatValue(f1 * f2), true, nil
			case ArithMod:
				return FloatValue(floatMod(f1, f2)), true, nil
			case ArithIDiv:
				return FloatValue(math.Floor(f1 / f2)), true, nil
			default: // ArithUnm
				return FloatValue(-f1), true, nil
			}
		}
		return NilValue(), false, nil
	}
}

func (s *State) arith(op ArithOp, a, b Value) (Value, error) {
	if op > ArithBNot {
		return NilValue(), fmt.Errorf("invalid arithmetic op: %d", op)
	}
	if op == ArithUnm || op == ArithBNot {
		b = a
	}
	if res, ok, err := rawArith(op, a, b); ok {
		return res, err
	}
	tm := TMAdd + TM(op)
	f := s.getTMByObj(a, tm)
	if f.IsNil() {
		f = s.getTMByObj(b, tm)
	}
	if f.IsNil() {
		return NilValue(), s.mmBinError(nil, nil, -1, tm, a, b, -1, -1)
	}
	return s.call1Meta2(f, a, b)
}

// --- Comparison: lua_compare / luaV_equalobj / luaV_lessthan / luaV_lessequal ---

func (s *State) equalValuesMode(a, b Value, rooted bool) (bool, error) {
	if s.RawEqual(a, b) {
		return true, nil
	}
	if (a.IsTable() && b.IsTable()) || (a.IsUserdata() && b.IsUserdata()) {
		tm := s.getTMByObj(a, TMEq)
		if tm.IsNil() {
			tm = s.getTMByObj(b, TMEq)
		}
		if !tm.IsNil() {
			var (
				res Value
				err error
			)
			if rooted {
				res, err = s.call1Unprotected2(tm, a, b)
			} else {
				res, err = s.call1Meta2(tm, a, b)
			}
			if err != nil {
				return false, err
			}
			return !res.IsFalsy(), nil
		}
	}
	return false, nil
}

func (s *State) equalValues(a, b Value) (bool, error) {
	return s.equalValuesMode(a, b, false)
}

// callOrderTMMode mirrors PUC-Rio ltm.c:luaT_callorderTM (no __le -> __lt fallback in Lua 5.5).
func (s *State) callOrderTMMode(a, b Value, event TM, rooted bool) (bool, error) {
	tm := s.getTMByObj(a, event)
	if tm.IsNil() {
		tm = s.getTMByObj(b, event)
	}
	if tm.IsNil() {
		return false, s.compareError(a, b)
	}
	var (
		res Value
		err error
	)
	if rooted {
		res, err = s.call1Unprotected2(tm, a, b)
	} else {
		res, err = s.call1Meta2(tm, a, b)
	}
	if err != nil {
		return false, err
	}
	return !res.IsFalsy(), nil
}

func (s *State) callOrderTM(a, b Value, event TM) (bool, error) {
	return s.callOrderTMMode(a, b, event, false)
}

func (s *State) lessThanMode(a, b Value, rooted bool) (bool, error) {
	if a.IsString() && b.IsString() {
		return s.strVal(a) < s.strVal(b), nil
	}
	if bothInt(a, b) {
		return a.Int() < b.Int(), nil
	}
	if bothFloat(a, b) {
		return a.Float() < b.Float(), nil
	}
	if a.IsInt() && b.IsFloat() {
		return ltIntFloat(a.Int(), b.Float()), nil
	}
	if a.IsFloat() && b.IsInt() {
		return ltFloatInt(a.Float(), b.Int()), nil
	}
	return s.callOrderTMMode(a, b, TMLt, rooted)
}

func (s *State) lessThan(a, b Value) (bool, error) {
	return s.lessThanMode(a, b, false)
}

func (s *State) lessEqual(a, b Value) (bool, error) {
	if a.IsString() && b.IsString() {
		return s.strVal(a) <= s.strVal(b), nil
	}
	if bothInt(a, b) {
		return a.Int() <= b.Int(), nil
	}
	if bothFloat(a, b) {
		return a.Float() <= b.Float(), nil
	}
	if a.IsInt() && b.IsFloat() {
		return leIntFloat(a.Int(), b.Float()), nil
	}
	if a.IsFloat() && b.IsInt() {
		return leFloatInt(a.Float(), b.Int()), nil
	}
	return s.callOrderTM(a, b, TMLe)
}

func (s *State) compare(op CompareOp, a, b Value) (bool, error) {
	switch op {
	case CompareEQ:
		return s.equalValues(a, b)
	case CompareLT:
		return s.lessThan(a, b)
	case CompareLE:
		return s.lessEqual(a, b)
	default:
		return false, fmt.Errorf("invalid compare op: %d", op)
	}
}

// --- Concatenation: lua_concat / luaV_concat ---

// concatStringRun reduces a contiguous right-to-left run of string/number operands at
// th.stack[start..cur] in place, matching PUC-Rio lvm.c:696-728. Callers must ensure
// th.stack[cur-1] and th.stack[cur] are both string or number and th.top >= cur+1.
func (s *State) concatStringRun(th *Thread, start, cur int) (int, error) {
	st := th.stackSlice(s.arena)
	lhs := st[cur-1]
	rhs := st[cur]
	// Match lvm.c:696-697: convert rhs number to a short Lua string on the stack
	// only after confirming lhs is string/number (preserving raw numbers for __concat).
	if rhs.IsNumber() {
		ls, err := s.internNumberKey(rhs)
		if err != nil {
			return 0, err
		}
		rhs = StringValue(ls)
		st = th.stackSlice(s.arena)
		st[cur] = rhs
		lhs = st[cur-1]
	}
	// Match lvm.c:699-703: short empty string "" preserves the other operand as-is
	// (retaining external strings with zero allocation and zero budget charge).
	if s.isEmptyShortStr(rhs) {
		if lhs.IsNumber() {
			ls, err := s.internNumberKey(lhs)
			if err != nil {
				return 0, err
			}
			th.stackSlice(s.arena)[cur-1] = StringValue(ls)
		}
		return cur - 1, nil
	}
	if s.isEmptyShortStr(lhs) {
		st[cur-1] = rhs
		return cur - 1, nil
	}
	// Match lvm.c:705-716: walk right-to-left converting numeric operands to short
	// Lua strings in-place on the stack and accumulating totalLen.
	totalLen := int(s.asString(rhs).Len)
	runStart := cur
	for runStart > start {
		prev := st[runStart-1]
		if prev.IsNumber() {
			ls, err := s.internNumberKey(prev)
			if err != nil {
				return 0, err
			}
			prev = StringValue(ls)
			st = th.stackSlice(s.arena)
			st[runStart-1] = prev
		} else if !prev.IsString() {
			break
		}
		ln := int(s.asString(prev).Len)
		if ln > maxLuaStringLen-totalLen {
			th.top = start
			return 0, fmt.Errorf("string length overflow")
		}
		totalLen += ln
		runStart--
	}
	// Match lvm.c:717-726: short results assemble in a stack buffer and look up
	// the short string table first via InternKey (zero allocation on hit, without
	// arming gcCheckArmed); long results allocate the final Arena slot directly
	// via allocLongHeader and copy operands straight into it without a temp buffer.
	var (
		interned *LuaString
		err      error
	)
	if totalLen <= maxShortStringLen {
		var shortBuf [maxShortStringLen]byte
		pos := 0
		for i := runStart; i <= cur; i++ {
			pos += copy(shortBuf[pos:], s.strVal(st[i]))
		}
		interned, err = s.InternKey(unsafe.String(&shortBuf[0], pos))
	} else {
		var dst []byte
		interned, dst, err = s.intern.allocLongHeader(nil, totalLen)
		if err != nil {
			return 0, s.intern.memError()
		}
		st = th.stackSlice(s.arena)
		pos := 0
		for i := runStart; i <= cur; i++ {
			pos += copy(dst[pos:], s.strVal(st[i]))
		}
	}
	if err != nil {
		return 0, err
	}
	th.stackSlice(s.arena)[runStart] = StringValue(interned)
	return runStart, nil
}

// nativeRunError mirrors PUC-Rio ldebug.c:857-870 (luaG_runerror) when a VM operation
// fails inside an active C/native frame (!isLua(ci)): runs luaC_checkGC, pushes msg onto
// th's live stack without prepending an outer Lua file:line prefix, and returns an
// onStack LuaError. Outside active native frames it returns a plain error so Lua callers
// retain source:line info.
func (s *State) nativeRunError(th *Thread, msg string) error {
	if th != nil && th.nframe > 0 && th.framesSlice(s.arena)[th.nframe-1].kind != frameLua {
		if gerr := s.gcCheckAtCur(); gerr != nil {
			return gerr
		}
		ls, err := s.InternKey(msg)
		if err != nil {
			return err
		}
		errVal := StringValue(ls)
		if _, err := pushNativeSlot(s, th, errVal, NilValue()); err != nil {
			return err
		}
		kind := ErrorRuntime
		if s.isMemErrString(errVal) {
			kind = ErrorMemory
		}
		return &LuaError{Val: errVal, kind: kind, onStack: true}
	}
	return errors.New(msg)
}

// concatRangeOnStack reduces th.stack[start .. start+count-1] (count >= 2) right-to-left
// in place (matching PUC-Rio lapi.c:1270-1280 lua_concat + lvm.c:696-745 luaV_concat),
// leaving the result at th.stack[start] with th.top = start+1 and running luaC_checkGC.
func (s *State) concatRangeOnStack(th *Thread, start, count int) error {
	cur := start + count - 1
	for cur > start {
		th.top = cur + 1
		st := th.stackSlice(s.arena)
		lhs := st[cur-1]
		rhs := st[cur]
		if (lhs.IsString() || lhs.IsNumber()) && (rhs.IsString() || rhs.IsNumber()) {
			prevCur := cur
			nextCur, err := s.concatStringRun(th, start, cur)
			if err != nil {
				if _, ok := err.(*LuaError); ok {
					return err
				}
				return s.nativeRunError(th, err.Error())
			}
			st = th.stackSlice(s.arena)
			for i := nextCur + 1; i <= prevCur; i++ {
				st[i] = NilValue()
			}
			cur = nextCur
			th.top = cur + 1
			continue
		}
		tm := s.getTMByObj(lhs, TMConcat)
		if tm.IsNil() {
			tm = s.getTMByObj(rhs, TMConcat)
		}
		if tm.IsNil() {
			bad := lhs
			if lhs.IsString() || lhs.IsNumber() {
				bad = rhs
			}
			return s.nativeRunError(th, fmt.Sprintf("attempt to concatenate a %s value", s.vmObjTypeName(bad)))
		}
		res, err := s.call1Unprotected2(tm, lhs, rhs)
		if err != nil {
			return err
		}
		st = th.stackSlice(s.arena)
		st[cur-1] = res
		st[cur] = NilValue()
		cur--
		th.top = cur + 1
	}
	th.top = start + 1
	if s.gcCheckOp() {
		return s.gcStepNow(start + 1)
	}
	return nil
}

func (s *State) concat(vals []Value) (Value, error) {
	if len(vals) == 0 {
		ls, err := s.InternKey("")
		if err != nil {
			return NilValue(), err
		}
		return StringValue(ls), nil
	}
	if len(vals) == 1 {
		if err := s.GCCheckHostVal(vals[0]); err != nil {
			return NilValue(), err
		}
		return vals[0], nil
	}
	th := s.cur()
	savedTop := th.top
	start := s.luaFrameTop(th)
	need := start + len(vals) + 8
	if need > th.stackLen {
		if err := s.ensureStackWithRoots(th, need, NilValue(), vals); err != nil {
			return NilValue(), err
		}
	}
	st := th.stackSlice(s.arena)
	copy(st[start:start+len(vals)], vals)
	th.top = start + len(vals)
	th.noteStack(th.top)

	if err := s.concatRangeOnStack(th, start, len(vals)); err != nil {
		return NilValue(), err
	}
	res := th.stackSlice(s.arena)[start]
	th.clearCallTop(s, start, th.nframe)
	th.top = savedTop
	return res, nil
}

// --- Length: lua_len / luaV_objlen and luaL_len ---

func (s *State) objLenMode(v Value, rooted bool) (Value, error) {
	if v.IsString() {
		return IntValue(int64(s.asString(v).Len)), nil
	}
	if v.IsTable() {
		t := s.asTable(v)
		if !t.hasMeta() {
			return IntValue(t.Len(s)), nil
		}
		if tm := s.getTM(t.Metatable(s), TMLen); !tm.IsNil() {
			if rooted {
				return s.call1Unprotected2(tm, v, v)
			}
			return s.call1Meta2(tm, v, v)
		}
		return IntValue(t.Len(s)), nil
	}
	if tm := s.getTMByObj(v, TMLen); !tm.IsNil() {
		if rooted {
			return s.call1Unprotected2(tm, v, v)
		}
		return s.call1Meta2(tm, v, v)
	}
	return NilValue(), fmt.Errorf("attempt to get length of a %s value", s.vmObjTypeName(v))
}

func (s *State) objLen(v Value) (Value, error) {
	return s.objLenMode(v, false)
}

func (s *State) tableLenMode(v Value, rooted bool) (int64, error) {
	if v.IsTable() {
		if t := s.asTable(v); !t.hasMeta() {
			return t.Len(s), nil
		}
	}
	res, err := s.objLenMode(v, rooted)
	if err != nil {
		return 0, err
	}
	n, ok := s.ToInteger(res)
	if !ok {
		if rooted {
			if _, err := pushNativeSlot(s, s.cur(), res, NilValue()); err != nil {
				return 0, err
			}
		}
		return 0, fmt.Errorf("object length is not an integer")
	}
	return n, nil
}

func (s *State) tableLen(v Value) (int64, error) {
	return s.tableLenMode(v, false)
}

// --- Public host-boundary value operations on *State ---

//go:noinline
func (s *State) hostGetTableSlow(obj, key Value) (Value, error) {
	b := s.enterHostBoundary()
	v, err := s.finishGet(obj, key)
	if err != nil {
		return NilValue(), b.fail(s, err)
	}
	b.restore()
	return v, nil
}

//go:noinline
func (s *State) finishHostPendingErr() error {
	err := s.consumeMemErrSlow()
	if err == nil {
		return nil
	}
	b := s.enterHostBoundary()
	return b.fail(s, err)
}

//go:noinline
func (s *State) hostSetTableSlow(obj, key, val Value) error {
	b := s.enterHostBoundary()
	var err error
	if obj.IsTable() {
		t := s.asTable(obj)
		if !t.hasMeta() {
			err = s.rawSetPinned(obj, t, key, val)
		} else {
			err = s.finishSet(obj, key, val)
		}
	} else {
		err = s.finishSet(obj, key, val)
	}
	if err != nil {
		return b.fail(s, err)
	}
	b.restore()
	return nil
}

//go:noinline
func (s *State) hostSetIndexSlow(obj Value, idx int64, val Value) error {
	b := s.enterHostBoundary()
	var err error
	if obj.IsTable() {
		t := s.asTable(obj)
		if !t.hasMeta() {
			err = s.rawSetIntPinned(obj, t, idx, val)
		} else {
			err = s.finishSet(obj, IntValue(idx), val)
		}
	} else {
		err = s.finishSet(obj, IntValue(idx), val)
	}
	if err != nil {
		return b.fail(s, err)
	}
	b.restore()
	return nil
}

// GetTable evaluates obj[key] honoring `__index` metamethods (matching PUC-Rio lua_gettable).
func (s *State) GetTable(obj, key Value) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	if obj.IsTable() {
		t := s.asTable(obj)
		v := t.RawGet(s, key)
		if !v.IsNil() || !t.hasMeta() {
			return v, nil
		}
	}
	return s.hostGetTableSlow(obj, key)
}

// GetField evaluates obj[key] honoring `__index` metamethods (matching PUC-Rio lua_getfield).
func (s *State) GetField(obj Value, key string) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	b := s.enterHostBoundary()
	v, err := s.tableGetField(obj, key)
	if err != nil {
		return NilValue(), b.fail(s, err)
	}
	b.restore()
	return v, nil
}

// GetIndex evaluates obj[idx] honoring `__index` metamethods (matching PUC-Rio lua_geti).
func (s *State) GetIndex(obj Value, idx int64) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	if obj.IsTable() {
		t := s.asTable(obj)
		v := t.RawGetInt(s, idx)
		if !v.IsNil() || !t.hasMeta() {
			return v, nil
		}
	}
	return s.hostGetTableSlow(obj, IntValue(idx))
}

// SetTable assigns obj[key] = val honoring `__newindex` metamethods (matching PUC-Rio lua_settable).
func (s *State) SetTable(obj, key, val Value) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	if obj.IsTable() && s.asTable(obj).trySetExisting(s, key, val) {
		if !s.memExceeded && s.closeSelfCount == 0 {
			return nil
		}
		return s.finishHostPendingErr()
	}
	return s.hostSetTableSlow(obj, key, val)
}

// SetField assigns obj[key] = val honoring `__newindex` metamethods (matching PUC-Rio lua_setfield).
func (s *State) SetField(obj Value, key string, val Value) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	b := s.enterHostBoundary()
	if err := s.tableSetField(obj, key, val); err != nil {
		return b.fail(s, err)
	}
	b.restore()
	return nil
}

// SetIndex assigns obj[idx] = val honoring `__newindex` metamethods (matching PUC-Rio lua_seti).
func (s *State) SetIndex(obj Value, idx int64, val Value) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	if obj.IsTable() && s.asTable(obj).trySetExistingInt(s, idx, val) {
		if !s.memExceeded && s.closeSelfCount == 0 {
			return nil
		}
		return s.finishHostPendingErr()
	}
	return s.hostSetIndexSlow(obj, idx, val)
}

// Arith performs the Lua 5.5.1 arithmetic or bitwise operation op on a and b honoring metamethods
// (matching PUC-Rio lua_arith). For unary operators (ArithUnm, ArithBNot), b is ignored and a is
// passed as both operands to any metamethod.
func (s *State) Arith(op ArithOp, a, b Value) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	bdy := s.enterHostBoundary()
	res, err := s.arith(op, a, b)
	if err != nil {
		return NilValue(), bdy.fail(s, err)
	}
	bdy.restore()
	return res, nil
}

// Compare compares a and b according to op honoring `__eq`, `__lt`, or `__le` metamethods
// (matching PUC-Rio lua_compare).
func (s *State) Compare(op CompareOp, a, b Value) (bool, error) {
	if s.IsClosed() {
		return false, ErrStateClosed
	}
	bdy := s.enterHostBoundary()
	res, err := s.compare(op, a, b)
	if err != nil {
		return false, bdy.fail(s, err)
	}
	bdy.restore()
	return res, nil
}

// Concat concatenates vals right-to-left honoring `__concat` metamethods (matching PUC-Rio
// lua_concat). With zero values it returns ""; with one value it returns vals[0] unchanged.
func (s *State) Concat(vals ...Value) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	b := s.enterHostBoundary()
	res, err := s.concat(vals)
	if err != nil {
		return NilValue(), b.fail(s, err)
	}
	b.restore()
	return res, nil
}

// Len evaluates the Lua length operation `#v` honoring `__len` metamethods and returns the
// resulting Value without integer coercion (matching PUC-Rio lua_len).
func (s *State) Len(v Value) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	b := s.enterHostBoundary()
	res, err := s.objLen(v)
	if err != nil {
		return NilValue(), b.fail(s, err)
	}
	b.restore()
	return res, nil
}
