-- gc/ingc.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- operations performed from inside a finalizer
local res = {}
local function inside(id, fn)
  setmetatable({}, { __gc = function() local r = table.pack(pcall(fn)); local o = {} for i = 1, r.n do local v = r[i]; o[i] = type(v) == "string" and v or (type(v) == "number" and math.type(v) or tostring(v)) end; res[#res + 1] = "[" .. id .. "] " .. table.concat(o, " ") end })
  collectgarbage()
end
inside("ig.collect", function() return collectgarbage() end)
inside("ig.count", function() return collectgarbage("count") end)
inside("ig.step", function() return collectgarbage("step") end)
inside("ig.stop", function() return collectgarbage("stop") end)
inside("ig.restart", function() return collectgarbage("restart") end)
inside("ig.isrunning", function() return collectgarbage("isrunning") end)
inside("ig.inc", function() return collectgarbage("incremental") end)
inside("ig.gen", function() return collectgarbage("generational") end)
inside("ig.bad", function() return collectgarbage("bogus") end)
inside("ig.yield", function() return coroutine.yield(1) end)
inside("ig.running", function() local co, main = coroutine.running(); return main end)
inside("ig.error", function() error("E") end)
inside("ig.alloc", function() local t = {} for i = 1, 1000 do t[i] = {} end; return #t end)
inside("ig.setmt", function() return setmetatable({}, { __gc = function() end }) ~= nil end)
inside("ig.coroutine", function() return coroutine.wrap(function() coroutine.yield(5) end)() end)
inside("ig.load", function() return load("return 7")() end)
inside("ig.tb", function() return (debug.traceback("tb"):gsub("\n.*", "")) end)
inside("ig.getinfo", function() local i = debug.getinfo(2, "Sn"); return i and i.what, i and i.name end)
inside("ig.getinfo3", function() local i = debug.getinfo(3, "Sn"); return i and i.what, i and i.name, i and i.namewhat end)
inside("ig.close", function() local x <close> = setmetatable({}, { __close = function() end }); return 1 end)
collectgarbage()
for _, l in ipairs(res) do print(l) end
