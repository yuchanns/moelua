-- argerr/insidemeta_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from insidemeta.lua; sibling cases live in adjacent scripts.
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
T("m.le", function() return o <= o2 end)
T("m.ge", function() return o >= o2 end)
