-- errors/runtime_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from runtime.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- runtime error messages with variable info
local up = nil
gl = nil
T("rt.newidx.nilkey_rawset", function() return rawset({}, nil, 1) end)
