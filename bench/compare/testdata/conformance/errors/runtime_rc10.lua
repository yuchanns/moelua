-- errors/runtime_rc10.lua: cases that differ from C Lua 5.5.1 for RC10 ("for iterator" naming in errors).
-- Split from runtime.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- runtime error messages with variable info
local up = nil
gl = nil
T("rt.forin.nil", function() for k in nil do end end)
T("rt.forin.tbl", function() for k in {} do end end)
T("rt.forin.num", function() local x = 5; for k in x do end end)
T("rt.forin.local_const", function() local x <const> = 5; for k in x do end end)
