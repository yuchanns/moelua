package moelua_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yuchanns/moelua"
)

func TestCAPIAuxCheckOptAndErrors(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	if err := s.RegisterFunc("check_all", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		anyV, err := st.CheckAny(args, 1)
		if err != nil {
			return nil, err
		}
		_, err = st.CheckType(args, 2, moelua.TypeTable)
		if err != nil {
			return nil, err
		}
		num, err := st.CheckNumber(args, 3)
		if err != nil {
			return nil, err
		}
		optNum, err := st.OptNumber(args, 4, 9.5)
		if err != nil {
			return nil, err
		}
		iv, err := st.CheckInt(args, 5)
		if err != nil {
			return nil, err
		}
		optInt, err := st.OptInt(args, 6, -7)
		if err != nil {
			return nil, err
		}
		str, err := st.CheckString(args, 7)
		if err != nil {
			return nil, err
		}
		optStr, err := st.OptString(args, 8, "def")
		if err != nil {
			return nil, err
		}
		bs, err := st.CheckBytes(args, 9)
		if err != nil {
			return nil, err
		}
		optBs, err := st.OptBytes(args, 10, []byte("B"))
		if err != nil {
			return nil, err
		}
		optIdx, err := st.CheckOption(args, 11, "mid", []string{"low", "mid", "high"})
		if err != nil {
			return nil, err
		}
		if err := st.ArgCheck(iv > 0, 5, "must be positive"); err != nil {
			return nil, err
		}
		if err := st.ArgExpected(anyV.IsBool(), 1, anyV, "boolean"); err != nil {
			return nil, err
		}
		outStr, err := st.PushFString("%f|%f|%I|%I|%s|%s|%s|%s|%d",
			num, optNum, iv, optInt, str, optStr, string(bs), string(optBs), optIdx)
		if err != nil {
			return nil, err
		}
		return []moelua.Value{outStr}, nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.RegisterFunc("check_opt_req", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		idx, err := st.CheckOption(args, 1, "", []string{"r", "w", "a"})
		if err != nil {
			return nil, err
		}
		return []moelua.Value{moelua.Int(int64(idx))}, nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.RegisterFunc("type_err_probe", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return nil, st.TypeError(1, args[0], "Widget")
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.RegisterFunc("errorf_probe", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		return nil, st.Errorf("bad code %d (%s)", 404, "missing")
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.SetGlobal("lud", moelua.LightUserdata(0x42)); err != nil {
		t.Fatal(err)
	}

	if _, err := s.DoString(`
		-- All checks and defaults pass.
		local r = check_all(true, {}, "2.5", nil, "10", nil, 123, nil, "xy", nil, nil)
		assert(r == "2.5|9.5|10|-7|123|def|xy|B|1", r)

		-- Explicit optional values override defaults.
		local r2 = check_all(false, {}, 1.25, 3.5, 4, 8, "s", "o", "ab", "cd", "high")
		assert(r2 == "1.25|3.5|4|8|s|o|ab|cd|2", r2)

		-- CheckAny missing arg.
		local ok, err = pcall(check_all)
		assert(not ok and tostring(err):find("bad argument #1") and tostring(err):find("value expected"), tostring(err))

		-- CheckType mismatch.
		ok, err = pcall(check_all, true, 123)
		assert(not ok and tostring(err):find("table expected, got number"), tostring(err))

		-- ArgCheck failure.
		ok, err = pcall(check_all, true, {}, 1, nil, -1, nil, "s", nil, "b", nil, "low")
		assert(not ok and tostring(err):find("must be positive"), tostring(err))

		-- ArgExpected failure.
		ok, err = pcall(check_all, 99, {}, 1, nil, 1, nil, "s", nil, "b", nil, "low")
		assert(not ok and tostring(err):find("boolean expected, got number"), tostring(err))

		-- CheckOption invalid option & required option.
		assert(check_opt_req("w") == 1)
		ok, err = pcall(check_opt_req, "z")
		assert(not ok and tostring(err):find("invalid option 'z'"), tostring(err))
		ok, err = pcall(check_opt_req)
		assert(not ok and tostring(err):find("string expected, got no value"), tostring(err))

		-- TypeError honors __name, "light userdata", and primitive type names.
		local named = setmetatable({}, { __name = "CustomThing" })
		ok, err = pcall(type_err_probe, named)
		assert(not ok and tostring(err):find("Widget expected, got CustomThing"), tostring(err))
		ok, err = pcall(type_err_probe, lud)
		assert(not ok and tostring(err):find("Widget expected, got light userdata"), tostring(err))

		-- Errorf prepends source:line: location.
		ok, err = pcall(errorf_probe)
		assert(not ok and tostring(err):find("bad code 404 %(missing%)"), tostring(err))
	`, "=aux_test.lua"); err != nil {
		t.Fatalf("auxlib checks failed: %v", err)
	}
}

func TestCAPIFileResultExecResultGSubLoadDumpOpenSelected(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// FileResult: nil -> [true]; error -> [nil, msg, errno].
	okFile := s.FileResult(nil, "f.txt")
	if len(okFile) != 1 || !okFile[0].ToBool() {
		t.Fatalf("FileResult(nil) = %v, want [true]", okFile)
	}
	_, openErr := os.Open(filepath.Join(t.TempDir(), "does-not-exist.txt"))
	errFile := s.FileResult(openErr, "does-not-exist.txt")
	if len(errFile) != 3 || !errFile[0].IsNil() || !errFile[1].IsString() || !errFile[2].IsInt() {
		t.Fatalf("FileResult(err) = %v, want [nil, string, int]", errFile)
	}
	if msg, _ := s.ToString(errFile[1]); !strings.Contains(msg, "does-not-exist.txt") {
		t.Fatalf("FileResult message missing filename: %q", msg)
	}

	// ExecResult: nil -> [true, "exit", 0]; ExitError -> [nil, "exit", code].
	okExec := s.ExecResult(nil)
	if len(okExec) != 3 || !okExec[0].ToBool() {
		t.Fatalf("ExecResult(nil) = %v", okExec)
	}
	if kind, _ := s.ToString(okExec[1]); kind != "exit" {
		t.Fatalf("ExecResult(nil)[1] = %q, want exit", kind)
	}
	if code, _ := okExec[2].Int(); code != 0 {
		t.Fatalf("ExecResult(nil)[2] = %d, want 0", code)
	}
	exitErr := exec.Command("sh", "-c", "exit 7").Run()
	if exitErr != nil {
		badExec := s.ExecResult(exitErr)
		if len(badExec) != 3 || !badExec[0].IsNil() {
			t.Fatalf("ExecResult(exit 7) = %v", badExec)
		}
		if kind, _ := s.ToString(badExec[1]); kind != "exit" {
			t.Fatalf("ExecResult(exit 7)[1] = %q", kind)
		}
		if code, _ := badExec[2].Int(); code != 7 {
			t.Fatalf("ExecResult(exit 7)[2] = %d, want 7", code)
		}
	}

	// GSub literal replacement.
	gs, err := s.GSub("a.b.c.d", ".", "::")
	if err != nil {
		t.Fatalf("GSub: %v", err)
	}
	if got, _ := s.ToString(gs); got != "a::b::c::d" {
		t.Fatalf("GSub = %q, want a::b::c::d", got)
	}

	// FileHandleMetatable matches LUA_FILEHANDLE ("FILE*") and resolves standard io metatable.
	if moelua.FileHandleMetatable != "FILE*" {
		t.Fatalf("FileHandleMetatable = %q, want FILE*", moelua.FileHandleMetatable)
	}
	if fhMT, ok := s.GetMetatableByName(moelua.FileHandleMetatable); !ok || fhMT.IsZero() {
		t.Fatalf("GetMetatableByName(FileHandleMetatable) failed")
	}

	// LoadString / LoadBytes / LoadReader / LoadFile + Dump / DumpTo + modes (omitted default / LoadMode*) + ErrSyntax / ErrFile.
	fnDefault, err := s.LoadString("=default.lua", "return 20 + 22")
	if err != nil {
		t.Fatalf("LoadString(default): %v", err)
	}
	if out, err := s.Call1(fnDefault); err != nil {
		t.Fatal(err)
	} else if n, _ := out.Int(); n != 42 {
		t.Fatalf("LoadString(default) result = %d, want 42", n)
	}
	fn, err := s.LoadString("=calc.lua", "return 6 * 7", moelua.LoadModeText)
	if err != nil {
		t.Fatalf("LoadString(t): %v", err)
	}
	if out, err := s.Call1(fn); err != nil {
		t.Fatal(err)
	} else if n, _ := out.Int(); n != 42 {
		t.Fatalf("LoadString result = %d, want 42", n)
	}
	// Text rejected under LoadModeBinary.
	if _, err := s.LoadString("=text", "return 1", moelua.LoadModeBinary); err == nil {
		t.Fatalf("LoadString text with LoadModeBinary should fail")
	}
	// Syntax error classifies as ErrSyntax.
	if _, err := s.LoadString("=bad.lua", "local = ???", moelua.LoadModeText); err == nil {
		t.Fatalf("expected syntax error")
	} else if le, ok := errors.AsType[*moelua.LuaError](err); !ok || le.Kind != moelua.ErrSyntax {
		t.Fatalf("syntax error = %#v, want *LuaError(ErrSyntax)", err)
	}

	// Dump + DumpTo + LoadBytes / LoadReader mode checks.
	dumped, err := s.Dump(fn, false)
	if err != nil {
		t.Fatalf("Dump: %v", err)
	}
	var dumpBuf bytes.Buffer
	if err := s.DumpTo(fn, &dumpBuf, false); err != nil {
		t.Fatalf("DumpTo: %v", err)
	}
	if !bytes.Equal(dumped, dumpBuf.Bytes()) {
		t.Fatalf("Dump and DumpTo bytes differ")
	}
	// Binary rejected under LoadModeText, accepted under default and LoadModeBinary.
	if _, err := s.LoadBytes("=bin", dumped, moelua.LoadModeText); err == nil {
		t.Fatalf("LoadBytes binary with LoadModeText should fail")
	}
	if fnBinDef, err := s.LoadBytes("=bin", dumped); err != nil {
		t.Fatalf("LoadBytes(default): %v", err)
	} else if out, err := s.Call1(fnBinDef); err != nil {
		t.Fatal(err)
	} else if n, _ := out.Int(); n != 42 {
		t.Fatalf("LoadBytes(default) result = %d, want 42", n)
	}
	fnBin, err := s.LoadReader("=bin", bytes.NewReader(dumped), moelua.LoadModeBinary)
	if err != nil {
		t.Fatalf("LoadReader(b): %v", err)
	}
	if out, err := s.Call1(fnBin); err != nil {
		t.Fatal(err)
	} else if n, _ := out.Int(); n != 42 {
		t.Fatalf("LoadReader(b) result = %d, want 42", n)
	}

	// LoadFile strips UTF-8 BOM + shebang and classifies missing file as ErrFile.
	dir := t.TempDir()
	fpath := filepath.Join(dir, "bom.lua")
	if err := os.WriteFile(fpath, []byte("\xEF\xBB\xBF#!/usr/bin/env lua\nreturn 99\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fnFile, err := s.LoadFile(fpath, moelua.LoadModeText)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if out, err := s.Call1(fnFile); err != nil {
		t.Fatal(err)
	} else if n, _ := out.Int(); n != 99 {
		t.Fatalf("LoadFile result = %d, want 99", n)
	}
	if _, err := s.LoadFile(filepath.Join(dir, "missing.lua"), moelua.LoadModeAny); err == nil {
		t.Fatalf("expected ErrFile for missing file")
	} else if le, ok := errors.AsType[*moelua.LuaError](err); !ok || le.Kind != moelua.ErrFile {
		t.Fatalf("missing file error = %#v, want *LuaError(ErrFile)", err)
	}

	// OpenSelectedLibs opens loadMask immediately and preloads preloadMask lazily.
	sSel := moelua.New(moelua.WithLibs(moelua.LibNone))
	defer sSel.Close()
	if err := sSel.OpenSelectedLibs(moelua.LibBase|moelua.LibPackageSafe, moelua.LibMath|moelua.LibUTF8); err != nil {
		t.Fatalf("OpenSelectedLibs: %v", err)
	}
	if _, err := sSel.DoString(`
		assert(math == nil and utf8 == nil)
		local m = require("math")
		local u = require("utf8")
		assert(m.floor(4.9) == 4 and u.len("你好") == 2)
	`); err != nil {
		t.Fatalf("OpenSelectedLibs script failed: %v", err)
	}
}

func TestCAPIBufferInlineGrowthAccountingAndOOM(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// 1. Inline path (<= 512 bytes): WriteByte, Write, WriteString, WriteValue, WriteGSub, Reserve+Commit, Result.
	b, err := s.NewBuffer()
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	if err := b.WriteByte('['); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write([]byte("raw-")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.WriteString("str-"); err != nil {
		t.Fatal(err)
	}
	metaRes, err := s.DoString(`return setmetatable({}, { __tostring = function() return "META" end })`)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.WriteValue(metaRes[0]); err != nil {
		t.Fatal(err)
	}
	if err := b.WriteGSub("-x.y.z-", ".", "_"); err != nil {
		t.Fatal(err)
	}
	slot, err := b.Reserve(4)
	if err != nil {
		t.Fatal(err)
	}
	copy(slot, "TAIL")
	b.Commit(4)
	if err := b.WriteByte(']'); err != nil {
		t.Fatal(err)
	}
	wantInline := "[raw-str-META-x_y_z-TAIL]"
	if b.Len() != len(wantInline) || string(b.Bytes()) != wantInline {
		t.Fatalf("Buffer before Result = (%d, %q), want (%d, %q)", b.Len(), string(b.Bytes()), len(wantInline), wantInline)
	}
	val, err := b.Result()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ToString(val); got != wantInline {
		t.Fatalf("Buffer.Result = %q, want %q", got, wantInline)
	}
	if b.Len() != 0 {
		t.Fatalf("Buffer.Len after Result = %d, want 0", b.Len())
	}

	// 2. Dynamic growth (> 512 bytes) with Reserve + ResultSize, checking memory accounting transfers cleanly.
	s.CollectGarbage()
	baseUsage := s.MemoryUsage()

	bBig, err := s.NewBuffer(2048)
	if err != nil {
		t.Fatal(err)
	}
	if s.MemoryUsage() <= baseUsage {
		t.Fatalf("dynamic Buffer did not charge State.MemoryUsage: before=%d after=%d", baseUsage, s.MemoryUsage())
	}
	resSlice, err := bBig.Reserve(1500)
	if err != nil {
		t.Fatal(err)
	}
	for i := range resSlice {
		resSlice[i] = 'Z'
	}
	bigVal, err := bBig.ResultSize(1500)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := s.ToString(bigVal); !ok || len(got) != 1500 || got[0] != 'Z' || got[1499] != 'Z' {
		t.Fatalf("Buffer.ResultSize mismatch: ok=%v len=%d", ok, len(got))
	}
	// Let bigVal be collected and confirm zero memory accounting leak!
	bigVal = moelua.Nil()
	_ = bigVal
	if err := s.CollectGarbage(); err != nil {
		t.Fatal(err)
	}
	if after := s.MemoryUsage(); after > baseUsage+256 {
		t.Fatalf("Buffer precharged memory leaked after GC: base=%d after=%d", baseUsage, after)
	}

	// 3. Buffer.Close releases dynamic charge without producing a Lua string (and is idempotent).
	bDrop, err := s.NewBuffer(4096)
	if err != nil {
		t.Fatal(err)
	}
	if s.MemoryUsage() < baseUsage+4096 {
		t.Fatalf("expected >=4096 bytes charged for bDrop")
	}
	bDrop.Close()
	bDrop.Close()
	if after := s.MemoryUsage(); after > baseUsage+256 {
		t.Fatalf("Buffer.Close did not release charged bytes: base=%d after=%d", baseUsage, after)
	}

	// 4. Dynamic buffer short final result (<= 40 bytes) after growing releases precharge with zero leak.
	bShortAfterGrow, err := s.NewBuffer(2048)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = bShortAfterGrow.WriteString("tiny")
	tinyVal, err := bShortAfterGrow.Result()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ToString(tinyVal); got != "tiny" {
		t.Fatalf("short Result after grow = %q", got)
	}
	if err := s.CollectGarbage(); err != nil {
		t.Fatal(err)
	}
	if after := s.MemoryUsage(); after > baseUsage+256 {
		t.Fatalf("short Result after grow leaked precharge: base=%d after=%d", baseUsage, after)
	}

	// 5. OOM enforcement on Buffer growth under WithMemoryLimit.
	sLim := moelua.New(moelua.WithMemoryLimit(128 << 10))
	defer sLim.Close()
	if _, err := sLim.NewBuffer(1 << 20); err == nil || !strings.Contains(err.Error(), "not enough memory") {
		t.Fatalf("NewBuffer(1MiB) under 128KiB limit = %v, want OOM", err)
	}
	bLim, err := sLim.NewBuffer()
	if err != nil {
		t.Fatal(err)
	}
	defer bLim.Close()
	if _, err := bLim.Reserve(1 << 20); err == nil || !strings.Contains(err.Error(), "not enough memory") {
		t.Fatalf("Buffer.Reserve(1MiB) under 128KiB limit = %v, want OOM", err)
	}
}
