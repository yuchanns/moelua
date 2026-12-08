-- errors/toplevel_rc12.lua: cases that differ from C Lua 5.5.1 for RC12 (C frames for natives that call Lua, (C temporary), transfer info).
-- Split from toplevel.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- uncaught error output of standalone interpreter, exercised via nested load in a pcall-free tail
-- Only the very last statement raises; earlier cases test traceback text via debug.traceback.
local function tb(id, f) local ok, m = xpcall(f, debug.traceback); print("[" .. id .. "] " .. tostring(m):gsub("\n", " | ")) end
tb("tl.20", function() setmetatable({}, { __gc = true }); collectgarbage(); return tostring(setmetatable({}, { __tostring = error })) end)
print("[tl.final] about to raise uncaught table error")
error(setmetatable({}, { __tostring = function() return "custom toplevel object" end }))
