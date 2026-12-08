# Single-Source Host C API <-> Go API Conformance Corpus

Every `*.lua` script under this directory is a frozen, single-source host API
test suite covering the public `package moelua` v0.2 host surface (Spec Tables
2.1–2.4) that complements PUC-Rio's unmodified `third_party/lua/testes/*.lua`
(`T` library) suite.

- **Single source of truth**: scenarios are written once here and frozen in
  `../FROZEN_TARGETS.sha256` at Layer 0.
- **Thin 1:1 mechanical bridge `H`**:
  - C reference side: `../../clua_capi/clua_capi.c` (compiled into
    `build/clua_capi` against `third_party/lua/onelua.c`) forwards each `H.*`
    call directly to the corresponding `lua_*` / `luaL_*` C API function with
    zero test assertions.
  - Go black-box side (added in Layer 4): imports **only**
    `github.com/yuchanns/moelua` (zero `vm`/`internal` imports) and forwards
    each `H.*` call directly to the corresponding public Go 1.27 API method,
    asserting byte-for-byte identical stdout, stderr, and exit code against
    `build/clua_capi`.
