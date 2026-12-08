-- debug/hooks_rc27.lua: cases that differ from C Lua 5.5.1 for RC27 (line hook firing on the same line).
-- Split from hooks.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- debug.sethook / gethook: event traces (call/return/line/count/tail call)
local function trace(mask, count, body, opt)
  local ev = {}
  debug.sethook(function(e, l)
    local i = debug.getinfo(2, "nSl")
    ev[#ev + 1] = e .. ":" .. tostring(l) .. ":" .. tostring(i and i.name) .. ":" .. tostring(i and i.what) .. ":" .. tostring(i and i.currentline)
  end, mask, count)
  body()
  debug.sethook()
  -- drop the trailing sethook call event and anything after
  return table.concat(ev, " ")
end
local function work(n) local s = 0; for i = 1, n do s = s + i end; return s end
local function tc(n) if n == 0 then return 0 end; return tc(n - 1) end
-- gethook
-- hook errors and yields
T("hk.err_in_hook", function() local ok, e = pcall(function() debug.sethook(function() error("HOOKERR") end, "l"); local x = 1 end); debug.sethook(); return ok, e end)
