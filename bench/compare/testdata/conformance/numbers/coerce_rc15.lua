-- numbers/coerce_rc15.lua: cases that differ from C Lua 5.5.1 for RC15 (unary minus on a non-numeric string message).
-- Split from coerce.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "c.badunm",
  },
}
-- string->number coercion
local strs = { "10", " 10 ", "\t10\n", "10 x", "0x10", "0X1F", "-0x10", "0x", "0x.8", "0x8.", "0x1p4", "0x1P-2", "0x.1p1",
  "1e2", "1E+2", "1e-2", ".5", "5.", ".", "e1", "1e", "1e+", "0x1e", "1_000", "+5", "- 5", "--5", "inf", "nan", "1/0",
  "9223372036854775807", "9223372036854775808", "-9223372036854775808", "-9223372036854775809", "0xffffffffffffffff",
  "0x10000000000000000", "0x7fffffffffffffff", "1e309", "-1e309", "0x1p99999", "4.9e-324", "1e-400", "00012", "0012.5",
  "\v12\f", "12\0", "", " ", "0b101", "1..2", "١", "0x1.8p1", "0x.p1", "1e1.5" }
for i, s in ipairs(strs) do
  T("tonum." .. i, function() return tonumber(s) end)
  T("arith." .. i, function() return s + 0 end)
  T("int." .. i, function() return s | 0 end)
  T("cmp." .. i, function() return s == 10 end)
end
T("c.badunm", function() local s = "z"; return -s end)
