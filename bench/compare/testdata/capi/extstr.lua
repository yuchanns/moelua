-- capi/extstr.lua: single-source host C API <-> Go API scenarios for
-- ExternalString lifecycle (lua_pushexternalstring keeps external strings
-- external until GC even for <=40B, normalizes short keys in table lookup via
-- luaS_normstr, excludes external payload bytes from collectgarbage("count"),
-- and invokes release exactly once on GC).
local T = dofile("prelude.lua"){}

local function reset()
  collectgarbage("collect")
  collectgarbage("collect")
  H.extstr_reset()
end

T("ext.short_and_table_key", function()
  reset()
  local s = H.extstr("short string <= 40 bytes")
  local rel_alive = H.extstr_releases()
  local t = {}
  t[s] = 42
  local eq = (s == "short string <= 40 bytes")
  local lookup = t["short string <= 40 bytes"]
  local lookup2 = t[s]
  s = nil
  collectgarbage("collect")
  collectgarbage("collect")
  local rel_gc = H.extstr_releases()
  return eq, lookup, lookup2, rel_alive, rel_gc
end)

T("ext.boundary_40_41", function()
  reset()
  local raw40 = string.rep("x", 40)
  local s40 = H.extstr(raw40)
  local raw41 = string.rep("y", 41)
  local s41 = H.extstr(raw41)
  local rel_alive = H.extstr_releases()
  local eq40, eq41 = (s40 == raw40), (s41 == raw41)
  s40, s41 = nil, nil
  collectgarbage("collect")
  collectgarbage("collect")
  local rel_gc = H.extstr_releases()
  return eq40, eq41, rel_alive, rel_gc
end)

T("ext.long_gccount", function()
  reset()
  local before_kb = collectgarbage("count")
  local payload = string.rep("A", 1024 * 1024)
  local ext = H.extstr(payload)
  local after_kb = collectgarbage("count")
  local rel_alive = H.extstr_releases()
  local ok_content = (#ext == 1024 * 1024) and (ext:sub(1, 4) == "AAAA") and (ext:sub(-4) == "AAAA")
  -- External string payload must NOT inflate collectgarbage("count") by 1024 KB.
  local count_excluded = (after_kb - before_kb) < 100
  ext = nil
  payload = nil
  collectgarbage("collect")
  collectgarbage("collect")
  local rel_gc = H.extstr_releases()
  return ok_content, rel_alive, count_excluded, rel_gc
end)

T("ext.embedded_nul", function()
  reset()
  local raw = string.rep("a\0b\0", 20)
  local s = H.extstr(raw)
  local eq = (s == raw) and (#s == 80)
  local alive = H.extstr_releases()
  s = nil
  collectgarbage("collect")
  collectgarbage("collect")
  return eq, alive, H.extstr_releases()
end)
