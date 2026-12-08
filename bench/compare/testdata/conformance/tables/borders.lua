-- tables/borders.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- borders produced by constructors and assignments (both are valid borders, but compare which one)
P("b.c5", #{nil})
P("b.c7", #{1, nil})
P("b.c9", #{1, 2, 3, 4, 5, 6, 7, nil})
P("b.c10", #{nil, 2, 3, 4, 5, 6, 7, 8})
P("b.c18", #{...})
local t = {1, 2, 3}
t[2] = nil
t = {1, 2, 3, 4}
t[4] = nil; t[2] = nil
t = {}
t[1] = 1; t[2] = nil; t[3] = 3
t = {}
t[3] = 3; t[2] = 2; t[1] = 1
P("b.a4", #t)
t = {}
t[2] = 2
t = {}
for i = 1, 8 do t[i] = i end
t[4] = nil
t[8] = nil
P("b.a7", #t)
local function f(...) return #{...} end
P("b.v2", f(nil, nil, 3))
P("b.v3", f(nil))
P("b.v4", f(1, 2, nil))
P("b.v5", select("#", 1, nil, 3))
-- table.* using # on holey tables
local function D(t, n) local o = {} for i = 1, n do o[i] = tostring(t[i]) end return table.concat(o, ",") end
T("b.ipairs", function() local n = 0; for _ in ipairs({1, nil, 3}) do n = n + 1 end; return n end)
