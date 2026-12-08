-- tables/iter_rc1_rc2.lua: cases that differ from C Lua 5.5.1 for RC1_RC2 (combined RC1 (argument error function name) and RC2 (luaL_check*/typeerror wording)).
-- Split from iter.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- pairs/ipairs/next behaviour (order-free)
local function keys(t) local o = {} for k in pairs(t) do o[#o+1] = tostring(k) end table.sort(o) return table.concat(o, ",") end
T("it.pairs_nil", function() for k in pairs(nil) do end end)
