-- ioos/writefile.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- io.write and file:write variants, return values
local fn = "_io_write.tmp"
T("w.ret", function() local f = io.open(fn, "w"); local r = f:write("a", 1, 2.5, -0.0); local same = r == f; f:close(); return same end)
T("w.content", function() local f = io.open(fn, "rb"); local s = f:read("a"); f:close(); return s end)
T("w.ints", function() local f = io.open(fn, "w"); f:write(math.maxinteger, " ", math.mininteger, " ", 1e100, " ", 2^63, " ", 1/0, " ", 0.1); f:close(); f = io.open(fn); local s = f:read("a"); f:close(); return s end)
T("w.bad3", function() local f = io.open(fn, "w"); local ok, e = pcall(function() return f:write(true) end); f:close(); return ok, e end)
T("w.bad4", function() local f = io.open(fn, "w"); local ok, e = pcall(function() return f:write(1, 2, print) end); f:close(); return ok, e end)
T("w.readwrite", function() local f = io.open(fn, "w+"); f:write("hello"); f:seek("set"); local s = f:read("a"); f:close(); return s end)
T("w.append", function() local f = io.open(fn, "a"); f:write("X"); f:close(); f = io.open(fn); local s = f:read("a"); f:close(); return s end)
T("w.appendplus", function() local f = io.open(fn, "a+"); f:write("Y"); f:seek("set"); local s = f:read("a"); f:close(); return s end)
T("w.rplus", function() local f = io.open(fn, "r+"); f:write("Z"); f:seek("set"); local s = f:read("a"); f:close(); return s end)
T("w.openbadname", function() return io.open({}) end)
T("w.iowrite", function() local r = io.write(""); return r == io.stdout end)
T("w.iotype", function() local f = io.open(fn); local a = io.type(f); f:close(); return a, io.type(f), io.type(io.stdout), io.type(42), io.type(nil) end)
T("w.tostring", function() local f = io.open(fn); local a = tostring(f):match("^file %(0x") ~= nil or tostring(f):match("^file %(") ~= nil; f:close(); return a, tostring(f) end)
T("w.flush", function() local f = io.open(fn, "w"); local r = f:flush(); local same = r == f; f:close(); return same end)
T("w.ioflush", function() return io.flush() == io.stdout end)
os.remove(fn)
