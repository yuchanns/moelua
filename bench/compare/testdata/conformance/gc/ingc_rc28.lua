-- gc/ingc_rc28.lua: cases that differ from C Lua 5.5.1 for RC28 (collectgarbage("param") inside a finalizer).
-- Split from ingc.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- operations performed from inside a finalizer
local res = {}
local function inside(id, fn)
  setmetatable({}, { __gc = function() local r = table.pack(pcall(fn)); local o = {} for i = 1, r.n do local v = r[i]; o[i] = type(v) == "string" and v or (type(v) == "number" and math.type(v) or tostring(v)) end; res[#res + 1] = "[" .. id .. "] " .. table.concat(o, " ") end })
  collectgarbage()
end
inside("ig.param", function() return collectgarbage("param", "pause") end)
collectgarbage()
for _, l in ipairs(res) do print(l) end
