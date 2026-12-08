-- debug/getlocal_nt.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- getlocal without tail calls; temporaries and vararg indices
local function L(level)
  local o, i = {}, 1
  while true do
    local n, v = debug.getlocal(level + 1, i)
    if not n then break end
    o[#o + 1] = n .. "=" .. S(v)
    i = i + 1
  end
  local j = -1
  while true do
    local n, v = debug.getlocal(level + 1, j)
    if not n then break end
    o[#o + 1] = n .. "@" .. j .. "=" .. S(v)
    j = j - 1
  end
  return table.concat(o, " ")
end
T("nt.params", function() local function f(a, b, c) local d = 4; local r = L(1); return r end; return (f(1, "x")) end)
T("nt.varargs", function() local function f(a, ...) local z = 9; local r = L(1); return r end; return (f(1, 2, 3, nil)) end)
T("nt.varargs0", function() local function f(...) local r = L(1); return r end; return (f()) end)
T("nt.varargs_nil", function() local function f(...) local r = L(1); return r end; return (f(nil, nil)) end)
T("nt.scoped", function() local a = 1; do local b = 2 end; local c = 3; local r = L(1); return r end)
T("nt.const", function() local k <const> = 10; local s <const> = "str"; local t <const> = {}; local r = L(1); return r end)
T("nt.const2", function() local k <const> = 10; local y = k + 1; local r = L(1); return r end)
T("nt.close", function() local r; do local x <close> = nil; local y <close> = false; r = L(1) end; return r end)
T("nt.forin4", function() local r; for k, v in next, { 5 } do r = L(1) end; return r end)
T("nt.fornum", function() local r; for i = 3, 3, 1 do r = L(1) end; return r end)
T("nt.argexpr", function() local a = 1; local r = tostring(L(1)); return r end)
T("nt.callargs", function() local a = 1; local r = select(1, 10, 20, L(1)); return r end)
T("nt.concat", function() local a = "p"; local r = a .. "|" .. L(1); return r end)
T("nt.tblctor", function() local a = 1; local r = { 7, 8, L(1) }; return r[3] end)
T("nt.method", function() local o = { m = function(self, x) local r = L(1); return r end }; local r = o:m(5); return r end)
T("nt.main_chunk", function() local f = load("local a, b = 1, 2\nlocal r = (...)(1)\nreturn r"); local r = f(L); return r end)
T("nt.chunk_varargs", function() local f = load("local a = 1\nlocal r = (...)(1)\nreturn r"); local r = f(L, 2, 3); return r end)
T("nt.level2", function() local outer = 1; local function g() local r = L(2); return r end; local r = g(); return r end)
T("nt.tailcaller", function() local function g() local r = L(2); return r end; local function h(x) return g() end; local r = h(1); return r end)
T("nt.vararg_gap", function()
  local function f(...)
    local a = 1
    local o = {}
    for i = -1, -4, -1 do local n, v = debug.getlocal(1, i); o[#o + 1] = tostring(n) .. "=" .. tostring(v) end
    return table.concat(o, " ")
  end
  local r = f("a", nil, "c")
  return r
end)
T("nt.set_vararg_then_read", function()
  local function f(...) debug.setlocal(1, -1, "Z"); local a, b = ...; return a, b end
  local x, y = f(1, 2)
  return x, y
end)
T("nt.set_param_then_read", function()
  local function f(a, b) debug.setlocal(1, 2, "B"); return a, b end
  local x, y = f(1, 2)
  return x, y
end)
T("nt.set_temp", function()
  local function f(a)
    local n = debug.setlocal(1, 3, "T")
    return n
  end
  local r = f(1)
  return r
end)
