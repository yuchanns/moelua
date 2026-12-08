-- math_ulp/pow_and_huge_trig.lua: float exponentiation and huge-angle trig
-- verified at full %.17g IEEE-754 precision with <= 64 ULP tolerance.
-- Large |y*ln(x)| in pow(x, y) and large-argument trig range reduction differ
-- by up to ~44 ULP between Go math and Apple/glibc libm; NaN, +/-Inf, +/-0.0
-- sign bits, integers, and errors must match C Lua exactly.
local T = dofile("prelude.lua"){}
local function F(r)
  if r ~= r then return "nan" end
  return string.format("%.17g", r)
end

local xs = {
  0.1, 0.5, 0.7, 1.1, 1.5, 2, 2.5, 3, 7, 10, 27, 100,
  1e-10, 1e10, 123.456, 0.999, 1e300, -0.3, -2.5,
}
local ps = { 0.5, 1.5, -1.5, 0.3, 2.2, 1/3, -0.5, 3, 10, 0.1, 100.5 }
for i, x in ipairs(xs) do
  for j, p in ipairs(ps) do
    T("pow." .. i .. "." .. j, function() return F(x ^ p) end)
  end
end

-- Float-exponent pow cases split from numbers/arith.lua.
local arith_pow = {
  { "pow.2.1.5", 2, 1.5 },
  { "pow.7.-1.5", 7, -1.5 },
  { "pow.max.1.5", math.maxinteger, 1.5 },
  { "pow.max.-1.5", math.maxinteger, -1.5 },
  { "pow.1.5.1.5", 1.5, 1.5 },
  { "pow.0.5.1.5", 0.5, 1.5 },
  { "pow.2p53.1.5", 2^53, 1.5 },
  { "pow.2p53.-1.5", 2^53, -1.5 },
  { "pow.2p63.1.5", 2^63, 1.5 },
  { "pow.2p63.-1.5", 2^63, -1.5 },
}
for _, c in ipairs(arith_pow) do
  T(c[1], function() return F(c[2] ^ c[3]) end)
end

-- Huge-angle trig cases split from numbers/mathargs.lua and argerr/stdlib_sweep.lua,
-- plus acos(0.999) where Go's math.Acos(x) = Pi/2 - Asin(x) loses ~62 ULP near 1 vs glibc.
T("libm.acos.16", function() return F(math.acos(0.999)) end)
T("ma.sin.big", function() return F(math.sin(2^70)) end)
T("ma.cos.big", function() return F(math.cos(2^70)) end)
T("ma.tan.big", function() return F(math.tan(2^70)) end)
T("math.cos.hugeflt", function() return F(math.cos(2^63)) end)
T("math.tan.hugeflt", function() return F(math.tan(2^63)) end)
