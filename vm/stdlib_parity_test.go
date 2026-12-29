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

	s := NewTestState()
	defer s.Close()
	str1, err := s.Intern(nonExist)
	if err != nil {
		t.Fatal(err)
	}
	MustNoErr(t, s.SetGlobalMM("NONEXIST_PATH", StringValue(str1)))
	cl, err := s.LoadChunk([]byte(`
		-- 1. OS/IO error messages strip Go verb prefix (no doubled "cannot open open ...").
		do
			local path = NONEXIST_PATH
			local f, err1 = io.open(path, "r")
			assert(f == nil and not err1:find("^open "), "Go 'open ' prefix leaked: " .. tostring(err1))
			local fn, err2 = loadfile(path)
			assert(fn == nil and not err2:find("cannot open open ", 1, true), "doubled open prefix: " .. tostring(err2))
			local okr, err3 = os.remove(path)
			assert(okr == nil and not err3:find("^remove "), "Go 'remove ' prefix leaked: " .. tostring(err3))
		end

		-- 2. Pure-Go package.loadlib exists and returns nil, msg, "absent".
		do
			assert(type(package.loadlib) == "function")
			local fn, msg, where = package.loadlib("nonexistent.so", "luaopen_x")
			assert(fn == nil and type(msg) == "string" and where == "absent",
				string.format("got %s, %s, %s", tostring(fn), tostring(msg), tostring(where)))
		end

		-- 3. A coroutine that closes itself inside a line hook runs its pending __close once.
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

		return "ok"
	`), "=parity")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil {
		t.Fatalf("parity regressions failed: %v", err)
	}
	if len(res) != 1 || s.StringData(s.AsString(res[0])) != "ok" {
		t.Fatalf("unexpected res: %v", res)
	}

	// Ensure temp dir check doesn't leave stray files.
	_ = os.Remove(nonExist)
}

// TestNewUserdataInitializesUValuesToNil verifies PR #4 Round 37 P2:
// NewUserdata(data, nUValues) initializes every user value slot to Lua nil
// across both default (intnil) and moeluafloatnil build modes.
func TestNewUserdataInitializesUValuesToNil(t *testing.T) {
	s := NewTestState()
	defer s.Close()
	u, err := s.NewUserdata(nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	MustNoErr(t, s.SetGlobalMM("UD", u))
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
	s := NewTestState()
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
	if len(out) != 1 || !out[0].IsString() || s.StringData(s.AsString(out[0])) != "still-alive" {
		t.Fatalf("unexpected coroutine result: %v", out)
	}
}

// TestNumericConcatRespectsMemLimit verifies PR #4 Round 39 P2:
// numeric operands in OP_CONCAT fast path are included in the memory-limit check.
func TestNumericConcatRespectsMemLimit(t *testing.T) {
	s := NewTestState()
	defer s.Close()
	cl, err := s.LoadChunk([]byte(`
		local n = 9223372036854775807
		return n..n..n..n..n..n..n..n..n..n..n..n..n..n..n..n..n..n..n..n
	`), "=num_concat_mem")
	if err != nil {
		t.Fatal(err)
	}
	clRef, err := s.Ref(cl)
	if err != nil {
		t.Fatal(err)
	}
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
// io.popen and registerFileUD OOM error paths terminate any started child before waiting,
// returning promptly with "not enough memory" instead of blocking until the child finishes.
func TestIOPopenOOMDoesNotWaitOnLongChild(t *testing.T) {
	sleepCmd := "sleep 3"
	if runtime.GOOS == "windows" {
		sleepCmd = "ping -n 4 127.0.0.1 > NUL"
	}

	t.Run("io_popen_oom", func(t *testing.T) {
		s := NewTestState()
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

	t.Run("registerFileUD_kills_started_child_before_wait", func(t *testing.T) {
		s := NewTestState()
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

		lf := &luaFile{f: pr, cmd: cmd}
		s.SetMemoryLimit(1)
		start := time.Now()
		err = s.registerFileUD(nil, NilValue(), lf)
		elapsed := time.Since(start)
		if err == nil || err.Error() != "not enough memory" {
			t.Fatalf("expected 'not enough memory', got %v", err)
		}
		if elapsed > time.Second {
			t.Fatalf("registerFileUD OOM waited for child instead of killing it: %v", elapsed)
		}
		if lf.cmd != nil || lf.f != nil {
			t.Fatalf("registerFileUD OOM left child/fd attached: cmd=%v f=%v", lf.cmd, lf.f)
		}
	})
}

// TestFormatPLightUserdataLogicalIdentity verifies PR #4 Round 39 P2:
// string.format("%p", x) formats encoded light userdata (debug.upvalueid tokens and
// NULL light userdata) using their logical pointer identity rather than the tag sentinel.
func TestFormatPLightUserdataLogicalIdentity(t *testing.T) {
	s := NewTestState()
	defer s.Close()
	MustNoErr(t, s.SetGlobalMM("NULL_LUD", LightUD(0)))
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
