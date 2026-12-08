-- string/find_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from find.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "find.initfl2",
  },
}
local subj = "hello world, Hello 123 abc_def 0x1F\0end"
local pats = { "o", "l+", "l-", "l*", "lo?", "^h", "^w", "d$", "end$", "%a+", "%d+", "%s", "%p", "%w+", "%x+", "%u", "%l+", "%c", "%g+", "[%a_]+", "[^%s]+", "[a-f]+", "[%]]", "[]]", "[^]]+", "[a-]", "[-a]", "%.", ".", "", "^", "$", "^$", "(o)(r)", "()o()", "(h)(e)(l)", "%bab", "%b()", "%f[%w]%w+", "%f[%W]", "%f[%z]", "%f[%a]%a+$", "(l)%1", "%0", "[%z]", "%z", "\0", "x*$", "(%d+)", "1(2)3", ".-(%d)", "^(.-)o" }
for i, p in ipairs(pats) do
  T("find." .. i, function() return string.find(subj, p) end)
  T("findp." .. i, function() return string.find(subj, p, 1, true) end)
  T("match." .. i, function() return string.match(subj, p) end)
  T("findi." .. i, function() return string.find(subj, p, -5) end)
end
local inits = { 0, 1, -1, 5, 100, -100, math.mininteger, math.maxinteger, 41, 42, 43 }
for _, i in ipairs(inits) do
  T("fi." .. i, function() return string.find(subj, "", i) end)
  T("fip." .. i, function() return string.find(subj, "", i, true) end)
  T("fm." .. i, function() return string.match(subj, "()", i) end)
  T("fio." .. i, function() return string.find(subj, "o", i) end)
end
T("find.initfl2", function() return string.find("abc", "b", 1.5) end)
