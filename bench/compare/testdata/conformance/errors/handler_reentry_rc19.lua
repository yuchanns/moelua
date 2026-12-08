-- errors/handler_reentry_rc19.lua: cases that differ from C Lua 5.5.1 for RC19 (message handler re-entry and hook errors).
-- Split from handler_reentry.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- message handler that itself errors: C Lua calls the handler again on top of the failing handler's frames
local function flat(s) return (tostring(s):gsub("\n", " | ")) end
T("hr.again", function() local n = 0; local ok, m = xpcall(error, function(m) n = n + 1; if n < 4 then error("again" .. n, 0) end; return debug.traceback("n=" .. n .. " m=" .. tostring(m)) end, "start"); return ok, flat(m) end)
T("hr.index", function() local n = 0; local ok, m = xpcall(error, function(m) n = n + 1; if n < 4 then local x = nil; return x.y end; return debug.traceback(m) end, "start"); return ok, flat(m) end)
T("hr.depth", function() local n = 0; local ok, m = xpcall(error, function(m) n = n + 1; if n < 3 then error("e", 0) end; local d = 0; while debug.getinfo(d + 1, "l") do d = d + 1 end; return d end, "start"); return ok, m end)
T("hr.info", function() local n = 0; local ok, m = xpcall(error, function(m) n = n + 1; if n < 2 then error("e", 0) end; local i = debug.getinfo(2, "nS"); return i.what .. ":" .. tostring(i.name) .. ":" .. tostring(i.namewhat) end, "start"); return ok, m end)
T("hr.locals", function() local n = 0; local ok, m = xpcall(error, function(m) n = n + 1; if n < 2 then local marker = "first"; error("e", 0) end; local nm, v = debug.getlocal(2, 1); return tostring(nm) .. "=" .. tostring(v) end, "start"); return ok, m end)
T("hr.always_err_count", function() local n = 0; local ok, m = xpcall(error, function(m) n = n + 1; error(m) end, "x"); return ok, m, n end)
T("hr.always_rt_count", function() local n = 0; local ok, m = xpcall(error, function(m) n = n + 1; local z = nil; return z.k end, "x"); return ok, m, n end)
T("hr.coro_count", function() local n = 0; local co = coroutine.wrap(function() return xpcall(error, function(m) n = n + 1; error(m) end, "x") end); local ok, m = co(); return ok, m, n end)
