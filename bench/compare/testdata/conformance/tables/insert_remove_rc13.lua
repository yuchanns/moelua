-- tables/insert_remove_rc13.lua: cases that differ from C Lua 5.5.1 for RC13 (#t border selection).
-- Split from insert_remove.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- table.insert / table.remove
local function D(t, n) local o = {} for i = 1, n do o[i] = tostring(t[i]) end return table.concat(o, ",") end
-- remove
T("rem.holey", function() local t = {1, nil, 3}; return table.remove(t, 2), t[2] end)
