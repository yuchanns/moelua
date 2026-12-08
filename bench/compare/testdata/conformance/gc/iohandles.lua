-- gc/iohandles.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- io file handles finalised by the collector, __gc/__close on files, tostring of closed file
local fn = "gc_io_tmp.txt"
T("io.gcflush", function()
  do local f = io.open(fn, "w"); f:write("flushed by gc") end
  collectgarbage(); collectgarbage()
  local f = io.open(fn); local s = f:read("a"); f:close(); return s
end)
T("io.closeattr", function()
  do local f <close> = io.open(fn, "w"); f:write("closed by close") end
  local f = io.open(fn); local s = f:read("a"); f:close(); return s
end)
T("io.closed.tostring", function() local f = io.open(fn); f:close(); return tostring(f) end)
T("io.closed.type", function() local f = io.open(fn); f:close(); return io.type(f) end)
T("io.gc.manual", function() local f = io.open(fn); local mt = getmetatable(f); mt.__gc(f); return io.type(f) end)
T("io.gc.manual.twice", function() local f = io.open(fn); local mt = getmetatable(f); mt.__gc(f); mt.__gc(f); return io.type(f) end)
T("io.close.manual", function() local f = io.open(fn); local mt = getmetatable(f); return mt.__close(f), io.type(f) end)
T("io.mt.keys", function() local mt = getmetatable(io.stdout); local k = {} for n in pairs(mt) do k[#k+1] = n end; table.sort(k); return table.concat(k, ",") end)
T("io.mt.index.keys", function() local mt = getmetatable(io.stdout); local k = {} for n in pairs(mt.__index) do k[#k+1] = n end; table.sort(k); return table.concat(k, ",") end)
T("io.mt.name", function() return getmetatable(io.stdout).__name end)
T("io.weak.handle", function()
  local w = setmetatable({}, { __mode = "k" })
  do local f = io.open(fn); w[f] = true end
  collectgarbage(); collectgarbage(); return next(w) == nil
end)
T("io.lines.gc", function()
  local f = io.open(fn, "w"); f:write("a\nb\n"); f:close()
  local it = io.lines(fn); local first = it(); it = nil; collectgarbage(); return first
end)
os.remove(fn)
