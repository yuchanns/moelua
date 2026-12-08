-- coro/cstack_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from cstack.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- C stack overflow and deep recursion behaviour. C Lua overflows the C stack
-- at about 200 levels; the depth guard makes a missing limit fail fast.
local function guard(n) if n > 1000 then error("depth guard: no C stack overflow by depth 1000", 0) end end
local function bucket(n) if n < 100 then return "<100" elseif n < 180 then return "100-180" elseif n < 200 then return "180-200" elseif n < 1000 then return "<1000" else return ">=1000" end end
T("cs.pcallchain2", function()
  local depth = 0
  local function f() depth = depth + 1; guard(depth); local ok, e = pcall(f); if not ok then error(e, 0) end end
  local ok, e = pcall(f); return ok, e, bucket(depth)
end)
