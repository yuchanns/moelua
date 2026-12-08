-- errors/syntax_rc4.lua: cases that differ from C Lua 5.5.1 for RC4 (binary chunk loader error messages (lundump.c)).
-- Split from syntax.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- load/syntax error messages
local function L(id, src, name) local f, e = load(src, name or "=s"); if f then print("[" .. id .. "] compiled") else print("[" .. id .. "] " .. e) end end
L("sx.58", "\27Lua")
