-- memlimit/limits_rc26.lua: cases that differ from C Lua 5.5.1 for RC26 (Lua stack limit (LUAI_MAXSTACK) accounting).
-- Split from limits.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- allocation limits: huge sizes that C Lua rejects (or handles) quickly, each kept
-- under ~200 MB and a fraction of a second in C Lua














































T("st.vararg", function() local function f(...) return select("#", ...) end; local t = {} for i = 1, 999000 do t[i] = i end; return f(table.unpack(t)) end)























T("up.1e6b", function() return select("#", table.unpack({}, 1, 1000000)) end)



T("up.byte", function() return select("#", string.byte(string.rep("x", 2^20), 1, -1)) end)






T("up.unpk", function() return select("#", string.unpack(string.rep("b", 2^20), string.rep("x", 2^20))) end)
