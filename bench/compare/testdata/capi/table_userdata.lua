-- capi/table_userdata.lua: single-source host C API <-> Go API scenarios for
-- globals (_ENV metamethods), metamethod indexing (Index/Field/IndexInt),
-- rawgetp/rawsetp, next, Ref/Unref freelist, Userdata + multi-uservalues,
-- named metatables, TestUserdata/CheckUserdata, GetMetafield/CallMeta, GetSubTable.
local T = dofile("prelude.lua"){}

-- Globals via _ENV metamethods
T("global.plain", function()
  H.setglobal("_capi_g1", 123)
  local v = H.getglobal("_capi_g1")
  H.setglobal("_capi_g1", nil)
  return v, H.getglobal("_capi_g1")
end)

T("global.env_meta", function()
  local log = {}
  local mt = {
    __index = function(_, k) log[#log + 1] = "get:" .. k; return "from_mt:" .. k end,
    __newindex = function(_, k, v) log[#log + 1] = "set:" .. k .. "=" .. tostring(v) end,
  }
  setmetatable(_G, mt)
  local v = H.getglobal("_capi_missing_key")
  H.setglobal("_capi_new_key", 77)
  setmetatable(_G, nil)
  return v, table.concat(log, ",")
end)

-- Metamethod indexing (Index / SetIndex / Field / SetField / IndexInt / SetIndexInt)
T("index.chained", function()
  local base = { a = 10, [3] = "three" }
  local mid = setmetatable({}, { __index = base })
  local top = setmetatable({}, { __index = mid })
  return H.index(top, "a"), H.field(top, "a"), H.indexi(top, 3), H.index(top, "nope")
end)

T("setindex.newindex_fn", function()
  local log = {}
  local t = setmetatable({}, {
    __newindex = function(_, k, v) log[#log + 1] = tostring(k) .. "=" .. tostring(v) end,
  })
  H.setindex(t, "k1", 1)
  H.setfield(t, "k2", 2)
  H.setindexi(t, 5, "five")
  return table.concat(log, ",")
end)

-- rawgetp / rawsetp
T("rawp.basic", function()
  local t = {}
  H.rawsetp(t, 1001, "p1")
  H.rawsetp(t, 1002, "p2")
  local a, b = H.rawgetp(t, 1001), H.rawgetp(t, 1002)
  H.rawsetp(t, 1001, nil)
  return a, b, H.rawgetp(t, 1001)
end)

-- next (sorted traversal + invalid key error)
T("next.all", function()
  local t = { a = 1, b = 2, c = 3 }
  local ks = {}
  local k, v = H.next(t, nil)
  while k ~= nil do
    ks[#ks + 1] = k .. "=" .. v
    k, v = H.next(t, k)
  end
  table.sort(ks)
  return table.concat(ks, ",")
end)
T("next.invalid", function() return H.next({ a = 1 }, "missing_key") end)

-- Ref / Unref freelist (LUA_REFNIL = -1, LUA_NOREF = -2)
T("ref.freelist", function()
  local t = {}
  local rnil = H.ref(t, nil)
  local r1 = H.ref(t, "one")
  local r2 = H.ref(t, "two")
  local r3 = H.ref(t, "three")
  H.unref(t, r2)
  H.unref(t, r1)
  local r4 = H.ref(t, "four")
  local r5 = H.ref(t, "five")
  local r6 = H.ref(t, "six")
  H.unref(t, -1) -- REFNIL noop
  H.unref(t, -2) -- NOREF noop
  return rnil, r1, r2, r3, r4, r5, r6, t[r4], t[r5], t[r6]
end)

-- Userdata + multi-uservalues + GC write barrier
T("udata.zero_uv", function()
  local u = H.newudata("hello\0world", 0)
  local b, ok = H.udata_bytes(u)
  local v1, has1 = H.getuv(u, 1)
  local set1 = H.setuv(u, 1, "x")
  return ok, #b, b == "hello\0world", H.rawlen(u), v1, has1, set1
end)

T("udata.multi_uv_gc", function()
  local u = H.newudata("payload", 3)
  collectgarbage("collect")
  collectgarbage("collect")
  -- Write newly allocated tables into an old userdata (exercises GC write barrier).
  local s1 = H.setuv(u, 1, { tag = "uv1" })
  local s2 = H.setuv(u, 2, "uv2")
  local s3 = H.setuv(u, 3, { tag = "uv3" })
  local s0 = H.setuv(u, 0, "bad")
  local s4 = H.setuv(u, 4, "bad")
  collectgarbage("collect")
  collectgarbage("collect")
  local v1, ok1 = H.getuv(u, 1)
  local v2, ok2 = H.getuv(u, 2)
  local v3, ok3 = H.getuv(u, 3)
  local v4, ok4 = H.getuv(u, 4)
  return s1, s2, s3, s0, s4, ok1, v1.tag, ok2, v2, ok3, v3.tag, ok4, v4
end)

-- Named metatables, TestUserdata, CheckUserdata
T("mt.named", function()
  local mt1, created1 = H.newmt("CAPI.Point")
  local mt2, created2 = H.newmt("CAPI.Point")
  local mt3, exists3 = H.getmt("CAPI.Point")
  local _, exists_missing = H.getmt("CAPI.NoSuch")
  local u = H.newudata("xy", 0)
  H.setmt_name(u, "CAPI.Point")
  local b_ok, ok = H.testudata(u, "CAPI.Point")
  local b_bad, ok_bad = H.testudata(u, "CAPI.Other")
  local b_chk = H.checkudata(u, "CAPI.Point")
  return created1, created2, mt1 == mt2, mt1 == mt3, exists3, exists_missing, ok, b_ok, ok_bad, b_bad, b_chk
end)

T("mt.checkudata.err_wrong_mt", function()
  local u = H.newudata("ab", 0)
  return H.checkudata(u, "CAPI.Point")
end)

T("mt.checkudata.err_not_ud", function()
  return H.checkudata(123, "CAPI.Point")
end)

-- GetMetafield / CallMeta / GetSubTable
T("meta.field_call", function()
  local o = setmetatable({}, {
    __tag = "hello",
    __custom = function(x) return "called:" .. type(x) end,
  })
  local f1, ok1 = H.getmetafield(o, "__tag")
  local f2, ok2 = H.getmetafield(o, "__missing")
  local r1, cok1 = H.callmeta(o, "__custom")
  local r2, cok2 = H.callmeta(o, "__missing")
  return ok1, f1, ok2, f2, cok1, r1, cok2, r2
end)

T("subtable", function()
  local t = {}
  local sub1, ex1 = H.getsubtable(t, "child")
  sub1.k = 9
  local sub2, ex2 = H.getsubtable(t, "child")
  return ex1, ex2, sub1 == sub2, sub2.k
end)
