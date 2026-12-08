-- numbers/strarith_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from strarith.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "sa.mod.s_0", "sa.mod.s_s0", "sa.idiv.s_0", "sa.idiv.s_s0", "cerr.maxcmp", "cerr.mincmp",
    "cerr.maxcmp2", "cerr.sortcmp", "cerr.sortcmp2", "cerr.strmetaidiv", "cerr.strmetamod",
  },
}
-- string arithmetic via string metamethods (5.4+ semantics) and errors raised from C-invoked ops
local ops = {
  { "add", function(a, b) return a + b end }, { "sub", function(a, b) return a - b end }, { "mul", function(a, b) return a * b end },
  { "div", function(a, b) return a / b end }, { "mod", function(a, b) return a % b end }, { "pow", function(a, b) return a ^ b end },
  { "idiv", function(a, b) return a // b end }, { "band", function(a, b) return a & b end }, { "bor", function(a, b) return a | b end },
  { "bxor", function(a, b) return a ~ b end }, { "shl", function(a, b) return a << b end }, { "shr", function(a, b) return a >> b end },
}
local pairs_ = { { "s_n", "10", 3 }, { "n_s", 10, "3" }, { "s_s", "10", "3" }, { "bad_n", "x", 1 }, { "n_bad", 1, "x" }, { "s_tbl", "1", {} }, { "tbl_s", {}, "1" }, { "s_0", "1", 0 }, { "s_s0", "1", "0" }, { "sf_n", "1.5", 2 }, { "s_bool", "1", true }, { "hex_n", "0x10", 1 } }
for _, op in ipairs(ops) do for _, p in ipairs(pairs_) do
  T("sa." .. op[1] .. "." .. p[1], op[2], p[2], p[3])
end end
T("cerr.maxcmp", function() return math.max(1, {}) end)
T("cerr.mincmp", function() return math.min("a", 1) end)
T("cerr.maxcmp2", function() return math.max(1, 2, "3") end)
T("cerr.sortcmp", function() local t = { 1, "x", 2 }; table.sort(t); return t[1] end)
T("cerr.sortcmp2", function() local t = { {}, {} }; table.sort(t); return 1 end)
T("cerr.strmetaidiv", function() return getmetatable("").__idiv("1", "0") end)
T("cerr.strmetamod", function() return getmetatable("").__mod("1", 0) end)
