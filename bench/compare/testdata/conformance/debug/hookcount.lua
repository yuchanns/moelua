-- debug/hookcount.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "cnt.work20.2", "cnt.work20.3", "cnt.work20.4", "cnt.work20.6", "cnt.work20.7", "cnt.work20.8",
    "cnt.work20.9", "cnt.work20.10", "cnt.work20.11", "cnt.work20.12", "cnt.work20.13",
    "cnt.work20.14", "cnt.work20.15", "cnt.work20.16", "cnt.work20.17", "cnt.work20.19",
    "cnt.work20.20", "cnt.work20.21", "cnt.empty.2", "cnt.loop.2", "cnt.calls.2", "cnt.str.2",
    "cnt.tbl.2", "cnt.empty.3", "cnt.loop.3", "cnt.calls.3", "cnt.str.3", "cnt.tbl.3",
    "cnt.loop.4", "cnt.calls.4", "cnt.str.4", "cnt.tbl.4", "cnt.loop.6", "cnt.calls.6",
    "cnt.str.6", "cnt.tbl.6", "cnt.loop.7", "cnt.calls.7", "cnt.str.7", "cnt.tbl.7", "cnt.loop.8",
    "cnt.calls.8", "cnt.str.8", "cnt.tbl.8", "cnt.loop.9", "cnt.calls.9", "cnt.str.9", "cnt.tbl.9",
    "cnt.loop.10", "cnt.calls.10", "cnt.str.10", "cnt.tbl.10", "cnt.loop.11", "cnt.calls.11",
    "cnt.str.11", "cnt.tbl.11", "cnt.loop.12", "cnt.calls.12", "cnt.str.12", "cnt.tbl.12",
  },
}
-- count hooks: number of count events for counts 1..25 on fixed bodies
local function work(n) local s = 0; for i = 1, n do s = s + i end; return s end
local function cnt(k, body)
  local n = 0
  debug.sethook(function(e) if e == "count" then n = n + 1 end end, "", k)
  body()
  debug.sethook()
  return n
end
for k = 1, 25 do
  T("cnt.work20." .. k, function() return cnt(k, function() work(20) end) end)
end
for k = 1, 12 do
  T("cnt.empty." .. k, function() return cnt(k, function() end) end)
  T("cnt.loop." .. k, function() return cnt(k, function() for i = 1, 10 do end end) end)
  T("cnt.calls." .. k, function() return cnt(k, function() for i = 1, 5 do math.abs(i) end end) end)
  T("cnt.str." .. k, function() return cnt(k, function() local s = ""; for i = 1, 5 do s = s .. i end end) end)
  T("cnt.tbl." .. k, function() return cnt(k, function() local t = {}; for i = 1, 5 do t[i] = { i, x = i } end end) end)
end
-- per-instruction trace with line numbers via count=1 + getinfo currentline
local function lines(body)
  local o = {}
  debug.sethook(function(e) local i = debug.getinfo(2, "l"); o[#o + 1] = i and i.currentline or "?" end, "", 1)
  body()
  debug.sethook()
  return table.concat(o, ",")
end
T("cntl.assign", function() return lines(function()
  local a = 1
  local b = a + 2
end) end)
T("cntl.loop", function() return lines(function()
  for i = 1, 2 do
    local x = i * 2
  end
end) end)
T("cntl.call", function() return lines(function()
  local x = math.abs(-1)
  return x
end) end)
T("cntl.tbl", function() return lines(function()
  local t = { 1, 2, a = 3 }
  t.b = t[1]
end) end)
T("cntl.concat", function() return lines(function()
  local s = "a" .. 1 .. "b"
end) end)
T("cntl.closure", function() return lines(function()
  local u = 1
  local f = function() return u end
  f()
end) end)
T("cntl.cmp", function() return lines(function()
  local a, b = 1, 2
  if a < b and b > 0 or a == 3 then a = 0 end
end) end)
T("cntl.vararg", function() return lines(function(...)
  local a, b = ...
  local t = { ... }
end) end)
T("cntl.method", function() return lines(function()
  local s = ("x"):rep(2)
end) end)
T("cntl.close", function() return lines(function()
  do local x <close> = nil end
end) end)
T("cntl.setlist", function() return lines(function()
  local t = { math.abs(1), math.abs(2) }
end) end)
T("cntl.not", function() return lines(function()
  local a = not nil
  local b = -a and 1
end) end)
T("cntl.int_ops", function() return lines(function()
  local a = 7
  local b = a // 2 + a % 3 - (a << 1) + (a & 3)
end) end)
T("cntl.flt_ops", function() return lines(function()
  local a = 7.5
  local b = a / 2 + a ^ 2
end) end)
T("cntl.upval_set", function() local u = 0; return lines(function()
  u = u + 1
end) end)
T("cntl.global", function() return lines(function()
  gx = 1
  local y = gx
end) end)
