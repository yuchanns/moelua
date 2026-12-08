-- coro/cstack.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- C stack overflow and deep recursion behaviour. C Lua overflows the C stack
-- at about 200 levels; the depth guard makes a missing limit fail fast.
local function guard(n) if n > 1000 then error("depth guard: no C stack overflow by depth 1000", 0) end end
local function bucket(n) if n < 100 then return "<100" elseif n < 180 then return "100-180" elseif n < 200 then return "180-200" elseif n < 1000 then return "<1000" else return ">=1000" end end
T("cs.pcallchain", function()
  local depth = 0
  local function f() depth = depth + 1; guard(depth); return pcall(f) end
  local r = table.pack(f()); return r.n, bucket(depth)
end)
T("cs.tailrec", function() local function f(n) if n == 0 then return "done" end; return f(n - 1) end; return f(1000000) end)
T("cs.tostringrec", function()
  local depth = 0
  local mt = {}; mt.__tostring = function(t) depth = depth + 1; guard(depth); return tostring(setmetatable({}, mt)) end
  local ok, e = pcall(tostring, setmetatable({}, mt)); return ok, e, bucket(depth)
end)
T("cs.sortrec", function()
  local depth = 0
  local function cmp(a, b) depth = depth + 1; guard(depth); table.sort({ 2, 1 }, cmp); return a < b end
  local ok, e = pcall(table.sort, { 2, 1 }, cmp); return ok, e, bucket(depth)
end)
T("cs.errhandlerrec", function()
  local function h(m) return h(m) end
  return xpcall(error, function(m) error(m) end, "x")
end)
T("cs.callmmchain", function()
  local t = {}; local cur = t
  for i = 1, 300 do local n = {}; setmetatable(cur, { __call = n }); cur = n end
  setmetatable(cur, { __call = function() return "end" end })
  return pcall(t)
end)
T("cs.callmmchain_small", function()
  local t = {}; local cur = t
  for i = 1, 5 do local n = {}; setmetatable(cur, { __call = n }); cur = n end
  setmetatable(cur, { __call = function(...) return select('#', ...) end })
  return pcall(t)
end)
T("cs.deepcoros_live", function()
  local cs = {}
  for i = 1, 2000 do local c = coroutine.create(function() coroutine.yield(i) end); coroutine.resume(c); cs[i] = c end
  return coroutine.status(cs[2000])
end)
