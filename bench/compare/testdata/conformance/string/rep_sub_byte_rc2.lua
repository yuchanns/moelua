-- string/rep_sub_byte_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from rep_sub_byte.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "rev.5",
  },
}
local reps = { {"a",0}, {"a",-1}, {"ab",3}, {"ab",3,","}, {"",5}, {"",5,"x"}, {"x",1,""}, {"ab",2,""}, {"ab",0,","}, {"ab",1,","}, {"a",2.0}, {"a","3"}, {"a"," 2 "}, {"a",math.mininteger}, {1,3}, {1.5,2}, {"a",3,1} }
for i, r in ipairs(reps) do T("rep." .. i, function() return string.rep(table.unpack(r, 1, 3)) end) end
local s = "hello world"
local idx = { 0, 1, -1, 5, -5, 11, 12, -11, -12, -100, 100, math.maxinteger, math.mininteger, math.mininteger + 1 }
for _, i in ipairs(idx) do
  T("sub1." .. i, function() return string.sub(s, i) end)
  for _, j in ipairs({ 0, -1, 3, 100, math.mininteger, math.maxinteger }) do
    T("sub2." .. i .. "." .. j, function() return string.sub(s, i, j) end)
  end
end
for _, i in ipairs({ 0, 1, -1, 3, 12, -12 }) do
  T("byte1." .. i, function() return string.byte(s, i) end)
  for _, j in ipairs({ 0, -1, 5, 100, math.mininteger }) do
    T("byte2." .. i .. "." .. j, function() return string.byte(s, i, j) end)
  end
end
T("rev.5", function() return string.reverse() end)
