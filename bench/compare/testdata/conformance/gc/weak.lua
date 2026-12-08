-- gc/weak.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- weak tables: keys, values, ephemerons, strings/numbers/booleans never collected
local function count(t) local n = 0 for _ in pairs(t) do n = n + 1 end return n end
T("w.k.collect", function() local w = setmetatable({}, { __mode = "k" }); w[{}] = 1; w[{}] = 2; collectgarbage(); return count(w) end)
T("w.v.collect", function() local w = setmetatable({}, { __mode = "v" }); w[1] = {}; w[2] = {}; collectgarbage(); return count(w), #w end)
T("w.kv.collect", function() local w = setmetatable({}, { __mode = "kv" }); w[{}] = 1; w[1] = {}; w.x = "s"; collectgarbage(); return count(w) end)
T("w.vk.collect", function() local w = setmetatable({}, { __mode = "vk" }); w[{}] = 1; w[1] = {}; collectgarbage(); return count(w) end)
T("w.k.strong", function() local k = {}; local w = setmetatable({}, { __mode = "k" }); w[k] = 1; collectgarbage(); return count(w) end)
T("w.v.strong", function() local v = {}; local w = setmetatable({}, { __mode = "v" }); w[1] = v; collectgarbage(); return count(w) end)
T("w.v.strings", function() local w = setmetatable({}, { __mode = "v" }); w[1] = "a" .. "b"; w[2] = string.rep("x", 100); w[3] = 1; w[4] = true; w[5] = 1.5; collectgarbage(); return count(w) end)
T("w.k.strings", function() local w = setmetatable({}, { __mode = "k" }); w["k" .. 1] = 1; w[string.rep("y", 50)] = 1; w[1] = 1; w[true] = 1; collectgarbage(); return count(w) end)
T("w.v.functions", function() local w = setmetatable({}, { __mode = "v" }); w[1] = function() end; w[2] = print; local up = 1; w[3] = function() return up end; collectgarbage(); return w[2] == print, w[3] == nil end)
T("w.v.coroutine", function() local w = setmetatable({}, { __mode = "v" }); w[1] = coroutine.create(print); collectgarbage(); return count(w) end)
T("w.eph.selfref", function() local w = setmetatable({}, { __mode = "k" }); local k = {}; w[k] = { k }; k = nil; collectgarbage(); return count(w) end)
T("w.eph.chain", function()
  local w = setmetatable({}, { __mode = "k" })
  local a, b, c = {}, {}, {}
  w[a] = b; w[b] = c; w[c] = a
  a, b, c = nil, nil, nil; collectgarbage(); return count(w)
end)
T("w.eph.chainalive", function()
  local w = setmetatable({}, { __mode = "k" })
  local a, b, c = {}, {}, {}
  w[a] = b; w[b] = c; local keep = a
  a, b, c = nil, nil, nil; collectgarbage(); return count(w)
end)
T("w.v.selfref", function() local w = setmetatable({}, { __mode = "v" }); local v = {}; v.w = w; w[1] = v; v = nil; collectgarbage(); return count(w) end)
T("w.mode.change", function() local mt = { __mode = "k" }; local w = setmetatable({}, mt); w[{}] = 1; mt.__mode = nil; collectgarbage(); return count(w) end)
T("w.mode.later", function() local mt = {}; local w = setmetatable({}, mt); w[{}] = 1; mt.__mode = "k"; collectgarbage(); return count(w) end)
T("w.mode.bogus", function() local w = setmetatable({}, { __mode = "z" }); w[{}] = 1; collectgarbage(); return count(w) end)
T("w.mode.num", function() local w = setmetatable({}, { __mode = 1 }); w[{}] = 1; collectgarbage(); return count(w) end)
T("w.mode.kk", function() local w = setmetatable({}, { __mode = "xkx" }); w[{}] = 1; collectgarbage(); return count(w) end)
T("w.len.after", function() local w = setmetatable({}, { __mode = "v" }); for i = 1, 10 do w[i] = {} end; local keep = w[10]; collectgarbage(); return w[10] == keep, w[1] end)
T("w.ipairs.after", function() local w = setmetatable({}, { __mode = "v" }); local k1 = {}; w[1] = k1; w[2] = {}; w[3] = k1; collectgarbage(); local n = 0 for _ in ipairs(w) do n = n + 1 end; return n end)
T("w.next.during", function()
  local w = setmetatable({}, { __mode = "k" }); local keep = {}
  for i = 1, 20 do w[{}] = i end; for i = 1, 5 do keep[i] = {}; w[keep[i]] = -i end
  local done = false; for k, v in pairs(w) do if not done and v > 0 then done = true; collectgarbage() end end
  return count(w)
end)
T("w.resurrected.key", function()
  local w = setmetatable({}, { __mode = "k" })
  local saved
  local o = setmetatable({}, { __gc = function(o) saved = o end })
  w[o] = "val"; o = nil; collectgarbage()
  return w[saved], count(w)
end)
T("w.resurrected.val", function()
  local w = setmetatable({}, { __mode = "v" })
  local saved
  local o = setmetatable({}, { __gc = function(o) saved = o end })
  w[1] = o; o = nil; collectgarbage()
  return w[1] == nil, saved ~= nil
end)
T("w.cache.pattern", function()
  local cache = setmetatable({}, { __mode = "kv" })
  local function memo(x) local r = cache[x]; if not r then r = { x }; cache[x] = r end; return r end
  local a = memo(1); local b = memo(1); collectgarbage(); local c = memo(1)
  return a == b, a == c
end)
T("w.gen.mode", function()
  collectgarbage("generational")
  local w = setmetatable({}, { __mode = "k" }); w[{}] = 1; local k = {}; w[k] = 2
  collectgarbage(); local n = count(w); collectgarbage("incremental"); return n
end)
T("w.metatable.weak", function() local w = setmetatable({}, { __mode = "k" }); w[setmetatable({}, {})] = 1; collectgarbage(); return count(w) end)
T("w.keyisvalue", function() local w = setmetatable({}, { __mode = "v" }); local t = {}; w[t] = t; t = nil; collectgarbage(); return count(w) end)
T("w.rawlen", function() local w = setmetatable({ {}, {}, {} }, { __mode = "v" }); collectgarbage(); return rawlen(w) end)
T("w.big", function() local w = setmetatable({}, { __mode = "k" }); for i = 1, 5000 do w[{}] = i end; collectgarbage(); return count(w) end)
T("w.big.v", function() local w = setmetatable({}, { __mode = "v" }); for i = 1, 5000 do w[i] = {} end; collectgarbage(); return count(w) end)
T("w.closure.upval", function() local w = setmetatable({}, { __mode = "k" }); local o = {}; local f = function() return o end; w[o] = f; o = nil; collectgarbage(); return count(w) end)
T("w.closure.upval.eph", function() local w = setmetatable({}, { __mode = "k" }); local o = {}; w[o] = function() return o end; o = nil; collectgarbage(); return count(w) end)
