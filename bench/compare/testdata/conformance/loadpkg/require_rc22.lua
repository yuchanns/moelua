-- loadpkg/require_rc22.lua: cases that differ from C Lua 5.5.1 for RC22 (package library defaults and registry layout).
-- Split from require.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- require / package.searchers / package.path / searchpath / loaded / preload
package.path = "./?.lua;./sub/?/init.lua"
package.cpath = "./?.so"
local function wr(n, s) local f = assert(io.open(n, "w")); f:write(s); f:close() end
wr("modok_rc22.lua", "local name, extra = ...; return { name = name, extra = extra }")
wr("modnil_rc22.lua", "x_modnil = (x_modnil or 0) + 1")
wr("modfalse_rc22.lua", "return false")
wr("moderr_rc22.lua", "error('module failed')")
wr("moderrtbl_rc22.lua", "error({code = 1})")
wr("modsyntax_rc22.lua", "return = 1")
wr("modmulti_rc22.lua", "return 1, 2, 3")
wr("modself_rc22.lua", "return package.loaded['modself_rc22']")
wr("modreq_rc22.lua", "return require('modok_rc22')")
wr("modloop_rc22.lua", "return require('modloop_rc22')")
wr("dot_mod_rc22.lua", "return 'dot'")
os.execute = nil
T("r.loadlib", function() local a, b, c = package.loadlib("./nolib.so", "f"); return a, type(b), c end)
T("r.loadlib.star", function() local a, b, c = package.loadlib("./nolib.so", "*"); return a, type(b), c end)
for _, n in ipairs { "modok_rc22", "modnil_rc22", "modfalse_rc22", "moderr_rc22", "moderrtbl_rc22", "modsyntax_rc22", "modmulti_rc22", "modself_rc22", "modreq_rc22", "modloop_rc22", "dot_mod_rc22" } do os.remove(n .. ".lua") end
