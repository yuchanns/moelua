-- tables/varinfo_rc25.lua: cases that differ from C Lua 5.5.1 for RC25 (variable info in operator errors).
-- Split from varinfo.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- variable info in "attempt to index" messages for table operations
local up_t
local function locfn() end
T("vi.dynidx", function() local t, k = {}, "a"; return t[k].x end)
T("vi.dynidx_set", function() local t, k = {}, "a"; t[k].x = 1 end)
T("vi.fltkey", function() local t = {}; return t[1.5].c end)
T("vi.concat_tbl", function() local t = {}; return t.x .. "y" end)
T("vi.big_const_idx", function() local t = {}; return t[1000].x end)
T("vi.neg_idx", function() local t = {}; return t[-1].x end)
T("vi.true_idx", function() local t = {}; return t[true].x end)
