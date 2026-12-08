-- errors/pcallmisc_rc1_rc2.lua: cases that differ from C Lua 5.5.1 for RC1_RC2 (combined RC1 (argument error function name) and RC2 (luaL_check*/typeerror wording)).
-- Split from pcallmisc.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- pcall/error interaction, error objects, tostring of error values at top level
T("pm.20", function() return pcall(string.format, "%d", "x") end)
