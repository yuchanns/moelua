-- string/format_s_q.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
local vals = { "", "abc", "a\0b", "\n\r\t\\\"'", "\1\2\31\127\128\255", "\0001", "\0a", "1\0002", "\r\n", "\226\130\172" }
for i, v in ipairs(vals) do
  T("q.s." .. i, function() return string.format("%q", v) end)
end
local nums = { 0, 1, -1, math.maxinteger, math.mininteger, 0.0, -0.0, 1.5, 0.1, 1e100, -1e-100, 1/0, -1/0, 2^53, 2^63, 1/3, 5e-324, 255.0 }
for i, v in ipairs(nums) do T("q.n." .. i, function() return string.format("%q", v) end) end
T("q.nan", function() return string.format("%q", 0/0) end)
T("q.true", function() return string.format("%q", true) end)
T("q.false", function() return string.format("%q", false) end)
T("q.nil", function() return string.format("%q", nil) end)
T("q.tbl", function() return string.format("%q", {}) end)
T("q.fn", function() return string.format("%q", print) end)
T("q.none", function() return string.format("%q") end)
T("q.width", function() return string.format("%10q", "x") end)
T("q.prec", function() return string.format("%.3q", "x") end)
T("q.flag", function() return string.format("%-q", "x") end)
T("q.roundtrip", function() local s = ""; for i = 0, 255 do s = s .. string.char(i) end; return load("return " .. string.format("%q", s))() == s end)
T("q.roundtripf", function() local ok = true; for _, v in ipairs(nums) do if load("return " .. string.format("%q", v))() ~= v then ok = false end end; return ok end)
T("q.mttostring", function() return string.format("%q", setmetatable({}, {__tostring = function() return "X" end})) end)
local svals = { "abc", "", "a\0b", 12, 1.5, -0.0, true, nil }
local sspecs = { "%s", "%5s|", "%-5s|", "%.2s", "%5.1s|", "%.0s", "%.10s", "%-10.3s|", "%099s" }
for i, sp in ipairs(sspecs) do
  for j = 1, 8 do T("fs." .. i .. "." .. j, function() return string.format(sp, svals[j]) end) end
end
T("fs.tbl", function() return string.format("%s", setmetatable({}, {__tostring = function() return "TT" end})) end)
T("fs.tblnum", function() return string.format("%s", setmetatable({}, {__tostring = function() return 1 end})) end)
T("fs.name", function() return (string.format("%s", setmetatable({}, {__name = "NM"})):gsub("0x%x+", "ADDR")) end)
T("fs.nulw", function() return string.format("%5s", "a\0b") end)
T("fs.nulp", function() return string.format("%.1s", "a\0b") end)
T("fs.nul", function() return string.format("%s", "a\0b") end)
T("fs.long", function() return #string.format("%s", string.rep("x", 1000)) end)
T("fs.longw", function() return #string.format("%5s", string.rep("x", 1000)) end)
T("fs.longp", function() return #string.format("%.5s", string.rep("x", 1000)) end)
T("fs.none", function() return string.format("%s") end)
T("fs.err", function() return string.format("%s", setmetatable({}, {__tostring = function() error("inner") end})) end)
T("fs.errtbl", function() return string.format("%s", setmetatable({}, {__tostring = function() return {} end})) end)
T("fs.many", function() return string.format("%s %s %s %s %s %s %s %s %s %s", 1, 2, 3, 4, 5, 6, 7, 8, 9, 10) end)
