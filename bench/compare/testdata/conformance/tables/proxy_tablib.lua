-- tables/proxy_tablib.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- table library honouring metamethods (5.3+), proxies
local function proxy()
  local store, log = {}, {}
  local p = setmetatable({}, {
    __index = function(_, k) log[#log+1] = "r" .. tostring(k); return store[k] end,
    __newindex = function(_, k, v) log[#log+1] = "w" .. tostring(k); store[k] = v end,
    __len = function() log[#log+1] = "#"; return #store end,
  })
  return p, store, log
end
T("px.insert", function() local p, s, l = proxy(); table.insert(p, "a"); table.insert(p, "b"); table.insert(p, 1, "c"); return table.concat(s, ","), table.concat(l, " ") end)
T("px.remove", function() local p, s, l = proxy(); s[1], s[2], s[3] = "a", "b", "c"; local r = table.remove(p, 1); return r, table.concat(l, " ") end)
T("px.remove_end", function() local p, s, l = proxy(); s[1], s[2] = "a", "b"; local r = table.remove(p); return r, table.concat(l, " ") end)
T("px.remove_empty", function() local p, s, l = proxy(); local r = table.remove(p); return r, table.concat(l, " ") end)
T("px.concat", function() local p, s, l = proxy(); s[1], s[2] = "a", "b"; return table.concat(p, "-"), table.concat(l, " ") end)
T("px.unpack", function() local p, s, l = proxy(); s[1], s[2] = "a", "b"; return table.unpack(p) end)
T("px.unpack_log", function() local p, s, l = proxy(); s[1], s[2] = "a", "b"; table.unpack(p); return table.concat(l, " ") end)
T("px.sort", function() local p, s, l = proxy(); s[1], s[2], s[3] = 3, 1, 2; table.sort(p); return table.concat(s, ",") end)
T("px.sort_log", function() local p, s, l = proxy(); s[1], s[2], s[3] = 3, 1, 2; table.sort(p); return table.concat(l, " ") end)
T("px.move", function() local p, s, l = proxy(); s[1], s[2] = "a", "b"; table.move(p, 1, 2, 3); return table.concat(s, ","), table.concat(l, " ") end)
T("px.ipairs", function() local p, s, l = proxy(); s[1], s[2] = "a", "b"; local o = {}; for i, v in ipairs(p) do o[#o+1] = v end; return table.concat(o), table.concat(l, " ") end)
T("px.next", function() local p, s = proxy(); s[1] = 1; return next(p) end)
T("px.len_op", function() local p, s, l = proxy(); s[1] = 1; return #p, rawlen(p), table.concat(l, " ") end)
T("px.insert_wrongnum", function() local p = proxy(); table.insert(p, 1, 2, 3) end)
T("px.insert_pos_bounds", function() local p, s = proxy(); s[1] = 1; table.insert(p, 5, "x") end)
T("px.remove_pos_bounds", function() local p, s = proxy(); s[1] = 1; table.remove(p, 5) end)
T("px.concat_nonstr", function() local p, s = proxy(); s[1] = {}; return table.concat(p) end)
T("px.userdata_like", function() return table.concat(setmetatable({}, {__index = function(_, i) return "u" .. i end, __len = function() return 2 end}), ",") end)
T("px.unpack_hint", function() return table.unpack(setmetatable({}, {__len = function() error("no len") end}), 1, 2) end)
T("px.unpack_len_err", function() return table.unpack(setmetatable({}, {__len = function() error("LENERR") end})) end)
T("px.concat_len_err", function() return table.concat(setmetatable({}, {__len = function() error("LENERR") end})) end)
T("px.sort_len_err", function() table.sort(setmetatable({}, {__len = function() error("LENERR") end})) end)
T("px.insert_len_err", function() table.insert(setmetatable({}, {__len = function() error("LENERR") end}), 1) end)
