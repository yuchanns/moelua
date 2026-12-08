-- meta/primitives_mt_multi.lua: cases that differ from C Lua 5.5.1 for MULTI (multiple interacting Lua 5.5 conformance root causes).
-- Split from primitives_mt.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- metatables on primitive types via debug.setmetatable
local function A(s) return (tostring(s):gsub("0x%x+", "ADDR")) end
T("pm.name_num", function() debug.setmetatable(0, {__name = "Num"}); local ok, e = pcall(function() return 1 < {} end); local ok2, e2 = pcall(string.rep, 1, {}); debug.setmetatable(0, nil); return e, e2 end)
