-- ioos/lines.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "ln.io.1.1", "ln.f.1.1", "ln.io.1.2", "ln.f.1.2", "ln.io.1.3", "ln.f.1.3", "ln.io.1.4",
    "ln.f.1.4", "ln.io.1.5", "ln.f.1.5", "ln.io.1.6", "ln.f.1.6", "ln.io.1.7", "ln.f.1.7",
    "ln.io.1.9", "ln.f.1.9", "ln.io.2.1", "ln.f.2.1", "ln.io.2.2", "ln.f.2.2", "ln.io.2.3",
    "ln.f.2.3", "ln.io.2.4", "ln.f.2.4", "ln.io.2.5", "ln.f.2.5", "ln.io.2.6", "ln.f.2.6",
    "ln.io.2.7", "ln.f.2.7", "ln.io.2.9", "ln.f.2.9", "ln.io.3.1", "ln.f.3.1", "ln.io.3.2",
    "ln.f.3.2", "ln.io.3.3", "ln.f.3.3", "ln.io.3.4", "ln.f.3.4", "ln.io.3.5", "ln.f.3.5",
    "ln.io.3.6", "ln.f.3.6", "ln.io.3.7", "ln.f.3.7", "ln.io.3.9", "ln.f.3.9", "ln.io.3.10",
    "ln.f.3.10", "ln.io.4.1", "ln.f.4.1", "ln.io.4.2", "ln.f.4.2", "ln.io.4.3", "ln.f.4.3",
    "ln.io.4.4", "ln.f.4.4", "ln.io.4.5", "ln.f.4.5", "ln.io.4.6", "ln.f.4.6", "ln.io.4.7",
    "ln.f.4.7", "ln.io.4.9", "ln.f.4.9", "ln.io.5.1", "ln.f.5.1", "ln.io.5.2", "ln.f.5.2",
    "ln.io.5.3", "ln.f.5.3", "ln.io.5.4", "ln.f.5.4", "ln.io.5.5", "ln.f.5.5", "ln.io.5.6",
    "ln.f.5.6", "ln.io.5.7", "ln.f.5.7", "ln.io.5.9", "ln.f.5.9", "ln.io.6.1", "ln.f.6.1",
    "ln.io.6.2", "ln.f.6.2", "ln.io.6.3", "ln.f.6.3", "ln.io.6.4", "ln.f.6.4", "ln.io.6.5",
    "ln.f.6.5", "ln.io.6.6", "ln.f.6.6", "ln.io.6.7", "ln.f.6.7", "ln.io.6.9", "ln.f.6.9",
    "ln.io.7.1", "ln.f.7.1", "ln.io.7.2", "ln.f.7.2", "ln.io.7.3", "ln.f.7.3", "ln.io.7.4",
    "ln.f.7.4", "ln.io.7.5", "ln.f.7.5", "ln.io.7.6", "ln.f.7.6", "ln.io.7.7", "ln.f.7.7",
    "ln.io.7.9", "ln.f.7.9", "ln.io.8.1", "ln.f.8.1", "ln.io.8.2", "ln.f.8.2", "ln.io.8.3",
    "ln.f.8.3", "ln.io.8.4", "ln.f.8.4", "ln.io.8.5", "ln.f.8.5", "ln.io.8.6", "ln.f.8.6",
    "ln.io.8.7", "ln.f.8.7", "ln.io.8.9", "ln.f.8.9",
  },
}
-- lines with formats
local fn = "_io_lines.tmp"
local function mk(c) local f = io.open(fn, "wb"); f:write(c); f:close() end
local function collect(it, max)
  local o = {}
  for i = 1, max or 20 do
    local r = table.pack(it())
    if r[1] == nil then o[#o + 1] = "END(" .. r.n .. ")"; break end
    local p = {}
    for k = 1, r.n do p[k] = type(r[k]) == "string" and ("%q"):format(r[k]) or tostring(r[k]) end
    o[#o + 1] = table.concat(p, ",")
  end
  return table.concat(o, " ")
end
local contents = { "a\nb\nc", "a\nb\n", "", "\n", "1 2\n3 4\n", "x\r\ny\r\n", "12345678", "a\0b\nc" }
local fmts = { {}, { "l" }, { "L" }, { "n" }, { "n", "n" }, { 1 }, { 3 }, { "a" }, { "l", "n" }, { 0 } }
for i, c in ipairs(contents) do
  for j, fm in ipairs(fmts) do
    T("ln.io." .. i .. "." .. j, function() mk(c); return collect(io.lines(fn, table.unpack(fm))) end)
    T("ln.f." .. i .. "." .. j, function() mk(c); local f = io.open(fn); local r = collect(f:lines(table.unpack(fm))); f:close(); return r end)
  end
end
T("ln.badfmt", function() mk("x"); return io.lines(fn, "x") end)
T("ln.manyok", function() mk("x"); local t = {}; for i = 1, 250 do t[i] = "l" end; local it = io.lines(fn, table.unpack(t)); return select("#", it()) end)
T("ln.retcount", function() mk("x"); return select("#", io.lines(fn)) end)
T("ln.retcount2", function() mk("a\nb"); local a, b, c, d = io.lines(fn); return type(a), type(b), type(c), io.type(d) end)
T("ln.forclose", function() mk("a\nb\nc"); local f; for l in io.lines(fn) do if l == "b" then break end end; return true end)
T("ln.afterend", function() mk("a"); local it = io.lines(fn); it(); it(); local ok, e = pcall(it); return ok, e end)
T("ln.fafterend", function() mk("a"); local f = io.open(fn); local it = f:lines(); it(); local r = it(); local r2 = it(); f:close(); return r, r2 end)
T("ln.noarg", function() return io.lines(nil) ~= nil end)
os.remove(fn)
