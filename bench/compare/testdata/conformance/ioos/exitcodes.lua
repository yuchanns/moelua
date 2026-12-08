-- ioos/exitcodes.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){}
-- subprocess exit behaviour of the interpreter itself via os.execute (uses the same binary via arg[-1])
local i = -1
while arg[i - 1] do i = i - 1 end
local exe = arg[i]
local function run(code)
  local f = io.open("_exit_child.lua", "w"); f:write(code); f:close()
  local a, b, c = os.execute(exe .. " _exit_child.lua > _exit_child.out 2>&1")
  local g = io.open("_exit_child.out"); local out = g:read("a"); g:close()
  out = out:gsub(exe:gsub("%p", "%%%0"), "LUA", 1)
  return a, b, c, out
end
T("x.exit0", run, "os.exit(0)")
T("x.exittrue", run, "os.exit(true)")
T("x.exitfalse", run, "os.exit(false)")
T("x.exit3", run, "os.exit(3)")
T("x.exit256", run, "os.exit(256)")
T("x.exitneg", run, "os.exit(-1)")
T("x.exitclose", run, "local x <close> = setmetatable({}, {__close=function() print('closed') end}); os.exit(0, true)")
T("x.exitnoclose", run, "local x <close> = setmetatable({}, {__close=function() print('closed') end}); os.exit(0)")
T("x.exitbuffered", run, "io.write('buffered'); os.exit(0)")
T("x.error", run, "error('boom')")
T("x.errortbl", run, "error({})")
T("x.errortostr", run, "error(setmetatable({}, {__tostring=function() return 'TS' end}))")
T("x.errornil", run, "error(nil)")
T("x.errornum", run, "error(42)")
T("x.syntax", run, "x = = 1")
T("x.gcexit", run, "setmetatable({}, {__gc=function() print('gc at exit') end})")
T("x.gcexit2", run, "local t = setmetatable({}, {__gc=function() print('gc at exit') end}); os.exit(0, true)")
T("x.gcexit3", run, "local t = setmetatable({}, {__gc=function() print('gc at exit') end}); os.exit(0)")
os.remove("_exit_child.lua"); os.remove("_exit_child.out")
