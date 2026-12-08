-- tables/create_keys_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from create_keys.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- table.create and key normalisation
-- keys
T("key.nan_rawset", function() rawset({}, 0/0, 1) end)
T("key.nil_rawset", function() rawset({}, nil, 1) end)
T("key.nan_next", function() return next({}, 0/0) end)
T("key.nan_global", function() local t = setmetatable({}, {__newindex = function(t, k, v) rawset(t, k, v) end}); t[0/0] = 1 end)
T("key.next_flt", function() local t = {10, 20}; return next(t, 1.0) end)
T("key.next_fltfrac", function() local t = {10, 20}; return next(t, 1.5) end)
T("key.next_str", function() local t = {10, 20}; return next(t, "1") end)
T("key.next_absent", function() local t = {10}; return next(t, 2) end)
T("key.next_absent_hash", function() local t = {a = 1}; return next(t, "b") end)
T("key.next_absent_big", function() local t = {10}; return next(t, 100) end)
T("key.next_absent_tbl", function() return next({}, {}) end)
-- rawequal/rawget/rawset
