-- tables/ctor.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- table constructors, SETLIST, multret, large tables
local function D(t, n) local o = {} for i = 1, n do o[i] = tostring(t[i]) end return table.concat(o, ",") end
local function three() return 1, 2, 3 end
P("ct.multret", D({three()}, 4))
P("ct.multret_mid", D({three(), 10}, 4))
P("ct.multret_paren", D({(three())}, 4))
P("ct.multret_after", D({0, three()}, 5))
P("ct.vararg", (function(...) return D({...}, 4) end)(7, 8, 9))
P("ct.vararg_mid", (function(...) return D({..., "x"}, 4) end)(7, 8, 9))
P("ct.mixed", (function() local t = {1, 2, x = 3, 4, [10] = 5, 6}; return D(t, 4), t.x, t[10] end)())
local big = {}
local src = "return {" .. string.rep("1,", 1000) .. "}"
P("ct.big1000", #load(src)())
local src2 = "return {" .. string.rep("nil,", 60) .. "1}"
P("ct.nil60", load(src2)()[61])
local src3 = "return {" .. string.rep("x=1,", 100) .. "}"
P("ct.dupkeys", load(src3)().x)
P("ct.nested", #({{}, {{}}, {{{}}}}))
P("ct.unpack_many", select("#", table.unpack(load("return {" .. string.rep("1,", 500) .. "}")())))
P("ct.trailing", #{1, 2, 3,}, #{1; 2; 3;})
T("ct.syntax", function() return load("return {1,,2}") end)
T("ct.syntax2", function() return load("return {,}") end)
T("ct.syntax3", function() return load("return {[1]}") end)
T("ct.syntax4", function() return load("return {x}") ~= nil end)
T("ct.syntax5", function() return load("return {x=}") end)
T("ct.syntax6", function() return load("return {1 2}") end)
T("ct.syntax7", function() return load("return {") end)
T("ct.syntax8", function() return load("return {[]=1}") end)
T("ct.syntax9", function() return load("return {a.b=1}") end)
T("ct.keyexpr_err", function() local t = {[nil + 1] = 1} end)
T("ct.keynil", function() local k; local t = {[k] = 1} end)
T("ct.keynan", function() local k = 0/0; local t = {[k] = 1} end)
T("ct.many_items", function() local s = {"return {"}; for i = 1, 70000 do s[#s+1] = i .. "," end; s[#s+1] = "}"; local t = load(table.concat(s))(); return #t, t[70000] end)
T("ct.many_hash", function() local s = {"return {"}; for i = 1, 5000 do s[#s+1] = "k" .. i .. "=" .. i .. "," end; s[#s+1] = "}"; local t = load(table.concat(s))(); return t.k5000 end)
