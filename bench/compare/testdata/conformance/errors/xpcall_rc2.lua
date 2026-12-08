-- errors/xpcall_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from xpcall.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "xp.17", "xp.18", "xp.19", "xp.20", "xp.25",
  },
}
-- xpcall handler behaviour
T("xp.17", function() return xpcall(function() error("e") end, setmetatable({}, { __call = function(_, m) return "callable:" .. m end })) end)
T("xp.18", function() return xpcall(function() error("e") end, {}) end)
T("xp.19", function() return xpcall(function() error("e") end, nil) end)
T("xp.20", function() return xpcall(function() return "fine" end, nil) end)
T("xp.25", function() return pcall(xpcall) end)
