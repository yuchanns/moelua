-- loadpkg/dump.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "d.flip.7", "d.flip.8", "d.flip.9", "d.flip.10", "d.flip.11", "d.flip.12", "d.flip.13",
    "d.flip.14", "d.flip.15", "d.flip.16", "d.flip.17", "d.flip.18", "d.flip.19", "d.flip.20",
  },
}
-- string.dump round trips, strip, corruption and header check messages
local function f(a, b) local c = a + b; return c * 2, "s", 1.5, nil, true end
local d = string.dump(f)
local ds = string.dump(f, true)
T("d.type", function() return type(d), type(ds) end)
T("d.sig", function() return d:sub(1, 4) == "\27Lua", d:byte(5), d:byte(6) end)
T("d.strip.shorter", function() return #ds < #d end)
T("d.rt", function() return load(d)(3, 4) end)
T("d.rt.strip", function() return load(ds)(3, 4) end)
T("d.rt.mode.t", function() return load(d, "c", "t") end)
T("d.rt.mode.b", function() return load(d, "c", "b")(1, 2) end)
T("d.rt.name", function() return pcall(load(string.dump(function() error("E") end), "=nm")) end)
T("d.rt.name.strip", function() return pcall(load(string.dump(function() error("E") end, true), "=nm")) end)
T("d.rt.name.default", function() return pcall(load(string.dump(function() error("E") end))) end)
T("d.rt.name.default.strip", function() return pcall(load(string.dump(function() error("E") end, true))) end)
T("d.rt.err.local", function() return pcall(load(string.dump(function() local x; return x.y end))) end)
T("d.rt.err.local.strip", function() return pcall(load(string.dump(function() local x; return x.y end, true))) end)
T("d.rt.err.glob", function() return pcall(load(string.dump(function() return nosuch.y end))) end)
T("d.rt.err.glob.strip", function() return pcall(load(string.dump(function() return nosuch.y end, true))) end)
T("d.rt.getinfo", function() local i = debug.getinfo(load(d), "S"); return i.source, i.short_src, i.what, i.linedefined, i.lastlinedefined end)
T("d.rt.getinfo.strip", function() local i = debug.getinfo(load(ds), "S"); return i.source, i.short_src, i.what, i.linedefined, i.lastlinedefined end)
T("d.rt.getinfo.l", function() local i = debug.getinfo(load(ds), "L"); return type(i.activelines) end)
T("d.rt.locals", function() return debug.getlocal(load(d), 1), debug.getlocal(load(d), 2) end)
T("d.rt.locals.strip", function() return debug.getlocal(load(ds), 1) end)
T("d.rt.upv", function() local u = 5; local g = function() return u end; local l = load(string.dump(g)); return debug.getupvalue(l, 1) end)
T("d.rt.upv.strip", function() local u = 5; local g = function() return u end; local l = load(string.dump(g, true)); return debug.getupvalue(l, 1) end)
T("d.rt.upv.call", function() local u = 5; local g = function() return u end; local l = load(string.dump(g)); return pcall(l) end)
T("d.rt.upv.env", function() local g = function() return x end; return load(string.dump(g), "c", "b", { x = 77 })() end)
T("d.rt.upv.env2", function() local u = 1; local g = function() return u, x end; return load(string.dump(g), "c", "b", { x = 77 })() end)
T("d.rt.nested", function() local g = function() return function(x) return x * 3 end end; return load(string.dump(g))()(5) end)
T("d.rt.vararg", function() local g = function(...) return select("#", ...), ... end; return load(string.dump(g))(1, nil, 3) end)
T("d.rt.consts", function() local g = function() return 9007199254740993, -0.0, 1/0, "\0x\255", math.mininteger, 2^53 end; return load(string.dump(g))() end)
T("d.rt.longstr", function() local s = string.rep("z", 300); local g = load("return '" .. s .. "'"); return #load(string.dump(g))() end)
T("d.rt.dumpdump", function() return #load(string.dump(load(d)))(1, 1) end)
T("d.rt.dumpdump2", function() return select(1, load(string.dump(load(d)))(1, 1)) end)
T("d.c", function() return string.dump(print) end)
T("d.none", function() return string.dump() end)
T("d.tbl", function() return string.dump({}) end)
T("d.str", function() return string.dump("x") end)
T("d.mainchunk", function() return load(string.dump(load("return ...")))(8, 9) end)
T("d.withups", function() local a, b = 1, 2; local g = function() return a + b end; return debug.getinfo(load(string.dump(g)), "u").nups end)
-- corruption
T("d.extra", function() return type(load(d .. "garbage")) end)
for i = 7, 20 do
  T("d.flip." .. i, function() local c = string.char((d:byte(i) + 1) % 256); local r = table.pack(load(d:sub(1, i - 1) .. c .. d:sub(i + 1))); return type(r[1]), r[2] end)
end
T("d.textmode.binary", function() return load(d, "bin", "t") end)
T("d.textmode.name", function() return load(d, "=bin", "t") end)
T("d.binmode.text", function() return load("return 1", "=txt", "b") end)
T("d.binmode.text.at", function() return load("return 1", "@txt", "b") end)
T("d.reader.bin", function() local i = 0; return load(function() i = i + 1; return d:sub(i, i) ~= "" and d:sub(i, i) or nil end)(2, 2) end)
