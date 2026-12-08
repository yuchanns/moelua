-- tables/cfunc_runerror_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from cfunc_runerror.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- VM runtime errors raised while a C function is running (luaG_runerror adds no position when ci is not Lua)
T("cr.concat_mm", function() return table.concat({1, 2}, setmetatable({}, {__concat = function() return "x" end})) end)
