-- numbers/strfmt_num.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- number formatting through string.format and tostring in concat
local vals = { 0, -0.0, 1, -1, 3.14159, 1e20, 1e-20, 255, -255, math.maxinteger, math.mininteger, 1/0, -1/0, 2^63, 0.5, 2.5, 1e15 }
local fmts = { "%d", "%5d", "%-5d|", "%05d", "%+d", "% d", "%x", "%X", "%#x", "%o", "%#o", "%c", "%i", "%u", "%f", "%.3f", "%10.2f", "%-10.2f|", "%+.1f", "%e", "%.0e", "%E", "%g", "%.3g", "%G", "%#g", "%a", "%A", "%.2a", "%.20f", "%.99f", "%i" }
for i, f in ipairs(fmts) do
  for j, v in ipairs(vals) do
    T("f." .. i .. "." .. j, function() return string.format(f, v) end)
  end
end
T("f.nan", function() return (string.format("%f %g %e %a", 0/0, 0/0, 0/0, 0/0):gsub("%-", "")) end)
T("f.nanraw", function() return string.format("%f %.1f %5.1f", 0/0, -(0/0), 0/0) end)
T("f.infw", function() return string.format("%10f|%-10g|%+f|%010f", 1/0, -1/0, 1/0, 1/0) end)
T("f.prec100", function() return string.format("%.100f", 1) end)
T("f.width100", function() return string.format("%100d", 1) end)
T("f.width99", function() return #string.format("%99d", 1) end)
