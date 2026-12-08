-- loadpkg/package_misc.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- package table details
T("pm.config.lines", function() local t = {} for l in package.config:gmatch("[^\n]*") do t[#t+1] = l end; return table.concat(t, "|") end)
T("pm.path.type", function() return type(package.path), type(package.cpath) end)
T("pm.searchers.types", function() local t = {} for i, s in ipairs(package.searchers) do t[i] = type(s) end; return table.concat(t, ",") end)
T("pm.loaded.is.registry", function() return debug.getregistry()._LOADED == package.loaded end)
T("pm.preload.is.registry", function() return debug.getregistry()._PRELOAD == package.preload end)
T("pm.loadlib.badtype", function() return package.loadlib({}, "x") end)
T("pm.loadlib.badtype2", function() return package.loadlib("x", {}) end)
T("pm.searchpath.longname", function() return package.searchpath(string.rep("m", 300), "./?.lua") end)
T("pm.searchpath.many", function() local p = {} for i = 1, 50 do p[i] = "./d" .. i .. "/?.lua" end; local a, b = package.searchpath("x", table.concat(p, ";")); local n = 0 for _ in b:gmatch("no file") do n = n + 1 end; return a, n end)
T("pm.searchpath.semi.only", function() return package.searchpath("a", ";") end)
T("pm.searchpath.dirsep", function() return package.searchpath("a.b.c", "?", ".", "/") end)
T("pm.searchpath.seplong", function() return package.searchpath("a::b", "?", "::", "#") end)
T("pm.searchpath.repl.pct", function() return package.searchpath("a.b", "?", ".", "%") end)
T("pm.searchpath.repl.pct1", function() return package.searchpath("a.b", "?", ".", "%1") end)
T("pm.require.searchers.holes", function()
  local s = package.searchers; package.searchers = { s[1], nil, s[2] }; local r = table.pack(pcall(require, "zzh")); package.searchers = s; return r[2]
end)
T("pm.require.searcher.yield", function()
  table.insert(package.searchers, 1, function(n) if n == "yy" then coroutine.yield("in searcher") end end)
  local co = coroutine.create(function() return pcall(require, "yy") end)
  local r = table.pack(coroutine.resume(co)); table.remove(package.searchers, 1); return r[1], r[2], r[3]
end)
T("pm.require.recursive.preload", function()
  local depth = 0
  package.preload.rec = function() depth = depth + 1; if depth < 3 then return require("rec") end; return depth end
  return require("rec"), depth
end)
