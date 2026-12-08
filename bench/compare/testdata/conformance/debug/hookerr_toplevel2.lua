-- debug/hookerr_toplevel2.lua: cases that differ from C Lua 5.5.1 for RC19 (message handler re-entry and hook errors).
local T, P, S, SL = dofile("prelude.lua"){}
-- a still-active call hook that errors with a string escapes to lua.c msghandler
print("[hte2.start] ok")
debug.sethook(function(e) error("hookmsg") end, "c")
math.abs(1)
