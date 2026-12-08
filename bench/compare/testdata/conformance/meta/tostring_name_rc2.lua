-- meta/tostring_name_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from tostring_name.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- __tostring / __name / __metatable
local function A(s) return (s:gsub("0x%x+", "ADDR"):gsub(": %x+$", ": ADDR")) end
-- __name in various error messages
local N = setmetatable({}, {__name = "Thing"})
T("nm.argcheck", function() return string.len(N) end)
T("nm.argcheck2", function() return math.abs(N) end)
T("nm.argcheck6", function() return select(N) end)
T("nm.argcheck7", function() return utf8.len(N) end)
-- __metatable
local prot = setmetatable({}, {__metatable = "locked"})
T("mtp.getmt_none", function() return getmetatable() end)
