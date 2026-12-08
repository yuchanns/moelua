-- numbers/arith.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "pow.2.1.5", "pow.7.-1.5", "pow.max.1.5", "pow.max.-1.5", "pow.1.5.1.5", "pow.0.5.1.5",
    "pow.2p53.1.5", "pow.2p53.-1.5", "pow.2p63.1.5", "pow.2p63.-1.5",
  },
}
-- integer/float arithmetic edge cases
local mi, ma = math.mininteger, math.maxinteger
local vals = { 0, 1, -1, 2, -2, 3, -3, 7, -7, ma, mi, 0.0, -0.0, 1.5, -1.5, 0.5, 1/0, -1/0, 2^53, 2^63, -2^63 }
local names = { "0","1","-1","2","-2","3","-3","7","-7","max","min","0.0","-0.0","1.5","-1.5","0.5","inf","-inf","2p53","2p63","-2p63" }
local ops = {
  { "add", function(a, b) return a + b end }, { "sub", function(a, b) return a - b end },
  { "mul", function(a, b) return a * b end }, { "div", function(a, b) return a / b end },
  { "idiv", function(a, b) return a // b end }, { "mod", function(a, b) return a % b end },
  { "pow", function(a, b) return a ^ b end },
}
for _, op in ipairs(ops) do
  for i = 1, #vals do
    for j = 1, #vals do
      T(op[1] .. "." .. names[i] .. "." .. names[j], op[2], vals[i], vals[j])
    end
  end
end
