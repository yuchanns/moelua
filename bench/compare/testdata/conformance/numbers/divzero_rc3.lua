-- numbers/divzero_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from divzero.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "dz.strdiv0", "dz.strmod0",
  },
}
-- division/modulo by zero, NaN, inf, negative operands
T("dz.strdiv0", function() return "1" // "0" end)
T("dz.strmod0", function() return "1" % "0" end)
for _, a in ipairs { 5, -5, 5.5, -5.5, 0.0, -0.0 } do
  for _, b in ipairs { 3, -3, 3.0, -3.0, 1/0, -1/0, 0/0 } do
    T("dz.m." .. tostring(a) .. "." .. tostring(b), function() return a % b, a // b, math.fmod(a, b) end)
  end
end
