-- coro/values_rc26.lua: cases that differ from C Lua 5.5.1 for RC26 (Lua stack limit (LUAI_MAXSTACK) accounting).
-- Split from values.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "cv.huge_resume_args",
  },
}
-- value transfer, error-object kinds through resume/close/wrap
local kinds = { { "nil", nil }, { "false", false }, { "int", 7 }, { "flt", 2.5 }, { "str", "s" }, { "tbl", "TBL" }, { "fn", "FN" } }
local function realize(v) if v == "TBL" then return {} elseif v == "FN" then return print end; return v end
for _, k in ipairs(kinds) do
  T("cv.resume_err_" .. k[1], function() local c = coroutine.create(function() error(realize(k[2])) end); local ok, e = coroutine.resume(c); return ok, type(e), (type(e) ~= "table" and type(e) ~= "function") and e or nil end)
  T("cv.wrap_err_" .. k[1], function() local f = coroutine.wrap(function() error(realize(k[2])) end); local ok, e = pcall(f); return ok, type(e), (type(e) ~= "table" and type(e) ~= "function") and e or nil end)
  T("cv.wrap_err_lvl2_" .. k[1], function() local f = coroutine.wrap(function() error(realize(k[2]), 2) end); local ok, e = pcall(f); return ok, type(e), (type(e) ~= "table" and type(e) ~= "function") and e or nil end)
  T("cv.close_err_" .. k[1], function() local c = coroutine.create(function() local x <close> = setmetatable({}, { __close = function() error(realize(k[2])) end }); coroutine.yield() end); coroutine.resume(c); local ok, e = coroutine.close(c); return ok, type(e), (type(e) ~= "table" and type(e) ~= "function") and e or nil end)
  T("cv.yield_val_" .. k[1], function() local c = coroutine.create(function() coroutine.yield(realize(k[2])) end); local ok, v = coroutine.resume(c); return ok, type(v) end)
  T("cv.dead_err_" .. k[1], function() local c = coroutine.create(function() error(realize(k[2])) end); coroutine.resume(c); local ok, e = coroutine.resume(c); return ok, e end)
end
T("cv.huge_resume_args", function() local c = coroutine.create(function(...) return select('#', ...) end); return coroutine.resume(c, table.unpack({}, 1, 900000)) end)
