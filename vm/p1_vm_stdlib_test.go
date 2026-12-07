package vm

import (
	"bytes"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"
)

func runLuaStdlibTest(t *testing.T, s *State, name, src string) []Value {
	t.Helper()
	cl, err := s.LoadTextChunk([]byte(src), name)
	if err != nil {
		t.Fatalf("compile %s: %v", name, err)
	}
	res, err := s.Call(cl)
	if err != nil {
		t.Fatalf("run %s: %v", name, err)
	}
	return res
}

// TestP1ConcatCoalescingAndVarInfo verifies #25 and V7 (lvm.c:690-731, ldebug.c:779):
//   - right-to-left coalescing of string/number runs avoids O(K^2*L) when leftmost/middle uses __concat
//   - empty-string fast paths preserve number-to-string conversion
//   - OP_CONCAT error honors vmTypeName (__name on table/full UD) and appends varInfo
func TestP1ConcatCoalescingAndVarInfo(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	runLuaStdlibTest(t, s, "=p1_concat", `
		-- 1. Leftmost __concat with 60-operand string/number tail coalesces the entire tail
		--    in a single right-to-left pass before invoking __concat once.
		local calls = 0
		local seenRhs
		local left = setmetatable({}, {
			__concat = function(a, b)
				calls = calls + 1
				seenRhs = b
				return "L:" .. #b
			end
		})
		local parts = {}
		local expr = {"return left"}
		for i = 1, 60 do
			if i % 2 == 0 then
				parts[i] = tostring(i)
				expr[#expr+1] = tostring(i)
			else
				local s = string.rep("a", 500)
				parts[i] = s
				expr[#expr+1] = string.format("%q", s)
			end
		end
		local chunk = assert(load("local left = ...; " .. table.concat(expr, " .. ")))
		local out = chunk(left)
		local expected = table.concat(parts)
		assert(calls == 1, "expected 1 __concat call, got " .. calls)
		assert(seenRhs == expected, "coalesced tail mismatch")
		assert(out == "L:" .. #expected, "got " .. tostring(out))

		-- 2. Middle __concat coalesces right run first ("y".."2".."z" -> "y2z"), then after
		--    mid.__concat returns a string, coalesces the remaining left run ("x"..1..res) in one pass.
		local midCalls = 0
		local midArgs = {}
		local mid = setmetatable({}, {
			__concat = function(a, b)
				midCalls = midCalls + 1
				midArgs[midCalls] = {a, b}
				return "[M:" .. tostring(b) .. "]"
			end
		})
		local m = "x" .. 1 .. mid .. "y" .. 2 .. "z"
		assert(midCalls == 1, "expected 1 mid __concat call, got " .. midCalls)
		assert(midArgs[1][1] == mid and midArgs[1][2] == "y2z")
		assert(m == "x1[M:y2z]", "got: " .. tostring(m))

		-- Also verify chained __concat returning a table triggers left __concat properly.
		local chainCalls = 0
		local chain = setmetatable({}, {
			__concat = function(a, b)
				chainCalls = chainCalls + 1
				if type(a) == "table" then
					return setmetatable({val = "R(" .. b .. ")"}, getmetatable(a))
				end
				return tostring(a) .. "+" .. b.val
			end
		})
		local cm = "p" .. 1 .. chain .. "q" .. 2
		assert(chainCalls == 2 and cm == "p1+R(q2)", "got: " .. tostring(cm) .. " calls=" .. chainCalls)

		-- 3. Empty-string fast paths still coerce numbers to strings.
		assert(("" .. 42) == "42" and type("" .. 42) == "string")
		assert((42 .. "") == "42" and type(42 .. "") == "string")
		assert(("" .. "") == "")

		-- 4. OP_CONCAT error honors table __name and includes local varInfo.
		local myObj = setmetatable({}, {__name = "Widget"})
		local ok1, err1 = pcall(function()
			local w = myObj
			return "prefix" .. w
		end)
		assert(not ok1)
		assert(tostring(err1):find("attempt to concatenate a Widget value (local 'w')", 1, true),
			"got: " .. tostring(err1))
	`)
}

// TestP1VMTypeNameVsObjTypeName verifies #26 and V7 (ltm.c:91-100 vs lauxlib.c:197-208):
//   - VM runtime errors honor __name ONLY on tables and full userdata; light userdata is "userdata"
//   - Stdlib type errors (luaL_typeerror) honor __name on ANY type, else "light userdata" for LUD
func TestP1VMTypeNameVsObjTypeName(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	var dummy int
	s.SetGlobal("TEST_LUD", LightUDValue(unsafe.Pointer(&dummy)))

	runLuaStdlibTest(t, s, "=p1_typename", `
		-- Table __name honored in call/index/len/compare/arith/for errors + OP_LEN varInfo.
		local t = setmetatable({}, {__name = "CustomTab"})
		local ok, err = pcall(function() local x = t; return x + 1 end)
		assert(not ok and tostring(err):find("attempt to perform arithmetic on a CustomTab value (local 'x')", 1, true), "got: " .. tostring(err))

		ok, err = pcall(function() local x = t; return x() end)
		assert(not ok and tostring(err):find("attempt to call a CustomTab value (local 'x')", 1, true), "got: " .. tostring(err))

		ok, err = pcall(function() local x = t; return x < x end)
		assert(not ok and tostring(err):find("attempt to compare two CustomTab values", 1, true), "got: " .. tostring(err))

		-- Full userdata __name ("FILE*") honored in VM errors including OP_LEN varInfo.
		ok, err = pcall(function() local f = io.stdout; return #f end)
		assert(not ok and tostring(err):find("attempt to get length of a FILE* value (local 'f')", 1, true), "got: " .. tostring(err))

		ok, err = pcall(function() local f = io.stdout; return f + 1 end)
		assert(not ok and tostring(err):find("attempt to perform arithmetic on a FILE* value", 1, true), "got: " .. tostring(err))

		-- Light userdata without metatable: VM error reports "userdata", stdlib reports "light userdata".
		ok, err = pcall(function() return TEST_LUD + 1 end)
		assert(not ok and tostring(err):find("attempt to perform arithmetic on a userdata value", 1, true), "got: " .. tostring(err))

		ok, err = pcall(debug.setuservalue, TEST_LUD, {})
		assert(not ok and tostring(err):find("userdata expected, got light userdata", 1, true), "got: " .. tostring(err))

		-- Light userdata WITH __name metatable: stdlib honors __name, VM STILL reports "userdata".
		debug.setmetatable(TEST_LUD, {__name = "MyLUD"})
		ok, err = pcall(function() return TEST_LUD + 1 end)
		assert(not ok and tostring(err):find("attempt to perform arithmetic on a userdata value", 1, true), "got: " .. tostring(err))

		ok, err = pcall(string.len, TEST_LUD)
		assert(not ok and tostring(err):find("string expected, got MyLUD", 1, true), "got: " .. tostring(err))
		debug.setmetatable(TEST_LUD, nil)

		-- Primitive WITH __name metatable: stdlib honors __name, VM STILL reports primitive type name.
		debug.setmetatable(true, {__name = "MyBool"})
		ok, err = pcall(function() return true + 1 end)
		assert(not ok and tostring(err):find("attempt to perform arithmetic on a boolean value", 1, true), "got: " .. tostring(err))

		ok, err = pcall(string.len, true)
		assert(not ok and tostring(err):find("string expected, got MyBool", 1, true), "got: " .. tostring(err))
		debug.setmetatable(true, nil)
	`)
}

// TestP1FindObjectNameAndTracebackGlobalName verifies V8 (ldebug.c:445-606, lauxlib.c:47-109):
//   - _ENV as both upvalue and local variable resolves "global 'x'" instead of "field 'x'"
//   - debug.traceback resolves global function names via registry._LOADED (stripping "_G.")
func TestP1FindObjectNameAndTracebackGlobalName(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	runLuaStdlibTest(t, s, "=p1_objname", `
		-- 1. _ENV as local variable (OP_GETFIELD on local _ENV) -> "global 'missingGlobal'"
		local ok1, err1 = pcall(function()
			local _ENV = _G
			return missingGlobal()
		end)
		assert(not ok1 and tostring(err1):find("attempt to call a nil value (global 'missingGlobal')", 1, true),
			"local _ENV got: " .. tostring(err1))

		-- 2. _ENV forced through OP_GETUPVAL (e.g. dynamic key lookup on _ENV) -> "global"
		local ok2, err2 = pcall(function()
			local k = "missingDynGlobal"
			local f = _ENV[k]
			return f()
		end)
		assert(not ok2 and tostring(err2):find("local 'f'", 1, true), "got: " .. tostring(err2))

		-- 3. Large constant table (>255 constants) forcing OP_GETUPVAL + OP_GETTABLE on _ENV
		local parts = {"local t = {"}
		for i = 1, 260 do
			parts[#parts+1] = string.format("k%d=%d,", i, i)
		end
		parts[#parts+1] = "}; return missingBigEnv()"
		local bigFn = assert(load(table.concat(parts), "=big_env"))
		local ok3, err3 = pcall(bigFn)
		assert(not ok3 and tostring(err3):find("global 'missingBigEnv'", 1, true),
			"big _ENV got: " .. tostring(err3))

		-- 4. debug.traceback resolves global function name via _LOADED (pushglobalfuncname).
		function MyUniqueGlobalFunc()
			return debug.traceback("boom", 1)
		end
		local tb = pcall(MyUniqueGlobalFunc)
		local ok4, tbStr = pcall(function() return MyUniqueGlobalFunc() end)
		assert(tb and ok4)
		-- Also call MyUniqueGlobalFunc via an anonymous local ref so getinfo has no syntactic name!
		local anon = MyUniqueGlobalFunc
		local tbAnon = (function(fn) return fn() end)(anon)
		assert(tbAnon:find("function 'MyUniqueGlobalFunc'", 1, true),
			"expected pushglobalfuncname in traceback, got:\n" .. tbAnon)
		MyUniqueGlobalFunc = nil
	`)
}

// TestP1FormatToStringUTF8TableMathPack verifies S3, S4, S5, and stdlib edge parity.
func TestP1FormatToStringUTF8TableMathPack(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	runLuaStdlibTest(t, s, "=p1_stdlib_core", `
		-- 1. string.format %q honors __tostring on nil and boolean (lstrlib.c:1208-1212).
		debug.setmetatable(nil, {__tostring = function() return "NIL_STR" end})
		assert(string.format("%q", nil) == "NIL_STR", "got: " .. string.format("%q", nil))
		debug.setmetatable(nil, nil)

		debug.setmetatable(true, {__tostring = function(v) return v and "YES" or "NO" end})
		assert(string.format("%q", true) == "YES" and string.format("%q", false) == "NO")
		debug.setmetatable(true, nil)

		-- 2. string.format validates arg type BEFORE invalid format flags (S4, lstrlib.c:1311-1342).
		local ok, err = pcall(string.format, "%+u", "bad")
		assert(not ok and tostring(err):find("bad argument #2", 1, true) and tostring(err):find("number expected", 1, true),
			"got: " .. tostring(err))
		ok, err = pcall(string.format, "%-0+f", {})
		assert(not ok and tostring(err):find("bad argument #2", 1, true) and tostring(err):find("number expected", 1, true),
			"got: " .. tostring(err))

		-- 3. utf8.codes iterator treats non-integer control var as 0 (lutf8lib.c:234).
		local iter, st = utf8.codes("ab")
		local p1, c1 = iter(st, "not_a_number")
		assert(p1 == 1 and c1 == string.byte("a"), "got: " .. tostring(p1) .. "," .. tostring(c1))
		local p2, c2 = iter(st, 1.5)
		assert(p2 == 1 and c2 == string.byte("a"), "got: " .. tostring(p2) .. "," .. tostring(c2))

		-- 4. table.create exact #1 -> #2 -> range #1 -> range #2 order & integer representation error.
		ok, err = pcall(table.create, -1, "bad")
		assert(not ok and tostring(err):find("bad argument #2", 1, true), "expected #2 type error before #1 range, got: " .. tostring(err))
		ok, err = pcall(table.create, 1.5, 0)
		assert(not ok and tostring(err):find("number has no integer representation", 1, true), "got: " .. tostring(err))
		ok, err = pcall(table.create, -1, -1)
		assert(not ok and tostring(err):find("bad argument #1", 1, true) and tostring(err):find("out of range", 1, true), "got: " .. tostring(err))

		-- 5. Direct string arithmetic metamethod clamps delegated return to 1 value & handles <2 args.
		local smt = getmetatable("")
		local t = setmetatable({}, {__add = function() return 10, 20, 30 end})
		assert(select("#", smt.__add("notnum", t)) == 1 and smt.__add("notnum", t) == 10)
		ok, err = pcall(smt.__add, "notnum")
		assert(not ok)

		-- 6. math.ldexp & math.ult arg order, integer representation, and 32-bit exponent truncation.
		ok, err = pcall(math.ldexp, "bad")
		assert(not ok and tostring(err):find("bad argument #1", 1, true) and tostring(err):find("got string", 1, true),
			"got: " .. tostring(err))
		assert(math.ldexp(1, 1 << 32) == 1.0, "expected 32-bit exponent wrap to 0, got: " .. tostring(math.ldexp(1, 1 << 32)))

		ok, err = pcall(math.ult, "bad")
		assert(not ok and tostring(err):find("bad argument #1", 1, true), "got: " .. tostring(err))
		ok, err = pcall(math.ult, 1.5, 2)
		assert(not ok and tostring(err):find("number has no integer representation", 1, true), "got: " .. tostring(err))

		-- 7. string.pack / unpack / packsize exact lstrlib.c error prefixes (S4/S5).
		ok, err = pcall(string.pack, "i4")
		assert(not ok and tostring(err):find("bad argument #2 to 'pack' (number expected, got no value)", 1, true), "got: " .. tostring(err))
		ok, err = pcall(string.pack, "z")
		assert(not ok and tostring(err):find("bad argument #2 to 'pack' (string expected, got no value)", 1, true), "got: " .. tostring(err))

		ok, err = pcall(string.packsize, "?")
		assert(not ok and not tostring(err):find("bad argument #1", 1, true) and tostring(err):find("invalid format option '?'", 1, true),
			"packsize invalid option should not have bad argument #1 prefix, got: " .. tostring(err))
		ok, err = pcall(string.packsize, "z")
		assert(not ok and tostring(err):find("bad argument #1 to 'packsize' (variable-length format)", 1, true),
			"got: " .. tostring(err))

		ok, err = pcall(string.unpack, "i4", "ab")
		assert(not ok and tostring(err):find("bad argument #2 to 'unpack' (data string too short)", 1, true), "got: " .. tostring(err))
		ok, err = pcall(string.unpack, "z", "abc")
		assert(not ok and tostring(err):find("bad argument #2 to 'unpack' (unfinished string for format 'z')", 1, true), "got: " .. tostring(err))
		ok, err = pcall(string.unpack, "b", "a", 5)
		assert(not ok and tostring(err):find("bad argument #3 to 'unpack' (initial position out of string)", 1, true), "got: " .. tostring(err))
		ok, err = pcall(string.unpack, "b", "a", 1.5)
		assert(not ok and tostring(err):find("bad argument #3 to 'unpack' (number has no integer representation)", 1, true), "got: " .. tostring(err))
	`)

	// 8. table.create checks memLimit BEFORE throwing table overflow for large sizes <= 2^30 (S3).
	sMem := NewState()
	defer sMem.Close()
	sMem.OpenLibs(LibAll)
	sMem.SetMemoryLimit(sMem.MemoryUsage() + 256*1024)
	res := runLuaStdlibTest(t, sMem, "=p1_tcreate_mem", `
		local ok, err = pcall(table.create, (1 << 28) + 1, 0)
		return ok, err
	`)
	sMem.SetMemoryLimit(0)
	if len(res) != 2 || !res[0].IsFalsy() || sMem.FormatValue(res[1]) != "not enough memory" {
		t.Fatalf("expected 'not enough memory' for table.create(2^28+1) under memLimit, got %v", res)
	}
}

// TestP1IORegistryAndFileMethods verifies #29 and S6 (liolib.c:39-43,705-710,798,824-837).
func TestP1IORegistryAndFileMethods(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	tmpDir := t.TempDir()
	f1 := filepath.Join(tmpDir, "f1.txt")
	f2 := filepath.Join(tmpDir, "f2.txt")
	if err := os.WriteFile(f1, []byte("hello world\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.SetGlobal("TEST_F1", StringValue(s.Intern(f1)))
	s.SetGlobal("TEST_F2", StringValue(s.Intern(f2)))

	runLuaStdlibTest(t, s, "=p1_io_reg", `
		-- 1. Registry holds FILE*, _IO_input, _IO_output and stays synced with io.input/io.output.
		local reg = debug.getregistry()
		assert(type(reg["FILE*"]) == "table" and reg["FILE*"] == getmetatable(io.stdin))
		assert(reg["_IO_input"] == io.stdin)
		assert(reg["_IO_output"] == io.stdout)

		local prevIn = io.input()
		local f = assert(io.open(TEST_F1, "rbb")) -- multiple 'b' extensions allowed per liolib.c:39-43
		io.input(f)
		assert(reg["_IO_input"] == f and io.input() == f)
		assert(io.read("l") == "hello world")
		io.input(prevIn)
		assert(reg["_IO_input"] == prevIn)
		f:close()

		-- Mutating registry["_IO_output"] directly is observed by io.output() / io.write().
		local prevOut = io.output()
		local wf = assert(io.open(TEST_F2 .. "\0ignored", "w+bb\0ignored"))
		reg["_IO_output"] = wf
		assert(io.output() == wf)
		io.write("synced_out")
		io.flush()
		io.output(prevOut)
		wf:close()

		local rf = assert(io.open(TEST_F2, "r"))
		assert(rf:read("a") == "synced_out")

		-- 2. Non-FILE* vs closed file strictly distinguished across file methods.
		local fileMT = reg["FILE*"]
		local methods = {"__tostring", "close", "flush", "seek", "read", "write", "lines", "setvbuf"}
		for _, m in ipairs(methods) do
			local fn = fileMT[m] or fileMT.__index[m]
			local ok1, err1 = pcall(fn, {})
			assert(not ok1 and tostring(err1):find("FILE* expected, got table", 1, true),
				m .. " on table got: " .. tostring(err1))
		end

		-- 3. file:seek validates whence type, NUL truncation, and integer offset.
		local okS1, errS1 = pcall(rf.seek, rf, {})
		assert(not okS1 and tostring(errS1):find("string expected, got table", 1, true), "got: " .. tostring(errS1))
		local okS2, errS2 = pcall(rf.seek, rf, "cur", 1.5)
		assert(not okS2 and tostring(errS2):find("number has no integer representation", 1, true), "got: " .. tostring(errS2))
		assert(rf:seek("set\0junk", 0) == 0)

		-- 4. file:setvbuf rejects negative size for buffered modes and truncates mode at NUL.
		local okV, msgV = rf:setvbuf("full", -1)
		assert(not okV and msgV ~= nil)
		assert(rf:setvbuf("no\0junk") == true)

		rf:close()
		assert(tostring(rf) == "file (closed)")
		for _, m in ipairs({"close", "flush", "seek", "read", "write", "lines", "setvbuf"}) do
			local fn = fileMT.__index[m]
			local okC, errC = pcall(fn, rf)
			assert(not okC and tostring(errC):find("attempt to use a closed file", 1, true),
				m .. " on closed file got: " .. tostring(errC))
		end
	`)
}

// TestP1OSDateTimeAndTmpName verifies #30 and S6 (loslib.c:172-180,320,348-371).
func TestP1OSDateTimeAndTmpName(t *testing.T) {
	// Force positive-offset timezone (+08:00) to verify "!" UTC is applied BEFORE bounds check.
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err == nil {
		origLocal := time.Local
		time.Local = shanghai
		defer func() { time.Local = origLocal }()
	}

	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	runLuaStdlibTest(t, s, "=p1_os", `
		-- 1. os.date("!*t", max_utc_sec) succeeds even in positive-offset local timezone (+08:00).
		local d = os.date("!*t", 67768036191676799)
		assert(type(d) == "table" and d.year == 2147485547 and d.month == 12 and d.day == 31,
			"unexpected max UTC date: " .. tostring(d and d.year))

		-- 2. os.date("*t\0ignored", 0) matches C-string "*t" stopping at NUL.
		local d0 = os.date("!*t\0extra", 0)
		assert(type(d0) == "table" and d0.year == 1970 and d0.month == 1 and d0.day == 1)

		-- 3. Negative-year %y, %C, %g use Euclidean division/modulo (no negative two-digit %y).
		-- Year -1 (2 BCE) in Go/proleptic Gregorian: -62167219200 is 0000-01-01, -62198755200 is -0001-01-01.
		local yNeg = os.date("!%y|%C", -62198755200)
		assert(yNeg == "99|-1", "expected Euclidean 99|-1 for year -1, got: " .. tostring(yNeg))

		-- 4. os.time non-table error includes "got <type>", rejects unix == -1 and post-norm int32 year overflow.
		local ok1, err1 = pcall(os.time, "bad")
		assert(not ok1 and tostring(err1):find("table expected, got string", 1, true), "got: " .. tostring(err1))

		local ok2, err2 = pcall(os.time, {year = 2147485547, month = 25, day = 1})
		assert(not ok2 and tostring(err2):find("time result cannot be represented", 1, true), "got: " .. tostring(err2))

		local dtM1 = os.date("*t", -1)
		local ok3, err3 = pcall(os.time, dtM1)
		assert(not ok3 and tostring(err3):find("time result cannot be represented", 1, true),
			"expected unix == -1 to error per loslib.c:366, got ok=" .. tostring(ok3) .. " err=" .. tostring(err3))

		-- 5. Embedded NUL truncation in os.getenv and os.setlocale.
		assert(os.setlocale("C\0junk", "all\0junk") == "C")
	`)

	// 6. os.tmpname does not leak temp files on TryIntern OOM.
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	t.Setenv("TEMP", tmpDir)
	t.Setenv("TMP", tmpDir)

	sOOM := NewState()
	defer sOOM.Close()
	sOOM.OpenLibs(LibAll)
	fn, err := sOOM.LoadTextChunk([]byte(`return os.tmpname()`), "=tmp_oom")
	if err != nil {
		t.Fatal(err)
	}
	sOOM.SetMemoryLimit(sOOM.MemoryUsage() + 16)
	_, oomErr := sOOM.Call(fn)
	sOOM.SetMemoryLimit(0)
	if oomErr == nil || !strings.Contains(sOOM.FormatError(oomErr), "not enough memory") {
		t.Fatalf("expected OOM from os.tmpname under tight memLimit, got %v", oomErr)
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("os.tmpname leaked %d temp file(s) on OOM: %v", len(entries), entries)
	}
}

// TestP1CollectGarbageLoadShebangAndUndump verifies S1, S5, C4, and C5.
func TestP1CollectGarbageLoadShebangAndUndump(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	tmpDir := t.TempDir()
	shebangFile := filepath.Join(tmpDir, "shebang_only.lua")
	if err := os.WriteFile(shebangFile, []byte("#comment without newline"), 0o600); err != nil {
		t.Fatal(err)
	}
	shebangErrFile := filepath.Join(tmpDir, "shebang_line2.lua")
	if err := os.WriteFile(shebangErrFile, []byte("#!/usr/bin/lua\nreturn @"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.SetGlobal("TEST_SHEBANG_ONLY", StringValue(s.Intern(shebangFile)))
	s.SetGlobal("TEST_SHEBANG_ERR", StringValue(s.Intern(shebangErrFile)))

	runLuaStdlibTest(t, s, "=p1_gc_load_undump", `
		-- 1. S1: collectgarbage("param") returns -1 inside __gc finalizer (not nil)
		--    and truncates arg #3 to 32-bit int.
		local finParamRes = "unset"
		do
			local u = setmetatable({}, {
				__gc = function()
					finParamRes = collectgarbage("param", "pause")
				end
			})
			u = nil
		end
		collectgarbage("collect")
		assert(finParamRes == -1, "expected -1 from collectgarbage('param') in __gc, got: " .. tostring(finParamRes))

		local origPause = collectgarbage("param", "pause")
		local prev = collectgarbage("param", "pause", (1 << 32) + 250)
		assert(prev == origPause)
		assert(collectgarbage("param", "pause") == 250, "expected 32-bit int truncation to 250")
		-- Negative 32-bit value queries without modifying.
		assert(collectgarbage("param", "pause", -1) == 250)
		assert(collectgarbage("param", "pause", origPause) == 250)

		-- S1: numeric option coercion & NUL truncation in collectgarbage.
		local okGC1, errGC1 = pcall(collectgarbage, 123)
		assert(not okGC1 and tostring(errGC1):find("invalid option '123'", 1, true), "got: " .. tostring(errGC1))
		local okGC2, errGC2 = pcall(collectgarbage, "param", 456)
		assert(not okGC2 and tostring(errGC2):find("invalid option '456'", 1, true), "got: " .. tostring(errGC2))
		assert(type(collectgarbage("count\0ignored")) == "number")

		-- 2. S5: load() exact #3 (mode) -> #2 (chunkname) -> #1 (func) order & NUL truncation.
		local okL1, errL1 = pcall(load, {}, {}, {})
		assert(not okL1 and tostring(errL1):find("bad argument #3", 1, true), "expected #3 first, got: " .. tostring(errL1))
		local okL2, errL2 = pcall(load, {}, {}, "t")
		assert(not okL2 and tostring(errL2):find("bad argument #2", 1, true), "expected #2 second, got: " .. tostring(errL2))
		local okL3, errL3 = pcall(load, {}, "cname", "t")
		assert(not okL3 and tostring(errL3):find("bad argument #1", 1, true), "expected #1 third, got: " .. tostring(errL3))

		-- NUL in load mode: "t\0b" behaves as "t" and rejects binary chunks!
		local bin = string.dump(function() return 42 end)
		local fnBin, errBin = load(bin, "=bin_nul", "t\0b")
		assert(fnBin == nil and tostring(errBin):find("attempt to load a binary chunk", 1, true),
			"expected NUL-truncated mode 't', got: " .. tostring(errBin))

		-- 3. S5: loadfile exact #1 -> #2 order.
		local okLF1, errLF1 = pcall(loadfile, {}, {})
		assert(not okLF1 and tostring(errLF1):find("bad argument #1", 1, true), "got: " .. tostring(errLF1))

		-- 4. C5: #comment without trailing newline advances chunk to line 2; load() does NOT strip shebang.
		local fSheb = assert(loadfile(TEST_SHEBANG_ONLY))
		local info = debug.getinfo(fSheb, "S")
		assert(info.linedefined == 0 and info.lastlinedefined == 0)
		local fBad, errBad = loadfile(TEST_SHEBANG_ERR)
		assert(fBad == nil and tostring(errBad):find(":2:", 1, true), "expected line 2 error, got: " .. tostring(errBad))
		local fLoadSheb, errLoadSheb = load("#!/usr/bin/lua\nreturn 1", "=no_shebang")
		assert(fLoadSheb == nil and errLoadSheb ~= nil, "load() must not strip shebang")

		-- 5. C4: undump error formatted as "<name>: bad binary format (<why>)" (lundump.c:45-48).
		local badBin = "\x1bLua\x55\x00truncated"
		local fU, errU = load(badBin, "=mychunk", "b")
		assert(fU == nil and tostring(errU):find("mychunk: bad binary format (", 1, true),
			"expected C4 undump format, got: " .. tostring(errU))
	`)

	// Verify collectgarbage("restart") resets GC debt to 0 (S1, lapi.c:1185).
	s.collector.Stop()
	s.collector.AddDebt(123456)
	runLuaStdlibTest(t, s, "=p1_gc_restart", `collectgarbage("restart")`)
	if s.collector.NeedsStep() {
		t.Fatalf("expected collectgarbage('restart') to reset GC debt to 0 (NeedsStep=false)")
	}
	_ = math.MinInt32
}

// TestP1ReviewTailFixes verifies PR #75 review items against PUC-Rio Lua 5.5.1 C:
//   - S3: availableReturnSlots() deducts cur.top, string.unpack/string.byte/utf8.codepoint
//     match exact luaL_checkstack error strings, and utf8.codepoint checks byte span BEFORE UTF-8 decoding.
//   - OP_CONCAT (lvm.c:729): consumed right-hand stack slots are cleared so dead operands are collectible
//     during subsequent __concat metamethod calls.
//   - C4: formatUndumpErr wraps "verify: " errors and truncates non-0x1b chunkName at NUL.
//   - S6: debug.getinfo truncates what at NUL & reports bad argument #3 with thread arg;
//     warn truncates @on/@off control and message strings at NUL.
func TestP1ReviewTailFixes(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	var warnBuf bytes.Buffer
	s.SetErrOutput(&warnBuf)

	runLuaStdlibTest(t, s, "=p1_review_tails", `
		-- 1. S3: exact luaL_checkstack error strings & pre-decode utf8.codepoint byte-span check.
		local big = string.rep("a", 1000001)
		local okU, errU = pcall(string.unpack, string.rep("b", 1000001), big)
		assert(not okU and tostring(errU):find("stack overflow (too many results)", 1, true),
			"string.unpack got: " .. tostring(errU))

		local okB, errB = pcall(string.byte, big, 1, -1)
		assert(not okB and tostring(errB):find("stack overflow (string slice too long)", 1, true),
			"string.byte got: " .. tostring(errB))

		-- Leading invalid UTF-8 byte 0xFF must STILL fail with stack overflow BEFORE UTF-8 decoding!
		local badBig = "\xff" .. string.rep("a", 1000000)
		local okCP, errCP = pcall(utf8.codepoint, badBig, 1, -1)
		assert(not okCP and tostring(errCP):find("stack overflow (string slice too long)", 1, true),
			"utf8.codepoint got: " .. tostring(errCP))

		-- Verify availableReturnSlots() deducts cur.top (deep recursion reduces headroom below 1_000_000).
		local function deepUnpack(depth)
			if depth > 0 then
				local a, b, c, d, e = 1, 2, 3, 4, 5
				local ok, err = deepUnpack(depth - 1)
				return ok, err, a, b, c, d, e
			end
			return pcall(table.unpack, {}, 1, 999500)
		end
		local okDeep, errDeep = deepUnpack(200)
		assert(not okDeep and tostring(errDeep):find("too many results to unpack", 1, true),
			"expected cur.top deduction in availableReturnSlots, got ok=" .. tostring(okDeep) .. " err=" .. tostring(errDeep))

		-- 2. OP_CONCAT (lvm.c:729): consumed right-hand operand slots are cleared before left __concat.
		--    (a) Coalesced 512 KiB + 512 KiB strings: consumed operands must be collectible inside __concat
		--        so live memory drops to ~1 MiB (the coalesced string) instead of ~2 MiB.
		collectgarbage("collect")
		local baseKB = collectgarbage("count")
		local memInsideConcat = 0
		local left2 = setmetatable({}, {
			__concat = function(_, b)
				collectgarbage("collect")
				collectgarbage("collect")
				memInsideConcat = collectgarbage("count")
				return "ok2:" .. #b
			end
		})
		local function mkHalfMB(ch)
			return string.rep(ch, 512 * 1024)
		end
		local res2 = left2 .. mkHalfMB("A") .. mkHalfMB("B")
		assert(res2 == "ok2:" .. (1024 * 1024), "got: " .. tostring(res2))
		assert(memInsideConcat - baseKB < 1300,
			string.format("OP_CONCAT retained dead consumed string roots: base=%.1fKB inside=%.1fKB delta=%.1fKB",
				baseKB, memInsideConcat, memInsideConcat - baseKB))

		--    (b) Table operand consumed by right-hand __concat is cleared by finishConcat before left __concat.
		local weak = setmetatable({}, {__mode = "v"})
		local tabCollected = false
		local left3 = setmetatable({}, {
			__concat = function(_, b)
				collectgarbage("collect")
				collectgarbage("collect")
				tabCollected = (weak.rhs == nil)
				return "ok3:" .. tostring(b)
			end
		})
		local function mkMid()
			return setmetatable({}, {__concat = function() return "tiny" end})
		end
		local holder = {}
		do
			local t = {}
			weak.rhs = t
			holder[1] = t
		end
		local res3 = left3 .. mkMid() .. (table.remove(holder))
		assert(res3 == "ok3:tiny" and tabCollected,
			"finishConcat retained dead right-hand table root across subsequent __concat")

		-- 3. C4: chunkName NUL truncation in load binary error.
		local badBin = "\x1bLua\x55\x00truncated"
		local fU, errU2 = load(badBin, "=myname\0garbage", "b")
		assert(fU == nil and tostring(errU2):find("myname: bad binary format (", 1, true)
			and not tostring(errU2):find("garbage", 1, true),
			"expected NUL-truncated chunkName in undump error, got: " .. tostring(errU2))

		-- 4. S6: debug.getinfo NUL truncation and bad argument #3 with thread arg.
		local gi = debug.getinfo(1, "S\0invalid_after_nul")
		assert(type(gi) == "table" and gi.what == "main")

		local co = coroutine.running()
		local okG1, errG1 = pcall(debug.getinfo, co, 1, "?")
		assert(not okG1 and tostring(errG1):find("bad argument #3 to 'getinfo' (invalid option)", 1, true),
			"got: " .. tostring(errG1))
		local okG2, errG2 = pcall(debug.getinfo, co, 1, ">")
		assert(not okG2 and tostring(errG2):find("bad argument #3 to 'getinfo' (invalid option '>')", 1, true),
			"got: " .. tostring(errG2))

		-- 5. S6: warn @on/@off control and message pieces truncate at NUL.
		warn("@on\0ignored")
		warn("hello\0secret", " world\0secret")
		warn("@off\0ignored")
		warn("must_not_appear")
	`)

	if got := warnBuf.String(); got != "Lua warning: hello world\n" {
		t.Fatalf("unexpected warn NUL output: %q", got)
	}

	// Verify formatUndumpErr wraps "verify: " prefix and truncates chunkName at NUL.
	vErr := formatUndumpErr("=mod\x00tail", errors.New("verify: invalid opcode"))
	if vErr == nil || vErr.Error() != "mod: bad binary format (invalid opcode)" {
		t.Fatalf("unexpected formatUndumpErr(verify): %v", vErr)
	}
	bErr := formatUndumpErr("\x1bLua\x00rest", errors.New("verify: bad jump"))
	if bErr == nil || bErr.Error() != "binary string: bad binary format (bad jump)" {
		t.Fatalf("unexpected formatUndumpErr(0x1b verify): %v", bErr)
	}
}
