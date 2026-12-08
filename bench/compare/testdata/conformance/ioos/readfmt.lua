-- ioos/readfmt.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- io.read formats on a temp file
local fn = "_io_readfmt.tmp"
local function mk(content) local f = assert(io.open(fn, "wb")); f:write(content); f:close() end
local function rd(content, ...)
  mk(content)
  local f = assert(io.open(fn, "rb"))
  local r = table.pack(pcall(f.read, f, ...))
  local rest = f:read("a")
  f:close()
  return table.unpack(r, 1, r.n), "|rest", rest
end
local contents = { "", "abc", "abc\n", "abc\ndef", "abc\r\ndef\n", "\n\n", "12 34", "  0x1F  ", "1e5x", "-.5\n", "nan", "inf", "0x", "1.5e+", "+12", "- 1", "123456789012345678901234567890", "0x7fffffffffffffffff", "1e400", "..5", "5..", "\t\n 42", "0x1p4", "abc def", ("x"):rep(300) .. "\n", "1 2 3\n4 5", "\0a\0\n", "  -  " }
local fmts = { { "n" }, { "l" }, { "L" }, { "a" }, { 0 }, { 1 }, { 2 }, { 100 }, { "n", "n" }, { "l", "l" }, { "*n" }, { "*l" }, { "*a" }, { "L", "n" }, { 3, "l" }, { "n", "l" } }
for i, c in ipairs(contents) do
  for j, f in ipairs(fmts) do
    T("rd." .. i .. "." .. j, rd, c, table.unpack(f))
  end
end
T("rd.badfmt", rd, "x", "x")
T("rd.badfmt2", rd, "x", "*x")
T("rd.badfmt3", rd, "x", {})
T("rd.badfmt4", rd, "x", 1.5)
T("rd.neg", rd, "x", -1)
T("rd.nofmt", rd, "abc\ndef")
T("rd.empty.n.after", function() mk("5"); local f = io.open(fn); local a, b, c = f:read("n", "n", "l"); f:close(); return a, b, c end)
T("rd.manyfmt", function() mk("1 2 3 4 5 6"); local f = io.open(fn); local r = { f:read("n", "n", "n", "n", "n", "n", "n") }; f:close(); return #r, r[1], r[6] end)
T("rd.longnum", function() mk(("1"):rep(250)); local f = io.open(fn); local a = f:read("n"); local b = f:read("a"); f:close(); return a, #b end)
T("rd.longnum2", function() mk(("1"):rep(199)); local f = io.open(fn); local a = f:read("n"); f:close(); return a end)
T("rd.longnum3", function() mk(("1"):rep(201)); local f = io.open(fn); local a = f:read("n"); local b = f:read("a"); f:close(); return a, #b end)
T("rd.hexfloat", function() mk("0x1.8p1 0xA"); local f = io.open(fn); local a, b = f:read("n", "n"); f:close(); return a, b end)
T("rd.zeroeof", function() mk(""); local f = io.open(fn); local a = f:read(0); f:close(); return a end)
os.remove(fn)
