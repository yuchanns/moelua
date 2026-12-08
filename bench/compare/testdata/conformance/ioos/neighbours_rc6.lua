-- ioos/neighbours_rc6.lua: cases that differ from C Lua 5.5.1 for RC6 (lines iterator at EOF).
-- Split from neighbours.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "eof.lines.n", "eof.lines.n2",
  },
}
-- neighbouring cases around diffs found in the first io/os batch
local fn = "_io_nb_rc6.tmp"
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
-- setvbuf / seek arg numbering via method
-- lines/read return counts at EOF
T("eof.lines.n", function() mk("a"); local f = io.open(fn); local it = f:lines(); it(); local n = select("#", it()); f:close(); return n end)
T("eof.lines.n2", function() mk(""); local it = io.lines(fn, "l", "l"); return select("#", it()) end)
-- strerror composition per operation
-- name in error messages from os/io (hard-coded qualified names)
os.remove(fn)
