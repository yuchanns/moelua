-- string/pack.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "pk.dbad", "pk.!3", "pk.Xbad", "pk.X0", "pk.Xc", "pk.missing", "pk.nonnum", "pk.ztbl",
    "pk.nil", "up.s1short", "up.znul", "up.c5", "up.pos4", "up.pos5", "up.posbig", "up.posfl",
    "up.short", "up.!short", "up.shugelen", "up.s4big", "ps.11", "ps.16", "ps.17", "ps.21",
    "ps.22",
  },
}
local function hex(s) return (s:gsub(".", function(c) return string.format("%02x", c:byte()) end)) end
local function PK(id, ...) local args = table.pack(...); T(id, function() return hex(string.pack(table.unpack(args, 1, args.n))) end) end
PK("pk.b", "b", 127) PK("pk.b-", "b", -128) PK("pk.bov", "b", 128) PK("pk.bov2", "b", -129)
PK("pk.B", "B", 255) PK("pk.Bov", "B", 256) PK("pk.Bneg", "B", -1)
PK("pk.h", "h", 32767) PK("pk.hov", "h", 32768) PK("pk.H", "H", 65535) PK("pk.Hov", "H", 65536)
PK("pk.i", "i", -1) PK("pk.I", "I", 4294967295) PK("pk.Iov", "I", 4294967296)
PK("pk.l", "l", math.mininteger) PK("pk.L", "L", -1) PK("pk.j", "j", math.maxinteger) PK("pk.J", "J", -1)
PK("pk.T", "T", 123) PK("pk.i1", "i1", 127) PK("pk.i1ov", "i1", 128) PK("pk.i3", "i3", -8388608) PK("pk.i3ov", "i3", 8388608)
PK("pk.I3", "I3", 16777215) PK("pk.I3ov", "I3", 16777216) PK("pk.i16", "i16", -2) PK("pk.I16", "I16", 5) PK("pk.i9", "i9", math.mininteger)
PK("pk.i17", "i17", 1) PK("pk.i0", "i0", 1) PK("pk.I0", "I0", 1) PK("pk.i99", "i99", 1)
PK("pk.f", "f", 1.5) PK("pk.d", "d", -0.0) PK("pk.n", "n", 1/0) PK("pk.fbig", "f", 1e300) PK("pk.fint", "f", 3) PK("pk.dstr", "d", "2.5") PK("pk.dbad", "d", "x")
PK("pk.s", "s", "abc") PK("pk.s1", "s1", "abc") PK("pk.s2", "s2", "abc") PK("pk.s1big", "s1", string.rep("x", 256)) PK("pk.s1255", "s1", string.rep("x", 255)) PK("pk.s0", "s0", "a") PK("pk.s3", "s3", "")
PK("pk.z", "z", "abc") PK("pk.znul", "z", "a\0b") PK("pk.c3", "c3", "ab") PK("pk.c2", "c2", "abc") PK("pk.c0", "c0", "") PK("pk.c", "c", "a") PK("pk.c0x", "c0", "a")
PK("pk.lt", "<i4", 1) PK("pk.gt", ">i4", 1) PK("pk.eq", "=i4", 1) PK("pk.mix", "<i2>i2=i2", 1, 2, 3)
PK("pk.x", "bxb", 1, 2) PK("pk.Xi4", "bXi4i4", 1, 2) PK("pk.!", "!b i4", 1, 2) PK("pk.!2", "!2 b i8", 1, 2) PK("pk.!8", "!8 b d", 1, 2) PK("pk.!1", "!1 b i8", 1, 2)
PK("pk.!3", "!3 b i4", 1, 2) PK("pk.!16", "!16 b i16", 1, 2) PK("pk.!17", "!17 b", 1) PK("pk.Xbad", "bXz", 1) PK("pk.X0", "bX", 1) PK("pk.Xc", "bXc3", 1)
PK("pk.!Xi16", "!b Xi16", 1) PK("pk.!4Xi8", "!4 b Xi8 b", 1, 2) PK("pk.Xs", "b Xs", 1)
PK("pk.sp", " b  b ", 1, 2) PK("pk.bad", "y", 1) PK("pk.bad2", "i4q", 1) PK("pk.missing", "i4i4", 1) PK("pk.nonnum", "i4", "x") PK("pk.fl", "i4", 1.5) PK("pk.flint", "i4", 2.0)
PK("pk.str", "i4", "10") PK("pk.ztbl", "z", {}) PK("pk.snum", "s", 12) PK("pk.znum", "z", 1.5)
PK("pk.j_neg", ">j", -2) PK("pk.extra", "b", 1, 2, 3) PK("pk.empty", "") PK("pk.nil", "b", nil)
local function UP(id, ...) local args = table.pack(...); T(id, function() return string.unpack(table.unpack(args, 1, args.n)) end) end
UP("up.b", "b", "\255") UP("up.B", "B", "\255") UP("up.h", "<h", "\1\128") UP("up.H", ">H", "\1\128") UP("up.i3", "<i3", "\255\255\255") UP("up.I3", "<I3", "\255\255\255")
UP("up.i9", "<i9", "\255\255\255\255\255\255\255\255\255") UP("up.i9ov", "<i9", "\0\0\0\0\0\0\0\0\1") UP("up.I9", "<I9", "\1\0\0\0\0\0\0\0\0") UP("up.i9neg", "<i9", "\0\0\0\0\0\0\0\128\255") UP("up.i9bad", "<i9", "\0\0\0\0\0\0\0\128\0")
UP("up.i16", "<i16", string.rep("\255", 16)) UP("up.I16ov", "<I16", string.rep("\255", 16)) UP("up.j", "<j", "\0\0\0\0\0\0\0\128")
UP("up.f", "<f", "\0\0\192\63") UP("up.d", "<d", "\0\0\0\0\0\0\248\127") UP("up.n", ">n", "\127\240\0\0\0\0\0\0")
UP("up.s1", "s1", "\3abc") UP("up.s1short", "s1", "\5abc") UP("up.s", "s", string.pack("s", "hi")) UP("up.z", "z", "ab\0cd") UP("up.znul", "z", "abc") UP("up.c2", "c2", "abc") UP("up.c5", "c5", "abc") UP("up.c0", "c0", "abc")
UP("up.pos", "b", "\1\2\3", 2) UP("up.pos0", "b", "\1\2\3", 0) UP("up.posneg", "b", "\1\2\3", -1) UP("up.posneg4", "b", "\1\2\3", -4) UP("up.pos4", "b", "\1\2\3", 4) UP("up.pos5", "b", "\1\2\3", 5) UP("up.pos3", "", "\1\2\3", 4)
UP("up.posbig", "b", "\1", math.maxinteger) UP("up.posmin", "b", "\1", math.mininteger) UP("up.posfl", "b", "\1\2", 1.5)
UP("up.short", "i4", "\1\2") UP("up.multi", "<i2 i2 z", "\1\0\2\0hi\0") UP("up.x", "bxb", "\1\2\3") UP("up.!", "!4 b i4", "\1\0\0\0\2\0\0\0") UP("up.!short", "!4 b i4", "\1\0\0") UP("up.empty", "", "") UP("up.none", "i4") UP("up.num", "B", 5)
UP("up.s9", "<s9", "\1\0\0\0\0\0\0\0\0x") UP("up.s16", "<s16", string.rep("\0", 16)) UP("up.shuge", "<j", string.pack("<j", -1)) UP("up.shugelen", "<s8", string.pack("<j", -1) .. "x") UP("up.s4big", "<s4", "\255\255\255\127x")
UP("up.many", string.rep("b", 300), string.rep("\1", 300))
local function PS(id, f) T(id, function() return string.packsize(f) end) end
PS("ps.1", "i4") PS("ps.2", "!8 b d") PS("ps.3", "bhilj") PS("ps.4", "!bhilj") PS("ps.5", "c10") PS("ps.6", "s") PS("ps.7", "z") PS("ps.8", "bXi8") PS("ps.9", "") PS("ps.10", "x")
PS("ps.11", "c" .. math.maxinteger) PS("ps.12", "c2147483647") PS("ps.13", "c2147483648") PS("ps.14", "c1000000000c1000000000c1000000000") PS("ps.15", "c4611686018427387904c4611686018427387904") PS("ps.16", "i17") PS("ps.17", "y") PS("ps.18", "!i3") PS("ps.19", "T") PS("ps.20", "!16bn")
PS("ps.21", "c9223372036854775807b") PS("ps.22", "c9223372036854775808") PS("ps.23", "<!4 i3 Xi4")
T("pk.rt", function() local p = string.pack("<i4 d s1 z", -7, 2.5, "ab", "cd"); return #p, string.unpack("<i4 d s1 z", p) end)
T("pk.rt2", function() local p = string.pack(">I3 h", 70000, -2); return string.unpack(">I3 h", p) end)
