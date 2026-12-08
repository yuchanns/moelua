-- loadpkg/require_more.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- require: second result, loader data, re-entrancy, package.loaded manipulation
package.path = "./?.lua"; package.cpath = ""
local function wr(n, s) local f = assert(io.open(n, "w")); f:write(s); f:close() end
wr("rm_a.lua", "return {args = {...}, n = select('#', ...)}")
wr("rm_b.lua", "package.loaded[...] = 'set by module'; return nil")
wr("rm_c.lua", "package.loaded[...] = 'set'; return 'returned'")
wr("rm_d.lua", "return nil, 'second'")
wr("rm_e.lua", "local t = setmetatable({}, {__tostring = function() return 'T' end}); return t")
wr("rm_f.lua", "error(setmetatable({}, {__tostring = function() return 'ETS' end}))")
wr("rm_g.lua", "error()")
wr("rm_h.lua", "error(nil)")
wr("rm_i.lua", "error('lvl2', 2)")
wr("rm_j.lua", "local x = nil; return x.y")
wr("rm_k.lua", "return require('rm_k_missing')")
T("rm.a", function() local m, d = require("rm_a"); return m.n, m.args[1], m.args[2], d end)
T("rm.b", function() return require("rm_b") end)
T("rm.c", function() return require("rm_c") end)
T("rm.c.loaded", function() return package.loaded.rm_c end)
T("rm.d", function() return require("rm_d") end)
T("rm.e", function() return tostring(require("rm_e")) end)
T("rm.f", function() local ok, e = pcall(require, "rm_f"); return ok, tostring(e) end)
T("rm.g", function() return require("rm_g") end)
T("rm.h", function() return require("rm_h") end)
T("rm.i", function() return require("rm_i") end)
T("rm.j", function() return require("rm_j") end)
T("rm.k", function() return require("rm_k") end)
T("rm.preload.data", function() package.preload.pd = function(...) return select("#", ...), ... end; return require("pd") end)
T("rm.preload.data2", function() return select(2, require("pd")) end)
T("rm.preload.nil", function() package.preload.pn = function() end; return require("pn") end)
T("rm.preload.false", function() package.preload.pfa = function() return false end; return require("pfa") end)
T("rm.unload.reload", function() package.loaded.rm_a = nil; local m, d = require("rm_a"); return m.n, d end)
T("rm.loaded.meta", function() local l = package.loaded; setmetatable(l, { __index = function(_, k) if k == "virt" then return "VV" end end }); local r = table.pack(pcall(require, "virt")); setmetatable(l, nil); return r[1], r[2] end)
T("rm.preload.meta", function() local p = package.preload; package.preload = setmetatable({}, { __index = function(_, k) return function() return "PM:" .. k end end }); local r = table.pack(pcall(require, "zz")); package.preload = p; return r[1], r[2] end)
T("rm.preload.nontable", function() local p = package.preload; package.preload = 1; local r = table.pack(pcall(require, "zz9")); package.preload = p; return r[1], r[2] end)
T("rm.searchers.meta", function() local s = package.searchers; package.searchers = setmetatable({}, { __index = function(_, i) if i == 1 then return function() return function() return "SM" end end end end }); local r = table.pack(pcall(require, "zz8")); package.searchers = s; return r[1], r[2] end)
T("rm.searchers.nonfn", function() local s = package.searchers; package.searchers = { 5 }; local r = table.pack(pcall(require, "zz7")); package.searchers = s; return r[1], r[2] end)
T("rm.searcher.loaderdata.nil", function()
  table.insert(package.searchers, 1, function(n) if n == "ld" then return function(a, b) return select("#", a, b), b end end end)
  local r = table.pack(require("ld")); table.remove(package.searchers, 1); return r[1], r[2]
end)
T("rm.searcher.loader.nonfn", function()
  table.insert(package.searchers, 1, function(n) if n == "lnf" then return 42 end end)
  local r = table.pack(pcall(require, "lnf")); table.remove(package.searchers, 1); return r[1], r[2]
end)
T("rm.searcher.loader.callable", function()
  table.insert(package.searchers, 1, function(n) if n == "lc" then return setmetatable({}, { __call = function(self, a, b) return "called:" .. a end }), "dd" end end)
  local r = table.pack(pcall(require, "lc")); table.remove(package.searchers, 1); return r[1], r[2], r[3]
end)
T("rm.searcher.multiplemsgs", function()
  table.insert(package.searchers, 1, function(n) return "\n\tA" end)
  table.insert(package.searchers, 1, function(n) return "\n\tB" end)
  local r = table.pack(pcall(require, "mm")); table.remove(package.searchers, 1); table.remove(package.searchers, 1); return r[2]
end)
T("rm.searcher.tblmsg", function()
  table.insert(package.searchers, 1, function(n) return {} end)
  local r = table.pack(pcall(require, "tm")); table.remove(package.searchers, 1); return r[2]
end)
T("rm.searcher.nummsg", function()
  table.insert(package.searchers, 1, function(n) return nil, 1 end)
  local r = table.pack(pcall(require, "nm")); table.remove(package.searchers, 1); return r[2]
end)
T("rm.searcher.secondarg", function()
  local got
  table.insert(package.searchers, 1, function(...) got = select("#", ...) end)
  pcall(require, "sa"); table.remove(package.searchers, 1); return got
end)
T("rm.lua.searcher.data", function() return select(2, package.searchers[2]("rm_a")) end)
T("rm.lua.searcher.call", function() local l, d = package.searchers[2]("rm_a"); local m = l("X", d); return m.n, m.args[1], m.args[2] end)
T("rm.preload.searcher.data", function() return select(2, package.searchers[1]("pd")) end)
T("rm.preload.searcher.miss", function() return package.searchers[1]("nopre") end)
T("rm.require.in.coroutine", function() return coroutine.wrap(function() return require("rm_c") end)() end)
T("rm.require.yield", function()
  package.preload.py = function() coroutine.yield("Y"); return "after" end
  local co = coroutine.create(function() return require("py") end)
  local r1 = table.pack(coroutine.resume(co)); local r2 = table.pack(coroutine.resume(co))
  return r1[1], r1[2], r2[1], r2[2], r2[3]
end)
for _, c in ipairs { "a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k" } do os.remove("rm_" .. c .. ".lua") end
