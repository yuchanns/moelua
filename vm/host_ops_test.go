package vm

import (
	"bytes"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestHostOpsArithAndCompare(t *testing.T) {
	s := NewState()
	defer s.Close()

	// Integer and float arithmetic across all 14 ArithOps.
	v, err := s.Arith(OpAdd, IntValue(10), IntValue(3))
	if err != nil || !v.IsInt() || v.intVal() != 13 {
		t.Fatalf("OpAdd int = (%v, %v)", v, err)
	}
	v, err = s.Arith(OpSub, FloatValue(10), IntValue(3))
	if err != nil || !v.IsFloat() || v.floatVal() != 7 {
		t.Fatalf("OpSub float = (%v, %v)", v, err)
	}
	v, err = s.Arith(OpMul, IntValue(6), IntValue(7))
	if err != nil || v.intVal() != 42 {
		t.Fatalf("OpMul = (%v, %v)", v, err)
	}
	v, err = s.Arith(OpMod, IntValue(-7), IntValue(3))
	if err != nil || v.intVal() != 2 {
		t.Fatalf("OpMod floor = (%v, %v)", v, err)
	}
	v, err = s.Arith(OpPow, IntValue(2), IntValue(10))
	if err != nil || !v.IsFloat() || v.floatVal() != 1024 {
		t.Fatalf("OpPow = (%v, %v)", v, err)
	}
	v, err = s.Arith(OpDiv, IntValue(5), IntValue(2))
	if err != nil || !v.IsFloat() || v.floatVal() != 2.5 {
		t.Fatalf("OpDiv = (%v, %v)", v, err)
	}
	v, err = s.Arith(OpIDiv, IntValue(-7), IntValue(2))
	if err != nil || !v.IsInt() || v.intVal() != -4 {
		t.Fatalf("OpIDiv = (%v, %v)", v, err)
	}
	v, err = s.Arith(OpBAnd, IntValue(0x0f), IntValue(0x36))
	if err != nil || v.intVal() != 0x06 {
		t.Fatalf("OpBAnd = (%v, %v)", v, err)
	}
	v, err = s.Arith(OpBOr, IntValue(0x0a), IntValue(0x05))
	if err != nil || v.intVal() != 0x0f {
		t.Fatalf("OpBOr = (%v, %v)", v, err)
	}
	v, err = s.Arith(OpBXor, IntValue(0xff), IntValue(0x0f))
	if err != nil || v.intVal() != 0xf0 {
		t.Fatalf("OpBXor = (%v, %v)", v, err)
	}
	v, err = s.Arith(OpShl, IntValue(1), IntValue(8))
	if err != nil || v.intVal() != 256 {
		t.Fatalf("OpShl = (%v, %v)", v, err)
	}
	v, err = s.Arith(OpShr, IntValue(256), IntValue(3))
	if err != nil || v.intVal() != 32 {
		t.Fatalf("OpShr = (%v, %v)", v, err)
	}
	v, err = s.Arith(OpUnm, IntValue(42), NilValue())
	if err != nil || v.intVal() != -42 {
		t.Fatalf("OpUnm = (%v, %v)", v, err)
	}
	v, err = s.Arith(OpBNot, IntValue(0), NilValue())
	if err != nil || v.intVal() != -1 {
		t.Fatalf("OpBNot = (%v, %v)", v, err)
	}

	// String arithmetic via string metatable (matching lua_arith).
	v, err = s.Arith(OpDiv, StringValue(s.Intern("10")), StringValue(s.Intern("4")))
	if err != nil || !v.IsFloat() || v.floatVal() != 2.5 {
		t.Fatalf("OpDiv string metamethod = (%v, %v)", v, err)
	}
	if _, err := s.Arith(OpIDiv, IntValue(10), IntValue(0)); err == nil || !strings.Contains(err.Error(), "divide by zero") {
		t.Fatalf("expected div-by-zero error, got %v", err)
	}
	if _, err := s.Arith(OpMod, IntValue(10), IntValue(0)); err == nil || !strings.Contains(err.Error(), "%0") {
		t.Fatalf("expected mod-by-zero error, got %v", err)
	}
	if _, err := s.Arith(OpBAnd, FloatValue(1.5), IntValue(1)); err == nil || !strings.Contains(err.Error(), "no integer representation") {
		t.Fatalf("expected no integer representation error, got %v", err)
	}

	// Unary metamethod passes (a, a).
	fn, err := s.LoadTextChunk([]byte(`
		local seen
		local t = setmetatable({}, {
			__unm = function(a, b) seen = (a == b); return 99 end,
			__lt = function(a, b) return a.v < b.v end,
		})
		t.v = 1
		local t2 = setmetatable({v = 2}, getmetatable(t))
		return t, t2, function() return seen end
	`), "=arith")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(fn)
	if err != nil {
		t.Fatal(err)
	}
	t1, t2, getSeen := res[0], res[1], res[2]
	v, err = s.Arith(OpUnm, t1, NilValue())
	if err != nil || v.intVal() != 99 {
		t.Fatalf("custom __unm = (%v, %v)", v, err)
	}
	seen, err := s.Call1(getSeen)
	if err != nil || !seen.isTrue() {
		t.Fatalf("__unm should receive (a, a), seen=%v err=%v", seen, err)
	}

	// Compare: NoneValue always false, no error.
	if ok, err := s.Compare(CmpEQ, NoneValue(), NoneValue()); err != nil || ok {
		t.Fatalf("Compare(EQ, none, none) = (%v, %v)", ok, err)
	}
	if RawEqual(NoneValue(), NoneValue()) || s.RawEqual(NoneValue(), NoneValue()) {
		t.Fatalf("RawEqual(none, none) must be false")
	}
	// Exact int/float comparison near 2^63.
	if ok, err := s.Compare(CmpLT, IntValue(math.MaxInt64), FloatValue(math.Ldexp(1, 63))); err != nil || !ok {
		t.Fatalf("MaxInt64 < 2^63 = (%v, %v)", ok, err)
	}
	// Lua 5.5: <= does NOT fall back to not (b < a) when __le is absent.
	if ok, err := s.Compare(CmpLT, t1, t2); err != nil || !ok {
		t.Fatalf("t1 < t2 = (%v, %v)", ok, err)
	}
	if _, err := s.Compare(CmpLE, t1, t2); err == nil {
		t.Fatalf("expected error for Compare(LE) without __le metamethod")
	}
}

func TestHostOpsConcatLenAndConversions(t *testing.T) {
	s := NewState()
	defer s.Close()

	// Concat 0, 1, N, and right-to-left __concat.
	v, err := s.Concat()
	if err != nil || s.FormatValue(v) != "" {
		t.Fatalf("Concat() = (%v, %v)", v, err)
	}
	tbl := s.NewTable(0, 0)
	v, err = s.Concat(TableValue(tbl))
	if err != nil || !s.RawEqual(v, TableValue(tbl)) {
		t.Fatalf("Concat(single table) must return table untouched")
	}
	v, err = s.Concat(StringValue(s.Intern("a=")), IntValue(10), StringValue(s.Intern(",b=")), FloatValue(1.5))
	if err != nil || s.FormatValue(v) != "a=10,b=1.5" {
		t.Fatalf("Concat simple = (%q, %v)", s.FormatValue(v), err)
	}

	fn, err := s.LoadTextChunk([]byte(`
		local log = {}
		local mt = {
			__concat = function(a, b)
				local sa = type(a) == "table" and a.n or tostring(a)
				local sb = type(b) == "table" and b.n or tostring(b)
				log[#log+1] = sa .. "+" .. sb
				return setmetatable({n = "(" .. sa .. "+" .. sb .. ")"}, getmetatable(type(a) == "table" and a or b))
			end,
			__len = function() return "not-an-int" end,
		}
		local a = setmetatable({n = "A"}, mt)
		local b = setmetatable({n = "B"}, mt)
		local c = setmetatable({n = "C"}, mt)
		return a, b, c, log
	`), "=concat")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(fn)
	if err != nil {
		t.Fatal(err)
	}
	v, err = s.Concat(res[0], res[1], res[2])
	if err != nil {
		t.Fatal(err)
	}
	gotN, err := s.TableField(v, "n")
	if err != nil || s.FormatValue(gotN) != "(A+(B+C))" {
		t.Fatalf("right-to-left concat = %q, err=%v", s.FormatValue(gotN), err)
	}

	// ValueLen returns arbitrary __len result; RawLen ignores metamethods and handles byte userdata.
	lv, err := s.ValueLen(res[0])
	if err != nil || s.FormatValue(lv) != "not-an-int" {
		t.Fatalf("ValueLen = (%v, %v)", lv, err)
	}
	udBytes, buf, err := s.TryNewUserdataBytes(17, 0)
	if err != nil || len(buf) != 17 {
		t.Fatalf("TryNewUserdataBytes = (%v, %d, %v)", udBytes, len(buf), err)
	}
	if rl := s.RawLen(udBytes); rl != 17 {
		t.Fatalf("RawLen(udBytes) = %d, want 17", rl)
	}

	// Conversions + PushFString.
	nv, ok, err := s.StringToNumber(" 0x10 ")
	if err != nil || !ok || !nv.IsInt() || nv.intVal() != 16 {
		t.Fatalf("StringToNumber = (%v, %v, %v)", nv, ok, err)
	}
	if ns, ok := s.FormatNumber(FloatValue(2.0)); !ok || ns != "2.0" {
		t.Fatalf("FormatNumber(2.0) = (%q, %v)", ns, ok)
	}
	if cs, ok := s.CoerceString(IntValue(123)); !ok || cs != "123" {
		t.Fatalf("CoerceString(123) = (%q, %v)", cs, ok)
	}
	fs, err := s.PushFString("%% %s %d %I %f %c %U %p %q", "hi", -5, int64(99), 3.0, 'Z', 0x1F600, uintptr(0x1234))
	if err != nil {
		t.Fatal(err)
	}
	wantFS := "% hi -5 99 3.0 Z \U0001F600 0x1234 %q"
	if got := s.FormatValue(fs); got != wantFS {
		t.Fatalf("PushFString = %q, want %q", got, wantFS)
	}
	fsNull, err := s.PushFString("%s|%U", nil, uint32(0x7FFFFFFF))
	if err != nil {
		t.Fatal(err)
	}
	gotNull := s.FormatValue(fsNull)
	if !strings.HasPrefix(gotNull, "(null)|") || len(gotNull) != len("(null)|")+6 {
		t.Fatalf("PushFString nil/ext-utf8 = %q (len=%d)", gotNull, len(gotNull))
	}
}

func TestHostOpsClosuresUpvaluesAndTables(t *testing.T) {
	s := NewState()
	defer s.Close()

	// FastFn closure with upvalue read/write inside CurrentUpvalue/SetCurrentUpvalue.
	counterNF := &NativeFunc{
		Name: "counter",
		FastFn: func(s *State, _ []Value) (Value, error) {
			cur, ok := s.CurrentUpvalue(1)
			if !ok {
				return NilValue(), errors.New("missing upvalue")
			}
			next := IntValue(cur.intVal() + 1)
			if !s.SetCurrentUpvalue(1, next) {
				return NilValue(), errors.New("failed to set upvalue")
			}
			return next, nil
		},
		Collectable: true,
	}
	c1, err := s.TryNewClosure(counterNF, IntValue(10))
	if err != nil {
		t.Fatal(err)
	}
	c2, err := s.TryNewClosure(counterNF, IntValue(100))
	if err != nil {
		t.Fatal(err)
	}
	s.SetGlobal("c1", c1)
	s.SetGlobal("c2", c2)

	fn, err := s.LoadTextChunk([]byte(`return c1(), c1(), c2()`), "=upv")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(fn)
	if err != nil || len(res) != 3 || res[0].intVal() != 11 || res[1].intVal() != 12 || res[2].intVal() != 101 {
		t.Fatalf("closure upvalue results = (%v, %v)", res, err)
	}
	if uv, ok := s.ClosureUpvalue(c1, 1); !ok || uv.intVal() != 12 {
		t.Fatalf("ClosureUpvalue(c1, 1) = (%v, %v)", uv, ok)
	}

	// TableGet / TableSet / TableField / TableSetField / TableGetInt / TableSetInt with metamethods.
	mtFn, err := s.LoadTextChunk([]byte(`
		local store = {}
		local proxy = setmetatable({}, {
			__index = function(_, k) return store[k] end,
			__newindex = function(_, k, v) store[k] = v end,
		})
		return proxy, store
	`), "=tbl")
	if err != nil {
		t.Fatal(err)
	}
	tr, err := s.Call(mtFn)
	if err != nil {
		t.Fatal(err)
	}
	proxy := tr[0]
	if err := s.TableSetField(proxy, "k", IntValue(7)); err != nil {
		t.Fatal(err)
	}
	if err := s.TableSetInt(proxy, 3, StringValue(s.Intern("three"))); err != nil {
		t.Fatal(err)
	}
	if err := s.TableSet(proxy, BoolValue(true), IntValue(55)); err != nil {
		t.Fatal(err)
	}
	v1, err := s.TableField(proxy, "k")
	if err != nil || v1.intVal() != 7 {
		t.Fatalf("TableField = (%v, %v)", v1, err)
	}
	v2, err := s.TableGetInt(proxy, 3)
	if err != nil || s.FormatValue(v2) != "three" {
		t.Fatalf("TableGetInt = (%v, %v)", v2, err)
	}
	v3, err := s.TableGet(proxy, BoolValue(true))
	if err != nil || v3.intVal() != 55 {
		t.Fatalf("TableGet = (%v, %v)", v3, err)
	}
}

func TestHostOpsGCAndDebug(t *testing.T) {
	s := NewState()
	defer s.Close()

	// GC controls.
	if !s.GCIsRunning() {
		t.Fatalf("GC should start running")
	}
	s.GCStop()
	if s.GCIsRunning() {
		t.Fatalf("GC should be stopped")
	}
	s.GCRestart()
	if !s.GCIsRunning() {
		t.Fatalf("GC should be running after restart")
	}
	kb, rem := s.GCCount()
	if kb <= 0 || rem < 0 || rem >= 1024 {
		t.Fatalf("GCCount = (%d, %d)", kb, rem)
	}
	prevMode := s.SetGCMode(GCGenerational)
	if s.GCMode() != GCGenerational {
		t.Fatalf("GCMode = %v, want generational", s.GCMode())
	}
	if back := s.SetGCMode(prevMode); back != GCGenerational {
		t.Fatalf("SetGCMode prev = %v", back)
	}
	oldPause := s.SetGCParam(GCPause, 150)
	if s.GCParam(GCPause) != 150 {
		t.Fatalf("GCParam(GCPause) = %d, want 150", s.GCParam(GCPause))
	}
	s.SetGCParam(GCPause, oldPause)
	if err := s.GCCollect(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GCStep(1024); err != nil {
		t.Fatal(err)
	}

	// Debug introspection from inside a Go callback (both hooks off & hooks on).
	var gotInfo DebugInfo
	var gotLocalName string
	var gotLocalVal Value
	var gotWhere string
	var gotArgErr string
	inspect := s.NativeValue(&NativeFunc{
		Name: "inspect",
		Fn: func(s *State, _ []Value) ([]Value, error) {
			if !s.HasStack(nil, 0) || !s.HasStack(nil, 1) {
				return nil, errors.New("missing expected stack levels")
			}
			info, ok, err := s.GetStackInfo(nil, 1, "SlntuL")
			if err != nil || !ok {
				return nil, errors.New("GetStackInfo failed")
			}
			gotInfo = info
			gotLocalName, gotLocalVal, _ = s.GetLocal(nil, 1, 1)
			s.SetLocal(nil, 1, 1, IntValue(999))
			gotWhere = s.Where(1)
			gotArgErr = s.FormatArgError(1, "expected widget")
			return nil, nil
		},
		Collectable: true,
	})
	s.SetGlobal("inspect", inspect)

	fn, err := s.LoadTextChunk([]byte("local function foo(x, ...)\n  inspect()\n  return x\nend\nlocal r = foo(12, 'a', 'b')\nreturn r\n"), "@test_dbg.lua")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(fn)
	if err != nil || len(res) != 1 || res[0].intVal() != 999 {
		t.Fatalf("SetLocal mutation result = (%v, %v)", res, err)
	}
	if gotInfo.Name != "foo" || gotInfo.CurrentLine != 2 || gotInfo.ShortSrc != "test_dbg.lua" || !gotInfo.IsVararg || len(gotInfo.ActiveLines) == 0 {
		t.Fatalf("unexpected DebugInfo: %+v", gotInfo)
	}
	if gotLocalName != "x" || gotLocalVal.intVal() != 12 {
		t.Fatalf("GetLocal = (%q, %v)", gotLocalName, gotLocalVal)
	}
	if gotWhere != "test_dbg.lua:2: " {
		t.Fatalf("Where(1) = %q", gotWhere)
	}
	if !strings.Contains(gotArgErr, "bad argument #1 to 'inspect' (expected widget)") {
		t.Fatalf("FormatArgError = %q", gotArgErr)
	}

	// GetFuncInfo, GetFuncParam, GetUpvalue, SetUpvalue, UpvalueID, UpvalueJoin.
	upFn, err := s.LoadTextChunk([]byte(`
		local a, b = 10, 20
		local function f1(p1, p2) return a + p1 + p2 end
		local function f2() return b end
		return f1, f2
	`), "=upvjoin")
	if err != nil {
		t.Fatal(err)
	}
	uRes, err := s.Call(upFn)
	if err != nil {
		t.Fatal(err)
	}
	f1, f2 := uRes[0], uRes[1]
	if pname, ok := s.GetFuncParam(f1, 2); !ok || pname != "p2" {
		t.Fatalf("GetFuncParam = (%q, %v)", pname, ok)
	}
	finfo, err := s.GetFuncInfo(f1, ">Su")
	if err != nil || finfo.What != "Lua" || finfo.NumParams != 2 || finfo.NumUpvalues != 1 {
		t.Fatalf("GetFuncInfo = (%+v, %v)", finfo, err)
	}
	uname, uval, ok := s.GetUpvalue(f1, 1)
	if !ok || uname != "a" || uval.intVal() != 10 {
		t.Fatalf("GetUpvalue = (%q, %v, %v)", uname, uval, ok)
	}
	id1, ok1 := s.UpvalueID(f1, 1)
	id2, ok2 := s.UpvalueID(f2, 1)
	if !ok1 || !ok2 || id1 == 0 || id1 == id2 {
		t.Fatalf("UpvalueID = (%v,%v) vs (%v,%v)", id1, ok1, id2, ok2)
	}
	if err := s.UpvalueJoin(f1, 1, f2, 1); err != nil {
		t.Fatal(err)
	}
	id1After, _ := s.UpvalueID(f1, 1)
	if id1After != id2 {
		t.Fatalf("UpvalueJoin did not join IDs: %v != %v", id1After, id2)
	}
	if name, ok := s.SetUpvalue(f2, 1, IntValue(50)); !ok || name != "b" {
		t.Fatalf("SetUpvalue = (%q, %v)", name, ok)
	}
	sum, err := s.Call1(f1, IntValue(1), IntValue(2))
	if err != nil || sum.intVal() != 53 {
		t.Fatalf("f1(1,2) after join+set = (%v, %v)", sum, err)
	}

	// HostHook getter round-trip.
	called := 0
	hook := func(s *State, th *Thread, ev HookEvent, line int) error {
		called++
		return nil
	}
	if err := s.SetHostHook(nil, hook, HookMaskCount, 1); err != nil {
		t.Fatal(err)
	}
	gotH, gotM, gotC := s.HostHook(nil)
	if gotH == nil || gotM != HookMaskCount || gotC != 1 {
		t.Fatalf("HostHook = (%v, %v, %d)", gotH != nil, gotM, gotC)
	}
	_ = s.SetHostHook(nil, nil, 0, 0)
}

func TestHostOpsLoadDumpAuxAndThreads(t *testing.T) {
	s := NewState()
	defer s.Close()

	// LoadBytesWithMode + Dump + DumpTo + stripped NoSource check.
	fn, err := s.LoadBytesWithMode([]byte("return 21 * 2"), "=calc", "t")
	if err != nil {
		t.Fatal(err)
	}
	bin, err := s.Dump(fn, true)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := s.DumpTo(fn, &buf, true); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bin, buf.Bytes()) {
		t.Fatalf("Dump vs DumpTo mismatch")
	}
	// Reject binary chunk in text-only mode with ErrSyntax.
	if _, err := s.LoadBytesWithMode(bin, "=bin", "t"); err == nil {
		t.Fatalf("expected error loading binary in 't' mode")
	} else {
		var le *LuaError
		if !errors.As(err, &le) || le.Kind != ErrSyntax {
			t.Fatalf("expected ErrSyntax, got %T %+v", err, err)
		}
	}
	loadedBin, err := s.LoadReaderWithMode(bytes.NewReader(bin), "=bin", "b")
	if err != nil {
		t.Fatal(err)
	}
	rv, err := s.Call1(loadedBin)
	if err != nil || rv.intVal() != 42 {
		t.Fatalf("loaded binary result = (%v, %v)", rv, err)
	}
	// Stripped chunk reports Source="=?" and ShortSrc="?".
	si, err := s.GetFuncInfo(loadedBin, ">S")
	if err != nil || si.Source != "=?" || si.ShortSrc != "?" {
		t.Fatalf("stripped GetFuncInfo = (%+v, %v)", si, err)
	}

	// LoadFileWithMode: ErrFile on missing file, BOM + shebang stripped on valid file.
	if _, err := s.LoadFileWithMode(filepath.Join(t.TempDir(), "nonexistent.lua"), "bt"); err == nil {
		t.Fatalf("expected ErrFile")
	} else {
		var le *LuaError
		if !errors.As(err, &le) || le.Kind != ErrFile {
			t.Fatalf("expected ErrFile, got %T %+v", err, err)
		}
	}
	scriptPath := filepath.Join(t.TempDir(), "shebang.lua")
	scriptData := append([]byte{0xEF, 0xBB, 0xBF}, []byte("#!/usr/bin/env lua\nreturn 77\n")...)
	if err := os.WriteFile(scriptPath, scriptData, 0o600); err != nil {
		t.Fatal(err)
	}
	ffn, err := s.LoadFileWithMode(scriptPath, "t")
	if err != nil {
		t.Fatal(err)
	}
	rv, err = s.Call1(ffn)
	if err != nil || rv.intVal() != 77 {
		t.Fatalf("LoadFileWithMode result = (%v, %v)", rv, err)
	}

	// FileResult, ExecResult, GSub.
	if fr := s.FileResult(nil, ""); len(fr) != 1 || !fr[0].isTrue() {
		t.Fatalf("FileResult(nil) = %v", fr)
	}
	if fr := s.FileResult(&os.PathError{Op: "open", Path: "a.txt", Err: syscall.ENOENT}, "a.txt"); len(fr) != 3 || !fr[0].IsNil() || !strings.Contains(s.FormatValue(fr[1]), "a.txt:") || fr[2].intVal() != int64(syscall.ENOENT) {
		t.Fatalf("FileResult(ENOENT) = %v (%q)", fr, s.FormatValue(fr[1]))
	}
	if er := s.ExecResult(nil); len(er) != 3 || !er[0].isTrue() || s.FormatValue(er[1]) != "exit" || er[2].intVal() != 0 {
		t.Fatalf("ExecResult(nil) = %v", er)
	}
	var _ *exec.ExitError
	gs, err := s.GSub("a%db%dc", "%d", "X")
	if err != nil || s.FormatValue(gs) != "aXbXc" {
		t.Fatalf("GSub literal = (%q, %v)", s.FormatValue(gs), err)
	}

	// NewEmptyThread + CallInThread + ResetThread + reuse.
	co, err := s.NewEmptyThread()
	if err != nil {
		t.Fatal(err)
	}
	if !s.OwnsThread(co) || !s.Owns(ThreadValue(co)) || s.ToPointer(ThreadValue(co)) == 0 {
		t.Fatalf("ownership/ToPointer check failed")
	}
	if !s.CheckStack(co, 64) {
		t.Fatalf("CheckStack failed")
	}
	cr, err := s.CallInThread(co, fn)
	if err != nil || len(cr) != 1 || cr[0].intVal() != 42 {
		t.Fatalf("CallInThread = (%v, %v)", cr, err)
	}
	// Run a yielding coroutine with a <close> variable, then ResetThread and reuse it.
	coFn, err := s.LoadTextChunk([]byte(`
		closed = false
		local x <close> = setmetatable({}, {__close = function() closed = true end})
		coroutine.yield(123)
		return 456
	`), "=co")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetThreadEntry(co, coFn); err != nil {
		t.Fatal(err)
	}
	yres, yielded, err := s.Resume(co)
	if err != nil || !yielded || len(yres) != 1 || yres[0].intVal() != 123 {
		t.Fatalf("Resume = (%v, %v, %v)", yres, yielded, err)
	}
	if err := s.ResetThread(co); err != nil {
		t.Fatal(err)
	}
	if !s.GetGlobal("closed").isTrue() {
		t.Fatalf("ResetThread did not run <close> metamethod")
	}
	if co.Status() != ThreadOK || co.StatusString(s) != "dead" {
		t.Fatalf("ResetThread status = (%v, %q), want (ThreadOK, dead)", co.Status(), co.StatusString(s))
	}
	// Reuse co after ResetThread!
	if err := s.SetThreadEntry(co, fn); err != nil {
		t.Fatal(err)
	}
	r2, y2, err := s.Resume(co)
	if err != nil || y2 || len(r2) != 1 || r2[0].intVal() != 42 {
		t.Fatalf("reused thread Resume = (%v, %v, %v)", r2, y2, err)
	}

	// OpenSelectedLibs on a LibNone state.
	s2 := NewStateWithLibs(LibNone, true)
	defer s2.Close()
	if err := s2.OpenSelectedLibs(LibBase|LibPackageSafe, LibMath|LibString); err != nil {
		t.Fatal(err)
	}
	if !s2.GetGlobal("math").IsNil() {
		t.Fatalf("math should be preloaded only, not in globals")
	}
	reqFn, err := s2.LoadTextChunk([]byte(`local m = require("math"); return m.abs(-9)`), "=sel")
	if err != nil {
		t.Fatal(err)
	}
	mres, err := s2.Call1(reqFn)
	if err != nil || mres.intVal() != 9 {
		t.Fatalf("preloaded math require = (%v, %v)", mres, err)
	}
}
