-- loadpkg/dump_debug.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- debug info visible after dump/strip: tracebacks, getinfo fields, local names
local function src()
  return [[
local a = 1
local function inner(x)
  local y = x + a
  error("in inner " .. y)
end
return function(z) inner(z) end
]]
end
local f = load(src(), "=orig")
local full = load(string.dump(f))
local strip = load(string.dump(f, true))
local function tb(g) local ok, e = xpcall(g, debug.traceback, 1); return (e:gsub("\n", " | ")) end
T("dd.orig.err", function() return pcall(f(), 1) end)
T("dd.full.upnil", function() return pcall(full) end)
T("dd.full.err", function() return pcall(f, 1) end)
T("dd.strip.run", function() return pcall(strip) end)
T("dd.full.tb", function() return tb(full) end)
T("dd.strip.tb", function() return tb(strip) end)
local g = function(a, b, ...) local c = 1; error("G") end
local gf = load(string.dump(g)); local gs = load(string.dump(g, true))
T("dd.g.full", function() return pcall(gf, 1, 2) end)
T("dd.g.strip", function() return pcall(gs, 1, 2) end)
T("dd.g.full.tb", function() return tb(gf) end)
T("dd.g.strip.tb", function() return tb(gs) end)
for _, w in ipairs { "S", "l", "u", "t", "r", "n" } do
  T("dd.info.full." .. w, function() local i = debug.getinfo(gf, w); local k = {} for n, v in pairs(i) do if type(v) ~= "function" and type(v) ~= "table" then k[#k+1] = n .. "=" .. tostring(v) end end; table.sort(k); return table.concat(k, " ") end)
  T("dd.info.strip." .. w, function() local i = debug.getinfo(gs, w); local k = {} for n, v in pairs(i) do if type(v) ~= "function" and type(v) ~= "table" then k[#k+1] = n .. "=" .. tostring(v) end end; table.sort(k); return table.concat(k, " ") end)
end
T("dd.lines.full", function() local i = debug.getinfo(gf, "L"); local t = {} for k in pairs(i.activelines) do t[#t+1] = k end; table.sort(t); return table.concat(t, ",") end)
T("dd.lines.strip", function() local i = debug.getinfo(gs, "L"); return type(i.activelines), i.activelines and next(i.activelines) end)
T("dd.locals.full", function() local t = {} local i = 1 while true do local n = debug.getlocal(gf, i); if not n then break end; t[#t+1] = n; i = i + 1 end; return table.concat(t, ",") end)
T("dd.locals.strip", function() local t = {} local i = 1 while true do local n = debug.getlocal(gs, i); if not n then break end; t[#t+1] = tostring(n); i = i + 1 end; return table.concat(t, ",") end)
T("dd.upname.strip", function() local u = 1; local h = function() return u end; return debug.getupvalue(load(string.dump(h, true)), 1) end)
T("dd.err.field.strip", function() local h = function() local t = {}; return t.x.y end; return pcall(load(string.dump(h, true))) end)
T("dd.err.upv.strip", function() local h = function() return math.nosuch() end; return pcall(load(string.dump(h, true))) end)
T("dd.err.upv.full", function() local h = function() return math.nosuch() end; return pcall(load(string.dump(h))) end)
T("dd.err.arith.strip", function() local h = function(a) return a + 1 end; return pcall(load(string.dump(h, true)), {}) end)
T("dd.err.arith.full", function() local h = function(a) return a + 1 end; return pcall(load(string.dump(h)), {}) end)
T("dd.err.concat.strip", function() local h = function(a) return "x" .. a end; return pcall(load(string.dump(h, true)), {}) end)
T("dd.err.call.strip", function() local h = function(a) return a() end; return pcall(load(string.dump(h, true)), 1) end)
T("dd.err.call.full", function() local h = function(a) return a() end; return pcall(load(string.dump(h)), 1) end)
T("dd.err.method.strip", function() local h = function(a) return a:m() end; return pcall(load(string.dump(h, true)), {}) end)
T("dd.err.global.strip", function() local h = function() return undefinedglobal() end; return pcall(load(string.dump(h, true))) end)
T("dd.err.global.full", function() local h = function() return undefinedglobal() end; return pcall(load(string.dump(h))) end)
T("dd.hook.strip", function()
  local t = {}
  debug.sethook(function(e, l) t[#t+1] = e .. ":" .. tostring(l) end, "l")
  gs = gs; pcall(gs, 1, 2)
  debug.sethook()
  return table.concat(t, " ")
end)
T("dd.error.strip", function() return pcall(load(string.dump(function() error("EX") end, true))) end)
T("dd.error.strip.lvl2", function() local h = load(string.dump(function() local function i() error("EX", 2) end; i() end, true)); return pcall(h) end)
T("dd.error.strip.tbl", function() return pcall(load(string.dump(function() error({}) end, true))) end)
T("dd.assert.strip", function() return pcall(load(string.dump(function() assert(false, "A") end, true))) end)
T("dd.error.lvl2.fromstrip", function() local lf = function() error("L2", 2) end; local h = load(string.dump(function(f) f() end, true)); return pcall(h, lf) end)
T("dd.where.debugtb", function() local h = load(string.dump(function() return debug.traceback("m", 1) end, true)); return (h():gsub("\n", " | ")) end)
