# Excluded Conformance Cases

Cases deliberately excluded from exact byte-for-byte `TestConformance` comparison, with exact counts and justification.
None of these exclusions hide Lua 5.5 conformance bugs.

## 1. Go Runtime Inherent Allocation Panics (Accepted Boundary)

Per repository policy, MoeLua does not add artificial allocation caps or `recover()` wrappers when `SetMemoryLimit == 0`.
Extreme allocations exceeding Go's runtime allocator limit (`maxAlloc`) are tested under `SetMemoryLimit` / `AllocHook` in Layer 5 instead.

| Class | Cases | Detail |
| :--- | ---: | :--- |
| `A1` `string.rep` >= 2^48 bytes | 6 | `strings.Repeat` triggers Go runtime `makeslice: len out of range`; C Lua gets `malloc == NULL` and raises `not enough memory`. |
| `A2` `file:setvbuf("full", 1 GiB..MaxInt64)` | 5 | `bufio.NewWriterSize` allocates eagerly at requested size (`vb.1073741824`..`vb.9223372036854775807`); C Lua `setvbuf` fails or defers. |
| `cr.huge5` (`table.create(0, 1<<30)`) | 1 | Allocates >24 GiB in C Lua (OOMs CI runners); `table.create` hash cap boundary is verified in Go unit tests in Layer 1. |

## 2. Go / ASM / JIT Bytecode Verification Safety Rejections (`loadpkg/dump_fuzz.lua`, 83 cases)

PUC-Rio Lua 5.2+ removed its bytecode verifier and documents loading untrusted/malformed binary chunks as C undefined behavior (Lua 5.5 manual §3.3.2).
MoeLua's unchecked ASM and JIT fast paths require `bytecode.Verify` to reject malformed binary chunks at `load` time to preserve Go memory safety.
All **83** cases below are randomly bit-flipped corrupted chunks from `dump_fuzz.lua` (`df.flip.*` / `df.fullflip.*`); **0** valid compiler-emitted chunks are rejected.
All **384** `lundump.c` loader error-message cases remain inside `TestConformance` (`RC4`).
Note on `df.flip.87.1`: on `main` it first triggers `abslineinfo present without lineinfo`, but flipping byte 87 shifts constant 0's string length and corrupts `len(Protos)` to `0` while `pc 6` executes `OP_CLOSURE Bx=0` — after relaxing `AbsLineInfo` in Layer 1, `bytecode.Verify` rejects it with `verify: pc 6 CLOSURE Bx=0 >= 0`, and executing the loaded chunk in PUC-Rio Lua 5.5.1 crashes with `SIGSEGV` (exit 139). It is therefore counted under §2a (`66` range/OOB rejections).

### 2a. Out-of-bounds indices & invalid opcodes (`66` cases)

| Count | `bytecode.Verify` Rejection Pattern |
| ---: | :--- |
| 14 | `verify: pc N LOADK Bx=N >= N` |
| 11 | `verify: pc N CLOSURE Bx=N >= N` |
| 4 | `verify: numparams N > maxstacksize N` |
| 4 | `verify: pc N LOADK A=N >= maxstack N` |
| 4 | `verify: pc N RETURN A=N B=N > maxstack N` |
| 3 | `verify: pc N upval B=N >= N` |
| 3 | `verify: pc N GETI B=N >= maxstack N` |
| 3 | `verify: pc N RETURN1 A=N >= maxstack N` |
| 2 | `verify: pc N GETUPVAL A=N >= maxstack N` |
| 2 | `verify: pc N GETI A=N >= maxstack N` |
| 2 | `verify: pc N FORLOOP A=N out of maxstack N` |
| 2 | `verify: pc N MOVE B=N >= maxstack N` |
| 2 | `verify: pc N SETLIST A=N vB=N >= maxstack N` |
| 2 | `verify: pc N SETLIST A=N >= maxstack N` |
| 1 | `verify: pc N CLOSURE sub upval[N] idx=N >= N` |
| 1 | `verify: pc N CLOSURE sub upval[N] reg=N >= maxstack N` |
| 1 | `verify: pc N SELF B=N >= maxstack N` |
| 1 | `verify: pc N NEWTABLE A=N >= maxstack N` |
| 1 | `verify: pc N NEWTABLE vB=N too large` |
| 1 | `verify: pc N invalid opcode N` |
| 1 | `verify: pc N MOVE A=N >= maxstack N` |
| 1 | `verify: pc N SETTABUP A=N >= N` |

### 2b. Structural VM / ASM / JIT invariants (`17` cases)

| Case ID | `bytecode.Verify` Rejection | Memory-Safety Rationale |
| :--- | :--- | :--- |
| `df.flip.104.1` | `verify: vararg proto missing OP_VARARGPREP at pc 0` | VM/ASM vararg frame prologue & flag layout invariant |
| `df.flip.104.128` | `verify: invalid proto flags 0x80` | VM/ASM vararg frame prologue & flag layout invariant |
| `df.flip.104.255` | `verify: conflicting vararg flags 0xfb` | VM/ASM vararg frame prologue & flag layout invariant |
| `df.flip.113.1` | `verify: pc 1 GETFIELD C=1 not string const` | ASM/JIT assumes string constant in `GETFIELD`/`SETFIELD` |
| `df.flip.45.1` | `verify: vararg proto missing OP_VARARGPREP at pc 0` | VM/ASM vararg frame prologue & flag layout invariant |
| `df.flip.45.128` | `verify: invalid proto flags 0x80` | VM/ASM vararg frame prologue & flag layout invariant |
| `df.flip.45.255` | `verify: conflicting vararg flags 0xfb` | VM/ASM vararg frame prologue & flag layout invariant |
| `df.flip.49.255` | `verify: pc 0 SETFIELD B=192 not string const` | ASM/JIT assumes string constant in `GETFIELD`/`SETFIELD` |
| `df.flip.53.1` | `verify: pc 0 NEWTABLE missing EXTRAARG` | ASM/JIT reads `code[pc+1]` unconditionally as `OP_EXTRAARG` |
| `df.flip.53.255` | `verify: pc 0 NEWTABLE missing EXTRAARG` | ASM/JIT reads `code[pc+1]` unconditionally as `OP_EXTRAARG` |
| `df.flip.61.1` | `verify: pc 3 LOADKX missing EXTRAARG` | ASM/JIT reads `code[pc+1]` unconditionally as `OP_EXTRAARG` |
| `df.flip.65.1` | `verify: pc 4 LOADKX missing EXTRAARG` | ASM/JIT reads `code[pc+1]` unconditionally as `OP_EXTRAARG` |
| `df.flip.70.128` | `verify: pc 5 SETLIST missing EXTRAARG` | ASM/JIT reads `code[pc+1]` unconditionally as `OP_EXTRAARG` |
| `df.flip.73.1` | `verify: pc 6 VARARG k=0 in proto without PFVarargHidden` | VM/ASM vararg frame prologue & flag layout invariant |
| `df.fullflip.121` | `verify: last instruction LOADTRUE does not terminate` | Interpreter falls past `len(Code)` without terminating op |
| `df.fullflip.49` | `verify: non-vararg proto has OP_VARARGPREP at pc 0` | VM/ASM vararg frame prologue & flag layout invariant |
| `df.fullflip.61` | `verify: pc 3 TESTSET not followed by JMP` | Interpreter/JIT assumes `code[pc+1]` is `OP_JMP` |

## 3. Platform / `libc` Divergent Outputs (Linux `glibc` vs macOS BSD `libc`)

`TestConformance` runs in CI on both `ubuntu-latest` and `macos-latest` against each OS's own C Lua build.
Cases whose C Lua output varies across `libc` implementations or root/non-root environments are excluded:

| Category | Cases | Detail |
| :--- | ---: | :--- |
| `%a` hex float normalization (`X:%a`) | 11 | Leading hex digit & rounding for `%.0a`/`%.1a` is implementation-defined in C99/C11 (`0x1.fp+0` vs `0x2.0p+0`). |
| `printf` flags on `NaN` (`X:nan`) | 17 | macOS `printf` ignores `+`/` ` flags on `NaN` (`"nan"`), while Linux `glibc` emits `"+nan"`/`" nan"`. |
| `mktime` pre-1900 / `%z` (`X:mktime`) | 14 | macOS `mktime` rejects years `< 1900`; 64-bit Linux `glibc` accepts them. |
| OS-divergent `errno` / `setvbuf` / `chmod 000` (`X:os_errno`) | 11 | `ENOTEMPTY` (66 macOS vs 39 Linux, 2 cases), `ENAMETOOLONG` (63 vs 36, 1 case), `setvbuf(-1)` (macOS error vs Linux ok, 3 cases), `seek(stdout)` (`EINVAL` vs `ESPIPE`, 1 case), `rename(file, dir)` (1 case), `open("/", "w")` (`EEXIST` vs `EISDIR`, 1 case), `chmod 000` permission tests (2 cases, unreliable under root). POSIX-identical `ENOENT=2`, `EBADF=9`, `ENOTDIR=20`, `EISDIR=21`, `EINVAL=22`, and `cannot read` (63 cases) **are retained** in `TestConformance` as `RC8`. |

## 4. Transcendental Floating-Point Rounding (`RC5` -> `TestConformanceMathULP`)

Go `math` vs Apple `libm` / Linux `glibc` transcendental functions (`sin`, `cos`, `tan`, `asin`, `acos`, `atan`, `atan2`, `exp`, `log`, `pow`) differ in the last few IEEE-754 bits.
**These are NOT excluded**: all 150+ differing cases (plus the full transcendental sweep) were verified to have **zero** `NaN`, `±Inf`, `-0.0`, domain, or integer-power mismatches and are tested at full `%.17g` precision by `TestConformanceMathULP` (`math_ulp/libm.lua` `<= 4 ULP`, `math_ulp/pow_and_huge_trig.lua` `<= 64 ULP`).

## 5. Excessive-Runtime Deep Recursion Loops (`X:slow`, 6 cases)

Six deep-stack stress loops (`coro/cstack.lua` `cs.luarec`, `cs.xpcall_h_overflow`; `coro/cstack_depth.lua` `csd.call`; `errors/xpcall_overflow.lua` `xp.30..32`) take 10–20+ s each and would dominate CI runtime.
Their root causes (`RC9`, `RC19`, `RC26`) remain covered by fast scripts in `TestConformance`.
