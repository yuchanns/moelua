-- errors/handler_reentry.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- message handler that itself errors: C Lua calls the handler again on top of the failing handler's frames
local function flat(s) return (tostring(s):gsub("\n", " | ")) end
T("hr.again_lvl", function() local n = 0; local ok, m = xpcall(error, function(m) n = n + 1; if n < 3 then error("again" .. n) end; return m end, "start"); return ok, m end)
T("hr.tostring_err", function() local obj = setmetatable({}, { __tostring = error }); local ok, m = xpcall(error, function(m) return debug.traceback(tostring(m)) end, obj); local s = flat(m); return ok, #s > 0, s:match("^[^|]*"), select(2, s:gsub("in function 'error'", "")) > 50 end)
T("hr.always_err", function() return xpcall(error, function(m) error(m) end, "x") end)
T("hr.always_err_tbl", function() local ok, m = xpcall(error, function(m) error({}) end, "x"); return ok, type(m), m end)
