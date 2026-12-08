-- memlimit/limits_rc29.lua: cases that differ from C Lua 5.5.1 for RC29 (memory limit rejects allocations C Lua makes).
-- Split from limits.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- allocation limits: huge sizes that C Lua rejects (or handles) quickly, each kept
-- under ~200 MB and a fraction of a second in C Lua















































T("tcr.2p26", function() return #table.create(2^26) end)
