-- numbers/literals.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- numeric literal parsing via load
local lits = { "0x10", "0xA.8p1", "0x.1", "1e10", "1E-3", "3.", ".3", "0x1p-1074", "0x1p-1075", "1e400", "0xffffffffffffffffff",
  "123456789012345678901234567890", "0x", "1e", "1.2.3", "0x1g", "3e+", "0b1", "08", "1_0", "0xep1", "0x1P+3", "1ee2", "0x1.p0",
  "2^63", "9223372036854775807", "9223372036854775808", "-9223372036854775808", "0x8000000000000000", "1//0", "3 .. 4", "3..4", "0x.p1", "5e-500" }
for i, l in ipairs(lits) do
  T("lit." .. i, function()
    local f, e = load("return " .. l)
    if not f then return "COMPILE", e end
    local v = f()
    return v, math.type(v)
  end)
end
