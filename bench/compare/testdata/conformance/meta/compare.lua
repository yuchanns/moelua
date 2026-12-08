-- meta/compare.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- __eq / __lt / __le rules
local function mk(v, mt) return setmetatable({v = v}, mt) end
local log = {}
local mt = {
  __eq = function(a, b) log[#log+1] = "eq"; return a.v == b.v end,
  __lt = function(a, b) log[#log+1] = "lt"; return a.v < b.v end,
  __le = function(a, b) log[#log+1] = "le"; return a.v <= b.v end,
}
local a, b, c = mk(1, mt), mk(2, mt), mk(1, mt)
P("cmp.eq", a == c, a == b, a ~= b, a == a)
P("cmp.lt", a < b, b < a, a > b)
P("cmp.le", a <= b, b <= a, a >= c)
P("cmp.log", table.concat(log, ","))
log = {}
P("cmp.eqself", a == a, table.concat(log, ","))
local mt2 = {__eq = function() return "yes" end}
P("cmp.eqtruthy", mk(1, mt2) == mk(2, mt2), mk(1, mt2) ~= mk(2, mt2))
P("cmp.eqnil", mk(1, {__eq = function() return nil end}) == mk(1, {}))
P("cmp.eqdiffmt", mk(1, {__eq = function() return true end}) == mk(1, {__eq = function() return false end}))
P("cmp.eqsecond", mk(1, {}) == mk(1, {__eq = function() return true end}))
P("cmp.eqnum", mk(1, mt2) == 1, 1 == mk(1, mt2))
P("cmp.eqstr", mk(1, mt2) == "1")
P("cmp.equd", io.stdout == io.stdout, io.stdout == io.stderr)
local mt3 = {__lt = function() return 0 end}
P("cmp.lttruthy", mk(1, mt3) < mk(2, mt3), mk(1, mt3) > mk(2, mt3))
P("cmp.ltmulti", mk(1, {__lt = function() return false, true end}) < mk(1, {}))
P("cmp.ltnum", mk(1, {__lt = function(x, y) return type(x) .. type(y) end}) < 1, 1 < mk(1, {__lt = function(x, y) return type(x) == "number" end}))
P("cmp.ltstr", "a" < mk(1, {__lt = function() return true end}))
T("cmp.le_nofallback", function() return mk(1, {__lt = function() return true end}) <= mk(2, {}) end)
T("cmp.le_nofallback2", function() local m = {__lt = function() return true end}; return mk(1, m) <= mk(2, m) end)
T("cmp.lt_none", function() return {} < {} end)
T("cmp.lt_numtbl", function() return 1 < {} end)
T("cmp.lt_tblnum", function() return {} < 1 end)
T("cmp.lt_strnum", function() return "1" < 1 end)
T("cmp.le_strnum", function() return 1 <= "1" end)
T("cmp.gt_strnum", function() return 1 > "1" end)
T("cmp.lt_nil", function() return nil < 1 end)
T("cmp.lt_bool", function() return true < false end)
T("cmp.lt_fn", function() return print < print end)
T("cmp.lt_mixedfn", function() return print < 1 end)
T("cmp.lt_named", function() return setmetatable({}, {__name = "Foo"}) < 1 end)
T("cmp.lt_named2", function() return 1 < setmetatable({}, {__name = "Foo"}) end)
T("cmp.lt_namednum", function() return setmetatable({}, {__name = 42}) < 1 end)
T("cmp.lt_ud", function() return io.stdout < 1 end)
T("cmp.lt_ud2", function() return io.stdout < io.stderr end)
T("cmp.lt_notfn", function() return setmetatable({}, {__lt = 5}) < 1 end)
T("cmp.le_notfn", function() return setmetatable({}, {__le = {}}) <= 1 end)
T("cmp.eq_notfn", function() local m = {__eq = 5}; return setmetatable({}, m) == setmetatable({}, m) end)
T("cmp.eq_err", function() local m = {__eq = function() error("EQ") end}; return setmetatable({}, m) == setmetatable({}, m) end)
T("cmp.local_names", function() local x, y = {}, 1; return x < y end)
T("cmp.glob", function() return undefinedA < undefinedB end)
P("cmp.intflt", 1 == 1.0, 1 < 1.5, 2^53 == 2^53 + 1, math.maxinteger + 0.0 == math.maxinteger, math.maxinteger < math.maxinteger + 0.0)
P("cmp.intflt2", math.mininteger == -2^63, math.mininteger < -2^63, 9007199254740993 < 9007199254740992.0, 9007199254740993 > 9007199254740992.0)
P("cmp.nan", 0/0 == 0/0, 0/0 < 1, 1 < 0/0, 0/0 <= 0/0, 1 >= 0/0)
P("cmp.inf", math.maxinteger < 1/0, math.mininteger > -1/0)
P("cmp.str", "a" < "b", "a" < "aa", "" < "a", "a\0b" < "a\0c", "Z" < "a", "a\0" > "a")
P("cmp.neg0", 0.0 == -0.0, 1/0.0 == 1/-0.0)
