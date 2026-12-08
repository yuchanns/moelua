-- string/neighbours_rc14.lua: cases that differ from C Lua 5.5.1 for RC14 (string.format/pack details).
-- Split from neighbours.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "nb.sarith.idiv.9", "nb.sarith.mod.9", "nb.sarith.unm.1", "nb.sarith.unm.3", "nb.sarith.unm.6",
    "nb.sarith.unm.8", "nb.sarith.loc", "nb.sarith.direct3", "nb.sarith.direct5",
    "nb.cpos.sarith1", "nb.cpos.sarith2", "nb.cpos.sarith4",
  },
}
-- neighbours of observed diffs: typeerror "got X" suffix, float init, string arith mm, getnum
local nonnum = { "x", "", " ", "1x", "0x", {}, true, print }
for i, v in ipairs(nonnum) do
  T("nb.fmt_d." .. i, function() return string.format("%d", v) end)
  T("nb.fmt_f." .. i, function() return string.format("%f", v) end)
  T("nb.fmt_c." .. i, function() return string.format("%c", v) end)
  T("nb.fmt_x." .. i, function() return string.format("%x", v) end)
  T("nb.rep_n." .. i, function() return string.rep("a", v) end)
  T("nb.sub_i." .. i, function() return string.sub("abc", v) end)
  T("nb.byte_i." .. i, function() return string.byte("abc", v) end)
  T("nb.char." .. i, function() return string.char(v) end)
  T("nb.find_init." .. i, function() return string.find("abc", "b", v) end)
  T("nb.gmatch_init." .. i, function() return string.gmatch("abc", "b", v) end)
  T("nb.gsub_n." .. i, function() return string.gsub("abc", "b", "x", v) end)
  T("nb.pack_i." .. i, function() return string.pack("i4", v) end)
  T("nb.pack_d." .. i, function() return string.pack("d", v) end)
  T("nb.unpack_pos." .. i, function() return string.unpack("b", "abc", v) end)
  T("nb.math_floor." .. i, function() return math.floor(v) end)
  T("nb.math_abs." .. i, function() return math.abs(v) end)
  T("nb.math_max." .. i, function() return math.max(1, v) end)
  T("nb.math_fmod." .. i, function() return math.fmod(1, v) end)
  T("nb.math_tointeger." .. i, function() return math.tointeger(v) end)
  T("nb.utf8_char." .. i, function() return utf8.char(v) end)
  T("nb.tbl_concat_i." .. i, function() return table.concat({}, "", v) end)
  T("nb.tbl_insert." .. i, function() return table.insert({}, v, 1) end)
  T("nb.select." .. i, function() return select(v) end)
end
local nonstr = { {}, true, print, nil }
for i = 1, 4 do
  local v = nonstr[i]
  T("nb.s_rev." .. i, function() return string.reverse(v) end)
  T("nb.s_upper." .. i, function() return string.upper(v) end)
  T("nb.s_len." .. i, function() return string.len(v) end)
  T("nb.s_find." .. i, function() return string.find(v, "x") end)
  T("nb.s_findp." .. i, function() return string.find("x", v) end)
  T("nb.s_fmt_s." .. i, function() return (string.format("%5s", v):gsub("0x%x+", "ADDR")) end)
  T("nb.s_pack_z." .. i, function() return string.pack("z", v) end)
  T("nb.s_pack_s." .. i, function() return string.pack("s", v) end)
  T("nb.s_unpack." .. i, function() return string.unpack("b", v) end)
  T("nb.s_rep_sep." .. i, function() return string.rep("a", 2, v) end)
  T("nb.s_concat_sep." .. i, function() return table.concat({}, v) end)
  T("nb.s_tostring_arg." .. i, function() return tostring() end)
end
-- float to integer argument conversion
local fl = { 1.5, -0.5, 2^63, -2^63, 1/0, 0/0, 1e100, 3.0, "1.5", "3.0", "0x10", "1e2" }
for i, v in ipairs(fl) do
  T("nb.fl_find." .. i, function() return string.find("abcdef", "", v) end)
  T("nb.fl_gmatch." .. i, function() local it = string.gmatch("abcdef", "()", v); return it() end)
  T("nb.fl_sub." .. i, function() return string.sub("abcdef", v) end)
  T("nb.fl_byte." .. i, function() return string.byte("abcdef", v) end)
  T("nb.fl_rep." .. i, function() return string.rep("a", v) end)
  T("nb.fl_char." .. i, function() return string.char(v) end)
  T("nb.fl_gsubn." .. i, function() return string.gsub("aaa", "a", "b", v) end)
  T("nb.fl_unpackpos." .. i, function() return string.unpack("b", "abcdef", v) end)
  T("nb.fl_fmtd." .. i, function() return string.format("%d", v) end)
  T("nb.fl_fmtc." .. i, function() return string.format("%c", v) end)
  T("nb.fl_packi." .. i, function() return string.pack("j", v) end)
  T("nb.fl_utf8off." .. i, function() return utf8.offset("abcdef", v) end)
  T("nb.fl_tinsert." .. i, function() return table.insert({}, v, 1) end)
  T("nb.fl_select." .. i, function() return select(v, 1, 2, 3) end)
end
-- string arithmetic metamethods (lstrlib trymt)
local ops = {
  add = function(a, b) return a + b end, sub = function(a, b) return a - b end, mul = function(a, b) return a * b end,
  div = function(a, b) return a / b end, mod = function(a, b) return a % b end, pow = function(a, b) return a ^ b end,
  idiv = function(a, b) return a // b end, unm = function(a) return -a end, band = function(a, b) return a & b end,
  bor = function(a, b) return a | b end, bxor = function(a, b) return a ~ b end, shl = function(a, b) return a << b end,
  shr = function(a, b) return a >> b end, bnot = function(a) return ~a end,
}
local names = {} for k in pairs(ops) do names[#names + 1] = k end table.sort(names)
local operands = { { "x", 1 }, { 1, "x" }, { "x", "y" }, { "1", "2" }, { "1.5", 2 }, { "x", {} }, { {}, "x" }, { "x", true }, { "10", "0" }, { "0x10", "1" }, { " 5 ", "2" }, { "5", "1e1" } }
for _, n in ipairs(names) do
  for i, o in ipairs(operands) do
    T("nb.sarith." .. n .. "." .. i, function() return ops[n](o[1], o[2]) end)
  end
end
T("nb.sarith.loc", function() local s = "abc"; return -s end)
T("nb.sarith.direct3", function() return getmetatable("").__unm("x", "x") end)
T("nb.sarith.direct5", function() return getmetatable("").__add(1) end)
-- errors raised inside C functions: position prefix
T("nb.cpos.sarith1", function() return getmetatable("").__add(1) end)
T("nb.cpos.sarith2", function() return getmetatable("").__add("1") end)
T("nb.cpos.sarith4", function() return getmetatable("").__add() end)
