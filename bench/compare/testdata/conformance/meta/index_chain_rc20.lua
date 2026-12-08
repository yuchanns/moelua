-- meta/index_chain_rc20.lua: cases that differ from C Lua 5.5.1 for RC20 (__index chain limit).
-- Split from index_chain.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- __index / __newindex chains
local base = {a = 1}
local mid = setmetatable({b = 2}, {__index = base})
local top = setmetatable({}, {__index = mid})
local fnidx = setmetatable({}, {__index = function(t, k) return k .. "!" end})
local strchain = setmetatable({}, {__index = "abc"})
T("idx.deep2000", function()
  local t = {v = "deep"}
  for i = 1, 2000 do t = setmetatable({}, {__index = t}) end
  return t.v
end)
