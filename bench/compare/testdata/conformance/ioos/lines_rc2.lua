-- ioos/lines_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from lines.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "ln.badfmt2", "ln.toomany",
  },
}
-- lines with formats
local fn = "_io_lines_rc2.tmp"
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
T("ln.badfmt2", function() mk("x"); local it = io.lines(fn, {}); return it() end)
T("ln.toomany", function() mk("x"); local t = {}; for i = 1, 300 do t[i] = "l" end; return io.lines(fn, table.unpack(t)) end)
os.remove(fn)
