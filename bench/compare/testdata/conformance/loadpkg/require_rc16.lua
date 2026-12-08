-- loadpkg/require_rc16.lua: cases that differ from C Lua 5.5.1 for RC16 (parser C stack overflow raised as a syntax error).
-- Split from require.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- require / package.searchers / package.path / searchpath / loaded / preload
package.path = "./?.lua;./sub/?/init.lua"
package.cpath = "./?.so"
local function wr(n, s) local f = assert(io.open(n, "w")); f:write(s); f:close() end
wr("modok_rc16.lua", "local name, extra = ...; return { name = name, extra = extra }")
wr("modnil_rc16.lua", "x_modnil = (x_modnil or 0) + 1")
wr("modfalse_rc16.lua", "return false")
wr("moderr_rc16.lua", "error('module failed')")
wr("moderrtbl_rc16.lua", "error({code = 1})")
wr("modsyntax_rc16.lua", "return = 1")
wr("modmulti_rc16.lua", "return 1, 2, 3")
wr("modself_rc16.lua", "return package.loaded['modself_rc16']")
wr("modreq_rc16.lua", "return require('modok_rc16')")
wr("modloop_rc16.lua", "return require('modloop_rc16')")
wr("dot_mod_rc16.lua", "return 'dot'")
os.execute = nil
T("r.loop", function() return require("modloop_rc16") end)
for _, n in ipairs { "modok_rc16", "modnil_rc16", "modfalse_rc16", "moderr_rc16", "moderrtbl_rc16", "modsyntax_rc16", "modmulti_rc16", "modself_rc16", "modreq_rc16", "modloop_rc16", "dot_mod_rc16" } do os.remove(n .. ".lua") end
