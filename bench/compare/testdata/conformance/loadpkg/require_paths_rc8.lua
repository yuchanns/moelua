-- loadpkg/require_paths_rc8.lua: cases that differ from C Lua 5.5.1 for RC8 (OS/file error formatting (luaL_fileresult, POSIX ENOENT/EBADF/ENOTDIR/EISDIR/EINVAL and loadfile cannot read)).
-- Split from require_paths.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- require message formatting across path configurations, init.lua, nested dirs
local function wr(n, s) local f = assert(io.open(n, "w")); f:write(s); f:close() end
package.cpath = ""
T("rp.unreadable.dir", function()
  -- a directory name matching the pattern: fopen succeeds on directories? readable() check
  package.path = "./?"; package.cpath = ""
  return require(".")
end)
T("rp.loadfile.missing", function() return loadfile("./no/such.lua") end)
T("rp.dofile.missing", function() return dofile("./no/such.lua") end)
T("rp.loadfile.dir", function() return loadfile(".") end)
T("rp.dofile.dir", function() return dofile(".") end)
