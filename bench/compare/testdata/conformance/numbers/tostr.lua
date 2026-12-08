-- numbers/tostr.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- tostring / %.14g formatting of floats and ints
local vals = { 0.0, -0.0, 1.0, -1.0, 0.1, 1/3, 2/3, 100.0, 1e14, 1e15, 1e16, 123456789012345.0, 1234567890123456.0,
  1e100, 1e-5, 1e-4, 0.0001, 1e308, 1.7976931348623157e308, 4.9e-324, 2.2250738585072014e-308, 2^53, 2^63, -2^63, 2^64,
  1/0, -1/0, 3.14159265358979, 1e-310, 5e-324, 0.1 + 0.2, 100, -100, math.maxinteger, math.mininteger, 255 / 5, 1e15 + 0.5 }
for i, v in ipairs(vals) do
  P("ts." .. i, tostring(v), math.type(v), string.format("%.17g", v))
end
P("ts.nan", (tostring(0/0):gsub("^%-", "")), (tostring(-(0/0)):gsub("^%-", "")))
P("ts.nansign", tostring(0/0), tostring(-(0/0)), tostring(math.huge - math.huge))
P("ts.negzero", tostring(-0.0), tostring(0.0 * -1), tostring(-0.0 + 0.0), 1/-0.0)
P("ts.inttofl", 3 / 1, 2^2, 7 // 1.0, 3 | 0, 3.0 | 0, math.tointeger(3.0))
P("ts.concat", 1.5 .. "|" .. 10 // 3 .. "|" .. 10 / 2 .. "|" .. -0.0)
P("ts.eqzero", 0.0 == -0.0, 0 == -0.0, 1/0 == math.huge)
P("ts.fmt", string.format("%s %s %s", 1, 1.0, -0.0))
