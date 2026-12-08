-- meta/primitives_mt_rc24.lua: cases that differ from C Lua 5.5.1 for RC24 (__name in operator type errors).
-- Split from primitives_mt.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- metatables on primitive types via debug.setmetatable
local function A(s) return (tostring(s):gsub("0x%x+", "ADDR")) end
T("pm.name_bool", function() debug.setmetatable(true, {__name = "Bool"}); local ok, e = pcall(function() return true + 1 end); local ok2, e2 = pcall(function() return string.rep(true) end); debug.setmetatable(true, nil); return e, e2 end)
