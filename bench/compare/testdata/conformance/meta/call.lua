-- meta/call.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- __call chains and depth
local function mkcall(f) return setmetatable({}, {__call = f}) end
local c1 = mkcall(function(self, ...) return select("#", ...), ... end)
P("call.args", c1(1, 2, 3))
P("call.noargs", c1())
local c2 = mkcall(c1)
P("call.chain2", c2("a"))
local cur = function(...) return select("#", ...) end
for i = 1, 5 do cur = mkcall(cur) end
P("call.chain5", cur("x"))
T("call.depth", function()
  local f = function(...) return select("#", ...) end
  for i = 1, 300 do f = mkcall(f) end
  return f()
end)
T("call.depth_find", function()
  local last
  for n = 1, 400 do
    local f = function(...) return select("#", ...) end
    for i = 1, n do f = mkcall(f) end
    local ok, r = pcall(f)
    if not ok then return n, r end
    last = r
  end
  return "noerr", last
end)
T("call.notcallable", function() local x = setmetatable({}, {__call = 1}); return x() end)
T("call.notcallable2", function() local x = setmetatable({}, {}); return x() end)
T("call.loop", function() local x = setmetatable({}, {}); getmetatable(x).__call = x; return x() end)
T("call.err.local", function() local f; f() end)
T("call.err.global", function() undefinedfn() end)
T("call.err.field", function() local t = {}; t.f() end)
T("call.err.field2", function() local t = {a = {}}; t.a.b() end)
T("call.err.method", function() local t = {}; t:m() end)
T("call.err.methodstr", function() local s = "x"; s:nomethod() end)
T("call.err.upval", (function() local u; return function() u() end end)())
T("call.err.num", function() local n = 5; n() end)
T("call.err.str", function() ("x")() end)
T("call.err.tbl", function() ({})() end)
T("call.err.ret", function() local function f() end; f()() end)
T("call.err.idx", function() local t = {}; t[1]() end)
T("call.err.idxstr", function() local t = {}; t["a b"]() end)
T("call.err.const", function() local c <const> = 5; c() end)
T("call.err.constnil", function() local c <const> = nil; c() end)
T("call.err.constbool", function() local c <const> = true; c() end)
T("call.err.conststr", function() local c <const> = "str"; c() end)
T("call.err.envfield", function() local _ENV = {x = {}}; x.y() end)
T("call.err.envglob", function() local _ENV = {}; zz() end)
T("call.err.upenv", (function() local t = {}; return function() t.q() end end)())
T("call.err.tailcall", function() local f; return f() end)
T("call.err.tailmethod", function() local t = {}; return t:nm() end)
T("call.err.vararg", function(...) local a = ...; a() end)
T("call.err.param", function(p) p() end)
T("call.err.paramfield", function(p) p.x() end, {})
T("call.tail_mm", function() return mkcall(function(self, a) return a * 2 end)(21) end)
T("call.self", function() local c = mkcall(function(self) return getmetatable(self) ~= nil end); return c() end)
T("call.pcall_mm", function() return pcall(mkcall(function(self, a) return a end), 7) end)
T("call.xpcall_mm", function() return xpcall(mkcall(function(self, a) return a end), print, 8) end)
T("call.coro_mm", function() return coroutine.wrap(mkcall(function(self, a) return a end))(9) end)
T("call.sort_mm", function() local t = {2, 1}; table.sort(t, mkcall(function(self, a, b) return a < b end)); return t[1] end)
T("call.gsub_mm", function() return ("ab"):gsub(".", mkcall(function(self, c) return c:upper() end)) end)
T("call.mm_chain_tostring", function() return tostring(setmetatable({}, {__tostring = mkcall(function() return "X" end)})) end)
T("call.mm_index_callable", function() return setmetatable({}, {__index = mkcall(function(self, t, k) return k end)}).zz end)
T("call.mm_add_callable", function() return setmetatable({}, {__add = mkcall(function(self, a, b) return "added" end)}) + 1 end)
