-- meta/primitives_mt_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from primitives_mt.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- metatables on primitive types via debug.setmetatable
local function A(s) return (tostring(s):gsub("0x%x+", "ADDR")) end
T("pm.setmt_bad", function() return debug.setmetatable(5, 5) end)
T("pm.setmt_none", function() return debug.setmetatable() end)
T("pm.setmt_one", function() return debug.setmetatable(5) end)
T("pm.getmt_none", function() return debug.getmetatable() end)
