-- errors/toplevel4.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- uncaught error from a to-be-closed variable whose __close also errors
print("[tl4.start] raising")
local x <close> = setmetatable({}, { __close = function(_, e) print("[tl4.close] " .. tostring(e)); error("close err") end })
error("body err")
