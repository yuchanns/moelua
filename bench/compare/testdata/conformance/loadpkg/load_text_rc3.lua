-- loadpkg/load_text_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from load_text.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- load with text chunks: names, modes, env, reader functions, syntax errors
T("lt.reader.tbl", function() return load(function() return {} end) end)
T("lt.reader.bool", function() return load(function() return true end) end)
T("lt.deepnest", function() return load(string.rep("(", 300) .. "1" .. string.rep(")", 300)) end)
T("lt.deepnest2", function() return load("return " .. string.rep("{", 300) .. string.rep("}", 300)) end)
