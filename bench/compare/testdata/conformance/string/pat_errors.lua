-- string/pat_errors.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
local bad = { "%", "[", "[a", "[^", "[]", "[^]", "(", "(()", ")", "a)", "%b", "%ba", "%f", "%fa", "%f[", "%1", "(a)%2", "%g", "[%", "[a-%", "(()", "((((((((((((((((((((((((((((((((a))))))))))))))))))))))))))))))))", "%z", "%Z+", "[%a-z]", "[z-a]", "%f[a", "a%", "(a%)", "%[", "[%]", "%]", "(%1)", "[a%]", "[]-a]" }
for i, p in ipairs(bad) do
  T("pe.find." .. i, function() return string.find("abc(a)[]%]", p) end)
  T("pe.gsub." .. i, function() return string.gsub("abc(a)[]%]", p, "x") end)
  T("pe.gmatch." .. i, function() local r = {}; for a in string.gmatch("abc(a)[]%]", p) do r[#r + 1] = tostring(a) end; return table.concat(r, ",") end)
end
T("pe.recur", function() return string.match(string.rep("(", 250) .. string.rep(")", 250), string.rep("%b()", 1)) end)
T("pe.manycaps", function() return string.match("a", string.rep("()", 40)) end)
