-- argerr/base_rc1.lua: cases that differ from C Lua 5.5.1 for RC1 (argument error function name: call-site name, method self shift, "bad extra argument", pushglobalfuncname).
-- Split from base.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "base.assert.none", "base.collectgarbage.tbl", "base.collectgarbage.str",
    "base.collectgarbage.bool", "base.collectgarbage.fn", "base.dofile.tbl", "base.dofile.bool",
    "base.dofile.fn", "base.error.tbl", "base.error.str", "base.error.bool", "base.error.fn",
    "base.error.flt", "base.load.fn", "base.loadfile.tbl", "base.loadfile.bool",
    "base.loadfile.fn", "base.pcall.none", "base.rawget.none", "base.rawget.nil",
    "base.rawget.num", "base.rawget.str", "base.rawget.bool", "base.rawget.fn", "base.rawget.neg",
    "base.rawget.flt", "base.rawset.none", "base.rawset.nil", "base.rawset.tbl", "base.rawset.num",
    "base.rawset.str", "base.rawset.bool", "base.rawset.fn", "base.rawset.neg", "base.rawset.flt",
    "base.setmetatable.none", "base.setmetatable.nil", "base.setmetatable.num",
    "base.setmetatable.str", "base.setmetatable.bool", "base.setmetatable.fn",
    "base.setmetatable.neg", "base.setmetatable.flt", "base.tonumber.none", "base.tonumber.tbl",
    "base.tonumber.num", "base.tonumber.str", "base.tonumber.bool", "base.tonumber.fn",
    "base.tonumber.neg", "base.tonumber.flt", "base.tostring.none", "base.type.none",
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
