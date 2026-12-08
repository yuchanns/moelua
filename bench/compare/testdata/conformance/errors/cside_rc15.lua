-- errors/cside_rc15.lua: cases that differ from C Lua 5.5.1 for RC15 (unary minus on a non-numeric string message).
-- Split from cside.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- runtime errors raised by the core (luaG_*) while a C function is running: no position prefix in C Lua
T("cs.str_unm", function() local a = "x"; return -a end)
