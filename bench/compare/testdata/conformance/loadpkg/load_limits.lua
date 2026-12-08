-- loadpkg/load_limits.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- compiler limits reported via load
local function rep(s, n) return string.rep(s, n) end
T("ll.locals.200", function() local t = {} for i = 1, 200 do t[i] = "local v" .. i end; return type(load(table.concat(t, ";"))) end)
T("ll.locals.201", function() local t = {} for i = 1, 201 do t[i] = "local v" .. i end; return load(table.concat(t, ";")) end)
T("ll.locals.fn", function() local t = {} for i = 1, 201 do t[i] = "local v" .. i end; return load("local function f()\n" .. table.concat(t, ";") .. "\nend") end)
T("ll.params", function() local t = {} for i = 1, 201 do t[i] = "p" .. i end; return load("return function(" .. table.concat(t, ",") .. ") end") end)
T("ll.ups.255", function()
  local s, b = {}, {}
  for i = 1, 255 do s[#s+1] = "local u" .. i; b[#b+1] = "u" .. i end
  return load(table.concat(s, "\n") .. "\nreturn function() return " .. table.concat(b, ",") .. " end")
end)
T("ll.ups.nested", function()
  local s, b = {}, {}
  for i = 1, 150 do s[#s+1] = "local u" .. i; b[#b+1] = "u" .. i end
  local s2 = {} for i = 1, 150 do s2[#s2+1] = "local w" .. i; b[#b+1] = "w" .. i end
  return load(table.concat(s, "\n") .. "\nreturn function()\n" .. table.concat(s2, "\n") .. "\nreturn function() return " .. table.concat(b, ",") .. " end end")
end)
T("ll.not", function() return type(load("return " .. rep("not ", 150) .. "1")) end)
T("ll.concat", function() return type(load("return " .. rep("'a'..", 300) .. "'a'")) end)
T("ll.concat.run", function() return #load("return " .. rep("'a'..", 300) .. "'a'")() end)
T("ll.assign.ok", function() local t = {} for i = 1, 100 do t[i] = "a" .. i end; return type(load(table.concat(t, ",") .. " = 1")) end)
T("ll.rets", function() local t = {} for i = 1, 300 do t[i] = tostring(i) end; return select("#", load("return " .. table.concat(t, ","))()) end)
T("ll.args", function() local t = {} for i = 1, 300 do t[i] = tostring(i) end; return select("#", load("return select('#', " .. table.concat(t, ",") .. ")")()) end)
T("ll.tablector", function() local t = {} for i = 1, 70000 do t[i] = "1" end; return #load("return {" .. table.concat(t, ",") .. "}")() end)
T("ll.consts", function() local t = {} for i = 1, 70000 do t[i] = "x=" .. i .. ".5" end; return type(load(table.concat(t, "\n"))) end)
T("ll.strconsts", function() local t = {} for i = 1, 70000 do t[i] = "x='" .. i .. "'" end; return type(load(table.concat(t, "\n"))) end)
T("ll.jump", function() return type(load("if x then " .. rep("y=1;", 40000) .. " end")) end)
T("ll.label.dup", function() return load("::l:: do ::l:: end") end)
T("ll.label.dupsame", function() return load("::l:: ::l::") end)
T("ll.goto.local", function() return load("goto l; local x; ::l:: print(x)") end)
T("ll.goto.local.end", function() return type(load("do goto l; local x; ::l:: end")) end)
T("ll.goto.into", function() return load("goto l; do ::l:: end") end)
T("ll.goto.cont", function() return load("for i=1,2 do if i then goto continue end local q = 1 ::continue:: end") end)
T("ll.line.big", function() return load(rep("\n", 5000) .. "x = = 1") end)
T("ll.longline", function() return load("x = " .. rep("1+", 3000) .. "") end)
T("ll.number.big", function() return load("return " .. rep("9", 400))() end)
T("ll.number.hexbig", function() return load("return 0x" .. rep("f", 40))() end)
T("ll.number.hexfloat", function() return load("return 0x1p" .. rep("9", 30))() end)
T("ll.name.long", function() return load("local " .. rep("n", 100000) .. " = 7; return " .. rep("n", 100000))() end)
