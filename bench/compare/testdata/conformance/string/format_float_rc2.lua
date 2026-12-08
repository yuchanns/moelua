-- string/format_float_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from format_float.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "ff.strbad",
  },
}
local vals = { 0.0, -0.0, 1.0, -1.5, 0.1, 1/3, 1e300, 1e-300, 5e-324, 2^53, 1/0, -1/0, 123456789.125, 255, -7, 1e15, 1e16, 2^63, math.pi }
local specs = { "%f", "%.0f", "%.3f", "%10.2f|", "%-10.2f|", "%+f", "% f", "%#.0f", "%010.3f", "%e", "%.0e", "%E", "%#.0e", "%+.2e", "%g", "%G", "%.0g", "%#g", "%.20g", "%10g|", "%-+10.3g|", "%.14g", "%.17g", "%a", "%A", "%.3a", "%.0a", "%#a", "%20a|", "%+a" }
for i, sp in ipairs(specs) do
  for j, v in ipairs(vals) do
    T("ff." .. i .. "." .. j, function() return string.format(sp, v) end)
  end
end
T("ff.strbad", function() return string.format("%f", "z") end)
