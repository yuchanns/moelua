-- argerr/stdlib_sweep_rc1_rc2.lua: cases that differ from C Lua 5.5.1 for RC1_RC2 (combined RC1 (argument error function name) and RC2 (luaL_check*/typeerror wording)).
-- Split from stdlib_sweep.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "debug.getmetatable.none", "debug.getupvalue.str_flt", "debug.getupvalue.str_nan",
    "debug.setuservalue.str_num_flt", "debug.upvalueid.nilnil", "debug.upvalueid.num_tbl",
    "debug.upvalueid.str_tbl", "debug.upvalueid.str_bool", "debug.upvalueid.str_str",
    "debug.upvalueid.str_flt", "debug.upvalueid.str_nan", "debug.upvalueid.tbl_str",
    "debug.upvaluejoin.str_flt", "debug.upvaluejoin.str_nan", "io.type.none", "math.abs.none",
    "math.abs.nil", "math.abs.nilnil", "math.abs.tbl", "math.abs.bool", "math.abs.str_tbl",
    "math.abs.str_bool", "math.abs.str_str", "math.abs.str_flt", "math.abs.str_nan",
    "math.abs.str_num_flt", "math.abs.tbl_str", "math.abs.fn", "math.fmod.nil", "math.fmod.nilnil",
    "math.fmod.tbl", "math.fmod.bool", "math.fmod.num_tbl", "math.fmod.str_tbl",
    "math.fmod.str_bool", "math.fmod.str_str", "math.fmod.str_flt", "math.fmod.str_nan",
    "math.fmod.str_num_flt", "math.fmod.tbl_str", "math.fmod.fn", "math.frexp.nil",
    "math.frexp.nilnil", "math.frexp.tbl", "math.frexp.bool", "math.frexp.str_tbl",
    "math.frexp.str_bool", "math.frexp.str_str", "math.frexp.str_flt", "math.frexp.str_nan",
    "math.frexp.str_num_flt", "math.frexp.tbl_str", "math.frexp.fn", "math.ldexp.nil",
    "math.ldexp.nilnil", "math.ldexp.tbl", "math.ldexp.bool", "math.ldexp.num_tbl",
    "math.ldexp.str_tbl", "math.ldexp.str_bool", "math.ldexp.str_str", "math.ldexp.str_flt",
    "math.ldexp.str_nan", "math.ldexp.str_num_flt", "math.ldexp.tbl_str", "math.ldexp.fn",
    "math.modf.nil", "math.modf.nilnil", "math.modf.tbl", "math.modf.bool", "math.modf.str_tbl",
    "math.modf.str_bool", "math.modf.str_str", "math.modf.str_flt", "math.modf.str_nan",
    "math.modf.str_num_flt", "math.modf.tbl_str", "math.modf.fn", "math.sqrt.none",
    "math.sqrt.nil", "math.sqrt.nilnil", "math.sqrt.tbl", "math.sqrt.bool", "math.sqrt.str_tbl",
    "math.sqrt.str_bool", "math.sqrt.str_str", "math.sqrt.str_flt", "math.sqrt.str_nan",
    "math.sqrt.str_num_flt", "math.sqrt.tbl_str", "math.sqrt.fn", "math.type.none", "math.ult.nil",
    "math.ult.nilnil", "math.ult.tbl", "math.ult.bool", "math.ult.num_tbl", "math.ult.str_tbl",
    "math.ult.str_bool", "math.ult.str_str", "math.ult.flt", "math.ult.hugeflt",
    "math.ult.str_flt", "math.ult.str_nan", "math.ult.str_num_flt", "math.ult.tbl_str",
    "math.ult.fn", "string.find.str_num_flt", "string.gmatch.str_num_flt", "string.gsub.str_str",
    "string.gsub.str_flt", "string.gsub.str_nan", "string.lower.none", "string.lower.nil",
    "string.lower.nilnil", "string.lower.tbl", "string.lower.bool", "string.lower.tbl_str",
    "string.lower.fn", "string.match.str_num_flt", "string.reverse.none", "string.reverse.nil",
    "string.reverse.nilnil", "string.reverse.tbl", "string.reverse.bool", "string.reverse.tbl_str",
    "string.reverse.fn", "string.unpack.str_num_flt", "string.upper.none", "string.upper.nil",
    "string.upper.nilnil", "string.upper.tbl", "string.upper.bool", "string.upper.tbl_str",
    "string.upper.fn", "table.concat.str_tbl", "table.concat.str_bool", "table.concat.str_num_flt",
    "table.create.nil", "table.create.nilnil", "table.create.tbl", "table.create.bool",
    "table.create.num_tbl", "table.create.str_tbl", "table.create.str_bool",
    "table.create.str_str", "table.create.flt", "table.create.hugeflt", "table.create.str_flt",
    "table.create.str_nan", "table.create.str_num_flt", "table.create.tbl_str", "table.create.fn",
    "table.remove.tbl_str", "table.unpack.str_tbl", "table.unpack.str_bool",
    "table.unpack.str_str", "table.unpack.str_flt", "table.unpack.str_nan",
    "table.unpack.str_num_flt", "table.unpack.tbl_str", "utf8.char.nil", "utf8.char.nilnil",
    "utf8.char.tbl", "utf8.char.bool", "utf8.char.num_tbl", "utf8.char.str_tbl",
    "utf8.char.str_bool", "utf8.char.str_str", "utf8.char.flt", "utf8.char.hugeflt",
    "utf8.char.str_flt", "utf8.char.str_nan", "utf8.char.str_num_flt", "utf8.char.tbl_str",
    "utf8.char.fn", "utf8.codepoint.num_tbl", "utf8.codepoint.str_tbl", "utf8.codepoint.str_bool",
    "utf8.codepoint.str_str", "utf8.codepoint.str_flt", "utf8.codepoint.str_nan",
    "utf8.codepoint.str_num_flt", "utf8.len.num_tbl", "utf8.len.str_tbl", "utf8.len.str_bool",
    "utf8.len.str_str", "utf8.len.str_flt", "utf8.len.str_nan", "utf8.len.str_num_flt",
    "utf8.offset.num_tbl", "utf8.offset.str_tbl", "utf8.offset.str_bool", "utf8.offset.str_str",
    "utf8.offset.flt", "utf8.offset.hugeflt", "utf8.offset.str_flt", "utf8.offset.str_nan",
    "utf8.offset.str_num_flt",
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
