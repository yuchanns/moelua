-- argerr/base.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "base.assert.none", "base.collectgarbage.tbl", "base.collectgarbage.num",
    "base.collectgarbage.str", "base.collectgarbage.bool", "base.collectgarbage.fn",
    "base.collectgarbage.neg", "base.collectgarbage.flt", "base.dofile.tbl", "base.dofile.num",
    "base.dofile.str", "base.dofile.bool", "base.dofile.fn", "base.dofile.neg", "base.dofile.flt",
    "base.error.tbl", "base.error.str", "base.error.bool", "base.error.fn", "base.error.flt",
    "base.getmetatable.none", "base.ipairs.none", "base.load.none", "base.load.nil",
    "base.load.tbl", "base.load.bool", "base.load.fn", "base.loadfile.tbl", "base.loadfile.num",
    "base.loadfile.str", "base.loadfile.bool", "base.loadfile.fn", "base.loadfile.neg",
    "base.loadfile.flt", "base.next.none", "base.next.nil", "base.next.tbl", "base.next.num",
    "base.next.str", "base.next.bool", "base.next.fn", "base.next.neg", "base.next.flt",
    "base.pairs.none", "base.pcall.none", "base.rawequal.none", "base.rawget.none",
    "base.rawget.nil", "base.rawget.num", "base.rawget.str", "base.rawget.bool", "base.rawget.fn",
    "base.rawget.neg", "base.rawget.flt", "base.rawlen.none", "base.rawlen.nil", "base.rawlen.num",
    "base.rawlen.bool", "base.rawlen.fn", "base.rawlen.neg", "base.rawlen.flt", "base.rawset.none",
    "base.rawset.nil", "base.rawset.tbl", "base.rawset.num", "base.rawset.str", "base.rawset.bool",
    "base.rawset.fn", "base.rawset.neg", "base.rawset.flt", "base.select.none", "base.select.nil",
    "base.select.tbl", "base.select.str", "base.select.bool", "base.select.fn", "base.select.flt",
    "base.setmetatable.none", "base.setmetatable.nil", "base.setmetatable.num",
    "base.setmetatable.str", "base.setmetatable.bool", "base.setmetatable.fn",
    "base.setmetatable.neg", "base.setmetatable.flt", "base.tonumber.none", "base.tonumber.tbl",
    "base.tonumber.num", "base.tonumber.str", "base.tonumber.bool", "base.tonumber.fn",
    "base.tonumber.neg", "base.tonumber.flt", "base.tostring.none", "base.type.none",
    "base.xpcall.none", "base.xpcall.nil", "base.xpcall.tbl", "base.xpcall.num", "base.xpcall.str",
    "base.xpcall.bool", "base.xpcall.neg", "base.xpcall.flt",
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
T("b.select0", select, 0, 1)
T("b.selectneg", select, -1, 1, 2)
T("b.selectneg2", select, -3, 1, 2)
T("b.selecthash", select, "#", nil, nil)
T("b.selectstr", select, "2", "a", "b")
T("b.tonumber.base1", tonumber, "10", 1)
T("b.tonumber.base37", tonumber, "10", 37)
T("b.tonumber.basenum", tonumber, 10, 16)
T("b.tonumber.basestr", tonumber, "zz", 36)
T("b.tonumber.baseneg", tonumber, "-ff", 16)
T("b.tonumber.basesp", tonumber, "  ff  ", 16)
T("b.tonumber.basenone", tonumber, "1e1", nil)
T("b.tonumber.basefl", tonumber, "7", 8.0)
T("b.tonumber.basefl2", tonumber, "7", 8.5)
T("b.tonumber.nonearg", tonumber)
T("b.setmt.bad2", setmetatable, {}, 1)
T("b.setmt.prot", function() local t = setmetatable({}, {__metatable = 1}); return setmetatable(t, {}) end)
T("b.setmt.protnil", function() local t = setmetatable({}, {__metatable = false}); return setmetatable(t, nil) end)
T("b.getmt.prot", function() return getmetatable(setmetatable({}, {__metatable = "p"})) end)
T("b.getmt.str", function() return getmetatable("").__index == string end)
T("b.rawset.num", rawset, {}, nil, 1)
T("b.rawset.nan", rawset, {}, 0/0, 1)
T("b.rawget.nokey", rawget, {})
T("b.next.badkey", next, {}, "nokey")
T("b.next.badkey2", next, {1, 2}, 3)
T("b.ipairs.nil", ipairs, nil)
T("b.error.none", error)
T("b.error.nil", error, nil)
T("b.assert.msg", assert, false, "boom")
T("b.assert.tbl", assert, nil, {})
T("b.assert.nomsg", assert, nil)
T("b.assert.many", assert, 1, 2, 3)
T("b.cg.bad", collectgarbage, "bogus")
T("b.cg.step.str", collectgarbage, "step", "x")
T("b.cg.isrunning", collectgarbage, "isrunning")
T("b.cg.countt", function() return type(collectgarbage("count")) end)
T("b.cg.setpause", collectgarbage, "setpause", 100)
T("b.cg.param", collectgarbage, "param", "pause")
T("b.cg.param.bad", collectgarbage, "param", "bogus")
T("b.cg.param.none", collectgarbage, "param")
T("b.pcall.none", pcall)
T("b.load.badmode", load, "return 1", "x", "q")
T("b.load.num", load, 42)
T("b.load.fnret", function() local i = 0; return load(function() i = i + 1; if i == 1 then return 1 end end) end)
T("b.load.env", function() return load("return x", "c", "t", {x = 9})() end)
T("b.tostring.none", tostring)
T("b.tostring.tostr_nonstr", function() return tostring(setmetatable({}, {__tostring = function() return 1 end})) end)
T("b.tostring.name", function() return (tostring(setmetatable({}, {__name = "MyT"})):gsub("0x%x+", "ADDR"):gsub(": [%x]+", ": ADDR")) end)
T("b.tostring.namenum", function() return (tostring(setmetatable({}, {__name = 5})):gsub("0x%x+", "ADDR")) end)
T("b.print.tostr_err", function() print(setmetatable({}, {__tostring = function() return {} end})) end)
T("b.print.name", function() print(setmetatable({}, {__tostring = function() return "ok" end}), 1, nil) end)
T("b.type.none", type)
T("b.pairs.mt", function() local t = setmetatable({}, {__pairs = function(t) return function(_, k) if not k then return 1, 2 end end, t, nil end}); local o = {}; for k, v in pairs(t) do o[#o+1] = k .. "=" .. v end; return table.concat(o) end)
T("b.ipairs.idx", function() local t = setmetatable({}, {__index = function(_, i) if i < 4 then return i * 10 end end}); local s = 0; for _, v in ipairs(t) do s = s + v end; return s end)
