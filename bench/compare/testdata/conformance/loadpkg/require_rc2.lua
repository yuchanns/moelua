-- loadpkg/require_rc2.lua: cases that differ from C Lua 5.5.1 for RC2 (luaL_check*/typeerror message text and check order).
-- Split from require.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){}
-- require / package.searchers / package.path / searchpath / loaded / preload
package.path = "./?.lua;./sub/?/init.lua"
package.cpath = "./?.so"
local function wr(n, s) local f = assert(io.open(n, "w")); f:write(s); f:close() end
wr("modok_rc2.lua", "local name, extra = ...; return { name = name, extra = extra }")
wr("modnil_rc2.lua", "x_modnil = (x_modnil or 0) + 1")
wr("modfalse_rc2.lua", "return false")
wr("moderr_rc2.lua", "error('module failed')")
wr("moderrtbl_rc2.lua", "error({code = 1})")
wr("modsyntax_rc2.lua", "return = 1")
wr("modmulti_rc2.lua", "return 1, 2, 3")
wr("modself_rc2.lua", "return package.loaded['modself_rc2']")
wr("modreq_rc2.lua", "return require('modok_rc2')")
wr("modloop_rc2.lua", "return require('modloop_rc2')")
wr("dot_mod_rc2.lua", "return 'dot'")
os.execute = nil
T("r.none", function() return require() end)
T("r.tbl", function() return require({}) end)
for _, n in ipairs { "modok_rc2", "modnil_rc2", "modfalse_rc2", "moderr_rc2", "moderrtbl_rc2", "modsyntax_rc2", "modmulti_rc2", "modself_rc2", "modreq_rc2", "modloop_rc2", "dot_mod_rc2" } do os.remove(n .. ".lua") end
