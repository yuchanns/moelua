-- meta/neighbors.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "tl.field.2000", "tl.int.2000", "tl.strvar.2000", "tl.flt.2000", "tl.tblkey.2000",
    "tl.method.2000", "tl.global.2000", "tl.strmeta.2000", "tl.udstart.2000",
  },
}
-- neighbours of observed differences: tag-loop depth per access path, string arith metamethods
local function chain(n, leaf)
  local t = leaf
  for i = 1, n do t = setmetatable({}, {__index = t}) end
  return t
end
for _, n in ipairs({1998, 1999, 2000, 2001}) do
  T("tl.field." .. n, function() return chain(n, {v = 1}).v end)
  T("tl.int." .. n, function() return chain(n, {[7] = 1})[7] end)
  T("tl.strvar." .. n, function() local k = "v"; return chain(n, {v = 1})[k] end)
  T("tl.flt." .. n, function() return chain(n, {[1.5] = 1})[1.5] end)
  T("tl.tblkey." .. n, function() local k = {}; local t = chain(n, {[k] = 1}); return t[k] end)
  T("tl.method." .. n, function() return chain(n, {m = function() return "m" end}):m() end)
  T("tl.fnleaf." .. n, function() return chain(n - 1, setmetatable({}, {__index = function() return "fn" end})).v end)
  T("tl.miss." .. n, function() return chain(n, {}).v end)
  T("tl.global." .. n, function() local _ENV = chain(n, {gg = "g"}); return gg end)
  T("tl.rawget_miss." .. n, function() local t = chain(n, {}); return rawget(t, "v") end)
  T("tl.newidx." .. n, function()
    local leaf = {}
    local t = leaf
    for i = 1, n do t = setmetatable({}, {__newindex = t}) end
    t.v = 1
    return rawget(leaf, "v")
  end)
  T("tl.newidx_int." .. n, function()
    local leaf = {}
    local t = leaf
    for i = 1, n do t = setmetatable({}, {__newindex = t}) end
    t[3] = 1
    return rawget(leaf, 3)
  end)
  T("tl.strmeta." .. n, function()
    local t = "str"
    local mt = getmetatable("")
    return chain(n, {len = 5}).len
  end)
  T("tl.udstart." .. n, function()
    local old = getmetatable(io.stdout).__index
    return chain(n, {v = 1}).v
  end)
end
-- string arithmetic via string metatable (lstrlib trymt)
T("sa.unmnum", function() return -"10", -"0x10", -" 2.5 " end)
T("sa.add", function() return "abc" + 1 end)
T("sa.add2", function() return 1 + "abc" end)
T("sa.add3", function() return "a" + "b" end)
T("sa.addtbl", function() return "1" + {} end)
T("sa.addtbl2", function() return {} + "1" end)
T("sa.addbool", function() return "1" + true end)
T("sa.mul", function() local s = "x"; return s * 2 end)
T("sa.div", function() return "x" / "2" end)
T("sa.mod", function() return "x" % 2 end)
T("sa.pow", function() return "x" ^ 2 end)
T("sa.idiv", function() return "x" // 2 end)
T("sa.mod0f", function() return "1.0" % "0" end)
T("sa.band", function() return "x" & 1 end)
T("sa.bandflt", function() return "1.5" & 1 end)
T("sa.bnot", function() return ~"x" end)
T("sa.bnot2", function() return ~"3" end)
T("sa.shl", function() return "1" << "x" end)
T("sa.nil", function() return "1" + nil end)
T("sa.fn", function() return "1" + print end)
T("sa.namedtbl", function() return "1" + setmetatable({}, {__name = "Q"}) end)
T("sa.mmoverride", function() local smt = getmetatable(""); local old = smt.__add; smt.__add = nil; local ok, e = pcall(function() return "1" + 1 end); smt.__add = old; return ok, e end)
T("sa.mmoverride2", function() local smt = getmetatable(""); local old = smt.__unm; smt.__unm = nil; local ok, e = pcall(function() return -"1" end); smt.__unm = old; return ok, e end)
T("sa.mmoverride3", function() local smt = getmetatable(""); local old = smt.__add; smt.__add = function() return "custom" end; local r = "1" + 1; smt.__add = old; return r end)
T("sa.rawstr", function() local smt = getmetatable(""); return type(smt.__add), type(smt.__unm), type(smt.__bnot), type(smt.__concat) end)
T("sa.mmcall_direct", function() return getmetatable("").__add("1", "2") end)
T("sa.mmcall_direct2", function() return getmetatable("").__add("x", "2") end)
T("sa.mmcall_direct3", function() return getmetatable("").__add({}, {}) end)
T("sa.mmcall_direct4", function() return getmetatable("").__unm("3") end)
