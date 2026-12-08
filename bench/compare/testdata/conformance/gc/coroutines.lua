-- gc/coroutines.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- collection of coroutines: suspended with tbc vars, finalizers referencing threads
local log = {}
local function L(s) log[#log + 1] = s end
local function flush(id) P(id, table.concat(log, " ")); log = {} end
do
  local co = coroutine.create(function()
    local x <close> = setmetatable({}, { __close = function() L("closed") end, __gc = function() L("xgc") end })
    coroutine.yield()
  end)
  coroutine.resume(co); co = nil; collectgarbage(); collectgarbage()
end
flush("gco.suspended.tbc")
do
  local co = coroutine.create(function()
    local x <close> = setmetatable({}, { __close = function() L("closed2") end })
    coroutine.yield()
  end)
  coroutine.resume(co); L(tostring(coroutine.close(co))); co = nil; collectgarbage()
end
flush("gco.closed.tbc")
do
  local w = setmetatable({}, { __mode = "k" })
  local co = coroutine.create(function() coroutine.yield() end)
  coroutine.resume(co); w[co] = 1; co = nil; collectgarbage(); L(tostring(next(w) == nil))
end
flush("gco.weak.thread")
do
  local w = setmetatable({}, { __mode = "v" })
  local co = coroutine.wrap(function() local t = {}; w[1] = t; coroutine.yield(); return t end)
  co(); collectgarbage(); L(tostring(w[1] ~= nil)); co = nil; collectgarbage(); L(tostring(w[1] ~= nil))
end
flush("gco.stack.root")
do
  local saved
  local co = coroutine.create(function() coroutine.yield() end)
  coroutine.resume(co)
  setmetatable({ co = co }, { __gc = function(o) saved = o.co end })
  co = nil; collectgarbage()
  L(coroutine.status(saved)); L(tostring(coroutine.resume(saved))); L(coroutine.status(saved))
end
flush("gco.resurrect.thread")
do
  local co = coroutine.create(function()
    setmetatable({}, { __gc = function() L("inner-gc") end })
    coroutine.yield(); collectgarbage(); L("after-collect")
  end)
  coroutine.resume(co); coroutine.resume(co)
end
flush("gco.collect.inside")
do
  local co = coroutine.wrap(function()
    local t = setmetatable({}, { __gc = function() L("gc-yieldtry:" .. tostring(pcall(coroutine.yield))) end })
    t = nil; collectgarbage(); return "done"
  end)
  L(co())
end
flush("gco.yield.in.gc")
do
  local n = 0
  for i = 1, 200 do local co = coroutine.create(function() coroutine.yield() end); coroutine.resume(co) end
  collectgarbage(); L("ok")
end
flush("gco.many")
