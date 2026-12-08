-- ioos/seek_rc1.lua: cases that differ from C Lua 5.5.1 for RC1 (argument error function name: call-site name, method self shift, "bad extra argument", pushglobalfuncname).
-- Split from seek.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- seek / setvbuf return values and errors
local fn = "_io_seek_rc1.tmp"
local f = assert(io.open(fn, "w+b")); f:write("0123456789")
T("sk.vbuf.bad", function() return f:setvbuf("bogus") end)
T("sk.vbuf.none", function() return f:setvbuf() end)
T("sk.vbuf.size", function() return f:setvbuf("full", "x") end)
f:close()
os.remove(fn)
