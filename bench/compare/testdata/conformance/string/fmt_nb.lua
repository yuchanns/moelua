-- string/fmt_nb.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "fa.1.1", "fa.2.2", "fa.2.7", "fa.2.8", "fa.6.1", "fa.7.1", "fa.8.2", "fa.8.7", "fa.8.8",
    "fnan.1", "fnann.1", "fnan.2", "fnann.2", "fnan.3", "fnann.3", "fnan.4", "fnann.4", "fnan.5",
    "fnann.5", "fnan.6", "fnann.6", "fnan.8", "fnann.8", "fnan.9", "fnann.9", "gn.pack.1",
    "gn.size.1", "gn.unpack.1", "gn.pack.2", "gn.size.2", "gn.unpack.2", "gn.pack.3", "gn.size.3",
    "gn.unpack.3", "gn.pack.4", "gn.size.4", "gn.unpack.4", "gn.pack.5", "gn.size.5",
    "gn.unpack.5", "gn.pack.6", "gn.size.6", "gn.unpack.6", "gn.size.7", "gn.pack.8", "gn.size.8",
    "gn.unpack.8", "gn.pack.9", "gn.size.9", "gn.unpack.9", "gn.pack.10", "gn.size.10",
    "gn.unpack.10", "gn.size.11", "gn.pack.13", "gn.size.13", "gn.unpack.13",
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
T("fnan.tostring", function() return tostring(0/0), tostring(-(0/0)), 0/0 .. "" end)
T("fnan.q", function() return string.format("%q", 0/0) end)
T("fbad.1", function() return string.format("%5", 1) end)
T("fbad.2", function() return string.format("%-", 1) end)
T("fbad.3", function() return string.format("%5.", 1) end)
T("fbad.4", function() return string.format("%123456d", 1) end)
T("fbad.5", function() return string.format("%1234", 1) end)
T("fbad.6", function() return string.format("%.1234d", 1) end)
T("fbad.7", function() return string.format("%99.99f", 1) end)
T("fbad.8", function() return string.format("%-+ #0-+ #0-+ #0d", 1) end)
T("fbad.9", function() return string.format("%\255", 1) end)
T("fbad.10", function() return string.format("%é", 1) end)
T("fbad.11", function() return string.format("%_", 1) end)
T("fbad.12", function() return string.format("%Q", 1) end)
T("fbad.13", function() return string.format("%z", 1) end)
T("fbad.14", function() return string.format("%ll", 1) end)
local gn = { "i9999999999999999999", "i99999999999999999999", "i999999999999999999", "i18446744073709551617", "i4294967297", "i2147483648", "i100", "!9999999999999999999", "!99999999999999999999b", "s9999999999999999999", "i0017", "i016", "Xi9999999999999999999" }
for i, f in ipairs(gn) do
  T("gn.pack." .. i, function() return string.pack(f, 1) end)
  T("gn.size." .. i, function() return string.packsize(f) end)
  T("gn.unpack." .. i, function() return string.unpack(f, string.rep("\0", 32)) end)
end
