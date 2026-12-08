-- ioos/ostime_rc1_rc2.lua: cases that differ from C Lua 5.5.1 for RC1_RC2 (combined RC1 (argument error function name) and RC2 (luaL_check*/typeerror wording)).
-- Split from ostime.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- os.time with tables (normalisation), errors; values printed are deterministic since table input
local function tm(t) local ok, r = pcall(os.time, t); if not ok then return "ERR " .. r end; return r end
local function utcround(t)
  local r = os.time(t)
  local d = os.date("*t", r)
  return d.year, d.month, d.day, d.hour, d.min, d.sec, d.yday, d.wday
end
T("t.notable", function() return os.time(1) end)
T("t.notable2", function() return os.time("x") end)
