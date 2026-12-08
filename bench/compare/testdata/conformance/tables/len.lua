-- tables/len.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- length operator and borders
P("len.empty", #{})
P("len.seq", #{1, 2, 3})
P("len.nilend", #{1, 2, nil})
P("len.allnil", #{nil, nil})
local function border(t)
  local n = #t
  return (n == 0 or t[n] ~= nil) and t[n + 1] == nil
end
local t = {}
for i = 1, 100 do t[i] = i end
P("len.100", #t)
t[50] = nil
P("len.hole50.isborder", border(t))
t[100] = nil
P("len.hole100.isborder", border(t), #t == 99 or border(t))
local h = {}
h[1] = 1; h[2] = 2; h[3] = 3
P("len.hash3", #h)
h[5] = 5
P("len.hash5.isborder", border(h))
local s = {n = 1}
P("len.onlyhash", #s)
local big = table.create and table.create(10) or {}
P("len.create", #big)
local u = {}
u[1.0] = "a"; u[2] = "b"
P("len.floatkey", #u)
local v = {10, 20, 30}
v[#v + 1] = 40
P("len.append", #v, v[4])
v[#v] = nil
P("len.pop", #v)
P("len.str", #"hello", #"")
P("len.strnul", #"a\0b")
T("len.num", function() return #5 end)
T("len.bool", function() return #true end)
T("len.const", function() local c <const> = 4; return #c end)
T("len.method_ret", function() local t = {f = function() end}; return #t:f() end)
-- rawlen
P("rawlen.tbl", rawlen({1, 2}))
P("rawlen.str", rawlen("abc"))
P("rawlen.mt", rawlen(setmetatable({1}, {__len = function() return 99 end})))
-- border after sequential removals
local w = {}
for i = 1, 10 do w[i] = i end
for i = 10, 6, -1 do w[i] = nil end
P("len.shrink", #w)
local x = {}
for i = 1, 16 do x[i] = true end
for i = 9, 16 do x[i] = nil end
P("len.shrink16", #x)
local y = {1, 2, 3, 4, 5, 6, 7, 8}
y[8] = nil; y[7] = nil
P("len.y", #y)
local z = {}
z[1] = 1; z[2] = 2; z[4] = 4
P("len.z.isborder", border(z))
local q = {}
for i = 1, 1000 do q[i] = i end
for i = 1, 999 do q[i] = nil end
P("len.q.isborder", border(q))
