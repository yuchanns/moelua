-- meta/call_rc24.lua: cases that differ from C Lua 5.5.1 for RC24 (__name in operator type errors).
-- Split from call.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- __call chains and depth
local function mkcall(f) return setmetatable({}, {__call = f}) end
local c1 = mkcall(function(self, ...) return select("#", ...), ... end)
local c2 = mkcall(c1)
local cur = function(...) return select("#", ...) end
for i = 1, 5 do cur = mkcall(cur) end
T("call.err.named", function() setmetatable({}, {__name = "Foo"})() end)
T("call.err.ud", function() io.stdout() end)
