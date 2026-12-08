-- tables/insert_remove_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from insert_remove.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- table.insert / table.remove
local function D(t, n) local o = {} for i = 1, n do o[i] = tostring(t[i]) end return table.concat(o, ",") end
-- remove
T("rem.flt2", function() local t = {1, 2}; return table.remove(t, 1.5) end)
T("rem.str", function() local t = {1, 2}; return table.remove(t, "x") end)
