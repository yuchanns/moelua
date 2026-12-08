-- ioos/iomisc_rc8.lua: cases that differ from C Lua 5.5.1 for RC8 (OS/file error formatting (luaL_fileresult, POSIX ENOENT/EBADF/ENOTDIR/EISDIR/EINVAL and loadfile cannot read)).
-- Split from iomisc.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- io.input/io.output, default files, tmpfile, popen absence handling
local fn = "_io_misc_rc8.tmp"
T("io.input.missing", function() return io.input("_no_such_file.txt") end)
T("io.output.baddir", function() return io.output("_no_dir/x") end)
T("io.input.num", function() return io.input(1) end)
os.remove(fn)
