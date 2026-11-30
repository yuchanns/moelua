# moelua CLI

Standalone Lua 5.5.1 interpreter CLI for MoeLua with optional native JIT (`-jit`) and Lua 5.5 C extension support via [`contrib/cext`](../../contrib/cext).

## Installation

With C extension support (requires CGo, default on hosts with a C compiler):

```sh
go install github.com/yuchanns/moelua/cmd/moelua@latest
```

Without C extension support (no CGo required):

```sh
CGO_ENABLED=0 go install github.com/yuchanns/moelua/cmd/moelua@latest
# or:
go install -tags nocext github.com/yuchanns/moelua/cmd/moelua@latest
```

## Usage

```sh
moelua -e 'print(_VERSION, 6 * 7)'
moelua -jit script.lua
LUA_CPATH_5_5='./?.so' moelua -e 'local cjson = require("cjson"); print(cjson.encode({ok = true}))'
```

Supports standard PUC-Rio `lua` flags (`-e`, `-l`, `-i`, `-v`, `-W`, `-E`, `--`, `-`), `-jit`, `LUA_INIT_5_5`, `LUA_PATH_5_5`, `LUA_CPATH_5_5`, interactive REPL, and `SIGINT` handling.
