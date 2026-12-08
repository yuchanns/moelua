-- gc/modes.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- behaviour under generational vs incremental mode switches with live data
local function count(t) local n = 0 for _ in pairs(t) do n = n + 1 end return n end
local function work(tag)
  local log = {}
  local keep = {}
  for i = 1, 50 do
    local o = setmetatable({ i }, { __gc = function(o) log[#log + 1] = o[1] end })
    if i % 10 == 0 then keep[#keep + 1] = o end
  end
  collectgarbage(); collectgarbage()
  table.sort(log)
  P(tag .. ".fin", #log, log[1], log[#log])
  keep = nil; collectgarbage(); collectgarbage()
  P(tag .. ".fin2", #log)
  local w = setmetatable({}, { __mode = "v" })
  local s = {}
  for i = 1, 100 do local o = {}; w[i] = o; if i % 7 == 1 then s[#s + 1] = o end end
  collectgarbage()
  P(tag .. ".weak", count(w), #s)
end
work("inc")
T("mode.switch.gen", function() return collectgarbage("generational") end)
work("gen")
T("mode.switch.inc", function() return collectgarbage("incremental") end)
work("inc2")
T("mode.toggle", function() local r = {} for i = 1, 4 do r[#r+1] = collectgarbage(i % 2 == 0 and "incremental" or "generational") end; return table.concat(r, ",") end)
T("mode.final", function() return collectgarbage("incremental") end)
T("mode.stepping", function() collectgarbage("generational"); local n = 0; for i = 1, 20 do if collectgarbage("step") then n = n + 1 end end; collectgarbage("incremental"); return n > 0 end)
T("mode.step.complete", function() collectgarbage(); local r = false; for i = 1, 100000 do if collectgarbage("step", 0) then r = true break end end; return r end)
T("mode.step.complete.big", function() return collectgarbage("step", 2^30) end)
T("mode.stopped.alloc", function()
  collectgarbage("stop"); local before = collectgarbage("count")
  for i = 1, 10000 do local _ = {} end
  local after = collectgarbage("count"); collectgarbage("restart"); return after > before
end)
T("mode.stopped.gcmode", function() collectgarbage("stop"); local r = collectgarbage("generational"); local run = collectgarbage("isrunning"); collectgarbage("incremental"); collectgarbage("restart"); return r, run end)
