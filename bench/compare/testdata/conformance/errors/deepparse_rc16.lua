-- errors/deepparse_rc16.lua: cases that differ from C Lua 5.5.1 for RC16 (parser C stack overflow raised as a syntax error).
-- Split from deepparse.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "dp.top", "dp.xpcall", "dp.xpcall_tb", "dp.xpcall_err", "dp.xpcall_nonstr", "dp.braces",
    "dp.do", "dp.concat", "dp.pow", "dp.unary", "dp.not", "dp.func", "dp.if", "dp.paren195",
    "dp.paren196", "dp.tbl196", "dp.paren197", "dp.do197", "dp.tbl197", "dp.do198", "dp.tbl198",
    "dp.do199",
  },
}
-- parser C-stack overflow: message handler interaction (luaE_checkcstack -> luaG_runerror calls L->errfunc)
local deep = "x = " .. string.rep("(", 300) .. "1" .. string.rep(")", 300)
local function L(id, src) local f, e = load(src, "=d"); print("[" .. id .. "] " .. S(f) .. " " .. tostring(e):gsub("\n", " | ")) end
L("dp.top", deep)
T("dp.xpcall", function() return xpcall(function() return load(deep, "=d") end, function(m) return "H:" .. tostring(m) end) end)
T("dp.xpcall_tb", function() return xpcall(function() local f, e = load(deep, "=d"); return f, (tostring(e):gsub("\n", " | ")) end, debug.traceback) end)
T("dp.xpcall_err", function() return xpcall(function() return load(deep, "=d") end, function(m) error("hfail") end) end)
T("dp.xpcall_nonstr", function() return xpcall(function() local f, e = load(deep, "=d"); return f, type(e) end, function(m) return {} end) end)
T("dp.braces", function() return xpcall(function() return load("x = " .. string.rep("{", 300) .. string.rep("}", 300), "=d") end, function(m) return "H:" .. m end) end)
T("dp.do", function() return xpcall(function() return load(string.rep("do ", 300) .. string.rep("end ", 300), "=d") end, function(m) return "H:" .. m end) end)
T("dp.concat", function() return xpcall(function() return load("x = 'a' .. " .. string.rep("'b' .. ", 300) .. "'c'", "=d") end, function(m) return "H:" .. m end) end)
T("dp.pow", function() return xpcall(function() return load("return " .. string.rep("2^", 300) .. "2", "=d") end, function(m) return "H:" .. m end) end)
T("dp.unary", function() return xpcall(function() return load("return " .. string.rep("- ", 300) .. "2", "=d") end, function(m) return "H:" .. m end) end)
T("dp.not", function() return xpcall(function() return load("return " .. string.rep("not ", 300) .. "2", "=d") end, function(m) return "H:" .. m end) end)
T("dp.func", function() return xpcall(function() return load(string.rep("function f() ", 300) .. string.rep("end ", 300), "=d") end, function(m) return "H:" .. m end) end)
T("dp.if", function() return xpcall(function() return load(string.rep("if x then ", 300) .. string.rep("end ", 300), "=d") end, function(m) return "H:" .. m end) end)
for _, n in ipairs({ 190, 195, 196, 197, 198, 199, 200 }) do
  T("dp.paren" .. n, function() local f, e = load("return " .. string.rep("(", n) .. "1" .. string.rep(")", n), "=d"); return f and f() or e end)
  T("dp.do" .. n, function() local f, e = load(string.rep("do ", n) .. string.rep("end ", n), "=d"); return f ~= nil, e end)
  T("dp.tbl" .. n, function() local f, e = load("return " .. string.rep("{", n) .. string.rep("}", n), "=d"); return f ~= nil, e end)
end
