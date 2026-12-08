-- memlimit/limits.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- allocation limits: huge sizes that C Lua rejects (or handles) quickly, each kept
-- under ~200 MB and a fraction of a second in C Lua
T("fmt.p", function() return string.format("%.9999999999f", 1) end)

T("fmt.w", function() return string.format("%9999999999d", 1) end)

T("mem.cg", function() local t = {} for i = 1, 2^20 do t[i] = {} end; t = nil; collectgarbage(); return type(collectgarbage("count")) end)

T("pk.bigc", function() return #string.pack("c99999999999999999999", "") end)

T("pk.c18", function() return #string.pack("c999999999999999999", "") end)

T("pk.c2p50", function() return #string.pack("c1125899906842624", "") end)

T("pk.c2p62", function() return #string.pack("c4611686018427387904", "") end)

T("pk.ccc", function() return #string.pack("c4611686018427387904c4611686018427387904c4611686018427387904", "", "", "") end)

T("pk.cmax", function() return #string.pack("c9223372036854775807", "") end)




T("pk.ps18", function() return string.packsize("c999999999999999999") end)

T("pk.ps18b", function() return string.packsize(string.rep("c999999999999999999", 10)) end)
















T("rep.maxint", function() return #string.rep("x", math.maxinteger) end)

T("rep.ovf", function() return #string.rep("abc", math.maxinteger // 2) end)


T("rep.ovfsep2", function() return #string.rep("a", 2^62, "bc") end)

T("rep.ovfsep3", function() return #string.rep("a", 2^62 - 1, "b") end)


T("sb.gsub_pct", function() return #string.gsub(string.rep("x", 2^20), "x", "%0%0%0%0") end)



T("sb.utf8", function() local t = {} for i = 1, 100000 do t[i] = 0x7FFFFFFF end; return #utf8.char(table.unpack(t)) end)

T("st.1", function() local t = {} for i = 1, 300000 do t[i] = i end; return select("#", table.unpack(t)) end)

T("st.char5", function() return #string.char(table.unpack(setmetatable({}, {__index = function() return 65 end}), 1, 500000)) end)

T("st.fmtargs", function() local t = {} for i = 1, 200000 do t[i] = "a" end; return #string.format(string.rep("%s", 200000), table.unpack(t)) end)

T("st.pack", function() local t = {} for i = 1, 999000 do t[i] = i end; return table.pack(table.unpack(t)).n end)

T("st.ret", function() local t = {} for i = 1, 999000 do t[i] = i end; local function f() return table.unpack(t) end; return select("#", f()) end)

T("st.tailret", function() local t = {} for i = 1, 999000 do t[i] = i end; local function f() return table.unpack(t) end; local function g() return f() end; return select("#", g()) end)

T("st.utf8", function() return utf8.char(table.unpack(setmetatable({}, {__index = function() return 65 end}), 1, 1000001)) end)




T("ti.len", function() local t = setmetatable({}, {__len = function() return math.maxinteger end}); table.insert(t, 1); return t[math.mininteger] end)

T("ti.lenbad", function() local t = setmetatable({}, {__len = function() return "x" end}); return table.insert(t, 1) end)

T("ti.lenfl", function() local t = setmetatable({}, {__len = function() return 1.5 end}); return table.insert(t, 1) end)

T("ti.lenstr", function() local t = setmetatable({}, {__len = function() return "3" end}); table.insert(t, 1); return t[4] end)

T("ti.pos", function() local t = setmetatable({}, {__len = function() return math.maxinteger end}); table.insert(t, 1, 1) end)

T("ti.rmmin", function() local t = setmetatable({}, {__len = function() return math.mininteger end}); return table.remove(t) end)





T("tm.big", function() local t = table.move({}, 1, 2^22, 1, {}); return #t end)

T("tm.big2", function() local t = {}; table.move({}, 1, 2^22, 2^40, t); return next(t) end)

T("tm.dmax", function() return #table.move({1, 2, 3}, 1, 3, math.maxinteger) end)

T("tm.dmax1", function() return #table.move({1, 2, 3}, 1, 3, math.maxinteger - 1) end)

T("tm.dmax2", function() local t = table.move({1, 2, 3}, 1, 3, math.maxinteger - 2); return t[math.maxinteger] end)

T("tm.many", function() return #table.move({1, 2, 3}, -1, math.maxinteger, 1) end)

T("tm.min", function() return #table.move({1, 2, 3}, math.mininteger, -1, 1) end)

T("tm.wrap", function() return #table.move({1, 2, 3}, 1, math.maxinteger, 2) end)

T("tm.zero", function() return #table.move({1, 2, 3}, 0, math.maxinteger, 1) end)

T("up.1e6", function() return select("#", table.unpack({}, 1, 999900)) end)


T("up.1e6c", function() return select("#", table.unpack({}, 1, 1000001)) end)

T("up.2p31", function() return table.unpack({}, 1, 2^31) end)


T("up.byte1e6", function() return select("#", string.byte(string.rep("x", 999000), 1, -1)) end)

T("up.max", function() return table.unpack({}, 1, math.maxinteger) end)

T("up.maxmax", function() return table.unpack({}, math.maxinteger, math.maxinteger) end)

T("up.maxmin", function() return table.unpack({}, math.maxinteger, math.mininteger) end)

T("up.minmax", function() return table.unpack({}, math.mininteger, math.maxinteger) end)


T("up.unpk1e6", function() return select("#", string.unpack(string.rep("b", 999000), string.rep("x", 999000))) end)
