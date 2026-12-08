-- debug/getinfo_level.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- debug.getinfo at stack levels: names, what, currentline, istailcall, transfer, call contexts
local function GI(t, skip)
  if type(t) ~= "table" then return S(t) end
  local ks = {}
  for k in pairs(t) do if k ~= "func" and k ~= "activelines" then ks[#ks + 1] = k end end
  table.sort(ks)
  local o = {}
  for _, k in ipairs(ks) do o[#o + 1] = k .. "=" .. S(t[k]) end
  return table.concat(o, " ")
end
local function at(l, o) return GI(debug.getinfo(l + 1, o or "nSlt")) end
T("lv.1", function() return at(1) end)
T("lv.2", function() return at(2) end)
T("lv.3", function() return at(3) end)
T("lv.4", function() return at(4) end)
T("lv.5", function() return at(5) end)
T("lv.0", function() return GI(debug.getinfo(0, "nSlt")) end)
local function glob_like() return GI(debug.getinfo(1, "n")) end
T("nm.local", function() return glob_like() end)
gfn = function() return GI(debug.getinfo(1, "n")) end
T("nm.global", function() return gfn() end)
local tt = { f = function() return GI(debug.getinfo(1, "n")) end }
T("nm.field", function() return tt.f() end)
T("nm.method", function() return tt:f() end)
T("nm.fieldstr", function() return tt["f"]() end)
local nested = { a = { b = function() return GI(debug.getinfo(1, "n")) end } }
T("nm.nestedfield", function() return nested.a.b() end)
T("nm.tail", function() return (function() return gfn() end)() end)
T("nm.tailcall", function() local function g() return GI(debug.getinfo(1, "nt")) end; return g() end)
T("nm.tailcall2", function() local function g() return GI(debug.getinfo(2, "nSt")) end; local function h() return g() end; return (h()) end)
local up = function() return GI(debug.getinfo(1, "n")) end
T("nm.upvalue", function() return up() end)
T("nm.paren", function() return (up)() end)
T("nm.anon", function() return (function() return GI(debug.getinfo(1, "n")) end)() end)
T("nm.pcall", function() return select(2, pcall(function() return GI(debug.getinfo(1, "n")) end)) end)
T("nm.pcall2", function() return select(2, pcall(function() return GI(debug.getinfo(2, "nS")) end)) end)
local mt = {}
local function mm(name) return function(...) return GI(debug.getinfo(1, "n")) end end
for _, e in ipairs({ "__index", "__newindex", "__add", "__sub", "__mul", "__div", "__mod", "__pow", "__unm", "__idiv",
  "__band", "__bor", "__bxor", "__shl", "__shr", "__bnot", "__concat", "__len", "__eq", "__lt", "__le", "__call", "__close" }) do
  mt[e] = mm(e)
end
local res
mt.__newindex = function() res = GI(debug.getinfo(1, "n")) end
mt.__close = function() res = GI(debug.getinfo(1, "n")) end
local o1, o2 = setmetatable({}, mt), setmetatable({}, mt)
T("mm.index", function() return o1.x end)
T("mm.newindex", function() o1.x = 1; return res end)
T("mm.add", function() return o1 + 1 end)
T("mm.sub", function() return o1 - 1 end)
T("mm.mul", function() return o1 * 1 end)
T("mm.div", function() return o1 / 1 end)
T("mm.mod", function() return o1 % 1 end)
T("mm.pow", function() return o1 ^ 1 end)
T("mm.unm", function() return -o1 end)
T("mm.idiv", function() return o1 // 1 end)
T("mm.band", function() return o1 & 1 end)
T("mm.bor", function() return o1 | 1 end)
T("mm.bxor", function() return o1 ~ 1 end)
T("mm.shl", function() return o1 << 1 end)
T("mm.shr", function() return o1 >> 1 end)
T("mm.bnot", function() return ~o1 end)
T("mm.concat", function() return o1 .. "x" end)
T("mm.len", function() return #o1 end)
T("mm.eq", function() return o1 == o2 end)
T("mm.lt", function() return o1 < o2 end)
T("mm.le", function() return o1 <= o2 end)
T("mm.call", function() return o1() end)
T("mm.close", function() do local x <close> = o1 end; return res end)
T("mm.tostring", function() return tostring(setmetatable({}, { __tostring = function() return GI(debug.getinfo(1, "n")) end })) end)
T("mm.gc_level2", function() return o1.x and GI(debug.getinfo(2, "nS")) end)
T("hook.forloop", function() local r; for k in function() r = GI(debug.getinfo(1, "n")) end do end; return r end)
T("hook.sortcmp", function() local r; table.sort({ 2, 1 }, function(a, b) r = GI(debug.getinfo(1, "n")); return a < b end); return r end)
T("hook.gsub", function() local r; string.gsub("a", "a", function() r = GI(debug.getinfo(1, "n")) end); return r end)
T("hook.gsubC", function() local r; string.gsub("a", "a", function() r = GI(debug.getinfo(2, "nS")) end); return r end)
T("cframe.pcall", function() return select(2, pcall(function() return GI(debug.getinfo(2, "nSlt")) end)) end)
T("cframe.xpcall", function() return select(2, xpcall(function() return GI(debug.getinfo(2, "nSlt")) end, print)) end)
T("cframe.sort", function() local r; table.sort({ 2, 1 }, function(a, b) r = GI(debug.getinfo(2, "nSlt")); return a < b end); return r end)
T("transfer.r", function() local function f(a, b, c) return GI(debug.getinfo(1, "r")) end; return f(1, 2, 3) end)
T("currentline.multi", function()
  local a = 1
  local r = GI(debug.getinfo(1, "l"))
  return r
end)
T("varargs.u", function() local function f(a, ...) return GI(debug.getinfo(1, "u")) end; return f(1, 2, 3) end)
T("gi.self.nparams", function() return GI(debug.getinfo(1, "u")) end)
T("lv.count", function()
  local n = 0
  while debug.getinfo(n + 1, "l") do n = n + 1 end
  return n
end)
T("lv.what_all", function()
  local o, n = {}, 1
  while true do
    local i = debug.getinfo(n, "Sn")
    if not i then break end
    o[#o + 1] = i.what .. ":" .. tostring(i.name) .. ":" .. tostring(i.namewhat)
    n = n + 1
  end
  return table.concat(o, " ")
end)
T("lv.inC", function()
  local r
  local co = coroutine.wrap(function() r = GI(debug.getinfo(2, "nSl")) end)
  co()
  return r
end)
