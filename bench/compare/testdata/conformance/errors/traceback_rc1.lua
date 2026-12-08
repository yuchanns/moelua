-- errors/traceback_rc1.lua: cases that differ from C Lua 5.5.1 for RC1 (argument error function name: call-site name, method self shift, "bad extra argument", pushglobalfuncname).
-- Split from traceback.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "tb.foriter_c_err", "tb.foriter_c_err2",
  },
}
-- traceback frame counting, naming of loaded chunks, for-iterator naming
local function frames(tb) local n, skip = 0, tb:match("%(skipping (%d+) levels%)"); for _ in tb:gmatch("\n\t") do n = n + 1 end; return n, skip end
for _, d in ipairs({ 5, 8, 9, 10, 11, 12, 15, 20, 30 }) do
  T("tb.rec" .. d, function() local function rec(n) if n == 0 then return frames(debug.traceback("x")) end; local a, b = rec(n - 1); return a, b end; return rec(d) end)
  T("tb.recerr" .. d, function() local function rec(n) if n == 0 then error("bottom") end; rec(n - 1) end; local ok, tb = xpcall(rec, debug.traceback, d); return frames(tb) end)
end
T("tb.foriter_c_err", function() for k in string.gmatch, nil do end end)
T("tb.foriter_c_err2", function() for k in math.floor, {} do end end)
