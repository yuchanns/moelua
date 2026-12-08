-- Shared case runner for the conformance corpus. Scripts load it with
--   local T, P, S, SL = dofile("prelude.lua"){ ... }
-- (the test runs every script with this directory as the working directory).
-- Options:
--   only = { "id", ... }  run just these case ids
--   skip = { "id", ... }  skip these case ids
-- T(id, f, ...) prints "[id] ok <results>" or "[id] ERR <message>";
-- P(id, ...) prints "[id] <values>". Values print without addresses.
local type, tostring, mtype, pack, pcall, concat, print, select =
  type, tostring, math.type, table.pack, pcall, table.concat, print, select

return function(opt)
  opt = opt or {}
  local function set(l)
    if not l then return nil end
    local s = {}
    for _, id in ipairs(l) do s[id] = true end
    return s
  end
  local only, skip = set(opt.only), set(opt.skip)
  local function on(id) return not (only and not only[id] or skip and skip[id]) end
  local function S(v)
    local t = type(v)
    if t == "string" then
      return '"' .. v:gsub('[%c\128-\255"\\]', function(c) return "\\" .. c:byte() end) .. '"'
    elseif t == "number" then
      if mtype(v) == "integer" then return tostring(v) end
      if v ~= v then return "nan" end
      return tostring(v) .. "f"
    elseif t == "nil" or t == "boolean" then
      return tostring(v)
    else
      return "<" .. t .. ">"
    end
  end
  local function SL(r, i, n)
    local o = {}
    for k = i, n do o[#o + 1] = S(r[k]) end
    return concat(o, ", ")
  end
  local function T(id, f, ...)
    if not on(id) then return end
    local r = pack(pcall(f, ...))
    if r[1] then
      print("[" .. id .. "] ok " .. SL(r, 2, r.n))
    else
      local e = r[2]
      if type(e) == "string" then
        print("[" .. id .. "] ERR " .. e)
      else
        print("[" .. id .. "] ERR " .. S(e))
      end
    end
  end
  local function P(id, ...)
    if on(id) then print("[" .. id .. "] " .. SL(pack(...), 1, select("#", ...))) end
  end
  return T, P, S, SL
end
