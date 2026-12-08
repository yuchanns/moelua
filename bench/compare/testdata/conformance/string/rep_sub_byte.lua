-- string/rep_sub_byte.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
local reps = { {"a",0}, {"a",-1}, {"ab",3}, {"ab",3,","}, {"",5}, {"",5,"x"}, {"x",1,""}, {"ab",2,""}, {"ab",0,","}, {"ab",1,","}, {"a",2.0}, {"a","3"}, {"a"," 2 "}, {"a",math.mininteger}, {1,3}, {1.5,2}, {"a",3,1} }
for i, r in ipairs(reps) do T("rep." .. i, function() return string.rep(table.unpack(r, 1, 3)) end) end
T("rep.fl", function() return string.rep("a", 2.5) end)
T("rep.inf", function() return string.rep("a", 1/0) end)
T("rep.nan", function() return string.rep("a", 0/0) end)
T("rep.str", function() return string.rep("a", "x") end)
T("rep.septbl", function() return string.rep("a", 2, {}) end)
local s = "hello world"
local idx = { 0, 1, -1, 5, -5, 11, 12, -11, -12, -100, 100, math.maxinteger, math.mininteger, math.mininteger + 1 }
for _, i in ipairs(idx) do
  T("sub1." .. i, function() return string.sub(s, i) end)
  for _, j in ipairs({ 0, -1, 3, 100, math.mininteger, math.maxinteger }) do
    T("sub2." .. i .. "." .. j, function() return string.sub(s, i, j) end)
  end
end
T("sub.fl", function() return string.sub(s, 2.0, 3.0) end)
T("sub.fl2", function() return string.sub(s, 2.5) end)
T("sub.str", function() return string.sub(s, "2", "3") end)
T("sub.strbad", function() return string.sub(s, "x") end)
T("sub.num", function() return string.sub(12345, 2, 3) end)
T("sub.flt", function() return string.sub(1.5, 1, 2) end)
T("sub.big", function() return string.sub(s, 2^63) end)
T("sub.nil", function() return string.sub(s, nil) end)
T("sub.nil2", function() return string.sub(s, 1, nil) end)
for _, i in ipairs({ 0, 1, -1, 3, 12, -12 }) do
  T("byte1." .. i, function() return string.byte(s, i) end)
  for _, j in ipairs({ 0, -1, 5, 100, math.mininteger }) do
    T("byte2." .. i .. "." .. j, function() return string.byte(s, i, j) end)
  end
end
T("byte.empty", function() return string.byte("") end)
T("byte.none", function() return string.byte() end)
T("byte.hi", function() return string.byte("\255\128\0") end)
T("byte.all", function() return string.byte("\0\1\2", 1, -1) end)
T("byte.fl", function() return string.byte("abc", 1.5) end)
T("byte.maxint", function() return string.byte("abc", math.maxinteger, math.maxinteger) end)
T("byte.minmax", function() return select("#", string.byte("abc", math.mininteger, math.maxinteger)) end)
T("char.none", function() return string.char() end)
T("char.0", function() return string.char(0, 255, 65) end)
T("char.256", function() return string.char(256) end)
T("char.neg", function() return string.char(-1) end)
T("char.fl", function() return string.char(65.0) end)
T("char.fl2", function() return string.char(65.5) end)
T("char.str", function() return string.char("65") end)
T("char.strx", function() return string.char("x") end)
T("char.nil", function() return string.char(65, nil) end)
T("char.big", function() return string.char(2^53) end)
T("char.many", function() return #string.char(table.unpack((function() local t = {} for i = 1, 200 do t[i] = i end return t end)())) end)
T("rev.1", function() return string.reverse("") end)
T("rev.2", function() return string.reverse("ab\0c") end)
T("rev.3", function() return string.reverse(123) end)
T("rev.4", function() return string.reverse(1.25) end)
T("lower.1", function() return string.lower("AbC\200\0Z") end)
T("upper.1", function() return string.upper("aBc\233\0z") end)
T("lower.n", function() return string.lower(12) end)
T("upper.f", function() return string.upper(-0.0) end)
T("upper.inf", function() return string.upper(1/0) end)
T("len.1", function() return string.len("a\0b") end)
T("len.n", function() return string.len(123) end)
T("len.f", function() return string.len(1e100) end)
T("len.t", function() return string.len({}) end)
T("len.op", function() return #"abc\0" end)
