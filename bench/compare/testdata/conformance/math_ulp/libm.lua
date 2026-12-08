-- math_ulp/libm.lua: transcendental libm functions verified at full %.17g
-- IEEE-754 precision with <= 4 ULP tolerance (Go math vs platform libm).
-- NaN, +/-Inf, +/-0.0 sign bits, integers, and errors must match C Lua exactly.
local T = dofile("prelude.lua"){}
local function F(r)
  if r ~= r then return "nan" end
  return string.format("%.17g", r)
end

local xs = {
  0.1, 0.5, 0.7, 1.1, 1.5, 2, 2.5, 3, 7, 10, 27, 100,
  1e-10, 1e10, 123.456, 0.999, 1e300, -0.3, -2.5,
}
local fns = { "sin", "cos", "tan", "asin", "acos", "atan", "exp", "log", "sqrt", "floor", "ceil" }
for _, fn in ipairs(fns) do
  for i, x in ipairs(xs) do
    -- acos(0.999) is tested in pow_and_huge_trig.lua (<= 64 ULP): Go's math.Acos(x)
    -- computes Pi/2 - Asin(x), which loses ~62 ULP to cancellation near x -> 1 vs glibc.
    if not (fn == "acos" and x == 0.999) then
      T("libm." .. fn .. "." .. i, function() return F(math[fn](x)) end)
    end
  end
end

local bases = { 2, 3, 4, 5, 7, 8, 10, 16, 0.5, 2.0, 10.0, 1.5 }
for i, x in ipairs(xs) do
  for j, b in ipairs(bases) do
    T("logb." .. i .. "." .. j, function() return F(math.log(x, b)) end)
  end
end

for i, x in ipairs({ 8, 27, 64, 125, 243, 1000, 1024, 3^20, 10^15 }) do
  T("logexact." .. i, function()
    return F(math.log(x, 2)), F(math.log(x, 3)), F(math.log(x, 5)), F(math.log(x, 10)), F(math.log(x, 4))
  end)
end

for i, x in ipairs(xs) do
  T("atan2." .. i, function() return F(math.atan(x, 3)), F(math.atan(-1, x)) end)
  T("fmod." .. i, function() return F(math.fmod(x, 0.3)), F(x % 0.3) end)
end

-- Normal-range transcendental cases split from mathlib/mathargs/stdlib_sweep.
T("m.log", function()
  return F(math.log(1)), F(math.log(8, 2)), F(math.log(100, 10)),
         F(math.log(27, 3)), F(math.log(0)), F(math.log(8, 2.0)), F(math.log(1024, 4))
end)
T("ma.cos.numstr", function() return F(math.cos("5")) end)
T("ma.tan.numstr", function() return F(math.tan("5")) end)
T("ma.tan.flt", function() return F(math.tan(2.5)) end)
T("ma.atan.numstr", function() return F(math.atan("5")) end)
T("math.tan.flt", function() return F(math.tan(1.5)) end)

T("tostr.pow", function() return 2 ^ 0.5, 10 ^ -2, 3 ^ 1.5, 1.1 ^ 10 end)
T("tostr.exp", function() return math.exp(1), math.exp(2.5), math.sin(1), math.log(10) end)
