-- errors/toplevel2.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- uncaught non-string error with no __tostring at top level
print("[tl2.start] raising")
local function lvl3() error({ code = 1 }) end
lvl3()
