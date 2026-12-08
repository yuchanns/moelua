-- debug/upvalue_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from upvalue.lua; sibling cases live in adjacent scripts.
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
T("gu.err.flt", function() return debug.getupvalue(f, 1.5) end)
T("uid.err.none", function() return debug.upvalueid() end)
T("uid.err.noidx", function() return debug.upvalueid(f) end)
T("uid.err.str", function() return debug.upvalueid(f, "z") end)
