-- loadpkg/dump_rc4.lua: cases that differ from C Lua 5.5.1 for RC4 (binary chunk loader error messages (lundump.c)).
-- Split from dump.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- string.dump round trips, strip, corruption and header check messages
local function f(a, b) local c = a + b; return c * 2, "s", 1.5, nil, true end
local d = string.dump(f)
local ds = string.dump(f, true)
-- corruption
T("d.trunc.0", function() return load("\27") end)
T("d.trunc.4", function() return load(d:sub(1, 4)) end)
T("d.trunc.5", function() return load(d:sub(1, 5)) end)
T("d.trunc.6", function() return load(d:sub(1, 6)) end)
T("d.trunc.12", function() return load(d:sub(1, 12)) end)
T("d.trunc.20", function() return load(d:sub(1, 20)) end)
T("d.trunc.half", function() return load(d:sub(1, #d // 2)) end)
T("d.trunc.m1", function() return load(d:sub(1, #d - 1)) end)
T("d.trunc.m1s", function() return load(ds:sub(1, #ds - 1)) end)
T("d.badver", function() return load(d:sub(1, 4) .. "\84" .. d:sub(6)) end)
T("d.badver2", function() return load(d:sub(1, 4) .. "\80" .. d:sub(6)) end)
T("d.badformat", function() return load(d:sub(1, 5) .. "\1" .. d:sub(7)) end)
T("d.baddata", function() return load(d:sub(1, 6) .. "XXXXXX" .. d:sub(13)) end)
for i = 7, 20 do
  T("d.flip." .. i, function() local c = string.char((d:byte(i) + 1) % 256); local r = table.pack(load(d:sub(1, i - 1) .. c .. d:sub(i + 1))); return type(r[1]), r[2] end)
end
T("d.esc.start", function() return load("\27 not really") end)
