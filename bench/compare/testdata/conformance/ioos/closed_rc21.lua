-- ioos/closed_rc21.lua: cases that differ from C Lua 5.5.1 for RC21 (os/io library details).
-- Split from closed.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "cl.closedin2",
  },
}
-- operations on closed files
local fn = "_io_closed_rc21.tmp"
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
T("cl.closedin2", function() local g = io.open(fn, "r"); io.input(g); g:close(); local ok, e = pcall(io.lines); io.input(io.stdin); return ok, e end)
os.remove(fn)
