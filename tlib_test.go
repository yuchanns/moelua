package moelua_test

import (
	"encoding/binary"
	"math"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/yuchanns/moelua"
)

// TestLibStats tracks external string lifetimes and allocation hooks observed by InstallTestLib.
type TestLibStats struct {
	ExternCreated  atomic.Int64
	ExternReleased atomic.Int64
}

// InstallTestLib installs a pure black-box Lua 5.5.1 T test library (analogous to PUC-Rio ltests.c)
// built exclusively on the public package moelua API (zero internal package imports).
func InstallTestLib(s *moelua.State) (*TestLibStats, error) {
	stats := &TestLibStats{}

	tTbl, err := s.NewTable(0, 20)
	if err != nil {
		return nil, err
	}

	// T.externstr(str): creates an allocated external string backed by a fresh []byte copy.
	externStrFn := func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		b, err := st.CheckBytes(args, 1)
		if err != nil {
			return nil, err
		}
		stats.ExternCreated.Add(1)
		v, err := st.ExternalString(b, func() {
			stats.ExternReleased.Add(1)
		})
		if err != nil {
			return nil, err
		}
		return []moelua.Value{v}, nil
	}

	// T.externKstr(str): creates a fixed read-only external string backed by immutable Go string.
	externKStrFn := func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		str, err := st.CheckString(args, 1)
		if err != nil {
			return nil, err
		}
		stats.ExternCreated.Add(1)
		v, err := st.ExternalStringReadOnly(str, func() {
			stats.ExternReleased.Add(1)
		})
		if err != nil {
			return nil, err
		}
		return []moelua.Value{v}, nil
	}

	// T.testC(code, ...): compact stack-machine C API test interpreter matching ltests.c syntax
	// for unmodified PUC-Rio Lua 5.5.1 test scripts (strings.lua pushfstring tests, etc.) and
	// core C API host commands.
	testCFn := func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		code, err := st.CheckString(args, 1)
		if err != nil {
			return nil, err
		}
		// Mirror ltests.c initial stack layout: stack[0] = code, stack[1..] = extra args.
		stack := make([]moelua.Value, len(args))
		copy(stack, args)

		resolveIdx := func(idx int) int {
			if idx < 0 {
				return len(stack) + idx
			}
			return idx - 1
		}
		at := func(idx int) moelua.Value {
			p := resolveIdx(idx)
			if p < 0 || p >= len(stack) {
				return moelua.None()
			}
			return stack[p]
		}
		pop := func() moelua.Value {
			if len(stack) == 0 {
				return moelua.None()
			}
			v := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			return v
		}

		// Split commands by ';' or ','.
		cmds := strings.FieldsFunc(code, func(r rune) bool {
			return r == ';' || r == ','
		})
		for _, rawCmd := range cmds {
			fields := strings.Fields(rawCmd)
			if len(fields) == 0 {
				continue
			}
			op := fields[0]
			switch op {
			case "pushfstringI":
				// Uses stack[-2] as format string and stack[-1] as integer arg (matching ltests.c).
				fmtStr, _ := st.ToString(at(-2))
				n, _ := st.CoerceInt(at(-1))
				v, err := st.PushFString(fmtStr, int(n))
				if err != nil {
					return nil, err
				}
				stack = append(stack, v)
			case "pushfstringS":
				fmtStr, _ := st.ToString(at(-2))
				sArg, _ := st.ToString(at(-1))
				v, err := st.PushFString(fmtStr, sArg)
				if err != nil {
					return nil, err
				}
				stack = append(stack, v)
			case "pushfstringP":
				fmtStr, _ := st.ToString(at(-2))
				v, err := st.PushFString(fmtStr, at(-1))
				if err != nil {
					return nil, err
				}
				stack = append(stack, v)
			case "pushnum":
				f, _ := strconv.ParseFloat(fields[1], 64)
				stack = append(stack, moelua.Float(f))
			case "pushint":
				iv, _ := strconv.ParseInt(fields[1], 10, 64)
				stack = append(stack, moelua.Int(iv))
			case "pushstring":
				sv, err := st.String(fields[1])
				if err != nil {
					return nil, err
				}
				stack = append(stack, sv)
			case "pushnil":
				stack = append(stack, moelua.Nil())
			case "pushvalue":
				idx, _ := strconv.Atoi(fields[1])
				stack = append(stack, at(idx))
			case "pop":
				n, _ := strconv.Atoi(fields[1])
				if n > len(stack) {
					n = len(stack)
				}
				stack = stack[:len(stack)-n]
			case "concat":
				n, _ := strconv.Atoi(fields[1])
				vals := append([]moelua.Value(nil), stack[len(stack)-n:]...)
				stack = stack[:len(stack)-n]
				v, err := st.Concat(vals...)
				if err != nil {
					return nil, err
				}
				stack = append(stack, v)
			case "len":
				idx, _ := strconv.Atoi(fields[1])
				v, err := st.Len(at(idx))
				if err != nil {
					return nil, err
				}
				stack = append(stack, v)
			case "rawlen":
				idx, _ := strconv.Atoi(fields[1])
				stack = append(stack, moelua.Int(st.RawLen(at(idx))))
			case "rawequal":
				i1, _ := strconv.Atoi(fields[1])
				i2, _ := strconv.Atoi(fields[2])
				stack = append(stack, moelua.Bool(st.RawEqual(at(i1), at(i2))))
			case "compare":
				opName := fields[1]
				i1, _ := strconv.Atoi(fields[2])
				i2, _ := strconv.Atoi(fields[3])
				var cmp moelua.CompareOp
				switch opName {
				case "EQ":
					cmp = moelua.CmpEQ
				case "LT":
					cmp = moelua.CmpLT
				case "LE":
					cmp = moelua.CmpLE
				}
				ok, err := st.Compare(cmp, at(i1), at(i2))
				if err != nil {
					return nil, err
				}
				stack = append(stack, moelua.Bool(ok))
			case "gettable":
				idx, _ := strconv.Atoi(fields[1])
				key := pop()
				v, err := st.Index(at(idx), key)
				if err != nil {
					return nil, err
				}
				stack = append(stack, v)
			case "settable":
				idx, _ := strconv.Atoi(fields[1])
				val := pop()
				key := pop()
				if err := st.SetIndex(at(idx), key, val); err != nil {
					return nil, err
				}
			case "toclose":
				idx, _ := strconv.Atoi(fields[1])
				if err := st.MarkToBeClosed(at(idx), resolveIdx(idx)+1); err != nil {
					return nil, err
				}
			case "closeslot":
				idx, _ := strconv.Atoi(fields[1])
				if err := st.CloseSlot(resolveIdx(idx) + 1); err != nil {
					return nil, err
				}
			case "error":
				return nil, st.RaiseError(pop())
			case "return":
				if len(fields) >= 2 && fields[1] == "*" {
					return stack, nil
				}
				n := 0
				if len(fields) >= 2 {
					n, _ = strconv.Atoi(fields[1])
				}
				if n > len(stack) {
					n = len(stack)
				}
				return stack[len(stack)-n:], nil
			default:
				return nil, st.Errorf("T.testC: unknown command %q", op)
			}
		}
		return nil, nil
	}

	// T.newuserdata(size [, nuvalue])
	newUdataFn := func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		size, err := st.CheckInt(args, 1)
		if err != nil {
			return nil, err
		}
		nuv, err := st.OptInt(args, 2, 0)
		if err != nil {
			return nil, err
		}
		ud, _, err := st.NewUserdataBytes(int(size), int(nuv))
		if err != nil {
			return nil, err
		}
		return []moelua.Value{ud}, nil
	}

	// T.udataval(ud): returns opaque address of userdata as integer.
	udataValFn := func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		v, err := st.CheckAny(args, 1)
		if err != nil {
			return nil, err
		}
		return []moelua.Value{moelua.Int(int64(st.ToPointer(v)))}, nil
	}

	// T.pushuserdata(addr): pushes a light userdata carrying integer address.
	pushUdataFn := func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		addr, err := st.CheckInt(args, 1)
		if err != nil {
			return nil, err
		}
		return []moelua.Value{moelua.LightUserdata(uintptr(addr))}, nil
	}

	// T.ref(v) / T.unref(r) on the Lua registry (Lua 5.5 t[1] free list).
	refFn := func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		v := moelua.Nil()
		if len(args) > 0 {
			v = args[0]
		}
		r, err := st.Registry().Ref(v)
		if err != nil {
			return nil, err
		}
		return []moelua.Value{moelua.Int(int64(r))}, nil
	}
	unrefFn := func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		r, err := st.CheckInt(args, 1)
		if err != nil {
			return nil, err
		}
		st.Registry().Unref(int(r))
		return nil, nil
	}

	// T.closethread(th)
	closeThreadFn := func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		v, err := st.CheckType(args, 1, moelua.TypeThread)
		if err != nil {
			return nil, err
		}
		th, _ := st.ThreadOf(v)
		if err := th.Close(); err != nil {
			return []moelua.Value{moelua.Bool(false), moelua.Int(int64(moelua.ErrRun))}, nil
		}
		return []moelua.Value{moelua.Bool(true)}, nil
	}

	// T.totalmem([limit])
	totalMemFn := func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		if len(args) > 0 && !args[0].IsNil() {
			lim, err := st.CheckInt(args, 1)
			if err != nil {
				return nil, err
			}
			st.SetMemoryLimit(lim)
		}
		return []moelua.Value{moelua.Int(st.MemoryUsage())}, nil
	}

	// T.alloccount([limit]): fails allocations once limit is reached; nil clears hook.
	allocCountFn := func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		if len(args) == 0 || args[0].IsNil() {
			st.SetAllocHook(nil)
			return nil, nil
		}
		limit, err := st.CheckInt(args, 1)
		if err != nil {
			return nil, err
		}
		rem := limit
		st.SetAllocHook(func(oldSize, newSize int64) bool {
			if newSize <= oldSize {
				return true
			}
			if rem <= 0 {
				return false
			}
			rem--
			return true
		})
		return nil, nil
	}

	// T.setyhook(mask [, count]): installs a yieldable Go host hook.
	setYHookFn := func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		if len(args) == 0 || args[0].IsNil() {
			st.SetHostHook(nil, 0, 0)
			return nil, nil
		}
		maskStr, err := st.CheckString(args, 1)
		if err != nil {
			return nil, err
		}
		count, err := st.OptInt(args, 2, 0)
		if err != nil {
			return nil, err
		}
		var mask moelua.HookMask
		if strings.ContainsRune(maskStr, 'c') {
			mask |= moelua.HookMaskCall
		}
		if strings.ContainsRune(maskStr, 'r') {
			mask |= moelua.HookMaskRet
		}
		if strings.ContainsRune(maskStr, 'l') {
			mask |= moelua.HookMaskLine
		}
		if count > 0 {
			mask |= moelua.HookMaskCount
		}
		st.SetHostHook(func(_ *moelua.State, ev moelua.HookEvent, _ int) error {
			if ev == moelua.HookLine || ev == moelua.HookCount {
				return moelua.ErrHookYield
			}
			return nil
		}, mask, int(count))
		return nil, nil
	}

	// T.d2s(num) / T.s2d(str): little-endian IEEE-754 float64 serialization.
	d2sFn := func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		n, err := st.CheckNumber(args, 1)
		if err != nil {
			return nil, err
		}
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], math.Float64bits(n))
		v, err := st.Bytes(buf[:])
		if err != nil {
			return nil, err
		}
		return []moelua.Value{v}, nil
	}
	s2dFn := func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		b, err := st.CheckBytes(args, 1)
		if err != nil {
			return nil, err
		}
		if len(b) < 8 {
			return nil, st.ArgError(1, "need at least 8 bytes")
		}
		f := math.Float64frombits(binary.LittleEndian.Uint64(b[:8]))
		return []moelua.Value{moelua.Float(f)}, nil
	}

	if err := tTbl.SetFuncs([]moelua.FuncEntry{
		{Name: "externstr", Func: externStrFn},
		{Name: "externKstr", Func: externKStrFn},
		{Name: "testC", Func: testCFn},
		{Name: "newuserdata", Func: newUdataFn},
		{Name: "udataval", Func: udataValFn},
		{Name: "pushuserdata", Func: pushUdataFn},
		{Name: "ref", Func: refFn},
		{Name: "unref", Func: unrefFn},
		{Name: "closethread", Func: closeThreadFn},
		{Name: "totalmem", Func: totalMemFn},
		{Name: "alloccount", Func: allocCountFn},
		{Name: "setyhook", Func: setYHookFn},
		{Name: "d2s", Func: d2sFn},
		{Name: "s2d", Func: s2dFn},
	}); err != nil {
		return nil, err
	}
	if err := s.SetGlobal("T", tTbl.Value()); err != nil {
		return nil, err
	}
	return stats, nil
}
