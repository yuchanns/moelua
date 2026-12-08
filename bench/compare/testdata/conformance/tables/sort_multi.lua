-- tables/sort_multi.lua: cases that differ from C Lua 5.5.1 for MULTI (multiple interacting Lua 5.5 conformance root causes).
-- Split from sort.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- table.sort
local function D(t) local o = {} for i = 1, #t do o[i] = tostring(t[i]) end return table.concat(o, ",") end
T("sort.namedobj", function() local t = {setmetatable({}, {__name = "Obj"}), 1}; table.sort(t) end)
T("sort.namedobj2", function() local mt = {__name = "Obj"}; local t = {setmetatable({}, mt), setmetatable({}, mt)}; table.sort(t) end)
