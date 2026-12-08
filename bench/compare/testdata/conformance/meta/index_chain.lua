-- meta/index_chain.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- __index / __newindex chains
local base = {a = 1}
local mid = setmetatable({b = 2}, {__index = base})
local top = setmetatable({}, {__index = mid})
P("idx.chain", top.a, top.b, top.c)
local fnidx = setmetatable({}, {__index = function(t, k) return k .. "!" end})
P("idx.fn", fnidx.x, fnidx[1])
local strchain = setmetatable({}, {__index = "abc"})
T("idx.str", function() return strchain.len end)
T("idx.str2", function() return strchain.nope end)
T("idx.num", function() return setmetatable({}, {__index = 5}).x end)
T("idx.bool", function() return setmetatable({}, {__index = true}).x end)
T("idx.callable", function() return setmetatable({}, {__index = setmetatable({}, {__call = function() return "called" end})}).x end)
T("idx.loop", function() local t = {}; setmetatable(t, {__index = t}); return t.x end)
T("idx.loop2", function() local a, b = {}, {}; setmetatable(a, {__index = b}); setmetatable(b, {__index = a}); return a.x end)
T("idx.deep", function()
  local t = {v = "deep"}
  for i = 1, 1999 do t = setmetatable({}, {__index = t}) end
  return t.v
end)
T("idx.deep2001", function()
  local t = {v = "deep"}
  for i = 1, 2001 do t = setmetatable({}, {__index = t}) end
  return t.v
end)
T("nidx.deep2000", function()
  local t = {}
  local inner = t
  for i = 1, 2000 do t = setmetatable({}, {__newindex = t}) end
  t.v = 1
  return rawget(inner, "v")
end)
T("nidx.deep2001", function()
  local t = {}
  for i = 1, 2001 do t = setmetatable({}, {__newindex = t}) end
  t.v = 1
end)
T("nidx.loop", function() local t = {}; setmetatable(t, {__newindex = t}); t.x = 1; return rawget(t, "x") end)
T("nidx.loop2", function() local a, b = {}, {}; setmetatable(a, {__newindex = b}); setmetatable(b, {__newindex = a}); a.x = 1 end)
T("nidx.chain", function() local store = {}; local t = setmetatable({}, {__newindex = setmetatable({}, {__newindex = store})}); t.k = 5; return store.k end)
T("nidx.fn", function() local log; local t = setmetatable({}, {__newindex = function(t, k, v) log = k .. "=" .. tostring(v) end}); t.q = 9; return log, rawget(t, "q") end)
T("nidx.existing", function() local t = setmetatable({q = 1}, {__newindex = error}); t.q = 2; return t.q end)
T("nidx.existnil", function() local t = setmetatable({q = 1}, {__newindex = function() error("NI") end}); t.q = nil; t.q = 3 end)
T("nidx.num", function() setmetatable({}, {__newindex = 5}).x = 1 end)
T("nidx.str", function() setmetatable({}, {__newindex = "s"}).x = 1 end)
T("nidx.nan", function() local t = setmetatable({}, {__newindex = {}}); t[0/0] = 1 end)
T("nidx.nil", function() local t = setmetatable({}, {__newindex = {}}); t[nil] = 1 end)
T("nidx.nanfn", function() local t = setmetatable({}, {__newindex = function(t, k) return k ~= k end}); t[0/0] = 1; return "ok" end)
T("idx.nanfn", function() local t = setmetatable({}, {__index = function(t, k) return k ~= k end}); return t[0/0] end)
T("idx.nilfn", function() local t = setmetatable({}, {__index = function(t, k) return k == nil end}); return t[nil] end)
T("idx.rawnil", function() local t = setmetatable({}, {__index = {}}); return t[nil] end)
T("idx.strmeta", function() local smt = getmetatable(""); return ("x").upper == string.upper, smt.__index == string end)
T("idx.strfield", function() return ("x").nope end)
T("idx.strnum", function() return ("x")[1] end)
T("idx.numidx", function() local n = 5; return n.x end)
T("idx.niltbl", function() local t = {}; return t.a.b end)
T("idx.nilglob", function() return undefinedglobal.x end)
T("idx.nilup", (function() local u; return function() return u.x end end)())
T("idx.nilconst", function() local c <const> = nil; return c.x end)
T("idx.nilmethod", function() local t = {}; return t:nomethod() end)
T("idx.nilmethod2", function() local t = {m = 1}; return t:m() end)
T("idx.nilstrkey", function() local t = {}; return t["k e y"].x end)
T("idx.nilintkey", function() local t = {}; return t[1].x end)
T("idx.bool", function() local b = true; return b.x end)
T("idx.boolfield", function() local t = {b = true}; return t.b.x end)
T("idx.fn", function() return print.x end)
T("idx.fn2", function() local t = {f = print}; return t.f.x end)
T("nidx.niltbl", function() local t = {}; t.a.b = 1 end)
T("nidx.nilglob", function() undefinedglobal.x = 1 end)
T("nidx.nilup", (function() local u; return function() u.x = 1 end end)())
T("nidx.str", function() local s = "x"; s.y = 1 end)
T("nidx.strlit", function() ("x").y = 1 end)
T("nidx.num", function() local n = 1; n[1] = 1 end)
T("nidx.upnum", (function() local n = 1; return function() n.k = 2 end end)())
T("idx.envnil", function() local _ENV = nil; return x end)
T("idx.envnum", function() local _ENV = 5; return x end)
T("nidx.envnil", function() local _ENV = nil; x = 1 end)
T("idx.envup", (function() local _ENV = {}; return function() return print.x end end)())
T("idx.envfield", function() local _ENV = {t = {}}; return t.a.b end)
T("idx.envglob_tbl", function() local _ENV = setmetatable({}, {__index = function(_, k) return nil end}); return y.z end)
