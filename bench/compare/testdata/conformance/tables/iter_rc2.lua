-- tables/iter_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from iter.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- pairs/ipairs/next behaviour (order-free)
local function keys(t) local o = {} for k in pairs(t) do o[#o+1] = tostring(k) end table.sort(o) return table.concat(o, ",") end
T("it.pairs_none", function() return pairs() end)
