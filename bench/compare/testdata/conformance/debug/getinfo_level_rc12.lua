-- debug/getinfo_level_rc12.lua: cases that differ from C Lua 5.5.1 for RC12 (C frames for natives that call Lua, (C temporary), transfer info).
-- Split from getinfo_level.lua; sibling cases live in adjacent scripts.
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
local function glob_like() return GI(debug.getinfo(1, "n")) end
gfn = function() return GI(debug.getinfo(1, "n")) end
local tt = { f = function() return GI(debug.getinfo(1, "n")) end }
local nested = { a = { b = function() return GI(debug.getinfo(1, "n")) end } }
local up = function() return GI(debug.getinfo(1, "n")) end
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
T("mm.pairs", function() local r; pairs(setmetatable({}, { __pairs = function() r = GI(debug.getinfo(1, "n")); return next, {} end })); return r end)
