-- debug/upvalue.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- getupvalue / setupvalue / upvalueid / upvaluejoin
local a, b, c = 1, "two", {}
local function f() return a, b end
local function g() return c, a end
local function h() end
local function e() return _ENV end
local function ups(fn)
  local o, i = {}, 1
  while true do
    local n, v = debug.getupvalue(fn, i)
    if not n then break end
    o[#o + 1] = n .. "=" .. S(v)
    i = i + 1
  end
  return table.concat(o, " ")
end
T("gu.f", function() return ups(f) end)
T("gu.g", function() return ups(g) end)
T("gu.h", function() return ups(h) end)
T("gu.e", function() return ups(e) end)
T("gu.0", function() return debug.getupvalue(f, 0) end)
T("gu.neg", function() return debug.getupvalue(f, -1) end)
T("gu.big", function() return debug.getupvalue(f, 3) end)
T("gu.huge", function() return debug.getupvalue(f, math.maxinteger) end)
T("gu.C", function() return debug.getupvalue(print, 1) end)
T("gu.Cclosure", function() local w = coroutine.wrap(function() end); return debug.getupvalue(w, 1) end)
T("gu.Cclosure2", function() local w = coroutine.wrap(function() end); return debug.getupvalue(w, 2) end)
T("gu.gmatch", function() local it = string.gmatch("a", "a"); local o = {}; for i = 1, 4 do local n, v = debug.getupvalue(it, i); o[#o + 1] = S(n) .. ":" .. type(v) end; return table.concat(o, " ") end)
T("gu.main", function() local m = load("return x"); return debug.getupvalue(m, 1) == "_ENV", type(select(2, debug.getupvalue(m, 1))) end)
T("gu.stripped", function() local fn = load(string.dump(f, true)); return debug.getupvalue(fn, 1) end)
T("gu.stripped2", function() local fn = load(string.dump(f, true)); return debug.getupvalue(fn, 2) end)
T("gu.err.none", function() return debug.getupvalue() end)
T("gu.err.num", function() return debug.getupvalue(1, 1) end)
T("gu.err.noidx", function() return debug.getupvalue(f) end)
T("gu.err.stridx", function() return debug.getupvalue(f, "x") end)
T("gu.err.tbl", function() return debug.getupvalue({}, 1) end)
T("su.basic", function() local x = 1; local function k() return x end; local n = debug.setupvalue(k, 1, 99); return n, k(), x end)
T("su.oob", function() return debug.setupvalue(f, 10, 1) end)
T("su.zero", function() return debug.setupvalue(f, 0, 1) end)
T("su.C", function() return debug.setupvalue(print, 1, 1) end)
T("su.Cwrap", function() local w = coroutine.wrap(function() end); return debug.setupvalue(w, 1, 1) end)
T("su.env", function() local fn = load("return x"); debug.setupvalue(fn, 1, { x = "envx" }); return fn() end)
T("su.err.noval", function() return debug.setupvalue(f, 1) end)
T("su.err.none", function() return debug.setupvalue() end)
T("su.err.num", function() return debug.setupvalue(1, 1, 1) end)
T("su.err.stridx", function() return debug.setupvalue(f, "a", 1) end)
T("su.nilval", function() local x = 1; local function k() return x end; debug.setupvalue(k, 1, nil); return k() end)
T("uid.same", function() return debug.upvalueid(f, 2) == debug.upvalueid(g, 2) end)
T("uid.diff", function() return debug.upvalueid(f, 1) == debug.upvalueid(f, 2) end)
T("uid.type", function() return type(debug.upvalueid(f, 1)) end)
T("uid.oob", function() return debug.upvalueid(f, 3) end)
T("uid.zero", function() return debug.upvalueid(f, 0) end)
T("uid.neg", function() return debug.upvalueid(f, -1) end)
T("uid.C", function() return debug.upvalueid(print, 1) end)
T("uid.Cwrap", function() local w = coroutine.wrap(function() end); return type(debug.upvalueid(w, 1)) end)
T("uid.Cwrap2", function() local w = coroutine.wrap(function() end); return debug.upvalueid(w, 2) end)
T("uid.err.num", function() return debug.upvalueid(1, 1) end)
T("uj.basic", function() local x, y = 1, 2; local function p() return x end; local function q() return y end; debug.upvaluejoin(p, 1, q, 1); return p(), debug.upvalueid(p, 1) == debug.upvalueid(q, 1) end)
T("uj.ret", function() local x, y = 1, 2; local function p() return x end; local function q() return y end; return debug.upvaluejoin(p, 1, q, 1) end)
T("uj.oob1", function() return debug.upvaluejoin(f, 3, g, 1) end)
T("uj.oob2", function() return debug.upvaluejoin(f, 1, g, 3) end)
T("uj.zero", function() return debug.upvaluejoin(f, 0, g, 1) end)
T("uj.C1", function() return debug.upvaluejoin(print, 1, g, 1) end)
T("uj.C2", function() return debug.upvaluejoin(f, 1, print, 1) end)
T("uj.Cwrap", function() local w = coroutine.wrap(function() end); return debug.upvaluejoin(f, 1, w, 1) end)
T("uj.err.none", function() return debug.upvaluejoin() end)
T("uj.err.n2", function() return debug.upvaluejoin(f) end)
T("uj.err.n3", function() return debug.upvaluejoin(f, 1) end)
T("uj.err.n4", function() return debug.upvaluejoin(f, 1, g) end)
T("uj.err.badf1", function() return debug.upvaluejoin(1, 1, g, 1) end)
T("uj.err.badf2", function() return debug.upvaluejoin(f, 1, 2, 1) end)
T("uj.err.str", function() return debug.upvaluejoin(f, "a", g, 1) end)
T("uj.self", function() local x = 1; local function p() return x end; debug.upvaluejoin(p, 1, p, 1); return p() end)
T("uj.sharedafter", function()
  local x, y = 1, 2
  local function p() return x end
  local function setp(v) x = v end
  local function q() return y end
  debug.upvaluejoin(p, 1, q, 1)
  setp(10)
  return p(), x, y
end)
