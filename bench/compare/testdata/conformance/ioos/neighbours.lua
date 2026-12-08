-- ioos/neighbours.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "ty.1899", "ty.1800", "ty.1000", "ty.100", "ty.1", "ty.0", "ty.-1", "ty.-1000",
    "ty.-2147481748.0", "spec._5dxyz", "spec._Qabc", "spec._Ez_rest", "spec.__5", "spec.__d",
    "spec._0d", "spec.__a",
  },
}
-- neighbouring cases around diffs found in the first io/os batch
local fn = "_io_nb.tmp"
local function mk(c) local f = io.open(fn, "wb"); f:write(c); f:close() end
-- os.time year boundaries (mktime range)
for _, y in ipairs { 1970, 1969, 1901, 1900, 1899, 1800, 1000, 100, 1, 0, -1, -1000, 9999, 10000, 100000, 2^31 - 1, 2^31 - 1900, 2^31 - 1899, -2^31 + 1900, -2^31 + 1899 } do
  T("ty." .. y, function() local ok, r = pcall(os.time, { year = y, month = 1, day = 1, hour = 12 }); if not ok then return r end; return os.date("!%Y-%m-%d", r) end)
end
T("ty.month.over", function() return os.time { year = 2^31 - 1900 - 1, month = 25, day = 1 } ~= nil end)
-- %z/%Z under ! and local
T("tz.u.Z", function() return os.date("!%Z", 0) end)
T("tz.u.Z2", function() return os.date("!%Z", 1700000000) end)
T("tz.l.z", function() return os.date("%z", 0) end)
T("tz.l.Z", function() return os.date("%Z", 0) end)
T("tz.u.c", function() return os.date("!%c", 0) end)
T("tz.u.s", function() return os.date("!%s", 0) end)
T("tz.l.s", function() return os.date("%s", 0) end)
T("tz.u.tbl", function() local d = os.date("!*t", 0); return d.isdst end)
T("tz.l.tbl", function() local d = os.date("*t", 0); return d.isdst, d.hour end)
-- invalid conversion specifier with trailing text
for _, s in ipairs { "%5dxyz", "%Qabc", "%E", "%Ez rest", "%Oq", "x%", "%-5", "%.d", "%0d", "%^a", "%_d", "%Ecz", "%#" } do
  T("spec." .. s:gsub("[^%w]", "_"), function() return os.date("!" .. s, 0) end)
end
-- io.read bad formats via io.read / io.lines / file:read
mk("abc\n")
T("rf.lines.z", function() return io.lines(fn, "z") end)
T("rf.flines.z", function() local f = io.open(fn); local ok, e = pcall(f.lines, f, "z"); f:close(); return ok, e end)
T("rf.lines.limit2", function() local t = {}; for i = 1, 250 do t[i] = "l" end; local ok = pcall(function() return io.lines(fn, table.unpack(t)) end); return ok end)
-- io.write argument numbering
T("wn.f1", function() local f = io.open(fn, "w"); local ok, e = pcall(function() return f:write({}) end); f:close(); return ok, e end)
T("wn.f2", function() local f = io.open(fn, "w"); local ok, e = pcall(function() return f:write("", true) end); f:close(); return ok, e end)
T("wn.stdout", function() return io.stdout:write("", {}) end)
T("wn.field", function() local f = io.open(fn, "w"); local ok, e = pcall(function() return f.write(f, "", {}) end); f:close(); return ok, e end)
-- setvbuf / seek arg numbering via method
T("an.seek.bad", function() return io.stdout:seek("x") end)
T("an.vbuf.zero", function() return io.stdout:setvbuf("full", 0) end)
T("an.lines.method", function() return io.stdout:lines({}) ~= nil end)
-- lines/read return counts at EOF
T("eof.lines.n3", function() mk("a"); local it = io.lines(fn, "l", "l"); return select("#", it()) end)
T("eof.lines.n4", function() mk("5"); local f = io.open(fn); local it = f:lines("n", "n"); local r = table.pack(it()); f:close(); return r.n, r[1], r[2] end)
T("eof.read.n", function() mk(""); local f = io.open(fn); local n = select("#", f:read("l")); f:close(); return n end)
T("eof.read.n2", function() mk(""); local f = io.open(fn); local n = select("#", f:read("l", "l")); f:close(); return n end)
T("eof.read.n3", function() mk("a"); local f = io.open(fn); local r = table.pack(f:read("l", "l", "l")); f:close(); return r.n, r[1], r[2], r[3] end)
T("eof.read.a", function() mk(""); local f = io.open(fn); local r = table.pack(f:read("a", "a")); f:close(); return r.n, r[1], r[2] end)
-- strerror composition per operation
-- name in error messages from os/io (hard-coded qualified names)
T("nm.getenv", function() return os.getenv() end)
T("nm.date", function() return os.date({}) end)
T("nm.time", function() return os.time({ year = {} }) end)
T("nm.tmpname", function() return type(os.tmpname()) end)
T("nm.remove", function() return os.remove() end)
T("nm.rename", function() return os.rename(1) end)
T("nm.setlocale", function() return os.setlocale({}) end)
T("nm.clock", function() return math.type(os.clock(1)) end)
T("nm.open", function() return io.open() end)
T("nm.open2", function() return io.open("x", {}) end)
T("nm.popen", function() return io.popen() end)
T("nm.popen2", function() return io.popen({}) end)
T("nm.input", function() return io.input({}) end)
T("nm.output", function() return io.output(true) end)
T("nm.lines", function() return io.lines({}) end)
os.remove(fn)
