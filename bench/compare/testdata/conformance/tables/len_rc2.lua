-- tables/len_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from len.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- length operator and borders
local function border(t)
  local n = #t
  return (n == 0 or t[n] ~= nil) and t[n + 1] == nil
end
local t = {}
for i = 1, 100 do t[i] = i end
t[50] = nil
t[100] = nil
local h = {}
h[1] = 1; h[2] = 2; h[3] = 3
h[5] = 5
local s = {n = 1}
local big = table.create and table.create(10) or {}
local u = {}
u[1.0] = "a"; u[2] = "b"
local v = {10, 20, 30}
v[#v + 1] = 40
v[#v] = nil
-- rawlen
T("rawlen.num", function() return rawlen(1) end)
T("rawlen.nil", function() return rawlen(nil) end)
T("rawlen.none", function() return rawlen() end)
T("rawlen.bool", function() return rawlen(false) end)
-- border after sequential removals
local w = {}
for i = 1, 10 do w[i] = i end
for i = 10, 6, -1 do w[i] = nil end
local x = {}
for i = 1, 16 do x[i] = true end
for i = 9, 16 do x[i] = nil end
local y = {1, 2, 3, 4, 5, 6, 7, 8}
y[8] = nil; y[7] = nil
local z = {}
z[1] = 1; z[2] = 2; z[4] = 4
local q = {}
for i = 1, 1000 do q[i] = i end
for i = 1, 999 do q[i] = nil end
