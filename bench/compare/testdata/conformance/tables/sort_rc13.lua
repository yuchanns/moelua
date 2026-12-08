-- tables/sort_rc13.lua: cases that differ from C Lua 5.5.1 for RC13 (#t border selection).
-- Split from sort.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- table.sort
local function D(t) local o = {} for i = 1, #t do o[i] = tostring(t[i]) end return table.concat(o, ",") end
T("sort.nils", function() local t = {1, nil, 3}; table.sort(t); return D(t) end)
