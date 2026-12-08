-- loadpkg/dump_shapes.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- string.dump round trip preserves semantics for many function shapes
local function rt(f, strip) return load(string.dump(f, strip)) end
local cases = {
  { "ints", function() return 1, -1, math.maxinteger, math.mininteger, 0 end },
  { "floats", function() return 1.0, -0.0, 1e308, 5e-324, 0.1 end },
  { "inf", function() return 1/0, -1/0 end },
  { "strs", function() return "", "a", "\0\1\2", string.rep("L", 40), "\u{10FFFF}" end },
  { "bools", function() return true, false, nil end },
  { "loop", function() local s = 0; for i = 1, 10 do s = s + i end; return s end },
  { "floop", function() local s = 0; for i = 1.0, 3.0, 0.5 do s = s + i end; return s end },
  { "while", function() local i = 0; while i < 5 do i = i + 1 end; return i end },
  { "repeat", function() local i = 0; repeat i = i + 2 until i > 7; return i end },
  { "goto", function() local i = 0 ::top:: i = i + 1; if i < 3 then goto top end; return i end },
  { "closure", function() local a = 1; local function f() a = a + 1; return a end; f(); return f() end },
  { "vararg", function(...) return select("#", ...), ... end },
  { "table", function() local t = { 1, 2, x = 3, [10] = 4 }; return #t, t.x, t[10] end },
  { "bigtable", function() local t = {} for i = 1, 100 do t[i] = i end; return #t end },
  { "method", function() local o = { v = 5 }; function o:get() return self.v end; return o:get() end },
  { "concat", function() local a, b = "x", 2; return a .. b .. 3.5 end },
  { "bit", function() return 5 & 3, 5 | 3, 5 ~ 3, ~5, 1 << 62, -1 >> 1 end },
  { "cmp", function() return 1 < 2, 1.5 <= 1, "a" < "b", 1 == 1.0 end },
  { "idiv", function() return 7 // 2, -7 // 2, 7 % -3, 7.5 // 2, -0.0 // 1 end },
  { "close", function() local log = {}; do local x <close> = setmetatable({}, { __close = function() log[#log+1] = "c" end }) end; return log[1] end },
  { "const", function() local k <const> = 10; return k * 2 end },
  { "tailcall", function() local function f(n) if n == 0 then return "done" end; return f(n - 1) end; return f(1000) end },
  { "deepnest", function() return (function() return (function() return (function() return 42 end)() end)() end)() end },
  { "multret", function() local function f() return 1, 2, 3 end; return f(), f() end },
  { "settable", function() local t = setmetatable({}, { __newindex = function(t, k, v) rawset(t, k, v * 2) end }); t.a = 2; return t.a end },
  { "global", function() rt_glob = 5; local r = rt_glob; rt_glob = nil; return r end },
  { "errorpos", function() local ok, e = pcall(error, "x"); return e end },
  { "line", function() return debug.getinfo(1, "l").currentline end },
}
for _, c in ipairs(cases) do
  T("ds." .. c[1], function() return c[2](1, nil, 3) end)
  T("ds.rt." .. c[1], function() return rt(c[2])(1, nil, 3) end)
  T("ds.rts." .. c[1], function() return rt(c[2], true)(1, nil, 3) end)
  T("ds.rt2." .. c[1], function() return load(string.dump(rt(c[2])))(1, nil, 3) end)
end
T("ds.sizes.stable", function() local d1 = string.dump(cases[1][2]); local d2 = string.dump(rt(cases[1][2])); return #d1 == #d2, d1 == d2 end)
T("ds.sizes.strip.stable", function() local d1 = string.dump(cases[1][2], true); local d2 = string.dump(rt(cases[1][2], true), true); return d1 == d2 end)
T("ds.strip.idempotent", function() local f = cases[5][2]; return string.dump(rt(f, true), true) == string.dump(f, true) end)
T("ds.strip.false", function() local f = cases[5][2]; return string.dump(f, false) == string.dump(f), string.dump(f, nil) == string.dump(f) end)
T("ds.strip.truthy", function() local f = cases[5][2]; return string.dump(f, 0) == string.dump(f, true), string.dump(f, "") == string.dump(f, true) end)
T("ds.dump.extra", function() return #string.dump(cases[5][2], true, 1, 2) > 0 end)
T("ds.dump.callable", function() return string.dump(setmetatable({}, { __call = function() end })) end)
T("ds.dump.coroutine", function() return string.dump(coroutine.create(print)) end)
