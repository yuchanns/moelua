-- ioos/neighbours_rc1.lua: cases that differ from C Lua 5.5.1 for RC1 (argument error function name: call-site name, method self shift, "bad extra argument", pushglobalfuncname).
-- Split from neighbours.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "wn.1", "wn.2", "wn.3", "nm.difftime", "nm.execute", "nm.exit",
  },
}
-- neighbouring cases around diffs found in the first io/os batch
local fn = "_io_nb_rc1.tmp"
local function mk(c) local f = io.open(fn, "wb"); f:write(c); f:close() end
-- os.time year boundaries (mktime range)
for _, y in ipairs { 1970, 1969, 1901, 1900, 1899, 1800, 1000, 100, 1, 0, -1, -1000, 9999, 10000, 100000, 2^31 - 1, 2^31 - 1900, 2^31 - 1899, -2^31 + 1900, -2^31 + 1899 } do
  T("ty." .. y, function() local ok, r = pcall(os.time, { year = y, month = 1, day = 1, hour = 12 }); if not ok then return r end; return os.date("!%Y-%m-%d", r) end)
end
-- %z/%Z under ! and local
-- invalid conversion specifier with trailing text
for _, s in ipairs { "%5dxyz", "%Qabc", "%E", "%Ez rest", "%Oq", "x%", "%-5", "%.d", "%0d", "%^a", "%_d", "%Ecz", "%#" } do
  T("spec." .. s:gsub("[^%w]", "_"), function() return os.date("!" .. s, 0) end)
end
-- io.read bad formats via io.read / io.lines / file:read
mk("abc\n")
-- io.write argument numbering
T("wn.1", function() return io.write({}) end)
T("wn.2", function() return io.write("", {}) end)
T("wn.3", function() return io.write("", "", nil) end)
-- setvbuf / seek arg numbering via method
-- lines/read return counts at EOF
-- strerror composition per operation
-- name in error messages from os/io (hard-coded qualified names)
T("nm.difftime", function() return os.difftime() end)
T("nm.execute", function() return os.execute({}) end)
T("nm.exit", function() return os.exit({}) end)
os.remove(fn)
