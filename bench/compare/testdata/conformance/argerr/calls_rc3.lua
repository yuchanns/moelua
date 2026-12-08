-- argerr/calls_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from calls.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- call styles: global, field, method, local alias, pcall direct, xpcall, __call, metamethod
T("c.__add2", function() local o = setmetatable({}, {__add = math.max}); return o + o end)
