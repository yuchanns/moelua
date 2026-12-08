-- errors/deepparse_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from deepparse.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "dp.pcall", "dp.coro", "dp.paren198", "dp.paren199", "dp.tbl199", "dp.paren200", "dp.do200",
    "dp.tbl200", "dp.dumpdepth",
  },
}
-- parser C-stack overflow: message handler interaction (luaE_checkcstack -> luaG_runerror calls L->errfunc)
local deep = "x = " .. string.rep("(", 300) .. "1" .. string.rep(")", 300)
local function L(id, src) local f, e = load(src, "=d"); print("[" .. id .. "] " .. S(f) .. " " .. tostring(e):gsub("\n", " | ")) end
T("dp.pcall", function() return load(deep, "=d") end)
T("dp.coro", function() return coroutine.wrap(function() return load(deep, "=d") end)() end)
for _, n in ipairs({ 190, 195, 196, 197, 198, 199, 200 }) do
  T("dp.paren" .. n, function() local f, e = load("return " .. string.rep("(", n) .. "1" .. string.rep(")", n), "=d"); return f and f() or e end)
  T("dp.do" .. n, function() local f, e = load(string.rep("do ", n) .. string.rep("end ", n), "=d"); return f ~= nil, e end)
  T("dp.tbl" .. n, function() local f, e = load("return " .. string.rep("{", n) .. string.rep("}", n), "=d"); return f ~= nil, e end)
end
T("dp.dumpdepth", function() local src = "return " .. string.rep("function() return ", 150) .. "1" .. string.rep(" end", 150); local f = assert(load(src)); local d = string.dump(f); local g, e = load(d, "=b", "b"); return g ~= nil, e end)
