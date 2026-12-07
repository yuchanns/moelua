package vm

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/compiler"
)

func runLuaP0(t *testing.T, s *State, name, src string) []Value {
	t.Helper()
	p, err := compiler.Compile(name, src)
	if err != nil {
		t.Fatalf("compile %s: %v", name, err)
	}
	cl, err := s.Load(p)
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	res, err := s.Call(ClosureValue(cl))
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	return res
}

// TestP0DeadThreadOpenUpvalueResurrection verifies that open upvalues belonging to an
// unreachable coroutine thread mark their captured stack value immediately during marking
// (lgc.c:347-355), preventing UAF when resurrected via ephemerons or __gc finalizers.
func TestP0DeadThreadOpenUpvalueResurrection(t *testing.T) {
	t.Run("ephemeron_resurrection", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		res := runLuaP0(t, s, "=ephemeron_upval", `
			local eph = setmetatable({}, { __mode = "k" })
			local key = {}
			do
				local co = coroutine.create(function()
					local captured = { payload = "ephemeron-ok", n = 42 }
					eph[key] = function()
						return captured.payload, captured.n
					end
					coroutine.yield()
					return captured
				end)
				assert(coroutine.resume(co))
				-- co is suspended with 'captured' as an OPEN upvalue, then becomes unreachable.
			end
			collectgarbage("collect")
			-- Churn tables to overwrite any freed Arena slots.
			local churn = {}
			for i = 1, 2000 do
				churn[i] = { payload = "CORRUPTED", n = -1 }
			end
			local fn = eph[key]
			assert(type(fn) == "function")
			local p, n = fn()
			return p, n
		`)
		if len(res) != 2 || !res[0].IsString() || s.asString(res[0]).Str() != "ephemeron-ok" || res[1].Int() != 42 {
			t.Fatalf("unexpected ephemeron upvalue result: %v", res)
		}
	})

	t.Run("finalizer_resurrection", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		res := runLuaP0(t, s, "=finalizer_upval", `
			local resurrected
			do
				local co = coroutine.create(function()
					local captured = { payload = "finalizer-ok", n = 99 }
					local fn = function()
						return captured.payload, captured.n
					end
					local sentinel = setmetatable({ fn = fn }, {
						__gc = function(self)
							resurrected = self.fn
						end
					})
					coroutine.yield(sentinel)
					return captured
				end)
				local ok, sentinel = coroutine.resume(co)
				assert(ok and sentinel)
				-- Both co and sentinel become unreachable; sentinel.__gc resurrects fn!
			end
			collectgarbage("collect")
			collectgarbage("collect")
			local churn = {}
			for i = 1, 2000 do
				churn[i] = { payload = "CORRUPTED", n = -1 }
			end
			assert(type(resurrected) == "function")
			local p, n = resurrected()
			return p, n
		`)
		if len(res) != 2 || !res[0].IsString() || s.asString(res[0]).Str() != "finalizer-ok" || res[1].Int() != 99 {
			t.Fatalf("unexpected finalizer upvalue result: %v", res)
		}
	})
}

// TestP0FastCallReturnTopAndStaleRegisters verifies:
//   - fast OP_CALL updates th.top and clears stale registers above nparams (no phantom GC roots
//     or stale debug.getlocal values),
//   - fast OP_RETURN0 / OP_RETURN1 restore caller th.top on fixed-result calls so subsequent GC
//     never wipes live locals, open upvalues, or <close> TBC slots,
//   - HostHookFunc ErrHookYield preserves live locals across GC.
func TestP0FastCallReturnTopAndStaleRegisters(t *testing.T) {
	for _, useJIT := range []bool{false, true} {
		if useJIT && !JITSupported() {
			continue
		}
		name := "interp"
		if useJIT {
			name = "jit"
		}
		t.Run(name+"/return0_preserves_locals_upvals_and_tbc", func(t *testing.T) {
			s := NewState()
			defer s.Close()
			s.OpenLibs(LibAll)
			s.SetJITEnabled(useJIT)

			res := runLuaP0(t, s, "=ret0_gc_live", `
				local closed = 0
				local function noop() end
				local function ret1() return 7 end
				local function inner()
					local a = { tag = "a" }
					local b = { tag = "b" }
					local c <close> = setmetatable({ tag = "c" }, {
						__close = function(self)
							assert(self.tag == "c")
							closed = closed + 1
						end
					})
					local function getA() return a.tag end
					for i = 1, 20 do
						noop()
						local x = ret1()
						assert(x == 7)
						local tmp = { v = i }
						if i % 5 == 0 then
							collectgarbage("collect")
						end
						assert(a.tag == "a", "local a wiped")
						assert(b.tag == "b", "local b wiped")
						assert(c.tag == "c", "tbc c wiped")
						assert(getA() == "a", "open upval a wiped")
						assert(tmp.v == i, "tmp wiped")
					end
					return a.tag, b.tag, getA()
				end
				local r1, r2, r3 = inner()
				return r1, r2, r3, closed
			`)
			if len(res) != 4 || s.asString(res[0]).Str() != "a" || s.asString(res[1]).Str() != "b" ||
				s.asString(res[2]).Str() != "a" || res[3].Int() != 1 {
				t.Fatalf("unexpected result: %v", res)
			}
		})

		t.Run(name+"/fast_call_clears_stale_registers_above_nparams", func(t *testing.T) {
			s := NewState()
			defer s.Close()
			s.OpenLibs(LibAll)
			s.SetJITEnabled(useJIT)

			res := runLuaP0(t, s, "=stale_regs", `
				local weak = setmetatable({}, { __mode = "v" })
				local function pollute(a, b, c, d, e)
					local t1 = a
					local t2 = b
					local t3 = c
					local t4 = d
					local t5 = e
					return t1 and t2 and t3 and t4 and t5 and 1
				end
				local function clean(p1)
					-- No writes to higher registers before GC: stale values from pollute/extra args
					-- must NOT survive above nparams!
					local x, y, z
					collectgarbage("collect")
					collectgarbage("collect")
					return p1, x, y, z, weak[1] == nil, weak[2] == nil, weak[3] == nil
				end
				local function driver()
					for i = 1, 10 do
						local o1, o2, o3 = {1}, {2}, {3}
						weak[1], weak[2], weak[3] = o1, o2, o3
						pollute(o1, o2, o3, {4}, {5})
						-- Also pass extra args beyond clean's 1 parameter:
						local r1, x, y, z, w1, w2, w3 = clean(i, o1, o2, o3)
						assert(r1 == i and x == nil and y == nil and z == nil)
						if i == 10 then
							local t1, t2 = {10}, {20}
							weak[4], weak[5] = t1, t2
							local function tailDriver(a, b)
								-- Pass extra args via OP_TAILCALL; clean takes only 1 param.
								return clean(99, a, b)
							end
							o1, o2, o3 = nil, nil, nil
							return tailDriver(t1, t2)
						end
					end
				end
				local r1, x, y, z, w1, w2, w3 = driver()
				return r1, w1, w2, w3, weak[4] == nil, weak[5] == nil
			`)
			if len(res) != 6 || res[0].Int() != 99 || res[1].IsFalsy() || res[2].IsFalsy() || res[3].IsFalsy() ||
				res[4].IsFalsy() || res[5].IsFalsy() {
				t.Fatalf("stale registers retained dead objects: %v", res)
			}
		})
	}

	t.Run("host_hook_yield_preserves_locals_across_gc", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		p, err := compiler.Compile("=hook_yield_gc", `
			local function noop() end
			return coroutine.create(function()
				noop()
				local a = { k = "live-a" }
				local b = { k = "live-b" }
				local c = { k = "live-c" }
				local sum = 0
				for i = 1, 50 do
					sum = sum + i
				end
				return a.k, b.k, c.k, sum
			end)
		`)
		if err != nil {
			t.Fatal(err)
		}
		cl, err := s.Load(p)
		if err != nil {
			t.Fatal(err)
		}
		rets, err := s.Call(ClosureValue(cl))
		if err != nil || len(rets) != 1 || !rets[0].IsThread() {
			t.Fatalf("create coro: %v %v", rets, err)
		}
		// Root the coroutine in a global so CollectFull() tests its live locals/frames rather
		// than collecting the unreachable coroutine object itself.
		s.SetGlobal("__p0_hook_co", rets[0])
		co := s.asThread(rets[0])
		yields := 0
		if err := s.SetHostHook(co, func(_ *State, _ *Thread, _ HookEvent, _ int) error {
			yields++
			return ErrHookYield
		}, HookMaskCount, 5); err != nil {
			t.Fatalf("SetHostHook failed: %v", err)
		}

		for {
			vals, yielded, rerr := s.Resume(co)
			if rerr != nil {
				t.Fatalf("resume failed after %d hook yields: %v", yields, rerr)
			}
			if yielded {
				s.CollectFull()
				continue
			}
			if len(vals) != 4 || s.asString(vals[0]).Str() != "live-a" ||
				s.asString(vals[1]).Str() != "live-b" || s.asString(vals[2]).Str() != "live-c" ||
				vals[3].Int() != 1275 {
				t.Fatalf("locals corrupted after hook-yield GC: %v", vals)
			}
			break
		}
		if yields == 0 {
			t.Fatalf("expected at least one HostHookFunc yield")
		}
	})
}

// TestP0RequireNumberAndEmergencyGCPinning verifies:
//   - require(number) keeps its interned short-string key rooted across searcher & loader GC,
//   - io.lines(filename), searcher_lua, and searchFSModule pin Arena objects across emergency GC.
func TestP0RequireNumberAndEmergencyGCPinning(t *testing.T) {
	t.Run("require_number_key_rooted_across_gc", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		res := runLuaP0(t, s, "=require_num", `
			local calls = 0
			table.insert(package.searchers, 1, function(modname)
				if modname == "987654" then
					collectgarbage("collect")
					-- Churn short strings so any unrooted short string slot would be reused.
					for i = 1, 500 do local _ = "churn_" .. i end
					collectgarbage("collect")
					return function(name, extra)
						calls = calls + 1
						collectgarbage("collect")
						for i = 1, 500 do local _ = "loader_" .. i end
						collectgarbage("collect")
						return { name = name, extra = extra, ok = true }
					end, "extra-tag"
				end
			end)
			local m1 = require(987654)
			local m2 = require(987654)
			assert(m1 == m2, "expected cached module")
			assert(package.loaded["987654"] == m1, "package.loaded key corrupted")
			return m1.name, m1.extra, calls
		`)
		if len(res) != 3 || s.asString(res[0]).Str() != "987654" ||
			s.asString(res[1]).Str() != "extra-tag" || res[2].Int() != 1 {
			t.Fatalf("require(number) failed: %v", res)
		}
	})

	t.Run("io_lines_searcher_lua_and_fs_pin_across_emergency_gc", func(t *testing.T) {
		dir := t.TempDir()
		dataFile := filepath.Join(dir, "lines.txt")
		if err := os.WriteFile(dataFile, []byte("alpha\nbeta\ngamma\n"), 0644); err != nil {
			t.Fatal(err)
		}
		luaMod := filepath.Join(dir, "diskmod.lua")
		if err := os.WriteFile(luaMod, []byte("return { from = 'disk', v = 123 }\n"), 0644); err != nil {
			t.Fatal(err)
		}

		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)
		s.AddFS(fstest.MapFS{
			"fsmod.lua": {Data: []byte("return { from = 'fs', v = 456 }\n")},
		})
		s.SetMemoryLimit(512 << 10)

		src := fmt.Sprintf(`
			package.path = %q
			-- Fill heap with disposable garbage so TryAllocNative/nativeLoadFile/TryIntern
			-- repeatedly trigger collectEmergency().
			local function churn()
				local tmp = {}
				for i = 1, 800 do tmp[i] = "garbage_payload_" .. i end
			end
			for round = 1, 5 do
				churn()
				local out = {}
				for line in io.lines(%q) do
					out[#out + 1] = line
				end
				assert(#out == 3 and out[1] == "alpha" and out[3] == "gamma")

				package.loaded["diskmod"] = nil
				churn()
				local m1 = require("diskmod")
				assert(m1.from == "disk" and m1.v == 123)

				package.loaded["fsmod"] = nil
				churn()
				local m2 = require("fsmod")
				assert(m2.from == "fs" and m2.v == 456)
			end
			return "ok"
		`, filepath.Join(dir, "?.lua")+";?.lua", dataFile)

		res := runLuaP0(t, s, "=pin_emergency_gc", src)
		if len(res) != 1 || s.asString(res[0]).Str() != "ok" {
			t.Fatalf("unexpected result: %v", res)
		}
	})
}

// TestP0UnboundedStdlibGuardAndTableCreatePack verifies:
//   - stdlib buffers (string.rep, string.pack, package.searchpath, table.concat, string.gsub,
//     string.format, OP_CONCAT) enforce State.SetMemoryLimit cleanly and check MAX_SIZE overflow,
//   - table.pack never dereferences nil on OOM, and table.create / TryNewTable never leak
//     s.memExceeded.
func TestP0UnboundedStdlibGuardAndTableCreatePack(t *testing.T) {
	t.Run("stdlib_buf_memlimit_and_max_size_overflow", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		// Without memLimit, official MAX_SIZE arithmetic overflow still errors cleanly.
		resOverflow := runLuaP0(t, s, "=max_size_overflow", `
			local ok1, err1 = pcall(string.rep, "a", math.maxinteger)
			assert(not ok1 and tostring(err1):find("resulting string too large", 1, true), tostring(err1))
			return "ok"
		`)
		if len(resOverflow) != 1 || s.asString(resOverflow[0]).Str() != "ok" {
			t.Fatalf("unexpected overflow result: %v", resOverflow)
		}

		// Under an explicit State memory limit, stdlib buffer builders fail with "not enough memory".
		s.CollectFull()
		s.SetMemoryLimit(s.MemoryUsage() + (512 << 10))
		res2 := runLuaP0(t, s, "=buf_guard_bounded", `
			local okRep, errRep = pcall(string.rep, "a", 1 << 20)
			assert(not okRep and tostring(errRep):find("not enough memory", 1, true), tostring(errRep))

			local okPack, errPack = pcall(string.pack, "c1048576", "")
			assert(not okPack and tostring(errPack):find("not enough memory", 1, true), tostring(errPack))

			local bigSepSrc = string.rep(".", 1 << 10)
			local bigRep = string.rep("x", 1 << 10)
			local okSP, errSP = pcall(package.searchpath, bigSepSrc, "?", ".", bigRep)
			assert(not okSP and tostring(errSP):find("not enough memory", 1, true), tostring(errSP))

			local chunk = string.rep("a", 64 << 10)
			local parts = {}
			for i = 1, 16 do parts[i] = chunk end
			local ok1, err1 = pcall(table.concat, parts)
			assert(not ok1 and tostring(err1):find("not enough memory", 1, true), tostring(err1))

			local ok2, err2 = pcall(string.gsub, string.rep("a", 16), "a", chunk)
			assert(not ok2 and tostring(err2):find("not enough memory", 1, true), tostring(err2))

			local ok3, err3 = pcall(string.format, string.rep("%s", 16),
				chunk, chunk, chunk, chunk, chunk, chunk, chunk, chunk,
				chunk, chunk, chunk, chunk, chunk, chunk, chunk, chunk)
			assert(not ok3 and tostring(err3):find("not enough memory", 1, true), tostring(err3))

			local ok4, err4 = pcall(function()
				return chunk .. chunk .. chunk .. chunk .. chunk .. chunk .. chunk .. chunk .. chunk .. chunk
			end)
			assert(not ok4 and tostring(err4):find("not enough memory", 1, true), tostring(err4))

			return "ok"
		`)
		if len(res2) != 1 || s.asString(res2[0]).Str() != "ok" {
			t.Fatalf("unexpected bounded result: %v", res2)
		}
	})

	t.Run("table_pack_and_create_no_nil_deref_or_memExceeded_leak", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		// Tight memory limit: TryNewTable, table.create, and table.pack must fail cleanly with
		// memError and leave s.memExceeded == false.
		s.SetMemoryLimit(s.MemoryUsage() + 64)
		if _, err := s.TryNewTable(0, 1000); !isMemError(err) {
			t.Fatalf("TryNewTable expected memError, got %v", err)
		}
		if s.memExceeded {
			t.Fatalf("TryNewTable leaked s.memExceeded=true")
		}
		if _, err := nativeTableCreate(s, []Value{IntValue(0), IntValue(1000)}); !isMemError(err) {
			t.Fatalf("nativeTableCreate expected memError, got %v", err)
		}
		if s.memExceeded {
			t.Fatalf("nativeTableCreate leaked s.memExceeded=true")
		}

		// Force arena failure inside NewTable directly (bypassing checkMem) to ensure
		// table.pack handles t == nil and clears s.memExceeded without nil-pointer deref.
		s.SetMemoryLimit(0)
		s.memExceeded = true
		if _, err := nativeTablePack(s, []Value{IntValue(1), IntValue(2)}); !isMemError(err) {
			t.Fatalf("nativeTablePack expected memError on pending memExceeded, got %v", err)
		}
		if s.memExceeded {
			t.Fatalf("nativeTablePack leaked s.memExceeded=true")
		}
	})
}

// TestP0VerifyBackwardGotoOPCloseMaxStack verifies C1: bytecode.Verify accepts legal
// OP_CLOSE A=MaxStackSize emitted by backward gotos crossing trailing const/global decls,
// while still rejecting A > MaxStackSize.
func TestP0VerifyBackwardGotoOPCloseMaxStack(t *testing.T) {
	src := `
		local out = {}
		local i = 0
		::again::
		i = i + 1
		local captured = i
		out[i] = function() return captured end
		local constVal <const> = 42
		if i < 3 then
			goto again
		end
		return out[1](), out[2](), out[3](), constVal
	`
	p, err := compiler.Compile("=goto_const_close", src)
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	if err := bytecode.Verify(p); err != nil {
		t.Fatalf("verify failed: %v", err)
	}
	// Also test Lua 5.5 global declaration at end of block with backward goto.
	srcGlobal := `
		local out = {}
		local i = 0
		::loop::
		i = i + 1
		local x = i * 10
		out[i] = function() return x end
		global g_decl_only
		if i < 2 then
			goto loop
		end
		return out[1](), out[2]()
	`
	p2, err := compiler.Compile("=goto_global_close", srcGlobal)
	if err != nil {
		t.Fatalf("compile global-decl goto failed: %v", err)
	}
	if err := bytecode.Verify(p2); err != nil {
		t.Fatalf("verify global-decl goto failed: %v", err)
	}
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)
	res1 := runLuaP0(t, s, "=goto_const_run", src)
	if len(res1) != 4 || res1[0].Int() != 1 || res1[1].Int() != 2 || res1[2].Int() != 3 || res1[3].Int() != 42 {
		t.Fatalf("goto_const_run = %v", res1)
	}
	res2 := runLuaP0(t, s, "=goto_global_run", srcGlobal)
	if len(res2) != 2 || res2[0].Int() != 10 || res2[1].Int() != 20 {
		t.Fatalf("goto_global_run = %v", res2)
	}

	// Synthetic verify check: OP_CLOSE A == MaxStackSize succeeds, A == MaxStackSize+1 fails.
	okProto := &bytecode.Proto{
		MaxStackSize: 2,
		Code: []bytecode.Instruction{
			bytecode.Instruction(bytecode.OP_CLOSE) | (2 << bytecode.PosA),
			bytecode.Instruction(bytecode.OP_RETURN0),
		},
	}
	if err := bytecode.Verify(okProto); err != nil {
		t.Fatalf("OP_CLOSE A=MaxStackSize should verify, got %v", err)
	}
	badProto := &bytecode.Proto{
		MaxStackSize: 2,
		Code: []bytecode.Instruction{
			bytecode.Instruction(bytecode.OP_CLOSE) | (3 << bytecode.PosA),
			bytecode.Instruction(bytecode.OP_RETURN0),
		},
	}
	if err := bytecode.Verify(badProto); err == nil || !strings.Contains(err.Error(), "OP_CLOSE") {
		t.Fatalf("OP_CLOSE A>MaxStackSize should fail verify, got %v", err)
	}
}
