-- ioos/ostime_rc1.lua: cases that differ from C Lua 5.5.1 for RC1 (argument error function name: call-site name, method self shift, "bad extra argument", pushglobalfuncname).
-- Split from ostime.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- os.time with tables (normalisation), errors; values printed are deterministic since table input
local function tm(t) local ok, r = pcall(os.time, t); if not ok then return "ERR " .. r end; return r end
local function utcround(t)
  local r = os.time(t)
  local d = os.date("*t", r)
  return d.year, d.month, d.day, d.hour, d.min, d.sec, d.yday, d.wday
end
T("t.diffone", function() return os.difftime(10) end)
T("t.diffnone", function() return os.difftime() end)
T("t.diffbad", function() return os.difftime("x", 1) end)
T("t.diffflt", function() return os.difftime(1.5, 1) end)
