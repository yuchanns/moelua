-- meta/close.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- to-be-closed variables and __close
local function cl(log, name, err)
  return setmetatable({}, {__close = function(o, e) log[#log+1] = name .. ":" .. tostring(e); if err then error(err, 0) end end})
end
T("close.order", function()
  local log = {}
  do local a <close> = cl(log, "a"); local b <close> = cl(log, "b"); local c <close> = cl(log, "c") end
  return table.concat(log, " ")
end)
T("close.nil", function() local log = {}; do local a <close> = nil; local b <close> = false; local c <close> = cl(log, "c") end; return table.concat(log, " ") end)
T("close.bad", function() local a <close> = 1 end)
T("close.badtbl", function() local a <close> = {} end)
T("close.badstr", function() local x <close> = "s" end)
T("close.badfn", function() local fn <close> = print end)
T("close.badmt", function() local a <close> = setmetatable({}, {__close = 1}) end)
T("close.badmt_after", function() local a <close> = setmetatable({}, {}); getmetatable(a).__close = nil end)
T("close.removed", function() local mt = {__close = function() end}; local a <close> = setmetatable({}, mt); mt.__close = nil end)
T("close.removed2", function() local mt = {__close = function() end}; local a <close> = setmetatable({}, mt); mt.__close = 7 end)
T("close.errnormal", function() local log = {}; local ok, e = pcall(function() local a <close> = cl(log, "a", "EA") end); return ok, e, table.concat(log, " ") end)
T("close.errchain", function()
  local log = {}
  local ok, e = pcall(function()
    local a <close> = cl(log, "a", "EA")
    local b <close> = cl(log, "b", "EB")
    error("BODY", 0)
  end)
  return ok, e, table.concat(log, " ")
end)
T("close.errchain2", function()
  local log = {}
  local ok, e = pcall(function()
    local a <close> = cl(log, "a")
    local b <close> = cl(log, "b", "EB")
  end)
  return ok, e, table.concat(log, " ")
end)
T("close.errtbl", function()
  local log = {}
  local ok, e = pcall(function() local a <close> = cl(log, "a", {}) ; error("X", 0) end)
  return ok, type(e), table.concat(log, " ")
end)
T("close.return", function()
  local log = {}
  local function f() local a <close> = cl(log, "a"); return "r1", "r2" end
  local r1, r2 = f()
  return r1, r2, table.concat(log, " ")
end)
T("close.break", function()
  local log = {}
  for i = 1, 3 do local a <close> = cl(log, "i" .. i); if i == 2 then break end end
  return table.concat(log, " ")
end)
T("close.goto", function()
  local log = {}
  do
    local i = 0
    ::top::
    i = i + 1
    do local a <close> = cl(log, "g" .. i); if i < 3 then goto top end end
  end
  return table.concat(log, " ")
end)
T("close.tail", function()
  local log = {}
  local function g() return "g" end
  local function f() local a <close> = cl(log, "a"); return g() end
  return f(), table.concat(log, " ")
end)
T("close.const", function() return load("local a <close> = setmetatable({}, {__close = function() end}); a = 1") end)
T("close.attrib", function() return load("local a <foo> = 1") end)
T("close.multi", function() return load("local a <close>, b <close> = 1, 2") end)
T("close.multi2", function() return load("local a, b <close> = nil, nil") ~= nil end)
T("close.constassign", function() return load("local a <const> = 1; a = 2") end)
T("close.closeassign", function() return load("local a <close> = nil; a = 2") end)
T("close.upassign", function() return load("local a <const> = 1; return function() a = 2 end") end)
T("close.coroutine", function()
  local log = {}
  local co = coroutine.create(function() local a <close> = cl(log, "co"); coroutine.yield(1); return 2 end)
  coroutine.resume(co)
  local ok, e = coroutine.close(co)
  return ok, e, table.concat(log, " "), coroutine.status(co)
end)
T("close.coroutine_err", function()
  local log = {}
  local co = coroutine.create(function() local a <close> = cl(log, "co", "CE"); coroutine.yield(1) end)
  coroutine.resume(co)
  local ok, e = coroutine.close(co)
  return ok, e, table.concat(log, " ")
end)
T("close.coroutine_errbody", function()
  local log = {}
  local co = coroutine.create(function() local a <close> = cl(log, "co"); error("BODY", 0) end)
  local r = {coroutine.resume(co)}
  return r[1], r[2], table.concat(log, " "), coroutine.status(co)
end)
T("close.args", function()
  local got
  do local a <close> = setmetatable({}, {__close = function(...) got = select("#", ...) end}) end
  return got
end)
T("close.args_err", function()
  local got
  pcall(function() local a <close> = setmetatable({}, {__close = function(o, e, ...) got = tostring(e) .. select("#", ...) end}); error("Z", 0) end)
  return got
end)
T("close.yield_in_close", function()
  local co = coroutine.wrap(function()
    do local a <close> = setmetatable({}, {__close = function() coroutine.yield("from close") end}) end
    return "end"
  end)
  return co(), co()
end)
T("close.forin_4th_nil", function() for i in function(_, c) if not c then return 1 end end, nil, nil, nil do end return "ok" end)
T("close.err_in_close_msg", function()
  local ok, e = pcall(function() local a <close> = setmetatable({}, {__close = function() local x = nil; return x.y end}) end)
  return e
end)
T("close.notcallable_mm", function() local ok, e = pcall(function() local a <close> = setmetatable({}, {__close = function() end}); getmetatable(a).__close = "notfn" end); return e end)
