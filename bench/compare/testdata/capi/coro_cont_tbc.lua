-- capi/coro_cont_tbc.lua: single-source host C API <-> Go API scenarios for
-- IsYieldable, CheckStack, CallCont (lua_callk), PCallCont (lua_pcallk),
-- YieldCont (lua_yieldk), ToClose/CloseSlot (LIFO, unwind, error override,
-- yield across TBC), and Thread.Close / lua_closethread reset+reuse.
local T = dofile("prelude.lua"){}

T("yieldable.main", function() return H.isyieldable() end)
T("yieldable.coro", function()
  local co = coroutine.create(function() return H.isyieldable() end)
  return coroutine.resume(co)
end)
T("yieldable.across_pcall", function()
  local co = coroutine.create(function()
    return pcall(function() return H.isyieldable() end)
  end)
  return coroutine.resume(co)
end)
T("checkstack.ok", function() return H.checkstack(50), H.checkstack(1000) end)

-- CallCont (lua_callk): normal return + yield/resume into continuation
T("callk.normal", function()
  return H.callk(
    function(a, b) return a + b, a * b end,
    function(st, x, y) return st, x, y end,
    3, 4
  )
end)
T("callk.yield_resume", function()
  local co = coroutine.create(function()
    return H.callk(
      function(a)
        local r = coroutine.yield("mid:" .. a)
        return r .. "!"
      end,
      function(st, res) return st, "k:" .. res end,
      10
    )
  end)
  local ok1, y1 = coroutine.resume(co)
  local ok2, st, res = coroutine.resume(co, "resumed")
  return ok1, y1, ok2, st, res
end)

-- PCallCont (lua_pcallk): normal, error, msgh, yield+resume, error-after-yield
T("pcallk.normal", function()
  return H.pcallk(
    function(a) return a * 2 end,
    nil,
    function(st, v) return st, v end,
    21
  )
end)
T("pcallk.err_no_msgh", function()
  return H.pcallk(
    function() error("boom") end,
    nil,
    function(st, e) return st, e end
  )
end)
T("pcallk.err_with_msgh", function()
  return H.pcallk(
    function() error("boom") end,
    function(e) return "handled:" .. e end,
    function(st, e) return st, e end
  )
end)
T("pcallk.yield_ok", function()
  local co = coroutine.create(function()
    return H.pcallk(
      function()
        local x = coroutine.yield("y1")
        return x + 100
      end,
      nil,
      function(st, v) return st, v end
    )
  end)
  local ok1, y1 = coroutine.resume(co)
  local ok2, st, v = coroutine.resume(co, 5)
  return ok1, y1, ok2, st, v
end)
T("pcallk.yield_then_err", function()
  local co = coroutine.create(function()
    return H.pcallk(
      function()
        coroutine.yield("y2")
        error("after_yield")
      end,
      function(e) return "mh:" .. e end,
      function(st, e) return st, e end
    )
  end)
  local ok1, y1 = coroutine.resume(co)
  local ok2, st, e = coroutine.resume(co)
  return ok1, y1, ok2, st, e
end)

-- YieldCont (lua_yieldk)
T("yieldk.basic", function()
  local co = coroutine.create(function()
    return H.yieldk(
      function(st, a, b) return st, a + b end,
      "from_yieldk", 99
    )
  end)
  local ok1, y1, y2 = coroutine.resume(co)
  local ok2, st, sum = coroutine.resume(co, 7, 8)
  return ok1, y1, y2, ok2, st, sum
end)

-- Nested CallCont -> YieldCont
T("cont.nested", function()
  local co = coroutine.create(function()
    return H.callk(
      function()
        return H.yieldk(
          function(st, v) return "inner:" .. st .. ":" .. v end,
          "pause"
        )
      end,
      function(st, v) return "outer:" .. st .. ":" .. v end
    )
  end)
  local ok1, y = coroutine.resume(co)
  local ok2, r = coroutine.resume(co, "go")
  return ok1, y, ok2, r
end)

-- ToClose / CloseSlot (LIFO, explicit early close, error unwind, error override, yield)
local function closer(log, name, fail_msg)
  return setmetatable({}, {
    __close = function(_, err)
      log[#log + 1] = name .. ":" .. tostring(err)
      if fail_msg then error(fail_msg, 0) end
    end,
  })
end

T("tbc.lifo_normal", function()
  local log = {}
  local st, r = H.toclose_run({ closer(log, "a"), closer(log, "b"), closer(log, "c") }, 0, function()
    log[#log + 1] = "body"
    return "done"
  end)
  return st, r, table.concat(log, ",")
end)

T("tbc.closeslot_early", function()
  local log = {}
  local st, r = H.toclose_run({ closer(log, "a"), closer(log, "b"), closer(log, "c") }, 2, function()
    log[#log + 1] = "body"
    return "ok"
  end)
  return st, r, table.concat(log, ",")
end)

T("tbc.error_unwind", function()
  local log = {}
  local ok, err = pcall(H.toclose_run, { closer(log, "a"), closer(log, "b") }, 0, function()
    log[#log + 1] = "body"
    error("orig", 0)
  end)
  return ok, err, table.concat(log, ",")
end)

T("tbc.error_override", function()
  local log = {}
  local ok, err = pcall(H.toclose_run, { closer(log, "a"), closer(log, "b", "from_b") }, 0, function()
    error("orig", 0)
  end)
  return ok, err, table.concat(log, ",")
end)

T("tbc.yield_then_close", function()
  local log = {}
  local co = coroutine.create(function()
    return H.toclose_run({ closer(log, "a"), closer(log, "b") }, 0, function()
      local v = coroutine.yield("paused")
      log[#log + 1] = "after:" .. v
      return v
    end)
  end)
  local ok1, y = coroutine.resume(co)
  local mid = table.concat(log, ",")
  local ok2, st, r = coroutine.resume(co, "resume")
  return ok1, y, mid, ok2, st, r, table.concat(log, ",")
end)

-- Thread.Close (lua_closethread) closing TBC + resetting dead/suspended thread for reuse
T("thread.close_reuse_suspended", function()
  local log = {}
  local st1, cst, cerr, st2, r2 = H.thread_close_reuse(
    function()
      local x <close> = closer(log, "t1")
      coroutine.yield("hold")
    end,
    function()
      return "reused_ok"
    end
  )
  return st1, cst, cerr, st2, r2, table.concat(log, ",")
end)

T("thread.close_reuse_err", function()
  local log = {}
  local st1, cst, cerr, st2, r2 = H.thread_close_reuse(
    function()
      local x <close> = closer(log, "t2")
      error("dead_err", 0)
    end,
    function()
      return "reused_after_err"
    end
  )
  return st1, cst, cerr, st2, r2, table.concat(log, ",")
end)
