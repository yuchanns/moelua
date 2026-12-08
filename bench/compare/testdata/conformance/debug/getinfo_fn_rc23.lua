-- debug/getinfo_fn_rc23.lua: cases that differ from C Lua 5.5.1 for RC23 (isolated: debug.getinfo(math.mininteger), hash part size cap).
-- Split from getinfo_fn.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "gi.level.mininteger",
  },
}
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
T("gi.level.mininteger", function() return GI(debug.getinfo(math.mininteger)) end)
-- loaded chunks with various sources
local function chunkinfo(src, name, opt)
  local f = assert(load(src, name))
  return GI(debug.getinfo(f, opt or "S"))
end
