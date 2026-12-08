-- tables/cfunc_runerror_rc12.lua: cases that differ from C Lua 5.5.1 for RC12 (C frames for natives that call Lua, (C temporary), transfer info).
-- Split from cfunc_runerror.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- VM runtime errors raised while a C function is running (luaG_runerror adds no position when ci is not Lua)
T("cr.pairs_noncall", function() return pairs(setmetatable({}, {__pairs = 1})) end)
T("cr.pairs_noncall2", function() return pairs(setmetatable({}, {__pairs = {}})) end)
