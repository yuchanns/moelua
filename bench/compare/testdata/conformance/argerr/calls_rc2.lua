-- argerr/calls_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from calls.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- call styles: global, field, method, local alias, pcall direct, xpcall, __call, metamethod
T("c.namedtable8", function() local mt = {__name = "Obj"}; local o = setmetatable({}, mt); return ("%d"):format(o) end)
T("c.ioname8", function() return io.stdout:seek("set", "x") end)
T("c.ioname9", function() return io.stdout.write(1) end)
T("c.ioname10", function() return io.stdout.close("x") end)
T("c.ioname12", function() return io.close(1) end)
