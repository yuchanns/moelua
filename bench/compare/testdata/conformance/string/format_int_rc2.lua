-- string/format_int_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from format_int.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "fi.strbad",
  },
}
local vals = { 0, 1, -1, 42, -42, 255, math.maxinteger, math.mininteger, 3.0, -0.0, 2^53 }
local specs = { "%d", "%i", "%5d", "%-5d|", "%05d", "%+d", "% d", "%.3d", "%8.3d", "%-+8.3d|", "%x", "%X", "%#x", "%#X", "%08x", "%o", "%#o", "%c", "%u", "%.0d", "%+.0d", "%#.3o", "%99d", "%-99d|" }
for i, sp in ipairs(specs) do
  for j, v in ipairs(vals) do
    T("fi." .. i .. "." .. j, function() return string.format(sp, v) end)
  end
end
T("fi.strbad", function() return string.format("%d", "x") end)
