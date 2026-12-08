-- loadpkg/dump_debug_multi.lua: cases that differ from C Lua 5.5.1 for MULTI (multiple interacting Lua 5.5 conformance root causes).
-- Split from dump_debug.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "dd.argerr.method.strip",
  },
}
-- debug info visible after dump/strip: tracebacks, getinfo fields, local names
local function src()
  return [[
local a = 1
local function inner(x)
  local y = x + a
  error("in inner " .. y)
end
return function(z) inner(z) end
]]
end
local f = load(src(), "=orig")
local full = load(string.dump(f))
local strip = load(string.dump(f, true))
local function tb(g) local ok, e = xpcall(g, debug.traceback, 1); return (e:gsub("\n", " | ")) end
local g = function(a, b, ...) local c = 1; error("G") end
local gf = load(string.dump(g)); local gs = load(string.dump(g, true))
for _, w in ipairs { "S", "l", "u", "t", "r", "n" } do
  T("dd.info.full." .. w, function() local i = debug.getinfo(gf, w); local k = {} for n, v in pairs(i) do if type(v) ~= "function" and type(v) ~= "table" then k[#k+1] = n .. "=" .. tostring(v) end end; table.sort(k); return table.concat(k, " ") end)
  T("dd.info.strip." .. w, function() local i = debug.getinfo(gs, w); local k = {} for n, v in pairs(i) do if type(v) ~= "function" and type(v) ~= "table" then k[#k+1] = n .. "=" .. tostring(v) end end; table.sort(k); return table.concat(k, " ") end)
end
T("dd.argerr.method.strip", function() return pcall(load(string.dump(function() return ("x"):rep() end, true))) end)
