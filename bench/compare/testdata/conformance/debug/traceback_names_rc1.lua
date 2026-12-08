-- debug/traceback_names_rc1.lua: cases that differ from C Lua 5.5.1 for RC1 (argument error function name: call-site name, method self shift, "bad extra argument", pushglobalfuncname).
-- Split from traceback_names.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- traceback function-name precedence: global (package.loaded) name vs call-site name vs main chunk
local function J(s) return (s:gsub("\n", " | ")) end
function GFUN() local r = debug.traceback("g", 1); return r end
package.loaded.mymod = { fn = function() local r = debug.traceback("m", 1); return r end }
T("tbn.C_alias", function() local ok, r = pcall(function() local f = string.rep; f() end); return r end)
T("tbn.C_tb_alias", function() local r = select(2, xpcall(function() local f = string.rep; f() end, debug.traceback)); return J(r) end)
