-- errors/pcallmisc_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from pcallmisc.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- pcall/error interaction, error objects, tostring of error values at top level
T("pm.25", function() return pcall(function() local t = {}; t[{}] = 1; return next(t, {}) end) end)
