-- numbers/divzero.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- division/modulo by zero, NaN, inf, negative operands
T("dz.idiv0", function() local a, b = 1, 0; return a // b end)
T("dz.mod0", function() local a, b = 1, 0; return a % b end)
T("dz.idiv0k", function() return 1 // 0 end)
T("dz.mod0k", function() return 1 % 0 end)
T("dz.idiv0f", function() local a, b = 1, 0.0; return a // b end)
T("dz.mod0f", function() local a, b = 1, 0.0; return a % b end)
T("dz.idivneg0f", function() local a, b = 1, -0.0; return a // b end)
T("dz.modneg0f", function() local a, b = -1, -0.0; return a % b end)
T("dz.minneg1idiv", function() return math.mininteger // -1 end)
T("dz.minneg1mod", function() return math.mininteger % -1 end)
T("dz.minneg1div", function() return math.mininteger / -1 end)
T("dz.minneg1mul", function() return math.mininteger * -1 end)
T("dz.strdiv0f", function() return "1" // "0.0" end)
for _, a in ipairs { 5, -5, 5.5, -5.5, 0.0, -0.0 } do
  for _, b in ipairs { 3, -3, 3.0, -3.0, 1/0, -1/0, 0/0 } do
    T("dz.m." .. tostring(a) .. "." .. tostring(b), function() return a % b, a // b, math.fmod(a, b) end)
  end
end
T("dz.infmodinf", function() return (1/0) % (1/0) end)
T("dz.infidiv1", function() return (1/0) // 1 end)
T("dz.nanidiv1", function() return (0/0) // 1 ~= (0/0) // 1 end)
T("dz.fmodint0", function() return math.fmod(1, 0) end)
T("dz.fmodint0f", function() return math.fmod(1, 0.0) end)
T("dz.fmodmin", function() return math.fmod(math.mininteger, -1) end)
T("dz.fmodneg", function() return math.fmod(-6, 4), math.fmod(6, -4), math.fmod(-6.0, 4) end)
T("dz.fmodstr", function() return math.fmod("7", "3") end)
T("dz.fmodnil", function() return math.fmod(1) end)
