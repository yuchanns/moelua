// Copyright 2026 MoeLua Contributors. All rights reserved.
// Use of this source code is governed by the Apache License 2.0
// that can be found in the LICENSE file at the repository root.

// Command moelua_capi is the pure black-box Go 1.27 host-API mirror of
// bench/compare/clua_capi/clua_capi.c. It imports ONLY the public root
// package github.com/yuchanns/moelua (zero internal/vm/compiler imports)
// and exposes table H to drive the frozen single-source host-API corpus
// under bench/compare/testdata/capi/ for byte-exact comparison against
// PUC-Rio C Lua 5.5.1 (build/clua_capi).
package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"

	"github.com/yuchanns/moelua"
)

func statusName(st moelua.ErrorKind) string {
	switch st {
	case moelua.ErrOK:
		return "OK"
	case moelua.ErrYield:
		return "YIELD"
	case moelua.ErrRun:
		return "ERRRUN"
	case moelua.ErrSyntax:
		return "ERRSYNTAX"
	case moelua.ErrMem:
		return "ERRMEM"
	case moelua.ErrErr:
		return "ERRERR"
	case moelua.ErrFile:
		return "ERRFILE"
	default:
		return "UNKNOWN"
	}
}

func errStatusName(err error) string {
	if err == nil {
		return "OK"
	}
	if errors.Is(err, moelua.ErrYielded) {
		return "YIELD"
	}
	if le, ok := errors.AsType[*moelua.LuaError](err); ok {
		return statusName(le.ErrorKind())
	}
	return "ERRRUN"
}

func argAt(args []moelua.Value, idx int) moelua.Value {
	if idx < 1 || idx > len(args) {
		return moelua.None()
	}
	return args[idx-1]
}

func typeFromName(s *moelua.State, name string) (moelua.ValueType, error) {
	switch name {
	case "nil":
		return moelua.TypeNil, nil
	case "boolean":
		return moelua.TypeBoolean, nil
	case "lightuserdata":
		return moelua.TypeLightUserdata, nil
	case "number":
		return moelua.TypeNumber, nil
	case "string":
		return moelua.TypeString, nil
	case "table":
		return moelua.TypeTable, nil
	case "function":
		return moelua.TypeFunction, nil
	case "userdata":
		return moelua.TypeUserdata, nil
	case "thread":
		return moelua.TypeThread, nil
	default:
		return moelua.TypeNone, s.Errorf("unknown type name '%s'", name)
	}
}

func gcParamFromName(s *moelua.State, name string) (moelua.GCParamKind, error) {
	switch name {
	case "minormul":
		return moelua.GCParamMinorMul, nil
	case "majorminor":
		return moelua.GCParamMajorMinor, nil
	case "minormajor":
		return moelua.GCParamMinorMajor, nil
	case "pause":
		return moelua.GCParamPause, nil
	case "stepmul":
		return moelua.GCParamStepMul, nil
	case "stepsize":
		return moelua.GCParamStepSize, nil
	default:
		return 0, s.Errorf("unknown gc param '%s'", name)
	}
}

// mapCLibMask converts a PUC-Rio Lua 5.5 lualib.h bitmask into moelua.LibMask.
func mapCLibMask(bits int64) moelua.LibMask {
	if bits == -1 {
		return moelua.LibAll
	}
	var m moelua.LibMask
	if bits&(1<<0) != 0 { // LUA_GLIBK
		m |= moelua.LibBase | moelua.LibBaseFile
	}
	if bits&(1<<1) != 0 { // LUA_LOADLIBK
		m |= moelua.LibPackage
	}
	if bits&(1<<2) != 0 { // LUA_COLIBK
		m |= moelua.LibCoroutine
	}
	if bits&(1<<3) != 0 { // LUA_DBLIBK
		m |= moelua.LibDebug
	}
	if bits&(1<<4) != 0 { // LUA_IOLIBK
		m |= moelua.LibIO
	}
	if bits&(1<<5) != 0 { // LUA_MATHLIBK
		m |= moelua.LibMath
	}
	if bits&(1<<6) != 0 { // LUA_OSLIBK
		m |= moelua.LibOS
	}
	if bits&(1<<7) != 0 { // LUA_STRLIBK
		m |= moelua.LibString
	}
	if bits&(1<<8) != 0 { // LUA_TABLIBK
		m |= moelua.LibTable
	}
	if bits&(1<<9) != 0 { // LUA_UTF8LIBK
		m |= moelua.LibUTF8
	}
	return m
}

func makeHTable(s *moelua.State) (moelua.Table, error) {
	var extstrReleases int64

	closureAccessor := func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		op, err := st.CheckString(args, 1)
		if err != nil {
			return nil, err
		}
		idx, err := st.CheckInt(args, 2)
		if err != nil {
			return nil, err
		}
		switch op {
		case "get":
			v := st.ClosureUpvalue(int(idx))
			if v.IsNone() {
				v = moelua.Nil()
			}
			return []moelua.Value{v}, nil
		case "set":
			val := argAt(args, 3)
			if val.IsNone() {
				val = moelua.Nil()
			}
			st.SetClosureUpvalue(int(idx), val)
			return nil, nil
		default:
			return nil, st.Errorf("unknown op '%s'", op)
		}
	}

	invokeKFn := func(st *moelua.State, kfn moelua.Value, status moelua.ErrorKind, rargs []moelua.Value) ([]moelua.Value, error) {
		stVal, err := st.String(statusName(status))
		if err != nil {
			return nil, err
		}
		callArgs := make([]moelua.Value, 1+len(rargs))
		callArgs[0] = stVal
		copy(callArgs[1:], rargs)
		return st.Call(kfn, callArgs...)
	}

	entries := []moelua.FuncEntry{
		// ---- 1. Version, types, values, arith, compare, formatting ----
		{Name: "version", Func: func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			return []moelua.Value{moelua.Float(st.Version())}, nil
		}},
		{Name: "typename", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			v, err := st.String(argAt(args, 1).Type().String())
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "typename_none", Func: func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			v, err := st.String(moelua.TypeNone.String())
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "is_checks", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			v := argAt(args, 1)
			return []moelua.Value{
				moelua.Bool(v.IsNil()),
				moelua.Bool(v.IsNone()),
				moelua.Bool(v.IsNoneOrNil()),
				moelua.Bool(v.IsBool()),
				moelua.Bool(v.IsInteger()),
				moelua.Bool(st.CanCoerceNumber(v)),
				moelua.Bool(v.CanCoerceString()),
				moelua.Bool(v.IsTable()),
				moelua.Bool(v.IsFunction()),
				moelua.Bool(v.IsGoFunction()),
				moelua.Bool(v.IsAnyUserdata()),
				moelua.Bool(v.IsLightUserdata()),
				moelua.Bool(v.IsThread()),
			}, nil
		}},
		{Name: "to_bool", Func: func(_ *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			return []moelua.Value{moelua.Bool(argAt(args, 1).ToBool())}, nil
		}},
		{Name: "to_number", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			if n, ok := st.ToNumber(argAt(args, 1)); ok {
				return []moelua.Value{moelua.Float(n), moelua.Bool(true)}, nil
			}
			return []moelua.Value{moelua.Nil(), moelua.Bool(false)}, nil
		}},
		{Name: "to_integer", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			if n, ok := st.ToInteger(argAt(args, 1)); ok {
				return []moelua.Value{moelua.Int(n), moelua.Bool(true)}, nil
			}
			return []moelua.Value{moelua.Nil(), moelua.Bool(false)}, nil
		}},
		{Name: "to_string", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			str, ok := st.ToString(argAt(args, 1))
			if !ok {
				return []moelua.Value{moelua.Nil(), moelua.Bool(false)}, nil
			}
			v, err := st.String(str)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v, moelua.Bool(true)}, nil
		}},
		{Name: "coerce_string", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			v, _, ok, err := st.CoerceString(argAt(args, 1))
			if err != nil {
				return nil, err
			}
			if !ok {
				return []moelua.Value{moelua.Nil(), moelua.Bool(false)}, nil
			}
			return []moelua.Value{v, moelua.Bool(true)}, nil
		}},
		{Name: "rawlen", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			return []moelua.Value{moelua.Int(int64(st.RawLen(argAt(args, 1))))}, nil
		}},
		{Name: "lightud", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			id, err := st.CheckInt(args, 1)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{moelua.LightUserdata(uintptr(id))}, nil
		}},
		{Name: "lightud_id", Func: func(_ *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			if addr, ok := argAt(args, 1).LightUserdata(); ok {
				return []moelua.Value{moelua.Int(int64(addr)), moelua.Bool(true)}, nil
			}
			return []moelua.Value{moelua.Nil(), moelua.Bool(false)}, nil
		}},
		{Name: "topointer_nonzero", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			return []moelua.Value{moelua.Bool(st.ToPointer(argAt(args, 1)) != 0)}, nil
		}},
		{Name: "rawequal", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			return []moelua.Value{moelua.Bool(st.RawEqual(argAt(args, 1), argAt(args, 2)))}, nil
		}},
		{Name: "arith", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			names := []string{
				"add", "sub", "mul", "mod", "pow", "div", "idiv",
				"band", "bor", "bxor", "shl", "shr", "unm", "bnot",
			}
			ops := []moelua.ArithOp{
				moelua.OpAdd, moelua.OpSub, moelua.OpMul, moelua.OpMod, moelua.OpPow, moelua.OpDiv, moelua.OpIDiv,
				moelua.OpBAnd, moelua.OpBOr, moelua.OpBXor, moelua.OpShl, moelua.OpShr, moelua.OpUnm, moelua.OpBNot,
			}
			idx, err := st.CheckOption(args, 1, "", names)
			if err != nil {
				return nil, err
			}
			res, err := st.Arith(ops[idx], argAt(args, 2), argAt(args, 3))
			if err != nil {
				return nil, err
			}
			return []moelua.Value{res}, nil
		}},
		{Name: "compare", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			names := []string{"eq", "lt", "le"}
			ops := []moelua.CompareOp{moelua.OpEq, moelua.OpLt, moelua.OpLe}
			idx, err := st.CheckOption(args, 1, "", names)
			if err != nil {
				return nil, err
			}
			ok, err := st.Compare(ops[idx], argAt(args, 2), argAt(args, 3))
			if err != nil {
				return nil, err
			}
			return []moelua.Value{moelua.Bool(ok)}, nil
		}},
		{Name: "concat", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			v, err := st.Concat(args...)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "len", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			v, err := st.Len(argAt(args, 1))
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "numbertocstring", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			str, ok := st.FormatNumber(argAt(args, 1))
			if !ok {
				return []moelua.Value{moelua.Nil(), moelua.Bool(false)}, nil
			}
			v, err := st.String(str)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v, moelua.Bool(true)}, nil
		}},
		{Name: "stringtonumber", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			str, err := st.CheckString(args, 1)
			if err != nil {
				return nil, err
			}
			v, n := st.StringToNumber(str)
			return []moelua.Value{v, moelua.Int(int64(n))}, nil
		}},
		{Name: "pushfstring", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			kind, err := st.CheckString(args, 1)
			if err != nil {
				return nil, err
			}
			var v moelua.Value
			switch kind {
			case "%%":
				v, err = st.PushFString("a%%b")
			case "%s":
				str, cerr := st.CheckString(args, 2)
				if cerr != nil {
					return nil, cerr
				}
				v, err = st.PushFString("[%s]", str)
			case "%f":
				f, cerr := st.CheckNumber(args, 2)
				if cerr != nil {
					return nil, cerr
				}
				v, err = st.PushFString("[%f]", f)
			case "%I":
				n, cerr := st.CheckInt(args, 2)
				if cerr != nil {
					return nil, cerr
				}
				v, err = st.PushFString("[%I]", n)
			case "%d":
				n, cerr := st.CheckInt(args, 2)
				if cerr != nil {
					return nil, cerr
				}
				v, err = st.PushFString("[%d]", int(n))
			case "%c":
				n, cerr := st.CheckInt(args, 2)
				if cerr != nil {
					return nil, cerr
				}
				v, err = st.PushFString("[%c]", int(n))
			case "%U":
				n, cerr := st.CheckInt(args, 2)
				if cerr != nil {
					return nil, cerr
				}
				v, err = st.PushFString("[%U]", uint64(n))
			case "%p":
				pv, perr := st.PushFString("%p", uintptr(0x1234))
				if perr != nil {
					return nil, perr
				}
				ps, ok := st.ToString(pv)
				return []moelua.Value{moelua.Bool(ok && len(ps) > 0)}, nil
			default:
				return nil, st.Errorf("unknown pushfstring kind '%s'", kind)
			}
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "bytes", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			b, err := st.CheckBytes(args, 1)
			if err != nil {
				return nil, err
			}
			v, err := st.Bytes(b)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "make_closure", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			fn, err := st.NewFunc("closure_accessor", closureAccessor, args...)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{fn}, nil
		}},

		// ---- 2. External strings ----
		{Name: "extstr_reset", Func: func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			extstrReleases = 0
			return nil, nil
		}},
		{Name: "extstr_releases", Func: func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			return []moelua.Value{moelua.Int(extstrReleases)}, nil
		}},
		{Name: "extstr", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			b, err := st.CheckBytes(args, 1)
			if err != nil {
				return nil, err
			}
			v, err := st.ExternalString(b, func() { extstrReleases++ })
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},

		// ---- 3. Globals, tables, metamethod indexing, refs, userdata ----
		{Name: "getglobal", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			name, err := st.CheckString(args, 1)
			if err != nil {
				return nil, err
			}
			v, err := st.GetGlobal(name)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "setglobal", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			name, err := st.CheckString(args, 1)
			if err != nil {
				return nil, err
			}
			return nil, st.SetGlobal(name, argAt(args, 2))
		}},
		{Name: "index", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			v, err := st.Index(argAt(args, 1), argAt(args, 2))
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "setindex", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			return nil, st.SetIndex(argAt(args, 1), argAt(args, 2), argAt(args, 3))
		}},
		{Name: "field", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			k, err := st.CheckString(args, 2)
			if err != nil {
				return nil, err
			}
			v, err := st.Field(argAt(args, 1), k)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "setfield", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			k, err := st.CheckString(args, 2)
			if err != nil {
				return nil, err
			}
			return nil, st.SetField(argAt(args, 1), k, argAt(args, 3))
		}},
		{Name: "indexi", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			idx, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			v, err := st.IndexInt(argAt(args, 1), idx)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "setindexi", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			idx, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			return nil, st.SetIndexInt(argAt(args, 1), idx, argAt(args, 3))
		}},
		{Name: "rawgetp", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			tv, err := st.CheckType(args, 1, moelua.TypeTable)
			if err != nil {
				return nil, err
			}
			id, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			t, _ := st.TableOf(tv)
			return []moelua.Value{t.GetPtr(uintptr(id))}, nil
		}},
		{Name: "rawsetp", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			tv, err := st.CheckType(args, 1, moelua.TypeTable)
			if err != nil {
				return nil, err
			}
			id, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			t, _ := st.TableOf(tv)
			return nil, t.SetPtr(uintptr(id), argAt(args, 3))
		}},
		{Name: "next", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			tv, err := st.CheckType(args, 1, moelua.TypeTable)
			if err != nil {
				return nil, err
			}
			t, _ := st.TableOf(tv)
			k := argAt(args, 2)
			if k.IsNone() {
				k = moelua.Nil()
			}
			nk, nv, ok, err := t.Next(k)
			if err != nil {
				return nil, err
			}
			if !ok {
				return []moelua.Value{moelua.Nil()}, nil
			}
			return []moelua.Value{nk, nv}, nil
		}},
		{Name: "ref", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			tv, err := st.CheckType(args, 1, moelua.TypeTable)
			if err != nil {
				return nil, err
			}
			t, _ := st.TableOf(tv)
			r, err := t.Ref(argAt(args, 2))
			if err != nil {
				return nil, err
			}
			return []moelua.Value{moelua.Int(int64(r))}, nil
		}},
		{Name: "unref", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			tv, err := st.CheckType(args, 1, moelua.TypeTable)
			if err != nil {
				return nil, err
			}
			ref, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			t, _ := st.TableOf(tv)
			t.Unref(int(ref))
			return nil, nil
		}},
		{Name: "newudata", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			data, err := st.CheckBytes(args, 1)
			if err != nil {
				return nil, err
			}
			nuv, err := st.OptInt(args, 2, 0)
			if err != nil {
				return nil, err
			}
			u, dst, err := st.NewUserdataBytes(len(data), int(nuv))
			if err != nil {
				return nil, err
			}
			copy(dst, data)
			return []moelua.Value{u}, nil
		}},
		{Name: "udata_bytes", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			b, ok := st.Userdata[[]byte](argAt(args, 1))
			if !ok {
				return []moelua.Value{moelua.Nil(), moelua.Bool(false)}, nil
			}
			v, err := st.Bytes(b)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v, moelua.Bool(true)}, nil
		}},
		{Name: "getuv", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			n, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			v, ok := st.GetUserValue(argAt(args, 1), int(n))
			if !ok {
				return []moelua.Value{moelua.Nil(), moelua.Bool(false)}, nil
			}
			return []moelua.Value{v, moelua.Bool(true)}, nil
		}},
		{Name: "setuv", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			n, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			ok := st.SetUserValue(argAt(args, 1), int(n), argAt(args, 3))
			return []moelua.Value{moelua.Bool(ok)}, nil
		}},
		{Name: "newmt", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			name, err := st.CheckString(args, 1)
			if err != nil {
				return nil, err
			}
			mt, created, err := st.NewMetatable(name)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{mt.Value(), moelua.Bool(created)}, nil
		}},
		{Name: "getmt", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			name, err := st.CheckString(args, 1)
			if err != nil {
				return nil, err
			}
			mt, ok := st.GetMetatableByName(name)
			if !ok {
				return []moelua.Value{moelua.Nil(), moelua.Bool(false)}, nil
			}
			return []moelua.Value{mt.Value(), moelua.Bool(true)}, nil
		}},
		{Name: "setmt_name", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			name, err := st.CheckString(args, 2)
			if err != nil {
				return nil, err
			}
			v := argAt(args, 1)
			if err := st.SetMetatableByName(v, name); err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "testudata", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			name, err := st.CheckString(args, 2)
			if err != nil {
				return nil, err
			}
			b, ok := st.TestUserdata[[]byte](argAt(args, 1), name)
			if !ok {
				return []moelua.Value{moelua.Nil(), moelua.Bool(false)}, nil
			}
			v, err := st.Bytes(b)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v, moelua.Bool(true)}, nil
		}},
		{Name: "checkudata", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			name, err := st.CheckString(args, 2)
			if err != nil {
				return nil, err
			}
			b, err := st.CheckUserdata[[]byte](args, 1, name)
			if err != nil {
				return nil, err
			}
			v, err := st.Bytes(b)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "getmetafield", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			field, err := st.CheckString(args, 2)
			if err != nil {
				return nil, err
			}
			v, ok := st.GetMetafield(argAt(args, 1), field)
			return []moelua.Value{v, moelua.Bool(ok)}, nil
		}},
		{Name: "callmeta", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			field, err := st.CheckString(args, 2)
			if err != nil {
				return nil, err
			}
			v, ok, err := st.CallMeta(argAt(args, 1), field)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v, moelua.Bool(ok)}, nil
		}},
		{Name: "getsubtable", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			tv, err := st.CheckType(args, 1, moelua.TypeTable)
			if err != nil {
				return nil, err
			}
			fname, err := st.CheckString(args, 2)
			if err != nil {
				return nil, err
			}
			t, _ := st.TableOf(tv)
			sub, existed, err := t.GetSubTable(fname)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{sub.Value(), moelua.Bool(existed)}, nil
		}},

		// ---- 4. Coroutines, continuations, TBC, ResetThread ----
		{Name: "isyieldable", Func: func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			return []moelua.Value{moelua.Bool(st.IsYieldable())}, nil
		}},
		{Name: "checkstack", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			n, err := st.CheckInt(args, 1)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{moelua.Bool(st.CheckStack(int(n)))}, nil
		}},
		{Name: "callk", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			fn := argAt(args, 1)
			kfn := argAt(args, 2)
			var callArgs []moelua.Value
			if len(args) > 2 {
				callArgs = args[2:]
			}
			res, err := st.CallCont(fn, callArgs, func(cst *moelua.State, status moelua.ErrorKind, rargs []moelua.Value) ([]moelua.Value, error) {
				return invokeKFn(cst, kfn, status, rargs)
			})
			if err != nil {
				return nil, err
			}
			return invokeKFn(st, kfn, moelua.ErrOK, res)
		}},
		{Name: "pcallk", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			fn := argAt(args, 1)
			msgh := argAt(args, 2)
			if msgh.IsNone() {
				msgh = moelua.Nil()
			}
			kfn := argAt(args, 3)
			var callArgs []moelua.Value
			if len(args) > 3 {
				callArgs = args[3:]
			}
			res, err := st.PCallCont(fn, msgh, callArgs, func(cst *moelua.State, status moelua.ErrorKind, rargs []moelua.Value) ([]moelua.Value, error) {
				return invokeKFn(cst, kfn, status, rargs)
			})
			if err != nil {
				if errors.Is(err, moelua.ErrYielded) {
					return nil, err
				}
				if le, ok := errors.AsType[*moelua.LuaError](err); ok {
					return invokeKFn(st, kfn, le.ErrorKind(), []moelua.Value{le.Val})
				}
				return nil, err
			}
			return invokeKFn(st, kfn, moelua.ErrOK, res)
		}},
		{Name: "yieldk", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			kfn := argAt(args, 1)
			var yvals []moelua.Value
			if len(args) > 1 {
				yvals = args[1:]
			}
			return st.YieldCont(yvals, func(cst *moelua.State, status moelua.ErrorKind, rargs []moelua.Value) ([]moelua.Value, error) {
				return invokeKFn(cst, kfn, status, rargs)
			})
		}},
		{Name: "toclose_run", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			valsArg, err := st.CheckType(args, 1, moelua.TypeTable)
			if err != nil {
				return nil, err
			}
			closeFrom, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			fn, err := st.CheckType(args, 3, moelua.TypeFunction)
			if err != nil {
				return nil, err
			}
			n, err := st.LenInt(valsArg)
			if err != nil {
				return nil, err
			}
			for i := int64(1); i <= n; i++ {
				v, ierr := st.IndexInt(valsArg, i)
				if ierr != nil {
					return nil, ierr
				}
				if cerr := st.ToClose(int(i), v); cerr != nil {
					return nil, cerr
				}
			}
			if closeFrom > 0 && closeFrom <= n {
				if cerr := st.CloseSlot(int(closeFrom)); cerr != nil {
					return nil, cerr
				}
			}
			finish := func(cst *moelua.State, status moelua.ErrorKind, rargs []moelua.Value) ([]moelua.Value, error) {
				stVal, serr := cst.String(statusName(status))
				if serr != nil {
					return nil, serr
				}
				out := make([]moelua.Value, 1+len(rargs))
				out[0] = stVal
				copy(out[1:], rargs)
				return out, nil
			}
			res, err := st.CallCont(fn, nil, finish)
			if err != nil {
				return nil, err
			}
			return finish(st, moelua.ErrOK, res)
		}},
		{Name: "thread_close_reuse", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			fn1, err := st.CheckType(args, 1, moelua.TypeFunction)
			if err != nil {
				return nil, err
			}
			fn2, err := st.CheckType(args, 2, moelua.TypeFunction)
			if err != nil {
				return nil, err
			}
			co, err := st.NewThread(fn1)
			if err != nil {
				return nil, err
			}
			_, ts1, err1 := co.Resume()
			var st1Str string
			if err1 != nil {
				st1Str = errStatusName(err1)
			} else if ts1 == moelua.ThreadSuspended {
				st1Str = "YIELD"
			} else {
				st1Str = "OK"
			}
			cerr := co.Close()
			cstStr := errStatusName(cerr)
			cerrVal := moelua.Nil()
			if cerr != nil {
				if le, ok := errors.AsType[*moelua.LuaError](cerr); ok && le.Val.IsString() {
					cerrVal = le.Val
				} else {
					cerrVal, err = st.String(cerr.Error())
					if err != nil {
						return nil, err
					}
				}
			}
			if err := co.Start(fn2); err != nil {
				return nil, err
			}
			res2, ts2, err2 := co.Resume()
			var st2Str string
			if err2 != nil {
				st2Str = errStatusName(err2)
			} else if ts2 == moelua.ThreadSuspended {
				st2Str = "YIELD"
			} else {
				st2Str = "OK"
			}
			r2 := moelua.Nil()
			if len(res2) > 0 {
				r2 = res2[0]
			}
			v1, _ := st.String(st1Str)
			v2, _ := st.String(cstStr)
			v4, _ := st.String(st2Str)
			return []moelua.Value{v1, v2, cerrVal, v4, r2}, nil
		}},

		// ---- 5. lauxlib, Buffer, Load/Dump, FileResult ----
		{Name: "where", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			lvl, err := st.CheckInt(args, 1)
			if err != nil {
				return nil, err
			}
			v, err := st.String(st.Where(int(lvl)))
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "errorf", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			msg, err := st.CheckString(args, 1)
			if err != nil {
				return nil, err
			}
			return nil, st.Errorf("%s", msg)
		}},
		{Name: "raise_val", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			return nil, st.RaiseValue(argAt(args, 1))
		}},
		{Name: "argerror", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			narg, err := st.CheckInt(args, 1)
			if err != nil {
				return nil, err
			}
			msg, err := st.CheckString(args, 2)
			if err != nil {
				return nil, err
			}
			return nil, st.ArgError(int(narg), msg)
		}},
		{Name: "typeerror", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			narg, err := st.CheckInt(args, 1)
			if err != nil {
				return nil, err
			}
			tname, err := st.CheckString(args, 2)
			if err != nil {
				return nil, err
			}
			return nil, st.TypeError(args, int(narg), tname)
		}},
		{Name: "checkany", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			v, err := st.CheckAny(args, 1)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "checktype", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			tname, err := st.CheckString(args, 1)
			if err != nil {
				return nil, err
			}
			want, err := typeFromName(st, tname)
			if err != nil {
				return nil, err
			}
			v, err := st.CheckType(args, 2, want)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "checkstring", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			str, err := st.CheckString(args, 1)
			if err != nil {
				return nil, err
			}
			v, err := st.String(str)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "optstring", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			def, err := st.CheckString(args, 1)
			if err != nil {
				return nil, err
			}
			str, err := st.OptString(args, 2, def)
			if err != nil {
				return nil, err
			}
			v, err := st.String(str)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "checknumber", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			f, err := st.CheckNumber(args, 1)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{moelua.Float(f)}, nil
		}},
		{Name: "optnumber", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			def, err := st.CheckNumber(args, 1)
			if err != nil {
				return nil, err
			}
			f, err := st.OptNumber(args, 2, def)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{moelua.Float(f)}, nil
		}},
		{Name: "checkint", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			n, err := st.CheckInt(args, 1)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{moelua.Int(n)}, nil
		}},
		{Name: "method_checkint2", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			n, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{moelua.Int(n)}, nil
		}},
		{Name: "optint", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			def, err := st.CheckInt(args, 1)
			if err != nil {
				return nil, err
			}
			n, err := st.OptInt(args, 2, def)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{moelua.Int(n)}, nil
		}},
		{Name: "checkoption", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			var def string
			if !argAt(args, 1).IsNoneOrNil() {
				var err error
				def, err = st.CheckString(args, 1)
				if err != nil {
					return nil, err
				}
			}
			optsVal, err := st.CheckType(args, 2, moelua.TypeTable)
			if err != nil {
				return nil, err
			}
			n, err := st.LenInt(optsVal)
			if err != nil {
				return nil, err
			}
			if n >= 16 {
				return nil, st.Errorf("too many options")
			}
			opts := make([]string, n)
			for i := int64(0); i < n; i++ {
				ev, err := st.IndexInt(optsVal, i+1)
				if err != nil {
					return nil, err
				}
				str, err := st.CheckString([]moelua.Value{ev}, 1)
				if err != nil {
					return nil, err
				}
				opts[i] = str
			}
			idx, err := st.CheckOption(args, 3, def, opts)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{moelua.Int(int64(idx))}, nil
		}},
		{Name: "tolstring", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			v, err := st.ToStringMeta(argAt(args, 1))
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "lenint", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			n, err := st.LenInt(argAt(args, 1))
			if err != nil {
				return nil, err
			}
			return []moelua.Value{moelua.Int(n)}, nil
		}},
		{Name: "gsub", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			src, err := st.CheckString(args, 1)
			if err != nil {
				return nil, err
			}
			pat, err := st.CheckString(args, 2)
			if err != nil {
				return nil, err
			}
			rep, err := st.CheckString(args, 3)
			if err != nil {
				return nil, err
			}
			v, err := st.GSub(src, pat, rep)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "buffer_run", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			opsVal, err := st.CheckType(args, 1, moelua.TypeTable)
			if err != nil {
				return nil, err
			}
			n, err := st.LenInt(opsVal)
			if err != nil {
				return nil, err
			}
			b, err := st.NewBuffer()
			if err != nil {
				return nil, err
			}
			defer b.Close()
			for i := int64(1); i <= n; i++ {
				opTbl, err := st.IndexInt(opsVal, i)
				if err != nil {
					return nil, err
				}
				opVal, err := st.IndexInt(opTbl, 1)
				if err != nil {
					return nil, err
				}
				op, err := st.CheckString([]moelua.Value{opVal}, 1)
				if err != nil {
					return nil, err
				}
				a1, err := st.IndexInt(opTbl, 2)
				if err != nil {
					return nil, err
				}
				switch op {
				case "char":
					ch, err := st.CheckInt([]moelua.Value{a1}, 1)
					if err != nil {
						return nil, err
					}
					if err := b.WriteByte(byte(ch)); err != nil {
						return nil, err
					}
				case "str":
					str, err := st.CheckString([]moelua.Value{a1}, 1)
					if err != nil {
						return nil, err
					}
					if _, err := b.WriteString(str); err != nil {
						return nil, err
					}
				case "val":
					if err := b.AddValue(a1); err != nil {
						return nil, err
					}
				case "tolstr_val":
					sv, err := st.ToStringMeta(a1)
					if err != nil {
						return nil, err
					}
					if err := b.AddValue(sv); err != nil {
						return nil, err
					}
				case "prep":
					raw, err := st.CheckBytes([]moelua.Value{a1}, 1)
					if err != nil {
						return nil, err
					}
					dst, err := b.PrepSize(len(raw))
					if err != nil {
						return nil, err
					}
					copy(dst, raw)
					b.CommitSize(len(raw))
				case "sub":
					k, err := st.CheckInt([]moelua.Value{a1}, 1)
					if err != nil {
						return nil, err
					}
					b.Sub(int(k))
				case "gsub":
					a2, err := st.IndexInt(opTbl, 3)
					if err != nil {
						return nil, err
					}
					a3, err := st.IndexInt(opTbl, 4)
					if err != nil {
						return nil, err
					}
					src, err := st.CheckString([]moelua.Value{a1}, 1)
					if err != nil {
						return nil, err
					}
					pat, err := st.CheckString([]moelua.Value{a2}, 1)
					if err != nil {
						return nil, err
					}
					rep, err := st.CheckString([]moelua.Value{a3}, 1)
					if err != nil {
						return nil, err
					}
					if err := b.AddGSub(src, pat, rep); err != nil {
						return nil, err
					}
				case "resultsize":
					raw, err := st.CheckBytes([]moelua.Value{a1}, 1)
					if err != nil {
						return nil, err
					}
					dst, err := b.PrepSize(len(raw))
					if err != nil {
						return nil, err
					}
					copy(dst, raw)
					v, err := b.ResultSize(len(raw))
					if err != nil {
						return nil, err
					}
					return []moelua.Value{v}, nil
				default:
					return nil, st.Errorf("unknown buffer op '%s'", op)
				}
			}
			v, err := b.Result()
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "load_dump", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			src, err := st.CheckBytes(args, 1)
			if err != nil {
				return nil, err
			}
			name, err := st.CheckString(args, 2)
			if err != nil {
				return nil, err
			}
			var mode moelua.LoadMode
			if !argAt(args, 3).IsNoneOrNil() {
				m, merr := st.CheckString(args, 3)
				if merr != nil {
					return nil, merr
				}
				mode = moelua.LoadMode(m)
			}
			strip := argAt(args, 4).ToBool()
			var rmode moelua.LoadMode
			if !argAt(args, 5).IsNoneOrNil() {
				m, merr := st.CheckString(args, 5)
				if merr != nil {
					return nil, merr
				}
				rmode = moelua.LoadMode(m)
			}
			fn, err := st.LoadBytes(name, src, mode)
			if err != nil {
				sv, _ := st.String(errStatusName(err))
				ev, _ := st.String(err.Error())
				return []moelua.Value{sv, ev}, nil
			}
			dumped, err := st.Dump(fn, strip)
			if err != nil {
				sv, _ := st.String("DUMPERR")
				return []moelua.Value{sv, moelua.Int(1)}, nil
			}
			fn2, err := st.LoadBytes(name, dumped, rmode)
			if err != nil {
				sv, _ := st.String(errStatusName(err))
				ev, _ := st.String(err.Error())
				return []moelua.Value{sv, ev}, nil
			}
			okVal, _ := st.String("OK")
			return []moelua.Value{okVal, fn2}, nil
		}},
		{Name: "fileresult", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			eno, err := st.CheckInt(args, 1)
			if err != nil {
				return nil, err
			}
			var fname string
			if !argAt(args, 2).IsNoneOrNil() {
				fname, err = st.CheckString(args, 2)
				if err != nil {
					return nil, err
				}
			}
			return st.FileResult(false, syscall.Errno(eno), fname)
		}},

		// ---- 6. GC 10 ops + 6 params, warnings, debug, upvalues, hooks, substates ----
		{Name: "gc", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			op, err := st.CheckString(args, 1)
			if err != nil {
				return nil, err
			}
			switch op {
			case "stop":
				st.GCStop()
				return []moelua.Value{moelua.Int(0)}, nil
			case "restart":
				st.GCRestart()
				return []moelua.Value{moelua.Int(0)}, nil
			case "collect":
				st.GCCollect()
				return []moelua.Value{moelua.Int(0)}, nil
			case "count":
				kb, rem := st.GCCount()
				return []moelua.Value{moelua.Int(int64(kb)), moelua.Int(int64(rem))}, nil
			case "step":
				n, err := st.OptInt(args, 2, 0)
				if err != nil {
					return nil, err
				}
				return []moelua.Value{moelua.Bool(st.GCStep(int(n)))}, nil
			case "isrunning":
				return []moelua.Value{moelua.Bool(st.GCIsRunning())}, nil
			case "gen":
				prev := st.SetGCMode(moelua.GCModeGenerational)
				name := "inc"
				if prev == moelua.GCModeGenerational {
					name = "gen"
				}
				v, err := st.String(name)
				return []moelua.Value{v}, err
			case "inc":
				prev := st.SetGCMode(moelua.GCModeIncremental)
				name := "inc"
				if prev == moelua.GCModeGenerational {
					name = "gen"
				}
				v, err := st.String(name)
				return []moelua.Value{v}, err
			case "param":
				pname, err := st.CheckString(args, 2)
				if err != nil {
					return nil, err
				}
				p, err := gcParamFromName(st, pname)
				if err != nil {
					return nil, err
				}
				val, err := st.OptInt(args, 3, -1)
				if err != nil {
					return nil, err
				}
				return []moelua.Value{moelua.Int(int64(st.SetGCParam(p, int(val))))}, nil
			default:
				return nil, st.Errorf("unknown gc op '%s'", op)
			}
		}},
		{Name: "warn", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			msg, err := st.CheckString(args, 1)
			if err != nil {
				return nil, err
			}
			st.Warning(msg, argAt(args, 2).ToBool())
			return nil, nil
		}},
		{Name: "capture_warnings", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			fn, err := st.CheckType(args, 1, moelua.TypeFunction)
			if err != nil {
				return nil, err
			}
			var buf strings.Builder
			enabled := true
			inCont := false
			st.SetWarnFunc(func(msg string, toCont bool) {
				if !inCont && strings.HasPrefix(msg, "@") {
					switch msg {
					case "@off":
						enabled = false
					case "@on":
						enabled = true
					}
					inCont = toCont
					return
				}
				if enabled {
					if !inCont && buf.Len() > 0 {
						buf.WriteByte('|')
					}
					buf.WriteString(msg)
				}
				inCont = toCont
			})
			_, callErr := st.ProtectedCall(fn, moelua.Nil())
			st.SetWarnFunc(nil)
			sv, _ := st.String(errStatusName(callErr))
			wv, err := st.String(buf.String())
			if err != nil {
				return nil, err
			}
			return []moelua.Value{sv, wv}, nil
		}},
		{Name: "getinfo", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			what, err := st.CheckString(args, 2)
			if err != nil {
				return nil, err
			}
			var di moelua.DebugInfo
			if lvl, ok := argAt(args, 1).Int(); ok {
				var found bool
				di, found, err = st.GetStackInfo(int(lvl), what)
				if err != nil || !found {
					return []moelua.Value{moelua.Nil()}, nil
				}
			} else {
				fn, ferr := st.CheckType(args, 1, moelua.TypeFunction)
				if ferr != nil {
					return nil, ferr
				}
				di, err = st.GetFuncInfo(fn, what)
				if err != nil {
					return []moelua.Value{moelua.Nil()}, nil
				}
			}
			tbl, err := st.NewTable(0, 8)
			if err != nil {
				return nil, err
			}
			setStr := func(k, v string) error {
				sv, serr := st.String(v)
				if serr != nil {
					return serr
				}
				return tbl.SetString(k, sv)
			}
			if strings.ContainsRune(what, 'n') {
				if di.Name != "" {
					if err := setStr("name", di.Name); err != nil {
						return nil, err
					}
				}
				if err := setStr("namewhat", di.NameWhat); err != nil {
					return nil, err
				}
			}
			if strings.ContainsRune(what, 'S') {
				if di.What != "" {
					if err := setStr("what", di.What); err != nil {
						return nil, err
					}
				}
				if err := setStr("short_src", di.ShortSrc); err != nil {
					return nil, err
				}
				if err := tbl.SetString("linedefined", moelua.Int(int64(di.LineDefined))); err != nil {
					return nil, err
				}
				if err := tbl.SetString("lastlinedefined", moelua.Int(int64(di.LastLineDefined))); err != nil {
					return nil, err
				}
			}
			if strings.ContainsRune(what, 'l') {
				if err := tbl.SetString("currentline", moelua.Int(int64(di.CurrentLine))); err != nil {
					return nil, err
				}
			}
			if strings.ContainsRune(what, 'u') {
				if err := tbl.SetString("nups", moelua.Int(int64(di.NUps))); err != nil {
					return nil, err
				}
				if err := tbl.SetString("nparams", moelua.Int(int64(di.NParams))); err != nil {
					return nil, err
				}
				if err := tbl.SetString("isvararg", moelua.Bool(di.IsVararg)); err != nil {
					return nil, err
				}
			}
			if strings.ContainsRune(what, 't') {
				if err := tbl.SetString("istailcall", moelua.Bool(di.IsTailCall)); err != nil {
					return nil, err
				}
				if err := tbl.SetString("extraargs", moelua.Int(int64(di.ExtraArgs))); err != nil {
					return nil, err
				}
			}
			return []moelua.Value{tbl.Value()}, nil
		}},
		{Name: "getlocal", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			lvl, err := st.CheckInt(args, 1)
			if err != nil {
				return nil, err
			}
			idx, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			name, val, ok := st.GetLocal(int(lvl), int(idx))
			if !ok {
				return []moelua.Value{moelua.Nil()}, nil
			}
			nv, err := st.String(name)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{nv, val}, nil
		}},
		{Name: "setlocal", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			lvl, err := st.CheckInt(args, 1)
			if err != nil {
				return nil, err
			}
			idx, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			name, ok := st.SetLocal(int(lvl), int(idx), argAt(args, 3))
			if !ok {
				return []moelua.Value{moelua.Nil()}, nil
			}
			nv, err := st.String(name)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{nv}, nil
		}},
		{Name: "getupvalue", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			fn, err := st.CheckType(args, 1, moelua.TypeFunction)
			if err != nil {
				return nil, err
			}
			n, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			name, val, ok := st.GetUpvalue(fn, int(n))
			if !ok {
				return []moelua.Value{moelua.Nil()}, nil
			}
			nv, err := st.String(name)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{nv, val}, nil
		}},
		{Name: "setupvalue", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			fn, err := st.CheckType(args, 1, moelua.TypeFunction)
			if err != nil {
				return nil, err
			}
			n, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			name, ok := st.SetUpvalue(fn, int(n), argAt(args, 3))
			if !ok {
				return []moelua.Value{moelua.Nil()}, nil
			}
			nv, err := st.String(name)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{nv}, nil
		}},
		{Name: "upvaluejoin", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			fn1, err := st.CheckType(args, 1, moelua.TypeFunction)
			if err != nil {
				return nil, err
			}
			n1, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			fn2, err := st.CheckType(args, 3, moelua.TypeFunction)
			if err != nil {
				return nil, err
			}
			n2, err := st.CheckInt(args, 4)
			if err != nil {
				return nil, err
			}
			return nil, st.UpvalueJoin(fn1, int(n1), fn2, int(n2))
		}},
		{Name: "upvalueid_eq", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			fn1, err := st.CheckType(args, 1, moelua.TypeFunction)
			if err != nil {
				return nil, err
			}
			n1, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			fn2, err := st.CheckType(args, 3, moelua.TypeFunction)
			if err != nil {
				return nil, err
			}
			n2, err := st.CheckInt(args, 4)
			if err != nil {
				return nil, err
			}
			id1, ok1, err := st.UpvalueID(fn1, int(n1))
			if err != nil {
				return nil, err
			}
			id2, ok2, err := st.UpvalueID(fn2, int(n2))
			if err != nil {
				return nil, err
			}
			return []moelua.Value{moelua.Bool(ok1 && ok2 && id1 != 0 && id1 == id2)}, nil
		}},
		{Name: "host_hook", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			smask, err := st.CheckString(args, 1)
			if err != nil {
				return nil, err
			}
			count, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			fn, err := st.CheckType(args, 3, moelua.TypeFunction)
			if err != nil {
				return nil, err
			}
			var mask moelua.HookMask
			if strings.ContainsRune(smask, 'c') {
				mask |= moelua.HookMaskCall
			}
			if strings.ContainsRune(smask, 'r') {
				mask |= moelua.HookMaskRet
			}
			if strings.ContainsRune(smask, 'l') {
				mask |= moelua.HookMaskLine
			}
			if count > 0 {
				mask |= moelua.HookMaskCount
			}
			var logBuf strings.Builder
			st.SetHostHook(func(_ *moelua.State, ev moelua.HookEvent, line int) error {
				if logBuf.Len() > 0 {
					logBuf.WriteByte(',')
				}
				switch ev {
				case moelua.HookCall:
					logBuf.WriteByte('c')
				case moelua.HookReturn:
					logBuf.WriteByte('r')
				case moelua.HookLine:
					fmt.Fprintf(&logBuf, "l:%d", line)
				case moelua.HookCount:
					logBuf.WriteByte('k')
				case moelua.HookTailCall:
					logBuf.WriteByte('t')
				default:
					logBuf.WriteByte('?')
				}
				return nil
			}, mask, int(count))
			_, gm, gc := st.HostHook()
			_, callErr := st.ProtectedCall(fn, moelua.Nil())
			st.ClearHostHook()
			sv, _ := st.String(errStatusName(callErr))
			lv, err := st.String(logBuf.String())
			if err != nil {
				return nil, err
			}
			return []moelua.Value{sv, moelua.Int(int64(gm)), moelua.Int(int64(gc)), lv}, nil
		}},
		{Name: "substate_run", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			optsVal, err := st.CheckType(args, 1, moelua.TypeTable)
			if err != nil {
				return nil, err
			}
			code, err := st.CheckBytes(args, 2)
			if err != nil {
				return nil, err
			}
			var opts []moelua.Option
			if sv, ferr := st.Field(optsVal, "seed"); ferr == nil && !sv.IsNil() {
				if seed, ok := st.ToInteger(sv); ok {
					opts = append(opts, moelua.WithSeed(uint32(seed)))
				}
			}
			libs := moelua.LibAll
			if lv, ferr := st.Field(optsVal, "libs"); ferr == nil && !lv.IsNil() {
				if bits, ok := st.ToInteger(lv); ok {
					libs = mapCLibMask(bits)
				}
			}
			opts = append(opts, moelua.WithLibs(libs))

			var failAt, memLimit int64
			if fv, ferr := st.Field(optsVal, "fail_at"); ferr == nil && !fv.IsNil() {
				failAt, _ = st.ToInteger(fv)
			}
			if mv, ferr := st.Field(optsVal, "memlimit"); ferr == nil && !mv.IsNil() {
				memLimit, _ = st.ToInteger(mv)
			}
			var unprot bool
			if uv, ferr := st.Field(optsVal, "unprotected"); ferr == nil {
				unprot = uv.ToBool()
			}

			sub := moelua.New(opts...)
			defer sub.Close()

			var allocCalls, failedCount int64
			if failAt > 0 || memLimit > 0 {
				sub.SetAllocHook(func(oldBytes, newBytes int64) bool {
					if newBytes > oldBytes {
						allocCalls++
						if failAt > 0 && allocCalls >= failAt {
							failedCount++
							return false
						}
						if memLimit > 0 && newBytes > memLimit {
							failedCount++
							return false
						}
					}
					return true
				})
			}

			if unprot {
				type panicBox struct{ msg string }
				var panicMsg string
				sub.AtPanic(func(_ *moelua.State, perr error) {
					panic(panicBox{msg: perr.Error()})
				})
				status := "OK"
				var outStr string
				func() {
					defer func() {
						if r := recover(); r != nil {
							if pb, ok := r.(panicBox); ok {
								status = "PANIC"
								panicMsg = pb.msg
								return
							}
							panic(r)
						}
					}()
					fn, lerr := sub.LoadBytes("=(sub)", code, moelua.LoadModeText)
					if lerr != nil {
						_ = sub.RaiseError(lerr.Error())
						return
					}
					res, cerr := sub.Call(fn)
					if cerr != nil {
						// Unreachable when AtPanic fires; never fake "PANIC".
						status = "ERR"
						outStr = cerr.Error()
						return
					}
					rv := moelua.Nil()
					if len(res) > 0 {
						rv = res[0]
					}
					if sv, terr := sub.ToStringMeta(rv); terr == nil {
						outStr, _ = sub.ToString(sv)
					}
				}()
				stVal, _ := st.String(status)
				if status == "PANIC" {
					mv, _ := st.String(panicMsg)
					return []moelua.Value{stVal, mv}, nil
				}
				ov, _ := st.String(outStr)
				return []moelua.Value{stVal, ov}, nil
			}

			fn, err := sub.LoadBytes("=(sub)", code, moelua.LoadModeText)
			var res []moelua.Value
			if err == nil {
				res, err = sub.ProtectedCall(fn, moelua.Nil())
			}
			sub.SetAllocHook(nil)
			sub.SetMemoryLimit(0)
			stVal, _ := st.String(errStatusName(err))
			if err == nil {
				if len(res) == 0 || res[0].IsNoneOrNil() {
					return []moelua.Value{stVal, moelua.Nil(), moelua.Bool(failedCount > 0)}, nil
				}
				sv, terr := sub.ToStringMeta(res[0])
				if terr != nil {
					ev, _ := st.String(terr.Error())
					return []moelua.Value{stVal, ev, moelua.Bool(failedCount > 0)}, nil
				}
				rs, _ := sub.ToString(sv)
				ov, _ := st.String(rs)
				return []moelua.Value{stVal, ov, moelua.Bool(failedCount > 0)}, nil
			}
			ev, _ := st.String(err.Error())
			return []moelua.Value{stVal, ev, moelua.Bool(failedCount > 0)}, nil
		}},
	}

	// Ensure LightUserdataPtr is exercised cleanly at compile time as part of the public API.
	var sentinel int
	_ = moelua.LightUserdataPtr(&sentinel)
	_ = unsafe.Sizeof(moelua.Table{})

	return s.NewLib(entries)
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: moelua_capi <script.lua>")
		os.Exit(2)
	}
	s := moelua.New()
	defer s.Close()

	hTbl, err := makeHTable(s)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", os.Args[0], err)
		os.Exit(1)
	}
	if err := s.SetGlobal("H", hTbl.Value()); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", os.Args[0], err)
		os.Exit(1)
	}

	msgh, err := s.NewFunc("msghandler", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		v := argAt(args, 1)
		msg, ok := st.ToString(v)
		if !ok {
			if sv, called, cerr := st.CallMeta(v, "__tostring"); cerr == nil && called && sv.IsString() {
				return []moelua.Value{sv}, nil
			}
			msg = fmt.Sprintf("(error object is a %s value)", v.Type().String())
		}
		tb, err := st.String(st.Traceback(moelua.Thread{}, msg, 1))
		if err != nil {
			return nil, err
		}
		return []moelua.Value{tb}, nil
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", os.Args[0], err)
		os.Exit(1)
	}
	msghPin := s.Pin(msgh)
	defer msghPin.Release()

	fn, err := s.LoadFile(os.Args[1])
	if err == nil {
		_, err = s.ProtectedCall(fn, msgh)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", os.Args[0], err)
		os.Exit(1)
	}
}
