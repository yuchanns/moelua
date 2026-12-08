-- meta/getinfo_ccalled.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- debug.getinfo(1,"n") inside functions called from C library functions
local function nm() local i = debug.getinfo(2, "n"); return tostring(i.name) .. "/" .. tostring(i.namewhat) end
local function who() return nm() end
T("gc.sort_cmp", function() local r; table.sort({2, 1}, function(a, b) r = who(); return a < b end); return r end)
T("gc.gsub_fn", function() local r; ("a"):gsub("a", function() r = who() end); return r end)
T("gc.pcall_fn", function() local r; pcall(function() r = who() end); return r end)
T("gc.xpcall_fn", function() local r; xpcall(function() r = who() end, print); return r end)
T("gc.xpcall_handler", function() local r; xpcall(error, function() r = who() end); return r end)
T("gc.coro_body", function() local r; coroutine.wrap(function() r = who() end)(); return r end)
T("gc.load_reader", function() local r; local done; load(function() if not done then done = true; r = who(); return "return 1" end end); return r end)
T("gc.tostring_mm", function() local r; tostring(setmetatable({}, {__tostring = function() r = who(); return "" end})); return r end)
T("gc.concat_index", function() local r; table.concat(setmetatable({}, {__len = function() return 1 end, __index = function() r = who(); return "x" end})); return r end)
T("gc.unpack_index", function() local r; table.unpack(setmetatable({}, {__index = function() r = who() end}), 1, 1); return r end)
T("gc.rawlen_none", function() local r; select(1, (function() r = who() end)()); return r end)
T("gc.require_loader", function() local r; package.preload.zz_mod = function() r = who(); return true end; require("zz_mod"); return r end)
T("gc.string_format_tostring", function() local r; string.format("%s", setmetatable({}, {__tostring = function() r = who(); return "" end})); return r end)
T("gc.print_tostring", function() local r; local o = io.output(); print(setmetatable({}, {__tostring = function() r = who(); return "[gc.print_tostring.inner]" end})); return r end)
T("gc.dofile_none", function() local r; local f = load("return ...")(function() r = who() end); f(); return r end)
T("gc.lua_direct", function() return who() end)
T("gc.lua_local", function() local function inner() return who() end; return inner() end)
T("gc.lua_method", function() local o = {}; function o:m() return who() end; return o:m() end)
T("gc.lua_field", function() local o = {}; o.f = function() return who() end; return o.f() end)
