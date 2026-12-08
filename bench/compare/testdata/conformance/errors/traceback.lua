-- errors/traceback.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "tb.recerr15", "tb.rec20", "tb.recerr20", "tb.rec30", "tb.recerr30",
  },
}
-- traceback frame counting, naming of loaded chunks, for-iterator naming
local function frames(tb) local n, skip = 0, tb:match("%(skipping (%d+) levels%)"); for _ in tb:gmatch("\n\t") do n = n + 1 end; return n, skip end
for _, d in ipairs({ 5, 8, 9, 10, 11, 12, 15, 20, 30 }) do
  T("tb.rec" .. d, function() local function rec(n) if n == 0 then return frames(debug.traceback("x")) end; local a, b = rec(n - 1); return a, b end; return rec(d) end)
  T("tb.recerr" .. d, function() local function rec(n) if n == 0 then error("bottom") end; rec(n - 1) end; local ok, tb = xpcall(rec, debug.traceback, d); return frames(tb) end)
end
T("tb.full12", function() local function rec(n) if n == 0 then return (debug.traceback("x"):gsub("\n", " | ")) end; local a = rec(n - 1); return a end; return rec(12) end)
T("tb.fullerr12", function() local function rec(n) if n == 0 then error("bottom") end; rec(n - 1) end; local ok, tb = xpcall(rec, debug.traceback, 12); return (tb:gsub("\n", " | ")) end)
T("tb.fullerr3", function() local function rec(n) if n == 0 then error("bottom") end; rec(n - 1) end; local ok, tb = xpcall(rec, debug.traceback, 3); return (tb:gsub("\n", " | ")) end)
T("tb.loaded_err", function() local f = load("local a = ...; return a.b", "@v.lua"); local ok, tb = xpcall(f, debug.traceback); return (tb:gsub("\n", " | ")) end)
T("tb.loaded_info", function() local f = load("return debug.getinfo(1, 'nS')", "=chunk"); local i = f(); return i.what, i.name, i.namewhat end)
T("tb.loaded_info_pcall", function() local f = load("return debug.getinfo(1, 'nS')", "=chunk"); local ok, i = pcall(f); return i.what, i.name, i.namewhat end)
T("tb.foriter_lua_err", function() for k in function(s) return s.x end, nil do end end)
T("tb.foriter_tb", function() local ok, tb = xpcall(function() for k in function() error("itererr") end do end end, debug.traceback); return (tb:gsub("\n", " | ")) end)
T("tb.foriter_info", function() local r; for k in function() r = debug.getinfo(1, "n"); return nil end do end; return r.name, r.namewhat end)
