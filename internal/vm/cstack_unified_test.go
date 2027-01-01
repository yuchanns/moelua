package vm

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/yuchanns/moelua/internal/compiler"
)

func TestUnifiedCStackBudget(t *testing.T) {
	s := NewTestState()
	defer s.Close()

	deepMod := "return " + strings.Repeat("(", 120) + "42" + strings.Repeat(")", 120)
	if err := s.AddFS(fstest.MapFS{
		"deepmod.lua": &fstest.MapFile{Data: []byte(deepMod), Mode: fs.ModePerm},
	}); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	deepFile := filepath.Join(dir, "deep.lua")
	if err := os.WriteFile(deepFile, []byte(deepMod), 0o600); err != nil {
		t.Fatal(err)
	}
	bodyFile := filepath.Join(dir, "body.lua")
	if err := os.WriteFile(bodyFile, []byte(`
		local fn1 = load("return " .. string.rep("(", 195) .. "1" .. string.rep(")", 195))
		local fn2, err2 = load("return " .. string.rep("(", 196) .. "1" .. string.rep(")", 196))
		return fn1 ~= nil, fn2 == nil and err2 == "C stack overflow"
	`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"DEEP_FILE": deepFile, "BODY_FILE": bodyFile} {
		ps, err := s.Intern(path)
		if err != nil {
			t.Fatal(err)
		}
		MustNoErr(t, s.SetGlobalMM(name, StringValue(ps)))
	}

	src := `
local function parens(n)
	return "return " .. string.rep("(", n) .. "1" .. string.rep(")", n)
end
local function assertLoadBoundary(passN)
	local f1, e1 = load(parens(passN))
	assert(f1 ~= nil and e1 == nil, "want pass at " .. passN .. ", got " .. tostring(e1))
	local f2, e2 = load(parens(passN + 1))
	assert(f2 == nil and e2 == "C stack overflow", "want overflow at " .. (passN + 1) .. ", got " .. tostring(e2))
end
local function atPCall(k, fn)
	if k == 0 then return fn() end
	local ok, a, b = pcall(atPCall, k - 1, fn)
	if not ok then error(a, 0) end
	return a, b
end

-- 1. Combined pcall + load boundary, nCcalls == 199 edge, and live mid-parse reader sharing.
assertLoadBoundary(196)
atPCall(100, function() assertLoadBoundary(96) end)
atPCall(198, function()
	local fEmpty, eEmpty = load("")
	assert(type(fEmpty) == "function" and eEmpty == nil, tostring(eEmpty))
	local fSemi, eSemi = load(";")
	assert(fSemi == nil and eSemi == "C stack overflow", tostring(eSemi))
end)
do
	local function midLoad(innerP)
		local step = 0
		return load(function()
			step = step + 1
			if step == 1 then return "return " .. string.rep("(", 100) end
			if step == 2 then
				local fn, err = load(parens(innerP))
				if not fn then error("INNER:" .. tostring(err), 0) end
				return "1" .. string.rep(")", 100)
			end
		end)
	end
	local fnOK, eOK = midLoad(90)
	assert(fnOK ~= nil and eOK == nil and fnOK() == 1, tostring(eOK))
	local fnFail, eFail = midLoad(96)
	assert(fnFail == nil and eFail == "INNER:C stack overflow", tostring(eFail))
	local closeOK, rstep = false, 0
	local fnC, eC = load(function()
		rstep = rstep + 1
		if rstep == 1 then return "return " .. string.rep("(", 70) end
		local _ <close> = setmetatable({}, {__close = function() assertLoadBoundary(195); closeOK = true end})
		error("stop", 0)
	end)
	assert(fnC == nil and eC == "stop" and closeOK, tostring(eC))
	local savedUV
	local fnU, eU = load(function() local x = "orig"; savedUV = function() return x end; error("stop", 0) end)
	assert(fnU == nil and eU == "stop" and (function(a, b, c) return savedUV() end)(1, 2, 3) == "orig")
end

-- 2. loadfile, dofile (+1 chunk body), AddFS require, metamethods, __close, and OP_TFORCALL.
do
	local lfFail, leFail = atPCall(90, function() return loadfile(DEEP_FILE) end)
	assert(lfFail == nil and leFail == "C stack overflow", tostring(leFail))
	local b1, b2 = dofile(BODY_FILE)
	assert(b1 and b2, "dofile body must charge +1 nCcalls")
	local okRF, errRF = atPCall(90, function() return pcall(require, "deepmod") end)
	assert(okRF == false and string.find(tostring(errRF), "C stack overflow", 1, true), tostring(errRF))

	local obj = setmetatable({}, {
		__pairs = function() assertLoadBoundary(195); return next, {} end,
		__index = function() assertLoadBoundary(195); return 1 end,
		__concat = function() assertLoadBoundary(195); return "x" end,
	})
	pairs(obj)
	assert(obj.k == 1 and obj .. "a" == "x")
	do local _ <close> = setmetatable({}, {__close = function() assertLoadBoundary(195) end}) end
	for _ in function() assertLoadBoundary(195) end do end

	local chain; chain = setmetatable({}, {__index = function(t, i) return i == 1 or t[i - 1] end})
	local ok197, v197 = pcall(function() return chain[197] end)
	assert(ok197 and v197 == true, tostring(v197))
	local ok198, e198 = pcall(function() return chain[198] end)
	assert(not ok198 and string.find(tostring(e198), ": C stack overflow", 1, true), tostring(e198))
end

-- 3. Coroutines: yieldable precover vs main thread, yield unwind, and self-close live nCcalls.
do
	local function rec(n)
		if n == 0 then
			local beforeOK = load(parens(185)) ~= nil
			local ok = pcall(error, "x")
			return beforeOK, ok, load(parens(195)) ~= nil, load(parens(196)) == nil
		end
		local ok, a, b, c, d = pcall(rec, n - 1)
		assert(ok, tostring(a))
		return a, b, c, d
	end
	local rok, a, b, c, d = coroutine.resume(coroutine.create(rec), 10)
	assert(rok and a and not b and c and d, "yieldable coroutine precover must unwind outer pcall slots")
	atPCall(10, function()
		assertLoadBoundary(186)
		assert(not pcall(error, "x"))
		assertLoadBoundary(186)
	end)

	local coY = coroutine.create(function()
		return setmetatable({}, {__index = function()
			assertLoadBoundary(194)
			coroutine.yield("paused")
			assertLoadBoundary(195)
			return "done"
		end}).a
	end)
	local ok1, y1 = coroutine.resume(coY)
	local ok2, y2 = coroutine.resume(coY)
	assert(ok1 and y1 == "paused" and ok2 and y2 == "done")
	local coP = coroutine.create(function()
		local t1 = setmetatable({}, {__pairs = pcall, __call = function() coroutine.yield("yp"); return "a" end})
		local t2 = setmetatable({}, {__index = pairs, __pairs = function() coroutine.yield("yi"); return "b" end})
		local ok, _, v = pcall(pairs, t1)
		return ok and v == "a" and t2.k == "b"
	end)
	local pok1, py1 = coroutine.resume(coP)
	local pok2, py2 = coroutine.resume(coP)
	local pok3, py3 = coroutine.resume(coP)
	assert(pok1 and py1 == "yp" and pok2 and py2 == "yi" and pok3 and py3 == true)

	local ok144, fail145 = false, false
	local coSelf = coroutine.create(function()
		local _ <close> = setmetatable({}, {__close = function()
			ok144 = load(parens(144)) ~= nil
			local f, e = load(parens(145))
			fail145 = (f == nil and e == "C stack overflow")
		end})
		atPCall(50, function() coroutine.close() end)
	end)
	local okS, errS = coroutine.resume(coSelf)
	assert(okS and errS == nil and ok144 and fail145, "self-close must preserve live nCcalls in __close")
end

-- 4. Hooks, __gc deferral/errfunc isolation, xpcall overflow headroom, and active handler depth.
do
	local hookOK, hookFail
	atPCall(185, function()
		debug.sethook(function()
			debug.sethook()
			hookOK = load(parens(10)) ~= nil
			local f, e = load(parens(11))
			hookFail = (f == nil and e == "C stack overflow")
		end, "c")
		local function nop() end
		nop()
	end)
	assert(hookOK and hookFail, "Lua hook must charge +1 nCcalls")

	local finRan = false
	local function makeFin() local _ = setmetatable({}, {__gc = function() finRan = true end}) end
	assert(atPCall(196, function() makeFin(); collectgarbage("collect"); return finRan end) == true)
	finRan = false
	assert(atPCall(197, function() makeFin(); collectgarbage("collect"); return finRan end) == false)
	collectgarbage("collect")
	assert(finRan == true)

	local gcErr, outerHits = nil, 0
	local okG = xpcall(function()
		setmetatable({}, {__gc = function() local _, e = load(parens(200)); gcErr = e end})
		collectgarbage("collect")
	end, function() outerHits = outerHits + 1; return "outer" end)
	assert(okG and gcErr == "C stack overflow" and outerHits == 0, "finalizer must isolate L->errfunc")

	local function rec() string.gsub("a", ".", rec) end
	local f16, f17, e17
	local okR, msgR = xpcall(rec, function(m)
		f16 = load(parens(16)) ~= nil
		local fn2, err2 = load(parens(17))
		f17, e17 = fn2 ~= nil, err2
		return "H:" .. tostring(m)
	end)
	assert(not okR and msgR == "H:C stack overflow" and f16 and not f17 and e17 == "error in error handling")

	local hits = 0
	local okE, fnE, errE = xpcall(function() return load(parens(200)) end, function()
		hits = hits + 1
		error("boom" .. hits)
	end)
	assert(okE and fnE == nil and errE == "error in error handling" and hits == 19)

	local rhits, rseen = 0, nil
	local okL, fnL, errL = xpcall(function() return load(error) end, function()
		rhits = rhits + 1
		if rhits > 1 then return "twice" end
		local a, b = load(parens(194))
		rseen = a and "ok" or b
		return "handled"
	end)
	assert(okL and fnL == nil and errL == "handled" and rhits == 2 and rseen == "twice")
end

assertLoadBoundary(196)
return "ok"
`
	cl, err := s.LoadChunk([]byte(src), "=unified_cstack_budget")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil || len(res) != 1 || s.StringData(s.AsString(res[0])) != "ok" {
		t.Fatalf("res=%v err=%v", res, err)
	}
	if s.nCcalls != 0 || s.mainThread().nny != 1 {
		t.Fatalf("post-test state leaked: nCcalls=%d nny=%d", s.nCcalls, s.mainThread().nny)
	}

	// HostHook runs directly without incrementing nCcalls (ldo.c:441-470), so at 185 pcalls
	// (nCcalls == 186) 11 parens succeed and 12 fail with current Lua frame file:line prefix.
	var ok11Err, fail12Err error
	armHook, err := s.NewNative(&NativeFunc{
		Name: "arm_hook",
		Fn: func(st *State, _ []Value) ([]Value, error) {
			return nil, st.SetOwnerHostHook(st.cur(), func(_ struct{}, _ HookEvent, _ int) error {
				_ = st.SetOwnerHostHook[struct{}](st.cur(), nil, 0, 0)
				_, ok11Err = st.CompileString("=h11", "return "+strings.Repeat("(", 11)+"1"+strings.Repeat(")", 11))
				_, fail12Err = st.CompileString("=h12", "return "+strings.Repeat("(", 12)+"1"+strings.Repeat(")", 12))
				return nil
			}, HookMaskCall, 0)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	MustNoErr(t, s.SetGlobalMM("arm_hook", armHook))
	clHook, err := s.LoadChunk([]byte(`
		local function at(k)
			if k == 0 then arm_hook(); (function() end)(); return end
			local ok, r = pcall(at, k - 1)
			assert(ok, tostring(r))
		end
		at(185)
	`), "=host_hook_cstack")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(clHook); err != nil {
		t.Fatalf("host hook run failed: %v", err)
	}
	if ok11Err != nil {
		t.Fatalf("host hook must not charge extra +1 nCcalls; 11 parens failed: %v", ok11Err)
	}
	if fail12Err == nil || !strings.Contains(fail12Err.Error(), "host_hook_cstack:") || !strings.Contains(fail12Err.Error(), "C stack overflow") {
		t.Fatalf("expected Lua-line-prefixed C stack overflow at 12 parens, got: %v", fail12Err)
	}
	var se *compiler.SyntaxError
	if !errors.Is(fail12Err, compiler.ErrCStackOverflow) || errors.As(fail12Err, &se) {
		t.Fatalf("host hook C stack overflow must unwrap to ErrCStackOverflow without *SyntaxError: %T %v", fail12Err, fail12Err)
	}
	if s.nCcalls != 0 || s.mainThread().nny != 1 {
		t.Fatalf("host hook leaked state: nCcalls=%d nny=%d", s.nCcalls, s.mainThread().nny)
	}
}
