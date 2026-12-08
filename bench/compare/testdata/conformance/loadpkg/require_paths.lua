-- loadpkg/require_paths.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- require message formatting across path configurations, init.lua, nested dirs
local function wr(n, s) local f = assert(io.open(n, "w")); f:write(s); f:close() end
package.cpath = ""
T("rp.cpath.empty.missing", function() package.path = "./?.lua"; return require("nm1") end)
T("rp.path.empty.missing", function() package.path = ""; package.cpath = ""; return require("nm2") end)
T("rp.path.many", function() package.path = "./?.lua;./?/init.lua;./lib/?.lua;?.txt"; package.cpath = "./?.so;./?.dylib"; return require("nm3") end)
T("rp.path.dotted", function() package.path = "./?.lua"; package.cpath = "./?.so"; return require("pkg.sub.mod") end)
T("rp.path.dotted.trailing", function() return require("pkg.") end)
T("rp.path.dotted.leading", function() return require(".pkg") end)
T("rp.path.dashed", function() return require("a-b") end)
T("rp.path.dashed2", function() return require("x-a.b") end)
T("rp.path.empty.name", function() return require("") end)
T("rp.path.sem", function() package.path = ";;./?.lua;;"; return require("nm4") end)
T("rp.path.tpl", function() package.path = "./a?b?c.lua"; package.cpath = ""; return require("nm5") end)
T("rp.dir", function()
  os.execute = nil
  package.path = "./?.lua;./?/init.lua"; package.cpath = ""
  wr("rp_init.lua", "return 'top:' .. (...) .. ':' .. select(2, ...)")
  local r = table.pack(require("rp_init"))
  os.remove("rp_init.lua"); return r[1], r[2]
end)
T("rp.searchpath.dir", function() return package.searchpath(".", "./?") end)
T("rp.searchpath.nl", function() return package.searchpath("x", "a?;b?;c?") end)
T("rp.msg.full", function()
  package.path = "./?.lua"; package.cpath = "./?.so"
  local ok, e = pcall(require, "zz_missing")
  local lines = {} for l in e:gmatch("[^\n]+") do lines[#lines+1] = l end
  return #lines, e
end)
T("rp.loadfile.syntax", function() wr("rp_syn.lua", "x = = 2"); local r = table.pack(loadfile("rp_syn.lua")); os.remove("rp_syn.lua"); return r[1], r[2] end)
T("rp.loadfile.env", function() wr("rp_env.lua", "return v"); local r = loadfile("rp_env.lua", "t", { v = 3 })(); os.remove("rp_env.lua"); return r end)
T("rp.loadfile.modeb", function() wr("rp_mb.lua", "return 1"); local r = table.pack(loadfile("rp_mb.lua", "b")); os.remove("rp_mb.lua"); return r[1], r[2] end)
T("rp.loadfile.shebang", function() wr("rp_sb.lua", "#!/usr/bin/lua\nreturn 11"); local r = loadfile("rp_sb.lua")(); os.remove("rp_sb.lua"); return r end)
T("rp.loadfile.bom", function() wr("rp_bom.lua", "\239\187\191return 12"); local r = loadfile("rp_bom.lua")(); os.remove("rp_bom.lua"); return r end)
T("rp.loadfile.bomsb", function() wr("rp_bs.lua", "\239\187\191#comment\nreturn 13"); local r = loadfile("rp_bs.lua")(); os.remove("rp_bs.lua"); return r end)
T("rp.loadfile.bin", function() wr("rp_bin.luac", string.dump(function() return 14 end)); local r = loadfile("rp_bin.luac")(); os.remove("rp_bin.luac"); return r end)
T("rp.loadfile.binsb", function() wr("rp_binsb.luac", "#!x\n" .. string.dump(function() return 15 end)); local r = table.pack(loadfile("rp_binsb.luac")); os.remove("rp_binsb.luac"); return type(r[1]), r[2] end)
T("rp.loadfile.bin.t", function() wr("rp_bt.luac", string.dump(function() return 16 end)); local r = table.pack(loadfile("rp_bt.luac", "t")); os.remove("rp_bt.luac"); return r[1], r[2] end)
T("rp.loadfile.errsrc", function() wr("rp_es.lua", "\n\nerror('at3')"); local r = table.pack(pcall(loadfile("rp_es.lua"))); os.remove("rp_es.lua"); return r[1], r[2] end)
T("rp.loadfile.runtimeinfo", function() wr("rp_ri.lua", "return debug.getinfo(1,'S')"); local i = loadfile("rp_ri.lua")(); os.remove("rp_ri.lua"); return i.source, i.short_src, i.what end)
T("rp.dofile.ret", function() wr("rp_dr.lua", "return 1, 2, ..."); local r = table.pack(dofile("rp_dr.lua")); os.remove("rp_dr.lua"); return r.n, r[1], r[2], r[3] end)
T("rp.dofile.err", function() wr("rp_de.lua", "error('de', 0)"); local r = table.pack(pcall(dofile, "rp_de.lua")); os.remove("rp_de.lua"); return r[1], r[2] end)
T("rp.dofile.syntax", function() wr("rp_ds.lua", "end"); local r = table.pack(pcall(dofile, "rp_ds.lua")); os.remove("rp_ds.lua"); return r[1], r[2] end)
T("rp.loadfile.empty", function() wr("rp_em.lua", ""); local r = table.pack(loadfile("rp_em.lua")()); os.remove("rp_em.lua"); return r.n end)
T("rp.loadfile.onlysb", function() wr("rp_os.lua", "#!only"); local r = table.pack(loadfile("rp_os.lua")()); os.remove("rp_os.lua"); return r.n end)
T("rp.loadfile.longname", function() local n = string.rep("q", 70) .. ".lua"; wr(n, "error('ln')"); local r = table.pack(pcall(loadfile(n))); os.remove(n); return r[2] end)
T("rp.loadfile.synlong", function() local n = string.rep("w", 70) .. ".lua"; wr(n, "x = = 1"); local r = table.pack(loadfile(n)); os.remove(n); return r[2] end)
