-- ioos/neighbours_rc8.lua: cases that differ from C Lua 5.5.1 for RC8 (OS/file error formatting (luaL_fileresult, POSIX ENOENT/EBADF/ENOTDIR/EISDIR/EINVAL and loadfile cannot read)).
-- Split from neighbours.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "se.read.dir", "se.read.dir.n", "se.read.dir.a", "se.lines.dir", "se.write.ro", "se.flush.ro",
    "se.read.wo", "se.read.wo.a", "se.seek.neg", "se.rename.dst", "se.rename.src",
    "se.open.missing", "se.open.missing.w", "se.input.missing", "se.output.dir",
    "se.lines.missing", "se.dofile.missing", "se.loadfile.missing", "se.require.dir",
  },
}
-- neighbouring cases around diffs found in the first io/os batch
local fn = "_io_nb_rc8.tmp"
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
-- strerror composition per operation
T("se.read.dir", function() local f = io.open("."); local r = table.pack(f:read(1)); f:close(); return table.unpack(r, 1, r.n) end)
T("se.read.dir.n", function() local f = io.open("."); local r = table.pack(f:read("n")); f:close(); return table.unpack(r, 1, r.n) end)
T("se.read.dir.a", function() local f = io.open("."); local r = table.pack(f:read("a")); f:close(); return table.unpack(r, 1, r.n) end)
T("se.lines.dir", function() local ok, e = pcall(function() for l in io.lines(".") do end end); return ok, e end)
T("se.write.ro", function() mk("x"); local f = io.open(fn, "r"); local a, b, c = f:write("y"); f:close(); return a, b, c end)
T("se.flush.ro", function() mk("x"); local f = io.open(fn, "r"); local a, b, c = f:write("y"); local d, e, g = f:flush(); f:close(); return a, b, c, d, e, g end)
T("se.read.wo", function() local f = io.open(fn, "w"); local a, b, c = f:read("l"); f:close(); return a, b, c end)
T("se.read.wo.a", function() local f = io.open(fn, "w"); local a, b, c = f:read("a"); f:close(); return a, b, c end)
T("se.seek.neg", function() local f = io.open(fn, "w"); local a, b, c = f:seek("cur", -5); f:close(); return a, b, c end)
T("se.rename.dst", function() mk("x"); local a, b, c = os.rename(fn, "_nodir/zz"); return a, b, c end)
T("se.rename.src", function() return os.rename("_nosrc", fn) end)
T("se.open.missing", function() return io.open("_missing_x") end)
T("se.open.missing.w", function() return io.open("_missing_dir/x", "w") end)
T("se.input.missing", function() return io.input("_missing_x") end)
T("se.output.dir", function() return io.output(".") end)
T("se.lines.missing", function() return io.lines("_missing_x") end)
T("se.dofile.missing", function() return dofile("_missing_x.lua") end)
T("se.loadfile.missing", function() return loadfile("_missing_x.lua") end)
T("se.require.dir", function() return loadfile("/") end)
-- name in error messages from os/io (hard-coded qualified names)
os.remove(fn)
