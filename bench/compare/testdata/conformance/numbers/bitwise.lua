-- numbers/bitwise.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- bitwise ops on ints, floats, strings, errors
local vals = { 0, 1, -1, 63, 64, -64, 65, math.maxinteger, math.mininteger, 2.0, 2.5, "3", "0x10", "3.0", "3.5", 2^63, -2^63, 1/0, 0/0, "abc", {}, true }
local names = { "0","1","-1","63","64","-64","65","max","min","2.0","2.5","s3","s0x10","s3.0","s3.5","2p63","-2p63","inf","nan","sabc","tbl","bool" }
local ops = {
  { "band", function(a, b) return a & b end }, { "bor", function(a, b) return a | b end },
  { "bxor", function(a, b) return a ~ b end }, { "shl", function(a, b) return a << b end },
  { "shr", function(a, b) return a >> b end },
}
for _, op in ipairs(ops) do
  for i = 1, #vals do
    for j = 1, 9 do
      T(op[1] .. "." .. names[i] .. "." .. names[j], op[2], vals[i], vals[j])
    end
  end
end
for i = 1, #vals do T("bnot." .. names[i], function(a) return ~a end, vals[i]) end
-- variable info in errors
local t = { f = 1.5, s = "x" }
T("bv.local", function() local x = 1.5; return x & 1 end)
T("bv.field", function() return t.f | 1 end)
T("bv.fieldstr", function() return t.s | 1 end)
T("bv.const", function() return 1 | 1.5 end)
T("bv.upval", function() return t ~ 1 end)
T("bv.global", function() return gx & 1 end)
T("bv.strconst", function() return "a" & 1 end)
T("bv.strnum", function() return "1.5" & 1 end)
T("bv.bnotstr", function() local s = "x"; return ~s end)
T("bv.bnotflt", function() local s = 1.5; return ~s end)
