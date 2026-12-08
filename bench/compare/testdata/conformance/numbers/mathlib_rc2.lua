-- numbers/mathlib_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from mathlib.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- math library edge cases
local mi, ma = math.mininteger, math.maxinteger
T("m.abs.bad", function() return math.abs("x") end)
T("m.abs.none", function() return math.abs() end)
T("m.ult.4", function() return math.ult(1.5, 2) end)
T("m.rand.empty", function() return math.random(2, 1) end)
T("m.rand.flt", function() return math.random(1.5) end)
T("m.rand.3", function() return math.random(1, 2, 3) end)
T("m.rand.seedflt2", function() math.randomseed(1.5); return math.random(100) end)
T("m.rand.minus", function() return math.random(-5) end)
