-- string/format_float.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "ff.27.4",
  },
}
local vals = { 0.0, -0.0, 1.0, -1.5, 0.1, 1/3, 1e300, 1e-300, 5e-324, 2^53, 1/0, -1/0, 123456789.125, 255, -7, 1e15, 1e16, 2^63, math.pi }
local specs = { "%f", "%.0f", "%.3f", "%10.2f|", "%-10.2f|", "%+f", "% f", "%#.0f", "%010.3f", "%e", "%.0e", "%E", "%#.0e", "%+.2e", "%g", "%G", "%.0g", "%#g", "%.20g", "%10g|", "%-+10.3g|", "%.14g", "%.17g", "%a", "%A", "%.3a", "%.0a", "%#a", "%20a|", "%+a" }
for i, sp in ipairs(specs) do
  for j, v in ipairs(vals) do
    T("ff." .. i .. "." .. j, function() return string.format(sp, v) end)
  end
end
T("ff.nan", function() local s = string.format("%f|%e|%g|%a", 0/0, 0/0, 0/0, 0/0); return (s:gsub("%-nan", "nan")) end)
T("ff.infw", function() return string.format("%8f|%-8g|%+g|%08f|% e", 1/0, -1/0, 1/0, 1/0, 1/0) end)
T("ff.str", function() return string.format("%f", "1.5") end)
T("ff.strhex", function() return string.format("%f", "0x10") end)
T("ff.int", function() return string.format("%.3f", 7) end)
T("ff.maxint", function() return string.format("%.0f", math.maxinteger) end)
T("ff.p99", function() return #string.format("%.99f", 1) end)
T("ff.p100", function() return string.format("%.100f", 1) end)
T("ff.w99", function() return #string.format("%99f", 1) end)
T("ff.w100", function() return string.format("%100f", 1) end)
T("ff.bigf", function() return #string.format("%f", 1e308) end)
T("ff.bigf2", function() return #string.format("%.99f", -1e308) end)
T("ff.bige", function() return string.format("%.99e", 1) end)
T("ff.amin", function() return string.format("%a", 2.2250738585072014e-308) end)
T("ff.asub", function() return string.format("%a|%A", 4.9e-324, 1e-310) end)
T("ff.aneg", function() return string.format("%a", -0.0) end)
T("ff.g_round", function() return string.format("%.3g|%.3g|%.3g", 0.0001235, 99950, 9.9996) end)
T("ff.f_round", function() return string.format("%.2f|%.2f|%.2f|%.0f|%.0f|%.0f", 2.675, 1.005, 0.125, 0.5, 1.5, 2.5) end)
T("ff.e_round", function() return string.format("%.2e|%.1e", 9.995, 0.05) end)
T("ff.tostring", function() return tostring(1e100) .. tostring(-1e-100) .. tostring(2^24) .. tostring(1e14) .. tostring(123456789012345678) end)
T("ff.tostring2", function() return tostring(3.14159265358979) .. "|" .. tostring(100.0) .. "|" .. tostring(-1e15) end)
