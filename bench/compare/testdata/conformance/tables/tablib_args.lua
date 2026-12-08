-- tables/tablib_args.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "ta.create1.nil", "ta.rawlen.nil", "ta.next1.nil", "ta.ipairs1.nil", "ta.pairs1.nil",
    "ta.select1.nil", "ta.remove2.str", "ta.concat3.str", "ta.concat4.str", "ta.unpack2.str",
    "ta.unpack3.str", "ta.create1.str", "ta.create2.str", "ta.next1.str", "ta.pairs1.str",
    "ta.select1.str", "ta.next1.numstr", "ta.pairs1.numstr", "ta.remove2.flt", "ta.concat3.flt",
    "ta.concat4.flt", "ta.unpack2.flt", "ta.unpack3.flt", "ta.create1.flt", "ta.create2.flt",
    "ta.rawlen.flt", "ta.next1.flt", "ta.ipairs1.flt", "ta.pairs1.flt", "ta.select1.flt",
    "ta.rawlen.intflt", "ta.next1.intflt", "ta.ipairs1.intflt", "ta.pairs1.intflt",
    "ta.remove2.tbl", "ta.concat2.tbl", "ta.concat3.tbl", "ta.concat4.tbl", "ta.unpack2.tbl",
    "ta.unpack3.tbl", "ta.create1.tbl", "ta.create2.tbl", "ta.select1.tbl", "ta.remove2.bool",
    "ta.concat2.bool", "ta.concat3.bool", "ta.concat4.bool", "ta.unpack2.bool", "ta.unpack3.bool",
    "ta.create1.bool", "ta.create2.bool", "ta.rawlen.bool", "ta.next1.bool", "ta.ipairs1.bool",
    "ta.pairs1.bool", "ta.select1.bool", "ta.remove2.fn", "ta.concat2.fn", "ta.concat3.fn",
    "ta.concat4.fn", "ta.unpack2.fn", "ta.unpack3.fn", "ta.create1.fn", "ta.create2.fn",
    "ta.rawlen.fn", "ta.next1.fn", "ta.ipairs1.fn", "ta.pairs1.fn", "ta.select1.fn",
    "ta.remove2.big", "ta.concat3.big", "ta.concat4.big", "ta.unpack2.big", "ta.unpack3.big",
    "ta.create1.big", "ta.create2.big", "ta.rawlen.big", "ta.next1.big", "ta.ipairs1.big",
    "ta.pairs1.big", "ta.select1.big", "ta.remove2.nan", "ta.concat3.nan", "ta.concat4.nan",
    "ta.unpack2.nan", "ta.unpack3.nan", "ta.create1.nan", "ta.create2.nan", "ta.rawlen.nan",
    "ta.next1.nan", "ta.ipairs1.nan", "ta.pairs1.nan", "ta.select1.nan",
  },
}
-- argument type checks for table library and table-related base functions (called via field, inside closures)
local vals = { {"nil", nil}, {"str", "x"}, {"numstr", "2"}, {"flt", 1.5}, {"intflt", 2.0}, {"tbl", {}}, {"bool", true}, {"fn", print}, {"big", 2^63}, {"nan", 0/0} }
for _, v in ipairs(vals) do
  local x = v[2]
  T("ta.insert2." .. v[1], function() local t = {1}; table.insert(t, x, "v"); return #t end)
  T("ta.remove2." .. v[1], function() local t = {1}; return table.remove(t, x) end)
  T("ta.concat2." .. v[1], function() return table.concat({1, 2}, x) end)
  T("ta.concat3." .. v[1], function() return table.concat({1, 2}, "", x) end)
  T("ta.concat4." .. v[1], function() return table.concat({1, 2}, "", 1, x) end)
  T("ta.unpack2." .. v[1], function() return table.unpack({1, 2}, x) end)
  T("ta.unpack3." .. v[1], function() return table.unpack({1, 2}, 1, x) end)
  T("ta.move2." .. v[1], function() return table.move({1}, x, 1, 1) ~= nil end)
  T("ta.move4." .. v[1], function() return table.move({1}, 1, 1, x) ~= nil end)
  T("ta.move5." .. v[1], function() return table.move({1}, 1, 1, 1, x) ~= nil end)
  T("ta.sort2." .. v[1], function() local t = {2, 1}; table.sort(t, x); return t[1] end)
  T("ta.create1." .. v[1], function() return table.create(x) ~= nil end)
  T("ta.create2." .. v[1], function() return table.create(1, x) ~= nil end)
  T("ta.t1.insert." .. v[1], function() table.insert(x, 1) end)
  T("ta.t1.remove." .. v[1], function() return table.remove(x) end)
  T("ta.t1.concat." .. v[1], function() return table.concat(x) end)
  T("ta.t1.unpack." .. v[1], function() return table.unpack(x, 1, 1) end)
  T("ta.t1.sort." .. v[1], function() table.sort(x) end)
  T("ta.t1.move." .. v[1], function() return table.move(x, 1, 1, 1) ~= nil end)
  T("ta.rawlen." .. v[1], function() return rawlen(x) end)
  T("ta.rawget1." .. v[1], function() return rawget(x, 1) end)
  T("ta.rawset1." .. v[1], function() return rawset(x, 1, 1) ~= nil end)
  T("ta.next1." .. v[1], function() return next(x) end)
  T("ta.ipairs1." .. v[1], function() for _ in ipairs(x) do end return "ok" end)
  T("ta.pairs1." .. v[1], function() for _ in pairs(x) do end return "ok" end)
  T("ta.setmt2." .. v[1], function() return setmetatable({}, x) ~= nil end)
  T("ta.select1." .. v[1], function() return select(x, "a", "b") end)
end
T("ta.wrongnum", function() table.insert({}, 1, 2, 3, 4) end)
T("ta.wrongnum0", function() table.insert({}) end)
T("ta.insert_extra_meta", function() table.insert(setmetatable({}, {__name = "Z"}), 1, 2, 3) end)
