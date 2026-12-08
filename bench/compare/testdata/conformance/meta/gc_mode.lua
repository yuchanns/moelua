-- meta/gc_mode.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- __gc order, resurrection, __mode weak tables (deterministic with full collect)
collectgarbage("stop")
local log = {}
local function mk(name) return setmetatable({name = name}, {__gc = function(o) log[#log+1] = o.name end}) end
do local a, b, c = mk("a"), mk("b"), mk("c") end
collectgarbage("collect")
P("gc.order", table.concat(log, " "))
log = {}
do for i = 1, 5 do mk("o" .. i) end end
collectgarbage("collect")
P("gc.order5", table.concat(log, " "))
log = {}
-- gc field set after setmetatable is ignored
do local t = setmetatable({}, {}); getmetatable(t).__gc = function() log[#log+1] = "late" end end
collectgarbage("collect")
P("gc.late", table.concat(log, " "))
log = {}
-- __gc with non-function value
do setmetatable({}, {__gc = 1}) end
collectgarbage("collect")
P("gc.nonfn", "survived")
do setmetatable({}, {__gc = true}) end
collectgarbage("collect")
P("gc.true", "survived")
-- resurrection
local saved
do setmetatable({tag = "res"}, {__gc = function(o) saved = o end}) end
collectgarbage("collect")
P("gc.resurrect", saved and saved.tag)
saved = nil
collectgarbage("collect")
P("gc.resurrect2", saved)
-- error in __gc becomes warning (not raised)
do setmetatable({}, {__gc = function() error("in gc") end}) end
T("gc.err", function() collectgarbage("collect"); return "ok" end)
-- weak keys
local wk = setmetatable({}, {__mode = "k"})
do local k = {}; wk[k] = 1; wk["s"] = 2; wk[1] = 3 end
collectgarbage("collect")
local n = 0 for _ in pairs(wk) do n = n + 1 end
P("weak.k", n, wk.s, wk[1])
local wv = setmetatable({}, {__mode = "v"})
wv[1] = {}; wv[2] = "str"; wv[3] = 5; wv[4] = print; wv[5] = function() end
collectgarbage("collect")
P("weak.v", wv[1], wv[2], wv[3], wv[4] == print, wv[5])
local wkv = setmetatable({}, {__mode = "kv"})
do wkv[{}] = 1; wkv[1] = {}; wkv.x = "y" end
collectgarbage("collect")
n = 0 for _ in pairs(wkv) do n = n + 1 end
P("weak.kv", n, wkv.x)
-- ephemeron
local eph = setmetatable({}, {__mode = "k"})
do local k = {}; eph[k] = {ref = k} end
collectgarbage("collect")
n = 0 for _ in pairs(eph) do n = n + 1 end
P("weak.eph", n)
-- weak values with finalized objects
local wv2 = setmetatable({}, {__mode = "v"})
do wv2[1] = setmetatable({}, {__gc = function(o) log[#log+1] = "fin" end}) end
collectgarbage("collect")
P("weak.vfin", wv2[1], table.concat(log, " "))
log = {}
-- resurrected key in weak-keys table is cleared before finalizer? (values from weak-v cleared)
local wk2 = setmetatable({}, {__mode = "k"})
local res2
do local k = setmetatable({}, {__gc = function(o) res2 = o end}); wk2[k] = "val" end
collectgarbage("collect")
P("weak.kfin", res2 ~= nil, res2 and wk2[res2])
collectgarbage("collect")
P("weak.kfin2", res2 and wk2[res2])
-- mode changed later
local mlate = setmetatable({}, {})
do mlate[1] = {} end
getmetatable(mlate).__mode = "v"
collectgarbage("collect")
P("weak.late", mlate[1] == nil)
-- __gc runs at close? order of finalizers for objects created in sequence
log = {}
local keep = {}
for i = 1, 3 do keep[i] = mk("k" .. i) end
keep = nil
collectgarbage("collect")
P("gc.order_keep", table.concat(log, " "))
log = {}
-- finalizer creating new finalizable object
do setmetatable({}, {__gc = function() log[#log+1] = "outer"; mk("inner") end}) end
collectgarbage("collect")
P("gc.chain1", table.concat(log, " "))
collectgarbage("collect")
P("gc.chain2", table.concat(log, " "))
log = {}
-- finalizer sees object state
do local t = mk("state"); t.extra = 5 end
collectgarbage("collect")
P("gc.state", table.concat(log, " "))
collectgarbage("restart")
P("gc.isrunning", collectgarbage("isrunning"))
-- os.exit not used; remaining finalizers at close
setmetatable({}, {__gc = function() print("[gc.atclose] finalizer at state close") end})
