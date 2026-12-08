-- ioos/crash_setvbuf.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "vb.1073741824", "vb.17179869184", "vb.1099511627776", "vb.4611686018427387904",
    "vb.9223372036854775807",
  },
}
-- setvbuf with huge buffer sizes (C: setvbuf fails/ignores; MoeLua may preallocate)
local fn = "_io_vbuf.tmp"
for _, sz in ipairs { 2^20, 2^30, 2^34, 2^40, 2^62, math.maxinteger } do
  T("vb." .. string.format("%d", sz), function() local f = io.open(fn, "w"); local a, b, c = f:setvbuf("full", sz); f:write("x"); f:close(); return a, b, c end)
end
os.remove(fn)
