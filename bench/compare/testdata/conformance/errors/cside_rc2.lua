-- errors/cside_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from cside.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- runtime errors raised by the core (luaG_*) while a C function is running: no position prefix in C Lua
T("cs.arith_in_c", function() return string.format("%d", setmetatable({}, { __index = 1 })) end)
T("cs.rawequal_one", function() return rawequal({}) end)
