-- tables/concat_unpack_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from concat_unpack.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- table.concat / table.unpack / table.pack
T("cc.septbl", function() return table.concat({1, 2}, {}) end)
T("cc.ibad", function() return table.concat({1, 2}, "", "x") end)
T("cc.iflt", function() return table.concat({1, 2}, "", 1.5) end)
-- unpack
T("up.flt2", function() return table.unpack({1, 2}, 1.5) end)
-- pack
