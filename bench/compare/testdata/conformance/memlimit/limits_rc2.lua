-- memlimit/limits_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from limits.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- allocation limits: huge sizes that C Lua rejects (or handles) quickly, each kept
-- under ~200 MB and a fraction of a second in C Lua











T("pk.pos", function() return string.unpack("c1", "abc", math.maxinteger) end)



T("pk.ps19", function() return string.packsize("c9999999999999999999") end)

T("pk.ps20", function() return string.packsize("c99999999999999999999") end)


T("pk.upc", function() return string.unpack("c4611686018427387904", "abc") end)

T("pk.upc19", function() return string.unpack("c9999999999999999999", "abc") end)

T("pk.upcpos", function() return string.unpack("c4611686018427387904", "abc", 2) end)

T("pk.ups", function() return string.unpack("<j", "abc") end)

T("pk.ups8", function() return string.unpack("<s8", string.pack("<j", math.maxinteger) .. "x") end)

T("pk.xpad", function() return #string.pack("!8 Xc4611686018427387904", "") end)

T("pk.xs", function() return string.packsize("c9223372036854775807c9223372036854775807") end)
































T("ti.sort31", function() local t = setmetatable({}, {__len = function() return 2^31 end}); table.sort(t) end)

T("ti.sort31m", function() local t = setmetatable({}, {__len = function() return 2^31 - 1 end}); table.sort(t) end)

T("ti.sort40", function() local t = setmetatable({}, {__len = function() return 2^40 end}); table.sort(t) end)

T("ti.sortmax", function() local t = setmetatable({}, {__len = function() return math.maxinteger end}); table.sort(t) end)
