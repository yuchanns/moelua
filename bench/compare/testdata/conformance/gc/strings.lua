-- gc/strings.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- string memory observable through count relations only
T("st.concat.free", function()
  collectgarbage(); local a = collectgarbage("count")
  local t = {} for i = 1, 1000 do t[i] = tostring(i) .. string.rep("y", 1000) end
  local b = collectgarbage("count"); t = nil; collectgarbage(); local c = collectgarbage("count")
  return b - a > 900, c - a < 200
end)
T("st.table.free", function()
  collectgarbage(); local a = collectgarbage("count")
  local t = {} for i = 1, 100000 do t[i] = i end
  local b = collectgarbage("count"); t = nil; collectgarbage(); local c = collectgarbage("count")
  return b - a > 500, c - a < 100
end)
T("st.closure.free", function()
  collectgarbage(); local a = collectgarbage("count")
  local t = {} for i = 1, 10000 do t[i] = function() return i end end
  local b = collectgarbage("count"); t = nil; collectgarbage(); local c = collectgarbage("count")
  return b - a > 100, c - a < 100
end)
T("st.create.count", function()
  collectgarbage(); local a = collectgarbage("count")
  local t = table.create(100000); local b = collectgarbage("count")
  t = nil; collectgarbage(); local c = collectgarbage("count")
  return b - a > 500, c - a < 100
end)
T("st.create.hash.count", function()
  collectgarbage(); local a = collectgarbage("count")
  local t = table.create(0, 100000); local b = collectgarbage("count")
  t = nil; collectgarbage(); local c = collectgarbage("count")
  return b - a > 1000, c - a < 100
end)
T("st.coroutine.count", function()
  collectgarbage(); local a = collectgarbage("count")
  local t = {} for i = 1, 1000 do t[i] = coroutine.create(print) end
  local b = collectgarbage("count"); t = nil; collectgarbage(); local c = collectgarbage("count")
  return b - a > 100, c - a < 100
end)
