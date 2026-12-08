-- errors/toplevel_rc11.lua: cases that differ from C Lua 5.5.1 for RC11 (traceback function naming and level skipping).
-- Split from toplevel.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- uncaught error output of standalone interpreter, exercised via nested load in a pcall-free tail
-- Only the very last statement raises; earlier cases test traceback text via debug.traceback.
local function tb(id, f) local ok, m = xpcall(f, debug.traceback); print("[" .. id .. "] " .. tostring(m):gsub("\n", " | ")) end
tb("tl.9", function() local function rec(n) if n == 0 then error("bottom") end; rec(n - 1) end; rec(30) end)
tb("tl.19", function() local f = load("local a = ...; return a.b", "@virtual.lua"); f() end)
print("[tl.final] about to raise uncaught table error")
error(setmetatable({}, { __tostring = function() return "custom toplevel object" end }))
