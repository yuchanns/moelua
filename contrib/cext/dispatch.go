//go:build cgo && !nocext

package cext

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"unsafe"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/vm"
)

// Opcode constants mirroring enum moelua_capi_op in capi/moelua_capi.h.
const (
	opNewState    = 1
	opClose       = 2
	opNewThread   = 3
	opCloseThread = 4

	opAbsIndex   = 10
	opGetTop     = 11
	opSetTop     = 12
	opPushValue  = 13
	opRotate     = 14
	opCopy       = 15
	opCheckStack = 16
	opXMove      = 17

	opIsNumber    = 30
	opIsString    = 31
	opIsCFunction = 32
	opIsInteger   = 33
	opIsUserdata  = 34
	opType        = 35
	opToNumberX   = 36
	opToIntegerX  = 37
	opToBoolean   = 38
	opToLString   = 39
	opRawLen      = 40
	opToCFunction = 41
	opToUserdata  = 42
	opToThread    = 43
	opToPointer   = 44

	opArith    = 50
	opRawEqual = 51
	opCompare  = 52

	opPushNil           = 60
	opPushNumber        = 61
	opPushInteger       = 62
	opPushLString       = 63
	opPushCClosure      = 64
	opPushBoolean       = 65
	opPushLightUserdata = 66
	opPushThread        = 67

	opGetGlobal     = 70
	opGetTable      = 71
	opGetField      = 72
	opGetI          = 73
	opRawGet        = 74
	opRawGetI       = 75
	opRawGetP       = 76
	opCreateTable   = 77
	opNewUserdataUV = 78
	opGetMetatable  = 79
	opGetIUserValue = 80

	opSetGlobal     = 90
	opSetTable      = 91
	opSetField      = 92
	opSetI          = 93
	opRawSet        = 94
	opRawSetI       = 95
	opRawSetP       = 96
	opSetMetatable  = 97
	opSetIUserValue = 98

	opCallK  = 110
	opPCallK = 111
	opLoad   = 112
	opDump   = 113

	opYieldK      = 120
	opResume      = 121
	opStatus      = 122
	opIsYieldable = 123

	opWarning  = 130
	opGC       = 131
	opSetWarnF = 132

	opError           = 140
	opNext            = 141
	opConcat          = 142
	opLen             = 143
	opNumberToCString = 144
	opStringToNumber  = 145
	opToClose         = 146
	opCloseSlot       = 147
	opConsumeErr      = 148

	opGetStack    = 160
	opGetInfo     = 161
	opGetLocal    = 162
	opSetLocal    = 163
	opGetUpvalue  = 164
	opSetUpvalue  = 165
	opUpvalueID   = 166
	opUpvalueJoin = 167
	opSetHook     = 168
	opGetHook     = 169

	opOpenLib = 180
)

func cBytesView(p unsafe.Pointer, n uint64) []byte {
	if p == nil || n == 0 {
		return nil
	}
	return unsafe.Slice((*byte)(p), int(n))
}

func cStringCopy(p unsafe.Pointer, n uint64) string {
	if p == nil || n == 0 {
		return ""
	}
	return strings.Clone(unsafe.String((*byte)(p), int(n)))
}

func failFrame(f *cFrame, req *cReq, err error) {
	f.pendingErr = err
	req.err = 1
}

// dispatchCallback is the single exported CGo entry point invoked by moelua_capi.c for every lua_* call.
func opNeedsThreadSwitch(op uintptr) bool {
	switch op {
	case opSetTop, opArith, opCompare,
		opGetGlobal, opGetTable, opGetField, opGetI,
		opSetGlobal, opSetTable, opSetField, opSetI,
		opCallK, opPCallK, opYieldK,
		opConcat, opLen, opCloseSlot, opConsumeErr:
		return true
	default:
		return false
	}
}

func opCanAlloc(op uintptr) bool {
	switch op {
	case opNewThread, opPushLString, opPushCClosure,
		opCreateTable, opNewUserdataUV,
		opSetGlobal, opSetTable, opSetI,
		opRawSet, opRawSetI, opRawSetP,
		opConcat, opLoad:
		return true
	default:
		return false
	}
}

func dispatchCallback(stateID uintptr, op uintptr, req *cReq, p0 unsafe.Pointer, p1 unsafe.Pointer) uintptr {
	if op == opNewState {
		handleNewState(req)
		return 0
	}
	tc := lookupThreadCtx(stateID)
	if tc == nil || tc.b == nil || tc.b.closed {
		return 0
	}
	b := tc.b
	s := b.s
	f := tc.topFrame()

	run := func() {
		dispatchOp(tc, b, s, f, op, req, p0, p1)
		if req.err == 0 && opCanAlloc(op) {
			if err := s.MaybeGCStep(); err != nil {
				failFrame(f, req, err)
			}
		}
	}

	if tc.th != s.CurrentThread() && opNeedsThreadSwitch(op) {
		s.RunOnThread(tc.th, run)
		b.syncArenaView()
		return 0
	}
	run()
	b.syncArenaView()
	return 0
}

func dispatchOp(tc *threadCtx, b *bridge, s *vm.State, f *cFrame, op uintptr, req *cReq, p0 unsafe.Pointer, p1 unsafe.Pointer) {
	switch op {
	case opClose:
		if b.standalone {
			s.Close()
		}

	case opNewThread:
		co, err := s.NewEmptyThread()
		if err != nil {
			failFrame(f, req, err)
			return
		}
		// Match PUC-Rio lstate.c:lua_newthread: inherit host/C debug hook from the
		// creating thread L (tc.th), even if L != s.CurrentThread().
		s.CopyThreadHook(co, tc.th)
		coTC, err := b.threadCtxFor(co)
		if err != nil {
			failFrame(f, req, err)
			return
		}
		f.push(vm.ThreadValue(co))
		req.r0 = uint64(coTC.cHandle)

	case opCloseThread:
		callerTh := s.CurrentThread()
		reset, err := s.ResetThread(tc.th)
		// ResetThread may abort and pop suspended cFrames via NativeContinuation.Abort;
		// always re-fetch the current top frame before mutating stack/TBC metadata.
		f = tc.topFrame()
		if reset {
			// Close bridge-owned to-be-closed slots registered via lua_toclose(co, idx)
			// before clearing the coroutine's C stack and metadata.
			if !vm.IsUncatchableError(err) && len(f.tbc) > 0 {
				hasErr := err != nil
				errVal := vm.NilValue()
				if hasErr {
					var le *vm.LuaError
					if errors.As(err, &le) {
						errVal = le.Val
					} else if ls, ierr := s.TryIntern(err.Error()); ierr == nil {
						errVal = vm.StringValue(ls)
					} else {
						errVal = s.MemErrorValue()
					}
				}
				if tbcErr := f.closeTBCFrom(s, 0, errVal, hasErr); tbcErr != nil {
					err = tbcErr
				}
			}
			// Clear the coroutine's C stack and to-be-closed slots so the reset thread
			// starts empty and resumable (matching lua_closethread / lua_resetthread).
			f.setStackLen(0)
			f.tbc = f.tbc[:0]
			f.syncTBC()
			f.releaseStrings()
		}
		if err != nil {
			if vm.IsUncatchableError(err) {
				targetTC := lookupThreadCtx(uintptr(req.a0))
				if (targetTC == nil || len(targetTC.frames) == 0) && callerTh != nil {
					if ctc := b.threads[callerTh]; ctc != nil && len(ctc.frames) > 0 {
						targetTC = ctc
					}
				}
				if targetTC == nil {
					targetTC = tc
				}
				targetTC.topFrame().pendingErr = err
				req.r0 = uint64(targetTC.cHandle)
				req.err = luaErrRun
				return
			}
			var le *vm.LuaError
			memErr := vm.IsMemoryError(err)
			if errors.As(err, &le) {
				f.push(le.Val)
			} else if ls, ierr := s.TryIntern(err.Error()); ierr == nil {
				f.push(vm.StringValue(ls))
			} else {
				f.push(s.MemErrorValue())
				memErr = true
			}
			if memErr {
				req.r0 = luaErrMem
			} else {
				req.r0 = luaErrRun
			}
		} else {
			req.r0 = luaOK
		}

	/* --- Basic stack manipulation --- */

	case opAbsIndex:
		idx := int(int64(req.a0))
		if idx > 0 || idx <= luaRegistryIndex {
			req.r0 = uint64(int64(idx))
		} else if idx == 0 {
			req.r0 = 0
		} else {
			req.r0 = uint64(int64(f.stackLen() + idx + 1))
		}

	case opGetTop:
		req.r0 = uint64(int64(f.stackLen()))

	case opSetTop:
		idx := int(int64(req.a0))
		curLen := f.stackLen()
		var newTop int
		if idx >= 0 {
			newTop = idx
		} else {
			newTop = curLen + idx + 1
			if newTop < 0 {
				newTop = 0
			}
		}
		if newTop > curLen {
			if !f.setStackLen(newTop) {
				failFrame(f, req, fmt.Errorf("stack overflow"))
				return
			}
		} else if newTop < curLen {
			if !f.suspended && len(f.tbc) > 0 {
				if err := f.closeTBCFrom(s, newTop, vm.NilValue(), false); err != nil {
					failFrame(f, req, err)
					return
				}
			}
			f.setStackLen(newTop)
		}

	case opPushValue:
		v, _ := f.getValue(s, int(int64(req.a0)))
		f.push(v)

	case opRotate:
		kind, pos := f.resolveIndex(int(int64(req.a0)))
		if kind == 0 {
			st := f.stackSlice()
			top := len(st)
			m := top - pos
			if m > 1 {
				n := int(int64(req.a1)) % m
				if n < 0 {
					n += m
				}
				if n > 0 {
					reverseValues(st[pos : top-n])
					reverseValues(st[top-n : top])
					reverseValues(st[pos:top])
				}
			}
		}

	case opCopy:
		v, _ := f.getValue(s, int(int64(req.a0)))
		f.setValue(s, int(int64(req.a1)), v)

	case opCheckStack:
		n := int(int64(req.a0))
		if cStackGrow(tc.cHandle, n) {
			req.r0 = 1
		}

	case opXMove:
		toTC := lookupThreadCtx(uintptr(req.a0))
		n := int(int64(req.a1))
		if toTC != nil && toTC != tc && n > 0 {
			st := f.stackSlice()
			if n > len(st) {
				n = len(st)
			}
			start := len(st) - n
			dst := toTC.topFrame()
			for i := start; i < len(st); i++ {
				dst.push(st[i])
			}
			f.popN(n)
		}

	/* --- Access functions (stack -> C) --- */

	case opIsNumber:
		v, ok := f.getValue(s, int(int64(req.a0)))
		if ok && toNumberValue(s, v) {
			req.r0 = 1
		}

	case opIsString:
		v, ok := f.getValue(s, int(int64(req.a0)))
		if ok && (v.IsString() || v.IsNumber()) {
			req.r0 = 1
		}

	case opIsCFunction:
		v, ok := f.getValue(s, int(int64(req.a0)))
		if ok && v.IsNative() {
			req.r0 = 1
		}

	case opIsInteger:
		v, ok := f.getValue(s, int(int64(req.a0)))
		if ok && v.IsInt() {
			req.r0 = 1
		}

	case opIsUserdata:
		v, ok := f.getValue(s, int(int64(req.a0)))
		if ok && (v.IsUserdata() || v.IsLightUD()) {
			req.r0 = 1
		}

	case opType:
		v, ok := f.getValue(s, int(int64(req.a0)))
		if !ok {
			req.r0 = ^uint64(0) // LUA_TNONE (-1)
		} else {
			req.r0 = uint64(int64(luaTypeOf(v)))
		}

	case opToNumberX:
		v, ok := f.getValue(s, int(int64(req.a0)))
		if ok {
			if num, valid := convertToFloat(s, v); valid {
				req.r0 = math.Float64bits(num)
				req.r1 = 1
			}
		}

	case opToIntegerX:
		v, ok := f.getValue(s, int(int64(req.a0)))
		if ok {
			if iv, valid := convertToInt(s, v); valid {
				req.r0 = uint64(iv)
				req.r1 = 1
			}
		}

	case opToBoolean:
		v, ok := f.getValue(s, int(int64(req.a0)))
		if ok && !v.IsFalsy() {
			req.r0 = 1
		}

	case opToLString:
		idx := int(int64(req.a0))
		v, ok := f.getValue(s, idx)
		if !ok {
			return
		}
		if v.IsNumber() {
			formatted := s.FormatValue(v)
			ls, err := s.TryIntern(formatted)
			if err != nil {
				failFrame(f, req, err)
				return
			}
			v = vm.StringValue(ls)
			f.setValue(s, idx, v)
			if err := s.MaybeGCStep(); err != nil {
				failFrame(f, req, err)
				return
			}
		}
		if !v.IsString() {
			return
		}
		ls := s.AsString(v)
		req.r0 = uint64(vm.StringDataAddr(ls))
		req.r1 = uint64(ls.Len)

	case opRawLen:
		v, ok := f.getValue(s, int(int64(req.a0)))
		if !ok {
			return
		}
		switch {
		case v.IsString():
			req.r0 = uint64(s.AsString(v).Len)
		case v.IsTable():
			req.r0 = uint64(s.AsTable(v).Len(s))
		case v.IsUserdata():
			if cud, ok := s.UserdataData[*cUserdata](s.AsUserdata(v)); ok && cud != nil {
				req.r0 = uint64(cud.size)
				cCacheUdata(b.cGlobal, v, cud.addr(), cud.size)
			}
		}

	case opToCFunction:
		v, ok := f.getValue(s, int(int64(req.a0)))
		if ok && v.IsNative() {
			if nf := s.AsNative(v); nf != nil {
				req.r0 = uint64(nf.ExtData)
			}
		}

	case opToUserdata:
		v, ok := f.getValue(s, int(int64(req.a0)))
		if !ok {
			return
		}
		if v.IsLightUD() {
			req.r0 = uint64(v.LightUDAddr())
		} else if v.IsUserdata() {
			if cud, ok := s.UserdataData[*cUserdata](s.AsUserdata(v)); ok && cud != nil {
				ptr := cud.addr()
				req.r0 = uint64(ptr)
				cCacheUdata(b.cGlobal, v, ptr, cud.size)
			}
		}

	case opToThread:
		v, ok := f.getValue(s, int(int64(req.a0)))
		if ok && v.IsThread() {
			if targetTC, err := b.threadCtxFor(s.AsThread(v)); err == nil {
				req.r0 = uint64(targetTC.cHandle)
			}
		}

	case opToPointer:
		v, ok := f.getValue(s, int(int64(req.a0)))
		if !ok {
			return
		}
		switch {
		case v.IsUserdata():
			if cud, ok := s.UserdataData[*cUserdata](s.AsUserdata(v)); ok && cud != nil {
				req.r0 = uint64(cud.addr())
			} else {
				req.r0 = uint64(s.ObjectID(v))
			}
		case v.IsThread():
			if targetTC, err := b.threadCtxFor(s.AsThread(v)); err == nil {
				req.r0 = uint64(targetTC.cHandle)
			}
		default:
			req.r0 = uint64(s.ObjectID(v))
		}

	/* --- Comparison and arithmetic --- */

	case opArith:
		arithOp := int(int64(req.a0))
		if arithOp == vm.OpUnm || arithOp == vm.OpBNot {
			a := vm.NilValue()
			if st := f.stackSlice(); len(st) > 0 {
				a = st[len(st)-1]
			}
			res, err := s.Arith(arithOp, a, a)
			f.popN(1)
			if err != nil {
				failFrame(f, req, err)
				return
			}
			f.push(res)
		} else {
			aVal, bVal := vm.NilValue(), vm.NilValue()
			if st := f.stackSlice(); len(st) >= 2 {
				bVal = st[len(st)-1]
				aVal = st[len(st)-2]
			} else if len(st) == 1 {
				bVal = st[0]
			}
			res, err := s.Arith(arithOp, aVal, bVal)
			f.popN(2)
			if err != nil {
				failFrame(f, req, err)
				return
			}
			f.push(res)
		}

	case opRawEqual:
		v1, ok1 := f.getValue(s, int(int64(req.a0)))
		v2, ok2 := f.getValue(s, int(int64(req.a1)))
		if ok1 && ok2 && s.RawEqual(v1, v2) {
			req.r0 = 1
		}

	case opCompare:
		v1, ok1 := f.getValue(s, int(int64(req.a0)))
		v2, ok2 := f.getValue(s, int(int64(req.a1)))
		if !ok1 || !ok2 {
			return
		}
		var (
			res bool
			err error
		)
		switch int(int64(req.a2)) {
		case luaOpEQ:
			res, err = s.Equal(v1, v2)
		case luaOpLT:
			res, err = s.LessThan(v1, v2)
		case luaOpLE:
			res, err = s.LessEqual(v1, v2)
		default:
			err = fmt.Errorf("invalid compare option")
		}
		if err != nil {
			failFrame(f, req, err)
			return
		}
		if res {
			req.r0 = 1
		}

	/* --- Push functions (C -> stack) --- */

	case opPushNil:
		f.push(vm.NilValue())

	case opPushNumber:
		f.push(vm.FloatValue(math.Float64frombits(req.a0)))

	case opPushInteger:
		f.push(vm.IntValue(int64(req.a0)))

	case opPushLString:
		n := req.a0
		var str string
		if p0 != nil && n > 0 {
			str = unsafe.String((*byte)(p0), int(n))
		}
		ls, err := s.TryIntern(str)
		if err != nil {
			failFrame(f, req, err)
			return
		}
		f.push(vm.StringValue(ls))
		req.r0 = uint64(vm.StringDataAddr(ls))

	case opPushCClosure:
		fnPtr := uintptr(req.a0)
		nup := int(int64(req.a1))
		if nup < 0 || nup > 255 {
			failFrame(f, req, fmt.Errorf("too many upvalues"))
			return
		}
		var upvals []vm.Value
		if nup > 0 {
			st := f.stackSlice()
			if nup > len(st) {
				failFrame(f, req, fmt.Errorf("not enough elements in stack"))
				return
			}
			upvals = make([]vm.Value, nup)
			copy(upvals, st[len(st)-nup:])
		}
		// Keep upvalues rooted on shared C stack until wrapCClosure allocation completes.
		fnVal, err := b.wrapCClosure(fnPtr, "C", upvals)
		if err != nil {
			f.popN(nup)
			failFrame(f, req, err)
			return
		}
		f.popN(nup)
		f.push(fnVal)

	case opPushBoolean:
		f.push(vm.BoolValue(req.a0 != 0))

	case opPushLightUserdata:
		f.push(vm.LightUDAddrValue(uintptr(req.a0)))

	case opPushThread:
		f.push(vm.ThreadValue(tc.th))
		if tc.th == s.MainThread() {
			req.r0 = 1
		}

	/* --- Get functions (Lua -> stack) --- */

	case opGetGlobal:
		name := cStringCopy(p0, req.a0)
		v, err := s.GetGlobalMM(name)
		if err != nil {
			failFrame(f, req, err)
			return
		}
		f.push(v)
		req.r0 = uint64(int64(luaTypeOf(v)))

	case opGetTable:
		tbl, _ := f.getValue(s, int(int64(req.a0)))
		key := vm.NilValue()
		if st := f.stackSlice(); len(st) > 0 {
			key = st[len(st)-1]
		}
		v, err := s.TableGet(tbl, key)
		f.popN(1)
		if err != nil {
			failFrame(f, req, err)
			return
		}
		f.push(v)
		req.r0 = uint64(int64(luaTypeOf(v)))

	case opGetField:
		tbl, _ := f.getValue(s, int(int64(req.a0)))
		key := cStringCopy(p0, req.a1)
		v, err := s.TableGetStr(tbl, key)
		if err != nil {
			failFrame(f, req, err)
			return
		}
		f.push(v)
		req.r0 = uint64(int64(luaTypeOf(v)))
		if req.a1 <= 40 && !s.HasMemoryLimit() {
			if ls, ierr := s.TryIntern(key); ierr == nil {
				kv := vm.StringValue(ls)
				raw := (*[2]uint64)(unsafe.Pointer(&kv))
				req.r1 = raw[0]
				req.a3 = raw[1]
			}
		}

	case opGetI:
		tbl, _ := f.getValue(s, int(int64(req.a0)))
		v, err := s.TableGetInt(tbl, int64(req.a1))
		if err != nil {
			failFrame(f, req, err)
			return
		}
		f.push(v)
		req.r0 = uint64(int64(luaTypeOf(v)))

	case opRawGet:
		tbl, ok := f.getValue(s, int(int64(req.a0)))
		key := f.pop()
		if !ok || !tbl.IsTable() {
			f.push(vm.NilValue())
			req.r0 = luaTNil
			return
		}
		v := s.AsTable(tbl).RawGet(s, key)
		f.push(v)
		req.r0 = uint64(int64(luaTypeOf(v)))

	case opRawGetI:
		tbl, ok := f.getValue(s, int(int64(req.a0)))
		if !ok || !tbl.IsTable() {
			f.push(vm.NilValue())
			req.r0 = luaTNil
			return
		}
		v := s.AsTable(tbl).RawGetInt(s, int64(req.a1))
		f.push(v)
		req.r0 = uint64(int64(luaTypeOf(v)))

	case opRawGetP:
		tbl, ok := f.getValue(s, int(int64(req.a0)))
		if !ok || !tbl.IsTable() {
			f.push(vm.NilValue())
			req.r0 = luaTNil
			return
		}
		v := s.AsTable(tbl).RawGet(s, vm.LightUDAddrValue(uintptr(req.a1)))
		f.push(v)
		req.r0 = uint64(int64(luaTypeOf(v)))

	case opCreateTable:
		narr := max(int(int64(req.a0)), 0)
		nrec := max(int(int64(req.a1)), 0)
		t, err := s.TryNewTable(narr, nrec)
		if err != nil {
			failFrame(f, req, err)
			return
		}
		f.push(vm.TableValue(t))

	case opNewUserdataUV:
		sz := uintptr(req.a0)
		nuv := int(int64(req.a1))
		if nuv < 0 {
			nuv = 0
		}
		cud, rawPtr, err := newCUserdata(s, sz)
		if err != nil {
			failFrame(f, req, err)
			return
		}
		uval, err := s.TryNewUserdata(cud, nuv)
		if err != nil {
			cud.FreeUserdata()
			failFrame(f, req, err)
			return
		}
		cCacheUdata(b.cGlobal, uval, rawPtr, cud.size)
		f.push(uval)
		req.r0 = uint64(rawPtr)

	case opGetMetatable:
		v, ok := f.getValue(s, int(int64(req.a0)))
		if ok {
			if mt := s.GetMetatableOf(v); mt != nil {
				f.push(vm.TableValue(mt))
				req.r0 = 1
			}
		}

	case opGetIUserValue:
		v, ok := f.getValue(s, int(int64(req.a0)))
		n := int(int64(req.a1))
		if !ok || !v.IsUserdata() || n < 1 {
			f.push(vm.NilValue())
			req.r0 = ^uint64(0) // LUA_TNONE (-1)
			return
		}
		uvals := s.UserdataUValues(s.AsUserdata(v))
		if n > len(uvals) {
			f.push(vm.NilValue())
			req.r0 = ^uint64(0) // LUA_TNONE (-1)
			return
		}
		uv := uvals[n-1]
		f.push(uv)
		req.r0 = uint64(int64(luaTypeOf(uv)))

	/* --- Set functions (stack -> Lua) --- */

	case opSetGlobal:
		name := cStringCopy(p0, req.a0)
		val := vm.NilValue()
		if st := f.stackSlice(); len(st) > 0 {
			val = st[len(st)-1]
		}
		err := s.SetGlobalMM(name, val)
		f.popN(1)
		if err != nil {
			failFrame(f, req, err)
		}

	case opSetTable:
		tbl, _ := f.getValue(s, int(int64(req.a0)))
		key, val := vm.NilValue(), vm.NilValue()
		if st := f.stackSlice(); len(st) >= 2 {
			val = st[len(st)-1]
			key = st[len(st)-2]
		} else if len(st) == 1 {
			val = st[0]
		}
		err := s.TableSet(tbl, key, val)
		f.popN(2)
		if err != nil {
			failFrame(f, req, err)
		}

	case opSetField:
		tbl, _ := f.getValue(s, int(int64(req.a0)))
		key := cStringCopy(p0, req.a1)
		val := vm.NilValue()
		if st := f.stackSlice(); len(st) > 0 {
			val = st[len(st)-1]
		}
		err := s.TableSetStr(tbl, key, val)
		f.popN(1)
		if err != nil {
			failFrame(f, req, err)
			return
		}
		if err := s.MaybeGCStep(); err != nil {
			failFrame(f, req, err)
			return
		}
		if req.a1 <= 40 && !s.HasMemoryLimit() {
			if ls, ierr := s.TryIntern(key); ierr == nil {
				kv := vm.StringValue(ls)
				raw := (*[2]uint64)(unsafe.Pointer(&kv))
				req.r1 = raw[0]
				req.a3 = raw[1]
			}
		}

	case opSetI:
		tbl, _ := f.getValue(s, int(int64(req.a0)))
		val := vm.NilValue()
		if st := f.stackSlice(); len(st) > 0 {
			val = st[len(st)-1]
		}
		err := s.TableSetInt(tbl, int64(req.a1), val)
		f.popN(1)
		if err != nil {
			failFrame(f, req, err)
		}

	case opRawSet:
		tbl, ok := f.getValue(s, int(int64(req.a0)))
		key, val := vm.NilValue(), vm.NilValue()
		if st := f.stackSlice(); len(st) >= 2 {
			val = st[len(st)-1]
			key = st[len(st)-2]
		} else if len(st) == 1 {
			val = st[0]
		}
		if !ok || !tbl.IsTable() {
			f.popN(2)
			failFrame(f, req, fmt.Errorf("table expected"))
			return
		}
		err := s.AsTable(tbl).RawSet(s, key, val)
		f.popN(2)
		if err != nil {
			_ = s.ConsumeMemErr()
			failFrame(f, req, err)
			return
		}
		if err := s.ConsumeMemErr(); err != nil {
			failFrame(f, req, err)
		}

	case opRawSetI:
		tbl, ok := f.getValue(s, int(int64(req.a0)))
		val := vm.NilValue()
		if st := f.stackSlice(); len(st) > 0 {
			val = st[len(st)-1]
		}
		if !ok || !tbl.IsTable() {
			f.popN(1)
			failFrame(f, req, fmt.Errorf("table expected"))
			return
		}
		s.AsTable(tbl).RawSetInt(s, int64(req.a1), val)
		f.popN(1)
		if err := s.ConsumeMemErr(); err != nil {
			failFrame(f, req, err)
		}

	case opRawSetP:
		tbl, ok := f.getValue(s, int(int64(req.a0)))
		val := vm.NilValue()
		if st := f.stackSlice(); len(st) > 0 {
			val = st[len(st)-1]
		}
		if !ok || !tbl.IsTable() {
			f.popN(1)
			failFrame(f, req, fmt.Errorf("table expected"))
			return
		}
		err := s.AsTable(tbl).RawSet(s, vm.LightUDAddrValue(uintptr(req.a1)), val)
		f.popN(1)
		if err != nil {
			_ = s.ConsumeMemErr()
			failFrame(f, req, err)
			return
		}
		if err := s.ConsumeMemErr(); err != nil {
			failFrame(f, req, err)
		}

	case opSetMetatable:
		obj, ok := f.getValue(s, int(int64(req.a0)))
		mtVal := vm.NilValue()
		if st := f.stackSlice(); len(st) > 0 {
			mtVal = st[len(st)-1]
		}
		if !ok {
			f.popN(1)
			req.r0 = 1
			return
		}
		var mt *vm.Table
		if mtVal.IsTable() {
			mt = s.AsTable(mtVal)
		} else if !mtVal.IsNil() {
			f.popN(1)
			failFrame(f, req, fmt.Errorf("table or nil expected"))
			return
		}
		s.SetMetatableOf(obj, mt)
		f.popN(1)
		if err := s.ConsumeMemErr(); err != nil {
			failFrame(f, req, err)
			return
		}
		req.r0 = 1

	case opSetIUserValue:
		obj, ok := f.getValue(s, int(int64(req.a0)))
		val := f.pop()
		n := int(int64(req.a1))
		if !ok || !obj.IsUserdata() || n < 1 {
			return
		}
		u := s.AsUserdata(obj)
		uvals := s.UserdataUValues(u)
		if n > len(uvals) {
			return
		}
		s.SetUserdataUValue(u, n-1, val)
		req.r0 = 1

	/* --- Load and call --- */

	case opCallK:
		nargs := int(int64(req.a0))
		nres := int(int64(req.a1))
		kCtx := int64(req.a2)
		kPtr := uintptr(req.a3)
		st := f.stackSlice()
		if nargs < 0 || nargs+1 > len(st) {
			failFrame(f, req, fmt.Errorf("not enough elements in stack for lua_call"))
			return
		}
		funcPos := len(st) - nargs - 1
		fn := st[funcPos]
		var args []vm.Value
		if nargs > 0 {
			args = make([]vm.Value, nargs)
			copy(args, st[funcPos+1:])
		}
		if kPtr != 0 && tc.th.IsYieldable() && !tc.th.InHook() &&
			(tc.hdr == nil || tc.hdr.nonYieldDepth == 0) &&
			!f.hasBase && !f.suspended && !f.isHook && f.vmFrameIdx >= 0 {
			f.popN(nargs + 1)
			f.savedTop = tc.hdr.top
			cont := &cCont{
				b:       b,
				tc:      tc,
				frame:   f,
				kPtr:    kPtr,
				kCtx:    kCtx,
				subNRes: nres,
			}
			results, _, _, err := s.CallYieldableOnThread(tc.th, f.vmFrameIdx, fn, args, false, false, vm.NilValue(), cont)
			if vm.IsYieldError(err) {
				req.err = cUnwindYield
				return
			}
			cont.frame = nil
			if err != nil {
				failFrame(f, req, err)
				return
			}
			pushCallResults(f, results, nres)
			return
		}
		results, err := s.CallOnThread(tc.th, fn, args...)
		f.popN(nargs + 1)
		if err != nil {
			failFrame(f, req, err)
			return
		}
		pushCallResults(f, results, nres)

	case opPCallK:
		nargs := int(int64(req.a0))
		nres := int(int64(req.a1))
		errFuncIdx := int(int64(req.a2))
		kCtx := int64(req.a3)
		kPtr := uintptr(p0)
		msgh := vm.NilValue()
		if errFuncIdx != 0 {
			v, ok := f.getValue(s, errFuncIdx)
			if !ok {
				f.push(vm.StringValue(s.Intern("error in error handling")))
				req.r0 = luaErrErr
				return
			}
			msgh = v
		}
		st := f.stackSlice()
		if nargs < 0 || nargs+1 > len(st) {
			failFrame(f, req, fmt.Errorf("not enough elements in stack for lua_pcall"))
			return
		}
		funcPos := len(st) - nargs - 1
		fn := st[funcPos]
		var args []vm.Value
		if nargs > 0 {
			args = make([]vm.Value, nargs)
			copy(args, st[funcPos+1:])
		}
		if kPtr != 0 && tc.th.IsYieldable() && !tc.th.InHook() &&
			(tc.hdr == nil || tc.hdr.nonYieldDepth == 0) &&
			!f.hasBase && !f.suspended && !f.isHook && f.vmFrameIdx >= 0 {
			f.popN(nargs + 1)
			f.savedTop = tc.hdr.top
			cont := &cCont{
				b:       b,
				tc:      tc,
				frame:   f,
				kPtr:    kPtr,
				kCtx:    kCtx,
				subNRes: nres,
			}
			results, status, errObj, abortErr := s.CallYieldableOnThread(tc.th, f.vmFrameIdx, fn, args, true, errFuncIdx != 0, msgh, cont)
			if vm.IsYieldError(abortErr) {
				req.err = cUnwindYield
				return
			}
			cont.frame = nil
			if abortErr != nil {
				failFrame(f, req, abortErr)
				return
			}
			if status != luaOK {
				f.push(errObj)
				req.r0 = uint64(status)
				return
			}
			pushCallResults(f, results, nres)
			req.r0 = luaOK
			return
		}
		results, errObj, status, abortErr := s.CallProtectedStatusOnThread(tc.th, fn, msgh, errFuncIdx != 0, args...)
		f.popN(nargs + 1)
		if abortErr != nil {
			failFrame(f, req, abortErr)
			return
		}
		if status != luaOK {
			f.push(errObj)
			req.r0 = uint64(status)
			return
		}
		pushCallResults(f, results, nres)
		req.r0 = luaOK

	case opLoad:
		data := cBytesView(p0, req.a0)
		modeFlags := req.a1
		mode := ""
		if modeFlags&1 != 0 {
			mode += "t"
		}
		if modeFlags&2 != 0 {
			mode += "b"
		}
		chunkName := cStringCopy(p1, req.a2)
		fn, err := s.LoadChunkWithMode(data, chunkName, mode)
		if err != nil {
			if vm.IsUncatchableError(err) {
				failFrame(f, req, err)
				return
			}
			if vm.IsMemoryError(err) {
				f.push(s.MemErrorValue())
				req.r0 = luaErrMem
				return
			}
			ls, ierr := s.TryIntern(err.Error())
			if ierr != nil {
				f.push(s.MemErrorValue())
				req.r0 = luaErrMem
				return
			}
			f.push(vm.StringValue(ls))
			req.r0 = luaErrSyntax
			return
		}
		f.push(fn)
		req.r0 = luaOK

	case opDump:
		st := f.stackSlice()
		if len(st) == 0 {
			return
		}
		fn := st[len(st)-1]
		p := s.ClosureProto(fn)
		if p == nil {
			return
		}
		bin, err := bytecode.Dump(p, req.a0 != 0)
		if err != nil {
			return
		}
		cptr := cStrdupBytes(bin)
		req.r0 = uint64(cptr)
		req.r1 = uint64(len(bin))

	/* --- Coroutines --- */

	case opYieldK:
		nresults := int(int64(req.a0))
		kCtx := int64(req.a1)
		kPtr := uintptr(req.a2)
		if f.isHook {
			if !tc.th.IsYieldable() || (tc.hdr != nil && tc.hdr.nonYieldDepth > 0) {
				if tc.th == s.MainThread() && (tc.hdr == nil || tc.hdr.nonYieldDepth == 0) {
					failFrame(f, req, &vm.LuaError{Val: vm.StringValue(s.Intern("attempt to yield from outside a coroutine"))})
				} else {
					failFrame(f, req, &vm.LuaError{Val: vm.StringValue(s.Intern("attempt to yield across a C-call boundary"))})
				}
				return
			}
			if f.hookEvent != vm.HookLine && f.hookEvent != vm.HookCount {
				failFrame(f, req, &vm.LuaError{Val: vm.StringValue(s.Intern("attempt to yield across a C-call boundary"))})
				return
			}
			if nresults != 0 {
				failFrame(f, req, &vm.LuaError{Val: vm.StringValue(s.Intern("hooks cannot yield values"))})
				return
			}
			if kPtr != 0 {
				failFrame(f, req, &vm.LuaError{Val: vm.StringValue(s.Intern("hooks cannot continue after yielding"))})
				return
			}
			f.hookYielded = true
			return
		}
		if nresults < 0 || nresults > f.stackLen() {
			failFrame(f, req, fmt.Errorf("not enough elements in stack for lua_yield"))
			return
		}
		if !tc.th.IsYieldable() || tc.th.InHook() ||
			(tc.hdr != nil && tc.hdr.nonYieldDepth > 0) ||
			f.hasBase || f.suspended || f.vmFrameIdx < 0 {
			if tc.th == s.MainThread() && !tc.th.IsYieldable() && (tc.hdr == nil || tc.hdr.nonYieldDepth == 0) {
				failFrame(f, req, &vm.LuaError{Val: vm.StringValue(s.Intern("attempt to yield from outside a coroutine"))})
			} else {
				failFrame(f, req, &vm.LuaError{Val: vm.StringValue(s.Intern("attempt to yield across a C-call boundary"))})
			}
			return
		}
		var yieldVals []vm.Value
		if nresults > 0 {
			st := f.stackSlice()
			yieldVals = make([]vm.Value, nresults)
			copy(yieldVals, st[len(st)-nresults:])
		}
		cont := &cCont{
			b:           b,
			tc:          tc,
			frame:       f,
			kPtr:        kPtr,
			kCtx:        kCtx,
			directYield: true,
		}
		err := s.YieldNativeCont(tc.th, f.vmFrameIdx, yieldVals, cont)
		if !vm.IsYieldError(err) {
			cont.frame = nil
			failFrame(f, req, err)
			return
		}
		f.popN(nresults)
		f.savedTop = tc.hdr.top
		req.err = cUnwindYield

	case opResume:
		narg := int(int64(req.a1))
		st := f.stackSlice()
		if narg < 0 || narg > len(st) {
			f.push(vm.StringValue(s.Intern("not enough arguments for resume")))
			req.r0 = luaErrRun
			req.r1 = 1
			return
		}
		var args []vm.Value
		if narg > 0 {
			args = make([]vm.Value, narg)
			copy(args, st[len(st)-narg:])
			f.popN(narg)
		}
		fn := vm.NilValue()
		isFresh := tc.th.Status() == vm.ThreadOK && tc.isIdleBase() && f.stackLen() > 0
		if isFresh {
			fn = f.pop()
		}
		callerTh := s.CurrentThread()
		var (
			results []vm.Value
			yielded bool
			err     error
		)
		if isFresh {
			results, yielded, err = s.ResumeWithFunc(tc.th, fn, args...)
		} else {
			results, yielded, err = s.Resume(tc.th, args...)
		}
		// Resuming tc.th may push/pop/recycle suspended cFrames on tc.frames;
		// always re-fetch the current top frame before pushing results or errors.
		f = tc.topFrame()
		if err != nil {
			if vm.IsUncatchableError(err) {
				// Propagate uncatchable cancellation / instruction limit through the caller's
				// active C frame rather than unwinding on the suspended coroutine (which has no jmp).
				targetTC := lookupThreadCtx(uintptr(req.a0))
				if (targetTC == nil || len(targetTC.frames) == 0) && callerTh != nil {
					if ctc := b.threads[callerTh]; ctc != nil && len(ctc.frames) > 0 {
						targetTC = ctc
					}
				}
				if targetTC == nil {
					targetTC = tc
				}
				targetTC.topFrame().pendingErr = err
				req.r0 = uint64(targetTC.cHandle)
				req.err = luaErrRun
				return
			}
			var le *vm.LuaError
			status := uint64(luaErrRun)
			if vm.IsMemoryError(err) {
				status = luaErrMem
			} else if st := s.ThreadErrorStatus(tc.th); st != 0 {
				status = uint64(st)
			}
			if errors.As(err, &le) {
				f.push(le.Val)
			} else if ls, ierr := s.TryIntern(err.Error()); ierr == nil {
				f.push(vm.StringValue(ls))
			} else {
				f.push(s.MemErrorValue())
				status = luaErrMem
			}
			req.r0 = status
			req.r1 = 1
			return
		}
		for _, r := range results {
			f.push(r)
		}
		req.r1 = uint64(int64(len(results)))
		if yielded {
			req.r0 = luaYield
		} else {
			req.r0 = luaOK
		}

	case opStatus:
		switch tc.th.Status() {
		case vm.ThreadOK:
			req.r0 = luaOK
		case vm.ThreadSuspended:
			req.r0 = luaYield
		case vm.ThreadDead:
			req.r0 = uint64(s.ThreadErrorStatus(tc.th))
		default:
			req.r0 = luaOK
		}

	case opIsYieldable:
		if tc.th != nil && tc.th.IsYieldable() && (tc.hdr == nil || tc.hdr.nonYieldDepth == 0) {
			req.r0 = 1
		}

	/* --- Warning & GC --- */

	case opWarning:
		msg := cStringCopy(p0, req.a0)
		tocont := req.a1 != 0
		s.DispatchWarning(msg, tocont, &b.warnBuf)

	case opSetWarnF:
		fnPtr := uintptr(req.a0)
		ud := uintptr(req.a1)
		if fnPtr == 0 {
			// Per Lua 5.5 manual: passing NULL as f disables warnings.
			s.SetWarnHook(func(string, bool) {})
		} else {
			s.SetWarnHook(func(msg string, tocont bool) {
				cInvokeWarn(fnPtr, ud, msg, tocont)
			})
		}

	case opGC:
		what := int(int64(req.a0))
		var arg1 int64
		if what == vm.GCStep {
			if req.a1 > math.MaxInt64 {
				arg1 = math.MaxInt64
			} else {
				arg1 = int64(req.a1)
			}
		} else {
			arg1 = int64(req.a1)
		}
		res := s.GCControl(what, arg1, int(int64(req.a2)))
		req.r0 = uint64(int64(res))

	/* --- Miscellaneous --- */

	case opError:
		errVal := f.pop()
		failFrame(f, req, &vm.LuaError{Val: errVal})

	case opNext:
		tbl, ok := f.getValue(s, int(int64(req.a0)))
		key := f.pop()
		if !ok || !tbl.IsTable() {
			failFrame(f, req, fmt.Errorf("table expected"))
			return
		}
		nk, nv, err := s.AsTable(tbl).Next(s, key)
		if err != nil {
			failFrame(f, req, err)
			return
		}
		if nk.IsNil() {
			req.r0 = 0
			return
		}
		f.push(nk)
		f.push(nv)
		req.r0 = 1

	case opConcat:
		n := int(int64(req.a0))
		if n == 0 {
			ls, err := s.TryIntern("")
			if err != nil {
				failFrame(f, req, err)
				return
			}
			f.push(vm.StringValue(ls))
			return
		}
		if n == 1 {
			return
		}
		st := f.stackSlice()
		if n < 0 || n > len(st) {
			failFrame(f, req, fmt.Errorf("not enough elements in stack for lua_concat"))
			return
		}
		// Copy operands off the shared C stack (in case __concat reenters C and reallocs the stack)
		// while keeping them on the shared stack until folding finishes so markRoots roots them.
		var smallBuf [16]vm.Value
		var operands []vm.Value
		if n <= len(smallBuf) {
			operands = smallBuf[:n]
		} else {
			operands = make([]vm.Value, n)
		}
		copy(operands, st[len(st)-n:])
		res, err := s.Concat(operands)
		if err != nil {
			f.popN(n)
			failFrame(f, req, err)
			return
		}
		f.popN(n)
		f.push(res)

	case opLen:
		v, _ := f.getValue(s, int(int64(req.a0)))
		res, err := s.ValueLen(v)
		if err != nil {
			failFrame(f, req, err)
			return
		}
		f.push(res)

	case opNumberToCString:
		v, ok := f.getValue(s, int(int64(req.a0)))
		if !ok || p0 == nil {
			return
		}
		formatted, valid := vm.NumberToString(v)
		if !valid || len(formatted)+1 > 64 {
			return
		}
		dst := unsafe.Slice((*byte)(p0), 64)
		copy(dst, formatted)
		dst[len(formatted)] = 0
		req.r0 = uint64(len(formatted) + 1)

	case opStringToNumber:
		str := cStringCopy(p0, req.a0)
		num, ok := s.StringToNumber(str)
		if ok {
			f.push(num)
			req.r0 = uint64(len(str) + 1)
		}

	case opToClose:
		if f.suspended {
			failFrame(f, req, fmt.Errorf("invalid to-be-closed slot"))
			return
		}
		kind, pos := f.resolveIndex(int(int64(req.a0)))
		if kind != 0 {
			failFrame(f, req, fmt.Errorf("invalid to-be-closed slot"))
			return
		}
		v := f.tc.rawStack()[int(f.tc.hdr.base)+pos]
		if !v.IsNil() && !v.IsFalse() {
			if s.LookupMetamethod(v, vm.TMClose).IsNil() {
				failFrame(f, req, fmt.Errorf("variable got a non-closable value"))
				return
			}
			// Keep f.tbc sorted ascending (replacing or appending).
			if len(f.tbc) == 0 || f.tbc[len(f.tbc)-1] < pos {
				f.tbc = append(f.tbc, pos)
			} else if f.tbc[len(f.tbc)-1] > pos {
				inserted := false
				for i, existing := range f.tbc {
					if existing == pos {
						inserted = true
						break
					}
					if existing > pos {
						f.tbc = append(f.tbc, 0)
						copy(f.tbc[i+1:], f.tbc[i:])
						f.tbc[i] = pos
						inserted = true
						break
					}
				}
				if !inserted {
					f.tbc = append(f.tbc, pos)
				}
			}
			f.syncTBC()
		}

	case opCloseSlot:
		if f.suspended {
			return
		}
		kind, pos := f.resolveIndex(int(int64(req.a0)))
		if kind != 0 {
			return
		}
		if err := f.closeTBCFrom(s, pos, vm.NilValue(), false); err != nil {
			failFrame(f, req, err)
			return
		}
		f.setValue(s, pos+1, vm.NilValue())

	case opConsumeErr:
		savedTop := int(int64(req.a0))
		if savedTop < 0 {
			savedTop = 0
		}
		if curLen := f.stackLen(); savedTop > curLen {
			savedTop = curLen
		}
		err := f.pendingErr
		f.pendingErr = nil
		if err == nil {
			f.setStackLen(savedTop)
			f.push(vm.NilValue())
			req.r0 = luaErrRun
			return
		}
		if vm.IsUncatchableError(err) {
			for len(f.tbc) > 0 && f.tbc[len(f.tbc)-1] >= savedTop {
				f.tbc = f.tbc[:len(f.tbc)-1]
			}
			f.syncTBC()
			f.setStackLen(savedTop)
			f.pendingErr = err
			req.err = luaErrRun
			return
		}
		status := uint64(luaErrRun)
		if vm.IsMemoryError(err) {
			status = luaErrMem
		}
		errVal := vm.NilValue()
		var le *vm.LuaError
		if errors.As(err, &le) {
			errVal = le.Val
		} else if ls, ierr := s.TryIntern(err.Error()); ierr == nil {
			errVal = vm.StringValue(ls)
		} else {
			errVal = s.MemErrorValue()
			status = luaErrMem
		}
		mark := s.PinTempMark()
		s.PinTemp(errVal)
		if tbcErr := f.closeTBCFrom(s, savedTop, errVal, true); tbcErr != nil {
			if vm.IsUncatchableError(tbcErr) {
				s.UnpinTemp(mark)
				f.setStackLen(savedTop)
				f.pendingErr = tbcErr
				req.err = luaErrRun
				return
			}
			if vm.IsMemoryError(tbcErr) {
				status = luaErrMem
			} else {
				status = luaErrRun
			}
			var tle *vm.LuaError
			if errors.As(tbcErr, &tle) {
				errVal = tle.Val
			} else if ls, ierr := s.TryIntern(tbcErr.Error()); ierr == nil {
				errVal = vm.StringValue(ls)
			} else {
				errVal = s.MemErrorValue()
				status = luaErrMem
			}
		}
		f.setStackLen(savedTop)
		f.push(errVal)
		s.UnpinTemp(mark)
		req.r0 = status

	/* --- Debug API --- */

	case opGetStack:
		level := int(int64(req.a0))
		if vmIdx := s.FrameIndexAtLevel(tc.th, level); vmIdx >= 0 {
			req.r0 = uint64(vmIdx + 1)
		}

	case opGetInfo:
		frameIdx := int(int64(req.a0))
		what := cStringCopy(p0, req.a1)
		useFunc := strings.HasPrefix(what, ">")
		fn := vm.NilValue()
		if useFunc {
			if st := f.stackSlice(); len(st) > 0 {
				fn = st[len(st)-1]
			}
			what = what[1:]
		}
		needActiveLines := strings.ContainsRune(what, 'L')
		info, ok, err := s.GetDebugInfo(tc.th, frameIdx, fn, useFunc, needActiveLines)
		if useFunc {
			f.popN(1)
		}
		if err != nil {
			failFrame(f, req, err)
			return
		}
		if !ok {
			return
		}
		if p1 != nil {
			out := (*cDebugInfo)(p1)
			if info.Name != "" {
				out.namePtr = uint64(f.allocCStr(info.Name))
			}
			out.nameWhatPtr = uint64(f.allocCStr(info.NameWhat))
			out.whatPtr = uint64(f.allocCStr(info.What))
			out.sourcePtr = uint64(f.allocCStr(info.Source))
			out.srcLen = uint64(len(info.Source))
			out.currentLine = int32(info.CurrentLine)
			out.lineDefined = int32(info.LineDefined)
			out.lastLineDefined = int32(info.LastLineDefined)
			out.nups = info.Nups
			out.nparams = info.Nparams
			if info.IsVararg {
				out.isVararg = 1
			}
			if info.IsTailCall {
				out.isTailCall = 1
			}
			out.extraArgs = info.ExtraArgs
			out.fTransfer = int32(info.FTransfer)
			out.nTransfer = int32(info.NTransfer)
			n := copy(out.shortSrc[:len(out.shortSrc)-1], info.ShortSrc)
			out.shortSrc[n] = 0
		}
		if strings.ContainsRune(what, 'f') {
			f.push(info.Func)
		}
		if needActiveLines {
			if info.ActiveLines != nil {
				f.push(vm.TableValue(info.ActiveLines))
			} else {
				f.push(vm.NilValue())
			}
		}
		req.r0 = 1

	case opGetLocal:
		if req.a2 != 0 {
			// lua_getlocal(L, NULL, n): inspect parameter n of the function on stack top
			// without pushing any value or popping the function (Lua 5.5 §4.7).
			st := f.stackSlice()
			if len(st) > 0 {
				if name, ok := s.GetFuncParamName(st[len(st)-1], int(int64(req.a1))); ok {
					req.r0 = uint64(f.allocCStr(name))
				}
			}
			return
		}
		frameIdx := int(int64(req.a0))
		n := int(int64(req.a1))
		if frameIdx >= 0 {
			if base, top, ok := tc.frameStackBounds(frameIdx); ok {
				if n >= 1 && n <= top-base {
					val := tc.rawStack()[base+n-1]
					f.push(val)
					req.r0 = uint64(f.allocCStr("(C temporary)"))
				}
				return
			}
		}
		if name, val, ok := s.GetLocal(tc.th, frameIdx, n); ok {
			f.push(val)
			req.r0 = uint64(f.allocCStr(name))
		}

	case opSetLocal:
		frameIdx := int(int64(req.a0))
		n := int(int64(req.a1))
		st := f.stackSlice()
		if len(st) == 0 {
			return
		}
		val := st[len(st)-1]
		if frameIdx >= 0 {
			if base, top, ok := tc.frameStackBounds(frameIdx); ok {
				if n >= 1 && n <= top-base {
					tc.rawStack()[base+n-1] = val
					f.pop()
					req.r0 = uint64(f.allocCStr("(C temporary)"))
				}
				return
			}
		}
		if name, ok := s.SetLocal(tc.th, frameIdx, n, val); ok {
			f.pop()
			req.r0 = uint64(f.allocCStr(name))
		}

	case opGetUpvalue:
		fn, ok := f.getValue(s, int(int64(req.a0)))
		n := int(int64(req.a1))
		if ok {
			if name, val, found := s.GetUpvalue(fn, n); found {
				f.push(val)
				req.r0 = uint64(f.allocCStr(name))
			}
		}

	case opSetUpvalue:
		fn, ok := f.getValue(s, int(int64(req.a0)))
		n := int(int64(req.a1))
		st := f.stackSlice()
		if !ok || len(st) == 0 {
			return
		}
		val := st[len(st)-1]
		if name, found := s.SetUpvalue(fn, n, val); found {
			f.pop()
			req.r0 = uint64(f.allocCStr(name))
		}

	case opUpvalueID:
		fn, ok := f.getValue(s, int(int64(req.a0)))
		n := int(int64(req.a1))
		if ok {
			req.r0 = s.UpvalueID(fn, n)
		}

	case opUpvalueJoin:
		f1, ok1 := f.getValue(s, int(int64(req.a0)))
		n1 := int(int64(req.a1))
		f2, ok2 := f.getValue(s, int(int64(req.a2)))
		n2 := int(int64(req.a3))
		if !ok1 || !ok2 {
			failFrame(f, req, fmt.Errorf("invalid function index"))
			return
		}
		if err := s.UpvalueJoin(f1, n1, f2, n2); err != nil {
			failFrame(f, req, err)
		}

	case opSetHook:
		hookPtr := uintptr(req.a0)
		mask := vm.HookMask(req.a1)
		count := int(int64(req.a2))
		if hookPtr == 0 || mask == 0 {
			_ = s.SetHostHookWithTag(tc.th, nil, 0, 0, count)
			return
		}
		_ = s.SetHostHookWithTag(tc.th, func(_ *vm.State, th *vm.Thread, event vm.HookEvent, line int) error {
			hookTC, err := b.threadCtxFor(th)
			if err != nil {
				return nil
			}
			b.syncArenaView()
			h := hookTC.hdr
			hFrame := hookTC.allocFrame()
			hFrame.tc = hookTC
			hFrame.prevBase = h.base
			hFrame.prevTop = h.top
			hFrame.prevTBC = h.tbcCount
			hFrame.vmFrameIdx = -1
			hFrame.closure = vm.NilValue()
			hFrame.pendingErr = nil
			hFrame.tbc = hFrame.tbc[:0]
			hFrame.strArena = 0
			hFrame.hasBase = false
			hFrame.suspended = false
			hFrame.isHook = true
			hFrame.hookYielded = false
			hFrame.hookEvent = event
			if int(h.top)+32 > int(h.stackCap) {
				if !cStackGrow(hookTC.cHandle, 32) {
					hookTC.recycleFrame(hFrame)
					return s.MemError()
				}
			}
			h.base = h.top
			h.top = h.base
			h.tbcCount = 0
			hFrame.frameBase = h.base
			hFrame.savedTop = h.top
			hookTC.frames = append(hookTC.frames, hFrame)
			frameIdx := int32(s.FrameIndexAtLevel(th, 0))
			runtime.LockOSThread()
			cInvokeHook(hookTC.cHandle, hookPtr, int32(event), int32(line), frameIdx)
			runtime.UnlockOSThread()
			err = hFrame.pendingErr
			hookYielded := hFrame.hookYielded
			if err == nil && len(hFrame.tbc) > 0 {
				err = hFrame.closeTBCFrom(s, 0, vm.NilValue(), false)
			} else if err != nil && !vm.IsUncatchableError(err) && len(hFrame.tbc) > 0 {
				errVal := vm.NilValue()
				var le *vm.LuaError
				if errors.As(err, &le) {
					errVal = le.Val
				} else if ls, ierr := s.TryIntern(err.Error()); ierr == nil {
					errVal = vm.StringValue(ls)
				} else {
					errVal = s.MemErrorValue()
				}
				if tbcErr := hFrame.closeTBCFrom(s, 0, errVal, true); tbcErr != nil {
					err = tbcErr
				}
			}
			hFrame.releaseStrings()
			hookTC.popFrame(hFrame)
			if err == nil && hookYielded {
				return vm.ErrHookYield
			}
			return err
		}, hookPtr, mask, count)

	case opGetHook:
		tag, mask, count := s.ThreadHookState(tc.th)
		req.r0 = uint64(tag)
		req.r1 = uint64(uint32(mask)) | (uint64(uint32(int32(count))) << 32)

	case opOpenLib:
		mask := luaSingleLibBit(req.a0)
		if mask == 0 {
			failFrame(f, req, fmt.Errorf("unknown standard library mask %#x", req.a0))
			return
		}
		val, err := s.OpenStdLib(mask)
		if err != nil {
			failFrame(f, req, err)
			return
		}
		f.push(val)
		if mask == vm.LibPackage && val.IsTable() {
			if err := installPackageHooksOnTable(s, s.AsTable(val)); err != nil {
				failFrame(f, req, err)
				return
			}
		}
		req.r0 = 1
	}
}

func luaSingleLibBit(bit uint64) vm.LibMask {
	switch bit {
	case 1 << 0:
		return vm.LibBase | vm.LibBaseFile
	case 1 << 1:
		return vm.LibPackage
	case 1 << 2:
		return vm.LibCoroutine
	case 1 << 3:
		return vm.LibDebug
	case 1 << 4:
		return vm.LibIO
	case 1 << 5:
		return vm.LibMath
	case 1 << 6:
		return vm.LibOS
	case 1 << 7:
		return vm.LibString
	case 1 << 8:
		return vm.LibTable
	case 1 << 9:
		return vm.LibUTF8
	default:
		return 0
	}
}

func handleNewState(req *cReq) {
	raw := vm.NewStateWithLibs(vm.LibNone, false)
	b := getOrCreateBridge(raw)
	b.standalone = true
	tc, err := b.threadCtxFor(raw.MainThread())
	if err != nil {
		raw.Close()
		return
	}
	b.syncArenaView()
	req.r0 = uint64(tc.cHandle)
}

func pushCallResults(f *cFrame, results []vm.Value, nres int) {
	if nres == luaMultRet {
		for _, r := range results {
			f.push(r)
		}
		return
	}
	for i := range nres {
		if i < len(results) {
			f.push(results[i])
		} else {
			f.push(vm.NilValue())
		}
	}
}

func toNumberValue(s *vm.State, v vm.Value) bool {
	if v.IsNumber() {
		return true
	}
	if v.IsString() {
		_, ok := s.StringToNumber(s.AsString(v).Str())
		return ok
	}
	return false
}

func convertToFloat(s *vm.State, v vm.Value) (float64, bool) {
	if v.IsFloat() {
		return v.Float(), true
	}
	if v.IsInt() {
		return float64(v.Int()), true
	}
	if v.IsString() {
		num, ok := s.StringToNumber(s.AsString(v).Str())
		if ok {
			return num.NumFloat(), true
		}
	}
	return 0, false
}

func convertToInt(s *vm.State, v vm.Value) (int64, bool) {
	if v.IsInt() {
		return v.Int(), true
	}
	if v.IsFloat() {
		return vm.FloatToIntExact(v.Float())
	}
	if v.IsString() {
		num, ok := s.StringToNumber(s.AsString(v).Str())
		if ok {
			if num.IsInt() {
				return num.Int(), true
			}
			return vm.FloatToIntExact(num.Float())
		}
	}
	return 0, false
}

func reverseValues(a []vm.Value) {
	for i, j := 0, len(a)-1; i < j; i, j = i+1, j-1 {
		a[i], a[j] = a[j], a[i]
	}
}
