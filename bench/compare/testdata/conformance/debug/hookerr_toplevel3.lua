-- debug/hookerr_toplevel3.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- active line hook counting while the standalone interpreter reports an error
print("[hte3.start] ok")
local n = 0
debug.sethook(function(e) n = n + 1 end, "crl")
error("plain")
