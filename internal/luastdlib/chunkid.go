package luastdlib

import "strings"

// LuaIDSize matches PUC-Rio luaconf.h:LUA_IDSIZE.
const LuaIDSize = 60

// ChunkID formats a chunk source name identically to PUC-Rio lobject.c:luaO_chunkid.
func ChunkID(source string) string {
	const (
		rets = "..."
		pre  = `[string "`
		pos  = `"]`
	)
	if len(source) == 0 {
		return pre + pos
	}
	var out string
	switch source[0] {
	case '=':
		rest := source[1:]
		if len(rest) < LuaIDSize {
			out = rest
		} else {
			out = rest[:LuaIDSize-1]
		}
	case '@':
		rest := source[1:]
		if len(rest) < LuaIDSize {
			out = rest
		} else {
			keep := LuaIDSize - len(rets) - 1
			out = rets + rest[len(rest)-keep:]
		}
	default:
		// lobject.c:701 uses strchr(source, '\n'), which stops at the first NUL byte.
		scan := source
		if nul := strings.IndexByte(scan, 0); nul >= 0 {
			scan = scan[:nul]
		}
		nl := strings.IndexByte(scan, '\n')
		maxBody := LuaIDSize - len(pre) - len(rets) - len(pos) - 1
		if len(source) < maxBody && nl < 0 {
			out = pre + source + pos
		} else {
			body := source
			if nl >= 0 {
				body = body[:nl]
			}
			if len(body) > maxBody {
				body = body[:maxBody]
			}
			out = pre + body + rets + pos
		}
	}
	// lua_pushstring / luaO_pushfstring treat the output char[LUA_IDSIZE] as a C string.
	if nul := strings.IndexByte(out, 0); nul >= 0 {
		return out[:nul]
	}
	return out
}
