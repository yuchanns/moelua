-- debug/getinfo_names.lua: cases that match C Lua 5.5.1.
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
T("nt.local", function() local r = loc(); return r end)
T("nt.global", function() local r = gglob(); return r end)
T("nt.field", function() local r = t.f(); return r end)
T("nt.method", function() local r = t:f(); return r end)
T("nt.nested", function() local r = t.g.h(); return r end)
T("nt.upvalue", function() local r = u(); return r end)
T("nt.int", function() local a = { loc }; local r = a[1](); return r end)
T("nt.const", function() local r = _ENV.gglob(); return r end)
T("nt.envlocal", function() local _ENV = { gglob = gglob }; local r = gglob(); return r end)
T("nt.paren", function() local r = (loc)(); return r end)
T("nt.vararg", function(...) local r = (...)(); return r end, loc)
T("nt.call_result", function() local function mk() return loc end; local r = mk()(); return r end)
T("nt.strmethod", function() local s = setmetatable({}, { __index = { m = function() local r = me(); return r end } }); local r = s:m(); return r end)
for _, e in ipairs({ "pairs", "tostring", "ipairs_index", "sort", "gsub", "load", "xpcall_handler", "wrap", "resume", "pcall", "next_meta", "require_searcher", "error_obj_tostring", "close_fn", "concat_mt", "print_tostring" }) do end
T("c.tostring1", function() local r; tostring(setmetatable({}, { __tostring = function() r = me(); return "" end })); return r end)
T("c.tostring2", function() local r; tostring(setmetatable({}, { __tostring = function() r = me(3); return "" end })); return r end)
T("c.print1", function() local r; local w = io.write; print(setmetatable({}, { __tostring = function() r = me(); return "" end })); return r end)
T("c.sort1", function() local r; table.sort({ 1, 2 }, function(a, b) r = me(); return a < b end); return r end)
T("c.gsub1", function() local r; ("a"):gsub("a", function() r = me(); end); return r end)
T("c.gsub2", function() local r; ("a"):gsub("a", setmetatable({}, { __index = function() r = me(); end })); return r end)
T("c.load1", function() local r, n = nil, 0; load(function() n = n + 1; r = r or me(); if n == 1 then return "return 1" end end); return r end)
T("c.xpcall1", function() local r; xpcall(error, function() r = me(); return 1 end); return r end)
T("c.xpcall2", function() local r; xpcall(error, function() r = me(3); return 1 end); return r end)
T("c.wrap1", function() return coroutine.wrap(function() local r = me(); return r end)() end)
T("c.resume1", function() return select(2, coroutine.resume(coroutine.create(function() local r = me(); return r end))) end)
T("c.pcall1", function() return select(2, pcall(function() local r = me(); return r end)) end)
T("c.next_meta", function() local r; local _ = rawlen({}); for k in next, setmetatable({}, { __index = function() r = me() end }) do end; return r end)
T("c.concat1", function() local r; table.concat({ 1 }, setmetatable({}, { __index = function() r = me() end }) and "" or ""); return r end)
T("c.tblunpack", function() local r; table.unpack(setmetatable({}, { __index = function() r = me(); return 1 end }), 1, 1); return r end)
T("c.tblmove", function() local r; table.move(setmetatable({}, { __index = function() r = me(); return 1 end }), 1, 1, 1, {}); return r end)
T("c.rawlen_len", function() local r; local _ = #setmetatable({}, { __len = function() r = me(); return 0 end }); return r end)
T("c.strrep_tostring", function() local r; string.format("%s", setmetatable({}, { __tostring = function() r = me(); return "" end })); return r end)
T("c.strfmt3", function() local r; string.format("%s", setmetatable({}, { __tostring = function() r = me(3); return "" end })); return r end)
T("c.close1", function() local r; do local x <close> = setmetatable({}, { __close = function() r = me(); end }) end; return r end)
T("c.close_err", function() local r; pcall(function() local x <close> = setmetatable({}, { __close = function() r = me(); end }); error("e") end); return r end)
T("c.cowrap_close", function() local r; local co = coroutine.create(function() local x <close> = setmetatable({}, { __close = function() r = me(); end }); coroutine.yield() end); coroutine.resume(co); coroutine.close(co); return r end)
T("c.gc", function() local r; setmetatable({}, { __gc = function() r = r or me() end }); collectgarbage(); collectgarbage(); return r end)
T("c.eq_mt", function() local r; local mt = { __eq = function() r = me(); return true end }; local _ = setmetatable({}, mt) == setmetatable({}, mt); return r end)
T("c.call_mt", function() local r; local o = setmetatable({}, { __call = function() r = me(); end }); o(); return r end)
T("c.call_mt_local", function() local r; local obj = setmetatable({}, { __call = function() r = me(); end }); obj(); return r end)
T("c.call_mt_field", function() local r; local tt = { obj = setmetatable({}, { __call = function() r = me(); end }) }; tt.obj(); return r end)
T("c.call_mt_method", function() local r; local tt = { obj = setmetatable({}, { __call = function() r = me(); end }) }; tt:obj(); return r end)
T("c.for_iter", function() local r; for _ in function() r = me(); end do end; return r end)
T("c.for_iter_call", function() local r; for _ in setmetatable({}, { __call = function() r = me(); end }) do end; return r end)
T("c.hookfn", function() local r; debug.sethook(function() r = r or me() end, "c"); local _ = math.abs(1); debug.sethook(); return r end)
