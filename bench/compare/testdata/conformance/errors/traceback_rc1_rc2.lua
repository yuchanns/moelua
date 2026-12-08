-- errors/traceback_rc1_rc2.lua: cases that differ from C Lua 5.5.1 for RC1_RC2 (combined RC1 (argument error function name) and RC2 (luaL_check*/typeerror wording)).
-- Split from traceback.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "tb.pairsnil", "tb.pairsnum", "tb.nextnil", "tb.foriter_c_info",
  },
}
-- traceback frame counting, naming of loaded chunks, for-iterator naming
local function frames(tb) local n, skip = 0, tb:match("%(skipping (%d+) levels%)"); for _ in tb:gmatch("\n\t") do n = n + 1 end; return n, skip end
for _, d in ipairs({ 5, 8, 9, 10, 11, 12, 15, 20, 30 }) do
  T("tb.rec" .. d, function() local function rec(n) if n == 0 then return frames(debug.traceback("x")) end; local a, b = rec(n - 1); return a, b end; return rec(d) end)
  T("tb.recerr" .. d, function() local function rec(n) if n == 0 then error("bottom") end; rec(n - 1) end; local ok, tb = xpcall(rec, debug.traceback, d); return frames(tb) end)
end
T("tb.pairsnil", function() for k in pairs(nil) do end end)
T("tb.pairsnum", function() for k in pairs(1) do end end)
T("tb.nextnil", function() for k in next, nil do end end)
T("tb.foriter_c_info", function() local ok, e = pcall(function() for k in next, 5 do end end); return e end)
