-- loadpkg/chunkid_rc18.lua: cases that differ from C Lua 5.5.1 for RC18 (embedded NUL in chunk names and searchpath).
-- Split from chunkid.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "ci.rt.23", "ci.src.23", "ci.src.29", "ci.src.30", "ci.rt.31", "ci.syn.31", "ci.src.31",
    "ci.rt.32", "ci.syn.32", "ci.src.32",
  },
}
-- chunk name formatting (luaO_chunkid) in runtime errors, syntax errors, getinfo short_src
local names = {
  "=", "=x", "@", "@x", "", "x", "x\ny", "\nx", "x\r", "[string]", "=" .. string.rep("e", 59), "=" .. string.rep("e", 60),
  "=" .. string.rep("e", 61), "@" .. string.rep("a", 58), "@" .. string.rep("a", 59), "@" .. string.rep("a", 60),
  "@" .. string.rep("a", 61), string.rep("s", 40), string.rep("s", 41), string.rep("s", 42), string.rep("s", 43),
  string.rep("s", 44), string.rep("s", 45), string.rep("s", 46), string.rep("s", 100), "ab\ncd" .. string.rep("z", 60),
  "=a\nb", "@a\nb", "\0", "a\0b", "=a\0b", "@a\0b", "\128\255", "\t", "...", "...x",
}
for i, n in ipairs(names) do
  T("ci.rt." .. i, function() return pcall(load("error('E')", n)) end)
  T("ci.syn." .. i, function() return load("x = = 1", n) end)
  T("ci.src." .. i, function() local i = debug.getinfo(load("return 1", n), "S"); return i.short_src, i.source == n end)
end
for i, src in ipairs { "error'E'", "\nerror'E'", "error'E'\n", string.rep(" ", 50) .. "error'E'", "error'E' --" .. string.rep("c", 40), "x=1\nerror'E'", "\rerror'E'", "error'E'\r\n" } do
  T("ci.def." .. i, function() return pcall(load(src)) end)
  T("ci.defsrc." .. i, function() return debug.getinfo(load(src), "S").short_src end)
end
