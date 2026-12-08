-- loadpkg/load_text_multi.lua: cases that differ from C Lua 5.5.1 for MULTI (multiple interacting Lua 5.5 conformance root causes).
-- Split from load_text.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- load with text chunks: names, modes, env, reader functions, syntax errors
T("lt.nulsrc", function() return load("return 1\0") end)
