-- argerr/calls_multi.lua: cases that differ from C Lua 5.5.1 for MULTI (multiple interacting Lua 5.5 conformance root causes).
-- Split from calls.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- call styles: global, field, method, local alias, pcall direct, xpcall, __call, metamethod
T("c.__tostring", function() return tostring(setmetatable({}, {__tostring = string.rep})) end)
T("c.__pairs", function() return pairs(setmetatable({}, {__pairs = string.rep})) end)
T("c.gsubrepl", function() return ("abc"):gsub("%w", string.rep) end)
T("c.gsubrepl2", function() return ("abc"):gsub("%w", math.floor) end)
T("c.ipairsmeta", function() for k in ipairs(setmetatable({}, {__index = string.rep})) do end end)
T("c.namedtable11", function() local mt = {__name = "Obj"}; local o = setmetatable({}, mt); return o .. "" end)
