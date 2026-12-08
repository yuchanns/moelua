-- meta/weak_more.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- more weak-table and finalizer cases
collectgarbage("stop")
local function count(t) local n = 0 for _ in pairs(t) do n = n + 1 end return n end
local wk = setmetatable({}, {__mode = "k"})
for i = 1, 10 do wk[{}] = i end
local keepk = {}
wk[keepk] = "kept"
collectgarbage("collect")
P("wm.k10", count(wk), wk[keepk])
local wv = setmetatable({}, {__mode = "v"})
for i = 1, 10 do wv[i] = {} end
local keepv = {}
wv[11] = keepv
collectgarbage("collect")
P("wm.v10", count(wv), wv[11] == keepv)
-- strings are not collectable from weak tables
local ws = setmetatable({}, {__mode = "kv"})
ws[string.rep("a", 50)] = string.rep("b", 50)
collectgarbage("collect")
P("wm.str", count(ws))
-- closures as weak values
local wf = setmetatable({}, {__mode = "v"})
do local up = {}; wf[1] = function() return up end end
collectgarbage("collect")
P("wm.closure", wf[1] == nil)
-- coroutines as weak values
local wc = setmetatable({}, {__mode = "v"})
wc[1] = coroutine.create(function() end)
collectgarbage("collect")
P("wm.coro", wc[1] == nil)
-- table as both key and value
local wb = setmetatable({}, {__mode = "k"})
do local a = {}; wb[a] = a end
collectgarbage("collect")
P("wm.selfref", count(wb))
-- invalid mode strings
local wx = setmetatable({}, {__mode = "x"})
do wx[1] = {} end
collectgarbage("collect")
P("wm.badmode", wx[1] ~= nil)
local wn = setmetatable({}, {__mode = 1})
do wn[1] = {} end
collectgarbage("collect")
P("wm.nummode", wn[1] ~= nil)
-- finalizer order across two collections, objects marked with __gc in reverse creation
local log = {}
local objs = {}
for i = 1, 6 do objs[i] = setmetatable({i = i}, {__gc = function(o) log[#log+1] = o.i end}) end
objs[2], objs[4], objs[6] = nil, nil, nil
collectgarbage("collect")
P("wm.fin_partial", table.concat(log, ","))
objs = nil
collectgarbage("collect")
P("wm.fin_rest", table.concat(log, ","))
-- __gc set via metatable with __index (must be raw?)
log = {}
do setmetatable({}, setmetatable({}, {__index = {__gc = function() log[#log+1] = "inh" end}})) end
collectgarbage("collect")
P("wm.gc_inherited", table.concat(log, ","))
-- setmetatable twice: second metatable has __gc, first did not
do local t = setmetatable({}, {}); setmetatable(t, {__gc = function() log[#log+1] = "second" end}) end
collectgarbage("collect")
P("wm.gc_second_mt", table.concat(log, ","))
-- finalizer of object with weak reference to itself
log = {}
local wr = setmetatable({}, {__mode = "v"})
do local o = setmetatable({}, {__gc = function(o) log[#log+1] = tostring(wr[1] == o) end}); wr[1] = o end
collectgarbage("collect")
P("wm.gc_weakself", table.concat(log, ","), wr[1])
-- collectgarbage("step") returns boolean
P("wm.step_type", type(collectgarbage("step")))
P("wm.count_type", math.type(collectgarbage("count")))
collectgarbage("restart")
