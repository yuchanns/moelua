# MoeLua Engineering & Review Guidelines

This document defines the technical and review standards for MoeLua (`0.2`). All code changes and automated reviews (including Codex PR reviews) must follow these rules.

## 1. PUC-Rio Lua 5.5.1 Semantics First
- Reference `third_party/lua/*.c` for algorithms, capacity formulas, boundary rules, error messages, GC phases, coroutine behavior, and stack semantics. Never invent ad-hoc heuristics, custom limits, or local patches around underlying defects.
- The internal VM, standard libraries, and public Go embedding API must share one underlying mechanism with no behavioral drift.
- Align actual semantics and mechanisms rather than mechanically transliterating C syntax. `0.2` targets a general, complete, equivalent Lua 5.5 implementation in Go.

## 2. Honest Tests and Verification
- Ground truth comes from real PUC-Rio Lua 5.5.1, never assertions fitted to MoeLua's own output.
- Official `third_party/lua/testes/` scripts must run verbatim without deleting blocks, weakening assertions, or altering numbers; frozen submodules, corpora, and verification files must not be weakened.
- Never fake memory accounting, allocation failures, XFAIL/skip tests, or silently bypass comparisons when a reference binary is absent. Unimplemented or divergent behavior must fail honestly and be fixed in the owning layer. C-private-structure probes are explicitly registered at the harness boundary and must not bypass real public behavior.

## 3. Minimal Scope — No Over-Defensiveness or Unofficial Caps
- Do not add redundant nil/type checks, conversions, scans, or copies for inputs whose source and type are already established, and do not write defensive code against imaginary misuse.
- Do not add arbitrary hard caps on memory, length, capacity, result counts, or timeouts that do not exist in PUC-Rio Lua 5.5.1 (including "to prevent Go OOM").
- Implement PUC-Rio's own bounds and overflow semantics. Exercise OOM through real memory limits and allocation hooks; never put test-only branches in production code or forge errors in test harnesses. Document unavoidable Go runtime behaviors instead of adding artificial panics or caps.

## 4. Idiomatic Go 1.27, Pure Go, Zero Duplication
- Core packages and Go tests must stay pure Go (`CGO_ENABLED=0`). Do not reintroduce CGo Lua C-extension shims (`capi_hooks.go`, `cext`), C ABI stack-slot mechanics, fake C stacks/frames, or `keep ...Value` continuation APIs in the public Go API.
- Use idiomatic Go 1.27 constructs (named types, `error` returns, interfaces) rather than multi-bool wrappers/tuples, C-style out-pointers, fragile error-string matching, or nested closures.
- Do not keep duplicate synonymous implementations within or across packages; remove unused wrappers, obsolete branches, and dead code.
- `0.2` does not carry `0.1` compatibility shims: no error-swallowing wrappers or `Try*`/`Must*` public method pairs. Fallible primary methods return `error` directly while preserving the single-return zero-allocation fast-path family (`Call1`, `RegisterFunc1`, etc.).

## 5. Multi-Core Independent-State Performance & Zero-Alloc Hot Paths
- Never introduce cross-`State` shared mutable state, global locks, or runtime atomic contention.
- Preserve noscan Arena layouts (`ptrdata == 0`), low per-`State` memory footprint, and zero-allocation hot paths; avoid short-lived heap allocations, closures, repeated scans, or unnecessary copies on frequent paths.
- Optimizations must yield real wins without breaking async execution, coroutine resume, object liveness, GC invariants, or resource cleanup.
- Measure performance with root-package public API benchmarks across both single-core and multi-core independent-`State` workloads.

## 6. Strict Test Restraint & Pruning
- Do not add redundant, defensive, or boilerplate Go tests when implementing features or addressing review feedback.
- Before adding any test, verify whether official `third_party/lua/testes/` or existing Go tests already cover the behavior; if already covered, do not add a duplicate Go test or duplicate test matrix.
- Keep only minimal, high-signal verification for behavior not covered by official `testes` (such as Go embedding API contracts or internal noscan Arena / memory-limit / GC invariants).
- Reviewers (human and automated) must not request non-essential or defensive tests. When touching test files, actively delete or consolidate existing redundant, obsolete, or defensive tests.
