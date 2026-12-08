-- argerr/base_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from base.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "b.selectbadstr", "b.rawlen.num", "b.rawequal.one", "b.ipairs.none", "b.cg.num",
    "b.xpcall.nohandler", "b.xpcall.badhandler",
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
T("b.selectbadstr", select, "x", "a")
T("b.rawlen.num", rawlen, 5)
T("b.rawequal.one", rawequal, 1)
T("b.ipairs.none", ipairs)
T("b.cg.num", collectgarbage, 1)
T("b.xpcall.nohandler", xpcall, print)
T("b.xpcall.badhandler", function() return xpcall(error, 1, "m") end)
