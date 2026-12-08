-- errors/cside_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from cside.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- runtime errors raised by the core (luaG_*) while a C function is running: no position prefix in C Lua
T("cs.rawset_nil", function() rawset({}, nil, 1) end)
T("cs.rawset_nan", function() rawset({}, 0/0, 1) end)
T("cs.next_badkey", function() next({}, "nope") end)
T("cs.next_badkey2", function() local t = { a = 1 }; next(t, "b") end)
T("cs.sort_cmp_mixed", function() table.sort({ 1, "x", 2 }) end)
T("cs.sort_cmp_tbl", function() table.sort({ {}, {} }) end)
T("cs.sort_cmp_bool", function() table.sort({ true, false }) end)
T("cs.max_mixed", function() return math.max(1, "x") end)
T("cs.min_tbl", function() return math.min(1, {}) end)
T("cs.ipairs_nil", function() for _ in ipairs(nil) do end end)
T("cs.ipairs_num", function() for _ in ipairs(5) do end end)
T("cs.coroutine_wrap_idx", function() return coroutine.wrap(function() rawset({}, nil, 1) end)() end)
