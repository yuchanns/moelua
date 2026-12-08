-- ioos/iomisc_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from iomisc.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- io.input/io.output, default files, tmpfile, popen absence handling
local fn = "_io_misc_rc2.tmp"
T("io.read.badfmt", function() return io.read("z") end)
os.remove(fn)
