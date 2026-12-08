-- numbers/divzero_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from divzero.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "dz.fmodbad",
  },
}
-- division/modulo by zero, NaN, inf, negative operands
for _, a in ipairs { 5, -5, 5.5, -5.5, 0.0, -0.0 } do
  for _, b in ipairs { 3, -3, 3.0, -3.0, 1/0, -1/0, 0/0 } do
    T("dz.m." .. tostring(a) .. "." .. tostring(b), function() return a % b, a // b, math.fmod(a, b) end)
  end
end
T("dz.fmodbad", function() return math.fmod({}, 1) end)
