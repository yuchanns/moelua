-- debug/metauv_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from metauv.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "gm.none", "sm.err.badmt", "sm.err.badmt_str", "sm.err.none", "sm.err.one",
    "uv.set_file_noval",
  },
}
-- debug.getmetatable/setmetatable on primitives, getuservalue/setuservalue, getregistry
local prims = { { "nil", nil }, { "bool", true }, { "num", 1 }, { "flt", 1.5 }, { "str", "s" }, { "fn", print }, { "lfn", function() end }, { "thread", coroutine.create(print) } }
for _, p in ipairs(prims) do
  T("gm." .. p[1], function() local m = debug.getmetatable(p[2]); return type(m), m == getmetatable(p[2]) end)
end
T("gm.none", function() return debug.getmetatable() end)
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
T("sm.err.badmt", function() return debug.setmetatable({}, 1) end)
T("sm.err.badmt_str", function() return debug.setmetatable({}, "x") end)
T("sm.err.none", function() return debug.setmetatable() end)
T("sm.err.one", function() return debug.setmetatable({}) end)
-- uservalue
T("uv.set_file_noval", function() return debug.setuservalue(io.stdout) end)
-- registry
-- debug library contents
