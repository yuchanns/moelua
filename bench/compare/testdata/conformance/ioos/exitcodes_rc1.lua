-- ioos/exitcodes_rc1.lua: cases that differ from C Lua 5.5.1 for RC1 (argument error function name: call-site name, method self shift, "bad extra argument", pushglobalfuncname).
-- Split from exitcodes.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- subprocess exit behaviour of the interpreter itself via os.execute (uses the same binary via arg[-1])
local i = -1
while arg[i - 1] do i = i - 1 end
local exe = arg[i]
local function run(code)
  local f = io.open("_exit_child_rc1.lua", "w"); f:write(code); f:close()
  local a, b, c = os.execute(exe .. " _exit_child_rc1.lua > _exit_child_rc1.out 2>&1")
  local g = io.open("_exit_child_rc1.out"); local out = g:read("a"); g:close()
  out = out:gsub(exe:gsub("%p", "%%%0"), "LUA", 1)
  return a, b, c, out
end
T("x.exitstr", run, "os.exit('x')")
T("x.exitflt", run, "os.exit(1.5)")
os.remove("_exit_child_rc1.lua"); os.remove("_exit_child_rc1.out")
