-- ioos/neighbours_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from neighbours.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "spec._5dxyz", "spec._Qabc", "spec._Ez_rest", "spec.__5", "spec.__d", "spec._0d", "spec.__a",
    "rf.ioread.z2", "rf.ioread.tbl", "rf.ioread.star", "rf.ioread.empty", "rf.fread.z",
    "rf.fread.z2", "rf.fread.tbl", "rf.lines.z2", "rf.lines.tbl", "rf.flines.tbl",
    "rf.lines.toomany", "rf.lines.limit", "an.seek.bad2", "an.vbuf.bad", "an.vbuf.bad2",
    "an.read.badfile", "nm.close",
  },
}
-- neighbouring cases around diffs found in the first io/os batch
local fn = "_io_nb_rc2.tmp"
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
T("rf.ioread.z2", function() io.input(fn); local ok, e = pcall(function() return io.read("l", "z") end); io.input(io.stdin); return ok, e end)
T("rf.ioread.tbl", function() io.input(fn); local ok, e = pcall(function() return io.read({}) end); io.input(io.stdin); return ok, e end)
T("rf.ioread.star", function() io.input(fn); local ok, e = pcall(function() return io.read("*z") end); io.input(io.stdin); return ok, e end)
T("rf.ioread.empty", function() io.input(fn); local ok, e = pcall(function() return io.read("") end); io.input(io.stdin); return ok, e end)
T("rf.fread.z", function() local f = io.open(fn); local ok, e = pcall(function() return f:read("z") end); f:close(); return ok, e end)
T("rf.fread.z2", function() local f = io.open(fn); local ok, e = pcall(function() return f:read("l", "z") end); f:close(); return ok, e end)
T("rf.fread.tbl", function() local f = io.open(fn); local ok, e = pcall(function() return f:read(1, {}) end); f:close(); return ok, e end)
T("rf.lines.z2", function() local it = io.lines(fn, "l", "z"); return it() end)
T("rf.lines.tbl", function() local it = io.lines(fn, {}); return it() end)
T("rf.flines.tbl", function() local f = io.open(fn); local it = f:lines({}); local ok, e = pcall(it); f:close(); return ok, e end)
T("rf.lines.toomany", function() local t = {}; for i = 1, 260 do t[i] = "l" end; local f = io.open(fn); local ok, e = pcall(function() return f:lines(table.unpack(t)) end); f:close(); return ok, e end)
T("rf.lines.limit", function() local t = {}; for i = 1, 251 do t[i] = "l" end; local ok, e = pcall(function() return io.lines(fn, table.unpack(t)) end); return ok, e end)
-- io.write argument numbering
-- setvbuf / seek arg numbering via method
T("an.seek.bad2", function() return io.stdout:seek("set", {}) end)
T("an.vbuf.bad", function() return io.stdout:setvbuf("x") end)
T("an.vbuf.bad2", function() return io.stdout:setvbuf("full", {}) end)
T("an.read.badfile", function() return io.stdout.read(1) end)
-- lines/read return counts at EOF
-- strerror composition per operation
-- name in error messages from os/io (hard-coded qualified names)
T("nm.close", function() return io.close({}) end)
os.remove(fn)
