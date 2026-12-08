-- meta/tostring_name_multi.lua: cases that differ from C Lua 5.5.1 for MULTI (multiple interacting Lua 5.5 conformance root causes).
-- Split from tostring_name.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- __tostring / __name / __metatable
local function A(s) return (s:gsub("0x%x+", "ADDR"):gsub(": %x+$", ": ADDR")) end
-- __name in various error messages
local N = setmetatable({}, {__name = "Thing"})
T("nm.concat", function() return "a" .. N end)
-- __metatable
local prot = setmetatable({}, {__metatable = "locked"})
