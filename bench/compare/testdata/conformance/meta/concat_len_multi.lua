-- meta/concat_len_multi.lua: cases that differ from C Lua 5.5.1 for MULTI (multiple interacting Lua 5.5 conformance root causes).
-- Split from concat_len.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- __concat with mixed types, __len
local mt = {__concat = function(a, b)
  local function d(x) return type(x) == "table" and "T" or tostring(x) end
  return d(a) .. "+" .. d(b)
end}
local o = setmetatable({}, mt)
T("cc.err.ud", function() return io.stdout .. "a" end)
-- __len
T("len.ud", function() return #io.stdout end)
