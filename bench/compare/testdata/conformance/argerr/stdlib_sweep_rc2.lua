-- argerr/stdlib_sweep_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from stdlib_sweep.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "math.acos.none", "math.acos.nil", "math.acos.nilnil", "math.acos.tbl", "math.acos.bool",
    "math.acos.str_tbl", "math.acos.str_bool", "math.acos.str_str", "math.acos.str_flt",
    "math.acos.str_nan", "math.acos.str_num_flt", "math.acos.tbl_str", "math.acos.fn",
    "math.asin.none", "math.asin.nil", "math.asin.nilnil", "math.asin.tbl", "math.asin.bool",
    "math.asin.str_tbl", "math.asin.str_bool", "math.asin.str_str", "math.asin.str_flt",
    "math.asin.str_nan", "math.asin.str_num_flt", "math.asin.tbl_str", "math.asin.fn",
    "math.deg.none", "math.deg.nil", "math.deg.nilnil", "math.deg.tbl", "math.deg.bool",
    "math.deg.str_tbl", "math.deg.str_bool", "math.deg.str_str", "math.deg.str_flt",
    "math.deg.str_nan", "math.deg.str_num_flt", "math.deg.tbl_str", "math.deg.fn", "math.exp.none",
    "math.exp.nil", "math.exp.nilnil", "math.exp.tbl", "math.exp.bool", "math.exp.str_tbl",
    "math.exp.str_bool", "math.exp.str_str", "math.exp.str_flt", "math.exp.str_nan",
    "math.exp.str_num_flt", "math.exp.tbl_str", "math.exp.fn", "math.rad.none", "math.rad.nil",
    "math.rad.nilnil", "math.rad.tbl", "math.rad.bool", "math.rad.str_tbl", "math.rad.str_bool",
    "math.rad.str_str", "math.rad.str_flt", "math.rad.str_nan", "math.rad.str_num_flt",
    "math.rad.tbl_str", "math.rad.fn", "math.tan.none", "math.tan.nil", "math.tan.nilnil",
    "math.tan.tbl", "math.tan.bool", "math.tan.str_tbl", "math.tan.str_bool", "math.tan.str_str",
    "math.tan.str_flt", "math.tan.str_nan", "math.tan.str_num_flt", "math.tan.tbl_str",
    "math.tan.fn", "string.packsize.num_tbl", "string.packsize.str_tbl",
    "string.packsize.str_bool", "string.packsize.str_str", "string.packsize.flt",
    "string.packsize.hugeflt", "string.packsize.str_flt", "string.packsize.str_nan",
    "string.packsize.str_num_flt", "table.move.none",
  },
}
-- sweep every function in every library with a set of bad argument shapes
local libs = { "string", "table", "math", "utf8", "coroutine", "os", "io", "debug" }
local unsafe = {
  ["os.exit"] = true, ["os.execute"] = true, ["os.remove"] = true, ["os.rename"] = true, ["os.tmpname"] = true,
  ["io.read"] = true, ["io.lines"] = true, ["io.write"] = true, ["io.input"] = true, ["io.output"] = true,
  ["io.popen"] = true, ["io.close"] = true, ["io.open"] = true, ["io.tmpfile"] = true,
  ["debug.debug"] = true, ["debug.sethook"] = true, ["debug.setmetatable"] = true, ["coroutine.yield"] = true,
  ["coroutine.running"] = true, ["coroutine.isyieldable"] = true, ["os.time"] = true, ["os.clock"] = true,
  ["os.date"] = true, ["math.random"] = true, ["math.randomseed"] = true, ["debug.gethook"] = true,
  ["debug.getregistry"] = true, ["debug.setcstacklimit"] = true, ["debug.traceback"] = true, ["os.getenv"] = true,
  ["debug.getinfo"] = true, ["coroutine.close"] = true, ["debug.getlocal"] = true, ["os.difftime"] = true,
}
local shapes = {
  { "none", 0 }, { "nil", 1, nil }, { "nilnil", 2, nil, nil }, { "tbl", 1, {} }, { "bool", 1, true },
  { "num_tbl", 2, 1, {} }, { "str_tbl", 2, "a", {} }, { "str_bool", 2, "a", true }, { "str_str", 2, "a", "b" },
  { "flt", 1, 1.5 }, { "hugeflt", 1, 2^63 }, { "str_flt", 2, "abc", 1.5 }, { "str_nan", 2, "abc", 0/0 },
  { "str_num_flt", 3, "abc", 1, 2.5 }, { "tbl_str", 2, {}, "x" }, { "fn", 1, print },
}
local names = {}
for _, l in ipairs(libs) do
  for k, v in pairs(_G[l]) do
    if type(v) == "function" and not unsafe[l .. "." .. k] then names[#names + 1] = l .. "." .. k end
  end
end
table.sort(names)
for _, n in ipairs(names) do
  local l, k = n:match("(%w+)%.(%w+)")
  local f = _G[l][k]
  for _, s in ipairs(shapes) do
    local args = { table.unpack(s, 3, 2 + s[2]) }
    T(n .. "." .. s[1], function() return f(table.unpack(args, 1, s[2])) end)
  end
end
