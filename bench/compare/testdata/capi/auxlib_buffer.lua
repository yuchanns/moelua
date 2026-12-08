-- capi/auxlib_buffer.lua: single-source host C API <-> Go API scenarios for
-- Where, Errorf, RaiseValue, ArgError/TypeError (direct, field, :method shift,
-- tail call, global pushglobalfuncname), Check*/Opt*/CheckOption, ToStringMeta,
-- LenInt, GSub, streaming Buffer (including __tostring re-entry & >40B extstr),
-- Load/Dump round-trip ("t"/"b"/"bt", strip), and portable POSIX FileResult.
local T = dofile("prelude.lua"){}

-- Where, Errorf, RaiseValue
T("where.lvl1", function() return H.where(1) end)
T("where.lvl0", function() return H.where(0) end)
T("where.nested", function()
  local function f()
    local r = H.where(2)
    return r
  end
  local out = f()
  return out
end)
T("errorf.msg", function() return H.errorf("custom error") end)
T("raise.table", function()
  local ok, e = pcall(H.raise_val, { code = 42 })
  return ok, type(e), e.code
end)

-- ArgError / TypeError name inference: direct, field, method self shift, tail call, global
T("argerr.field", function() return H.argerror(1, "bad stuff") end)
T("typeerr.field", function() return H.typeerror(2, "number") end)
T("argerr.method_shift", function()
  local obj = { m = H.method_checkint2 }
  return obj:m("not_int")
end)
T("argerr.global_alias", function()
  _G.MY_HOST_INT = H.checkint
  local ok, err = pcall(_G.MY_HOST_INT, "abc")
  _G.MY_HOST_INT = nil
  return ok, err
end)
T("argerr.tailcall", function()
  local function wrap(x) return H.checkint(x) end
  return wrap("nope")
end)

-- Check* / Opt* / CheckOption
T("checkany.ok", function() return H.checkany(nil), H.checkany(false), H.checkany(7) end)
T("checkany.none", function() return H.checkany() end)
T("checktype.ok", function() return H.checktype("table", { 1 }) end)
T("checktype.err", function() return H.checktype("table", "str") end)
T("checkstr.ok", function() return H.checkstring("abc"), H.checkstring(123) end)
T("checkstr.err", function() return H.checkstring(true) end)
T("optstr.def", function() return H.optstring("def"), H.optstring("def", nil), H.optstring("def", "got") end)
T("optstr.err", function() return H.optstring("def", {}) end)
T("checknum.ok", function() return H.checknumber(3.5), H.checknumber("4.25") end)
T("checknum.err", function() return H.checknumber("bad") end)
T("optnum.def", function() return H.optnumber(1.5), H.optnumber(1.5, nil), H.optnumber(1.5, 2.5) end)
T("checkint.ok", function() return H.checkint(9), H.checkint(9.0), H.checkint("10") end)
T("checkint.frac", function() return H.checkint(1.5) end)
T("checkint.err", function() return H.checkint(false) end)
T("optint.def", function() return H.optint(7), H.optint(7, nil), H.optint(7, 8) end)
T("checkopt.ok", function()
  return H.checkoption("b", { "a", "b", "c" }),
         H.checkoption("b", { "a", "b", "c" }, nil),
         H.checkoption(nil, { "a", "b", "c" }, "c")
end)
T("checkopt.bad", function() return H.checkoption(nil, { "a", "b" }, "z") end)
T("checkopt.num", function() return H.checkoption(nil, { "1", "2" }, 2) end)

-- ToStringMeta / LenInt / GSub
T("tolstr.basic", function() return H.tolstring(nil), H.tolstring(true), H.tolstring(42), H.tolstring("hi") end)
T("tolstr.meta", function()
  local o = setmetatable({}, { __tostring = function() return "custom_str" end })
  return H.tolstring(o)
end)
T("tolstr.bad_meta", function()
  local o = setmetatable({}, { __tostring = function() return 123 end })
  return H.tolstring(o)
end)
T("lenint.ok", function() return H.lenint({ 1, 2, 3 }), H.lenint("abcd") end)
T("lenint.meta_ok", function() return H.lenint(setmetatable({}, { __len = function() return 99 end })) end)
T("lenint.meta_nonint", function() return H.lenint(setmetatable({}, { __len = function() return "bad" end })) end)
T("gsub.basic", function() return H.gsub("foo-bar-foo", "foo", "BAZ"), H.gsub("aaa", "a", "xy") end)

-- Streaming Buffer (short, large >40B, __tostring re-entry, sub, gsub, resultsize)
T("buf.short", function()
  return H.buffer_run({
    { "char", 65 },
    { "str", "bc" },
    { "val", 123 },
    { "sub", 1 },
    { "prep", "XY" },
  })
end)

T("buf.meta_reentry", function()
  local o = setmetatable({}, {
    __tostring = function()
      return H.buffer_run({ { "str", "inner" }, { "char", 33 } })
    end,
  })
  return H.buffer_run({
    { "str", "[" },
    { "tolstr_val", o },
    { "gsub", "a-b-a", "a", "Z" },
    { "str", "]" },
  })
end)

T("buf.large_and_resultsize", function()
  local big = string.rep("0123456789", 100) -- 1000B > 40B
  local s = H.buffer_run({
    { "str", big },
    { "resultsize", "TAIL" },
  })
  return #s, s:sub(1, 10), s:sub(-4)
end)

T("buf.large_gccount", function()
  collectgarbage("collect")
  collectgarbage("collect")
  local before = collectgarbage("count")
  local chunk = string.rep("B", 65536)
  local ops = {}
  for i = 1, 16 do ops[i] = { "str", chunk } end -- 1 MiB built via luaL_Buffer
  local s = H.buffer_run(ops)
  local after = collectgarbage("count")
  local ok = (#s == 1024 * 1024) and (s:sub(1, 4) == "BBBB")
  local count_excluded = (after - before) < 200
  return ok, count_excluded
end)

-- Load / Dump round-trip ("t", "b", "bt", strip)
T("loaddump.text_bt", function()
  local st, fn = H.load_dump("return 6 * 7", "=ld1", "t", false, "b")
  return st, fn()
end)
T("loaddump.strip", function()
  local st, fn = H.load_dump("local x = 1\nreturn x + 2", "=ld2", "bt", true, "bt")
  return st, fn(), debug.getinfo(fn, "l").currentline
end)
T("loaddump.mode_reject_bin_as_t", function()
  return H.load_dump("return 1", "=ld3", "t", false, "t")
end)
T("loaddump.mode_reject_text_as_b", function()
  return H.load_dump("return 1", "=ld4", "b", false, "bt")
end)

-- Portable POSIX FileResult (errno 0, ENOENT=2, EBADF=9, EISDIR=21, EINVAL=22)
T("fileres.enoent_named", function() return H.fileresult(2, "missing.txt") end)
T("fileres.enoent_unnamed", function() return H.fileresult(2, nil) end)
T("fileres.ebadf", function() return H.fileresult(9, nil) end)
T("fileres.eisdir", function() return H.fileresult(21, ".") end)
T("fileres.einval", function() return H.fileresult(22, nil) end)
