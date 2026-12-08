-- capi/values_types.lua: single-source host C API <-> Go API scenarios for
-- version, ValueType, is*/to* checks, lightuserdata, rawlen, rawequal,
-- 14 arith ops, 3 compare ops, concat, len, number/string conversion,
-- pushfstring, bytes with embedded NUL, and C closures with upvalues.
local T = dofile("prelude.lua"){}

T("ver.num", function() return H.version() end)
T("type.none", function() return H.typename_none() end)

local samples = {
  { "nil", nil },
  { "bool_t", true },
  { "bool_f", false },
  { "int", 42 },
  { "flt", 3.5 },
  { "str", "hello" },
  { "numstr", "123" },
  { "hexstr", "0x10" },
  { "fltstr", "2.5" },
  { "tbl", { 10, 20, 30 } },
  { "lfn", function() return 1 end },
  { "cfn", H.version },
  { "lud", H.lightud(0x1234) },
  { "ud", H.newudata("abcd", 0) },
  { "th", coroutine.create(function() end) },
}

for _, s in ipairs(samples) do
  local id, v = s[1], s[2]
  T("typename." .. id, function() return H.typename(v) end)
  T("is." .. id, function() return H.is_checks(v) end)
  T("tobool." .. id, function() return H.to_bool(v) end)
  T("tonum." .. id, function() return H.to_number(v) end)
  T("toint." .. id, function() return H.to_integer(v) end)
  T("tostr." .. id, function() return H.to_string(v) end)
  T("coerce." .. id, function() return H.coerce_string(v) end)
  T("rawlen." .. id, function() return H.rawlen(v) end)
  T("toptr." .. id, function() return H.topointer_nonzero(v) end)
end

T("is.noarg", function() return H.is_checks() end)
T("lud.roundtrip", function()
  local p = H.lightud(0xdeadbeef)
  return H.lightud_id(p)
end)
T("lud.nonlud", function() return H.lightud_id(123) end)

-- RawEqual
T("raweq.int_flt", function() return H.rawequal(1, 1.0), H.rawequal(1, 1.5) end)
T("raweq.str", function() return H.rawequal("abc", "a" .. "bc"), H.rawequal("a", "b") end)
T("raweq.meta_bypass", function()
  local mt = { __eq = function() return true end }
  local a, b = setmetatable({}, mt), setmetatable({}, mt)
  return a == b, H.rawequal(a, b), H.rawequal(a, a)
end)
T("raweq.lud", function() return H.rawequal(H.lightud(7), H.lightud(7)), H.rawequal(H.lightud(7), H.lightud(8)) end)

-- All 14 Arith ops (raw + metamethod)
local binops = { "add", "sub", "mul", "mod", "pow", "div", "idiv", "band", "bor", "bxor", "shl", "shr" }
for _, op in ipairs(binops) do
  T("arith." .. op .. ".int", function() return H.arith(op, 13, 5) end)
end
T("arith.unm.int", function() return H.arith("unm", 42) end)
T("arith.bnot.int", function() return H.arith("bnot", 42) end)
T("arith.add.meta", function()
  local mt = { __add = function(a, b) return a.v + b.v end }
  return H.arith("add", setmetatable({ v = 10 }, mt), setmetatable({ v = 25 }, mt))
end)
T("arith.unm.meta", function()
  local mt = { __unm = function(a) return -a.v end }
  return H.arith("unm", setmetatable({ v = 9 }, mt))
end)
T("arith.err", function() return H.arith("add", {}, 1) end)
T("arith.bnot.err", function() return H.arith("bnot", 1.5) end)

-- All 3 Compare ops (raw + metamethod)
for _, op in ipairs({ "eq", "lt", "le" }) do
  T("cmp." .. op .. ".num", function() return H.compare(op, 3, 5), H.compare(op, 5, 5), H.compare(op, 7, 5) end)
  T("cmp." .. op .. ".str", function() return H.compare(op, "a", "b"), H.compare(op, "b", "b") end)
end
T("cmp.meta", function()
  local mt = {
    __eq = function(a, b) return a.v == b.v end,
    __lt = function(a, b) return a.v < b.v end,
    __le = function(a, b) return a.v <= b.v end,
  }
  local x, y = setmetatable({ v = 2 }, mt), setmetatable({ v = 5 }, mt)
  return H.compare("eq", x, setmetatable({ v = 2 }, mt)), H.compare("lt", x, y), H.compare("le", y, x)
end)
T("cmp.lt.err", function() return H.compare("lt", {}, 1) end)

-- Concat & Len
T("concat.empty", function() return H.concat() end)
T("concat.single", function() return H.concat("only") end)
T("concat.multi", function() return H.concat("a", 1, "b", 2.5) end)
T("concat.meta", function()
  local mt = { __concat = function(a, b) return tostring(a.v) .. "+" .. tostring(b) end }
  return H.concat(setmetatable({ v = 7 }, mt), "z")
end)
T("len.str_tbl", function() return H.len("hello"), H.len({ 1, 2, 3, 4 }) end)
T("len.meta", function() return H.len(setmetatable({}, { __len = function() return "custom" end })) end)
T("len.err", function() return H.len(true) end)

-- numbertocstring & stringtonumber
T("num2cstr.int", function() return H.numbertocstring(12345) end)
T("num2cstr.flt", function() return H.numbertocstring(1.5) end)
T("num2cstr.str", function() return H.numbertocstring("123") end)
T("str2num.int", function() return H.stringtonumber("  -42 ") end)
T("str2num.hex", function() return H.stringtonumber("0x2a") end)
T("str2num.flt", function() return H.stringtonumber("3.25") end)
T("str2num.bad", function() return H.stringtonumber("12x") end)

-- pushfstring all 8 specifiers
T("pfs.pct", function() return H.pushfstring("%%") end)
T("pfs.s", function() return H.pushfstring("%s", "world") end)
T("pfs.f", function() return H.pushfstring("%f", 3.5) end)
T("pfs.I", function() return H.pushfstring("%I", 9007199254740993) end)
T("pfs.d", function() return H.pushfstring("%d", -123) end)
T("pfs.c", function() return H.pushfstring("%c", 65) end)
T("pfs.U.ascii", function() return H.pushfstring("%U", 0x41) end)
T("pfs.U.utf8", function() return H.pushfstring("%U", 0x4e2d) end)
T("pfs.p", function() return H.pushfstring("%p") end)

-- bytes with embedded NUL
T("bytes.nul", function()
  local b = H.bytes("a\0b\0c")
  return #b, b:byte(1, 5)
end)

-- C closure upvalues (0, 1, 3 upvalues + mutation)
T("cclos.multi", function()
  local fn = H.make_closure("u1", 20, true)
  local a, b, c = fn("get", 1), fn("get", 2), fn("get", 3)
  fn("set", 2, 99)
  return a, b, c, fn("get", 2), fn("get", 4)
end)
