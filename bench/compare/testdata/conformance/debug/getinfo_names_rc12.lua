-- debug/getinfo_names_rc12.lua: cases that differ from C Lua 5.5.1 for RC12 (C frames for natives that call Lua, (C temporary), transfer info).
-- Split from getinfo_names.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- non-tail call-site names and C-called Lua function frames
local function GI(t)
  if type(t) ~= "table" then return S(t) end
  local ks = {}
  for k in pairs(t) do if k ~= "func" and k ~= "activelines" then ks[#ks + 1] = k end end
  table.sort(ks)
  local o = {}
  for _, k in ipairs(ks) do o[#o + 1] = k .. "=" .. S(t[k]) end
  return table.concat(o, " ")
end
local function me(l) return GI(debug.getinfo(l or 2, "nS")) end
local function loc() local r = me(); return r end
gglob = function() local r = me(); return r end
local t = { f = function() local r = me(); return r end, g = { h = function() local r = me(); return r end } }
local u = function() local r = me(); return r end
for _, e in ipairs({ "pairs", "tostring", "ipairs_index", "sort", "gsub", "load", "xpcall_handler", "wrap", "resume", "pcall", "next_meta", "require_searcher", "error_obj_tostring", "close_fn", "concat_mt", "print_tostring" }) do end
T("c.pairs1", function() local r; pairs(setmetatable({}, { __pairs = function() r = me(); return next, {} end })); return r end)
T("c.pairs2", function() local r; pairs(setmetatable({}, { __pairs = function() r = me(3); return next, {} end })); return r end)
T("c.pairs3", function() local r; local p = pairs; p(setmetatable({}, { __pairs = function() r = me(); return next, {} end })); return r end)
T("c.ipairs1", function() local r; for _ in ipairs(setmetatable({}, { __index = function() r = me(); return nil end })) do end; return r end)
T("c.ipairs2", function() local r; for _ in ipairs(setmetatable({}, { __index = function() r = me(3); return nil end })) do end; return r end)
T("c.tblinsert_idx", function() local r; local tt = setmetatable({}, { __len = function() r = me(); return 0 end }); table.insert(tt, 1); return r end)
T("c.tblinsert_idx3", function() local r; local tt = setmetatable({}, { __len = function() r = me(3); return 0 end }); table.insert(tt, 1); return r end)
