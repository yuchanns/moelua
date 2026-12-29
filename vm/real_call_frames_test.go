package vm

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRealCallFramesAndProtectedHookParity(t *testing.T) {
	s := NewTestState()
	defer s.Close()

	tmpDir := t.TempDir()
	df1 := filepath.Join(tmpDir, "df1.lua")
	df2 := filepath.Join(tmpDir, "df2.lua")
	if err := os.WriteFile(df1, []byte(`
		local i2 = debug.getinfo(2, "nSf")
		local l1n, l1v = debug.getlocal(2, 1)
		local r = coroutine.yield(i2.what, i2.name, i2.namewhat, i2.func == dofile, l1n, l1v)
		return "done:" .. r, 99
	`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(df2, []byte(`return "from_df2", 77`), 0o600); err != nil {
		t.Fatal(err)
	}
	ls1, err := s.Intern(df1)
	if err != nil {
		t.Fatal(err)
	}
	ls2, err := s.Intern(df2)
	if err != nil {
		t.Fatal(err)
	}
	MustNoErr(t, s.SetGlobalMM("DF1", StringValue(ls1)))
	MustNoErr(t, s.SetGlobalMM("DF2", StringValue(ls2)))

	auditDoString(t, s, `
		-- 1. Real native frames in dead errored coroutines
		local coDead = coroutine.create(function() return math.floor("bad") end)
		assert(not coroutine.resume(coDead))
		local d0 = debug.getinfo(coDead, 0, "nSf")
		assert(d0.what == "C" and d0.name == "floor" and d0.func == math.floor)
		assert(debug.traceback(coDead):find("[C]: in field 'floor'", 1, true))

		local coNativeErr = coroutine.create(error)
		assert(not coroutine.resume(coNativeErr, "boom_root"))
		local e0 = debug.getinfo(coNativeErr, 0, "nSf")
		assert(e0.what == "C" and e0.name == nil and e0.namewhat == "" and e0.func == error)
		assert(debug.traceback(coNativeErr):find("[C]: in function 'error'", 1, true))

		-- 2. pcall/xpcall active (C temporary) locals and dynamic live msgh mutation
		local function pbody(x)
			local n1, v1 = debug.getlocal(2, 1)
			assert(n1 == "(C temporary)" and v1 == true and debug.getlocal(2, 2) == nil)
			debug.setlocal(2, 1, "MUTATED_TRUE")
			return x + 1
		end
		local pm1, pm2 = pcall(pbody, 41)
		assert(pm1 == "MUTATED_TRUE" and pm2 == 42)

		local function msgh1(e) return "M1:" .. tostring(e) end
		local function msgh2(e) return "M2:" .. tostring(e) end
		local function xpbody()
			local n1, v1 = debug.getlocal(2, 1)
			local n2, v2 = debug.getlocal(2, 2)
			local n3, v3 = debug.getlocal(2, 3)
			assert(n1 == "(C temporary)" and v1 == xpbody)
			assert(n2 == "(C temporary)" and v2 == msgh1)
			assert(n3 == "(C temporary)" and v3 == true)
			assert(debug.getlocal(2, 4) == nil)
			debug.setlocal(2, 2, msgh2)
			error("kaboom", 0)
		end
		local xok, xerr = xpcall(xpbody, msgh1)
		assert(xok == false and xerr == "M2:kaboom")

		-- 3. pcall/xpcall call/ret hook exact transfer slots, argument rewriting, and return-hook errors
		local function traceProtected(fn)
			local log = {}
			debug.sethook(function(ev)
				local info = debug.getinfo(2, "fr")
				if info.func == pcall or info.func == xpcall then
					log[#log + 1] = string.format("%s:%d:%d", ev, info.ftransfer, info.ntransfer)
				end
			end, "cr")
			local r1, r2, r3 = fn()
			debug.sethook()
			return table.concat(log, ","), r1, r2, r3
		end
		local l1, a1, a2, a3 = traceProtected(function() return pcall(function(x, y) return x + y, x * y end, 3, 4) end)
		assert(l1 == "call:1:3,return:1:3" and a1 == true and a2 == 7 and a3 == 12)
		local l2, b1, b2 = traceProtected(function() return pcall(error, "e1", 0) end)
		assert(l2 == "call:1:3,return:3:2" and b1 == false and b2 == "e1")
		local l3, c1, c2 = traceProtected(function() return xpcall(function(x) return x * 10 end, function(e) return e end, 5) end)
		assert(l3 == "call:1:3,return:3:2" and c1 == true and c2 == 50)
		local l4, d1, d2 = traceProtected(function() return xpcall(error, function(e) return "H:" .. e end, "e2", 0) end)
		assert(l4 == "call:1:4,return:5:2" and d1 == false and d2 == "H:e2")

		-- Call hook rewrites invalid non-function msgh into a real function; ret hook rewrites results
		debug.sethook(function(ev)
			local info = debug.getinfo(2, "fr")
			if ev == "call" and info.func == xpcall then
				debug.setlocal(2, 1, function(v) return v + 100 end)
				debug.setlocal(2, 2, function(e) return e end)
				debug.setlocal(2, 3, 23)
			elseif ev == "return" and info.func == xpcall then
				debug.setlocal(2, info.ftransfer, "OK_RW")
				debug.setlocal(2, info.ftransfer + 1, 999)
			end
		end, "cr")
		local rw1, rw2 = xpcall("not_fn", "not_msgh", 1)
		debug.sethook()
		assert(rw1 == "OK_RW" and rw2 == 999)

		-- Return hook on yieldable xpcall TBC close error exposes ft=5, nt=2 and allows rewriting
		local coTBC = coroutine.create(function()
			local saw
			debug.sethook(function(ev)
				local info = debug.getinfo(2, "fr")
				if ev == "return" and info.func == xpcall then
					saw = info.ftransfer .. ":" .. info.ntransfer
					debug.setlocal(2, info.ftransfer, "TBC_FLAG")
					debug.setlocal(2, info.ftransfer + 1, "TBC_VAL")
				end
			end, "r")
			local f1, f2 = xpcall(function()
				local c <close> = setmetatable({}, { __close = function() coroutine.yield("closing") end })
				error("boom_tbc", 0)
			end, function(e) return "M:" .. e end)
			debug.sethook()
			return saw, f1, f2
		end)
		local tok1, ty = coroutine.resume(coTBC)
		assert(tok1 and ty == "closing")
		local tok2, tsaw, tf1, tf2 = coroutine.resume(coTBC)
		assert(tok2 and tsaw == "5:2" and tf1 == "TBC_FLAG" and tf2 == "TBC_VAL")

		-- Return-hook error on pcall escapes pcall with pcall still visible on traceback
		local rok, rtb = xpcall(function()
			debug.sethook(function(ev)
				local info = debug.getinfo(2, "f")
				if ev == "return" and info.func == pcall then
					debug.sethook()
					error("rethook_boom", 0)
				end
			end, "r")
			return pcall(function() return 1 end)
		end, function(e) return e .. "\n" .. debug.traceback() end)
		assert(rok == false and rtb:find("rethook_boom", 1, true) and rtb:find("in global 'pcall'", 1, true))

		-- 4. pairs and dofile real frames across yield, hooks, and setlocal rewriting
		local custom = setmetatable({}, {
			__pairs = function()
				local i2 = debug.getinfo(2, "nSf")
				assert(i2.what == "C" and i2.name == "pairs" and i2.func == pairs)
				local v = coroutine.yield("from_pairs")
				return next, { k = v }, nil, nil
			end,
		})
		local coPairs = coroutine.create(function()
			local f, st, k = pairs(custom)
			return f(st, k)
		end)
		local pok1, py = coroutine.resume(coPairs)
		assert(pok1 and py == "from_pairs")
		assert(debug.getinfo(coPairs, 2, "nf").func == pairs)
		local pok2, pk, pv = coroutine.resume(coPairs, "val_p")
		assert(pok2 and pk == "k" and pv == "val_p")

		local coDF = coroutine.create(function() return dofile(DF1, "extra_ignored") end)
		local dok1, dw, dn, dnw, dmatch, dl1n, dl1v = coroutine.resume(coDF)
		assert(dok1 and dw == "C" and dn == "dofile" and dnw == "global" and dmatch == true)
		assert(dl1n == "(C temporary)" and dl1v == DF1)
		assert(debug.getinfo(coDF, 2, "nf").func == dofile)
		local dok2, dr1, dr2 = coroutine.resume(coDF, "ok")
		assert(dok2 and dr1 == "done:ok" and dr2 == 99)

		local dfLog = {}
		debug.sethook(function(ev)
			local info = debug.getinfo(2, "fr")
			if info.func == dofile then
				dfLog[#dfLog + 1] = ev .. ":" .. info.ftransfer .. ":" .. info.ntransfer
				if ev == "call" then
					debug.setlocal(2, 1, DF2)
				elseif ev == "return" then
					debug.setlocal(2, info.ftransfer + 1, 88)
				end
			end
		end, "cr")
		local dfr1, dfr2 = dofile(DF1)
		debug.sethook()
		assert(dfr1 == "from_df2" and dfr2 == 88 and table.concat(dfLog, ",") == "call:1:1,return:2:2")

		-- 5. C frame extraargs error + findGlobalFuncName on Lua & C frames
		local cobj = setmetatable({}, { __call = setmetatable({}, { __call = debug.getinfo }) })
		local ceok1, ceerr1 = pcall(cobj, 0, "t")
		assert(not ceok1 and ceerr1:find("bad extra argument #2 to 'debug.getinfo'", 1, true), tostring(ceerr1))
		local ceok2, ceerr2 = pcall(function() return cobj(0, "t") end)
		assert(not ceok2 and ceerr2:find("bad extra argument #2 to 'cobj'", 1, true), tostring(ceerr2))

		local function helper() error("h_boom", 0) end
		_G.PR12_GLOBAL_HELPER = helper
		local _, htb = xpcall(helper, debug.traceback)
		_G.PR12_GLOBAL_HELPER = nil
		assert(htb:find("in function 'PR12_GLOBAL_HELPER'", 1, true))
		local _, mtb = xpcall(math.floor, debug.traceback, "bad")
		assert(mtb:find("in function 'math.floor'", 1, true))
	`)
}
