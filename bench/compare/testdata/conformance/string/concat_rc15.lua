-- string/concat_rc15.lua: cases that differ from C Lua 5.5.1 for RC15 (unary minus on a non-numeric string message).
-- Split from concat.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
T("cat.ar10", function() return -"x" end)
