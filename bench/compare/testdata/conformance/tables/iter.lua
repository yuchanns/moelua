-- tables/iter.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- pairs/ipairs/next behaviour (order-free)
local function keys(t) local o = {} for k in pairs(t) do o[#o+1] = tostring(k) end table.sort(o) return table.concat(o, ",") end
P("it.keys", keys({1, 2, a = 1, b = 2, [3.5] = 0, [true] = 1}))
T("it.modify_existing", function() local t = {a = 1, b = 2, c = 3}; for k in pairs(t) do t[k] = nil end; return next(t) end)
T("it.modify_assign", function() local t = {a = 1, b = 2, c = 3}; for k, v in pairs(t) do t[k] = v * 2 end; return t.a + t.b + t.c end)
T("it.ipairs_stop", function() local n = 0; for i, v in ipairs({1, 2, nil, 4}) do n = n + 1 end; return n end)
T("it.ipairs_mut", function() local t = {1, 2, 3}; local n = 0; for i in ipairs(t) do n = n + 1; t[i + 3] = i; if n > 10 then break end end; return n end)
T("it.ipairs_str", function() local n = 0; for i, c in ipairs(setmetatable({}, {__index = function(_, i) if i <= 3 then return i end end})) do n = n + c end; return n end)
T("it.ipairs_ret", function() local f, s, i = ipairs({}); return type(f), type(s), i end)
T("it.pairs_ret", function() local f, s, i = pairs({}); return f == next, type(s), i end)
T("it.pairs_num", function() return pairs(1) end)
T("it.pairs_mt_ret4", function()
  local t = setmetatable({}, {__pairs = function(t) return function(s, k) if k == nil then return 1 end end, "state", nil, "closing" end})
  local f, s, i, c = pairs(t)
  return type(f), s, i, c
end)
T("it.pairs_mt_ret1", function()
  local t = setmetatable({}, {__pairs = function(t) return next end})
  local f, s, i = pairs(t)
  return f == next, s, i
end)
T("it.pairs_mt_err", function() local t = setmetatable({}, {__pairs = function() error("PE") end}); return pairs(t) end)
T("it.forin_call", function() for k in setmetatable({}, {__call = function(self, s, c) if not c then return 1 end end}) do return k end end)
T("it.forin_close", function()
  local log = {}
  do
    for k in function(s, c) if not c then return 1 end end, nil, nil, setmetatable({}, {__close = function() log[#log+1] = "closed" end}) do log[#log+1] = "body" end
  end
  return table.concat(log, " ")
end)
T("it.forin_close_break", function()
  local log = {}
  for k in function(s, c) return (c or 0) + 1 end, nil, nil, setmetatable({}, {__close = function() log[#log+1] = "closed" end}) do
    log[#log+1] = k; if k == 2 then break end
  end
  return table.concat(log, " ")
end)
T("it.forin_close_bad", function() for k in function() end, nil, nil, 42 do end end)
T("it.next_after_delete", function()
  local t = {}
  for i = 1, 20 do t["k" .. i] = i end
  local s = 0
  for k, v in pairs(t) do t[k] = nil; s = s + v end
  return s
end)
T("it.next_add_err", function()
  local t = {a = 1}
  local ok = true
  for k in pairs(t) do t.newkey = 1 end
  return "done"
end)
T("it.count", function()
  local t = {}
  for i = 1, 100 do t[i] = i; t["s" .. i] = i; t[i + 0.5] = i end
  local n = 0
  for _ in pairs(t) do n = n + 1 end
  return n
end)
