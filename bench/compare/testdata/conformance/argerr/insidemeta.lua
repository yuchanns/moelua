-- argerr/insidemeta.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- argument errors raised from within metamethods and nested call contexts
local mt = {}
mt.__index = function(t, k) return string.rep(k) end
mt.__newindex = function(t, k, v) return string.rep(k, v) end
mt.__add = function(a, b) return math.floor(b) end
mt.__call = function(self, ...) return string.sub(...) end
mt.__concat = function(a, b) return table.concat(a) end
mt.__len = function(a) return string.byte("x", {}) end
mt.__eq = function(a, b) return utf8.char(-1) end
mt.__lt = function(a, b) return math.tointeger() end
mt.__le = function(a, b) return string.format("%d", "x") end
mt.__unm = function(a) return string.char(256) end
mt.__close = function(a) return table.insert(1) end
mt.__tostring = function(a) return string.rep() end
mt.__idiv = function(a, b) return 1 // 0 end
mt.__mod = function(a, b) return 1 % 0 end
mt.__band = function(a, b) return 1.5 & 1 end
mt.__shl = function(a, b) return "x" << 1 end
local o = setmetatable({ t = {} }, mt)
local o2 = setmetatable({ t = {} }, mt)
T("m.index", function() return o.key end)
T("m.newindex", function() o.key = {} end)
T("m.add", function() return o + {} end)
T("m.call", function() return o({}) end)
T("m.call2", function() return o("abc", 2, "x") end)
T("m.concat", function() return { 1, {} } .. o end)
T("m.len", function() return #o end)
T("m.eq", function() return o == o2 end)
T("m.lt", function() return o < o2 end)
T("m.unm", function() return -o end)
T("m.close", function() local x <close> = o end)
T("m.tostring", function() return tostring(o) end)
T("m.idiv", function() return o // 1 end)
T("m.mod", function() return o % 1 end)
T("m.band", function() return o & 1 end)
T("m.shl", function() return o << 1 end)
T("m.gt", function() return o > o2 end)
T("m.ne", function() return o ~= o2 end)
T("m.sortlt", function() local t = { o, o2, o }; table.sort(t); return #t end)
T("m.concatfn", function() return table.concat({ o }) end)
T("m.gsubidx", function() return ("ab"):gsub("%w", o) end)
T("m.ipairs", function() for i, v in ipairs(o) do end end)
T("m.print", function() print(o) end)
T("m.error_in_tostring_print", function() print(setmetatable({}, { __tostring = function() error("TS") end })) end)
T("m.error_in_name", function() return string.rep(setmetatable({}, { __name = "N", __tostring = error })) end)
