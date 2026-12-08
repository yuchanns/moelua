-- loadpkg/dump_debug_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from dump_debug.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "dd.argerr.strip", "dd.argerr.local.strip", "dd.where.strip", "dd.argerr.tostring.strip",
    "dd.calledfrom.strip",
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
T("dd.argerr.strip", function() local h = function() return string.rep() end; return pcall(load(string.dump(h, true))) end)
T("dd.argerr.local.strip", function() local h = function() local r = string.rep; return r() end; return pcall(load(string.dump(h, true))) end)
T("dd.where.strip", function() local h = load(string.dump(function() return require("nonexistent_mod_q") end, true)); local ok, e = pcall(h); return (e:match("^[^\n]*")) end)
T("dd.argerr.tostring.strip", function() return pcall(load(string.dump(function() return setmetatable({}, 1) end, true))) end)
T("dd.calledfrom.strip", function() local h = load(string.dump(function() string.rep() end, true)); return pcall(function() h() end) end)
