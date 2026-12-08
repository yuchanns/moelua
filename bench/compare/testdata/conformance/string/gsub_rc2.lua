-- string/gsub_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from gsub.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
local s = "hello world from Lua"
T("gs.6", function() return string.gsub(s, "o", "0", 1.5) end)
local tbl = { hello = "HI", world = false, from = 1, Lua = 2.5 }
T("gs.bad3", function() return string.gsub(s, "o") end)
T("gs.bad7", function() return string.gsub(s, "o", "x", "y") end)
T("gs.bad8", function() return string.gsub(s, "o", "x", {}) end)
T("gm.17", function() return string.gmatch("abc", ".", 1.5) end)
