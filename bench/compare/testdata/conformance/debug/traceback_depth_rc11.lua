-- debug/traceback_depth_rc11.lua: cases that differ from C Lua 5.5.1 for RC11 (traceback function naming and level skipping).
-- Split from traceback_depth.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "tbd.17", "tbd.18", "tbd.19", "tbd.20", "tbd.21", "tbd.22", "tbd.23", "tbd.24", "tbd.25",
    "tbd.26", "tbd.lvl1", "tbd.lvl2", "tbd.lvl5", "tbd.lvl10", "tbd.co", "tbd.co_lvl5",
    "tbd.exact22",
  },
}
-- traceback level truncation ("...(skipping N levels)") boundary
local function deep(n, lvl) if n == 0 then local r = debug.traceback("d", lvl); return r end; local r = deep(n - 1, lvl); return r end
local function summ(s)
  local lines = select(2, s:gsub("\n", "\n"))
  return lines .. ":" .. (s:match("skipping (%d+) levels") or "-")
end
for n = 14, 26 do T("tbd." .. n, function() return summ(deep(n)) end) end
for _, l in ipairs({ 1, 2, 5, 10, 20 }) do T("tbd.lvl" .. l, function() return summ(deep(30, l)) end) end
local co = coroutine.create(function() local function r(n) if n == 0 then coroutine.yield() else r(n - 1) end end; r(40) end)
coroutine.resume(co)
T("tbd.co", function() return summ(debug.traceback(co)) end)
T("tbd.co_lvl5", function() return summ(debug.traceback(co, nil, 5)) end)
T("tbd.exact22", function() return (deep(17):gsub("\n", " | ")) end)
