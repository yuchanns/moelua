-- coro/cstack_depth.lua: cases that differ from C Lua 5.5.1 for RC9 (C stack (LUAI_MAXCCALLS) accounting).
local T, P, S, SL = dofile("prelude.lua"){}
-- exact depth at which recursion through each construct overflows; C Lua
-- hits its C stack limit at about 200 levels, the guard makes a missing
-- limit fail fast
local function d(name, mk, limit)
  limit = limit or 1000
  local depth = 0
  local ok, e = pcall(mk(function()
    depth = depth + 1
    if depth > limit then error("depth guard: no overflow by depth " .. limit, 0) end
  end))
  e = tostring(e):gsub("^.-:%d+: ", "")
  P(name, ok, e:sub(1, 60), depth)
end
d("csd.index", function(inc) local mt = {}; mt.__index = function(t, k) inc(); return setmetatable({}, mt)[k] end; return function() return setmetatable({}, mt).x end end)
d("csd.newindex", function(inc) local mt = {}; mt.__newindex = function(t, k, v) inc(); setmetatable({}, mt)[k] = v end; return function() setmetatable({}, mt).x = 1 end end)
d("csd.add", function(inc) local mt = {}; mt.__add = function(a, b) inc(); return setmetatable({}, mt) + b end; return function() return setmetatable({}, mt) + 1 end end)
d("csd.eq", function(inc) local mt = {}; mt.__eq = function(a, b) inc(); return setmetatable({}, mt) == setmetatable({}, mt) end; return function() return setmetatable({}, mt) == setmetatable({}, mt) end end)
d("csd.lt", function(inc) local mt = {}; mt.__lt = function(a, b) inc(); return setmetatable({}, mt) < b end; return function() return setmetatable({}, mt) < setmetatable({}, mt) end end)
d("csd.len", function(inc) local mt = {}; mt.__len = function(a) inc(); return #setmetatable({}, mt) end; return function() return #setmetatable({}, mt) end end)
d("csd.concat", function(inc) local mt = {}; mt.__concat = function(a, b) inc(); return setmetatable({}, mt) .. b end; return function() return setmetatable({}, mt) .. "x" end end)
d("csd.unm", function(inc) local mt = {}; mt.__unm = function(a) inc(); return -setmetatable({}, mt) end; return function() return -setmetatable({}, mt) end end)
d("csd.close", function(inc) local mt = {}; mt.__close = function(a) inc(); local x <close> = setmetatable({}, mt) end; return function() local x <close> = setmetatable({}, mt) end end)
d("csd.tostring", function(inc) local mt = {}; mt.__tostring = function(a) inc(); return tostring(setmetatable({}, mt)) end; return function() return tostring(setmetatable({}, mt)) end end)
d("csd.forin", function(inc) local function it() inc(); for k in it do end end; return function() for k in it do end end end)
d("csd.pcall", function(inc) local function f() inc(); local ok, e = pcall(f); if not ok then error(e, 0) end end; return f end)
d("csd.wrap", function(inc) local function f() inc(); return (coroutine.wrap(f)()) end; return f end)
d("csd.resume", function(inc) local function f() inc(); local ok, e = coroutine.resume(coroutine.create(f)); if not ok then error(e, 0) end end; return f end)
d("csd.gsub", function(inc) local function f(s) inc(); return (string.gsub("a", ".", f)) end; return f end)
d("csd.sort", function(inc) local function c(a, b) inc(); table.sort({2,1}, c); return a < b end; return function() table.sort({2,1}, c) end end)
d("csd.load", function(inc) local function f() inc(); return (load(f)()) end; return f end)
d("csd.xpcallh", function(inc) local function f() inc(); return (xpcall(f, function(m) return m end)) end; return function() local r = f(); error(r, 0) end end)
d("csd.dofile_like_require", function(inc) local function f() inc(); return select(2, pcall(f)) end; return function() local r = f(); error(tostring(r), 0) end end)
