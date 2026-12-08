-- meta/neighbors_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from neighbors.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "sa.idiv0", "sa.mod0",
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
T("sa.idiv0", function() return "1" // "0" end)
T("sa.mod0", function() return "1" % "0" end)
