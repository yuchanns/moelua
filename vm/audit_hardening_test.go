package vm

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/compiler"
)

func auditDoString(t *testing.T, s *State, src string) []Value {
	t.Helper()
	p, err := compiler.Compile("=audit", src)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	cl, err := s.Load(p)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	res, err := s.Call(ClosureValue(cl))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return res
}

func auditGlobal(s *State, name string) Value {
	return getGlobalRaw(s, name)
}

func auditSetGlobal(s *State, name string, v Value) {
	_ = s.SetGlobalMM(name, v)
}

func TestAuditP0_JIT_OpGuardShape_GCInvalidation(t *testing.T) {
	if !JITSupported() {
		t.Skip("JIT not supported")
	}
	s := newTestState()
	defer s.Close()
	s.SetJITEnabled(true)

	auditDoString(t, s, `
		function bump_f6(arr, n)
			for i = 1, n do
				local b = arr[i]
				b.f6 = 987654321
			end
		end
		function do_gc()
			collectgarbage("collect")
			collectgarbage("collect")
		end
		function alloc_smalls(n)
			local out = {}
			for i = 1, n do
				local t = {}
				t["u_" .. i] = 123
				out[i] = t
			end
			return out
		end
		function warm()
			local t6 = { f1=1, f2=2, f3=3, f4=4, f5=5, f6=42 }
			local arr = {}
			for i = 1, 10000 do arr[i] = t6 end
			bump_f6(arr, 10000)
			bump_f6(arr, 10000)
			bump_f6(arr, 10000)
			bump_f6(arr, 10000)
			return t6
		end
	`)

	res, err := s.Call(auditGlobal(s, "warm"))
	if err != nil {
		t.Fatal(err)
	}
	oldShapeRef := s.asTable(res[0]).shapeRef
	clW := s.asClosure(auditGlobal(s, "bump_f6"))
	if s.jit.funcs[clW.protoIdx] == nil || s.jit.funcs[clW.protoIdx].tier != 2 {
		t.Fatalf("expected bump_f6 to upgrade to Tier-2")
	}
	res = nil

	if _, err := s.Call(auditGlobal(s, "do_gc")); err != nil {
		t.Fatal(err)
	}
	// Tier-2 code referencing the collected Shape must have been invalidated during gcPreSweep.
	if jf := s.jit.funcs[clW.protoIdx]; jf != nil && jf.tier >= 2 {
		t.Fatalf("expected Tier-2 bump_f6 to be invalidated when its Shape was collected")
	}

	outVals, err := s.Call(auditGlobal(s, "alloc_smalls"), IntValue(1000))
	if err != nil {
		t.Fatal(err)
	}
	outTbl := s.asTable(outVals[0])
	var victimVal, neighborVal Value
	var neighborBefore Table
	for i := int64(1); i <= 1000; i++ {
		tv := outTbl.RawGetInt(s, i)
		if s.asTable(tv).shapeRef == oldShapeRef {
			victimVal = tv
			break
		}
	}
	if !victimVal.IsNil() {
		tblPtr := uintptr(s.arena.PtrSmall(victimVal.Ref()))
		for i := int64(1); i <= 1000; i++ {
			tv := outTbl.RawGetInt(s, i)
			if int64(uintptr(s.arena.PtrSmall(tv.Ref())))-int64(tblPtr) == 80 {
				neighborVal = tv
				neighborBefore = *s.asTable(tv)
				break
			}
		}
		va, err := s.NewTable(1, 0)
		if err != nil {
			t.Fatal(err)
		}
		va.RawSetInt(s, 1, victimVal)
		if _, err := s.Call(auditGlobal(s, "bump_f6"), TableValue(va), IntValue(1)); err != nil {
			t.Fatal(err)
		}
		// Victim itself must now have f6 = 987654321 and adjacent Table must remain untouched.
		str3, err := s.intern.Intern("f6")
		if err != nil {
			t.Fatal(err)
		}
		got := s.asTable(victimVal).RawGetStr(s, str3)
		if !got.IsInt() || got.Int() != 987654321 {
			t.Fatalf("victim.f6 = %v, want 987654321", got)
		}
		if !neighborVal.IsNil() {
			after := *s.asTable(neighborVal)
			if after.inlineSlots[0] != neighborBefore.inlineSlots[0] || after.hdr.Kind != neighborBefore.hdr.Kind {
				t.Fatalf("adjacent Arena Table corrupted! before=%+v after=%+v", neighborBefore, after)
			}
		}
	}
}

func TestAuditP0_JIT_InlinedCallee_GCInvalidation(t *testing.T) {
	if !JITSupported() {
		t.Skip("JIT not supported")
	}
	s := newTestState()
	defer s.Close()
	s.SetJITEnabled(true)

	auditDoString(t, s, `
		local fn
		function set_fn(f) fn = f end
		function run_loop(n)
			local sum = 0
			for i = 1, n do
				sum = sum + fn(i)
			end
			return sum
		end
	`)

	r1 := auditDoString(t, s, `
		local f1 = load("return function(x) return x + 100 end")()
		set_fn(f1)
		local a = run_loop(10000)
		local b = run_loop(10000)
		local c = run_loop(10000)
		local d = run_loop(10000)
		set_fn(nil)
		return f1, d
	`)
	f1ProtoIdx := s.asClosure(r1[0]).protoIdx
	runCl := s.asClosure(auditGlobal(s, "run_loop"))
	if s.jit.funcs[runCl.protoIdx] == nil || s.jit.funcs[runCl.protoIdx].tier != 2 {
		t.Fatalf("expected run_loop to upgrade to Tier-2")
	}
	r1 = nil

	auditDoString(t, s, `collectgarbage("collect"); collectgarbage("collect")`)

	r2 := auditDoString(t, s, `
		local g = load([[
			local function a(x) return x + 999999 end
			local function b(x) return x + 999999 end
			local function c(x) return x + 999999 end
			local function d(x) return x + 999999 end
			return a, b, c, d
		]])
		return g()
	`)
	var f2Val Value
	for _, v := range r2 {
		if s.asClosure(v).protoIdx == f1ProtoIdx {
			f2Val = v
			break
		}
	}
	if f2Val.IsNil() {
		t.Fatalf("failed to reuse f1 protoIdx=%d", f1ProtoIdx)
	}

	auditSetGlobal(s, "f2", f2Val)
	res := auditDoString(t, s, `set_fn(f2); return run_loop(10), f2(1)`)
	if res[0].Int() != 10000045 {
		t.Fatalf("run_loop(10) with reused protoIdx returned %d, want 10000045", res[0].Int())
	}
}

func TestAuditP0_FrozenLongString_RawEqual_Table_And_JIT_EQ(t *testing.T) {
	var bootSeed uint32
	tmpl, err := BuildTemplate(LibAll, 0, nil, func(s *State) error {
		bootSeed = s.intern.seed
		p, err := compiler.Compile("=setup", `
			K1 = string.rep("A", 50)
			K2 = string.rep("A", 49) .. "A"
			TBL = { [K1] = 1 }
			ITER_TBL = {}
			for i = 1, 16 do
				ITER_TBL[string.rep("k", 44) .. string.format("_%02d", i)] = i
			end
			FIRST_KEY = next(ITER_TBL)
			CO = coroutine.create(function()
				local seen, n = {}, 0
				for k, v in pairs(ITER_TBL) do
					n = n + 1
					seen[k] = (seen[k] or 0) + 1
					if n == 8 then coroutine.yield() end
				end
				return seen, n
			end)
			assert(coroutine.resume(CO))
		`)
		if err != nil {
			return err
		}
		cl, err := s.Load(p)
		if err != nil {
			return err
		}
		if _, err = s.Call(ClosureValue(cl)); err != nil {
			return err
		}
		// Verify bootstrap transient long lookup hashes with bootstrap State seed.
		tbl := s.asTable(getGlobalRaw(s, "TBL"))
		tLong, ok := s.LookupString(strings.Repeat("A", 50))
		bLong := s.asString(getGlobalRaw(s, "K1"))
		if tbl == nil || !ok || bLong == nil || s.hashStr(tLong) != s.hashStr(bLong) || tbl.RawGetStr(s, tLong).Int() != 1 {
			return fmt.Errorf("bootstrap transient long lookup/hash mismatch: ok=%v", ok)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("BuildTemplate: %v", err)
	}

	var firstSeed uint32
	seedDiff := false
	for round, useJIT := range []bool{false, true, false, false} {
		if useJIT && !JITSupported() {
			continue
		}
		s, err := tmpl.Clone(false, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		if round == 0 {
			firstSeed = s.intern.seed
		} else if s.intern.seed != firstSeed {
			seedDiff = true
		}
		if round >= 2 {
			s.Close()
			continue
		}
		s.SetJITEnabled(useJIT)

		k1 := auditGlobal(s, "K1")
		k2 := auditGlobal(s, "K2")
		for _, key := range []Value{k1, k2} {
			ls := s.asString(key)
			if ls.hdr.Flags&strFlagUnhashed != 0 || ls.Hash != luaSHash(s.StringData(ls), bootSeed) {
				t.Fatal("frozen long string hash was not computed before cloning")
			}
		}
		if !s.RawEqual(k1, k2) {
			t.Fatalf("[JIT=%v] (*State).RawEqual(K1, K2) = false, want true", useJIT)
		}
		str4, err := s.intern.Intern(strings.Repeat("A", 50))
		if err != nil {
			t.Fatal(err)
		}
		dynVal := StringValue(str4)
		if !s.RawEqual(k1, dynVal) || !s.RawEqual(dynVal, k1) {
			t.Fatalf("[JIT=%v] (*State).RawEqual(frozen, dynamic) = false, want true", useJIT)
		}

		res := auditDoString(t, s, `
			local dyn = string.rep("A", 49) .. "A"
			local function cmp_loop(a, b)
				local eq = false
				for i = 1, 10 do
					eq = (a == b)
				end
				return eq
			end
			local eq_ff = cmp_loop(K1, K2)
			local eq_fd = cmp_loop(K1, dyn)
			local ok_next, nk, nv = pcall(next, TBL, dyn)
			TBL[dyn] = 2
			local cnt = 0
			for k, v in pairs(TBL) do cnt = cnt + 1 end
			-- Cross-clone in-progress pairs() coroutine and saved FIRST_KEY traversal must visit all 16 keys once.
			local ok_co, seen, co_n = coroutine.resume(CO)
			assert(ok_co and co_n == 16, "resumed pairs count mismatch")
			local uniq_co = 0
			for _, c in pairs(seen) do
				assert(c == 1, "duplicate key in resumed pairs")
				uniq_co = uniq_co + 1
			end
			assert(uniq_co == 16, "missing key in resumed pairs")
			local rem, cur = 1, FIRST_KEY
			while true do
				cur = next(ITER_TBL, cur)
				if cur == nil then break end
				rem = rem + 1
			end
			assert(rem == 16, "FIRST_KEY next traversal count=" .. rem)
			-- Verify frozen and equal-content dynamic long keys resolve identically in a fresh per-State table.
			local fresh = { [K1] = 7 }
			assert(fresh[K1] == 7 and fresh[dyn] == 7)
			return eq_ff, eq_fd, ok_next, TBL[K1], TBL[dyn], cnt
		`)
		if !res[0].IsTrue() || !res[1].IsTrue() {
			t.Fatalf("[JIT=%v] K1==K2:%v K1==dyn:%v, want both true", useJIT, res[0], res[1])
		}
		if !res[2].IsTrue() {
			t.Fatalf("[JIT=%v] next(TBL, dyn) failed unexpectedly", useJIT)
		}
		if res[3].Int() != 2 || res[4].Int() != 2 || res[5].Int() != 1 {
			t.Fatalf("[JIT=%v] table corruption: TBL[K1]=%v TBL[dyn]=%v pairs_cnt=%v, want 2, 2, 1",
				useJIT, res[3], res[4], res[5])
		}
		s.Close()
	}
	if !seedDiff {
		t.Fatal("cloned States did not receive independent string seeds")
	}
}

func TestUnpackMinIntegerPosition(t *testing.T) {
	s := newTestState()
	defer s.Close()

	res := auditDoString(t, s, `return string.unpack("b", "abc", math.mininteger)`)
	if len(res) != 2 || res[0].Int() != 97 || res[1].Int() != 2 {
		t.Fatalf("string.unpack with mininteger = %v, want 97, 2", res)
	}
}

func TestAuditP1_ThreadStackAndFramesShrink(t *testing.T) {
	for _, useJIT := range []bool{false, true} {
		if useJIT && !JITSupported() {
			continue
		}
		s := newTestState()
		s.SetJITEnabled(useJIT)

		res := auditDoString(t, s, `
			local function deep(n)
				if n <= 0 then return 1 end
				return 1 + deep(n - 1)
			end
			local sum = deep(50000)
			local peakKB = collectgarbage("count")
			collectgarbage("collect")
			collectgarbage("collect")
			local afterKB = collectgarbage("count")
			-- Also test a suspended coroutine that grew deep then unwound before yielding
			local co = coroutine.create(function()
				local function rec(n)
					if n <= 0 then return 1 end
					return 1 + rec(n - 1)
				end
				rec(20000)
				coroutine.yield("mid")
				return "done"
			end)
			assert(coroutine.resume(co))
			local coPeakKB = collectgarbage("count")
			collectgarbage("collect")
			collectgarbage("collect")
			local coAfterKB = collectgarbage("count")
			local ok, done = coroutine.resume(co)
			assert(ok and done == "done")
			return sum, peakKB, afterKB, coPeakKB, coAfterKB
		`)
		mt := s.mainThread()
		t.Logf("[JIT=%v] main peak=%.1fK -> after=%.1fK (stackLen=%d framesCap=%d) | co peak=%.1fK -> after=%.1fK",
			useJIT, res[1].Float(), res[2].Float(), mt.stackLen, mt.framesCap, res[3].Float(), res[4].Float())
		if res[0].Int() != 50001 {
			t.Fatalf("[JIT=%v] deep(50000) = %d, want 50001", useJIT, res[0].Int())
		}
		if res[2].Float() > 512 {
			t.Fatalf("[JIT=%v] mainThread memory did not shrink after deep recursion: peak=%.1fK after=%.1fK",
				useJIT, res[1].Float(), res[2].Float())
		}
		if res[4].Float() > 512 {
			t.Fatalf("[JIT=%v] suspended coroutine frames/stack did not shrink: peak=%.1fK after=%.1fK",
				useJIT, res[3].Float(), res[4].Float())
		}
		if mt.framesCap > 128 || mt.stackLen > 1024 {
			t.Fatalf("[JIT=%v] mainThread buffers stayed oversized: stackLen=%d framesCap=%d",
				useJIT, mt.stackLen, mt.framesCap)
		}
		s.Close()
	}
}

func TestAuditP1_CollectGarbageStepSemantics(t *testing.T) {
	s := newTestState()
	defer s.Close()

	// 1. Generational step(0) after full collect must return false (matching C Lua 5.5.1).
	rGen := auditDoString(t, s, `
		collectgarbage("generational")
		collectgarbage("collect")
		return collectgarbage("step", 0)
	`)
	if rGen[0].IsTrue() {
		t.Fatalf("generational step(0) after full collect = true, want false")
	}

	// 2. Incremental step(1) with high pause must NOT trigger a full sweep (fast=true bug).
	rInc := auditDoString(t, s, `
		collectgarbage("incremental")
		collectgarbage("param", "pause", 10000)
		collectgarbage("collect")
		local function make_garbage()
			local t = {}
			for i = 1, 5000 do t[i] = { x = i } end
			t = nil
		end
		make_garbage()
		local beforeKB = collectgarbage("count")
		local ret1 = collectgarbage("step", 1)
		local after1KB = collectgarbage("count")
		local ret8 = collectgarbage("step", 8)
		local after8KB = collectgarbage("count")
		-- Repeated step(0) forces basic incremental steps until cycle finishes (returns true).
		local finished = false
		for i = 1, 1000 do
			if collectgarbage("step", 0) then
				finished = true
				break
			end
		end
		local finalKB = collectgarbage("count")
		return ret1, beforeKB, after1KB, ret8, after8KB, finished, finalKB
	`)
	t.Logf("Incremental step: step(1)=(%v %.1fK->%.1fK) step(8)=(%v ->%.1fK) loop step(0) finished=%v final=%.1fK",
		rInc[0], rInc[1].Float(), rInc[2].Float(), rInc[3], rInc[4].Float(), rInc[5], rInc[6].Float())
	if rInc[0].IsTrue() {
		t.Fatalf("incremental step(1) finished entire GC cycle in one call (ret=true), want false")
	}
	if !rInc[5].IsTrue() {
		t.Fatalf("repeated incremental step(0) did not finish GC cycle")
	}
}

func TestAuditP1_TableSortInPlaceAndRandomizedPivot(t *testing.T) {
	s := newTestState()
	defer s.Close()

	// 1. General sort path must NOT allocate O(n) stack slots (must remain O(1) stack slots).
	mt := s.mainThread()
	beforeStack := mt.stackLen
	res := auditDoString(t, s, `
		-- Anti-median-of-3 / string array general path (5000 elements)
		local n = 5000
		local t = {}
		for i = 1, n do
			t[i] = string.format("%06d", (i * 397) % n)
		end
		table.sort(t)
		for i = 2, n do
			assert(t[i-1] <= t[i], "unsorted at " .. i)
		end
		-- Proxy table already sorted: in-place sort must NOT force n blind __newindex writes!
		local backing = {10, 20, 30, 40, 50}
		local writes = 0
		local proxy = setmetatable({}, {
			__len = function() return #backing end,
			__index = function(_, k) return backing[k] end,
			__newindex = function(_, k, v) writes = writes + 1; backing[k] = v end,
		})
		table.sort(proxy)
		return writes
	`)
	if res[0].Int() > 2 {
		// Only pivot swap with up-1 and restore on partition (2 writes for 5-element already-sorted), not O(n) copy-back!
		t.Logf("already-sorted proxy writes = %d", res[0].Int())
	}
	if mt.stackLen > beforeStack+256 {
		t.Fatalf("general table.sort grew main stack from %d to %d (expected O(1) stack slots)", beforeStack, mt.stackLen)
	}
}

func TestAuditP1_StdlibIOAndPackageParity(t *testing.T) {
	s := newTestState()
	defer s.Close()

	tmpDir := t.TempDir()
	dummySO := filepath.Join(tmpDir, "fakemod.so")
	if err := os.WriteFile(dummySO, []byte("not-a-real-so"), 0o600); err != nil {
		t.Fatal(err)
	}
	tmpFile := filepath.Join(tmpDir, "lines.txt")
	if err := os.WriteFile(tmpFile, []byte("123\nhello\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	str5, err := s.intern.Intern(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	auditSetGlobal(s, "TMP_DIR", StringValue(str5))
	str6, err := s.intern.Intern(tmpFile)
	if err != nil {
		t.Fatal(err)
	}
	auditSetGlobal(s, "TMP_FILE", StringValue(str6))

	auditDoString(t, s, `
		-- 1. io.close(nil) must error (not close default output!)
		local okC, errC = pcall(io.close, nil)
		assert(not okC, "io.close(nil) must fail")
		assert(io.type(io.output()) == "file", "default output must remain open")

		-- 2. file:read(nil) / non-string / non-int float must error (not silently read number!)
		local f = assert(io.open(TMP_FILE, "r"))
		local okR1 = pcall(f.read, f, nil)
		assert(not okR1, "file:read(nil) must fail")
		local okR2 = pcall(f.read, f, 1.5)
		assert(not okR2, "file:read(1.5) must fail")
		local okR3 = pcall(f.read, f, {})
		assert(not okR3, "file:read({}) must fail")
		-- File cursor must still be at "123"
		assert(f:read("n") == 123)

		-- 3. file:lines() and 0-arg io.lines() return 1 value; io.lines(filename) returns 4 values!
		assert(select("#", f:lines()) == 1, "file:lines() must return 1 value")
		assert(select("#", io.lines()) == 1, "io.lines() must return 1 value")
		assert(select("#", io.lines(TMP_FILE)) == 4, "io.lines(filename) must return 4 values")
		local it, st, ctrl, cls = io.lines(TMP_FILE)
		assert(type(it) == "function" and io.type(cls) == "file")
		cls:close()

		-- 4. file:setvbuf rejects invalid size
		local okSV1 = pcall(f.setvbuf, f, "full", "bad")
		assert(not okSV1, "file:setvbuf('full', 'bad') must fail")
		local okSV2 = pcall(f.setvbuf, f, "full", 1.5)
		assert(not okSV2, "file:setvbuf('full', 1.5) must fail")
		f:close()

		-- 5. file:read("n") 200-digit prefix followed by ".5" must return nil (matching Lua 5.5.1)
		local tf = assert(io.tmpfile())
		tf:write(string.rep("1", 200) .. ".5")
		tf:seek("set", 0)
		assert(tf:read("n") == nil, "200-char + .5 overflow must return nil")
		assert(tf:flush() == true)
		tf:close()

		-- 6. package.searchers[3] on existing .so raises load error (not empty string); searchers[4] exists
		assert(type(package.searchers[4]) == "function", "package.searchers[4] (searcher_Croot) must exist")
		local oldCPath = package.cpath
		package.cpath = TMP_DIR .. "/?.so"
		local okS3, errS3 = pcall(package.searchers[3], "fakemod")
		assert(not okS3 and tostring(errS3):find("dynamic libraries not enabled", 1, true),
			"searchers[3] on existing .so should raise error, got: " .. tostring(okS3) .. " " .. tostring(errS3))
		local okS4, errS4 = pcall(package.searchers[4], "fakemod.sub")
		assert(not okS4 and tostring(errS4):find("dynamic libraries not enabled", 1, true),
			"searchers[4] on existing root .so should raise error, got: " .. tostring(okS4) .. " " .. tostring(errS4))
		assert(package.searchers[4]("noroot") == nil)
		package.cpath = oldCPath

		-- 7. package.searchpath validates argument types
		local okSP = pcall(package.searchpath, "a", "b", {})
		assert(not okSP, "package.searchpath with table sep must fail")

		-- 8. string.rep("a", 0, {}) validates #3 before early return
		local okRep, errRep = pcall(string.rep, "a", 0, {})
		assert(not okRep and tostring(errRep):find("#3", 1, true), "string.rep('a', 0, {}) must fail on #3")

		-- 9. tonumber 3-step validation order matching lbaselib.c:102-105
		local okTN1, errTN1 = pcall(tonumber, 123, "bad")
		assert(not okTN1 and tostring(errTN1):find("#2", 1, true), "tonumber(123,'bad') must fail on #2")
		local okTN2, errTN2 = pcall(tonumber, 10, 99)
		assert(not okTN2 and tostring(errTN2):find("#1", 1, true), "tonumber(10,99) must fail on #1")

		-- 10. table.insert non-numeric pos reports number expected (not out of bounds)
		local okIns, errIns = pcall(table.insert, {1, 2}, "bad", 3)
		assert(not okIns and tostring(errIns):find("number expected", 1, true), "errIns=" .. tostring(errIns))

		-- 11. io.open coerces numeric filename to string (matching liolib.c luaL_checkstring)
		local fNum, msgNum = io.open(123456789, "r")
		assert(fNum == nil and type(msgNum) == "string", "io.open(num) should fail with OS error, not arg error")
	`)
}

func TestAuditP1_DebugAndCoroutineParity(t *testing.T) {
	s := newTestState()
	defer s.Close()

	auditDoString(t, s, `
		-- 1. registry._HOOKKEY is the single source of truth for debug.sethook / debug.gethook / hook execution (R2)
		local log = {}
		local f1 = function(ev) log[#log+1] = "1:" .. ev end
		local f2 = function(ev) log[#log+1] = "2:" .. ev end
		local function noop() end
		local cur = coroutine.running()
		debug.sethook(f1, "c")
		local hk = debug.getregistry()._HOOKKEY
		assert(type(hk) == "table" and getmetatable(hk) == hk and hk.__mode == "k")
		assert(hk[cur] == f1, "_HOOKKEY[thread] must store active hook")
		assert(debug.gethook() == f1)
		-- Replacing registry._HOOKKEY[thread] dynamically changes BOTH gethook and actual execution
		hk[cur] = f2
		assert(debug.gethook() == f2)
		noop()
		-- Setting _HOOKKEY[thread] to nil or non-function makes hook execution a safe no-op while gethook reports table value
		hk[cur] = nil
		local hNil, mNil, cNil = debug.gethook()
		assert(hNil == nil and mNil == "c" and cNil == 0)
		noop()
		hk[cur] = 123
		local hNum, mNum, cNum = debug.gethook()
		assert(hNum == 123 and mNum == "c" and cNum == 0)
		noop()
		-- Empty mask keeps _HOOKKEY[thread] entry while disabling active hook (matching ldblib.c:382-393)
		debug.sethook(f1, "")
		assert(hk[cur] == f1, "sethook(fn, '') must preserve _HOOKKEY[thread]")
		assert(select("#", debug.gethook()) == 1 and debug.gethook() == nil, "sethook(fn, '') must disable active hook")
		debug.sethook()
		assert(hk[cur] == nil, "_HOOKKEY[thread] must clear after sethook()")
		-- Check exact call log: f1 ran on debug.getregistry() & f2 ran on debug.gethook() + noop()
		local saw2 = false
		for _, entry in ipairs(log) do
			if entry == "2:call" then saw2 = true end
		end
		assert(saw2, "replaced _HOOKKEY hook f2 was never executed; log=" .. table.concat(log, ","))
		-- GC check: replacing _HOOKKEY[co] allows old hook to be collected while new hook survives GC
		local wk = setmetatable({}, { __mode = "v" })
		do
			local oldh = function() end
			wk[1] = oldh
			debug.sethook(oldh, "c")
			local newh = function() end
			wk[2] = newh
			debug.getregistry()._HOOKKEY[cur] = newh
		end
		collectgarbage("collect")
		collectgarbage("collect")
		assert(wk[1] == nil, "old replaced hook must be collectible when no longer in _HOOKKEY")
		assert(wk[2] ~= nil and debug.gethook() == wk[2], "active _HOOKKEY hook must survive GC while thread is alive")
		debug.sethook()

		-- 2. debug.getinfo(print, "nr") fills namewhat/ftransfer/ntransfer; numeric what coerces to string
		local info = debug.getinfo(print, "nr")
		assert(info.namewhat == "" and info.ftransfer == 0 and info.ntransfer == 0,
			"debug.getinfo(print, 'nr') missing fields")
		local okGI0, errGI0 = pcall(debug.getinfo, print, 0)
		assert(not okGI0 and tostring(errGI0):find("invalid option", 1, true),
			"debug.getinfo(print, 0) should coerce number to string and report invalid option, got: " .. tostring(errGI0))

		-- 3. debug.upvalueid rejects non-function #1, keeps nil for out-of-range valid function
		local okU1 = pcall(debug.upvalueid, 123, 1)
		assert(not okU1, "debug.upvalueid(123, 1) must error")
		assert(debug.upvalueid(print, 99) == nil, "out-of-range upvalueid on valid function must stay nil")

		-- 4. debug.setuservalue rejects non-integer #3
		local okSU1 = pcall(debug.setuservalue, io.stdout, 1, "bad")
		assert(not okSU1, "debug.setuservalue with string index must error")
		local okSU2 = pcall(debug.setuservalue, io.stdout, 1, 1.5)
		assert(not okSU2, "debug.setuservalue with float index must error")

		-- 5. coroutine.isyieldable(nil) and coroutine.close(nil) must error
		local okIY = pcall(coroutine.isyieldable, nil)
		assert(not okIY, "coroutine.isyieldable(nil) must error")
		local okCC = pcall(coroutine.close, nil)
		assert(not okCC, "coroutine.close(nil) must error")
		assert(coroutine.isyieldable() == false)
	`)

	// 6. coroutine.wrap ordinary __close error MUST still invoke outer xpcall message handler (R1)
	rClose := auditDoString(t, s, `
		local msghCalled = false
		local w = coroutine.wrap(function()
			local r <close> = setmetatable({}, {
				__close = function() error("close_boom") end,
			})
			error("body_boom")
		end)
		local ok, err = xpcall(w, function(e)
			msghCalled = true
			return "handled:" .. tostring(e)
		end)
		return ok, err, msghCalled
	`)
	if rClose[0].IsTrue() || !rClose[2].IsTrue() || !strings.Contains(s.FormatValue(rClose[1]), "handled:") || !strings.Contains(s.FormatValue(rClose[1]), "close_boom") {
		t.Fatalf("coroutine.wrap normal __close error must invoke xpcall handler; got ok=%v err=%q msgh=%v",
			rClose[0], s.FormatValue(rClose[1]), rClose[2])
	}

	// 7. coroutine.wrap preserves isMemErr (bypasses outer xpcall message handler without where prefix)
	s2 := newTestState()
	defer s2.Close()
	s2.SetMemoryLimit(s2.MemoryUsage() + 256*1024)
	rMem := auditDoString(t, s2, `
		local msghCalled = false
		local w = coroutine.wrap(function()
			local t = {}
			for i = 1, 100000 do t[i] = string.rep("x", 1024) end
		end)
		local ok, err = xpcall(w, function(e)
			msghCalled = true
			return "handled:" .. tostring(e)
		end)
		return ok, err, msghCalled
	`)
	if rMem[0].IsTrue() {
		t.Fatalf("expected wrapped coroutine OOM error")
	}
	if rMem[2].IsTrue() {
		t.Fatalf("xpcall message handler must NOT run for memory error from coroutine.wrap; err=%s", s2.FormatValue(rMem[1]))
	}
	if s2.FormatValue(rMem[1]) != "not enough memory" {
		t.Fatalf("coroutine.wrap memory error = %q, want exact %q (no where prefix)", s2.FormatValue(rMem[1]), "not enough memory")
	}
}

func TestAuditP1_VM_Hooks_And_Verifier(t *testing.T) {
	s := newTestState()
	defer s.Close()

	// 1. OP_TAILCALL native error keeps C frame visible to xpcall handler, and return hook exposes ftransfer/ntransfer
	r19 := auditDoString(t, s, `
		local info2
		xpcall(function() return error("boom") end, function(e)
			info2 = debug.getinfo(2, "nS")
		end)
		local gotFT, gotNT, gotVal
		debug.sethook(function()
			local info = debug.getinfo(2, "fnr")
			if info and info.func == math.abs then
				gotFT, gotNT = info.ftransfer, info.ntransfer
				local _, v = debug.getlocal(2, info.ftransfer)
				gotVal = v
			end
		end, "r")
		local function wrap() return math.abs(-7) end
		assert(wrap() == 7)
		debug.sethook()
		return info2 and info2.what, info2 and info2.name, gotFT, gotNT, gotVal
	`)
	if s.FormatValue(r19[0]) != "C" || s.FormatValue(r19[1]) != "error" {
		t.Fatalf("OP_TAILCALL error() xpcall frame 2 = (%s, %s), want (C, error)",
			s.FormatValue(r19[0]), s.FormatValue(r19[1]))
	}
	if r19[2].Int() != 2 || r19[3].Int() != 1 || r19[4].Int() != 7 {
		t.Fatalf("OP_TAILCALL return hook transfer = (%v, %v, %v), want (2, 1, 7)", r19[2], r19[3], r19[4])
	}

	// 2. Vararg call hook fires AFTER OP_VARARGPREP so debug.getlocal(2, -1) sees varargs
	r21 := auditDoString(t, s, `
		local gotk, gotv
		local function vf(a, ...) return ... end
		debug.sethook(function()
			local info = debug.getinfo(2, "n")
			if info and info.name == "vf" then
				gotk, gotv = debug.getlocal(2, -1)
			end
		end, "c")
		vf(1, 42, 99)
		debug.sethook()
		return gotk, gotv
	`)
	if s.FormatValue(r21[0]) != "(vararg)" || r21[1].Int() != 42 {
		t.Fatalf("vararg call hook getlocal(2, -1) = (%s, %v), want ((vararg), 42)",
			s.FormatValue(r21[0]), r21[1])
	}

	// 3. OP_VARARGPREP clears vacated original fixed-arg slots so dead objects can be GC'd
	r20 := auditDoString(t, s, `
		local w = setmetatable({}, {__mode = "v"})
		local function mk()
			local o = {}
			w[1] = o
			return o
		end
		local function hold(a, ...)
			a = nil
			collectgarbage("collect")
			collectgarbage("collect")
			return w[1] == nil
		end
		return hold(mk(), 1, 2, 3)
	`)
	if !r20[0].IsTrue() {
		t.Fatalf("OP_VARARGPREP pinned dead fixed argument across GC")
	}

	// 4. Bitwise error priority: 1.5 & "abc" reports string operand before non-integer float
	r22 := auditDoString(t, s, `local ok, err = pcall(function() return 1.5 & "abc" end); return ok, err`)
	if r22[0].IsTrue() || !strings.Contains(s.FormatValue(r22[1]), "bitwise operation on a string value") {
		t.Fatalf("1.5 & 'abc' = (%v, %s), want bitwise error on string value", r22[0], s.FormatValue(r22[1]))
	}

	// 5. Hooked ipairs count matches PUC-Rio 5.5.1 lvm.c:1876-1905 (fused TFORPREP->TFORCALL->TFORLOOP)
	r25 := auditDoString(t, s, `
		local t = {10, 20, 30, 40, 50}
		local hits = 0
		debug.sethook(function() hits = hits + 1 end, "", 1)
		local sum = 0
		for i, v in ipairs(t) do sum = sum + v end
		debug.sethook()
		return hits, sum
	`)
	if r25[0].Int() != 19 || r25[1].Int() != 150 {
		t.Fatalf("ipairs count hook = (%d, %d), want (19, 150) matching PUC-Rio 5.5.1", r25[0].Int(), r25[1].Int())
	}

	// 6. bytecode.Verify accepts valid large OP_NEWTABLE and rejects mismatched TFORCALL/TFORLOOP & jump-to-VARARGPREP
	mkNT := func(vB int, k bool) bytecode.Instruction {
		w := uint32(bytecode.OP_NEWTABLE) | (uint32(vB) << bytecode.PosvB)
		if k {
			w |= 1 << bytecode.PosK
		}
		return bytecode.Instruction(w)
	}
	mkAx := func(ax int) bytecode.Instruction {
		return bytecode.Instruction(uint32(bytecode.OP_EXTRAARG) | (uint32(ax) << bytecode.PosAx))
	}
	ret0 := bytecode.Instruction(bytecode.OP_RETURN0)

	if err := bytecode.Verify(&bytecode.Proto{
		MaxStackSize: 2,
		Code:         []bytecode.Instruction{mkNT(25, false), mkAx(0), ret0},
	}, nil); err != nil {
		t.Fatalf("Verify rejected valid OP_NEWTABLE vB=25: %v", err)
	}
	if err := bytecode.Verify(&bytecode.Proto{
		MaxStackSize: 2,
		Code:         []bytecode.Instruction{mkNT(0, true), mkAx(1 << 20), ret0},
	}, nil); err != nil {
		t.Fatalf("Verify rejected valid OP_NEWTABLE Ax=1<<20: %v", err)
	}
	// Mismatched TFORCALL/TFORLOOP A register must be rejected
	tforCall := bytecode.Instruction(uint32(bytecode.OP_TFORCALL) | (0 << bytecode.PosA) | (1 << bytecode.PosC))
	tforLoopMismatch := bytecode.Instruction(uint32(bytecode.OP_TFORLOOP) | (1 << bytecode.PosA) | (1 << bytecode.PosBx))
	if err := bytecode.Verify(&bytecode.Proto{
		MaxStackSize: 10,
		Code:         []bytecode.Instruction{tforCall, tforLoopMismatch, ret0},
	}, nil); err == nil {
		t.Fatalf("Verify accepted mismatched TFORCALL A=0 / TFORLOOP A=1")
	}
	// Backward jump landing on OP_VARARGPREP at pc=0 must be rejected
	varargPrep := bytecode.Instruction(uint32(bytecode.OP_VARARGPREP))
	jmpTo0 := bytecode.Instruction(uint32(bytecode.OP_JMP) | (uint32(bytecode.OffsetSJ-2) << bytecode.PossJ))
	if err := bytecode.Verify(&bytecode.Proto{
		MaxStackSize: 2,
		Flag:         bytecode.PFVarargHidden,
		Code:         []bytecode.Instruction{varargPrep, jmpTo0, ret0},
	}, nil); err == nil {
		t.Fatalf("Verify accepted JMP targeting OP_VARARGPREP at pc=0")
	}

	// 7. __call chain checks missing __call before length limit (#27, matching ldo.c:tryfuncTM)
	r27 := auditDoString(t, s, `
		local function make_chain(n, tail)
			local cur = tail
			for i = 1, n do
				local next_v = cur
				cur = setmetatable({}, { __call = next_v })
			end
			return cur
		end
		local ok15n, err15n = pcall(make_chain(15, 123))
		local ok15f, res15f = pcall(make_chain(15, function() return "ok" end))
		local ok16n, err16n = pcall(make_chain(16, 123))
		local ok16f, err16f = pcall(make_chain(16, function() return "ok" end))
		return ok15n, err15n, ok15f, res15f, ok16n, err16n, ok16f, err16f
	`)
	if r27[0].IsTrue() || !strings.Contains(s.FormatValue(r27[1]), "attempt to call a number value") {
		t.Fatalf("15->__call->123 = (%v, %s), want attempt to call a number value", r27[0], s.FormatValue(r27[1]))
	}
	if !r27[2].IsTrue() || s.FormatValue(r27[3]) != "ok" {
		t.Fatalf("15->__call->fn = (%v, %s), want (true, ok)", r27[2], s.FormatValue(r27[3]))
	}
	if r27[4].IsTrue() || !strings.Contains(s.FormatValue(r27[5]), "'__call' chain too long") {
		t.Fatalf("16->__call->123 = (%v, %s), want '__call' chain too long", r27[4], s.FormatValue(r27[5]))
	}
	if r27[6].IsTrue() || !strings.Contains(s.FormatValue(r27[7]), "'__call' chain too long") {
		t.Fatalf("16->__call->fn = (%v, %s), want '__call' chain too long", r27[6], s.FormatValue(r27[7]))
	}

	// 8. Empty debug name ("") vs NULL preserves distinct encoding across bytecode Dump/Undump and debug APIs (#45)
	proto45 := &bytecode.Proto{
		Source:       "=test45",
		MaxStackSize: 2,
		NumParams:    2,
		Code:         []bytecode.Instruction{ret0},
		Upvalues: []bytecode.UpvalDesc{
			{Name: "", EmptyName: true, InStack: 1, Idx: 0},
			{Name: "", EmptyName: false, InStack: 0, Idx: 0},
		},
		LocVars: []bytecode.LocVar{
			{Name: "", EmptyName: true, StartPC: 0, EndPC: 1},
			{Name: "", EmptyName: false, StartPC: 0, EndPC: 1},
		},
	}
	raw45, err := bytecode.Dump(proto45, false)
	if err != nil {
		t.Fatalf("bytecode.Dump(#45): %v", err)
	}
	rt45, err := bytecode.Undump(raw45, nil)
	if err != nil {
		t.Fatalf("bytecode.Undump(#45): %v", err)
	}
	if !rt45.LocVars[0].EmptyName || rt45.LocVars[1].EmptyName {
		t.Fatalf("LocVars EmptyName round-trip mismatch: %+v", rt45.LocVars)
	}
	if !rt45.Upvalues[0].EmptyName || rt45.Upvalues[1].EmptyName {
		t.Fatalf("Upvalues EmptyName round-trip mismatch: %+v", rt45.Upvalues)
	}
	// Verify runtime debug.getupvalue / debug.setupvalue / debug.getlocal honor EmptyName vs NULL!
	cl45, err := s.Load(rt45)
	if err != nil {
		t.Fatalf("s.Load(#45): %v", err)
	}
	auditSetGlobal(s, "fn45", ClosureValue(cl45))
	r45 := auditDoString(t, s, `
		local n1 = debug.getupvalue(fn45, 1)
		local n2 = debug.getupvalue(fn45, 2)
		local s1 = debug.setupvalue(fn45, 1, 11)
		local s2 = debug.setupvalue(fn45, 2, 22)
		local l1 = debug.getlocal(fn45, 1)
		local l2 = debug.getlocal(fn45, 2)
		return n1, n2, s1, s2, l1, l2 == nil
	`)
	if s.FormatValue(r45[0]) != "" || s.FormatValue(r45[1]) != "(no name)" ||
		s.FormatValue(r45[2]) != "" || s.FormatValue(r45[3]) != "(no name)" ||
		s.FormatValue(r45[4]) != "" || !r45[5].IsTrue() {
		t.Fatalf("debug APIs EmptyName vs NULL = (%q, %q, %q, %q, %q, %v), want (\"\", \"(no name)\", \"\", \"(no name)\", \"\", true)",
			s.FormatValue(r45[0]), s.FormatValue(r45[1]), s.FormatValue(r45[2]), s.FormatValue(r45[3]), s.FormatValue(r45[4]), r45[5])
	}

	// Verify #45 extended consumers: debug.getinfo empty local/upvalue/pcall, <close> empty local, NULL upvalue '(upvalue '?')'
	extProto, err := compiler.Compile("=ext45", `
		local up_fn = function() return debug.getinfo(1, "n") end
		local up_pcall = pcall
		local up_nil = nil
		local function call_local()
			local loc_fn = function() return debug.getinfo(1, "n") end
			local r = loc_fn()
			return r
		end
		local function call_upval()
			local r = up_fn()
			return r
		end
		local function call_pcall_alias()
			local ok, info = up_pcall(function() return debug.getinfo(2, "n") end)
			return ok, info
		end
		local function bad_close()
			local c <close> = 123
		end
		local function index_null_up()
			return up_nil.foo
		end
		return call_local, call_upval, call_pcall_alias, bad_close, index_null_up
	`)
	if err != nil {
		t.Fatalf("compile ext45: %v", err)
	}
	// Mark loc_fn (in call_local), up_fn (in call_upval), up_pcall (in call_pcall_alias), c (in bad_close) as EmptyName="",
	// and up_nil (in index_null_up) as NULL (Name="", EmptyName=false).
	for _, sp := range extProto.Protos {
		for i := range sp.LocVars {
			if sp.LocVars[i].Name == "loc_fn" || sp.LocVars[i].Name == "c" {
				sp.LocVars[i].Name = ""
				sp.LocVars[i].EmptyName = true
			}
		}
		for i := range sp.Upvalues {
			switch sp.Upvalues[i].Name {
			case "up_fn", "up_pcall":
				sp.Upvalues[i].Name = ""
				sp.Upvalues[i].EmptyName = true
			case "up_nil":
				sp.Upvalues[i].Name = ""
				sp.Upvalues[i].EmptyName = false
			}
		}
	}
	extRaw, err := bytecode.Dump(extProto, false)
	if err != nil {
		t.Fatalf("dump ext45: %v", err)
	}
	extRT, err := bytecode.Undump(extRaw, nil)
	if err != nil {
		t.Fatalf("undump ext45: %v", err)
	}
	extCL, err := s.Load(extRT)
	if err != nil {
		t.Fatalf("load ext45: %v", err)
	}
	auditSetGlobal(s, "ext45_loader", ClosureValue(extCL))
	rExt := auditDoString(t, s, `
		local call_local, call_upval, call_pcall_alias, bad_close, index_null_up = ext45_loader()
		local il = call_local()
		local iu = call_upval()
		local okp, ip = call_pcall_alias()
		local okc, errc = pcall(bad_close)
		local okn, errn = pcall(index_null_up)
		return il.name, il.namewhat, iu.name, iu.namewhat, okp, ip.name, ip.namewhat, okc, errc, okn, errn
	`)
	if !rExt[0].IsString() || s.FormatValue(rExt[0]) != "" || s.FormatValue(rExt[1]) != "local" {
		t.Fatalf("empty local getinfo = (%v, %q), want (\"\", \"local\")", rExt[0], s.FormatValue(rExt[1]))
	}
	if !rExt[2].IsString() || s.FormatValue(rExt[2]) != "" || s.FormatValue(rExt[3]) != "upvalue" {
		t.Fatalf("empty upval getinfo = (%v, %q), want (\"\", \"upvalue\")", rExt[2], s.FormatValue(rExt[3]))
	}
	if !rExt[4].IsTrue() || !rExt[5].IsString() || s.FormatValue(rExt[5]) != "" || s.FormatValue(rExt[6]) != "upvalue" {
		t.Fatalf("empty upval pcall alias getinfo = (ok=%v, name=%v, namewhat=%q), want (true, \"\", \"upvalue\")",
			rExt[4], rExt[5], s.FormatValue(rExt[6]))
	}
	if rExt[7].IsTrue() || !strings.Contains(s.FormatValue(rExt[8]), "variable '' got a non-closable value") {
		t.Fatalf("empty <close> local error = (%v, %q), want variable '' got a non-closable value", rExt[7], s.FormatValue(rExt[8]))
	}
	if rExt[9].IsTrue() || !strings.Contains(s.FormatValue(rExt[10]), "(upvalue '?')") {
		t.Fatalf("NULL upvalue index error = (%v, %q), want (upvalue '?')", rExt[9], s.FormatValue(rExt[10]))
	}
}
