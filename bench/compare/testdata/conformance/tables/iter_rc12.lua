-- tables/iter_rc12.lua: cases that differ from C Lua 5.5.1 for RC12 (C frames for natives that call Lua, (C temporary), transfer info).
-- Split from iter.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- pairs/ipairs/next behaviour (order-free)
local function keys(t) local o = {} for k in pairs(t) do o[#o+1] = tostring(k) end table.sort(o) return table.concat(o, ",") end
T("it.pairs_mt_noncall", function() local t = setmetatable({}, {__pairs = 1}); return pairs(t) end)
