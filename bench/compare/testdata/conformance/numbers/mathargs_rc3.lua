-- numbers/mathargs_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from mathargs.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "ma.max.two_bad", "ma.max.two_nil", "ma.min.two_bad", "ma.min.two_nil",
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
