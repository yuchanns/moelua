-- argerr/calls_rc24.lua: cases that differ from C Lua 5.5.1 for RC24 (__name in operator type errors).
-- Split from calls.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- call styles: global, field, method, local alias, pcall direct, xpcall, __call, metamethod
T("c.namedtable12", function() local mt = {__name = "Obj"}; local o = setmetatable({}, mt); return o() end)
T("c.ioname5", function() return io.stdout() end)
