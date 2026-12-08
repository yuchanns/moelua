-- errors/loadmsg_rc4.lua: cases that differ from C Lua 5.5.1 for RC4 (binary chunk loader error messages (lundump.c)).
-- Split from loadmsg.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- chunknames, line numbers and near-token rendering
local function L(id, src, name) local f, e = load(src, name); if f then print("[" .. id .. "] compiled") else print("[" .. id .. "] " .. e) end end
T("lm.trunc", function() local d = string.dump(function() return 1 end); return load(d:sub(1, 10), "=tr") end)
T("lm.trunc2", function() local d = string.dump(function() return 1 end); return load(d:sub(1, #d - 3), "=tr") end)
T("lm.badhdr", function() local d = string.dump(function() return 1 end); return load(d:sub(1, 4) .. "\0" .. d:sub(6), "=bh") end)
T("lm.badhdr2", function() local d = string.dump(function() return 1 end); return load(d:sub(1, 5) .. "\9" .. d:sub(7), "=bh") end)
T("lm.badhdr3", function() return load("\27Lux", "=bh") end)
T("lm.badhdr4", function() return load("\27", "=bh") end)
