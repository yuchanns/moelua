-- tables/create_keys_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from create_keys.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- table.create and key normalisation
T("cr.flt", function() return table.create(1.5) end)
T("cr.strx", function() return table.create("x") end)
T("cr.nil", function() return table.create(nil) end)
T("cr.tbl", function() return table.create({}) end)
-- keys
-- rawequal/rawget/rawset
T("raw.eqnone", function() return rawequal() end)
T("raw.eqone", function() return rawequal(1) end)
