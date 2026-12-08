-- meta/misuse_rc12.lua: cases that differ from C Lua 5.5.1 for RC12 (C frames for natives that call Lua, (C temporary), transfer info).
-- Split from misuse.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- metamethod misuse and argument counts/results
local function mt1(ev, f) return setmetatable({}, {[ev] = f}) end
T("mu.pairs_getinfo", function() local r; pairs(mt1("__pairs", function() local i = debug.getinfo(1, "n"); r = tostring(i.name) .. "/" .. tostring(i.namewhat); return next, {} end)); return r end)
