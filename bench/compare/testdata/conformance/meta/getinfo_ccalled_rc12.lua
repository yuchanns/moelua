-- meta/getinfo_ccalled_rc12.lua: cases that differ from C Lua 5.5.1 for RC12 (C frames for natives that call Lua, (C temporary), transfer info).
-- Split from getinfo_ccalled.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "gc.pairs_mm", "gc.pairs_mm_field", "gc.ipairs_index", "gc.insert_len",
  },
}
-- debug.getinfo(1,"n") inside functions called from C library functions
local function nm() local i = debug.getinfo(2, "n"); return tostring(i.name) .. "/" .. tostring(i.namewhat) end
local function who() return nm() end
T("gc.pairs_mm", function() local r; pairs(setmetatable({}, {__pairs = function() r = who(); return next, {} end})); return r end)
T("gc.pairs_mm_field", function() local r; local p = pairs; p(setmetatable({}, {__pairs = function() r = who(); return next, {} end})); return r end)
T("gc.ipairs_index", function() local r; for _ in ipairs(setmetatable({}, {__index = function() r = who() end})) do end; return r end)
T("gc.insert_len", function() local r; table.insert(setmetatable({}, {__len = function() r = who(); return 0 end, __newindex = function() end}), 1); return r end)
