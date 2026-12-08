-- tables/tablib_args_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from tablib_args.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "ta.ipairs1.nil", "ta.ipairs1.flt", "ta.ipairs1.intflt", "ta.ipairs1.bool", "ta.ipairs1.fn",
    "ta.ipairs1.big", "ta.ipairs1.nan",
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
