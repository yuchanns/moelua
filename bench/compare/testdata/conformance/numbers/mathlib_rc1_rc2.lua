-- numbers/mathlib_rc1_rc2.lua: cases that differ from C Lua 5.5.1 for RC1_RC2 (combined RC1 (argument error function name) and RC2 (luaL_check*/typeerror wording)).
-- Split from mathlib.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- math library edge cases
local mi, ma = math.mininteger, math.maxinteger
T("m.type.none", function() return math.type() end)
