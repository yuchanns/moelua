-- debug/hookerr_toplevel.lua: cases that differ from C Lua 5.5.1 for RC19 (message handler re-entry and hook errors).
local T, P, S, SL = dofile("prelude.lua"){}
-- an error raised by a still-active call hook escapes to the standalone interpreter
print("[hte.start] ok")
debug.sethook(function() error({}) end, "c")
math.abs(1)
