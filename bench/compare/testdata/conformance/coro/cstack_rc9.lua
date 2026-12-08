-- coro/cstack_rc9.lua: cases that differ from C Lua 5.5.1 for RC9 (C stack (LUAI_MAXCCALLS) accounting).
-- Split from cstack.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- C stack overflow and deep recursion behaviour. C Lua overflows the C stack
-- at about 200 levels; the depth guard makes a missing limit fail fast.
local function guard(n) if n > 1000 then error("depth guard: no C stack overflow by depth 1000", 0) end end
local function bucket(n) if n < 100 then return "<100" elseif n < 180 then return "100-180" elseif n < 200 then return "180-200" elseif n < 1000 then return "<1000" else return ">=1000" end end
T("cs.wrapchain", function()
  local depth = 0
  local function f() depth = depth + 1; guard(depth); return coroutine.wrap(f)() end
  local ok, e = pcall(f); return ok, e, bucket(depth)
end)
T("cs.resumechain", function()
  local depth = 0
  local function f() depth = depth + 1; guard(depth); local c = coroutine.create(f); local ok, e = coroutine.resume(c); if not ok then error(e, 0) end end
  local ok, e = pcall(f); return ok, e, bucket(depth)
end)
T("cs.indexchain", function()
  local depth = 0
  local mt = {}; mt.__index = function(t, k) depth = depth + 1; guard(depth); return setmetatable({}, mt)[k] end
  local ok, e = pcall(function() return setmetatable({}, mt).x end); return ok, e, bucket(depth)
end)
T("cs.gsubrec", function()
  local depth = 0
  local function f(s) depth = depth + 1; guard(depth); return (string.gsub(s, ".", f)) end
  local ok, e = pcall(f, "a"); return ok, e, bucket(depth)
end)
T("cs.loadrec", function()
  local depth = 0
  local function f() depth = depth + 1; guard(depth); return load(f)() end
  local ok, e = pcall(f); return ok, e, bucket(depth)
end)
T("cs.concatdeep", function()
  local mt = {}; local depth = 0; mt.__concat = function(a, b) depth = depth + 1; guard(depth); return setmetatable({}, mt) .. b end
  local ok, e = pcall(function() return setmetatable({}, mt) .. "x" end); return ok, e
end)
