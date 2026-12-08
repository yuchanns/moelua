-- loadpkg/package_misc_rc22.lua: cases that differ from C Lua 5.5.1 for RC22 (package library defaults and registry layout).
-- Split from package_misc.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- package table details
T("pm.require.upvalue", function() return debug.getupvalue(require, 1) end)
T("pm.require.info", function() local i = debug.getinfo(require, "Su"); return i.what, i.source, i.short_src, i.nups, i.nparams, i.isvararg end)
T("pm.searcher.info", function() local i = debug.getinfo(package.searchers[2], "Su"); return i.what, i.nups end)
T("pm.loadlib.err", function() local a, b, c = package.loadlib("./does_not_exist_lib.so", "luaopen_x"); return a, c end)
T("pm.require.setpath.number", function()
  local p = package.path; package.path = 12; local r = table.pack(pcall(require, "zzq")); package.path = p; return r[2]
end)
T("pm.require.errfmt", function()
  table.insert(package.searchers, 1, function(n) return 1.5 end)
  local r = table.pack(pcall(require, "zzf")); table.remove(package.searchers, 1); return r[2]
end)
