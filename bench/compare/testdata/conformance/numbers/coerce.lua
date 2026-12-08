-- numbers/coerce.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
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
T("c.concat1", function() return 1 .. "" end)
T("c.concat2", function() return 1.0 .. "" end)
T("c.concat3", function() return -0.0 .. "" end)
T("c.concat4", function() return 1e100 .. "" end)
T("c.concat5", function() return 2^63 .. "" end)
T("c.concat6", function() return math.mininteger .. "" end)
T("c.concat7", function() return 1 .. 2 end)
T("c.strarith", function() return "10" + 1, "10" * "2", "3" / 2, "7" // 2, "7" % "2", "2" ^ "3", -"3", -"3.0" end)
T("c.strtypes", function() return math.type("10" + 1), math.type("10.0" + 1), math.type("0x10" + 0), math.type("1e1" + 0) end)
T("c.badarith", function() return "abc" + 1 end)
T("c.badarith2", function() local s = "abc"; return s * 2 end)
T("c.badarith3", function() local t = { s = "1x" }; return t.s - 1 end)
T("c.cmpstrnum", function() return 1 < "2" end)
T("c.cmpstrnum2", function() return "1" < 2 end)
T("c.cmpstrnum3", function() return "1" <= 2 end)
T("c.forstr", function() for i = "1", 2 do end end)
T("c.forstr2", function() for i = 1, "2" do end end)
T("c.forstr3", function() for i = 1, 2, "1" do end end)
T("c.forstep0", function() for i = 1, 2, 0 do end end)
T("c.forstep0f", function() for i = 1, 2, 0.0 do end end)
T("c.fornil", function() for i = nil, 2 do end end)
T("c.forfloat", function() local o = {}; for i = 1, 2, 0.5 do o[#o + 1] = i end; return table.concat(o, " ") end)
T("c.forbig", function() local n = 0; for i = math.maxinteger - 2, math.maxinteger do n = n + 1 end; return n end)
T("c.forbigneg", function() local n = 0; for i = math.mininteger + 2, math.mininteger, -1 do n = n + 1 end; return n end)
T("c.forfltlim", function() local n = 0; for i = 1, 3.7 do n = n + 1 end; return n end)
T("c.forfltlim2", function() local n = 0; for i = 1, 1/0 do n = n + 1; if n > 3 then break end end; return n end)
T("c.forfltlim3", function() local n = 0; for i = 1, 0/0 do n = n + 1 end; return n end)
T("c.forfltstart", function() local o = {}; for i = 1.0, 3 do o[#o+1] = math.type(i) end; return table.concat(o, " ") end)
T("c.forhugestep", function() local n = 0; for i = 0, math.maxinteger, math.maxinteger // 2 do n = n + 1 end; return n end)
T("c.forminstep", function() local n = 0; for i = 0, math.mininteger, math.mininteger do n = n + 1 end; return n end)
T("c.forlimint", function() local n = 0; for i = math.maxinteger, 2^63 do n = n + 1; if n > 3 then break end end; return n end)
