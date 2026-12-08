-- gc/strings_rc17.lua: cases that differ from C Lua 5.5.1 for RC17 (collectgarbage("count") of large library-built strings).
-- Split from strings.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- string memory observable through count relations only
T("st.big.free", function()
  collectgarbage(); local a = collectgarbage("count")
  local s = string.rep("x", 10 * 1024 * 1024); local b = collectgarbage("count")
  s = nil; collectgarbage(); local c = collectgarbage("count")
  return b - a > 9000, c - a < 1000
end)
T("st.count.kb", function()
  collectgarbage(); local a = collectgarbage("count")
  local s = string.rep("z", 1024 * 1024); local b = collectgarbage("count")
  return math.floor((b - a) / 1024 + 0.5)
end)
