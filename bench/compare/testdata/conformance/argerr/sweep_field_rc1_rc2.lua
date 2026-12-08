-- argerr/sweep_field_rc1_rc2.lua: cases that differ from C Lua 5.5.1 for RC1_RC2 (combined RC1 (argument error function name) and RC2 (luaL_check*/typeerror wording)).
-- Split from sweep_field.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "io.type.none", "math.type.none", "utf8.char.nil", "utf8.char.nilnil", "utf8.char.tbl",
    "utf8.char.bool", "utf8.char.num_tbl", "utf8.char.str_tbl", "utf8.char.str_bool",
    "utf8.char.str_str", "utf8.char.flt", "utf8.char.hugeflt", "utf8.char.str_flt",
    "utf8.char.str_nan", "utf8.char.str_num_flt", "utf8.char.tbl_str", "utf8.char.fn",
  },
}
-- sweep every library function with bad argument shapes, called as lib.fn(...)
-- so that the reported function name is the field name in both implementations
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
  local call = load("local args, k = ...; return " .. n .. "(table.unpack(args, 1, k))", "=sweep")
  for _, s in ipairs(shapes) do
    local args = { table.unpack(s, 3, 2 + s[2]) }
    T(n .. "." .. s[1], function() return call(args, s[2]) end)
  end
end
