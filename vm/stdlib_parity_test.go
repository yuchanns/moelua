package vm

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// TestLua55SemanticParityRegressions locks down all Lua 5.5.1 semantic parity fixes
// verified against PUC-Rio Lua 5.5.1 in Track 3.
func TestLua55SemanticParityRegressions(t *testing.T) {
	nonExist := filepath.Join(t.TempDir(), "does_not_exist.lua")

	s := NewState()
	defer s.Close()
	str1, err := s.Intern(nonExist)
	if err != nil {
		t.Fatal(err)
	}
	s.SetGlobal("NONEXIST_PATH", StringValue(str1))
	cl, err := s.LoadChunk([]byte(`
		-- 1. Coroutine uncaught runtime errors retain chunk:line: prefix (resume + wrap + post-yield).
		do
			local co = coroutine.create(function()
				local a = 1
				return a + nil
			end)
			local ok, msg = coroutine.resume(co)
			assert(not ok and type(msg) == "string" and msg:find("^parity:%d+: attempt to perform arithmetic"), "got: " .. tostring(msg))

			local co2 = coroutine.create(function()
				coroutine.yield(1)
				local x = nil
				return x + 1
			end)
			assert(coroutine.resume(co2))
			local ok2, msg2 = coroutine.resume(co2)
			assert(not ok2 and msg2:find("^parity:%d+: attempt to perform arithmetic"), "got: " .. tostring(msg2))

			local w = coroutine.wrap(function()
				local y = nil
				return y + 1
			end)
			local ok3, msg3 = pcall(w)
			assert(not ok3 and msg3:find("^parity:%d+: attempt to perform arithmetic"), "got: " .. tostring(msg3))
		end

		-- 2. xpcall message handler runs BEFORE native unwind (table.sort comparator + direct debug.traceback).
		do
			local ok, tb = xpcall(function()
				table.sort({1, 2, 3}, function()
					error("stop")
				end)
			end, debug.traceback)
			assert(not ok, "expected xpcall failure")
			assert(tb:find("[C]: in global 'error'", 1, true), "missing error frame:\n" .. tb)
			assert(tb:find("[C]: in field 'sort'", 1, true), "missing sort frame:\n" .. tb)
			assert(tb:find("[C]: in global 'xpcall'", 1, true), "missing xpcall frame:\n" .. tb)

			-- Inside Lua message handler, level 2 is C error().
			local lvl2Name
			xpcall(function() error("boom") end, function(e)
				lvl2Name = debug.getinfo(2, "n").name
				return e
			end)
			assert(lvl2Name == "error", "expected getinfo(2).name == 'error', got: " .. tostring(lvl2Name))

			-- Normal __close error inside xpcall runs msgh with __close on stack.
			local okc, tbc = xpcall(function()
				local _ <close> = setmetatable({}, {__close = function() error("from_close") end})
			end, debug.traceback)
			assert(not okc and tbc:find("from_close", 1, true) and tbc:find("[C]: in global 'error'", 1, true), "got:\n" .. tostring(tbc))
		end

		-- 3. OS/IO error messages strip Go verb prefix (no doubled "cannot open open ...").
		do
			local path = NONEXIST_PATH
			local f, err1 = io.open(path, "r")
			assert(f == nil and not err1:find("^open "), "Go 'open ' prefix leaked: " .. tostring(err1))
			local fn, err2 = loadfile(path)
			assert(fn == nil and not err2:find("cannot open open ", 1, true), "doubled open prefix: " .. tostring(err2))
			local okr, err3 = os.remove(path)
			assert(okr == nil and not err3:find("^remove "), "Go 'remove ' prefix leaked: " .. tostring(err3))
		end

		-- 4. Argument & comparison error messages match PUC-Rio Lua 5.5.1.
		do
			local function assertErr(fn, pat)
				local ok, msg = pcall(fn)
				assert(not ok and type(msg) == "string" and msg:find(pat), "expected " .. pat .. ", got: " .. tostring(msg))
			end
			assertErr(function() string.rep() end, "bad argument #1 to 'rep' %(string expected, got no value%)")
			assertErr(function() math.floor("a") end, "bad argument #1 to 'floor' %(number expected, got string%)")
			assertErr(function() warn() end, "bad argument #1 to 'warn' %(string expected, got no value%)")
			assertErr(function() io.stdout:write({}) end, "bad argument #1 to 'write' %(string expected, got table%)")
			assertErr(function() io.stdout:seek("bad") end, "bad argument #1 to 'seek' %(invalid option 'bad'%)")
			assertErr(function() io.stdout.seek(io.stdout, "bad") end, "bad argument #2 to 'seek' %(invalid option 'bad'%)")
			assertErr(function() table.move({}, "a", 1, 1) end, "bad argument #2 to 'move'")
			assertErr(function() string.packsize("Xz") end, "bad argument #1 to 'packsize'")
			assertErr(function() os.date("%Q") end, "bad argument #1 to 'date'")
			assertErr(function() debug.upvaluejoin(1, 1, 1, 1) end, "bad argument #1 to 'upvaluejoin' %(function expected, got number%)")
			assertErr(function() table.sort({true, false}) end, "attempt to compare two boolean values")
			assertErr(function() debug.sethook(1) end, "bad argument #2 to 'sethook' %(string expected, got no value%)")
			assertErr(function() debug.getinfo(1, "x") end, "bad argument #2 to 'getinfo' %(invalid option%)$")
			assertErr(function() debug.getinfo(1, ">") end, "bad argument #2 to 'getinfo' %(invalid option '>'%)$")
		end

		-- 5. debug.getupvalue / setupvalue bad index returns 0 values; getuservalue returns 1 nil.
		do
			local function fn() end
			assert(select("#", debug.getupvalue(fn, 99)) == 0)
			assert(select("#", debug.setupvalue(fn, 99, 1)) == 0)
			assert(select("#", debug.getuservalue(123)) == 1 and debug.getuservalue(123) == nil)
			assert(select("#", debug.getuservalue(io.stdout, 99)) == 1 and debug.getuservalue(io.stdout, 99) == nil)
		end

		-- 6. C return hook ftransfer == nargs + 1 and getlocal reads transferred result at ftransfer.
		do
			local gotF, gotN, gotVal
			local function hook(ev)
				if ev == "return" then
					local info = debug.getinfo(2, "fnr")
					if info.func == math.max then
						gotF, gotN = info.ftransfer, info.ntransfer
						_, gotVal = debug.getlocal(2, info.ftransfer)
					end
				end
			end
			debug.sethook(hook, "r")
			local m = math.max(1, 2, 3)
			debug.sethook()
			assert(m == 3 and gotF == 4 and gotN == 1 and gotVal == 3,
				string.format("got ftransfer=%s ntransfer=%s val=%s", tostring(gotF), tostring(gotN), tostring(gotVal)))
		end

		-- 7. Call hook naming: C function called from C (pcall(error, "x")) has name == nil.
		do
			local seenName = "unset"
			debug.sethook(function(ev)
				if ev == "call" then
					local info = debug.getinfo(2, "fn")
					if info.func == error then
						seenName = info.name
					end
				end
			end, "c")
			pcall(error, "x")
			debug.sethook()
			assert(seenName == nil, "expected nil name for pcall(error), got: " .. tostring(seenName))
		end

		-- 8. Yield across C-call boundary has no chunk:line: prefix.
		do
			local ok, msg = pcall(function() coroutine.yield() end)
			assert(not ok and msg == "attempt to yield from outside a coroutine", "got: " .. tostring(msg))
			local co = coroutine.create(function()
				table.sort({1, 2}, function() coroutine.yield() end)
			end)
			local ok2, msg2 = coroutine.resume(co)
			assert(not ok2 and msg2 == "attempt to yield across a C-call boundary", "got: " .. tostring(msg2))
		end

		-- 9. package.loadlib exists and returns nil, msg, "absent".
		do
			assert(type(package.loadlib) == "function")
			local fn, msg, where = package.loadlib("nonexistent.so", "luaopen_x")
			assert(fn == nil and type(msg) == "string" and where == "absent",
				string.format("got %s, %s, %s", tostring(fn), tostring(msg), tostring(where)))
		end

		-- A coroutine that closes itself inside a hook still runs its pending __close once.
		do
			local closed = 0
			local co = coroutine.create(function()
				local guard <close> = setmetatable({}, {__close = function() closed = closed + 1 end})
				debug.sethook(function() coroutine.close() end, "l")
				error("unreachable")
			end)
			assert(coroutine.resume(co))
			assert(coroutine.status(co) == "dead" and closed == 1)
		end

		-- Execution order of searchers determines the order of require diagnostics.
		package.searchers = { function() return "no foo" end, function() return "no bar" end }
		local ok, msg = pcall(require, "demo")
		assert(not ok and msg == "module 'demo' not found:\n\tno foo\n\tno bar", tostring(msg))
		return "ok"
	`), "=parity")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil {
		t.Fatalf("parity regressions failed: %v", err)
	}
	if len(res) != 1 || s.AsString(res[0]).Str() != "ok" {
		t.Fatalf("unexpected res: %v", res)
	}

	// Ensure temp dir check doesn't leave stray files.
	_ = os.Remove(nonExist)
}

// TestNewUserdataInitializesUValuesToNil verifies PR #4 Round 37 P2:
// NewUserdata(data, nUValues) initializes every user value slot to Lua nil
// across both default (intnil) and moeluafloatnil build modes.
func TestNewUserdataInitializesUValuesToNil(t *testing.T) {
	s := NewState()
	defer s.Close()
	u, err := s.NewUserdata(nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	s.SetGlobal("UD", u)
	cl, err := s.LoadChunk([]byte(`
		local v1, ok1 = debug.getuservalue(UD, 1)
		local v2, ok2 = debug.getuservalue(UD, 2)
		assert(ok1 == true and v1 == nil and type(v1) == "nil", "slot 1: " .. tostring(v1) .. " " .. type(v1))
		assert(ok2 == true and v2 == nil and type(v2) == "nil", "slot 2: " .. tostring(v2) .. " " .. type(v2))
		local v3, ok3 = debug.getuservalue(UD, 3)
		assert(v3 == nil and ok3 == nil)
		return "ok"
	`), "=ud_uvalues")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(cl); err != nil {
		t.Fatal(err)
	}
}

// TestCloseAllSyncRootsCallingCoroutine verifies PR #4 Round 38 P1:
// when a Go-resumed coroutine (reachable only via s.cur) closes another suspended
// coroutine whose __close runs collectgarbage(), live locals on the calling coroutine's
// stack are NOT prematurely finalized or collected.
func TestCloseAllSyncRootsCallingCoroutine(t *testing.T) {
	s := NewState()
	defer s.Close()
	cl, err := s.LoadChunk([]byte(`
		PREMATURE_GC = false
		return function()
			local alive = setmetatable({ tag = "still-alive" }, {
				__gc = function() PREMATURE_GC = true end,
			})
			local coB = coroutine.create(function()
				local _ <close> = setmetatable({}, {
					__close = function()
						collectgarbage("collect")
					end,
				})
				coroutine.yield("ready")
			end)
			assert(coroutine.resume(coB))
			local ok, err = coroutine.close(coB)
			assert(ok, tostring(err))
			assert(not PREMATURE_GC, "calling coroutine's live local was finalized during coroutine.close")
			return alive.tag
		end
	`), "=close_roots_caller")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil {
		t.Fatal(err)
	}
	coA, err := s.NewThread(res[0])
	if err != nil {
		t.Fatal(err)
	}
	// Do NOT store coA in globals; resume directly from Go so s.cur is its sole root!
	out, yielded, err := s.Resume(coA)
	if err != nil || yielded {
		t.Fatalf("Resume failed: yielded=%v out=%v err=%v", yielded, out, err)
	}
	if len(out) != 1 || !out[0].IsString() || s.AsString(out[0]).Str() != "still-alive" {
		t.Fatalf("unexpected coroutine result: %v", out)
	}
}

// TestNumericConcatRespectsMemLimit verifies PR #4 Round 39 P2:
// numeric operands in OP_CONCAT fast path are included in the memory-limit check.
func TestNumericConcatRespectsMemLimit(t *testing.T) {
	s := NewState()
	defer s.Close()
	cl, err := s.LoadChunk([]byte(`
		local n = 9223372036854775807
		return n..n..n..n..n..n..n..n..n..n..n..n..n..n..n..n..n..n..n..n
	`), "=num_concat_mem")
	if err != nil {
		t.Fatal(err)
	}
	clRef := s.Ref(cl)
	defer s.Unref(clRef)
	s.SetMemoryLimit(1 << 30)
	s.CollectFull()
	limit := s.MemoryUsage() + 100
	s.SetMemoryLimit(limit)

	_, err = s.Call(cl)
	if !isMemError(err) || err.Error() != "not enough memory" {
		t.Fatalf("expected 'not enough memory', got %v", err)
	}
	s.CollectFull()
	if usage := s.MemoryUsage(); usage > limit {
		t.Fatalf("MemoryUsage=%d exceeded limit=%d", usage, limit)
	}
}

// TestIOPopenOOMDoesNotWaitOnLongChild verifies PR #4 Round 39 P2:
// io.popen and newFileUD OOM error paths terminate any started child before waiting,
// returning promptly with "not enough memory" instead of blocking until the child finishes.
func TestIOPopenOOMDoesNotWaitOnLongChild(t *testing.T) {
	sleepCmd := "sleep 3"
	if runtime.GOOS == "windows" {
		sleepCmd = "ping -n 4 127.0.0.1 > NUL"
	}

	t.Run("io_popen_oom", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		cl, err := s.LoadChunk([]byte(fmt.Sprintf(`return io.popen(%q, "r")`, sleepCmd)), "=popen_oom")
		if err != nil {
			t.Fatal(err)
		}
		s.SetMemoryLimit(1)
		start := time.Now()
		_, err = s.Call(cl)
		elapsed := time.Since(start)
		if err == nil || err.Error() != "not enough memory" {
			t.Fatalf("expected 'not enough memory', got %v", err)
		}
		if elapsed > time.Second {
			t.Fatalf("io.popen OOM blocked too long: %v", elapsed)
		}
	})

	t.Run("newFileUD_kills_started_child_before_wait", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		cmd := shellCommand(sleepCmd)
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stdout = pw
		if err := cmd.Start(); err != nil {
			_ = pr.Close()
			_ = pw.Close()
			t.Fatal(err)
		}
		_ = pw.Close()

		s.SetMemoryLimit(1)
		start := time.Now()
		_, err = s.newFileUD(&luaFile{f: pr, cmd: cmd})
		elapsed := time.Since(start)
		if err == nil || err.Error() != "not enough memory" {
			t.Fatalf("expected 'not enough memory', got %v", err)
		}
		if elapsed > time.Second {
			t.Fatalf("newFileUD OOM waited for child instead of killing it: %v", elapsed)
		}
	})
}

// TestFormatPLightUserdataLogicalIdentity verifies PR #4 Round 39 P2:
// string.format("%p", x) formats encoded light userdata (debug.upvalueid tokens and
// NULL light userdata) using their logical pointer identity rather than the tag sentinel.
func TestFormatPLightUserdataLogicalIdentity(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.SetGlobal("NULL_LUD", LightUDValue(nil))
	cl, err := s.LoadChunk([]byte(`
		local g1 = string.gmatch("a", "a")
		local g2 = string.gmatch("b", "b")
		local id1 = debug.upvalueid(g1, 1)
		local id2 = debug.upvalueid(g2, 1)
		assert(id1 ~= id2, "distinct gmatch closures must have distinct upvalueid tokens")
		local p1 = string.format("%p", id1)
		local p2 = string.format("%p", id2)
		assert(p1 ~= p2, "distinct upvalueid tokens formatted identically: " .. p1 .. " == " .. p2)
		assert(tostring(id1) == "userdata: " .. p1, "tostring/format mismatch: " .. tostring(id1) .. " vs " .. p1)
		assert(tostring(id2) == "userdata: " .. p2, "tostring/format mismatch: " .. tostring(id2) .. " vs " .. p2)
		assert(string.format("%p", NULL_LUD) == "(null)", "NULL lightud formatted as: " .. string.format("%p", NULL_LUD))
		return "ok"
	`), "=fmt_p_lud")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(cl); err != nil {
		t.Fatal(err)
	}
}
