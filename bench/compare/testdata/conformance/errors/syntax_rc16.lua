-- errors/syntax_rc16.lua: cases that differ from C Lua 5.5.1 for RC16 (parser C stack overflow raised as a syntax error).
-- Split from syntax.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- load/syntax error messages
local function L(id, src, name) local f, e = load(src, name or "=s"); if f then print("[" .. id .. "] compiled") else print("[" .. id .. "] " .. e) end end
L("sx.81", "x = " .. string.rep("(", 300) .. "1" .. string.rep(")", 300))
L("sx.82", "x = " .. string.rep("{", 300) .. string.rep("}", 300))
L("sx.84", string.rep("do ", 300) .. string.rep("end ", 300))
L("sx.90", "x = 'a' .. " .. string.rep("'b' .. ", 300) .. "'c'")
L("sx.91", "return " .. string.rep("2^", 300) .. "2")
