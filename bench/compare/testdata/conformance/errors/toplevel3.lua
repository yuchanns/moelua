-- errors/toplevel3.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- uncaught runtime error inside nested functions and coroutine.wrap at top level
print("[tl3.start] raising")
local function inner() local t = nil; return t.field end
local w = coroutine.wrap(function() inner() end)
local function outer() w() end
outer()
