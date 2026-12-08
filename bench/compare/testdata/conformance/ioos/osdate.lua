-- ioos/osdate.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "d.bad._5d", "d.bad.__d", "d.bad.__c", "d.bad._z",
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
T("d.plain", function() return os.date("!hello world", 0) end)
T("d.empty", function() return os.date("!", 0) end)
T("d.empty2", function() return os.date("", 0) end)
T("d.long", function() return #os.date("!" .. ("%Y"):rep(500), 0) end)
T("d.nul", function() return os.date("!a\0%Y", 0) end)
T("d.badtime", function() return os.date("!%Y", "x") end)
T("d.flttime", function() return os.date("!%Y", 1.5) end)
T("d.flttime2", function() return os.date("!%Y", 1.0) end)
T("d.strtime", function() return os.date("!%Y", "100") end)
T("d.hugetime", function() return os.date("!%Y", 2^60) end)
T("d.hugetime2", function() return os.date("!%Y", math.maxinteger) end)
T("d.hugetime3", function() return os.date("!%Y", math.mininteger) end)
T("d.hugetime4", function() return os.date("!*t", 2^55).year end)
T("d.yr1e9", function() return os.date("!%Y", 31556952000000000) end)
T("d.badfmt", function() return os.date({}) end)
T("d.numfmt", function() return os.date(1, 0) end)
T("d.local.notz", function() return type(os.date()), type(os.date("%c")), type(os.date("*t").isdst) end)
T("d.local.keys", function() local o = {}; for k in pairs(os.date("*t", 0)) do o[#o + 1] = k end; table.sort(o); return table.concat(o, ",") end)
T("d.local.vs", function() return os.date("%Y-%m-%d %H:%M:%S", 1234567890) end)
T("d.local.vs2", function() return os.date("%c|%x|%X|%Z|%z|%p", 1700000000) end)
