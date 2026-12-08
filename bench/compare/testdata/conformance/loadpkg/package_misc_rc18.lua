-- loadpkg/package_misc_rc18.lua: cases that differ from C Lua 5.5.1 for RC18 (embedded NUL in chunk names and searchpath).
-- Split from package_misc.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- package table details
T("pm.searchpath.nul", function() return package.searchpath("a\0b", "./?.lua") end)
T("pm.searchpath.pathnul", function() return package.searchpath("a", "./?\0.lua;x?") end)
