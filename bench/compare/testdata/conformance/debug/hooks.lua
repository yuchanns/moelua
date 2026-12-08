-- debug/hooks.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- debug.sethook / gethook: event traces (call/return/line/count/tail call)
local function trace(mask, count, body, opt)
  local ev = {}
  debug.sethook(function(e, l)
    local i = debug.getinfo(2, "nSl")
    ev[#ev + 1] = e .. ":" .. tostring(l) .. ":" .. tostring(i and i.name) .. ":" .. tostring(i and i.what) .. ":" .. tostring(i and i.currentline)
  end, mask, count)
  body()
  debug.sethook()
  -- drop the trailing sethook call event and anything after
  return table.concat(ev, " ")
end
local function work(n) local s = 0; for i = 1, n do s = s + i end; return s end
local function tc(n) if n == 0 then return 0 end; return tc(n - 1) end
T("hk.call", function() return trace("c", nil, function() work(2); math.abs(1) end) end)
T("hk.ret", function() return trace("r", nil, function() work(2); math.abs(1) end) end)
T("hk.line", function() return trace("l", nil, function()
  local a = 1
  a = a + work(1)
  return a
end) end)
T("hk.callret", function() return trace("cr", nil, function() work(1) end) end)
T("hk.tail", function() return trace("cr", nil, function() tc(2) end) end)
T("hk.count1", function() return #trace("", 1, function() work(3) end) > 0 end)
T("hk.count_ev", function() local t = trace("", 1, function() local x = 1 end); return t:match("^[a-z]+") end)
T("hk.count_n", function() return select(2, trace("", 1, function() work(3) end):gsub("count", "")) end)
T("hk.count_line", function() return trace("l", 0, function()
  local x = 1
end) end)
T("hk.pcall", function() return trace("cr", nil, function() pcall(error, "x") end) end)
T("hk.error", function() return trace("cr", nil, function() pcall(function() error("x") end) end) end)
T("hk.coroutine", function() return trace("cr", nil, function() local co = coroutine.wrap(function() coroutine.yield(1) end); co(); co() end) end)
T("hk.metamethod", function() local o = setmetatable({}, { __index = function() return 1 end }); return trace("cr", nil, function() local _ = o.x end) end)
T("hk.close", function() local o = setmetatable({}, { __close = function() end }); return trace("cr", nil, function() local x <close> = o end) end)
T("hk.forloop_lines", function() return trace("l", nil, function()
  for i = 1, 2 do
    local x = i
  end
end) end)
T("hk.while_lines", function() return trace("l", nil, function()
  local i = 0
  while i < 2 do
    i = i + 1
  end
end) end)
T("hk.ifelse_lines", function() return trace("l", nil, function()
  local a = 1
  if a == 2 then
    a = 3
  else
    a = 4
  end
end) end)
T("hk.repeat_lines", function() return trace("l", nil, function()
  local i = 0
  repeat
    i = i + 1
  until i >= 2
end) end)
T("hk.multiline_expr", function() return trace("l", nil, function()
  local t = {
    1,
    2,
  }
  local s = t[1]
    + t[2]
end) end)
T("hk.goto_lines", function() return trace("l", nil, function()
  local i = 0
  ::top::
  i = i + 1
  if i < 2 then goto top end
end) end)
T("hk.ret_local", function() local r = {}; local function mr(a, b) return a + b end; debug.sethook(function(e) local i = debug.getinfo(2, "r"); local o = {}; for k = i.ftransfer, i.ftransfer + i.ntransfer - 1 do local n, v = debug.getlocal(2, k); o[#o + 1] = tostring(n) .. "=" .. tostring(v) end; r[#r + 1] = e .. "[" .. table.concat(o, ",") .. "]" end, "cr"); mr(3, 4); debug.sethook(); return table.concat(r, " ") end)
-- gethook
T("gh.none", function() return debug.gethook() end)
T("gh.set", function() local f = function() end; debug.sethook(f, "crl", 5); local h, m, c = debug.gethook(); debug.sethook(); return h == f, m, c end)
T("gh.count0", function() local f = function() end; debug.sethook(f, "c"); local h, m, c = debug.gethook(); debug.sethook(); return h == f, m, c end)
T("gh.countonly", function() local f = function() end; debug.sethook(f, "", 3); local h, m, c = debug.gethook(); debug.sethook(); return h == f, m, c end)
T("gh.emptymask", function() local f = function() end; debug.sethook(f, ""); local h, m, c = debug.gethook(); debug.sethook(); return h, m, c end)
T("gh.mask_order", function() local f = function() end; debug.sethook(f, "lrc"); local h, m, c = debug.gethook(); debug.sethook(); return m end)
T("gh.mask_junk", function() local f = function() end; debug.sethook(f, "xyzc"); local h, m, c = debug.gethook(); debug.sethook(); return m end)
T("gh.after_clear", function() debug.sethook(function() end, "c"); debug.sethook(); return debug.gethook() end)
T("gh.Chook", function() debug.sethook(print, "c"); debug.sethook(); return debug.gethook() end)
T("gh.thread", function() local co = coroutine.create(function() end); local f = function() end; debug.sethook(co, f, "r"); local h, m = debug.gethook(co); return h == f, m, debug.gethook() end)
T("gh.thread_main", function() local co = coroutine.create(function() end); return debug.gethook(co) end)
T("sh.err.mask", function() return debug.sethook(function() end, 1) end)
T("sh.err.fn", function() return debug.sethook(1, "c") end)
T("sh.err.count", function() return debug.sethook(function() end, "c", "x") end)
T("sh.nil", function() return debug.sethook(nil) end)
T("sh.nilmask", function() debug.sethook(function() end, nil); return debug.gethook() end)
T("sh.negcount", function() local f = function() end; debug.sethook(f, "", -1); local h, m, c = debug.gethook(); debug.sethook(); return h == f, m, c end)
T("sh.err.tbl", function() return debug.sethook({}, "c") end)
T("sh.err.str", function() return debug.sethook("x") end)
T("sh.ret", function() local r = table.pack(debug.sethook(function() end, "c")); debug.sethook(); return r.n end)
-- hook errors and yields
T("hk.err_in_hook_tbl", function() local once = false; local ok, e = pcall(function() debug.sethook(function() if not once then once = true; error({}) end end, "c"); math.abs(1) end); debug.sethook(); return ok, type(e) end)
T("hk.hook_disabled_inside", function() local n = 0; debug.sethook(function() n = n + 1; local a = math.abs(1) end, "c"); math.abs(1); debug.sethook(); return n end)
T("hk.yield_in_hook", function()
  local co = coroutine.create(function() debug.sethook(function(e) coroutine.yield(e) end, "l"); local x = 1; local y = 2; return "done" end)
  local o = {}
  for i = 1, 5 do local ok, v = coroutine.resume(co); o[#o + 1] = tostring(ok) .. ":" .. tostring(v); if coroutine.status(co) == "dead" then break end end
  return table.concat(o, " ")
end)
T("hk.yield_in_count", function()
  local co = coroutine.create(function() debug.sethook(function(e) coroutine.yield(e) end, "", 1); local x = 1; return "done" end)
  local o = {}
  for i = 1, 3 do local ok, v = coroutine.resume(co); o[#o + 1] = tostring(ok) .. ":" .. tostring(v) end
  return table.concat(o, " ")
end)
T("hk.yield_in_callhook", function()
  local co = coroutine.create(function() debug.sethook(function(e) coroutine.yield(e) end, "c"); math.abs(1); return "done" end)
  local ok, v = coroutine.resume(co)
  return ok, v
end)
T("hk.per_thread", function()
  local n = 0
  debug.sethook(function() n = n + 1 end, "c")
  local co = coroutine.wrap(function() math.abs(1); math.abs(2) end)
  co()
  debug.sethook()
  return n
end)
T("hk.coro_hook", function()
  local ev = {}
  local co = coroutine.create(function() local a = 1; coroutine.yield(); local b = 2 end)
  debug.sethook(co, function(e, l) ev[#ev + 1] = e .. ":" .. tostring(l) end, "l")
  coroutine.resume(co); coroutine.resume(co)
  return table.concat(ev, " ")
end)
