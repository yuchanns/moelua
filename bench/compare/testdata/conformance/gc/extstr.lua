-- gc/extstr.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- luaL_Buffer results larger than the stack buffer become external strings in 5.5 (lauxlib.c luaL_pushresult)
-- which are not accounted in collectgarbage("count"); only the relation "delta > 9MB" is printed
local big = string.rep("q", 10 * 1024 * 1024)
local function delta(id, f)
  T(id, function()
    collectgarbage(); collectgarbage(); local a = collectgarbage("count")
    local r = f(); local b = collectgarbage("count")
    return #r, (b - a) > 9000
  end)
end
delta("ex.rep.small", function() return string.rep("x", 100) end)
delta("ex.concat.op", function() return big .. "x" end)
delta("ex.sub", function() return big:sub(2) end)
delta("ex.char", function() local t = {} for i = 1, 1000 do t[i] = 65 end; return string.char(table.unpack(t)) end)
delta("ex.tostring", function() return tostring(big) end)
delta("ex.load.const", function() return load("return '" .. string.rep("w", 10 * 1024 * 1024) .. "'")() end)
delta("ex.dump", function() return string.dump(load("return '" .. string.rep("w", 100) .. "'")) end)
T("ex.free", function()
  collectgarbage(); collectgarbage(); local a = collectgarbage("count")
  local s = string.rep("x", 10 * 1024 * 1024); s = nil; collectgarbage(); collectgarbage()
  return collectgarbage("count") - a < 1000
end)
