-- debug/getinfo_co_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from getinfo_co.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- getinfo on coroutines: suspended in yield, dead by error, normal, fresh, running
local function GI(t)
  if type(t) ~= "table" then return S(t) end
  local ks = {}
  for k in pairs(t) do if k ~= "func" and k ~= "activelines" then ks[#ks + 1] = k end end
  table.sort(ks)
  local o = {}
  for _, k in ipairs(ks) do o[#o + 1] = k .. "=" .. S(t[k]) end
  return table.concat(o, " ")
end
local function levels(co, opt)
  local o = {}
  for l = 0, 6 do o[#o + 1] = l .. ":" .. GI(debug.getinfo(co, l, opt or "nSlt")) end
  return table.concat(o, " || ")
end
local co = coroutine.create(function(a, ...)
  local function inner(x) coroutine.yield(x) end
  inner(a)
  return 1
end)
coroutine.resume(co, 7)
coroutine.resume(co)
local ce = coroutine.create(function() local function bad() error("x") end; bad() end)
coroutine.resume(ce)
local ce2 = coroutine.create(function() local t = nil; return t.x end)
coroutine.resume(ce2)
local ce3 = coroutine.create(function() string.rep() end)
coroutine.resume(ce3)
local ce4 = coroutine.create(string.rep)
coroutine.resume(ce4)
local ce5 = coroutine.create(function() error({}) end)
coroutine.resume(ce5)
local ce6 = coroutine.create(function() local x <close> = setmetatable({}, { __close = function() end }); error("c") end)
coroutine.resume(ce6)
local cy = coroutine.create(coroutine.yield)
coroutine.resume(cy)
local cw = coroutine.create(function() return coroutine.wrap(function() coroutine.yield() end)() end)
T("co.err_args", function() return debug.getinfo(co) end)
T("co.err_args2", function() return debug.getinfo(co, "S") end)
