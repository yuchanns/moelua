-- errors/toplevel.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- uncaught error output of standalone interpreter, exercised via nested load in a pcall-free tail
-- Only the very last statement raises; earlier cases test traceback text via debug.traceback.
local function tb(id, f) local ok, m = xpcall(f, debug.traceback); print("[" .. id .. "] " .. tostring(m):gsub("\n", " | ")) end
tb("tl.1", function() error("plain") end)
tb("tl.2", function() error(setmetatable({}, { __tostring = function() return "OBJ" end })) end)
tb("tl.3", function() local function a() error("deep") end; local function b() a() end; b() end)
tb("tl.4", function() local t = setmetatable({}, { __index = function() error("mm") end }); return t.x end)
tb("tl.5", function() string.rep() end)
tb("tl.6", function() table.sort({ 3, 2, 1 }, function(a, b) error("cmp") end) end)
tb("tl.7", function() local co = coroutine.wrap(function() error("inco") end); co() end)
tb("tl.8", function() load("error('ld')", "=chunkname")() end)
tb("tl.10", function() local function rec(n) if n == 0 then error("bottom") end; return rec(n - 1) end; rec(30) end)
tb("tl.11", function() pcall(error); error("after") end)
tb("tl.12", function() local t = {}; t.x.y = 1 end)
tb("tl.13", function() ("x"):bad() end)
tb("tl.14", function() error(nil) end)
tb("tl.15", function() error(12) end)
tb("tl.16", function() string.gsub("abc", "%w", function(c) error("in gsub " .. c) end) end)
tb("tl.17", function() local x <close> = setmetatable({}, { __close = function() error("tbc") end }) end)
print("[tl.final] about to raise uncaught table error")
error(setmetatable({}, { __tostring = function() return "custom toplevel object" end }))
