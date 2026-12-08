-- debug/metauv_rc22.lua: cases that differ from C Lua 5.5.1 for RC22 (package library defaults and registry layout).
-- Split from metauv.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "reg.FILE", "reg.FILE_eq", "reg.CLIBS", "reg.keys_str",
  },
}
-- debug.getmetatable/setmetatable on primitives, getuservalue/setuservalue, getregistry
local prims = { { "nil", nil }, { "bool", true }, { "num", 1 }, { "flt", 1.5 }, { "str", "s" }, { "fn", print }, { "lfn", function() end }, { "thread", coroutine.create(print) } }
for _, p in ipairs(prims) do
  T("gm." .. p[1], function() local m = debug.getmetatable(p[2]); return type(m), m == getmetatable(p[2]) end)
end
for _, p in ipairs(prims) do
  if p[1] ~= "str" then
    T("sm." .. p[1], function()
      local r = debug.setmetatable(p[2], { __index = function(_, k) return "mt:" .. tostring(k) end, __call = function() return "called" end })
      local a = rawequal(r, p[2])
      local ok1, v1 = pcall(function() return (p[2]).foo end)
      local ok2, v2 = pcall(function() return (p[2])() end)
      debug.setmetatable(p[2], nil)
      return a, ok1, v1, ok2, v2
    end)
  end
end
-- uservalue
-- registry
T("reg.FILE", function() return type(debug.getregistry()["FILE*"]) end)
T("reg.FILE_eq", function() return debug.getregistry()["FILE*"] == getmetatable(io.stdout) end)
T("reg.CLIBS", function() return type(debug.getregistry()._CLIBS) end)
T("reg.keys_str", function()
  local ks = {}
  for k in pairs(debug.getregistry()) do if type(k) == "string" then ks[#ks + 1] = k end end
  table.sort(ks)
  return table.concat(ks, ",")
end)
-- debug library contents
