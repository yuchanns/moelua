-- argerr/base_rc8.lua: cases that differ from C Lua 5.5.1 for RC8 (OS/file error formatting (luaL_fileresult, POSIX ENOENT/EBADF/ENOTDIR/EISDIR/EINVAL and loadfile cannot read)).
-- Split from base.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "base.dofile.num", "base.dofile.str", "base.dofile.neg", "base.dofile.flt",
    "base.loadfile.num", "base.loadfile.str", "base.loadfile.neg", "base.loadfile.flt",
    "b.dofile.missing", "b.loadfile.missing", "b.loadfile.mode",
  },
}
-- base library argument errors, many call styles
local fns = {
  "assert","collectgarbage","dofile","error","getmetatable","ipairs","load","loadfile","next","pairs",
  "pcall","print","rawequal","rawget","rawlen","rawset","select","setmetatable","tonumber","tostring","type","xpcall",
}
local bad = { {"none"}, {"nil", nil}, {"tbl", {}}, {"num", 1}, {"str", "x"}, {"bool", true}, {"fn", print}, {"neg", -1}, {"flt", 1.5} }
local skip = { dofile = { none = true, ["nil"] = true }, loadfile = { none = true, ["nil"] = true }, print = true, tostring = { tbl = true, fn = true }, pcall = { fn = true }, xpcall = { fn = true } }
for _, n in ipairs(fns) do
  if skip[n] ~= true then
    for _, b in ipairs(bad) do
      if not (skip[n] and skip[n][b[1]]) then
        local f = _G[n]
        if b[1] == "none" then T("base." .. n .. "." .. b[1], function() return f() end)
        else T("base." .. n .. "." .. b[1], function() return f(b[2], b[2]) end) end
      end
    end
  end
end
-- specific
T("b.dofile.missing", dofile, "/nonexistent/file.lua")
T("b.loadfile.missing", loadfile, "/nonexistent/file.lua")
T("b.loadfile.mode", loadfile, "/nonexistent/file.lua", "q")
