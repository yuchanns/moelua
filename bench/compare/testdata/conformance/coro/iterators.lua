-- coro/iterators.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- coroutine-based generators and misc
local function gen(n) return coroutine.wrap(function() for i = 1, n do coroutine.yield(i, i * i) end end) end
T("it.1", function() local o = {}; for i, sq in gen(4) do o[#o + 1] = i .. ":" .. sq end; return table.concat(o, ",") end)
T("it.2", function() local g = gen(1); g(); g(); return g() end)
T("it.3", function() local g = gen(1); g(); g(); return pcall(g) end)
T("it.4", function() local c = coroutine.create(function(...) local a = { ... }; while true do a = { coroutine.yield(#a) } end end); local o = {}; for i = 0, 4 do local _, n = coroutine.resume(c, table.unpack({ 1, 2, 3, 4 }, 1, i)); o[#o + 1] = n end; return table.concat(o, ",") end)
T("it.5", function() local c = coroutine.wrap(function() return end); return select('#', c()) end)
T("it.6", function() local c = coroutine.wrap(function() coroutine.yield() end); return select('#', c()) end)
T("it.7", function() local c = coroutine.wrap(function() coroutine.yield(nil) end); return select('#', c()) end)
T("it.8", function() local co = coroutine.running(); local c = coroutine.create(function() return coroutine.status(co) end); return coroutine.resume(c) end)
T("it.9", function() local c = coroutine.create(function() local a, b = coroutine.yield(); return a, b end); coroutine.resume(c, "ignored"); return coroutine.resume(c, 1) end)
T("it.10", function() local c = coroutine.create(function(...) return ... end); return coroutine.resume(c) end)
T("it.11", function() local t = {}; for i = 1, 10 do t[i] = coroutine.wrap(function() coroutine.yield(i) end) end; local s = 0; for i = 1, 10 do s = s + t[i]() end; return s end)
T("it.12", function() local c = coroutine.create(function() return debug.traceback("tb") end); local ok, tb = coroutine.resume(c); return ok, (tb:gsub("\n", " | ")) end)
T("it.13", function() local c = coroutine.create(function() coroutine.yield() end); coroutine.resume(c); return (debug.traceback(c, "msg"):gsub("\n", " | ")) end)
T("it.14", function() local c = coroutine.create(function() error("boom") end); coroutine.resume(c); return (debug.traceback(c):gsub("\n", " | ")) end)
T("it.15", function() local c = coroutine.create(function() local function inner() coroutine.yield() end; inner() end); coroutine.resume(c); return (debug.traceback(c, nil, 1):gsub("\n", " | ")) end)
T("it.16", function() local c = coroutine.create(function() error("boom") end); coroutine.resume(c); return (debug.traceback(c, "m", 1):gsub("\n", " | ")) end)
T("it.17", function() local c = coroutine.create(function() local x = nil; x() end); coroutine.resume(c); return (debug.traceback(c):gsub("\n", " | ")) end)
T("it.18", function() local c = coroutine.create(print); return (debug.traceback(c):gsub("\n", " | ")) end)
T("it.19", function() local c = coroutine.create(function() coroutine.yield() end); coroutine.resume(c); coroutine.resume(c); return (debug.traceback(c, "dead"):gsub("\n", " | ")) end)
T("it.20", function() local c = coroutine.wrap(function() local c2 = coroutine.wrap(function() coroutine.yield(1); coroutine.yield(2) end); return c2() + c2() end); return c() end)
