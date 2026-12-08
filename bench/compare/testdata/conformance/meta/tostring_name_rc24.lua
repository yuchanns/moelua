-- meta/tostring_name_rc24.lua: cases that differ from C Lua 5.5.1 for RC24 (__name in operator type errors).
-- Split from tostring_name.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- __tostring / __name / __metatable
local function A(s) return (s:gsub("0x%x+", "ADDR"):gsub(": %x+$", ": ADDR")) end
-- __name in various error messages
local N = setmetatable({}, {__name = "Thing"})
T("nm.call", function() return N() end)
-- __metatable
local prot = setmetatable({}, {__metatable = "locked"})
