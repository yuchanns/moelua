-- debug/hooks_rc7.lua: cases that differ from C Lua 5.5.1 for RC7 (count hook instruction accounting).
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
T("hk.count_n10", function() return select(2, trace("", 10, function() work(20) end):gsub("count", "")) end)
-- gethook
-- hook errors and yields
