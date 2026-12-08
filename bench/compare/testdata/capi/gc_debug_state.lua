-- capi/gc_debug_state.lua: single-source host C API <-> Go API scenarios for
-- all 10 lua_gc ops & 6 LUA_GCP* params, warnings (@on/@off/toCont),
-- debug/upvalue inspection & UpvalueJoin, HostHook, and isolated sub-states
-- (AllocHook step-by-step OOM, memlimit, WithSeed, AtPanic, OpenSelectedLibs).
local T = dofile("prelude.lua"){}

-- GC 10 ops + 6 params
T("gc.stop_restart_running", function()
  local r0 = H.gc("isrunning")
  H.gc("stop")
  local r1 = H.gc("isrunning")
  H.gc("restart")
  local r2 = H.gc("isrunning")
  return r0, r1, r2
end)

T("gc.mode_switch", function()
  local prev1 = H.gc("gen")
  local prev2 = H.gc("inc")
  local prev3 = H.gc("inc")
  return prev1, prev2, prev3
end)

T("gc.params_all6", function()
  local names = { "minormul", "majorminor", "minormajor", "pause", "stepmul", "stepsize" }
  local out = {}
  for _, p in ipairs(names) do
    local orig = H.gc("param", p, -1)
    local prev = H.gc("param", p, 25)
    local cur = H.gc("param", p, -1)
    H.gc("param", p, orig)
    local restored = H.gc("param", p, -1)
    out[#out + 1] = p .. ":" .. tostring(orig == prev) .. ":" .. tostring(cur) .. ":" .. tostring(restored == orig)
  end
  return table.concat(out, ",")
end)

T("gc.count_and_step", function()
  H.gc("collect")
  local kb, b = H.gc("count")
  local stepped = H.gc("step", 10)
  return kb >= 0, b >= 0 and b < 1024, type(stepped)
end)

-- Warnings (@on/@off/toCont)
T("warn.capture", function()
  return H.capture_warnings(function()
    H.warn("hello", false)
    H.warn("part1-", true)
    H.warn("part2", false)
    H.warn("@off", false)
    H.warn("silenced", false)
    H.warn("@on", false)
    H.warn("back", false)
  end)
end)

-- Debug info, getlocal/setlocal, getupvalue/setupvalue, upvaluejoin/id
T("debug.getinfo_func", function()
  local up = 10
  local function f(a, b, ...) return a + b + up end
  local info = H.getinfo(f, "Su")
  return info.what, info.nups, info.nparams, info.isvararg
end)

T("debug.local_get_set", function()
  local function inner()
    local x = 10
    local y = 20
    local n1, v1 = H.getlocal(1, 1)
    local n2, v2 = H.getlocal(1, 2)
    local sn = H.setlocal(1, 2, 99)
    local missing = H.getlocal(1, 50)
    return n1, v1, n2, v2, sn, y, missing
  end
  return inner()
end)

T("debug.upvalue_join", function()
  local function make(init)
    local v = init
    return function() return v end, function(x) v = x end
  end
  local g1, s1 = make(10)
  local g2, s2 = make(20)
  local eq_before = H.upvalueid_eq(g1, 1, g2, 1)
  local un, uv = H.getupvalue(g1, 1)
  local setn = H.setupvalue(g1, 1, 11)
  H.upvaluejoin(g2, 1, g1, 1)
  local eq_after = H.upvalueid_eq(g1, 1, g2, 1)
  s1(77)
  return eq_before, un, uv, setn, eq_after, g1(), g2()
end)

-- HostHook (call/ret/line/count)
T("hook.call_ret_line", function()
  local function work()
    local a = 1
    local b = a + 2
    return b
  end
  local st, mask, cnt, log = H.host_hook("cr", 0, work)
  return st, mask, cnt, log
end)

T("hook.count", function()
  local function work()
    local s = 0
    for i = 1, 5 do s = s + i end
    return s
  end
  local st, mask, cnt, log = H.host_hook("", 10, work)
  return st, mask, cnt, #log > 0
end)

-- Sub-states: WithSeed, OpenSelectedLibs, AtPanic, AllocHook OOM sweep, memlimit
T("sub.seed_and_libs", function()
  -- libs = 1 (LUA_GLIBK = base lib only: print/type present, math/string absent)
  local st, r = H.substate_run({ seed = 12345, libs = 1 }, [[
    return type(type) .. "," .. type(math) .. "," .. type(string)
  ]])
  return st, r
end)

T("sub.atpanic", function()
  local st, msg = H.substate_run({ unprotected = true }, [[
    error("unprotected_boom", 0)
  ]])
  return st, msg
end)

T("sub.memlimit", function()
  -- Tight limit fails cleanly with ERRMEM; generous limit succeeds.
  local st_fail, _, did_fail = H.substate_run({ memlimit = 1024 }, [[
    local t = {}
    for i = 1, 5000 do t[i] = string.rep("x", 64) .. i end
    return #t
  ]])
  local st_ok, r_ok, did_ok_fail = H.substate_run({ memlimit = 32 * 1024 * 1024 }, [[
    local s = 0
    for i = 1, 100 do s = s + i end
    return s
  ]])
  return st_fail, did_fail, st_ok, r_ok, did_ok_fail
end)

T("sub.allochook_sweep", function()
  -- Step-by-step allocation failure injection (like memerr.lua): every failing
  -- step must cleanly return ERRMEM (no crash/corruption) until budget suffices.
  local code = [[
    local t = {}
    for i = 1, 20 do t[i] = "item_" .. i end
    return table.concat(t, ",")
  ]]
  local saw_errmem = false
  local bad_status = nil
  local final_ok = nil
  for n = 1, 500 do
    local st, res = H.substate_run({ fail_at = n }, code)
    if st == "ERRMEM" then
      saw_errmem = true
    elseif st == "OK" then
      final_ok = res
      break
    else
      bad_status = st .. ":" .. tostring(res)
      break
    end
  end
  return saw_errmem, bad_status, final_ok
end)
