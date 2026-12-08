-- numbers/mathargs.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "ma.abs.none", "ma.abs.nil", "ma.abs.str", "ma.abs.tbl", "ma.abs.bool", "ma.sqrt.none",
    "ma.sqrt.nil", "ma.sqrt.str", "ma.sqrt.tbl", "ma.sqrt.bool", "ma.sin.big", "ma.cos.numstr",
    "ma.cos.big", "ma.tan.none", "ma.tan.nil", "ma.tan.str", "ma.tan.numstr", "ma.tan.tbl",
    "ma.tan.bool", "ma.tan.flt", "ma.tan.big", "ma.asin.none", "ma.asin.nil", "ma.asin.str",
    "ma.asin.tbl", "ma.asin.bool", "ma.acos.none", "ma.acos.nil", "ma.acos.str", "ma.acos.tbl",
    "ma.acos.bool", "ma.atan.numstr", "ma.exp.none", "ma.exp.nil", "ma.exp.str", "ma.exp.tbl",
    "ma.exp.bool", "ma.fmod.nil", "ma.fmod.str", "ma.fmod.tbl", "ma.fmod.bool", "ma.fmod.two_bad",
    "ma.fmod.two_nil", "ma.modf.nil", "ma.modf.str", "ma.modf.tbl", "ma.modf.bool", "ma.type.none",
    "ma.ult.nil", "ma.ult.str", "ma.ult.tbl", "ma.ult.bool", "ma.ult.flt", "ma.ult.inf",
    "ma.ult.nan", "ma.ult.big", "ma.ult.two_bad", "ma.ult.two_flt", "ma.ult.two_nil",
    "ma.max.two_bad", "ma.max.two_nil", "ma.min.two_bad", "ma.min.two_nil", "ma.random.nil",
    "ma.random.str", "ma.random.tbl", "ma.random.bool", "ma.random.flt", "ma.random.inf",
    "ma.random.nan", "ma.random.big", "ma.random.two_bad", "ma.random.two_flt",
    "ma.random.two_nil", "ma.randomseed.flt", "ma.randomseed.inf", "ma.randomseed.nan",
    "ma.randomseed.big", "ma.randomseed.two_flt",
  },
}
-- math function argument checking: messages for every function
local names = { "abs", "ceil", "floor", "sqrt", "sin", "cos", "tan", "asin", "acos", "atan", "exp", "log", "fmod", "modf", "tointeger", "type", "ult", "max", "min", "random", "randomseed" }
local shapes = { { "none", 0 }, { "nil", 1, nil }, { "str", 1, "x" }, { "numstr", 1, "5" }, { "tbl", 1, {} }, { "bool", 1, false }, { "flt", 1, 2.5 }, { "inf", 1, 1/0 }, { "nan", 1, 0/0 }, { "big", 1, 2^70 }, { "two_bad", 2, 1, "y" }, { "two_flt", 2, 1, 2.5 }, { "two_nil", 2, 1, nil } }
for _, n in ipairs(names) do
  for _, s in ipairs(shapes) do
    local args = { table.unpack(s, 3, 2 + s[2]) }
    local call = load("local args, k = ...; return math." .. n .. "(table.unpack(args, 1, k))", "=ma")
    T("ma." .. n .. "." .. s[1], function()
      local r = table.pack(call(args, s[2]))
      if n == "random" or n == "randomseed" then return r.n end
      for i = 1, r.n do if r[i] ~= r[i] then r[i] = "nan" end end
      return table.unpack(r, 1, r.n)
    end)
  end
end
T("rand.big", function() return math.random(0, math.maxinteger) >= 0 end)
T("rand.minmax", function() return math.type(math.random(math.mininteger, math.maxinteger)) end)
T("rand.str", function() return math.random("3") <= 3 end)
T("rand.flt1", function() return math.random(3.0) <= 3 end)
T("seed.str", function() return select("#", math.randomseed("3")) end)
T("seed.tbl", function() return math.randomseed({}) end)
T("seed.big", function() return select("#", math.randomseed(2^53)) end)
