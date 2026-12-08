-- ioos/osmisc_rc8.lua: cases that differ from C Lua 5.5.1 for RC8 (OS/file error formatting (luaL_fileresult, POSIX ENOENT/EBADF/ENOTDIR/EISDIR/EINVAL and loadfile cannot read)).
-- Split from osmisc.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- os.getenv/remove/rename/tmpname/clock/exit argument handling
T("r.missing", function() return os.remove("_no_such_file.tmp") end)
T("r.missingdir", function() return os.remove("_no_such_dir/x") end)
T("r.empty", function() return os.remove("") end)
T("mv.missing", function() return os.rename("_no_such_a.tmp", "_no_such_b.tmp") end)
T("mv.todir", function() local f = io.open("_osmisc_a_rc8.tmp", "w"); f:close(); local a, b, c = os.rename("_osmisc_a_rc8.tmp", "_no_dir/b"); os.remove("_osmisc_a_rc8.tmp"); return a, b, c end)
T("open.notdir", function() local f = io.open("_osmisc_f_rc8.tmp", "w"); f:close(); local a, b, c = io.open("_osmisc_f_rc8.tmp/x", "r"); os.remove("_osmisc_f_rc8.tmp"); return a, b, c end)
T("dofile.dir", function() return dofile(".") end)
T("loadfile.dir", function() return loadfile(".") end)
