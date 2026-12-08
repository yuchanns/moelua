-- debug/getinfo_fn.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- debug.getinfo on functions with every option letter
local function GI(t)
  if type(t) ~= "table" then return S(t) end
  local ks = {}
  for k in pairs(t) do ks[#ks + 1] = k end
  table.sort(ks)
  local o = {}
  for _, k in ipairs(ks) do
    local v = t[k]
    if k == "func" then o[#o + 1] = "func=" .. type(v)
    elseif k == "activelines" then
      local ls = {}
      for l in pairs(v) do ls[#ls + 1] = l end
      table.sort(ls)
      o[#o + 1] = "activelines={" .. table.concat(ls, ",") .. "}"
    else o[#o + 1] = k .. "=" .. S(v) end
  end
  return table.concat(o, " ")
end
local function lf(a, b, ...)
  local c = a + b
  return c
end
local function nov(a) return a end
local up1, up2 = 1, 2
local function withup() return up1 + up2 end
local vf = function(...) return ... end
local opts = { "", "n", "S", "l", "u", "t", "r", "f", "L", "nSl", "Sl", "nSltufrL", ">S" }
local targets = { lf = lf, nov = nov, withup = withup, vf = vf, print = print, srep = string.rep, main = nil }
local tnames = { "lf", "nov", "withup", "vf", "print", "srep" }
for _, tn in ipairs(tnames) do
  for _, o in ipairs(opts) do
    if o ~= ">S" then
      T("gi." .. tn .. "." .. (o == "" and "empty" or o), function() return GI(debug.getinfo(targets[tn], o)) end)
    end
  end
  T("gi." .. tn .. ".default", function() return GI(debug.getinfo(targets[tn])) end)
end
T("gi.badopt.gt", function() return GI(debug.getinfo(lf, ">S")) end)
T("gi.badopt.x", function() return GI(debug.getinfo(lf, "x")) end)
T("gi.badopt.Z", function() return GI(debug.getinfo(lf, "SZ")) end)
T("gi.badopt.num", function() return GI(debug.getinfo(lf, 1)) end)
T("gi.badopt.tbl", function() return GI(debug.getinfo(lf, {})) end)
T("gi.level.huge", function() return GI(debug.getinfo(100)) end)
T("gi.level.neg", function() return GI(debug.getinfo(-1)) end)
T("gi.level.maxinteger", function() return GI(debug.getinfo(math.maxinteger, "S")) end)
-- loaded chunks with various sources
local function chunkinfo(src, name, opt)
  local f = assert(load(src, name))
  return GI(debug.getinfo(f, opt or "S"))
end
T("gi.chunk.string", function() return chunkinfo("return 1", nil) end)
T("gi.chunk.named", function() return chunkinfo("return 1", "=myname") end)
T("gi.chunk.at", function() return chunkinfo("return 1", "@file.lua") end)
T("gi.chunk.long", function() return chunkinfo("return 1", string.rep("x", 100)) end)
T("gi.chunk.longnl", function() return chunkinfo("return 1", "line1\nline2") end)
T("gi.chunk.longat", function() return chunkinfo("return 1", "@" .. string.rep("y", 100)) end)
T("gi.chunk.longeq", function() return chunkinfo("return 1", "=" .. string.rep("z", 100)) end)
T("gi.chunk.default", function() return chunkinfo("x=1\nreturn 1", nil) end)
T("gi.chunk.defaultnl", function() return chunkinfo("\nreturn 1", nil) end)
T("gi.chunk.longsrc", function() return chunkinfo(string.rep(" ", 80) .. "return 1", nil) end)
T("gi.chunk.empty", function() return chunkinfo("", "") end)
T("gi.chunk.lines", function() return chunkinfo("local a = 1\n\nlocal b = 2\nreturn a + b\n", "=c", "SL") end)
T("gi.chunk.inner", function()
  local f = load("local x = 1\nreturn function(a)\n  local y = a\n  return y + x\nend\n", "=c")()
  return GI(debug.getinfo(f, "SLlu"))
end)
T("gi.chunk.innerv", function()
  local f = load("return function(...)\n return select('#', ...)\nend", "=c")()
  return GI(debug.getinfo(f, "Lu"))
end)
T("gi.chunk.emptyfn", function()
  local f = load("return function() end", "=c")()
  return GI(debug.getinfo(f, "SLu"))
end)
T("gi.chunk.oneline", function()
  local f = load("return function(a, b) return a end", "=c")()
  return GI(debug.getinfo(f, "SLu"))
end)
T("gi.chunk.stripped", function()
  local f = load(string.dump(load("local a = 1\nreturn function(x)\n return x\nend", "=c")(), true))
  return GI(debug.getinfo(f, "SLlu"))
end)
T("gi.chunk.stripped_main", function()
  local f = load(string.dump(load("local a = 1\nreturn a", "=c"), true))
  return GI(debug.getinfo(f, "SLu"))
end)
T("gi.chunk.binary", function()
  local f = load(string.dump(load("local a = 1\nreturn a", "=c")))
  return GI(debug.getinfo(f, "SLu"))
end)
T("gi.func.same", function() return debug.getinfo(lf, "f").func == lf end)
T("gi.func.c", function() return debug.getinfo(print, "f").func == print end)
T("gi.mainchunk.what", function() return GI(debug.getinfo(1, "S")) end)
