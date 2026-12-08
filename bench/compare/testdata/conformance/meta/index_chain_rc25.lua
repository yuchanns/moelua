-- meta/index_chain_rc25.lua: cases that differ from C Lua 5.5.1 for RC25 (variable info in operator errors).
-- Split from index_chain.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- __index / __newindex chains
local base = {a = 1}
local mid = setmetatable({b = 2}, {__index = base})
local top = setmetatable({}, {__index = mid})
local fnidx = setmetatable({}, {__index = function(t, k) return k .. "!" end})
local strchain = setmetatable({}, {__index = "abc"})
T("idx.nillocalkey", function() local t, k = {}, "kk"; return t[k].x end)
