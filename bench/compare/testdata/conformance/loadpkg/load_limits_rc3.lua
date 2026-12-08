-- loadpkg/load_limits_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from load_limits.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- compiler limits reported via load
local function rep(s, n) return string.rep(s, n) end
T("ll.parens", function() return load("return " .. rep("(", 250) .. "1" .. rep(")", 250)) end)
T("ll.parens.big", function() return load("return " .. rep("(", 1000) .. "1" .. rep(")", 1000)) end)
T("ll.calls", function() return load("return " .. rep("f(", 300) .. rep(")", 300)) end)
T("ll.tables", function() return load("return " .. rep("{", 1000) .. rep("}", 1000)) end)
T("ll.unary", function() return load("return " .. rep("- ", 1000) .. "1") end)
T("ll.blocks", function() return load(rep("do ", 300) .. rep("end ", 300)) end)
T("ll.ifs", function() return load(rep("if x then ", 300) .. rep("end ", 300)) end)
T("ll.whiles", function() return load(rep("while x do ", 250) .. rep("end ", 250)) end)
T("ll.funcs", function() return load(rep("function f() ", 250) .. rep("end ", 250)) end)
T("ll.assign", function() local t = {} for i = 1, 300 do t[i] = "a" .. i end; return load(table.concat(t, ",") .. " = 1") end)
