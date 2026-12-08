-- string/concat_rc25.lua: cases that differ from C Lua 5.5.1 for RC25 (variable info in operator errors).
-- Split from concat.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
T("cat.fn", function() return print .. "a" end)
T("cat.loc", function() local x; return "a" .. x end)
T("cat.glob", function() return "a" .. undefinedglobal end)
T("cat.field", function() local t = {}; return "a" .. t.f end)
T("cat.up", (function() local u; return function() return "a" .. u end end)())
T("cat.chain", function() local a, b, c = "x", 1, nil; return a .. b .. c end)
T("cat.chain2", function() local a, b, c = nil, 1, "x"; return a .. b .. c end)
T("cat.mt5", function() local o = setmetatable({}, {__concat = function(a, b) return {} end}); return "a" .. o .. "b" end)
