package vm

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"unsafe"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/luastdlib"
)

// firstStringArg resolves argument #1 directly at native entry (before any GC or Lua
// callback has run), avoiding redundant frame-stack lookups on the common string path.
func (s *State) firstStringArg(args []Value, fnName string) (strArg, error) {
	if len(args) == 0 {
		return strArg{}, s.typeArgErr(1, fnName, "string", NilValue(), false)
	}
	return s.resolveStringArg(args[0], 0, fnName, NilValue(), NilValue())
}

func (s *State) checkStringArgRes(args []Value, idx int, fnName string) (strArg, error) {
	if idx >= len(args) {
		return strArg{}, s.typeArgErr(idx+1, fnName, "string", NilValue(), false)
	}
	return s.resolveStringArg(s.nativeArgSlot(idx, args[idx]), idx, fnName, NilValue(), NilValue())
}

func (s *State) checkStringArg(args []Value, idx int, fnName string) (string, error) {
	res, err := s.checkStringArgRes(args, idx, fnName)
	return res.str, err
}

func captureToValue(s *State, c luastdlib.CaptureVal, srcLen int) (Value, error) {
	if c.IsPos {
		return IntValue(c.Pos), nil
	}
	str := c.Str
	if len(str) > maxShortStringLen && len(str) < srcLen {
		str = strings.Clone(str)
	}
	ls, err := s.InternKey(str)
	if err != nil {
		return NilValue(), err
	}
	sv := StringValue(ls)
	if s.gcNeedsCheck() {
		return s.gcStepOnNativeSlot(sv, NilValue(), false)
	}
	return sv, nil
}

// capturesToValuesRooted converts pattern captures into Lua Values, rooting accumulated
// values on the active thread stack whenever multiple captures (or prefixes) are converted
// so GC checks triggered while pushing later captures keep all earlier values reachable.
func (s *State) capturesToValuesRooted(caps []luastdlib.CaptureVal, srcLen int, prefix ...Value) ([]Value, error) {
	total := len(prefix) + len(caps)
	if total == 0 {
		return nil, nil
	}
	if len(caps) > 1 || (len(prefix) > 0 && len(caps) > 0) {
		th := s.cur()
		savedTop := th.top
		baseTop := s.luaFrameTop(th)
		if err := s.ensureStackWithRoots(th, baseTop+total+2, NilValue(), prefix); err != nil {
			return nil, err
		}
		written := 0
		defer func() {
			if s.IsClosed() {
				return
			}
			if written > 0 {
				fillNil(th.stackSlice(s.arena)[baseTop : baseTop+written])
			}
			th.top = savedTop
		}()
		for _, pv := range prefix {
			th.stackSlice(s.arena)[baseTop+written] = pv
			written++
		}
		th.top = baseTop + written
		th.noteStack(th.top)
		for _, c := range caps {
			cv, cerr := captureToValue(s, c, srcLen)
			if cerr != nil {
				return nil, cerr
			}
			th.stackSlice(s.arena)[baseTop+written] = cv
			written++
			th.top = baseTop + written
			th.noteStack(th.top)
		}
		out := make([]Value, written)
		copy(out, th.stackSlice(s.arena)[baseTop:baseTop+written])
		return out, nil
	}
	out := make([]Value, total)
	copy(out, prefix)
	for i, c := range caps {
		cv, cerr := captureToValue(s, c, srcLen)
		if cerr != nil {
			return nil, cerr
		}
		out[len(prefix)+i] = cv
	}
	return out, nil
}

// callGSubFunc mirrors lstrlib.c:919-924: roots fn on the active thread stack before
// converting captures (each running luaC_checkGC), then invokes fn without a synthetic
// heap precheck so existing stack capacity succeeds at zero memory headroom.
func (s *State) callGSubFunc(fn Value, caps []luastdlib.CaptureVal, srcLen int) ([]Value, error) {
	th := s.cur()
	savedTop := th.top
	baseTop := s.luaFrameTop(th)
	total := 1 + len(caps)
	if err := s.ensureStackWithRoots(th, baseTop+total+2, fn, nil); err != nil {
		return nil, err
	}
	th.stackSlice(s.arena)[baseTop] = fn
	written := 1
	th.top = baseTop + 1
	th.noteStack(th.top)
	cleanup := func() {
		if s.IsClosed() {
			return
		}
		if written > 0 {
			fillNil(th.stackSlice(s.arena)[baseTop : baseTop+written])
		}
		th.top = savedTop
	}
	for _, c := range caps {
		cv, cerr := captureToValue(s, c, srcLen)
		if cerr != nil {
			cleanup()
			return nil, cerr
		}
		th.stackSlice(s.arena)[baseTop+written] = cv
		written++
		th.top = baseTop + written
		th.noteStack(th.top)
	}
	var argBuf [8]Value
	var cargs []Value
	if len(caps) <= len(argBuf) {
		cargs = argBuf[:len(caps)]
	} else {
		cargs = make([]Value, len(caps))
	}
	st := th.stackSlice(s.arena)
	callFn := st[baseTop]
	copy(cargs, st[baseTop+1:baseTop+written])
	cleanup()
	return s.callUnprotected(callFn, cargs...)
}

func nativeStringFind(s *State, args []Value) ([]Value, error) {
	str, err := s.checkStringArg(args, 0, "find")
	if err != nil {
		return nil, err
	}
	pat, err := s.checkStringArg(args, 1, "find")
	if err != nil {
		return nil, err
	}
	iv, err := s.optIntArg(args, 2, 1, "find")
	if err != nil {
		return nil, err
	}
	initPos := int(iv)
	plain := len(args) >= 4 && !s.nativeArgSlot(3, args[3]).IsFalsy()
	start, end, caps, found, err := luastdlib.Find(str, pat, initPos, plain)
	if err != nil {
		return nil, err
	}
	if !found {
		return []Value{NilValue()}, nil
	}
	return s.capturesToValuesRooted(caps, len(str), IntValue(int64(start)), IntValue(int64(end)))
}

func nativeStringMatch(s *State, args []Value) ([]Value, error) {
	str, err := s.checkStringArg(args, 0, "match")
	if err != nil {
		return nil, err
	}
	pat, err := s.checkStringArg(args, 1, "match")
	if err != nil {
		return nil, err
	}
	iv, err := s.optIntArg(args, 2, 1, "match")
	if err != nil {
		return nil, err
	}
	initPos := int(iv)
	caps, found, err := luastdlib.Match(str, pat, initPos)
	if err != nil {
		return nil, err
	}
	if !found {
		return []Value{NilValue()}, nil
	}
	return s.capturesToValuesRooted(caps, len(str))
}

// gmatchState is the Go payload of the gmatch iterator's state userdata (upvalue #3).
type gmatchState struct {
	it     *luastdlib.GMatchIter
	srcLen int
}

const gmatchStateBytes = int64(unsafe.Sizeof(gmatchState{})) + int64(unsafe.Sizeof(luastdlib.GMatchIter{}))

var gmatchIterDesc = NativeFunc{
	Name:        "gmatch_iter",
	Collectable: true,
	internal:    true,
	Fn:          nativeGMatchIter,
}

func nativeGMatchIter(s *State, _ []Value) ([]Value, error) {
	var gs *gmatchState
	if uv, ok := s.nativeUpvalGet(s.currentNativeVal(), 2); ok {
		gs, _ = s.internalUserdataData[*gmatchState](s.AsUserdata(uv))
	}
	if gs == nil {
		return nil, fmt.Errorf("bad gmatch iterator state")
	}
	caps, ok, err := gs.it.Next()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	return s.capturesToValuesRooted(caps, gs.srcLen)
}

func nativeStringGMatch(s *State, args []Value) ([]Value, error) {
	str, err := s.checkStringArg(args, 0, "gmatch")
	if err != nil {
		return nil, err
	}
	pat, err := s.checkStringArg(args, 1, "gmatch")
	if err != nil {
		return nil, err
	}
	initPos := 1
	if len(args) >= 3 && !args[2].IsNil() {
		iv, ok := s.CoerceInt(args[2])
		if !ok {
			return nil, fmt.Errorf("bad argument #3 to 'gmatch' (number expected)")
		}
		initPos = int(iv)
	}
	var strVal Value
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if args[0].IsString() {
		strVal = args[0]
	} else {
		ls, ierr := s.Intern(str)
		if ierr != nil {
			return nil, ierr
		}
		strVal = StringValue(ls)
		str = ls.Str()
		if s.allocCanFail() {
			if err := s.PinTemp(strVal); err != nil {
				return nil, err
			}
		}
	}
	var patVal Value
	if args[1].IsString() {
		patVal = args[1]
	} else {
		ls, ierr := s.Intern(pat)
		if ierr != nil {
			return nil, ierr
		}
		patVal = StringValue(ls)
		pat = ls.Str()
		if s.allocCanFail() {
			if err := s.PinTemp(patVal); err != nil {
				return nil, err
			}
		}
	}
	for attempt := 0; ; attempt++ {
		var tx arena.ReserveTx
		if s.allocCanFail() {
			sizes := [4]int{
				int(unsafe.Sizeof(Userdata{})),
				2 * int(unsafe.Sizeof(Value{})),
				int(unsafe.Sizeof(ArenaNative{})),
				3 * int(unsafe.Sizeof(Value{})),
			}
			var err error
			tx, err = s.beginReplaceTx(sizes[:], nil, gmatchStateBytes, 0, 2, strVal, patVal, NilValue(), nil)
			if err != nil {
				return nil, err
			}
		}
		it := luastdlib.GMatch(str, pat, initPos)
		// Trace subject and pattern through immutable internal gcRefs so extracting upvalue #3
		// via debug.getupvalue(iter, 3) still accounts for both retained strings under memLimit
		// without exposing or allowing mutation via debug.getuservalue/setuservalue.
		stateUD, uerr := s.newUserdataInTx(&tx, &gmatchState{it: it, srcLen: len(str)}, 0)
		if uerr == nil {
			s.asUserdata(stateUD).hdr.Flags |= udFlagInternal
			rollbackGMatchUD := func(subExtra bool) {
				u := s.asUserdata(stateUD)
				if !u.dataRef.IsNull() {
					s.goRefs.Free(u.dataRef)
					u.dataRef = arena.NullGoHandle
				}
				if subExtra {
					s.subExtraMem(gmatchStateBytes)
				}
			}
			if uerr = s.addExtraMemInTx(&tx, gmatchStateBytes, true); uerr != nil {
				rollbackGMatchUD(false)
			} else if uerr = s.setUserdataGCRefsInTx(&tx, s.asUserdata(stateUD), []Value{strVal, patVal}); uerr != nil {
				rollbackGMatchUD(true)
			} else {
				upvals := [3]Value{strVal, patVal, stateUD}
				var val Value
				val, uerr = s.allocArenaNativeWithUpvalsInTx(&tx, &gmatchIterDesc, upvals[:])
				if uerr == nil {
					tx.Release(&s.mem)
					return []Value{val}, nil
				}
				rollbackGMatchUD(true)
			}
		}
		if s.retryMemResourceTx(attempt, &tx, strVal, patVal, NilValue(), nil) {
			continue
		}
		return nil, uerr
	}
}

func (s *State) gsubReplacementVal(val Value) (string, Value, bool, error) {
	if val.IsFalsy() {
		return "", NilValue(), false, nil
	}
	if val.IsString() {
		return s.strVal(val), val, true, nil
	}
	if val.IsNumber() {
		sv, nv, _, serr := s.coerceValStringRooted(val, NilValue())
		if serr != nil {
			return "", NilValue(), false, serr
		}
		return sv, nv, true, nil
	}
	return "", NilValue(), false, fmt.Errorf("invalid replacement value (a %s)", val.TypeName())
}

func nativeStringGSub(s *State, args []Value) ([]Value, error) {
	str, err := s.checkStringArg(args, 0, "gsub")
	if err != nil {
		return nil, err
	}
	pat, err := s.checkStringArg(args, 1, "gsub")
	if err != nil {
		return nil, err
	}
	if len(args) < 3 {
		return nil, s.typeArgErr(3, "gsub", "string/function/table", NilValue(), false)
	}
	repl := s.nativeArgSlot(2, args[2])
	defaultMax := int64(len(str)) + 1
	iv, err := s.optIntArg(args, 3, defaultMax, "gsub")
	if err != nil {
		return nil, err
	}
	var maxRepl int
	if iv < 0 {
		maxRepl = 0
	} else if iv > defaultMax {
		maxRepl = int(defaultMax)
	} else {
		maxRepl = int(iv)
	}

	var box luaBufBox
	lastRep := NilValue()
	replDirty := repl.IsNumber()
	replStr := ""
	if repl.IsString() {
		replStr = s.strVal(repl)
		lastRep = repl
	}
	cfg := luastdlib.GSubConfig{
		MaxRepl: maxRepl,
		MaxLen:  maxLuaStringLen,
		OnGrow: func(newCap, curLen int) ([]byte, error) {
			prevGC := box.gcRan
			nb, gerr := box.grow(s, newCap, curLen, lastRep, NilValue())
			if box.gcRan && !prevGC {
				replDirty = true
			}
			return nb, gerr
		},
	}
	switch {
	case repl.IsString() || repl.IsNumber():
		// Match lstrlib.c:884, 896-897, 932: resolve slot 3 lazily on each match (re-reading
		// only when numeric or after GC may have mutated slot 3) and intern/GC-check positional
		// captures via coerceValStringRooted (luaL_addvalue).
		cfg.GetRepl = func() (string, error) {
			if !replDirty {
				return replStr, nil
			}
			cur := s.nativeArgSlot(2, repl)
			if cur.IsString() {
				replStr = s.strVal(cur)
				lastRep = cur
				replDirty = false
				return replStr, nil
			}
			if cur.IsNumber() {
				if err := box.ensureSlot(s); err != nil {
					return "", err
				}
				replRes, cerr := s.coerceArgString(2, cur, NilValue(), NilValue())
				if cerr != nil {
					return "", cerr
				}
				replStr = replRes.str
				lastRep = replRes.val
				replDirty = lastRep.IsNumber()
				return replStr, nil
			}
			replStr = ""
			lastRep = NilValue()
			replDirty = false
			return "", nil
		}
		cfg.FormatPos = func(pos int64) (string, error) {
			if err := box.ensureSlot(s); err != nil {
				return "", err
			}
			sv, nv, gcRan, cerr := s.coerceValStringRooted(IntValue(pos), NilValue())
			if cerr != nil {
				return "", cerr
			}
			lastRep = nv
			if gcRan {
				replDirty = true
			}
			return sv, nil
		}
	case repl.IsTable():
		// Match lstrlib.c:927-928: push first capture (running GC) BEFORE reading live slot 3.
		cfg.Lookup = func(key luastdlib.CaptureVal) (string, bool, error) {
			if err := box.ensureSlot(s); err != nil {
				return "", false, err
			}
			kv, kerr := captureToValue(s, key, len(str))
			if kerr != nil {
				return "", false, kerr
			}
			curRepl := s.nativeArgSlot(2, repl)
			var val Value
			if curRepl.IsTable() {
				t := s.asTable(curRepl)
				val = t.RawGet(s, kv)
				if val.IsNil() && t.hasMeta() {
					var gerr error
					val, gerr = s.finishGet(curRepl, kv)
					if gerr != nil {
						return "", false, gerr
					}
				}
			} else {
				var gerr error
				val, gerr = s.finishGet(curRepl, kv)
				if gerr != nil {
					return "", false, gerr
				}
			}
			rep, repVal, ok, verr := s.gsubReplacementVal(val)
			lastRep = repVal
			return rep, ok, verr
		}
	case repl.IsFunction():
		// Match lstrlib.c:921-923: read live slot 3 and root it BEFORE pushing captures (which run GC).
		cfg.FnRepl = func(caps []luastdlib.CaptureVal) (string, bool, error) {
			if err := box.ensureSlot(s); err != nil {
				return "", false, err
			}
			fn := s.nativeArgSlot(2, repl)
			res, cerr := s.callGSubFunc(fn, caps, len(str))
			if cerr != nil {
				return "", false, cerr
			}
			val := NilValue()
			if len(res) > 0 {
				val = res[0]
			}
			rep, repVal, ok, verr := s.gsubReplacementVal(val)
			lastRep = repVal
			return rep, ok, verr
		}
	default:
		return nil, s.typeArgErr(3, "gsub", "string/function/table", repl, true)
	}
	outStr, count, changed, err := luastdlib.GSubRun(str, pat, cfg)
	if err != nil {
		return nil, box.fail(s, err)
	}
	box.temp.release(s)
	if !changed {
		box.release(s)
		if cur, ok := s.nativeArgSlotOK(0); ok {
			return []Value{cur, IntValue(int64(count))}, nil
		}
		if len(args) > 0 && args[0].IsString() {
			return []Value{args[0], IntValue(int64(count))}, nil
		}
	}
	ls, err := s.Intern(outStr)
	box.freeResBuf(s)
	if err != nil {
		box.release(s)
		return nil, err
	}
	resVal, err := box.pushResult(s, StringValue(ls))
	if err != nil {
		return nil, err
	}
	return []Value{resVal, IntValue(int64(count))}, nil
}

func (s *State) liveNativeArg(args []Value, idx int, gcRan bool) Value {
	v := args[idx]
	if gcRan {
		return s.nativeArgSlot(idx, v)
	}
	return v
}

func (s *State) packValueFromArg(a Value) luastdlib.PackValue {
	switch {
	case a.IsInt():
		return luastdlib.PackIntVal(a.Int())
	case a.IsFloat():
		return luastdlib.PackFloatVal(a.Float())
	case a.IsString():
		return luastdlib.PackStringVal(s.strVal(a))
	default:
		return luastdlib.PackValue{Kind: ^luastdlib.PackKind(0)}
	}
}

func (s *State) packStringFromArg(args []Value, idx int, fmtVal Value, box *luaBufBox) (string, Value, error) {
	a := s.liveNativeArg(args, idx+1, box.gcRan)
	if a.IsString() {
		return s.strVal(a), a, nil
	}
	if a.IsNumber() {
		if s.gcNeedsCheck() {
			if err := box.ensureSlot(s); err != nil {
				return "", NilValue(), err
			}
		}
		res, err := s.coerceArgString(idx+1, a, fmtVal, NilValue())
		if res.gcRan {
			box.gcRan = true
		}
		return res.str, res.val, err
	}
	return "", NilValue(), s.typeArgErr(idx+2, "pack", "string", a, true)
}

func nativeStringPack(s *State, args []Value) (Value, error) {
	fmtRes, err := s.firstStringArg(args, "pack")
	if err != nil {
		return NilValue(), err
	}
	// Match lstrlib.c:1624-1625 (lua_pushnil + luaL_buffinit): reserve one separator slot
	// below the luaL_Buffer placeholder slot so result stack index matches PUC-Rio Lua 5.5.1.
	box := luaBufBox{extraSlots: 1, gcRan: fmtRes.gcRan}
	fmtVal := fmtRes.val
	sc := luastdlib.NewPackScanner(fmtRes.str)
	var stackBuf [64]byte
	out := stackBuf[:0]
	nargs := len(args) - 1

	for {
		step, ok, serr := sc.Next()
		if serr != nil {
			return NilValue(), box.fail(s, serr)
		}
		if !ok {
			return box.finishBytes(s, out)
		}
		if step.Align > 0 {
			if nb, err := box.prepare(s, len(out), int(step.Align), fmtVal, NilValue()); err != nil {
				return NilValue(), box.fail(s, err)
			} else if nb != nil {
				out = adoptLuaBuf(out, nb)
			}
			out = luastdlib.AppendPackZeros(out, int(step.Align))
		}
		if step.Opt == luastdlib.PackOptAlign {
			continue
		}
		if step.Opt == luastdlib.PackOptPadding {
			if nb, err := box.prepare(s, len(out), 1, fmtVal, NilValue()); err != nil {
				return NilValue(), box.fail(s, err)
			} else if nb != nil {
				out = adoptLuaBuf(out, nb)
			}
			out = append(out, 0)
			continue
		}
		if step.ArgIdx >= nargs {
			return NilValue(), box.fail(s, fmt.Errorf("bad argument #%d to 'pack' (value expected)", step.ArgIdx+2))
		}
		switch step.Opt {
		case luastdlib.PackOptInt, luastdlib.PackOptUint, luastdlib.PackOptFloat, luastdlib.PackOptNumber, luastdlib.PackOptDouble:
			v := s.packValueFromArg(s.liveNativeArg(args, step.ArgIdx+1, box.gcRan))
			tmp, n, perr := luastdlib.EncodePackNum(step, v)
			if perr != nil {
				return NilValue(), box.fail(s, perr)
			}
			if nb, err := box.prepare(s, len(out), n, fmtVal, NilValue()); err != nil {
				return NilValue(), box.fail(s, err)
			} else if nb != nil {
				out = adoptLuaBuf(out, nb)
			}
			out = append(out, tmp[:n]...)
		case luastdlib.PackOptChar:
			str, strRoot, serr := s.packStringFromArg(args, step.ArgIdx, fmtVal, &box)
			if serr != nil {
				return NilValue(), box.fail(s, serr)
			}
			if uint64(len(str)) > step.Size {
				return NilValue(), box.fail(s, fmt.Errorf("bad argument #%d to 'pack' (string longer than given size)", step.ArgIdx+2))
			}
			if len(str) > 0 {
				if nb, err := box.prepare(s, len(out), len(str), fmtVal, strRoot); err != nil {
					return NilValue(), box.fail(s, err)
				} else if nb != nil {
					out = adoptLuaBuf(out, nb)
				}
				out = append(out, str...)
			}
			if pad := step.Size - uint64(len(str)); pad > 0 {
				if pad > uint64(math.MaxInt) {
					return NilValue(), box.fail(s, errors.New("result too long"))
				}
				if nb, err := box.prepare(s, len(out), int(pad), fmtVal, NilValue()); err != nil {
					return NilValue(), box.fail(s, err)
				} else if nb != nil {
					out = adoptLuaBuf(out, nb)
				}
				out = luastdlib.AppendPackZeros(out, int(pad))
			}
		case luastdlib.PackOptString:
			str, strRoot, serr := s.packStringFromArg(args, step.ArgIdx, fmtVal, &box)
			if serr != nil {
				return NilValue(), box.fail(s, serr)
			}
			tmp, n, lerr := luastdlib.EncodePackStringLen(step, uint64(len(str)))
			if lerr != nil {
				return NilValue(), box.fail(s, lerr)
			}
			if aerr := sc.AdvanceTotal(uint64(len(str))); aerr != nil {
				return NilValue(), box.fail(s, aerr)
			}
			if nb, err := box.prepare(s, len(out), n, fmtVal, strRoot); err != nil {
				return NilValue(), box.fail(s, err)
			} else if nb != nil {
				out = adoptLuaBuf(out, nb)
			}
			out = append(out, tmp[:n]...)
			if len(str) > 0 {
				if nb, err := box.prepare(s, len(out), len(str), fmtVal, strRoot); err != nil {
					return NilValue(), box.fail(s, err)
				} else if nb != nil {
					out = adoptLuaBuf(out, nb)
				}
				out = append(out, str...)
			}
		case luastdlib.PackOptZstr:
			str, strRoot, serr := s.packStringFromArg(args, step.ArgIdx, fmtVal, &box)
			if serr != nil {
				return NilValue(), box.fail(s, serr)
			}
			if strings.IndexByte(str, 0) >= 0 {
				return NilValue(), box.fail(s, fmt.Errorf("bad argument #%d to 'pack' (string contains zeros)", step.ArgIdx+2))
			}
			if aerr := sc.AdvanceTotal(uint64(len(str)) + 1); aerr != nil {
				return NilValue(), box.fail(s, aerr)
			}
			if len(str) > 0 {
				if nb, err := box.prepare(s, len(out), len(str), fmtVal, strRoot); err != nil {
					return NilValue(), box.fail(s, err)
				} else if nb != nil {
					out = adoptLuaBuf(out, nb)
				}
				out = append(out, str...)
			}
			if nb, err := box.prepare(s, len(out), 1, fmtVal, NilValue()); err != nil {
				return NilValue(), box.fail(s, err)
			} else if nb != nil {
				out = adoptLuaBuf(out, nb)
			}
			out = append(out, 0)
		}
	}
}

func nativeStringUnpack(s *State, args []Value) ([]Value, error) {
	fmtRes, err := s.firstStringArg(args, "unpack")
	if err != nil {
		return nil, err
	}
	gcRan := fmtRes.gcRan
	var dataRes strArg
	if !gcRan && len(args) >= 2 && args[1].IsString() {
		dataRes = strArg{str: s.strVal(args[1]), val: args[1], present: true}
	} else {
		dataRes, err = s.checkStringArgRes(args, 1, "unpack")
		if err != nil {
			return nil, err
		}
		if dataRes.gcRan {
			gcRan = true
		}
	}
	fmtStr := fmtRes.str
	data := dataRes.str
	initPos := int64(1)
	if len(args) >= 3 {
		arg2 := args[2]
		if gcRan {
			arg2 = s.nativeArgSlot(2, arg2)
		}
		if !arg2.IsNil() {
			if arg2.IsInt() {
				initPos = arg2.Int()
			} else {
				var ok bool
				initPos, ok = s.CoerceInt(arg2)
				if !ok {
					return nil, fmt.Errorf("bad argument #3 to 'unpack' (number expected)")
				}
			}
		}
	}
	// Single-pass decode directly onto the active frameNative stack (matching
	// lstrlib.c:1787-1850 str_unpack): each field is pushed and GC-checked incrementally
	// so finalizers and xpcall message handlers see already-decoded fields, finalizers can
	// lift or tighten MemoryLimit before later fields allocate, and rejected long strings
	// never copy onto the Go heap.
	th := s.cur()
	savedTop := th.top
	baseTop := savedTop
	written := 0
	var argPin tempPin
	nextPos, err := luastdlib.UnpackEach(fmtStr, data, initPos, func(pv luastdlib.PackValue) error {
		// th.top already includes written; reserve 2 free slots for this field + nextPos.
		if err := th.checkStackErr(2, "too many results"); err != nil {
			return err
		}
		if baseTop+written+2 > th.stackLen {
			if err := th.ensureStackWithRoots2(s, baseTop+written+2, fmtRes.val, dataRes.val, nil); err != nil {
				return err
			}
		}
		if s.allocCanFail() {
			if !argPin.pinned && argPin.node == nil {
				argPin = s.pinTempValues(fmtRes.val, dataRes.val, NilValue())
			}
			if s.memLimit > 0 {
				if err := s.checkMem(int64(written+2) * 16); err != nil {
					return err
				}
			}
		}
		var v Value
		switch pv.Kind {
		case luastdlib.PackInt:
			v = IntValue(pv.Int)
		case luastdlib.PackFloat:
			v = FloatValue(pv.Flt)
		case luastdlib.PackString:
			str := pv.Str
			if s.memLimit > 0 && len(str) > maxShortStringLen {
				liveDelta, metaDelta, ok := s.arena.AllocCost(luaStringHeaderSize + len(str))
				if !ok {
					return s.memError()
				}
				if err := s.checkMem(liveDelta + metaDelta); err != nil {
					return err
				}
			}
			ls, ierr := s.InternKey(str)
			if ierr != nil {
				return ierr
			}
			v = StringValue(ls)
		}
		th.stackSlice(s.arena)[baseTop+written] = v
		written++
		th.top = baseTop + written
		th.noteStack(th.top)
		if pv.Kind == luastdlib.PackString && s.gcNeedsCheck() {
			if !argPin.pinned && argPin.node == nil {
				argPin = s.pinTempValues(fmtRes.val, dataRes.val, NilValue())
			}
			if gerr := s.gcStepAtCurSlow(); gerr != nil {
				return gerr
			}
		}
		return nil
	})
	argPin.unpin(s)
	if err != nil {
		// Keep already-decoded fields live on the active frameNative stack so xpcall
		// message handlers observe them (matching ldebug.c:840-853); frame unwinding
		// clears all slots afterward.
		var uae *luastdlib.UnpackArgError
		if errors.As(err, &uae) {
			return nil, s.badArgErr(uae.Arg, "unpack", uae.Msg)
		}
		return nil, err
	}
	if baseTop+written+1 > th.stackLen {
		if err := th.ensureStackWithRoots2(s, baseTop+written+1, fmtRes.val, dataRes.val, nil); err != nil {
			return nil, err
		}
	}
	st := th.stackSlice(s.arena)
	st[baseTop+written] = IntValue(nextPos)
	written++
	out := make([]Value, written)
	copy(out, st[baseTop:baseTop+written])
	if !s.IsClosed() {
		if baseTop < th.stackLen {
			fillNil(th.stackSlice(s.arena)[baseTop:min(baseTop+written, th.stackLen)])
		}
		th.top = savedTop
	}
	return out, nil
}

func nativeStringPackSize(s *State, args []Value) ([]Value, error) {
	fmtStr, err := s.checkStringArg(args, 0, "packsize")
	if err != nil {
		return nil, err
	}
	sz, err := luastdlib.PackSize(fmtStr)
	if err != nil {
		return nil, fmt.Errorf("bad argument #1 to 'packsize' (%s)", err.Error())
	}
	return []Value{IntValue(sz)}, nil
}

func (s *State) formatArgFromVal(a Value) luastdlib.FormatArg {
	switch {
	case a.IsNil():
		return luastdlib.NilArg()
	case a.IsBool():
		return luastdlib.BoolArg(a.IsTrue())
	case a.IsInt():
		return luastdlib.IntArg(a.Int())
	case a.IsFloat():
		return luastdlib.FloatArg(a.Float())
	case a.IsString():
		return luastdlib.FormatArg{Kind: luastdlib.ArgString, Str: s.strVal(a), Ptr: s.valueAddr(a)}
	default:
		return luastdlib.FormatArg{Kind: luastdlib.ArgPointer, Ptr: s.valueAddr(a)}
	}
}

func (s *State) formatToStringSlot(a Value, argSlot int, fmtVal Value, box *luaBufBox) (string, Value, error) {
	if err := box.ensureSlot(s); err != nil {
		return "", NilValue(), err
	}
	pin := s.pinTempValues(fmtVal, NilValue(), NilValue())
	str, root, err := s.toStringSlot(a, argSlot)
	pin.unpin(s)
	box.gcRan = true
	return str, root, err
}

func nativeStringFormatStdlib(s *State, args []Value) (Value, error) {
	fmtRes, err := s.firstStringArg(args, "format")
	if err != nil {
		return NilValue(), err
	}
	box := luaBufBox{gcRan: fmtRes.gcRan}
	fmtVal := fmtRes.val
	sc := luastdlib.NewFormatScanner(fmtRes.str)
	var stackBuf [128]byte
	out := stackBuf[:0]
	nargs := len(args) - 1

	for {
		tok, ok := sc.Next()
		if !ok {
			return box.finishBytes(s, out)
		}
		switch tok.Kind {
		case luastdlib.FormatTokLit:
			// Match lstrlib.c:1294-1297 (luaL_addchar per literal byte): step logicalCap
			// along Lua 5.5.1's 1.5x sequence while bulk-copying the literal run.
			if nb, err := box.prepareStepwise(s, len(out), len(tok.Lit), fmtVal, NilValue()); err != nil {
				return NilValue(), box.fail(s, err)
			} else if nb != nil {
				out = adoptLuaBuf(out, nb)
			}
			out = append(out, tok.Lit...)
		case luastdlib.FormatTokPercent:
			if nb, err := box.prepareStepwise(s, len(out), 1, fmtVal, NilValue()); err != nil {
				return NilValue(), box.fail(s, err)
			} else if nb != nil {
				out = adoptLuaBuf(out, nb)
			}
			out = append(out, '%')
		case luastdlib.FormatTokConv:
			// Match lstrlib.c:1299-1304: reserve MAX_ITEM on the buffer before reading the
			// conversion argument so first-box expansion runs GC before argument access.
			if nb, err := box.prepare(s, len(out), luastdlib.FormatMaxItem, fmtVal, NilValue()); err != nil {
				return NilValue(), box.fail(s, err)
			} else if nb != nil {
				out = adoptLuaBuf(out, nb)
			}
			if idx := sc.NextArgIdx(); idx >= nargs {
				return NilValue(), box.fail(s, fmt.Errorf("bad argument #%d to 'format' (no value)", idx+2))
			}
			conv, serr := sc.ScanConv()
			if serr != nil {
				return NilValue(), box.fail(s, serr)
			}
			if conv.Spec == 'f' {
				if nb, err := box.prepare(s, len(out), luastdlib.FormatMaxItemF, fmtVal, NilValue()); err != nil {
					return NilValue(), box.fail(s, err)
				} else if nb != nil {
					out = adoptLuaBuf(out, nb)
				}
			}
			argSlot := conv.ArgIdx + 1
			a := s.liveNativeArg(args, argSlot, box.gcRan)
			if conv.Spec == 's' {
				var str string
				var strRoot Value
				if a.IsString() && !s.allocCanFail() && !s.gcNeedsCheck() &&
					(s.stringMetaRef == arena.NullRef || arena.AsSmall[Table](s.arena, s.stringMetaRef).RawGetStr(s, s.intern.tms[TMToString]).IsNil()) {
					str = s.strVal(a)
					strRoot = a
				} else {
					var terr error
					str, strRoot, terr = s.formatToStringSlot(a, argSlot, fmtVal, &box)
					if terr != nil {
						return NilValue(), box.fail(s, terr)
					}
				}
				ps, pf, extra, perr := conv.PrepareString(str)
				if perr != nil {
					return NilValue(), box.fail(s, perr)
				}
				// Keep strRoot rooted across box.prepare (which may run GC on first box spill,
				// matching lstrlib.c:1359-1374 + lauxlib.c:663-670 keeping luaL_tolstring's result
				// on stack until after memcpy into the buffer).
				if nb, err := box.prepare(s, len(out), extra, fmtVal, strRoot); err != nil {
					return NilValue(), box.fail(s, err)
				} else if nb != nil {
					out = adoptLuaBuf(out, nb)
				}
				out = luastdlib.AppendFormattedString(out, ps, pf, len(conv.Form) != 2)
				continue
			}
			if conv.Spec == 'q' && a.IsString() {
				// Match lstrlib.c:1132-1155 (addquoted via luaL_addchar) in a single pass
				// directly into out: no length pre-scan and no intermediate Builder copy.
				str := s.strVal(a)
				if nb, err := box.prepareStepwise(s, len(out), 1, fmtVal, a); err != nil {
					return NilValue(), box.fail(s, err)
				} else if nb != nil {
					out = adoptLuaBuf(out, nb)
				}
				out = append(out, '"')
				for pos := 0; pos < len(str); {
					if run := luastdlib.ScanQuotedRun(str, pos); run > 0 {
						if nb, err := box.prepareStepwise(s, len(out), run, fmtVal, a); err != nil {
							return NilValue(), box.fail(s, err)
						} else if nb != nil {
							out = adoptLuaBuf(out, nb)
						}
						out = append(out, str[pos:pos+run]...)
						pos += run
						continue
					}
					var escBuf [4]byte
					esc := luastdlib.AppendQuotedEscape(escBuf[:0], str, pos)
					if nb, err := box.prepareStepwise(s, len(out), len(esc), fmtVal, a); err != nil {
						return NilValue(), box.fail(s, err)
					} else if nb != nil {
						out = adoptLuaBuf(out, nb)
					}
					out = append(out, esc...)
					pos++
				}
				if nb, err := box.prepareStepwise(s, len(out), 1, fmtVal, a); err != nil {
					return NilValue(), box.fail(s, err)
				} else if nb != nil {
					out = adoptLuaBuf(out, nb)
				}
				out = append(out, '"')
				continue
			}
			arg := s.formatArgFromVal(a)
			var aerr error
			out, aerr = conv.AppendConv(out, arg)
			if aerr != nil {
				return NilValue(), box.fail(s, aerr)
			}
		}
	}
}

// --- utf8 library ---

func nativeUTF8Char(s *State, args []Value) ([]Value, error) {
	if s.memLimit > 0 && len(args) > 0 {
		// Check budget before allocating the transient []int64 and encoded UTF-8 buffer.
		if err := s.checkMem(int64(len(args))*9 + 48); err != nil {
			return nil, err
		}
	}
	cps := make([]int64, len(args))
	for i, a := range args {
		cp, ok := s.CoerceInt(a)
		if !ok {
			return nil, fmt.Errorf("bad argument #%d to 'utf8.char' (number expected)", i+1)
		}
		cps[i] = cp
	}
	res, err := luastdlib.Char(cps, true)
	if err != nil {
		return nil, err
	}
	ls, err := s.Intern(res)
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

func nativeUTF8Codepoint(s *State, args []Value) ([]Value, error) {
	str, err := s.checkStringArg(args, 0, "codepoint")
	if err != nil {
		return nil, err
	}
	i := int64(1)
	if len(args) >= 2 && !args[1].IsNil() {
		var ok bool
		i, ok = s.CoerceInt(args[1])
		if !ok {
			return nil, fmt.Errorf("bad argument #2 to 'codepoint'")
		}
	}
	j := i
	if len(args) >= 3 && !args[2].IsNil() {
		var ok bool
		j, ok = s.CoerceInt(args[2])
		if !ok {
			return nil, fmt.Errorf("bad argument #3 to 'codepoint'")
		}
	}
	lax := len(args) >= 4 && !args[3].IsFalsy()
	// Pass 1: validate UTF-8 and count codepoints with zero allocations, stopping early
	// before any slice allocation if the final []Value result would exceed memLimit.
	var count int64
	th := s.cur()
	if err := luastdlib.CodepointEach(str, i, j, lax, func(_ int64) error {
		count++
		if err := th.checkStackErr(count, "string slice too long"); err != nil {
			return err
		}
		if s.memLimit > 0 && count&63 == 0 {
			if err := s.checkMem(count * 16); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, nil
	}
	if s.memLimit > 0 {
		if err := s.checkMem(count * 16); err != nil {
			return nil, err
		}
	}
	// Pass 2: fill a single exact-sized []Value slice with no transient []int64 allocation.
	out := make([]Value, 0, count)
	if err := luastdlib.CodepointEach(str, i, j, lax, func(cp int64) error {
		out = append(out, IntValue(cp))
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

func nativeUTF8Len(s *State, args []Value) ([]Value, error) {
	str, err := s.checkStringArg(args, 0, "len")
	if err != nil {
		return nil, err
	}
	i := int64(1)
	if len(args) >= 2 && !args[1].IsNil() {
		var ok bool
		i, ok = s.CoerceInt(args[1])
		if !ok {
			return nil, fmt.Errorf("bad argument #2 to 'len'")
		}
	}
	j := int64(-1)
	if len(args) >= 3 && !args[2].IsNil() {
		var ok bool
		j, ok = s.CoerceInt(args[2])
		if !ok {
			return nil, fmt.Errorf("bad argument #3 to 'len'")
		}
	}
	lax := len(args) >= 4 && !args[3].IsFalsy()
	cnt, errPos, err := luastdlib.Len(str, i, j, lax)
	if err != nil {
		return nil, err
	}
	if errPos > 0 {
		return []Value{NilValue(), IntValue(errPos)}, nil
	}
	return []Value{IntValue(cnt)}, nil
}

var (
	utf8CodesStrictIter = &NativeFunc{
		Name: "utf8_codes_iter",
		Fn:   makeUTF8CodesIterFn(false),
	}
	utf8CodesLaxIter = &NativeFunc{
		Name: "utf8_codes_iter",
		Fn:   makeUTF8CodesIterFn(true),
	}
)

func makeUTF8CodesIterFn(lax bool) func(*State, []Value) ([]Value, error) {
	return func(s *State, iargs []Value) ([]Value, error) {
		sv, err := s.checkStringArg(iargs, 0, "codes")
		if err != nil {
			return nil, err
		}
		pos := int64(0)
		if len(iargs) >= 2 && !iargs[1].IsNil() {
			var ok bool
			pos, ok = s.CoerceInt(iargs[1])
			if !ok {
				return nil, fmt.Errorf("bad argument #2 to 'codes' (number expected)")
			}
		}
		nextPos, cp, ok, err := luastdlib.Next(sv, pos, lax)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, nil
		}
		return []Value{IntValue(nextPos), IntValue(cp)}, nil
	}
}

func nativeUTF8Codes(s *State, args []Value) ([]Value, error) {
	str, err := s.checkStringArg(args, 0, "codes")
	if err != nil {
		return nil, err
	}
	if err := luastdlib.ValidCodesInit(str); err != nil {
		return nil, err
	}
	lax := len(args) >= 2 && !args[1].IsFalsy()
	var strVal Value
	pinned := false
	var mark int
	if args[0].IsString() {
		strVal = args[0]
	} else {
		ls, ierr := s.Intern(str)
		if ierr != nil {
			return nil, ierr
		}
		strVal = StringValue(ls)
		if s.allocCanFail() {
			mark = s.PinTempMark()
			if err := s.PinTemp(strVal); err != nil {
				s.UnpinTemp(mark)
				return nil, err
			}
			pinned = true
		}
	}
	iter := utf8CodesStrictIter
	if lax {
		iter = utf8CodesLaxIter
	}
	native1, err := s.NewNative(iter)
	if pinned {
		s.UnpinTemp(mark)
	}
	if err != nil {
		return nil, err
	}
	return []Value{native1, strVal, IntValue(0)}, nil
}

// nativeUTF8Offset implements Lua 5.5.1 two-return utf8.offset(s, n [, i]) -> start, end!
func nativeUTF8Offset(s *State, args []Value) ([]Value, error) {
	str, err := s.checkStringArg(args, 0, "offset")
	if err != nil {
		return nil, err
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("bad argument #2 to 'offset' (number expected)")
	}
	n, ok := s.CoerceInt(args[1])
	if !ok {
		return nil, fmt.Errorf("bad argument #2 to 'offset' (number expected)")
	}
	i := int64(1)
	if n < 0 {
		i = int64(len(str)) + 1
	}
	if len(args) >= 3 && !args[2].IsNil() {
		i, ok = s.CoerceInt(args[2])
		if !ok {
			return nil, fmt.Errorf("bad argument #3 to 'offset' (number expected)")
		}
	}
	start, end, found, err := luastdlib.Offset(str, n, i)
	if err != nil {
		return nil, err
	}
	if !found {
		return []Value{NilValue()}, nil
	}
	return []Value{IntValue(start), IntValue(end)}, nil
}

type limitedStringWriter struct {
	s   *State
	buf tempByteBuf
}

func (w *limitedStringWriter) Write(p []byte) (int, error) {
	if err := w.buf.appendBytes(w.s, p, 256); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *limitedStringWriter) WriteString(str string) (int, error) {
	if err := w.buf.appendString(w.s, str, 256); err != nil {
		return 0, err
	}
	return len(str), nil
}

func nativeStringDump(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || !args[0].IsClosure() {
		return nil, fmt.Errorf("bad argument #1 to 'dump' (Lua function expected)")
	}
	strip := len(args) >= 2 && !args[1].IsFalsy()
	p := s.boundProtoOf(s.asClosure(args[0])).proto
	if s.closeSelfPending {
		return nil, errCoroCloseSelf
	}
	var temp tempMemTracker
	roots := args[:1]
	w := limitedStringWriter{
		s: s,
		buf: tempByteBuf{
			temp:   &temp,
			roots:  roots,
			maxLen: maxLuaStringLen,
		},
	}
	defer w.buf.release(s)
	var checkDumpMem func(int64) error
	if s.memLimit > 0 {
		checkDumpMem = func(n int64) error {
			w.buf.baseBytes = n
			return w.buf.syncTemp(s)
		}
	}
	if err := bytecode.DumpToWithLimit(&w, p, strip, checkDumpMem); err != nil {
		return nil, err
	}
	// Dumper scratch (4 KiB flush buffer + dedup map) is now unreachable; keep cap(w.buf.buf)
	// in Temporary until s.Intern copies the dumped bytes into State.arena.
	w.buf.baseBytes = 0
	if err := w.buf.syncTemp(s); err != nil {
		return nil, err
	}
	b := w.buf.buf
	ls, err := s.Intern(unsafe.String(unsafe.SliceData(b), len(b)))
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

// Unused math import guard if needed
var _ = math.IsNaN
