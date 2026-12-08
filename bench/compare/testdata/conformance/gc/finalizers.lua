-- gc/finalizers.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- __gc finalizer order, resurrection, errors, late __gc, closing state
local log = {}
local function L(s) log[#log + 1] = s end
local function flush(id) P(id, table.concat(log, " ")); log = {} end
do
  for i = 1, 5 do setmetatable({}, { __gc = function() L("f" .. i) end }) end
  collectgarbage(); collectgarbage()
end
flush("fin.order5")
do
  local a = setmetatable({}, { __gc = function() L("A") end })
  local b = setmetatable({ a = a }, { __gc = function() L("B") end })
  a, b = nil, nil
  collectgarbage()
end
flush("fin.refchain")
do
  local mt = { __gc = function(o) L("x" .. o.id) end }
  local objs = {} for i = 1, 10 do objs[i] = setmetatable({ id = i }, mt) end
  for i = 1, 10, 2 do objs[i] = nil end
  collectgarbage()
  flush("fin.odd")
  objs = nil; collectgarbage()
end
flush("fin.even")
do
  local t = {}
  setmetatable(t, {})
  getmetatable(t).__gc = function() L("late") end
  t = nil; collectgarbage()
end
flush("fin.latefield")
do
  local mt = {}
  local t = setmetatable({}, mt)
  mt.__gc = function() L("late2") end
  t = nil; collectgarbage()
  flush("fin.latefield2")
  local mt2 = { __gc = true }
  local t2 = setmetatable({}, mt2)
  mt2.__gc = function() L("marked") end
  t2 = nil; collectgarbage()
end
flush("fin.markedtrue")
do
  setmetatable({}, { __gc = 42 })
  setmetatable({}, { __gc = "str" })
  setmetatable({}, { __gc = {} })
  collectgarbage()
end
flush("fin.nonfunc")
do
  setmetatable({}, { __gc = setmetatable({}, { __call = function() L("callable") end }) })
  collectgarbage()
end
flush("fin.callable")
local saved
do
  setmetatable({ name = "R" }, { __gc = function(o) L("res:" .. o.name); saved = o end })
  collectgarbage()
end
flush("fin.resurrect")
T("fin.resurrect.val", function() return saved and saved.name end)
T("fin.resurrect.mt", function() return getmetatable(saved) ~= nil end)
do saved = nil; collectgarbage(); collectgarbage() end
flush("fin.resurrect.again")
do
  setmetatable({}, { __gc = function() error("in gc") end })
  local ok = pcall(collectgarbage)
  L(tostring(ok))
end
flush("fin.error")
do
  setmetatable({}, { __gc = function() error({}) end })
  L(tostring(pcall(collectgarbage)))
end
flush("fin.errortbl")
do
  setmetatable({}, { __gc = function() L("g1"); collectgarbage() ; L("g1end") end })
  collectgarbage()
end
flush("fin.nestedcollect")
do
  setmetatable({}, { __gc = function() L("mk"); setmetatable({}, { __gc = function() L("child") end }) end })
  collectgarbage(); L("|"); collectgarbage()
end
flush("fin.createingc")
do
  local co = coroutine.create(function() setmetatable({}, { __gc = function() L("cogc") end }); coroutine.yield() end)
  coroutine.resume(co); co = nil; collectgarbage(); collectgarbage()
end
flush("fin.incoro")
do
  local t = setmetatable({}, { __gc = function() L("yield:" .. tostring(coroutine.isyieldable())) end })
  t = nil; collectgarbage()
end
flush("fin.yieldable")
do
  local co = coroutine.wrap(function()
    setmetatable({}, { __gc = function() L("gcinco:" .. tostring(coroutine.isyieldable())) end })
    collectgarbage()
  end)
  co()
end
flush("fin.gcfromcoro")
do
  local mt = { __gc = function(o) L("s" .. o[1]) end }
  local t = {} for i = 1, 3 do t[i] = setmetatable({ i }, mt) end
  mt.__gc = function(o) L("changed" .. o[1]) end
  t = nil; collectgarbage()
end
flush("fin.mtchanged")
do
  local mt = { __gc = function(o) L("r" .. o[1]) end }
  local t = {} for i = 1, 3 do t[i] = setmetatable({ i }, mt) end
  mt.__gc = nil
  t = nil; collectgarbage()
end
flush("fin.mtremoved")
do
  local o = setmetatable({}, { __gc = function() L("reset") end })
  setmetatable(o, nil); o = nil; collectgarbage()
end
flush("fin.mtnil")
do
  local o = setmetatable({}, { __gc = function() L("first") end })
  setmetatable(o, { __gc = function() L("second") end }); o = nil; collectgarbage()
end
flush("fin.mtreplaced")
do
  local mt = { __gc = function() L("ud") end }
  local s = setmetatable({}, mt); s = nil
  collectgarbage("stop"); collectgarbage("step"); L("stepped"); collectgarbage("restart"); collectgarbage()
end
flush("fin.stopstep")
do
  local w = setmetatable({}, { __mode = "k" })
  local o = setmetatable({}, { __gc = function(o) L("inweak:" .. tostring(w[o] ~= nil)) end })
  w[o] = true; o = nil; collectgarbage(); L("after:" .. tostring(next(w) ~= nil)); collectgarbage(); L("after2:" .. tostring(next(w) ~= nil))
end
flush("fin.weakkey")
do
  local w = setmetatable({}, { __mode = "v" })
  local o = setmetatable({}, { __gc = function(o) L("inweakv:" .. tostring(w[1] ~= nil)) end })
  w[1] = o; o = nil; collectgarbage(); L("afterv:" .. tostring(w[1] ~= nil))
end
flush("fin.weakval")
do
  local t = setmetatable({}, { __gc = function(o) L("closeeq:" .. tostring(o.x)) end, __close = function(o) o.x = "closed" end })
  do local c <close> = t end
  t = nil; collectgarbage()
end
flush("fin.close")
do
  local str = setmetatable({}, { __gc = function() L(tostring(collectgarbage("isrunning"))) end })
  str = nil; collectgarbage()
end
flush("fin.isrunning")
do
  local n = 0
  for i = 1, 100 do setmetatable({}, { __gc = function() n = n + 1 end }) end
  collectgarbage(); collectgarbage(); L(tostring(n))
end
flush("fin.count100")
do
  collectgarbage("generational")
  for i = 1, 3 do setmetatable({}, { __gc = function() L("gen" .. i) end }) end
  collectgarbage(); collectgarbage("incremental")
end
flush("fin.gen")
setmetatable({}, { __gc = function() print("[fin.atexit] ran") end })
setmetatable({}, { __gc = function() print("[fin.atexit2] ran") end })
_G.keepalive = setmetatable({}, { __gc = function() print("[fin.atexit3] global ran") end })
