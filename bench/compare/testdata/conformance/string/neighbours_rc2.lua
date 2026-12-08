-- string/neighbours_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from neighbours.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "nb.fmt_d.1", "nb.fmt_f.1", "nb.fmt_c.1", "nb.fmt_x.1", "nb.find_init.1", "nb.gmatch_init.1",
    "nb.gsub_n.1", "nb.pack_i.1", "nb.pack_d.1", "nb.unpack_pos.1", "nb.math_abs.1",
    "nb.math_fmod.1", "nb.tbl_concat_i.1", "nb.select.1", "nb.fmt_d.2", "nb.fmt_f.2", "nb.fmt_c.2",
    "nb.fmt_x.2", "nb.find_init.2", "nb.gmatch_init.2", "nb.gsub_n.2", "nb.pack_i.2",
    "nb.pack_d.2", "nb.unpack_pos.2", "nb.math_abs.2", "nb.math_fmod.2", "nb.tbl_concat_i.2",
    "nb.select.2", "nb.fmt_d.3", "nb.fmt_f.3", "nb.fmt_c.3", "nb.fmt_x.3", "nb.find_init.3",
    "nb.gmatch_init.3", "nb.gsub_n.3", "nb.pack_i.3", "nb.pack_d.3", "nb.unpack_pos.3",
    "nb.math_abs.3", "nb.math_fmod.3", "nb.tbl_concat_i.3", "nb.select.3", "nb.fmt_d.4",
    "nb.fmt_f.4", "nb.fmt_c.4", "nb.fmt_x.4", "nb.find_init.4", "nb.gmatch_init.4", "nb.gsub_n.4",
    "nb.pack_i.4", "nb.pack_d.4", "nb.unpack_pos.4", "nb.math_abs.4", "nb.math_fmod.4",
    "nb.tbl_concat_i.4", "nb.select.4", "nb.fmt_d.5", "nb.fmt_f.5", "nb.fmt_c.5", "nb.fmt_x.5",
    "nb.find_init.5", "nb.gmatch_init.5", "nb.gsub_n.5", "nb.pack_i.5", "nb.pack_d.5",
    "nb.unpack_pos.5", "nb.math_abs.5", "nb.math_fmod.5", "nb.tbl_concat_i.5", "nb.select.5",
    "nb.fmt_d.6", "nb.fmt_f.6", "nb.fmt_c.6", "nb.fmt_x.6", "nb.find_init.6", "nb.gmatch_init.6",
    "nb.gsub_n.6", "nb.pack_i.6", "nb.pack_d.6", "nb.unpack_pos.6", "nb.math_abs.6",
    "nb.math_fmod.6", "nb.tbl_concat_i.6", "nb.select.6", "nb.fmt_d.7", "nb.fmt_f.7", "nb.fmt_c.7",
    "nb.fmt_x.7", "nb.find_init.7", "nb.gmatch_init.7", "nb.gsub_n.7", "nb.pack_i.7",
    "nb.pack_d.7", "nb.unpack_pos.7", "nb.math_abs.7", "nb.math_fmod.7", "nb.tbl_concat_i.7",
    "nb.select.7", "nb.fmt_d.8", "nb.fmt_f.8", "nb.fmt_c.8", "nb.fmt_x.8", "nb.find_init.8",
    "nb.gmatch_init.8", "nb.gsub_n.8", "nb.pack_i.8", "nb.pack_d.8", "nb.unpack_pos.8",
    "nb.math_abs.8", "nb.math_fmod.8", "nb.tbl_concat_i.8", "nb.select.8", "nb.s_rev.1",
    "nb.s_upper.1", "nb.s_pack_z.1", "nb.s_pack_s.1", "nb.s_concat_sep.1", "nb.s_rev.2",
    "nb.s_upper.2", "nb.s_pack_z.2", "nb.s_pack_s.2", "nb.s_concat_sep.2", "nb.s_rev.3",
    "nb.s_upper.3", "nb.s_pack_z.3", "nb.s_pack_s.3", "nb.s_concat_sep.3", "nb.s_rev.4",
    "nb.s_upper.4", "nb.s_pack_z.4", "nb.s_pack_s.4", "nb.noval_rev", "nb.noval_upper",
    "nb.noval_gsub3", "nb.noval_pack", "nb.noval_pack2", "nb.noval_packz", "nb.noval_packd",
    "nb.noval_packs", "nb.nil_pack", "nb.fl_find.1", "nb.fl_gmatch.1", "nb.fl_gsubn.1",
    "nb.fl_unpackpos.1", "nb.fl_utf8off.1", "nb.fl_select.1", "nb.fl_find.2", "nb.fl_gmatch.2",
    "nb.fl_gsubn.2", "nb.fl_unpackpos.2", "nb.fl_utf8off.2", "nb.fl_select.2", "nb.fl_find.3",
    "nb.fl_gmatch.3", "nb.fl_gsubn.3", "nb.fl_unpackpos.3", "nb.fl_utf8off.3", "nb.fl_select.3",
    "nb.fl_find.5", "nb.fl_gmatch.5", "nb.fl_gsubn.5", "nb.fl_unpackpos.5", "nb.fl_utf8off.5",
    "nb.fl_select.5", "nb.fl_find.6", "nb.fl_gmatch.6", "nb.fl_gsubn.6", "nb.fl_unpackpos.6",
    "nb.fl_utf8off.6", "nb.fl_select.6", "nb.fl_find.7", "nb.fl_gmatch.7", "nb.fl_gsubn.7",
    "nb.fl_unpackpos.7", "nb.fl_utf8off.7", "nb.fl_select.7", "nb.fl_find.9", "nb.fl_gmatch.9",
    "nb.fl_gsubn.9", "nb.fl_unpackpos.9", "nb.fl_utf8off.9", "nb.fl_select.9",
    "nb.fl_unpackpos.11", "nb.fl_unpackpos.12", "nb.cpos.rawlen",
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
T("nb.noval_rev", function() return string.reverse() end)
T("nb.noval_upper", function() return string.upper() end)
T("nb.noval_gsub3", function() return string.gsub("a", "a") end)
T("nb.noval_pack", function() return string.pack("i4") end)
T("nb.noval_pack2", function() return string.pack("i4 i4", 1) end)
T("nb.noval_packz", function() return string.pack("z") end)
T("nb.noval_packd", function() return string.pack("d") end)
T("nb.noval_packs", function() return string.pack("b s", 1) end)
T("nb.nil_pack", function() return string.pack("i4 i4", 1, nil) end)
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
-- errors raised inside C functions: position prefix
T("nb.cpos.rawlen", function() return rawlen(1) end)
