-- tables/move_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from move.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- table.move
local function D(t, a, b) local o = {} for i = a, b do o[#o+1] = tostring(t[i]) end return table.concat(o, ",") end
T("mv.none", function() table.move() end)
