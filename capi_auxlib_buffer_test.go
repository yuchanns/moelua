package moelua_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yuchanns/moelua"
)

func TestCAPIAuxUserdataChecksAndErrorHelpers(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	type widget struct{ id int }
	mt, created := s.NewMetatable("test.Widget")
	if !created || mt == nil {
		t.Fatalf("NewMetatable failed")
	}

	// SetMetatableByName attaches registered metatable cleanly and fails for unknown names.
	u := s.NewUserdata(new(widget{id: 42}))
	if err := s.SetMetatableByName(u, "test.Widget"); err != nil {
		t.Fatalf("SetMetatableByName failed: %v", err)
	}
	if err := s.SetMetatableByName(u, "test.Unknown"); err == nil {
		t.Fatalf("expected error for unknown metatable name")
	}
	if got, ok := s.TestUserdata[*widget](u, "test.Widget"); !ok || got.id != 42 {
		t.Fatalf("TestUserdata = (%v, %v)", got, ok)
	}

	// Register method table on test.Widget to test CheckUserdata, Where, Errorf, ArgError, TypeError, ArgCheck, ArgExpected.
	methods := s.NewTable(0, 8)
	if err := methods.SetFuncs([]moelua.FuncEntry{
		{Name: "getid", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			w, err := st.CheckUserdata[*widget](args, 1, "test.Widget")
			if err != nil {
				return nil, err
			}
			return []moelua.Value{moelua.Int(int64(w.id))}, nil
		}},
		{Name: "checkargs", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			if _, err := st.CheckAny(args, 1); err != nil {
				return nil, err
			}
			if _, err := st.CheckType(args, 2, moelua.TypeTable); err != nil {
				return nil, err
			}
			sArg, err := st.CheckString(args, 3)
			if err != nil {
				return nil, err
			}
			optS, err := st.OptString(args, 4, "def-str")
			if err != nil {
				return nil, err
			}
			bArg, err := st.CheckBytes(args, 5)
			if err != nil {
				return nil, err
			}
			optB, err := st.OptBytes(args, 6, []byte("def-b"))
			if err != nil {
				return nil, err
			}
			numArg, err := st.CheckNumber(args, 7)
			if err != nil {
				return nil, err
			}
			optN, err := st.OptNumber(args, 8, 9.5)
			if err != nil {
				return nil, err
			}
			intArg, err := st.CheckInt(args, 9)
			if err != nil {
				return nil, err
			}
			optI, err := st.OptInt(args, 10, 77)
			if err != nil {
				return nil, err
			}
			optIdx, err := st.CheckOption(args, 11, "beta", []string{"alpha", "beta", "gamma"})
			if err != nil {
				return nil, err
			}
			return []moelua.Value{
				st.String(sArg),
				st.String(optS),
				st.Bytes(bArg),
				st.Bytes(optB),
				moelua.Float(numArg),
				moelua.Float(optN),
				moelua.Int(intArg),
				moelua.Int(optI),
				moelua.Int(int64(optIdx)),
			}, nil
		}},
		{Name: "where_here", Func: func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			return []moelua.Value{st.String(st.Where(1))}, nil
		}},
		{Name: "arg_check_fail", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			if err := st.ArgCheck(false, 2, "must be positive"); err != nil {
				return nil, err
			}
			return nil, nil
		}},
		{Name: "arg_expected_fail", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			if err := st.ArgExpected(false, 1, "customtype"); err != nil {
				return nil, err
			}
			return nil, nil
		}},
		{Name: "errf_fail", Func: func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			return nil, st.Errorf("failed code=%d", 99)
		}},
		{Name: "placeholder", Func: nil}, // nil Func -> false placeholder
	}); err != nil {
		t.Fatal(err)
	}
	_ = mt.SetString("__index", methods.Value())
	_ = s.SetGlobal("w", u)
	_ = s.SetGlobal("W", methods.Value())

	res, err := s.DoStringNamed("@aux_check.lua", `
		assert(W.placeholder == false)
		assert(w:getid() == 42)

		-- Bad self argument in method call formats properly.
		local ok1, e1 = pcall(W.getid, "not-a-widget")
		assert(not ok1 and tostring(e1):find("test.Widget expected, got string", 1, true), tostring(e1))

		-- All Check* / Opt* defaults and conversions.
		local r1, r2, r3, r4, r5, r6, r7, r8, r9 = W.checkargs(true, {}, "s3", nil, "b5", nil, "2.5", nil, "12", nil, nil)
		assert(r1 == "s3" and r2 == "def-str" and r3 == "b5" and r4 == "def-b")
		assert(r5 == 2.5 and r6 == 9.5 and r7 == 12 and r8 == 77 and r9 == 1)

		local _, _, _, _, _, _, _, _, rOpt = W.checkargs(1, {}, "s", "x", "b", "y", 1, 2, 3, 4, "gamma")
		assert(rOpt == 2)

		-- Invalid option reports bad option.
		local okOpt, eOpt = pcall(W.checkargs, 1, {}, "s", "x", "b", "y", 1, 2, 3, 4, "delta")
		assert(not okOpt and tostring(eOpt):find("invalid option 'delta'", 1, true), tostring(eOpt))

		-- Missing arg fails CheckAny.
		local okAny, eAny = pcall(W.checkargs)
		assert(not okAny and tostring(eAny):find("value expected", 1, true), tostring(eAny))

		-- Wrong type fails CheckType.
		local okTyp, eTyp = pcall(W.checkargs, 1, 123)
		assert(not okTyp and tostring(eTyp):find("table expected, got number", 1, true), tostring(eTyp))

		-- Where includes filename and line number.
		local loc = W.where_here()
		assert(loc:find("aux_check.lua:", 1, true), loc)

		-- ArgCheck, ArgExpected, Errorf.
		local okAC, eAC = pcall(W.arg_check_fail, 1, -5)
		assert(not okAC and tostring(eAC):find("bad argument #2", 1, true) and tostring(eAC):find("must be positive", 1, true), tostring(eAC))

		local okAE, eAE = pcall(W.arg_expected_fail, 123)
		assert(not okAE and tostring(eAE):find("customtype expected, got number", 1, true), tostring(eAE))

		local okEF, eEF = pcall(W.errf_fail)
		assert(not okEF and tostring(eEF):find("failed code=99", 1, true), tostring(eEF))

		return "aux-ok"
	`)
	if err != nil {
		t.Fatalf("aux checks script failed: %v", err)
	}
	if len(res) != 1 || s.FormatValue(res[0]) != "aux-ok" {
		t.Fatalf("unexpected result: %v", res)
	}
}

func TestCAPIAuxToStringMetaLenIntGSubResultsRefLibSubTable(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// ToStringMeta & LenInt.
	res, err := s.DoString(`
		local t1 = setmetatable({}, {
			__tostring = function() return "pretty-obj" end,
			__len = function() return 123 end,
		})
		local t2 = setmetatable({}, {
			__name = "CustomNamed",
			__len = function() return "not-an-int" end,
		})
		return t1, t2
	`)
	if err != nil {
		t.Fatal(err)
	}
	if str, err := s.ToStringMeta(res[0]); err != nil || str != "pretty-obj" {
		t.Fatalf("ToStringMeta(t1) = (%q, %v)", str, err)
	}
	if str, err := s.ToStringMeta(res[1]); err != nil || !strings.HasPrefix(str, "CustomNamed: 0x") {
		t.Fatalf("ToStringMeta(t2) = (%q, %v)", str, err)
	}
	if n, err := s.LenInt(res[0]); err != nil || n != 123 {
		t.Fatalf("LenInt(t1) = (%d, %v), want 123", n, err)
	}
	if _, err := s.LenInt(res[1]); err == nil {
		t.Fatalf("LenInt on non-integer __len must return error")
	}

	// GSub.
	gs, err := s.GSub("foo-bar-foo", "foo", "baz")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ToString(gs); got != "baz-bar-baz" {
		t.Fatalf("GSub = %q, want baz-bar-baz", got)
	}

	// FileHandleMetatable, FileResult, ExecResult.
	if moelua.FileHandleMetatable != "FILE*" {
		t.Fatalf("FileHandleMetatable = %q", moelua.FileHandleMetatable)
	}
	if frOK, err := s.FileResult(nil, ""); err != nil || len(frOK) != 1 || !frOK[0].IsTrue() {
		t.Fatalf("FileResult(nil) = (%v, %v)", frOK, err)
	}
	if frErr, err := s.FileResult(os.ErrNotExist, "missing.txt"); err != nil || len(frErr) < 2 || !frErr[0].IsNil() || !strings.Contains(s.FormatValue(frErr[1]), "missing.txt") {
		t.Fatalf("FileResult(err) = (%v, %v)", frErr, err)
	}
	if erOK, err := s.ExecResult(nil); err != nil || len(erOK) != 3 || !erOK[0].IsTrue() || s.FormatValue(erOK[1]) != "exit" || erOK[2].Int() != 0 {
		t.Fatalf("ExecResult(nil) = (%v, %v)", erOK, err)
	}
	if erFail, err := s.ExecResult(errors.New("exit failure")); err != nil || len(erFail) < 2 || !erFail[0].IsNil() {
		t.Fatalf("ExecResult(err) = (%v, %v)", erFail, err)
	}

	// Table.Ref / MustRef / Unref (both plain table and Registry).
	if moelua.NoRef != -2 || moelua.RefNil != -1 {
		t.Fatalf("NoRef=%d RefNil=%d", moelua.NoRef, moelua.RefNil)
	}
	for _, tbl := range []*moelua.Table{s.NewTable(0, 0), s.Registry()} {
		if rNil, err := tbl.Ref(moelua.Nil()); err != nil || rNil != moelua.RefNil {
			t.Fatalf("Ref(nil) = (%d, %v), want RefNil", rNil, err)
		}
		r1 := tbl.MustRef(s.String("one"))
		r2 := tbl.MustRef(s.String("two"))
		r3 := tbl.MustRef(s.String("three"))
		if r1 <= 0 || r2 <= 0 || r3 <= 0 || r1 == r2 || r2 == r3 {
			t.Fatalf("invalid refs: %d %d %d", r1, r2, r3)
		}
		if s.FormatValue(tbl.GetInt(int64(r2))) != "two" {
			t.Fatalf("GetInt(r2) = %v", tbl.GetInt(int64(r2)))
		}
		// Unref r2 and verify freelist reuses r2 on next Ref!
		tbl.Unref(r2)
		tbl.Unref(moelua.RefNil) // safe no-op
		tbl.Unref(moelua.NoRef)  // safe no-op
		rReused := tbl.MustRef(s.String("reused"))
		if rReused != r2 {
			t.Fatalf("expected freelist to reuse ref %d, got %d", r2, rReused)
		}
		if s.FormatValue(tbl.GetInt(int64(rReused))) != "reused" {
			t.Fatalf("reused slot value mismatch")
		}
		tbl.Unref(r1)
		tbl.Unref(rReused)
		tbl.Unref(r3)
	}

	// NewLibTable, NewLib, MustSetFuncs with shared upvalues, and GetSubTable.
	entries := []moelua.FuncEntry{
		{Name: "add_base", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			return []moelua.Value{moelua.Int(st.ClosureUpvalue(1).Int() + args[0].Int())}, nil
		}},
		{Name: "version", Func: nil},
	}
	libTbl, err := s.NewLib(entries, moelua.Int(100))
	if err != nil {
		t.Fatalf("NewLib failed: %v", err)
	}
	if err := s.SetGlobal("mylib", libTbl.Value()); err != nil {
		t.Fatal(err)
	}
	emptyLib, err := s.NewLibTable(entries)
	if err != nil || emptyLib == nil {
		t.Fatalf("NewLibTable failed: %v", err)
	}
	emptyLib.MustSetFuncs(entries, moelua.Int(200))
	_ = s.SetGlobal("mylib2", emptyLib.Value())

	sub1, existed1, err := libTbl.GetSubTable("nested")
	if err != nil || existed1 || sub1 == nil {
		t.Fatalf("GetSubTable first = (%v, %v, %v)", sub1, existed1, err)
	}
	_ = sub1.SetString("flag", moelua.Bool(true))
	sub2, existed2, err := libTbl.GetSubTable("nested")
	if err != nil || !existed2 || !sub2.GetString("flag").IsTrue() {
		t.Fatalf("GetSubTable second = (%v, %v, %v)", sub2, existed2, err)
	}

	out, err := s.DoString(`return mylib.add_base(5), mylib.version == false, mylib2.add_base(5), mylib.nested.flag`)
	if err != nil {
		t.Fatal(err)
	}
	if out[0].Int() != 105 || !out[1].IsTrue() || out[2].Int() != 205 || !out[3].IsTrue() {
		t.Fatalf("NewLib / GetSubTable mismatch: %v", out)
	}
}

func TestCAPILoadDumpModesAndOpenSelectedLibs(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// LoadString / LoadStringNamed / LoadBytes / LoadReader / LoadFile + Dump / DumpTo.
	fn, err := s.LoadStringNamed("=calc_chunk", `local a, b = ...; return a * b + 1`, moelua.LoadModeText)
	if err != nil {
		t.Fatalf("LoadStringNamed(text) failed: %v", err)
	}
	if out, err := s.Call1(fn, moelua.Int(6), moelua.Int(7)); err != nil || out.Int() != 43 {
		t.Fatalf("Call1 loaded text = (%v, %v)", out, err)
	}

	// Reject text chunk when mode is LoadModeBinary.
	if _, err := s.LoadStringNamed("=bad", `return 1`, moelua.LoadModeBinary); !moelua.IsSyntaxError(err) {
		t.Fatalf("expected syntax error loading text with LoadModeBinary, got %v", err)
	}

	// Dump & DumpTo (both unstripped and stripped) + round-trip via LoadBytes / LoadReader / LoadFile.
	bin, err := s.Dump(fn, false)
	if err != nil || len(bin) == 0 {
		t.Fatalf("Dump(false) failed: len=%d err=%v", len(bin), err)
	}
	var strippedBuf bytes.Buffer
	if err := s.DumpTo(fn, &strippedBuf, true); err != nil || strippedBuf.Len() == 0 {
		t.Fatalf("DumpTo(true) failed: len=%d err=%v", strippedBuf.Len(), err)
	}
	if strippedBuf.Len() >= len(bin) {
		t.Fatalf("expected stripped dump (%d) < unstripped dump (%d)", strippedBuf.Len(), len(bin))
	}

	// Reject binary chunk when mode is LoadModeText.
	if _, err := s.LoadBytes("=bin_as_text", bin, moelua.LoadModeText); !moelua.IsSyntaxError(err) {
		t.Fatalf("expected syntax error loading binary with LoadModeText, got %v", err)
	}

	fnBin, err := s.LoadBytes("=bin_ok", bin, moelua.LoadModeBinary)
	if err != nil {
		t.Fatalf("LoadBytes(binary) failed: %v", err)
	}
	if out, err := s.Call1(fnBin, moelua.Int(5), moelua.Int(8)); err != nil || out.Int() != 41 {
		t.Fatalf("Call1 LoadBytes(binary) = (%v, %v)", out, err)
	}

	fnRdr, err := s.LoadReader("=rdr_ok", bytes.NewReader(strippedBuf.Bytes()), moelua.LoadModeAny)
	if err != nil {
		t.Fatalf("LoadReader(stripped binary) failed: %v", err)
	}
	if out, err := s.Call1(fnRdr, moelua.Int(3), moelua.Int(4)); err != nil || out.Int() != 13 {
		t.Fatalf("Call1 LoadReader = (%v, %v)", out, err)
	}

	dir := t.TempDir()
	luaFile := filepath.Join(dir, "sample.lua")
	if err := os.WriteFile(luaFile, []byte("return 99\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fnFile, err := s.LoadFile(luaFile, moelua.LoadModeText)
	if err != nil {
		t.Fatalf("LoadFile failed: %v", err)
	}
	if out, err := s.Call1(fnFile); err != nil || out.Int() != 99 {
		t.Fatalf("Call1 LoadFile = (%v, %v)", out, err)
	}
	if _, err := s.LoadFile(filepath.Join(dir, "nope.lua")); moelua.ErrorKindOf(err) != moelua.ErrFile {
		t.Fatalf("LoadFile missing expected ErrFile, got kind=%v err=%v", moelua.ErrorKindOf(err), err)
	}

	// OpenSelectedLibs(load, preload).
	sSel := moelua.New(moelua.WithLibs(moelua.LibNone))
	defer sSel.Close()
	if err := sSel.OpenSelectedLibs(moelua.LibBase|moelua.LibPackageSafe|moelua.LibMath, moelua.LibMath|moelua.LibTable|moelua.LibUTF8); err != nil {
		t.Fatalf("OpenSelectedLibs failed: %v", err)
	}
	selOut, err := sSel.DoString(`
		assert(math ~= nil and package.preload.math == nil)
		assert(table == nil and package.preload.table ~= nil)
		assert(utf8 == nil and package.preload.utf8 ~= nil)
		assert(os == nil and package.preload.os == nil)
		local tbl = require("table")
		return tbl.concat({"ok", "sel"}, "-")
	`)
	if err != nil || sSel.FormatValue(selOut[0]) != "ok-sel" {
		t.Fatalf("OpenSelectedLibs check failed: out=%v err=%v", selOut, err)
	}
}

func TestCAPIBufferStreamingZeroCopyAndMemoryLimit(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// Buffer satisfies io.Writer, io.ByteWriter, io.StringWriter.
	buf := s.NewBuffer()
	var _ io.Writer = buf
	var _ io.ByteWriter = buf
	var _ io.StringWriter = buf

	// Short result (<= 40 bytes) using Write / WriteByte / WriteString / Add* / PrepSize / CommitSize / Sub / AddValue / AddGSub.
	if err := buf.AddString("hello "); err != nil {
		t.Fatal(err)
	}
	if _, err := buf.WriteString("world"); err != nil {
		t.Fatal(err)
	}
	if err := buf.WriteByte('!'); err != nil {
		t.Fatal(err)
	}
	buf.Sub(1) // trim '!'
	if err := buf.AddByte('?'); err != nil {
		t.Fatal(err)
	}
	p, err := buf.PrepSize(4)
	if err != nil {
		t.Fatal(err)
	}
	copy(p, "1234")
	buf.CommitSize(3) // commit only "123"
	if buf.Len() != len("hello world?123") || string(buf.Bytes()) != "hello world?123" {
		t.Fatalf("Buffer mid state = %q (len=%d)", buf.Bytes(), buf.Len())
	}
	shortVal, err := buf.TryResult()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ToString(shortVal); got != "hello world?123" {
		t.Fatalf("short Buffer.TryResult = %q", got)
	}

	// AddValue with __tostring + AddGSub + long zero-copy external string result (> 40 bytes).
	objRes, err := s.DoString(`return setmetatable({}, { __tostring = function() return "[OBJ]" end })`)
	if err != nil {
		t.Fatal(err)
	}
	longBuf, err := s.TryNewBufferSize(128)
	if err != nil {
		t.Fatal(err)
	}
	if err := longBuf.AddValue(objRes[0]); err != nil {
		t.Fatal(err)
	}
	if err := longBuf.AddGSub("-a-b-a-", "a", "Z"); err != nil {
		t.Fatal(err)
	}
	if _, err := longBuf.Write([]byte(strings.Repeat("0123456789", 8))); err != nil {
		t.Fatal(err)
	}
	wantLong := "[OBJ]-Z-b-Z-" + strings.Repeat("0123456789", 8)
	longVal := longBuf.Result()
	if got, ok := s.ToString(longVal); !ok || got != wantLong {
		t.Fatalf("long Buffer.Result mismatch: ok=%v len=%d wantLen=%d", ok, len(got), len(wantLong))
	}

	// NewBufferSize convenience constructor.
	bConv := s.NewBufferSize(16)
	_ = bConv.AddBytes([]byte("abc"))
	if got, _ := s.ToString(bConv.Result()); got != "abc" {
		t.Fatalf("NewBufferSize result = %q", got)
	}

	// Memory limit enforcement during Buffer growth.
	sMem := moelua.New(moelua.WithMemoryLimit(8192))
	defer sMem.Close()
	if _, err := sMem.TryNewBufferSize(65536); !moelua.IsMemoryError(err) {
		t.Fatalf("expected ErrMem from TryNewBufferSize(64KiB), got %v", err)
	}
	bSmall := sMem.NewBuffer()
	if err := bSmall.AddString(strings.Repeat("x", 32768)); !moelua.IsMemoryError(err) {
		t.Fatalf("expected ErrMem from Buffer.AddString(32KiB), got %v", err)
	}
}
