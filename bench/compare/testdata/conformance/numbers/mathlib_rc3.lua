-- numbers/mathlib_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from mathlib.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- math library edge cases
local mi, ma = math.mininteger, math.maxinteger
T("m.maxbad", function() return math.max(1, "x") end)
