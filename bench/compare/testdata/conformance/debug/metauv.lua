-- debug/metauv.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- debug.getmetatable/setmetatable on primitives, getuservalue/setuservalue, getregistry
local prims = { { "nil", nil }, { "bool", true }, { "num", 1 }, { "flt", 1.5 }, { "str", "s" }, { "fn", print }, { "lfn", function() end }, { "thread", coroutine.create(print) } }
for _, p in ipairs(prims) do
  T("gm." .. p[1], function() local m = debug.getmetatable(p[2]); return type(m), m == getmetatable(p[2]) end)
end
T("gm.str_index", function() return debug.getmetatable("").__index == string end)
T("gm.prot", function() local t = setmetatable({}, { __metatable = "locked", x = 1 }); return getmetatable(t), debug.getmetatable(t).x end)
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
T("sm.num_arith", function()
  debug.setmetatable(1, { __index = math })
  local r = (5):abs()
  local r2 = (-2.5):floor()
  debug.setmetatable(1, nil)
  return r, r2
end)
T("sm.nil_concat", function()
  debug.setmetatable(nil, { __concat = function(a, b) return "NIL" end })
  local r = nil .. "x"
  debug.setmetatable(nil, nil)
  return r
end)
T("sm.bool_len", function()
  debug.setmetatable(true, { __len = function() return 42 end })
  local r = #false
  debug.setmetatable(true, nil)
  return r
end)
T("sm.fn_index", function()
  debug.setmetatable(print, { __index = { name = "fn" } })
  local r = (function() end).name
  debug.setmetatable(print, nil)
  return r
end)
T("sm.num_eq", function()
  debug.setmetatable(1, { __eq = function() return true end })
  local r = (1 == 2)
  debug.setmetatable(1, nil)
  return r
end)
T("sm.num_lt", function()
  debug.setmetatable(1, { __lt = function() return true end })
  local ok, r = pcall(function() return 1 < "x" end)
  debug.setmetatable(1, nil)
  return ok, r
end)
T("sm.str_restore", function() local old = debug.getmetatable(""); debug.setmetatable("", { __index = { up = function() return "UP" end } }); local r = ("x"):up(); debug.setmetatable("", old); return r, ("a"):upper() end)
T("sm.str_nil", function() local old = debug.getmetatable(""); debug.setmetatable("", nil); local ok, e = pcall(function() return ("x"):upper() end); debug.setmetatable("", old); return ok, e end)
T("sm.prot_bypass", function() local t = setmetatable({}, { __metatable = 1 }); local r = debug.setmetatable(t, { y = 2 }); return rawequal(r, t), debug.getmetatable(t).y end)
T("sm.tbl_ret", function() local t = {}; return rawequal(debug.setmetatable(t, nil), t) end)
-- uservalue
T("uv.tbl", function() return debug.getuservalue({}) end)
T("uv.tbl_n", function() return debug.getuservalue({}, 1) end)
T("uv.num", function() return debug.getuservalue(1) end)
T("uv.none", function() return debug.getuservalue() end)
T("uv.file", function() return debug.getuservalue(io.stdout) end)
T("uv.file1", function() return debug.getuservalue(io.stdout, 1) end)
T("uv.file2", function() return debug.getuservalue(io.stdout, 2) end)
T("uv.file0", function() return debug.getuservalue(io.stdout, 0) end)
T("uv.fileneg", function() return debug.getuservalue(io.stdout, -1) end)
T("uv.file_strn", function() return debug.getuservalue(io.stdout, "x") end)
T("uv.set_tbl", function() return debug.setuservalue({}, 1) end)
T("uv.set_file", function() return debug.setuservalue(io.stdout, 1) end)
T("uv.set_file1", function() return debug.setuservalue(io.stdout, 1, 1) end)
T("uv.set_file2", function() return debug.setuservalue(io.stdout, 1, 2) end)
T("uv.set_none", function() return debug.setuservalue() end)
T("uv.set_num", function() return debug.setuservalue(1, 1) end)
T("uv.set_strn", function() return debug.setuservalue(io.stdout, 1, "x") end)
-- registry
T("reg.type", function() return type(debug.getregistry()) end)
T("reg.loaded", function() return debug.getregistry()._LOADED == package.loaded end)
T("reg.globals", function() return debug.getregistry()[2] == _G end)
T("reg.mainthread", function() return type(debug.getregistry()[1]) end)
T("reg.mainthread_eq", function() return debug.getregistry()[1] == coroutine.running() end)
T("reg.PRELOAD", function() return debug.getregistry()._PRELOAD == package.preload end)
T("reg.int_keys", function()
  local ks = {}
  for k, v in pairs(debug.getregistry()) do if math.type(k) == "integer" then ks[#ks + 1] = k .. ":" .. type(v) end end
  table.sort(ks)
  return table.concat(ks, ",")
end)
T("reg.FILE_name", function() return getmetatable(io.stdout).__name end)
T("reg.FILE_keys", function()
  local ks = {}
  for k in pairs(getmetatable(io.stdout)) do ks[#ks + 1] = tostring(k) end
  table.sort(ks)
  return table.concat(ks, ",")
end)
T("reg.FILE_index_keys", function()
  local ks = {}
  for k in pairs(getmetatable(io.stdout).__index) do ks[#ks + 1] = tostring(k) end
  table.sort(ks)
  return table.concat(ks, ",")
end)
-- debug library contents
T("dbg.keys", function()
  local ks = {}
  for k in pairs(debug) do ks[#ks + 1] = k end
  table.sort(ks)
  return table.concat(ks, ",")
end)
T("dbg.setcstacklimit", function() return debug.setcstacklimit and debug.setcstacklimit(100) end)
