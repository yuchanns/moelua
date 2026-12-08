-- memlimit/limits_rc14.lua: cases that differ from C Lua 5.5.1 for RC14 (string.format/pack details).
-- Split from limits.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- allocation limits: huge sizes that C Lua rejects (or handles) quickly, each kept
-- under ~200 MB and a fraction of a second in C Lua









T("pk.i18", function() return string.pack("i999999999999999999", 1) end)

T("pk.i19", function() return string.pack("i9999999999999999999", 1) end)






T("pk.s_huge", function() return string.pack("!9999999999999999999 b", 1) end)








T("rep.2p50", function() return #string.rep("x", 2^50) end)

T("rep.2p50sep", function() return #string.rep("x", 2^50, "y") end)

T("rep.2p61sep", function() return #string.rep("x", 2^61, "y") end)

T("rep.2p62", function() return #string.rep("x", 2^62) end)

T("rep.ab2p61", function() return #string.rep("ab", 2^61) end)



T("rep.ovfsep", function() return #string.rep("a", math.maxinteger // 2, "b") end)



T("rep.ovfsep4", function() return #string.rep("ab", 2^61, "c") end)
