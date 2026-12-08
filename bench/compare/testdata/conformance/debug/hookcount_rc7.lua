-- debug/hookcount_rc7.lua: cases that differ from C Lua 5.5.1 for RC7 (count hook instruction accounting).
-- Split from hookcount.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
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
    "cntl.forin",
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
T("cntl.forin", function() return lines(function()
  for k, v in ipairs({ 1 }) do local _ = v end
end) end)
