-- meta/concat_len_rc25.lua: cases that differ from C Lua 5.5.1 for RC25 (variable info in operator errors).
-- Split from concat_len.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- __concat with mixed types, __len
local mt = {__concat = function(a, b)
  local function d(x) return type(x) == "table" and "T" or tostring(x) end
  return d(a) .. "+" .. d(b)
end}
local o = setmetatable({}, mt)
T("cc.err.nil", function() local x; return "a" .. x end)
T("cc.err.glob", function() return "a" .. undefinedg end)
T("cc.err.field", function() local t = {}; return t.f .. "a" end)
T("cc.err.upval", (function() local u = {}; return function() return "a" .. u end end)())
T("cc.err.chain", function() local a, b = "x", nil; return a .. "y" .. b .. "z" end)
T("cc.err.chain2", function() local a, b = {}, "x"; return b .. "y" .. a end)
T("cc.err.chain3", function() local a = {}; return a .. "y" .. "z" end)
T("cc.err.fn", function() return print .. "a" end)
T("cc.err.idx", function() local t = {}; return t[1] .. "a" end)
-- __len
T("len.str_noconcat", function() local n = 5; return #n end)
