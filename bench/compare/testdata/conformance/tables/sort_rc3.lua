-- tables/sort_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from sort.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- table.sort
local function D(t) local o = {} for i = 1, #t do o[i] = tostring(t[i]) end return table.concat(o, ",") end
T("sort.mixed", function() local t = {1, "a", 2}; table.sort(t) end)
T("sort.mixed2", function() local t = {"a", 1}; table.sort(t) end)
T("sort.tbls", function() local t = {{}, {}}; table.sort(t) end)
T("sort.bools", function() local t = {true, false}; table.sort(t) end)
T("sort.strmixed", function() local t = {"10", 9}; table.sort(t) end)
