-- ioos/writefile_rc1.lua: cases that differ from C Lua 5.5.1 for RC1 (argument error function name: call-site name, method self shift, "bad extra argument", pushglobalfuncname).
-- Split from writefile.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- io.write and file:write variants, return values
local fn = "_io_write_rc1.tmp"
T("w.bad", function() local f = io.open(fn, "w"); local ok, e = pcall(f.write, f, {}); f:close(); return ok, e end)
T("w.bad2", function() local f = io.open(fn, "w"); local ok, e = pcall(f.write, f, "a", nil); f:close(); return ok, e end)
T("w.modes", function()
  local o = {}
  for _, m in ipairs { "r", "w", "a", "r+", "w+", "a+", "rb", "wb", "ab", "r+b", "w+b", "a+b", "rw", "x", "", "rr", "wx", "b", "r+x", "+", "ww", "rb+" } do
    local ok, f, e = pcall(io.open, fn, m)
    if not ok then o[#o + 1] = m .. ":ERR:" .. f
    elseif f then o[#o + 1] = m .. ":ok"; f:close()
    else o[#o + 1] = m .. ":nil:" .. tostring(e) end
  end
  return table.concat(o, " ; ")
end)
T("w.iowritebad", function() return io.write({}) end)
os.remove(fn)
