-- errors/toplevel_multi.lua: cases that differ from C Lua 5.5.1 for MULTI (multiple interacting Lua 5.5 conformance root causes).
-- Split from toplevel.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- uncaught error output of standalone interpreter, exercised via nested load in a pcall-free tail
-- Only the very last statement raises; earlier cases test traceback text via debug.traceback.
local function tb(id, f) local ok, m = xpcall(f, debug.traceback); print("[" .. id .. "] " .. tostring(m):gsub("\n", " | ")) end
tb("tl.18", function() for k in pairs(nil) do end end)
print("[tl.final] about to raise uncaught table error")
error(setmetatable({}, { __tostring = function() return "custom toplevel object" end }))
