-- ioos/closed.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "cl.readnotfile", "cl.readnotfile2", "cl.readnotfile3", "cl.writenotfile",
  },
}
-- operations on closed files
local fn = "_io_closed.tmp"
local f = assert(io.open(fn, "w")); f:write("abc\n"); f:close()
local c = io.open(fn); c:close()
local ops = {
  { "read", function() return c:read() end }, { "write", function() return c:write("x") end },
  { "lines", function() return c:lines() end }, { "seek", function() return c:seek() end },
  { "flush", function() return c:flush() end }, { "setvbuf", function() return c:setvbuf("no") end },
  { "close", function() return c:close() end }, { "ioclose", function() return io.close(c) end },
  { "ioinput", function() return io.input(c) end }, { "iooutput", function() return io.output(c) end },
  { "iolines", function() return io.lines(fn, "x") end }, { "tostring", function() return tostring(c) end },
  { "type", function() return io.type(c) end }, { "readn", function() return c:read("n") end },
  { "gc", function() return getmetatable(c).__gc(c) end }, { "close2", function() return getmetatable(c).__close(c) end },
  { "index", function() return getmetatable(c).__index == getmetatable(c) end },
  { "name", function() return getmetatable(c).__name end },
  { "readraw", function() return getmetatable(c).__index.read(c) end },
  { "readnotfile", function() return getmetatable(c).__index.read({}) end },
  { "readnotfile2", function() return getmetatable(c).__index.read(1) end },
  { "readnotfile3", function() return getmetatable(c).__index.close("x") end },
  { "writenotfile", function() return getmetatable(c).__index.write(io) end },
}
for _, o in ipairs(ops) do T("cl." .. o[1], o[2]) end
T("cl.closestd", function() return io.stdout:close() == nil end)
T("cl.closestderr", function() local a, b = io.stderr:close(); return a, b end)
T("cl.closenone", function() local old = io.output(); io.output(fn); local r = io.close(); io.output(io.stdout); return r end)
T("cl.closedout", function() local g = io.open(fn, "w"); io.output(g); g:close(); local ok, e = pcall(io.write, "x"); io.output(io.stdout); return ok, e end)
T("cl.closedin", function() local g = io.open(fn, "r"); io.input(g); g:close(); local ok, e = pcall(io.read); io.input(io.stdin); return ok, e end)
T("cl.lineiterclosed", function() local g = io.open(fn); local it = g:lines(); g:close(); return it() end)
T("cl.iolinesclosedafter", function() local it = io.lines(fn); local a = it(); local b = it(); local ok, e = pcall(it); return a, b, ok, e end)
os.remove(fn)
