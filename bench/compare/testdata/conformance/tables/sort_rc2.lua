-- tables/sort_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from sort.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- table.sort
local function D(t) local o = {} for i = 1, #t do o[i] = tostring(t[i]) end return table.concat(o, ",") end
T("sort.toobig", function() table.sort(setmetatable({}, {__len = function() return math.maxinteger end})) end)
T("sort.toobig2", function() table.sort(setmetatable({}, {__len = function() return 2^31 end})) end)
T("sort.toobig3", function() table.sort(setmetatable({}, {__len = function() return 2^31 - 1 end}), function() error("E") end) end)
