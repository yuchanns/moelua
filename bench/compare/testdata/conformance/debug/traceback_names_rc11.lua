-- debug/traceback_names_rc11.lua: cases that differ from C Lua 5.5.1 for RC11 (traceback function naming and level skipping).
-- Split from traceback_names.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- traceback function-name precedence: global (package.loaded) name vs call-site name vs main chunk
local function J(s) return (s:gsub("\n", " | ")) end
function GFUN() local r = debug.traceback("g", 1); return r end
package.loaded.mymod = { fn = function() local r = debug.traceback("m", 1); return r end }
T("tbn.main_named", function() local f = load("local r = debug.traceback('x', 1); return r", "=ch"); local r = f(); return J(r) end)
T("tbn.main_global", function() MAINF = load("local r = debug.traceback('x', 1); return r", "=ch"); local r = MAINF(); MAINF = nil; return J(r) end)
T("tbn.main_field", function() local t = { m = load("local r = debug.traceback('x', 1); return r", "=ch") }; local r = t.m(); return J(r) end)
