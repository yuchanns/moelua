-- numbers/strarith.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "sa.mod.s_0", "sa.mod.s_s0", "sa.idiv.s_0", "sa.idiv.s_s0",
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
T("un.unm", function() return -"2", -"2.5", -" 0x10 " end)
T("un.bnot", function() return ~"3" end)
T("un.bnotbad", function() return ~"x" end)
T("un.bnotflt", function() return ~"1.5" end)
T("un.bnotbad2", function() local s = "q"; return ~s end)
T("cerr.concatarith", function() return table.concat({ 1, {} }) end)
T("cerr.strmetaadd", function() return getmetatable("").__add("1", {}) end)
T("cerr.strmetaunm2", function() return getmetatable("").__unm("3", "3") end)
T("cerr.metakeys", function() local o = {}; for k in pairs(getmetatable("")) do o[#o + 1] = k end; table.sort(o); return table.concat(o, ",") end)
