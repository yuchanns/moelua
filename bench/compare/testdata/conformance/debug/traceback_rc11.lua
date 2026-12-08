-- debug/traceback_rc11.lua: cases that differ from C Lua 5.5.1 for RC11 (traceback function naming and level skipping).
-- Split from traceback.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- debug.traceback formats: message, level, coroutine, non-string messages
local function tb(...) return (debug.traceback(...)) end
local function J(s) if type(s) == "string" then return (s:gsub("\n", " | ")) end; return s end
local function deep(n) if n == 0 then return J(tb("deep")) end; local r = deep(n - 1); return r end
T("tb.deep30", function() return deep(30) end)
T("tb.deep200", function() return deep(200) end)
local function tailer(n) if n == 0 then return J(tb("tail")) end; return tailer(n - 1) end
gfun = function() return J(tb("g")) end
local tt = { m = function() return J(tb("m")) end }
local up = function() return J(tb("u")) end
T("tb.load", function() local f = load("return debug.traceback('L')", "=chunk"); return J(f()) end)
T("tb.load_at", function() local f = load("local r = debug.traceback('L')\nreturn r", "@some/file.lua"); return J(f()) end)
T("tb.load_str", function() local f = load("local r = debug.traceback('L')\nreturn r"); return J(f()) end)
T("tb.load_fn", function() local f = load("local function inner() local r = debug.traceback('L'); return r end\nlocal r = inner()\nreturn r", "=c"); return J(f()) end)
T("tb.load_gfn", function() local f = load("function GG() local r = debug.traceback('L'); return r end\nlocal r = GG()\nreturn r", "=c"); return J(f()) end)
T("tb.load_fieldfn", function() local f = load("local M = {}\nfunction M.fn() local r = debug.traceback('L'); return r end\nlocal r = M.fn()\nreturn r", "=c"); return J(f()) end)
T("tb.load_method", function() local f = load("local M = {}\nfunction M:fn() local r = debug.traceback('L'); return r end\nlocal r = M:fn()\nreturn r", "=c"); return J(f()) end)
-- xpcall with traceback
-- coroutines
local co = coroutine.create(function(a) local function inner() coroutine.yield(1) end; inner(); return 2 end)
coroutine.resume(co, 1)
coroutine.resume(co)
local cofresh = coroutine.create(function() end)
local coerr = coroutine.create(function() local function bad() error("boom") end; bad() end)
coroutine.resume(coerr)
local coerr2 = coroutine.create(function() local x = nil; local y = x.z end)
coroutine.resume(coerr2)
local coC = coroutine.create(string.rep)
coroutine.resume(coC)
local coW = coroutine.wrap(function() local r = J(tb("inwrap")); coroutine.yield(r) end)
