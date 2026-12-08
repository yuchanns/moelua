-- ioos/writefile_rc8.lua: cases that differ from C Lua 5.5.1 for RC8 (OS/file error formatting (luaL_fileresult, POSIX ENOENT/EBADF/ENOTDIR/EISDIR/EINVAL and loadfile cannot read)).
-- Split from writefile.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- io.write and file:write variants, return values
local fn = "_io_write_rc8.tmp"
T("w.readonly", function() local f = io.open(fn, "r"); local a, b, c = f:write("x"); f:close(); return a, b, c end)
T("w.openmissing", function() return io.open("_no_such_dir/x.txt", "r") end)
T("w.openmissingw", function() return io.open("_no_such_dir/x.txt", "w") end)
T("w.opendir", function() local f, e, c = io.open(".", "w"); return f, e, c end)
T("w.opendirr", function() local f, e, c = io.open(".", "r"); if f then local a, b, cc = f:read("a"); f:close(); return "opened", a, b, cc end; return f, e, c end)
T("w.opendirl", function() local f = io.open(".", "r"); if f then local a, b, cc = f:read("l"); f:close(); return a, b, cc end end)
os.remove(fn)
