-- loadpkg/require_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from require.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- require / package.searchers / package.path / searchpath / loaded / preload
package.path = "./?.lua;./sub/?/init.lua"
package.cpath = "./?.so"
local function wr(n, s) local f = assert(io.open(n, "w")); f:write(s); f:close() end
wr("modok_rc3.lua", "local name, extra = ...; return { name = name, extra = extra }")
wr("modnil_rc3.lua", "x_modnil = (x_modnil or 0) + 1")
wr("modfalse_rc3.lua", "return false")
wr("moderr_rc3.lua", "error('module failed')")
wr("moderrtbl_rc3.lua", "error({code = 1})")
wr("modsyntax_rc3.lua", "return = 1")
wr("modmulti_rc3.lua", "return 1, 2, 3")
wr("modself_rc3.lua", "return package.loaded['modself_rc3']")
wr("modreq_rc3.lua", "return require('modok_rc3')")
wr("modloop_rc3.lua", "return require('modloop_rc3')")
wr("dot_mod_rc3.lua", "return 'dot'")
os.execute = nil
T("r.syntax", function() return require("modsyntax_rc3") end)
for _, n in ipairs { "modok_rc3", "modnil_rc3", "modfalse_rc3", "moderr_rc3", "moderrtbl_rc3", "modsyntax_rc3", "modmulti_rc3", "modself_rc3", "modreq_rc3", "modloop_rc3", "dot_mod_rc3" } do os.remove(n .. ".lua") end
