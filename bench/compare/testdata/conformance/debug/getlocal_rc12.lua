-- debug/getlocal_rc12.lua: cases that differ from C Lua 5.5.1 for RC12 (C frames for natives that call Lua, (C temporary), transfer info).
-- Split from getlocal.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- debug.getlocal / setlocal: params, locals, varargs, temporaries, errors, functions
local function L(level)
  local o, i = {}, 1
  while true do
    local n, v = debug.getlocal(level + 1, i)
    if not n then break end
    o[#o + 1] = n .. "=" .. S(v)
    i = i + 1
  end
  local j = -1
  while true do
    local n, v = debug.getlocal(level + 1, j)
    if not n then break end
    o[#o + 1] = n .. "@" .. j .. "=" .. S(v)
    j = j - 1
  end
  return table.concat(o, " ")
end
T("gl.params", function() local function f(a, b, c) local d = 4; return L(1) end; return f(1, "x") end)
T("gl.varargs", function() local function f(a, ...) local z = 9; return L(1) end; return f(1, 2, 3, nil) end)
T("gl.varargs0", function() local function f(...) return L(1) end; return f() end)
T("gl.varargs_nil", function() local function f(...) return L(1) end; return f(nil, nil) end)
T("gl.scoped", function() local a = 1; do local b = 2 end; local c = 3; return L(1) end)
T("gl.const", function() local k <const> = 10; local s <const> = "str"; local t <const> = {}; return L(1) end)
T("gl.C", function() local r; table.sort({ 2, 1 }, function(a, b) r = r or L(2); return a < b end); return r end)
T("gl.Cstr", function() local r; string.gsub("abc", "b", function() r = L(2) end); return r end)
T("gl.err.none", function() return debug.getlocal() end)
T("gl.err.one", function() return debug.getlocal(1) end)
T("gl.err.str", function() return debug.getlocal("x", 1) end)
T("gl.err.idxstr", function() return debug.getlocal(1, "x") end)
T("gl.err.idxflt", function() return debug.getlocal(1, 1.5) end)
T("gl.err.tbl", function() return debug.getlocal({}, 1) end)
T("gl.err.thread_none", function() return debug.getlocal(coroutine.create(print)) end)
T("gl.err.thread_lvl", function() return debug.getlocal(coroutine.create(print), 1, 1) end)
T("gl.err.thread_lvl0", function() return debug.getlocal(coroutine.create(print), 0, 1) end)
-- setlocal
T("sl.C", function() local r; table.sort({ 2, 1 }, function(a, b) r = r or debug.setlocal(2, 1, 0); return a < b end); return r end)
-- coroutine locals
local co = coroutine.create(function(a, ...) local b = a * 2; coroutine.yield(); return b end)
coroutine.resume(co, 5, "v1", "v2")
T("co.gl0", function() return debug.getlocal(co, 0, 1) end)
T("co.gllvl2", function() return debug.getlocal(co, 2, 1) end)
T("co.dead_gl", function() local d = coroutine.create(function(a) local b = a * 2; return b end); coroutine.resume(d, 5); return debug.getlocal(d, 1, 1) end)
T("co.err.lvl", function() return debug.getlocal(co, 5, 1) end)
local co2 = coroutine.create(function() local q = 1; error({}) end)
coroutine.resume(co2)
T("co.deaderr_gl", function() return debug.getlocal(co2, 1, 1) end)
T("co.deaderr_gl0", function() return debug.getlocal(co2, 0, 1) end)
local co3 = coroutine.create(function() local q = 1; error("x") end)
coroutine.resume(co3)
T("co.deaderr3", function() return debug.getlocal(co3, 1, 1) end)
T("co.fresh", function() return debug.getlocal(coroutine.create(function(a) end), 1, 1) end)
