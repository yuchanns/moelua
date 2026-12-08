-- gc/options_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from options.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "o.param.num",
  },
}
-- collectgarbage options: return types and values (never the count value itself)
for _, p in ipairs { "pause", "stepmul", "stepsize", "minormul", "majorminor", "minormajor" } do
  T("o.param." .. p, function() return math.type(collectgarbage("param", p)) end)
  T("o.param.set." .. p, function() local old = collectgarbage("param", p); local r = collectgarbage("param", p, old); return r == old, collectgarbage("param", p) == old end)
  T("o.param.roundtrip." .. p, function() local old = collectgarbage("param", p); collectgarbage("param", p, 100); local v = collectgarbage("param", p); collectgarbage("param", p, old); return v end)
  T("o.param.zero." .. p, function() local old = collectgarbage("param", p); collectgarbage("param", p, 0); local v = collectgarbage("param", p); collectgarbage("param", p, old); return v end)
  T("o.param.odd." .. p, function() local old = collectgarbage("param", p); collectgarbage("param", p, 37); local v = collectgarbage("param", p); collectgarbage("param", p, old); return v end)
  T("o.param.big." .. p, function() local old = collectgarbage("param", p); collectgarbage("param", p, 100000); local v = collectgarbage("param", p); collectgarbage("param", p, old); return v end)
  T("o.param.neg." .. p, function() local old = collectgarbage("param", p); local r = table.pack(pcall(collectgarbage, "param", p, -1)); local v = collectgarbage("param", p); collectgarbage("param", p, old); return r[1], v end)
end
T("o.param.num", function() return collectgarbage("param", 1) end)
