-- meta/concat_len_rc24.lua: cases that differ from C Lua 5.5.1 for RC24 (__name in operator type errors).
-- Split from concat_len.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- __concat with mixed types, __len
local mt = {__concat = function(a, b)
  local function d(x) return type(x) == "table" and "T" or tostring(x) end
  return d(a) .. "+" .. d(b)
end}
local o = setmetatable({}, mt)
T("cc.err.named", function() return setmetatable({}, {__name = "Foo"}) .. "a" end)
-- __len
