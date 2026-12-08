-- errors/runtime_rc15.lua: cases that differ from C Lua 5.5.1 for RC15 (unary minus on a non-numeric string message).
-- Split from runtime.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- runtime error messages with variable info
local up = nil
gl = nil
T("rt.arith.unmstr", function() local a = "x"; return -a end)
