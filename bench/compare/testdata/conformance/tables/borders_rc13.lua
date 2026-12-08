-- tables/borders_rc13.lua: cases that differ from C Lua 5.5.1 for RC13 (#t border selection).
-- Split from borders.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- borders produced by constructors and assignments (both are valid borders, but compare which one)
P("b.c1", #{1, nil, 3})
P("b.c2", #{nil, nil, 3})
P("b.c3", #{1, 2, nil, 4})
P("b.c4", #{1, nil, nil, 4})
P("b.c6", #{nil, 2})
P("b.c8", #{1, 2, 3, nil, 5, 6, 7, 8})
P("b.c11", #{1, nil, 3, nil, 5})
P("b.c12", #{n = 1, 1, nil, 3})
P("b.c13", #{1, nil, 3, [10] = 10})
P("b.c14", #{(function() return 1, nil, 3 end)()})
P("b.c15", #{table.unpack({1, nil, 3}, 1, 3)})
P("b.c16", #table.pack(1, nil, 3))
P("b.c17", #table.pack(nil, nil, 3))
local t = {1, 2, 3}
t[2] = nil
P("b.a1", #t)
t = {1, 2, 3, 4}
t[4] = nil; t[2] = nil
P("b.a2", #t)
t = {}
t[1] = 1; t[2] = nil; t[3] = 3
P("b.a3", #t)
t = {}
t[3] = 3; t[2] = 2; t[1] = 1
t = {}
t[2] = 2
P("b.a5", #t)
t = {}
for i = 1, 8 do t[i] = i end
t[4] = nil
P("b.a6", #t)
t[8] = nil
local function f(...) return #{...} end
P("b.v1", f(1, nil, 3))
-- table.* using # on holey tables
local function D(t, n) local o = {} for i = 1, n do o[i] = tostring(t[i]) end return table.concat(o, ",") end
T("b.ins", function() local t = {1, nil, 3}; table.insert(t, "x"); return D(t, 5) end)
T("b.ins2", function() local t = {nil, nil, 3}; table.insert(t, "x"); return D(t, 5) end)
T("b.rem", function() local t = {1, nil, 3}; return table.remove(t), D(t, 3) end)
T("b.rem2", function() local t = {nil, nil, 3}; return table.remove(t), D(t, 3) end)
T("b.unpack", function() return table.unpack({1, nil, 3}) end)
T("b.unpack2", function() return table.unpack({nil, nil, 3}) end)
T("b.concat", function() return table.concat({1, nil, 3}) end)
T("b.sort", function() local t = {3, nil, 1}; table.sort(t); return D(t, 3) end)
T("b.unpack.vararg", (function(...) local t = {...}; return function() return table.unpack(t) end end)(1, nil, 3))
