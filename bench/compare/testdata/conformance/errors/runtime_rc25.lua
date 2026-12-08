-- errors/runtime_rc25.lua: cases that differ from C Lua 5.5.1 for RC25 (variable info in operator errors).
-- Split from runtime.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- runtime error messages with variable info
local up = nil
gl = nil
T("rt.idx.var", function() local t, k = {}, "kk"; return t[k].x end)
T("rt.concat.local", function() local a; return "x" .. a end)
T("rt.concat.tbl", function() local t = {}; return "x" .. t end)
T("rt.concat.field", function() local t = {}; return "x" .. t.y end)
T("rt.concat.multi", function() local a, b = "a", nil; return a .. "b" .. b .. "c" end)
T("rt.concat.up", function() return "x" .. up end)
T("rt.len.nil", function() local a; return #a end)
T("rt.len.num", function() local a = 1; return #a end)
T("rt.len.field", function() local t = {}; return #t.x end)
T("rt.len.global", function() return #gl end)
T("rt.idx.strkey_long", function() local t = {}; return t[string.rep("k", 50)].x end)
T("rt.call.floatkey", function() local t = {}; t[1.5]() end)
T("rt.call.boolkey", function() local t = {}; t[true]() end)
T("rt.concat.local_const_tbl", function() local t <const> = {}; return "a" .. t end)
