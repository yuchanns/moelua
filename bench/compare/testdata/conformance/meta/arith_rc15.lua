-- meta/arith_rc15.lua: cases that differ from C Lua 5.5.1 for RC15 (unary minus on a non-numeric string message).
-- Split from arith.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- arithmetic / bitwise metamethods
local ev = {"add", "sub", "mul", "div", "mod", "pow", "unm", "idiv", "band", "bor", "bxor", "shl", "shr", "bnot"}
local mt = {}
for _, e in ipairs(ev) do mt["__" .. e] = function(a, b) return e .. ":" .. type(a) .. "," .. type(b) end end
local o = setmetatable({}, mt)
local mt2 = {__add = function(a, b) return "L" end}
local mt3 = {__add = function(a, b) return "R" end}
T("ar.err.unmstr", function() local a = "x"; return -a end)
