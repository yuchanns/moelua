-- ioos/osdate_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from osdate.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "d.bad._5d", "d.bad.__d", "d.bad.__c",
  },
}
-- os.date with fixed times
local times = { 0, 86399, 951782400, 1234567890, 1700000000, 2147483647, 4102444800, -1, -86400 }
local specs = { "a", "A", "b", "B", "c", "C", "d", "D", "e", "F", "g", "G", "h", "H", "I", "j", "m", "M", "n", "p", "r", "R", "S", "t", "T", "u", "U", "V", "w", "W", "x", "X", "y", "Y", "%", "Ec", "EC", "Ex", "EX", "Ey", "EY", "Od", "Oe", "OH", "OI", "Om", "OM", "OS", "Ou", "OU", "OV", "Ow", "OW", "Oy" }
for i, t in ipairs(times) do
  for _, s in ipairs(specs) do
    T("d.u." .. i .. "." .. s:gsub("%%", "pct"), function() return os.date("!%" .. s, t) end)
  end
  T("d.tbl." .. i, function() local d = os.date("!*t", t); return d.year, d.month, d.day, d.hour, d.min, d.sec, d.wday, d.yday, d.isdst end)
  T("d.tbl2." .. i, function() local d = os.date("!t", t); return d.year, d.month, d.day end)
end
local bad = { "%", "%Q", "%E", "%Ez", "%O", "%Oz", "%5d", "%-d", "%#c", "%Ee", "%L", "%z", "%Z", "%s", "%k", "%l", "%P", "%+", "%i", "%J", "abc%", "%%%" }
for _, b in ipairs(bad) do T("d.bad." .. b:gsub("[^%w]", "_"), function() return os.date("!" .. b, 0) end) end
