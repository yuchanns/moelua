-- debug/traceback_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from traceback.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- debug.traceback formats: message, level, coroutine, non-string messages
local function tb(...) return (debug.traceback(...)) end
local function J(s) if type(s) == "string" then return (s:gsub("\n", " | ")) end; return s end
T("tb.lvl_bad", function() return J(tb("m", "x")) end)
T("tb.lvl_flt", function() return J(tb("m", 1.5)) end)
T("tb.lvl_tbl", function() return J(tb("m", {})) end)
local function deep(n) if n == 0 then return J(tb("deep")) end; local r = deep(n - 1); return r end
local function tailer(n) if n == 0 then return J(tb("tail")) end; return tailer(n - 1) end
gfun = function() return J(tb("g")) end
local tt = { m = function() return J(tb("m")) end }
local up = function() return J(tb("u")) end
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
