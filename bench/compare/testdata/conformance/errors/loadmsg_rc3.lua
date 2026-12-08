-- errors/loadmsg_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from loadmsg.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- chunknames, line numbers and near-token rendering
local function L(id, src, name) local f, e = load(src, name); if f then print("[" .. id .. "] compiled") else print("[" .. id .. "] " .. e) end end
T("lm.reader3", function() return load(function() return {} end, "=rd") end)
T("lm.reader9", function() local i = 0; return load(function() i = i + 1; if i == 1 then return "return 1" end; return false end, "=rd") end)
