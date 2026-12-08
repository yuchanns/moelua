-- argerr/calls_rc1_rc2.lua: cases that differ from C Lua 5.5.1 for RC1_RC2 (combined RC1 (argument error function name) and RC2 (luaL_check*/typeerror wording)).
-- Split from calls.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- call styles: global, field, method, local alias, pcall direct, xpcall, __call, metamethod
T("c.__len2", function() return #setmetatable({}, {__len = math.abs}) end)
T("c.__unm", function() return -setmetatable({}, {__unm = string.upper}) end)
T("c.mathmeth", function() local m = {abs = math.abs}; return m:abs() end)
T("c.namedtable7", function() local mt = {__name = "Obj"}; local o = setmetatable({}, mt); return utf8.char(o) end)
T("c.ioname14", function() return io.type() end)
