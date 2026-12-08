-- ioos/seek_rc8.lua: cases that differ from C Lua 5.5.1 for RC8 (OS/file error formatting (luaL_fileresult, POSIX ENOENT/EBADF/ENOTDIR/EISDIR/EINVAL and loadfile cannot read)).
-- Split from seek.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- seek / setvbuf return values and errors
local fn = "_io_seek_rc8.tmp"
local f = assert(io.open(fn, "w+b")); f:write("0123456789")
T("sk.neg", function() return f:seek("set", -1) end)
T("sk.neg2", function() return f:seek("cur", -1000) end)
f:close()
os.remove(fn)
