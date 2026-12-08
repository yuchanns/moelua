-- tables/sort.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- table.sort
local function D(t) local o = {} for i = 1, #t do o[i] = tostring(t[i]) end return table.concat(o, ",") end
T("sort.nums", function() local t = {5, 3, 1, 4, 2}; table.sort(t); return D(t) end)
T("sort.strs", function() local t = {"b", "a", "c", "B"}; table.sort(t); return D(t) end)
T("sort.desc", function() local t = {5, 3, 1, 4, 2}; table.sort(t, function(a, b) return a > b end); return D(t) end)
T("sort.intflt", function() local t = {3, 1.5, 2, 0.5, 1}; table.sort(t); return D(t) end)
T("sort.nan", function() local t = {3, 0/0, 1}; table.sort(t); return #t end)
T("sort.cmpnum", function() local t = {3, 2, 1}; table.sort(t, 1) end)
T("sort.cmpstr", function() local t = {3, 2, 1}; table.sort(t, "x") end)
T("sort.cmpnil", function() local t = {3, 2, 1}; table.sort(t, nil); return D(t) end)
T("sort.cmptbl", function() local t = {3, 2, 1}; table.sort(t, {}) end)
T("sort.cmpcall", function() local t = {3, 2, 1}; table.sort(t, setmetatable({}, {__call = function(_, a, b) return a < b end})); return D(t) end)
T("sort.none", function() table.sort() end)
T("sort.num", function() table.sort(1) end)
T("sort.invalid", function()
  local t = {}
  for i = 1, 100 do t[i] = (i * 7919) % 101 end
  table.sort(t, function(a, b) return true end)
end)
T("sort.invalid2", function()
  local t = {}
  for i = 1, 20 do t[i] = i end
  table.sort(t, function(a, b) return a <= b end)
  return "ok"
end)
T("sort.invalid3", function()
  local t = {5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5}
  table.sort(t, function(a, b) return a <= b end)
end)
T("sort.cmperr", function() local t = {3, 2, 1}; table.sort(t, function(a, b) error("CMP") end) end)
T("sort.cmperrtbl", function() local t = {3, 2, 1}; table.sort(t, function(a, b) error({}) end) end)
T("sort.lt_meta", function()
  local mt = {__lt = function(a, b) return a.v < b.v end}
  local t = {}
  for i, v in ipairs({4, 2, 3, 1}) do t[i] = setmetatable({v = v}, mt) end
  table.sort(t)
  local o = {} for i = 1, 4 do o[i] = t[i].v end
  return table.concat(o, ",")
end)
T("sort.lenmeta", function()
  local store = {3, 1, 2}
  local t = setmetatable({}, {__len = function() return 3 end, __index = store, __newindex = store})
  table.sort(t)
  return D(store)
end)
T("sort.lenneg", function() table.sort(setmetatable({}, {__len = function() return -1 end})); return "ok" end)
T("sort.lenbad", function() table.sort(setmetatable({}, {__len = function() return "z" end})) end)
T("sort.one", function() local t = {1}; table.sort(t, error); return D(t) end)
T("sort.stable?", function()
  local t = {}
  for i = 1, 50 do t[i] = {k = i % 5, i = i} end
  table.sort(t, function(a, b) if a.k ~= b.k then return a.k < b.k end return a.i < b.i end)
  local o = {} for i = 1, 50 do o[i] = t[i].i end
  return table.concat(o, ",")
end)
T("sort.large", function()
  local t = {}
  local x = 1
  for i = 1, 2000 do x = (x * 1103515245 + 12345) % 2147483648; t[i] = x end
  table.sort(t)
  for i = 2, #t do if t[i-1] > t[i] then return "bad" end end
  return t[1], t[2000]
end)
T("sort.cmpcount", function()
  local t = {}
  for i = 1, 10 do t[i] = 11 - i end
  local n = 0
  table.sort(t, function(a, b) n = n + 1; return a < b end)
  return D(t)
end)
T("sort.cmpcount.exact", function()
  local t = {}
  for i = 1, 30 do t[i] = (i * 17) % 31 end
  local n = 0
  table.sort(t, function(a, b) n = n + 1; return a < b end)
  return n
end)
