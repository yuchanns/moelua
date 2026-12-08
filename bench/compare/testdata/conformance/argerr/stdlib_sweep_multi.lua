-- argerr/stdlib_sweep_multi.lua: cases that differ from C Lua 5.5.1 for MULTI (multiple interacting Lua 5.5 conformance root causes).
-- Split from stdlib_sweep.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "debug.setlocal.none", "debug.setlocal.nil", "debug.setlocal.nilnil", "debug.setlocal.tbl",
    "debug.setlocal.bool", "debug.setlocal.num_tbl", "debug.setlocal.str_tbl",
    "debug.setlocal.str_bool", "debug.setlocal.str_str", "debug.setlocal.flt",
    "debug.setlocal.hugeflt", "debug.setlocal.str_flt", "debug.setlocal.str_nan",
    "debug.setlocal.str_num_flt", "debug.setlocal.tbl_str", "debug.setlocal.fn",
    "debug.upvalueid.none", "debug.upvalueid.nil", "debug.upvalueid.tbl", "debug.upvalueid.bool",
    "debug.upvalueid.flt", "debug.upvalueid.hugeflt", "debug.upvalueid.fn",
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
