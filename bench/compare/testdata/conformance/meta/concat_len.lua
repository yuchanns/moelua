-- meta/concat_len.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- __concat with mixed types, __len
local mt = {__concat = function(a, b)
  local function d(x) return type(x) == "table" and "T" or tostring(x) end
  return d(a) .. "+" .. d(b)
end}
local o = setmetatable({}, mt)
P("cc.right", o .. "s")
P("cc.left", "s" .. o)
P("cc.num", 1 .. o, o .. 1.5)
P("cc.chain", "a" .. "b" .. o)
P("cc.chain2", o .. "a" .. "b")
P("cc.chain3", "a" .. o .. "b")
P("cc.chain4", 1 .. 2 .. o .. 3 .. 4)
P("cc.two", o .. o)
P("cc.nums", 1 .. 2, 1.0 .. "", -0.0 .. "", 2^63 .. "", math.mininteger .. "", 1e15 .. "", 1e16 .. "", 0.1 .. "")
P("cc.bool", setmetatable({}, {__concat = function(a, b) return type(a) .. type(b) end}) .. true)
P("cc.nilright", setmetatable({}, {__concat = function(a, b) return type(a) .. type(b) end}) .. nil)
T("cc.err.tbl", function() return "a" .. {} end)
T("cc.err.bool", function() return "a" .. true end)
T("cc.err.notfn", function() return setmetatable({}, {__concat = 1}) .. "a" end)
T("cc.err.method", function() local t = {m = function() end}; return t:m() .. "a" end)
T("cc.err.mmerr", function() return setmetatable({}, {__concat = function() error("CC") end}) .. "a" end)
T("cc.multi", function()
  local log = {}
  local m = {__concat = function(a, b) log[#log+1] = (type(a) == "table" and "T" or a) .. "|" .. (type(b) == "table" and "T" or b); return "R" end}
  local x = setmetatable({}, m)
  local r = "a" .. "b" .. x .. "c" .. "d"
  return r, table.concat(log, " ")
end)
-- __len
P("len.mm", #setmetatable({}, {__len = function() return 42 end}))
P("len.mmstr", #setmetatable({}, {__len = function() return "x" end}))
P("len.mmmulti", #setmetatable({}, {__len = function() return 1, 2 end}))
P("len.mmnil", #setmetatable({}, {__len = function() end}))
P("len.mmarg", #setmetatable({}, {__len = function(a, b) return type(a) .. type(b) end}))
P("len.mmstrmeta", #"abc")
T("len.mmnotfn", function() return #setmetatable({}, {__len = 1}) end)
T("len.mmerr", function() return #setmetatable({}, {__len = function() error("LEN") end}) end)
T("len.named", function() local x = setmetatable({}, {__name = "N"}); return #x + #5 end)
