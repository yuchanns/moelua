-- argerr/base_rc1_rc2.lua: cases that differ from C Lua 5.5.1 for RC1_RC2 (combined RC1 (argument error function name) and RC2 (luaL_check*/typeerror wording)).
-- Split from base.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "base.collectgarbage.num", "base.collectgarbage.neg", "base.collectgarbage.flt",
    "base.getmetatable.none", "base.ipairs.none", "base.load.none", "base.load.nil",
    "base.load.tbl", "base.load.bool", "base.next.none", "base.next.nil", "base.next.num",
    "base.next.str", "base.next.bool", "base.next.fn", "base.next.neg", "base.next.flt",
    "base.pairs.none", "base.rawlen.none", "base.rawlen.nil", "base.rawlen.num",
    "base.rawlen.bool", "base.rawlen.fn", "base.rawlen.neg", "base.rawlen.flt", "base.select.none",
    "base.select.nil", "base.select.tbl", "base.select.str", "base.select.bool", "base.select.fn",
    "base.select.flt", "base.xpcall.none", "base.xpcall.nil", "base.xpcall.tbl", "base.xpcall.num",
    "base.xpcall.str", "base.xpcall.bool", "base.xpcall.neg", "base.xpcall.flt",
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
