-- errors/traceback_rc11.lua: cases that differ from C Lua 5.5.1 for RC11 (traceback function naming and level skipping).
-- Split from traceback.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "tb.recerr15", "tb.rec20", "tb.recerr20", "tb.rec30", "tb.recerr30", "tb.loaded_local",
    "tb.loaded_global", "tb.loaded_field", "tb.loaded_method",
  },
}
-- traceback frame counting, naming of loaded chunks, for-iterator naming
local function frames(tb) local n, skip = 0, tb:match("%(skipping (%d+) levels%)"); for _ in tb:gmatch("\n\t") do n = n + 1 end; return n, skip end
for _, d in ipairs({ 5, 8, 9, 10, 11, 12, 15, 20, 30 }) do
  T("tb.rec" .. d, function() local function rec(n) if n == 0 then return frames(debug.traceback("x")) end; local a, b = rec(n - 1); return a, b end; return rec(d) end)
  T("tb.recerr" .. d, function() local function rec(n) if n == 0 then error("bottom") end; rec(n - 1) end; local ok, tb = xpcall(rec, debug.traceback, d); return frames(tb) end)
end
T("tb.loaded_local", function() local f = load("return debug.traceback('m')", "=chunk"); return (f():gsub("\n", " | ")) end)
T("tb.loaded_global", function() G_f = load("return debug.traceback('m')", "=chunk"); return (G_f():gsub("\n", " | ")) end)
T("tb.loaded_field", function() local t = { f = load("return debug.traceback('m')", "=chunk") }; return (t.f():gsub("\n", " | ")) end)
T("tb.loaded_method", function() local t = { f = load("return debug.traceback('m')", "=chunk") }; return (t:f():gsub("\n", " | ")) end)
