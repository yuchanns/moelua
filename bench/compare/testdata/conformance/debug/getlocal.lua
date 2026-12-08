-- debug/getlocal.lua: cases that match C Lua 5.5.1.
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
T("gl.inner_scope", function() local a = 1; do local b = 2; local r = L(1); return r end end)
T("gl.forloop", function() local r; for i = 1, 1 do r = L(1) end; return r end)
T("gl.forin", function() local r; for k, v in pairs({ x = 1 }) do r = L(1) end; return r end)
T("gl.forfloat", function() local r; for i = 1.0, 1 do r = L(1) end; return r end)
T("gl.close", function() local r; do local x <close> = nil; r = L(1) end; return r end)
T("gl.C_pcall", function() return select(2, pcall(function() return L(2) end)) end)
T("gl.C_tostring", function() local r; tostring(setmetatable({}, { __tostring = function() r = L(2); return "" end })); return r end)
T("gl.temp", function()
  local function f() return debug.getlocal(2, 5) end
  local a, b = 1, 2
  return a + b + (f() and 1 or 0), select(2, debug.getlocal(1, 3))
end)
T("gl.temps_scan", function()
  local a = 1
  local function g()
    local o = {}
    for i = 1, 12 do local n, v = debug.getlocal(2, i); o[#o + 1] = tostring(n) end
    return table.concat(o, ",")
  end
  return a, g(), "tail"
end)
T("gl.temps_expr", function()
  local function g()
    local o = {}
    for i = 1, 8 do local n = debug.getlocal(2, i); o[#o + 1] = tostring(n) end
    return table.concat(o, ",")
  end
  local x = { 1, 2, g() }
  return x[3]
end)
T("gl.fn.params", function() local function f(a, b, ...) local c end; return debug.getlocal(f, 1), debug.getlocal(f, 2), debug.getlocal(f, 3) end)
T("gl.fn.neg", function() local function f(a, ...) end; return debug.getlocal(f, -1) end)
T("gl.fn.zero", function() local function f(a) end; return debug.getlocal(f, 0) end)
T("gl.fn.C", function() return debug.getlocal(print, 1) end)
T("gl.fn.Cneg", function() return debug.getlocal(print, -1) end)
T("gl.lvl.zero", function() return debug.getlocal(1, 0) end)
T("gl.lvl.big", function() return debug.getlocal(100, 1) end)
T("gl.lvl.neg", function() return debug.getlocal(-1, 1) end)
T("gl.lvl0", function() return debug.getlocal(0, 1) end)
T("gl.lvl0b", function() return debug.getlocal(0, 2) end)
T("gl.lvl0neg", function() return debug.getlocal(0, -1) end)
T("gl.vararg.neg_oob", function() local function f(...) return debug.getlocal(1, -3) end; return f(1, 2) end)
T("gl.vararg.neg_ok", function() local function f(...) return debug.getlocal(1, -2) end; return f(1, 2) end)
T("gl.vararg.nonvar", function() local function f(a) return debug.getlocal(1, -1) end; return f(1) end)
-- setlocal
T("sl.basic", function() local a = 1; debug.setlocal(1, 1, 42); return a end)
T("sl.retname", function() local a = 1; return debug.setlocal(1, 1, 42) end)
T("sl.oob", function() local a = 1; return debug.setlocal(1, 10, 42) end)
T("sl.vararg", function() local function f(...) debug.setlocal(1, -2, "X"); return ... end; return f(1, 2, 3) end)
T("sl.vararg_ret", function() local function f(...) return debug.setlocal(1, -1, "X") end; return f(1) end)
T("sl.vararg_oob", function() local function f(...) return debug.setlocal(1, -5, "X") end; return f(1) end)
T("sl.up", function() local a = 1; local function g() debug.setlocal(2, 1, 7) end; g(); return a end)
T("sl.lvlbig", function() return debug.setlocal(100, 1, 1) end)
T("sl.const", function() local k <const> = 5; local t = {}; local r = debug.setlocal(1, 2, 9); return r, k end)
T("sl.lvl0", function() return debug.setlocal(0, 1, 9) end)
-- coroutine locals
local co = coroutine.create(function(a, ...) local b = a * 2; coroutine.yield(); return b end)
coroutine.resume(co, 5, "v1", "v2")
T("co.gl1", function() return debug.getlocal(co, 1, 1) end)
T("co.gl2", function() return debug.getlocal(co, 1, 2) end)
T("co.gl3", function() return debug.getlocal(co, 1, 3) end)
T("co.glneg", function() return debug.getlocal(co, 1, -1) end)
T("co.glneg2", function() return debug.getlocal(co, 1, -2) end)
T("co.glneg3", function() return debug.getlocal(co, 1, -3) end)
T("co.sl", function() return debug.setlocal(co, 1, 2, 100), select(2, coroutine.resume(co)) end)
local co2 = coroutine.create(function() local q = 1; error({}) end)
coroutine.resume(co2)
local co3 = coroutine.create(function() local q = 1; error("x") end)
coroutine.resume(co3)
