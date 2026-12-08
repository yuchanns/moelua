-- gc/extstr_rc17.lua: cases that differ from C Lua 5.5.1 for RC17 (collectgarbage("count") of large library-built strings).
-- Split from extstr.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- luaL_Buffer results larger than the stack buffer become external strings in 5.5 (lauxlib.c luaL_pushresult)
-- which are not accounted in collectgarbage("count"); only the relation "delta > 9MB" is printed
local big = string.rep("q", 10 * 1024 * 1024)
local function delta(id, f)
  T(id, function()
    collectgarbage(); collectgarbage(); local a = collectgarbage("count")
    local r = f(); local b = collectgarbage("count")
    return #r, (b - a) > 9000
  end)
end
delta("ex.rep", function() return string.rep("x", 10 * 1024 * 1024) end)
delta("ex.rep.sep", function() return string.rep("x", 5 * 1024 * 1024, "y") end)
delta("ex.tconcat", function() return table.concat({ big, "x" }) end)
delta("ex.upper", function() return big:upper() end)
delta("ex.lower", function() return big:lower() end)
delta("ex.reverse", function() return big:reverse() end)
delta("ex.gsub", function() return (big:gsub("q", "r")) end)
delta("ex.format", function() return string.format("%s!", big) end)
delta("ex.pack", function() return string.pack("z", big) end)
delta("ex.packs", function() return string.pack("s4", big) end)
delta("ex.ioread", function()
  local f = io.open("gc_ext_rc17.tmp", "w"); f:write(big); f:close()
  f = io.open("gc_ext_rc17.tmp"); local s = f:read("a"); f:close(); os.remove("gc_ext_rc17.tmp"); return s
end)
delta("ex.ioreadn", function()
  local f = io.open("gc_ext2_rc17.tmp", "w"); f:write(big); f:close()
  f = io.open("gc_ext2_rc17.tmp"); local s = f:read(#big); f:close(); os.remove("gc_ext2_rc17.tmp"); return s
end)
