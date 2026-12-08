-- coro/yieldacross.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- yield across pcall, metamethods, iterators, sort, gsub, load
local function run(f, ...) local c = coroutine.create(f); local out = {}; local r = table.pack(coroutine.resume(c, ...)); while true do
  for i = 1, r.n do out[#out + 1] = S(r[i]) end
  if coroutine.status(c) ~= "suspended" then break end
  r = table.pack(coroutine.resume(c, "R")) end
  return table.concat(out, " ") end
T("ya.pcall", run, function() return pcall(function() local v = coroutine.yield(1); return v end) end)
T("ya.pcallerr", run, function() return pcall(function() coroutine.yield(1); error("e") end) end)
T("ya.xpcall", run, function() return xpcall(function() coroutine.yield(1); error("e") end, function(m) return "H" .. m end) end)
T("ya.xpcallh", run, function() return xpcall(function() error("e") end, function(m) coroutine.yield("inh"); return m end) end)
T("ya.index", run, function() local t = setmetatable({}, { __index = function(t, k) return coroutine.yield(k) end }); return t.foo end)
T("ya.newindex", run, function() local t = setmetatable({}, { __newindex = function(t, k, v) coroutine.yield(k, v) end }); t.a = 1; return "done" end)
T("ya.add", run, function() local t = setmetatable({}, { __add = function(a, b) return coroutine.yield("add") end }); return t + 1 end)
T("ya.eq", run, function() local mt = { __eq = function() return coroutine.yield("eq") end }; return setmetatable({}, mt) == setmetatable({}, mt) end)
T("ya.lt", run, function() local mt = { __lt = function() return coroutine.yield("lt") end }; return setmetatable({}, mt) < setmetatable({}, mt) end)
T("ya.le", run, function() local mt = { __le = function() return coroutine.yield("le") end }; return setmetatable({}, mt) <= setmetatable({}, mt) end)
T("ya.concat", run, function() local t = setmetatable({}, { __concat = function() return coroutine.yield("cat") end }); return "a" .. t .. "b" end)
T("ya.len", run, function() local t = setmetatable({}, { __len = function() return coroutine.yield("len") end }); return #t end)
T("ya.call", run, function() local t = setmetatable({}, { __call = function(_, x) return coroutine.yield(x) end }); return t(9) end)
T("ya.unm", run, function() local t = setmetatable({}, { __unm = function() return coroutine.yield("unm") end }); return -t end)
T("ya.close", run, function() local x <close> = setmetatable({}, { __close = function() coroutine.yield("close") end }); return "body" end)
T("ya.forin", run, function() local s = 0; for i in function(_, k) k = (k or 0) + 1; if k <= 3 then coroutine.yield(k); return k end end do s = s + i end; return s end)
T("ya.sort", run, function() local t = { 3, 1, 2 }; table.sort(t, function(a, b) coroutine.yield(); return a < b end); return t[1] end)
T("ya.gsub", run, function() return (string.gsub("ab", ".", function(c) coroutine.yield(c) end)) end)
T("ya.tostring", run, function() return tostring(setmetatable({}, { __tostring = function() coroutine.yield() return "x" end })) end)
T("ya.load", run, function() return load(function() coroutine.yield() end) end)
T("ya.pairs", run, function() local t = setmetatable({}, { __pairs = function(t) coroutine.yield("p"); return next, {}, nil end }); for k in pairs(t) do end; return "ok" end)
T("ya.metaidxchain", run, function() local b = setmetatable({}, { __index = function(_, k) return coroutine.yield("b" .. k) end }); local a = setmetatable({}, { __index = b }); return a.z end)
T("ya.nestedpcall", run, function() return pcall(pcall, function() return coroutine.yield("n") end) end)
T("ya.pcallyield", run, function() return pcall(coroutine.yield, "direct") end)
T("ya.wrapinside", run, function() local w = coroutine.wrap(function() coroutine.yield("inner") end); return w() end)
T("ya.select", run, function() return select(2, coroutine.yield("s")) end)
T("ya.tblconcat", run, function() return table.concat({ coroutine.yield("x") }) end)
T("ya.errobj", run, function() local ok, e = pcall(function() coroutine.yield(); error({ v = 3 }) end); return ok, e.v end)
T("ya.closeerr", run, function() local ok, e = pcall(function() local x <close> = setmetatable({}, { __close = function() coroutine.yield("c"); error("ce") end }); end); return ok, e end)
T("ya.divmm", run, function() local t = setmetatable({}, { __div = function() return coroutine.yield("div") end, __idiv = function() return coroutine.yield("idiv") end, __mod = function() return coroutine.yield("mod") end }); return t / 1, t // 1, t % 1 end)
T("ya.bitmm", run, function() local t = setmetatable({}, { __band = function() return coroutine.yield("band") end, __shl = function() return coroutine.yield("shl") end, __bnot = function() return coroutine.yield("bnot") end }); return t & 1, t << 1, ~t end)
T("ya.mainyield", function() return coroutine.yield() end)
T("ya.mainyield_pcall", function() return pcall(coroutine.yield) end)
