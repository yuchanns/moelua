# Conformance corpus

Every `*.lua` file under this directory (excluding `prelude.lua` and `math_ulp/`)
is run by `TestConformance` on the reference C Lua 5.5.1 and on MoeLua
(interpreter and `-jit`). Their stdout, stderr, and exit status must match
byte-for-byte. The reference binary is the only source of expected output;
nothing here is written to match MoeLua.

There is intentionally **no XFAIL or skip mechanism**. Scripts whose behavior
currently differs from C Lua 5.5.1 fail `TestConformance` honestly on Layer 0;
v0.2 Layers 1–3 fix the underlying root causes without weakening these targets
until `TestConformance` passes completely.

Transcendental floating-point scripts under `math_ulp/` are verified by
`TestConformanceMathULP` at full IEEE-754 precision (`%.17g`) with bounded ULP
tolerance (`<= 4 ULP` for standard libm functions, `<= 64 ULP` for extreme
`pow` / huge-angle trig range reduction), while requiring exact equality on
`NaN`, `±Inf`, `±0.0` sign bits, integers, and errors.

## Layout & rules

- `prelude.lua`: shared case runner (`T`, `P`, `S`, `SL`), loaded via
  `dofile("prelude.lua"){ ... }`. Deterministic and address-free output only.
- `<subsystem>/*.lua`: deterministic, platform-neutral scripts grouped by
  subsystem. Differing scripts are split by root cause (`*_rc<N>.lua`,
  `*_rc1_rc2.lua`, `*_multi.lua`) so each implementation layer's progress is
  directly observable.
- `math_ulp/*.lua`: IEEE-754 ULP-bounded transcendental math scripts.
- `KNOWN_DIFFERENCES.md`: documentation mapping current failing scripts to v0.2
  implementation layers (`L1` / `L2` / `L3`) and root causes (not read by tests).
- `EXCLUDED.md`: explicit record of cases excluded for platform/libc divergence,
  Go runtime `maxAlloc` limits, Go/ASM/JIT bytecode verification safety checks,
  or excessive runtime.
