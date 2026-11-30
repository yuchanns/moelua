# moelua/contrib/cext

Optional nested module enabling standard Lua 5.5 C extensions (`.so`, `.dylib`, `.dll`) in MoeLua via CGo, with zero third-party Go dependencies and no prebuilt binaries.

## Modes

- **C extension mode (default when `CGO_ENABLED=1`)**: compiles the Lua 5.5.1 C API bridge (`moelua_capi.c` + PUC-Rio `lauxlib.c`) from source into the host binary and exports the full Lua 5.5.1 `LUA_API`, `LUALIB_API` (including `luaL_openselectedlibs`), and `LUAMOD_API` (`luaopen_*`) symbol surface for dynamically loaded C modules.
- **Fallback mode (`CGO_ENABLED=0` or `-tags nocext`)**: compiles cleanly without CGo (`cext.Supported() == false`, returning `cext.ErrUnsupported`).

## Installation

```sh
go get github.com/yuchanns/moelua/contrib/cext
```

## Usage

```go
package main

import (
	"log"

	"github.com/yuchanns/moelua"
	"github.com/yuchanns/moelua/contrib/cext"
)

func main() {
	s := moelua.New()
	defer s.Close()

	if err := cext.Enable(s); err != nil {
		log.Fatal(err)
	}

	if _, err := s.DoString(`
		local lpeg = require("lpeg")
		print(lpeg.version())
	`); err != nil {
		log.Fatal(err)
	}
}
```

`cext.Enable` hooks `package.loadlib` and the `package.searchers` C / C-root searchers (`package.cpath` / `LUA_CPATH_5_5`). The per-`State` C bridge attaches lazily on the first C module load, so `cext.Enable` and `cext.PreloadLib` may also be called during `moelua.NewTemplate` setup before cloning isolated states.

Direct helpers:
- `cext.LoadLib(s, path, sym)` — mirrors `package.loadlib(path, sym)`
- `cext.PreloadLib(s, modname, path, sym)` — registers a lazy loader in `package.preload[modname]`
- `cext.Supported()` — reports whether the current build supports C extension loading

## Performance & Real-World C Extensions

![MoeLua 5.5 C Extension Bridge Benchmark](bench-cext.svg)

All 5 extensions below were compiled directly from unmodified upstream C sources against standard Lua 5.5 headers and verified with both JIT and interpreter modes (`Apple M1 Max`, `Go 1.27.4`, `GOMAXPROCS=1`, median of 5 runs vs C Lua 5.5.1 `-O2`, 11/11 byte-exact checksums):

| Extension | Category | Upstream Test Suite | Benchmark vs C Lua 5.5.1 `-O2` (JIT / noJIT) |
| --- | --- | --- | --- |
| `cloudwu/sproto` | Skynet game RPC binary codec | 4 suites — **100% PASS** | `encode` **1.58x** / 1.57x · `decode` **1.47x** / 1.48x |
| `starwing/lua-protobuf` | Unity/xLua Proto3 codec + `pb.Slice` | `test.lua` — **24/24 PASS** | `encode` **1.26x** / 1.25x · `decode` **2.31x** / 2.32x |
| `openresty/lua-cjson` | High-throughput JSON codec | `tests/test.lua` — **146/148** (C Lua 5.5 parity) | `encode` **1.43x** / 1.43x · `decode` **1.21x** / 1.21x · `ETL` **1.08x** / 1.17x |
| `antirez/lua-cmsgpack` | Binary MessagePack codec | `test.lua` — **238/238 PASS** | `pack` **1.89x** / 2.06x · `unpack` **1.49x** / 1.51x |
| `LPeg 1.1.0` | PUC-Rio PEG grammar engine | `test.lua` — **PASS (`OK`)** | `parse_logs` **1.18x** / 1.17x · `scan_errors` **1.12x** / 1.13x |
| **11-Workload Geomean** | **5 real-world C extensions** | **11/11 byte-exact** | **1.42x (JIT) / 1.44x (noJIT)** |

## Compatibility Boundaries

The bridge implements the standard Lua 5.5.1 C API and `lauxlib` ABI, with three intentional architectural boundaries:

1. **Yielding across C call boundaries (`lua_yieldk` / `lua_callk` / `lua_pcallk`)**: C continuation functions (`lua_KFunction`) are not supported; attempting to yield from inside a C call frame raises `"attempt to yield across a C-call boundary"`.
2. **Lua `io.open` handles vs C `FILE*` (`LUA_FILEHANDLE`)**: MoeLua's standard `io` library is pure Go (`*os.File`) so the root module stays `CGO_ENABLED=0` and supports Go `WithOutput`/`WithErrorOutput` redirection. C extensions that cast a Lua `io.open` handle to `luaL_Stream*` / `FILE*` (for example `lfs.lock`, `lfs.unlock`, or `lfs.setmode` in `luafilesystem`) fail `luaL_checkudata(..., LUA_FILEHANDLE)`. Path-based APIs and C extensions that manage files directly in C (such as `pb.loadfile`, `lfs.dir`, `lfs.attributes`) are unaffected.
3. **Custom allocators (`lua_setallocf`)**: intercepts C-side and `lauxlib` allocations (such as `luaL_Buffer` growth boxes), not Go Arena VM object allocations.

## Platform Notes

- **Linux / macOS / BSD**: links with `-rdynamic` so standard C extensions (`-shared -fPIC` on Linux, `-bundle -undefined dynamic_lookup` on macOS) resolve `lua_*` / `luaL_*` symbols directly from the host executable.
- **Windows**: exports `lua_*` / `luaL_*` from the host `.exe` (`__declspec(dllexport)`). Generate an import library with `dlltool -D moelua.exe -d moelua.def -l libmoelua.a` and link C extensions against `libmoelua.a`; prebuilt third-party DLLs whose PE import table hardcodes `lua55.dll` require a matching `lua55.dll` on the DLL search path.
