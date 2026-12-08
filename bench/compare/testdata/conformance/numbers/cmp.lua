-- numbers/cmp.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- comparison int vs float vs string, errors
local nums = { 1, 1.0, 1.5, -1, math.maxinteger, math.mininteger, 2^63, -2^63, 2^53, 2^53 + 1, 1/0, -1/0, 0/0, 0.0, -0.0 }
local nn = { "1", "1.0", "1.5", "-1", "max", "min", "2p63", "-2p63", "2p53", "2p53p1", "inf", "-inf", "nan", "0.0", "-0.0" }
for i = 1, #nums do for j = 1, #nums do
  local a, b = nums[i], nums[j]
  P("cmp." .. nn[i] .. "." .. nn[j], a < b, a <= b, a == b, a > b, a >= b)
end end
P("big.1", 9007199254740993 < 2^53 + 0.0, 9007199254740993 <= 2^53 + 0.0, 2^53 + 0.0 < 9007199254740993)
P("big.2", math.maxinteger < 9223372036854775807.0, math.maxinteger - 1 < 9223372036854774784.0)
T("err.1", function() return 1 < "1" end)
T("err.2", function() return {} < {} end)
T("err.3", function() return {} < 1 end)
T("err.4", function() return 1 <= nil end)
T("err.5", function() return "a" < 1 end)
T("err.6", function() return true > false end)
T("err.7", function() local a, b = print, print; return a >= b end)
T("err.8", function() return "a" < "b", "a" < "B", "" < "a", "a\0b" < "a\0c", "a\0" > "a", "Z" < "a" end)
T("err.9", function() return 1 == "1", "1" ~= 1, {} == {} end)
T("err.10", function() local x; return x < 1 end)
T("err.11", function() return gy > 1 end)
T("err.12", function() local t = {}; return t.k <= 3 end)
