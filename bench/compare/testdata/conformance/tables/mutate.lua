-- tables/mutate.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- adversarial: mutate tables while library functions iterate them
local function D(t, n) local o = {} for i = 1, n do o[i] = tostring(t[i]) end return table.concat(o, ",") end
T("mt.sort_shrink", function()
  local t = {}
  for i = 1, 50 do t[i] = 51 - i end
  local ok, e = pcall(table.sort, t, function(a, b) for i = 10, 50 do t[i] = nil end; return (a or 0) < (b or 0) end)
  return ok or e
end)
T("mt.sort_grow", function()
  local t = {}
  for i = 1, 50 do t[i] = 51 - i end
  local n = 0
  local ok, e = pcall(table.sort, t, function(a, b) n = n + 1; if n < 5 then for i = 51, 2000 do t[i] = i end end; return a < b end)
  return ok or e, #t >= 50
end)
T("mt.sort_nilify", function()
  local t = {}
  for i = 1, 30 do t[i] = i end
  local ok, e = pcall(table.sort, t, function(a, b) t[5] = nil; return a < b end)
  return ok or e
end)
T("mt.sort_type_change", function()
  local t = {}
  for i = 1, 30 do t[i] = i end
  local ok, e = pcall(table.sort, t, function(a, b) t[3] = "s"; return a < b end)
  return ok or e
end)
T("mt.sort_rehash", function()
  local t = {}
  for i = 1, 40 do t[i] = i % 7 end
  local ok, e = pcall(table.sort, t, function(a, b) t["k" .. math.random(1, 1)] = 1; t[#t + 100] = 1; return a < b end)
  return ok or (type(e) == "string" and e:gsub("^.-:%d+: ", "") or e)
end)
T("mt.concat_shrink", function()
  local t = setmetatable({}, {__index = function(t2, i) return "x" end})
  local data = {"a", "b", "c", "d"}
  local p = setmetatable({}, {__len = function() return 4 end, __index = function(_, i) local v = data[i]; data = {}; return v end})
  return pcall(table.concat, p)
end)
T("mt.unpack_mut", function()
  local data = {1, 2, 3}
  local p = setmetatable({}, {__index = function(_, i) data[i + 1] = nil; return data[i] end})
  return table.unpack(p, 1, 3)
end)
T("mt.insert_shift_mm", function()
  local store = {1, 2, 3}
  local p = setmetatable({}, {__len = function() return #store end, __index = store, __newindex = function(_, k, v) rawset(store, k, v); if k == 3 then store[10] = 1 end end})
  table.insert(p, 1, "z")
  return D(store, 5)
end)
T("mt.move_alias", function()
  local t = {1, 2, 3, 4, 5}
  table.move(t, 1, 5, 3)
  return D(t, 7)
end)
T("mt.move_alias_back", function()
  local t = {1, 2, 3, 4, 5}
  table.move(t, 3, 5, 1)
  return D(t, 5)
end)
T("mt.next_during_rehash", function()
  local t = {}
  for i = 1, 8 do t["k" .. i] = i end
  local ok, e = pcall(function()
    for k in pairs(t) do t["n" .. k] = 1 end
  end)
  return ok or (e:gsub("^.-:%d+: ", ""))
end)
T("mt.next_clear_all", function()
  local t = {}
  for i = 1, 100 do t[i] = i; t["s" .. i] = i end
  local n = 0
  for k in pairs(t) do t[k] = nil; n = n + 1 end
  return n, next(t)
end)
T("mt.ipairs_grow", function()
  local t = {1, 2}
  local n = 0
  for i, v in ipairs(t) do n = n + 1; if i < 100 then t[i + 2] = i end end
  return n
end)
T("mt.len_mm_changes", function()
  local c = 0
  local t = setmetatable({}, {__len = function() c = c + 1; return c end})
  return #t, #t, #t
end)
T("mt.sort_huge_n_proxy", function()
  local reads = 0
  local p = setmetatable({}, {__len = function() return 100000 end, __index = function(_, i) reads = reads + 1; if reads > 50 then error("stop", 0) end; return i end, __newindex = function() end})
  return pcall(table.sort, p)
end)
T("mt.insert_at_maxint", function()
  local p = setmetatable({}, {__len = function() return math.maxinteger - 1 end, __newindex = function(_, k, v) error("set " .. k, 0) end})
  return pcall(table.insert, p, "x")
end)
T("mt.remove_at_maxint", function()
  local p = setmetatable({}, {__len = function() return math.maxinteger end, __index = function(_, k) return k end, __newindex = function(_, k, v) end})
  return table.remove(p)
end)
T("mt.remove_at_minint", function()
  local p = setmetatable({}, {__len = function() return math.mininteger end, __index = function(_, k) return "g" end, __newindex = function(_, k, v) end})
  return pcall(table.remove, p)
end)
T("mt.unpack_huge_neg", function() return pcall(table.unpack, {}, math.maxinteger - 1, math.maxinteger) end)
T("mt.unpack_wrap", function() return pcall(table.unpack, {}, math.mininteger, math.mininteger + 1) end)
T("mt.concat_huge_range", function() return pcall(table.concat, setmetatable({}, {__index = function() error("idx", 0) end}), "", 1, math.maxinteger) end)
T("mt.concat_wrap", function() return pcall(table.concat, {}, "", math.maxinteger - 1, math.maxinteger) end)
T("mt.concat_wrap2", function() local t = {[math.maxinteger] = "a", [math.maxinteger - 1] = "b"}; return table.concat(t, ",", math.maxinteger - 1, math.maxinteger) end)
T("mt.unpack_wrap2", function() local t = {[math.maxinteger] = "a", [math.maxinteger - 1] = "b"}; return table.unpack(t, math.maxinteger - 1, math.maxinteger) end)
T("mt.ipairs_maxint", function() local t = setmetatable({}, {__index = function(_, i) if i >= math.maxinteger - 1 or i < 3 then return i end end}); local n = 0; for i in ipairs(t) do n = n + 1 end; return n end)
T("mt.neg_keys", function() local t = {}; for i = -5, 5 do t[i] = i end; return #t, t[-5], t[0] end)
T("mt.sparse_big", function() local t = {}; t[1] = 1; t[1 << 40] = 2; return #t, t[1 << 40] end)
T("mt.array_then_hash", function() local t = {}; for i = 1, 1000 do t[i] = i end; for i = 1, 1000 do t[i] = nil end; t[1] = 1; return #t end)
