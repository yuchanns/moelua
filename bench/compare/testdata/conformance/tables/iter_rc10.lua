-- tables/iter_rc10.lua: cases that differ from C Lua 5.5.1 for RC10 ("for iterator" naming in errors).
-- Split from iter.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- pairs/ipairs/next behaviour (order-free)
local function keys(t) local o = {} for k in pairs(t) do o[#o+1] = tostring(k) end table.sort(o) return table.concat(o, ",") end
T("it.forin_nonfunc", function() for k in 1 do end end)
T("it.forin_nil", function() for k in nil do end end)
T("it.forin_tbl", function() for k in {} do end end)
T("it.forin_glob", function() for k in undefinedglobal do end end)
T("it.forin_local", function() local it = 5; for k in it do end end)
