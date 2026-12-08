-- debug/traceback_names.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- traceback function-name precedence: global (package.loaded) name vs call-site name vs main chunk
local function J(s) return (s:gsub("\n", " | ")) end
function GFUN() local r = debug.traceback("g", 1); return r end
T("tbn.global_direct", function() local r = GFUN(); return J(r) end)
T("tbn.global_alias", function() local a = GFUN; local r = a(); return J(r) end)
T("tbn.global_field", function() local t = { f = GFUN }; local r = t.f(); return J(r) end)
T("tbn.global_method", function() local t = { f = GFUN }; local r = t:f(); return J(r) end)
T("tbn.global_upval", (function() local u = GFUN; return function() local r = u(); return J(r) end end)())
package.loaded.mymod = { fn = function() local r = debug.traceback("m", 1); return r end }
T("tbn.loaded_alias", function() local a = package.loaded.mymod.fn; local r = a(); return J(r) end)
T("tbn.loaded_field", function() local r = package.loaded.mymod.fn(); return J(r) end)
T("tbn.main_anon", function() local r = load("local r = debug.traceback('x', 1); return r", "=ch")(); return J(r) end)
T("tbn.main_pcall", function() local ok, r = pcall(load("local r = debug.traceback('x', 1); return r", "=ch")); return J(r) end)
T("tbn.C_tb_global", function() local r = select(2, xpcall(function() local f = print; f(setmetatable({}, { __tostring = function() error("ts") end })) end, debug.traceback)); return J(r) end)
T("tbn.getinfo_global_alias", function() local a = GFUN; local function q() local i = debug.getinfo(2, "n"); return tostring(i.name) .. "/" .. i.namewhat end; local r = q(); return r end)
T("tbn.err_global_alias", function() function GERR() error("ge", 2) end; local a = GERR; local ok, e = pcall(function() a() end); return e end)
T("tbn.err_global_arg", function() function GARG(x) return string.rep(x) end; local a = GARG; local ok, e = pcall(function() a({}) end); return e end)
T("tbn.wrapfn", function() local w = coroutine.wrap(function() local r = debug.traceback("w", 1); return r end); local r = w(); return J(r) end)
T("tbn.wrapfn_main", function() local main = coroutine.running(); local w = coroutine.wrap(function() return debug.traceback(main, "w", 0) end); local r = w(); return J(r) end)
T("tbn.wrapfn_named", function() local main = coroutine.running(); local wrapped = coroutine.wrap(function() return debug.traceback(main, "w", 0) end); local r = wrapped(); return J(r) end)
T("tbn.wrapfn_getinfo", function() local main = coroutine.running(); local w = coroutine.wrap(function() local i = debug.getinfo(main, 0, "nS"); return tostring(i.name) .. "/" .. i.namewhat .. "/" .. i.what end); return w() end)
T("tbn.wrap_eq", function() local w = coroutine.wrap(function() end); return w == coroutine.wrap end)
