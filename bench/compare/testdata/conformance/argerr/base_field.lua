-- argerr/base_field.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "base.collectgarbage.num", "base.collectgarbage.neg", "base.collectgarbage.flt",
    "base.dofile.tbl", "base.dofile.num", "base.dofile.str", "base.dofile.bool", "base.dofile.fn",
    "base.dofile.neg", "base.dofile.flt", "base.getmetatable.none", "base.ipairs.none",
    "base.load.none", "base.load.nil", "base.load.tbl", "base.load.bool", "base.loadfile.tbl",
    "base.loadfile.num", "base.loadfile.str", "base.loadfile.bool", "base.loadfile.fn",
    "base.loadfile.neg", "base.loadfile.flt", "base.next.none", "base.next.nil", "base.next.tbl",
    "base.next.num", "base.next.str", "base.next.bool", "base.next.fn", "base.next.neg",
    "base.next.flt", "base.pairs.none", "base.rawequal.none", "base.rawlen.none",
    "base.rawlen.nil", "base.rawlen.num", "base.rawlen.bool", "base.rawlen.fn", "base.rawlen.neg",
    "base.rawlen.flt", "base.select.none", "base.select.nil", "base.select.tbl", "base.select.str",
    "base.select.bool", "base.select.fn", "base.select.flt", "base.xpcall.none", "base.xpcall.nil",
    "base.xpcall.tbl", "base.xpcall.num", "base.xpcall.str", "base.xpcall.bool", "base.xpcall.neg",
    "base.xpcall.flt",
  },
}
-- base library argument errors, called by global name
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
        local call = load("local v = ...; return " .. n .. (b[1] == "none" and "()" or "(v, v)"), "=base")
        T("base." .. n .. "." .. b[1], call, b[2])
      end
    end
  end
end
