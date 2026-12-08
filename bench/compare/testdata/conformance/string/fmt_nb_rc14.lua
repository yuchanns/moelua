-- string/fmt_nb_rc14.lua: cases that differ from C Lua 5.5.1 for RC14 (string.format/pack details).
-- Split from fmt_nb.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "fnul.1", "fnul.2", "fnul.3", "fnul.4", "gn.pack.1", "gn.unpack.1", "gn.pack.2", "gn.unpack.2",
    "gn.pack.3", "gn.unpack.3", "gn.pack.4", "gn.unpack.4", "gn.pack.5", "gn.unpack.5",
    "gn.pack.6", "gn.unpack.6", "gn.pack.8", "gn.unpack.8", "gn.pack.9", "gn.unpack.9",
    "gn.pack.10", "gn.unpack.10", "gn.pack.13", "gn.unpack.13",
  },
}
-- format conversions near the diffs (%a rounding, flags on nan, NUL in spec, getnum digit overflow)
local av = { 1.5, 1.96875, 2.5, 1.03125, 1.0625, 0.75, 3.0, 1.09375, 1 + 2^-52, 1 - 2^-53, 2^1023 * 1.999, 4.9e-324 }
for i, v in ipairs(av) do
  for j, sp in ipairs({ "%.0a", "%.1a", "%.2a", "%.13a", "%.14a", "%a", "%-12.1a|", "%012.1a" }) do
    T("fa." .. i .. "." .. j, function() return string.format(sp, v) end)
  end
end
local nanfl = { "%+f", "% f", "%+e", "% g", "%+a", "%+.3g", "%08f", "%-+8f|", "%+5.1f" }
for i, sp in ipairs(nanfl) do
  T("fnan." .. i, function() return string.format(sp, 0/0) end)
  T("fnann." .. i, function() return string.format(sp, -(0/0)) end)
  T("finf." .. i, function() return string.format(sp, 1/0) end)
  T("fninf." .. i, function() return string.format(sp, -1/0) end)
end
T("fnul.1", function() return string.format("%\0", 1) end)
T("fnul.2", function() return string.format("%5\0d", 1) end)
T("fnul.3", function() return string.format("%-\0", 1) end)
T("fnul.4", function() return string.format("%.\0", 1) end)
local gn = { "i9999999999999999999", "i99999999999999999999", "i999999999999999999", "i18446744073709551617", "i4294967297", "i2147483648", "i100", "!9999999999999999999", "!99999999999999999999b", "s9999999999999999999", "i0017", "i016", "Xi9999999999999999999" }
for i, f in ipairs(gn) do
  T("gn.pack." .. i, function() return string.pack(f, 1) end)
  T("gn.size." .. i, function() return string.packsize(f) end)
  T("gn.unpack." .. i, function() return string.unpack(f, string.rep("\0", 32)) end)
end
