-- errors/deepparse.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "dp.paren195", "dp.paren196", "dp.tbl196", "dp.paren197", "dp.do197", "dp.tbl197",
    "dp.paren198", "dp.do198", "dp.tbl198", "dp.paren199", "dp.do199", "dp.tbl199", "dp.paren200",
    "dp.do200", "dp.tbl200",
  },
}
-- parser C-stack overflow: message handler interaction (luaE_checkcstack -> luaG_runerror calls L->errfunc)
local deep = "x = " .. string.rep("(", 300) .. "1" .. string.rep(")", 300)
local function L(id, src) local f, e = load(src, "=d"); print("[" .. id .. "] " .. S(f) .. " " .. tostring(e):gsub("\n", " | ")) end
for _, n in ipairs({ 190, 195, 196, 197, 198, 199, 200 }) do
  T("dp.paren" .. n, function() local f, e = load("return " .. string.rep("(", n) .. "1" .. string.rep(")", n), "=d"); return f and f() or e end)
  T("dp.do" .. n, function() local f, e = load(string.rep("do ", n) .. string.rep("end ", n), "=d"); return f ~= nil, e end)
  T("dp.tbl" .. n, function() local f, e = load("return " .. string.rep("{", n) .. string.rep("}", n), "=d"); return f ~= nil, e end)
end
