-- argerr/sweep_field.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "debug.getmetatable.none", "debug.getupvalue.str_flt", "debug.getupvalue.str_nan",
    "debug.setlocal.none", "debug.setlocal.nil", "debug.setlocal.nilnil", "debug.setlocal.tbl",
    "debug.setlocal.bool", "debug.setlocal.num_tbl", "debug.setlocal.str_tbl",
    "debug.setlocal.str_bool", "debug.setlocal.str_str", "debug.setlocal.flt",
    "debug.setlocal.hugeflt", "debug.setlocal.str_flt", "debug.setlocal.str_nan",
    "debug.setlocal.str_num_flt", "debug.setlocal.tbl_str", "debug.setlocal.fn",
    "debug.setuservalue.str_num_flt", "debug.upvalueid.none", "debug.upvalueid.nil",
    "debug.upvalueid.nilnil", "debug.upvalueid.tbl", "debug.upvalueid.bool",
    "debug.upvalueid.num_tbl", "debug.upvalueid.str_tbl", "debug.upvalueid.str_bool",
    "debug.upvalueid.str_str", "debug.upvalueid.flt", "debug.upvalueid.hugeflt",
    "debug.upvalueid.str_flt", "debug.upvalueid.str_nan", "debug.upvalueid.tbl_str",
    "debug.upvalueid.fn", "debug.upvaluejoin.str_flt", "debug.upvaluejoin.str_nan", "io.type.none",
    "math.abs.none", "math.abs.nil", "math.abs.nilnil", "math.abs.tbl", "math.abs.bool",
    "math.abs.str_tbl", "math.abs.str_bool", "math.abs.str_str", "math.abs.str_flt",
    "math.abs.str_nan", "math.abs.str_num_flt", "math.abs.tbl_str", "math.abs.fn",
    "math.acos.none", "math.acos.nil", "math.acos.nilnil", "math.acos.tbl", "math.acos.bool",
    "math.acos.str_tbl", "math.acos.str_bool", "math.acos.str_str", "math.acos.str_flt",
    "math.acos.str_nan", "math.acos.str_num_flt", "math.acos.tbl_str", "math.acos.fn",
    "math.asin.none", "math.asin.nil", "math.asin.nilnil", "math.asin.tbl", "math.asin.bool",
    "math.asin.str_tbl", "math.asin.str_bool", "math.asin.str_str", "math.asin.str_flt",
    "math.asin.str_nan", "math.asin.str_num_flt", "math.asin.tbl_str", "math.asin.fn",
    "math.cos.hugeflt", "math.deg.none", "math.deg.nil", "math.deg.nilnil", "math.deg.tbl",
    "math.deg.bool", "math.deg.str_tbl", "math.deg.str_bool", "math.deg.str_str",
    "math.deg.str_flt", "math.deg.str_nan", "math.deg.str_num_flt", "math.deg.tbl_str",
    "math.deg.fn", "math.exp.none", "math.exp.nil", "math.exp.nilnil", "math.exp.tbl",
    "math.exp.bool", "math.exp.str_tbl", "math.exp.str_bool", "math.exp.str_str",
    "math.exp.str_flt", "math.exp.str_nan", "math.exp.str_num_flt", "math.exp.tbl_str",
    "math.exp.fn", "math.fmod.nil", "math.fmod.nilnil", "math.fmod.tbl", "math.fmod.bool",
    "math.fmod.num_tbl", "math.fmod.str_tbl", "math.fmod.str_bool", "math.fmod.str_str",
    "math.fmod.str_flt", "math.fmod.str_nan", "math.fmod.str_num_flt", "math.fmod.tbl_str",
    "math.fmod.fn", "math.frexp.nil", "math.frexp.nilnil", "math.frexp.tbl", "math.frexp.bool",
    "math.frexp.str_tbl", "math.frexp.str_bool", "math.frexp.str_str", "math.frexp.str_flt",
    "math.frexp.str_nan", "math.frexp.str_num_flt", "math.frexp.tbl_str", "math.frexp.fn",
    "math.ldexp.nil", "math.ldexp.nilnil", "math.ldexp.tbl", "math.ldexp.bool",
    "math.ldexp.num_tbl", "math.ldexp.str_tbl", "math.ldexp.str_bool", "math.ldexp.str_str",
    "math.ldexp.str_flt", "math.ldexp.str_nan", "math.ldexp.str_num_flt", "math.ldexp.tbl_str",
    "math.ldexp.fn", "math.max.nilnil", "math.max.num_tbl", "math.max.str_tbl",
    "math.max.str_bool", "math.max.str_flt", "math.max.str_nan", "math.max.str_num_flt",
    "math.max.tbl_str", "math.min.nilnil", "math.min.num_tbl", "math.min.str_tbl",
    "math.min.str_bool", "math.min.str_flt", "math.min.str_nan", "math.min.str_num_flt",
    "math.min.tbl_str", "math.modf.nil", "math.modf.nilnil", "math.modf.tbl", "math.modf.bool",
    "math.modf.str_tbl", "math.modf.str_bool", "math.modf.str_str", "math.modf.str_flt",
    "math.modf.str_nan", "math.modf.str_num_flt", "math.modf.tbl_str", "math.modf.fn",
    "math.rad.none", "math.rad.nil", "math.rad.nilnil", "math.rad.tbl", "math.rad.bool",
    "math.rad.str_tbl", "math.rad.str_bool", "math.rad.str_str", "math.rad.str_flt",
    "math.rad.str_nan", "math.rad.str_num_flt", "math.rad.tbl_str", "math.rad.fn",
    "math.sqrt.none", "math.sqrt.nil", "math.sqrt.nilnil", "math.sqrt.tbl", "math.sqrt.bool",
    "math.sqrt.str_tbl", "math.sqrt.str_bool", "math.sqrt.str_str", "math.sqrt.str_flt",
    "math.sqrt.str_nan", "math.sqrt.str_num_flt", "math.sqrt.tbl_str", "math.sqrt.fn",
    "math.tan.none", "math.tan.nil", "math.tan.nilnil", "math.tan.tbl", "math.tan.bool",
    "math.tan.str_tbl", "math.tan.str_bool", "math.tan.str_str", "math.tan.flt",
    "math.tan.hugeflt", "math.tan.str_flt", "math.tan.str_nan", "math.tan.str_num_flt",
    "math.tan.tbl_str", "math.tan.fn", "math.type.none", "math.ult.nil", "math.ult.nilnil",
    "math.ult.tbl", "math.ult.bool", "math.ult.num_tbl", "math.ult.str_tbl", "math.ult.str_bool",
    "math.ult.str_str", "math.ult.flt", "math.ult.hugeflt", "math.ult.str_flt", "math.ult.str_nan",
    "math.ult.str_num_flt", "math.ult.tbl_str", "math.ult.fn", "string.find.str_num_flt",
    "string.gmatch.str_num_flt", "string.gsub.str_str", "string.gsub.str_flt",
    "string.gsub.str_nan", "string.lower.none", "string.lower.nil", "string.lower.nilnil",
    "string.lower.tbl", "string.lower.bool", "string.lower.tbl_str", "string.lower.fn",
    "string.match.str_num_flt", "string.packsize.num_tbl", "string.packsize.str_tbl",
    "string.packsize.str_bool", "string.packsize.str_str", "string.packsize.flt",
    "string.packsize.hugeflt", "string.packsize.str_flt", "string.packsize.str_nan",
    "string.packsize.str_num_flt", "string.reverse.none", "string.reverse.nil",
    "string.reverse.nilnil", "string.reverse.tbl", "string.reverse.bool", "string.reverse.tbl_str",
    "string.reverse.fn", "string.unpack.str_num_flt", "string.upper.none", "string.upper.nil",
    "string.upper.nilnil", "string.upper.tbl", "string.upper.bool", "string.upper.tbl_str",
    "string.upper.fn", "table.concat.str_tbl", "table.concat.str_bool", "table.concat.str_num_flt",
    "table.create.nil", "table.create.nilnil", "table.create.tbl", "table.create.bool",
    "table.create.num_tbl", "table.create.str_tbl", "table.create.str_bool",
    "table.create.str_str", "table.create.flt", "table.create.hugeflt", "table.create.str_flt",
    "table.create.str_nan", "table.create.str_num_flt", "table.create.tbl_str", "table.create.fn",
    "table.move.none", "table.remove.tbl_str", "table.unpack.str_tbl", "table.unpack.str_bool",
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
