-- debug/getlocal_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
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
-- setlocal
T("sl.err.none", function() return debug.setlocal() end)
T("sl.err.noval", function() return debug.setlocal(1, 1) end)
T("sl.err.fn", function() return debug.setlocal(print, 1, 1) end)
T("sl.err.str", function() return debug.setlocal(1, "a", 1) end)
-- coroutine locals
local co = coroutine.create(function(a, ...) local b = a * 2; coroutine.yield(); return b end)
coroutine.resume(co, 5, "v1", "v2")
local co2 = coroutine.create(function() local q = 1; error({}) end)
coroutine.resume(co2)
local co3 = coroutine.create(function() local q = 1; error("x") end)
coroutine.resume(co3)
