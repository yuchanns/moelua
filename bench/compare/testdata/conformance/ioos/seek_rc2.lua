-- ioos/seek_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from seek.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- seek / setvbuf return values and errors
local fn = "_io_seek_rc2.tmp"
local f = assert(io.open(fn, "w+b")); f:write("0123456789")
T("sk.badoff", function() return f:seek("set", "x") end)
T("sk.badoff2", function() return f:seek("set", 1.5) end)
f:close()
os.remove(fn)
