# Known Conformance Differences (Layer 0 Baseline)

Measured on `origin/main` (`1b16fec`) against PUC-Rio Lua 5.5.1 (both interpreter and `-jit`).

This file is **documentation only** and is never read by test code. `TestConformance` has no XFAIL or skip list:
all 201 differing scripts fail honestly on Layer 0 and are driven to 0 failures across Layers 1–3 without editing these targets.

## Summary

- **Exact-match `TestConformance`**: **132 passing scripts** (14,516 cases, including 2 smoke scripts), **201 failing scripts** (2,997 cases), **0 skipped**.
- **ULP-bounded `TestConformanceMathULP`**: **2 passing scripts** (`math_ulp/libm.lua` `<= 4 ULP`, `math_ulp/pow_and_huge_trig.lua` `<= 64 ULP`; full `%.17g` IEEE-754 precision with exact checks on `NaN`, `±Inf`, `±0.0`, integers, and errors).

## Breakdown by Implementation Layer

| Layer | Root Causes | Failing Scripts | Failing Cases |
| :--- | :--- | ---: | ---: |
| **L1** | `RC13`, `RC17`, `RC20`, `RC28`, `RC29` | 10 | 58 |
| **L2** | `RC10`, `RC11`, `RC12`, `RC16`, `RC19`, `RC23`, `RC24`, `RC25`, `RC26`, `RC27`, `RC3`, `RC7`, `RC9` | 74 | 470 |
| **L3** | `MULTI`, `RC1`, `RC14`, `RC15`, `RC18`, `RC1_RC2`, `RC2`, `RC21`, `RC22`, `RC4`, `RC6`, `RC8` | 117 | 2,469 |

## Layer 1 (`v02-1-memory-arena-gc-value`): memory/arena/GC/value/table caps

| Root Cause | Scripts | Cases | Description |
| :--- | ---: | ---: | :--- |
| `RC13` | 4 | 32 | #t border selection |
| `RC17` | 2 | 14 | collectgarbage("count") of large library-built strings |
| `RC20` | 2 | 10 | __index chain limit |
| `RC28` | 1 | 1 | collectgarbage("param") inside a finalizer |
| `RC29` | 1 | 1 | memory limit rejects allocations C Lua makes |

<details><summary>Script list</summary>

| Script | Root Cause | Cases |
| :--- | :--- | ---: |
| `gc/extstr_rc17.lua` | `RC17` | 12 |
| `gc/ingc_rc28.lua` | `RC28` | 1 |
| `gc/strings_rc17.lua` | `RC17` | 2 |
| `memlimit/limits_rc29.lua` | `RC29` | 1 |
| `meta/index_chain_rc20.lua` | `RC20` | 1 |
| `meta/neighbors_rc20.lua` | `RC20` | 9 |
| `tables/borders_rc13.lua` | `RC13` | 28 |
| `tables/insert_remove_rc13.lua` | `RC13` | 1 |
| `tables/len_rc13.lua` | `RC13` | 2 |
| `tables/sort_rc13.lua` | `RC13` | 1 |

</details>

## Layer 2 (`v02-2-frames-coro-cont-tbc-debug`): real native frames, coroutines, continuations, TBC, hooks, debug

| Root Cause | Scripts | Cases | Description |
| :--- | ---: | ---: | :--- |
| `RC10` | 2 | 9 | "for iterator" naming in errors |
| `RC11` | 5 | 40 | traceback function naming and level skipping |
| `RC12` | 11 | 55 | C frames for natives that call Lua, (C temporary), transfer info |
| `RC16` | 3 | 28 | parser C stack overflow raised as a syntax error |
| `RC19` | 3 | 10 | message handler re-entry and hook errors |
| `RC23` | 1 | 1 | isolated: `debug.getinfo(math.mininteger)` |
| `RC24` | 5 | 7 | __name in operator type errors |
| `RC25` | 8 | 49 | variable info in operator errors |
| `RC26` | 2 | 5 | Lua stack limit (LUAI_MAXSTACK) accounting |
| `RC27` | 1 | 1 | line hook firing on the same line |
| `RC3` | 27 | 157 | position prefix added to errors raised inside C functions |
| `RC7` | 3 | 82 | count hook instruction accounting |
| `RC9` | 3 | 26 | C stack (LUAI_MAXCCALLS) accounting |

<details><summary>Script list</summary>

| Script | Root Cause | Cases |
| :--- | :--- | ---: |
| `argerr/base_field_rc3.lua` | `RC3` | 1 |
| `argerr/base_rc3.lua` | `RC3` | 2 |
| `argerr/calls_rc24.lua` | `RC24` | 2 |
| `argerr/calls_rc3.lua` | `RC3` | 1 |
| `argerr/stdlib_sweep_rc3.lua` | `RC3` | 16 |
| `argerr/sweep_field_rc3.lua` | `RC3` | 16 |
| `coro/cstack_depth.lua` | `RC9` | 19 |
| `coro/cstack_rc3.lua` | `RC3` | 1 |
| `coro/cstack_rc9.lua` | `RC9` | 6 |
| `coro/values_rc26.lua` | `RC26` | 1 |
| `debug/getinfo_co_rc12.lua` | `RC12` | 8 |
| `debug/getinfo_fn_rc23.lua` | `RC23` | 1 |
| `debug/getinfo_level_rc12.lua` | `RC12` | 1 |
| `debug/getinfo_names_rc12.lua` | `RC12` | 7 |
| `debug/getinfo_names_rc25.lua` | `RC25` | 1 |
| `debug/getlocal_rc12.lua` | `RC12` | 26 |
| `debug/hookcount_rc7.lua` | `RC7` | 61 |
| `debug/hookerr_toplevel.lua` | `RC19` | 1 |
| `debug/hookerr_toplevel2.lua` | `RC19` | 1 |
| `debug/hookfor_rc7.lua` | `RC7` | 20 |
| `debug/hooks_rc12.lua` | `RC12` | 2 |
| `debug/hooks_rc27.lua` | `RC27` | 1 |
| `debug/hooks_rc7.lua` | `RC7` | 1 |
| `debug/traceback_depth_rc11.lua` | `RC11` | 17 |
| `debug/traceback_names_rc11.lua` | `RC11` | 3 |
| `debug/traceback_rc11.lua` | `RC11` | 9 |
| `debug/traceback_rc12.lua` | `RC12` | 2 |
| `errors/cside_rc3.lua` | `RC3` | 12 |
| `errors/deepparse_rc16.lua` | `RC16` | 22 |
| `errors/deepparse_rc3.lua` | `RC3` | 9 |
| `errors/handler_reentry_rc19.lua` | `RC19` | 8 |
| `errors/loadmsg_rc3.lua` | `RC3` | 2 |
| `errors/pcallmisc_rc3.lua` | `RC3` | 1 |
| `errors/runtime_rc10.lua` | `RC10` | 4 |
| `errors/runtime_rc25.lua` | `RC25` | 14 |
| `errors/runtime_rc3.lua` | `RC3` | 1 |
| `errors/syntax_rc16.lua` | `RC16` | 5 |
| `errors/toplevel_rc11.lua` | `RC11` | 2 |
| `errors/toplevel_rc12.lua` | `RC12` | 1 |
| `errors/traceback_rc11.lua` | `RC11` | 9 |
| `errors/traceback_rc3.lua` | `RC3` | 1 |
| `loadpkg/dump_debug_rc3.lua` | `RC3` | 5 |
| `loadpkg/load_limits_rc3.lua` | `RC3` | 10 |
| `loadpkg/load_text_rc3.lua` | `RC3` | 4 |
| `loadpkg/require_rc16.lua` | `RC16` | 1 |
| `loadpkg/require_rc3.lua` | `RC3` | 1 |
| `memlimit/limits_rc26.lua` | `RC26` | 4 |
| `memlimit/limits_rc3.lua` | `RC3` | 1 |
| `meta/arith_rc25.lua` | `RC25` | 1 |
| `meta/call_rc24.lua` | `RC24` | 2 |
| `meta/concat_len_rc24.lua` | `RC24` | 1 |
| `meta/concat_len_rc25.lua` | `RC25` | 10 |
| `meta/getinfo_ccalled_rc12.lua` | `RC12` | 4 |
| `meta/index_chain_rc25.lua` | `RC25` | 1 |
| `meta/misuse_rc12.lua` | `RC12` | 1 |
| `meta/neighbors_rc3.lua` | `RC3` | 2 |
| `meta/primitives_mt_rc24.lua` | `RC24` | 1 |
| `meta/tostring_name_rc24.lua` | `RC24` | 1 |
| `numbers/divzero_rc3.lua` | `RC3` | 2 |
| `numbers/mathargs_rc3.lua` | `RC3` | 4 |
| `numbers/mathlib_rc3.lua` | `RC3` | 1 |
| `numbers/strarith_rc3.lua` | `RC3` | 11 |
| `string/concat_rc25.lua` | `RC25` | 8 |
| `string/neighbours_rc3.lua` | `RC3` | 14 |
| `string/neighbours_rc9.lua` | `RC9` | 1 |
| `tables/cfunc_runerror_rc12.lua` | `RC12` | 2 |
| `tables/cfunc_runerror_rc3.lua` | `RC3` | 16 |
| `tables/create_keys_rc3.lua` | `RC3` | 11 |
| `tables/iter_rc10.lua` | `RC10` | 5 |
| `tables/iter_rc12.lua` | `RC12` | 1 |
| `tables/len_rc25.lua` | `RC25` | 7 |
| `tables/sort_rc3.lua` | `RC3` | 5 |
| `tables/tablib_args_rc3.lua` | `RC3` | 7 |
| `tables/varinfo_rc25.lua` | `RC25` | 7 |

</details>

## Layer 3 (`v02-3-auxlib-buffer-and-stdlib`): unified `lauxlib`, streaming `Buffer`, and full stdlib migration

| Root Cause | Scripts | Cases | Description |
| :--- | ---: | ---: | :--- |
| `MULTI` | 14 | 57 | multiple interacting root causes across layers |
| `RC1` | 12 | 528 | argument error function name: call-site name, method self shift, "bad extra argument", pushglobalfuncname |
| `RC14` | 5 | 48 | string.format/pack details |
| `RC15` | 7 | 10 | unary minus on a non-numeric string message |
| `RC18` | 2 | 12 | embedded NUL in chunk names and searchpath |
| `RC1_RC2` | 13 | 289 | combined `RC1` (argerror function name) + `RC2` (`luaL_check*`/typeerror wording) |
| `RC2` | 45 | 932 | luaL_check*/typeerror message text and check order |
| `RC21` | 1 | 1 | os/io library details |
| `RC22` | 3 | 12 | package library defaults and registry layout |
| `RC4` | 4 | 384 | binary chunk loader error messages (lundump.c) |
| `RC6` | 2 | 133 | lines iterator at EOF |
| `RC8` | 9 | 63 | OS/file error formatting (`luaL_fileresult`, POSIX `ENOENT`/`EBADF`/`ENOTDIR`/`EISDIR`/`EINVAL` and `cannot read`) |

<details><summary>Script list</summary>

| Script | Root Cause | Cases |
| :--- | :--- | ---: |
| `argerr/base_field_rc1.lua` | `RC1` | 6 |
| `argerr/base_field_rc2.lua` | `RC2` | 41 |
| `argerr/base_field_rc8.lua` | `RC8` | 8 |
| `argerr/base_multi.lua` | `MULTI` | 1 |
| `argerr/base_rc1.lua` | `RC1` | 53 |
| `argerr/base_rc1_rc2.lua` | `RC1_RC2` | 40 |
| `argerr/base_rc2.lua` | `RC2` | 7 |
| `argerr/base_rc8.lua` | `RC8` | 11 |
| `argerr/calls_multi.lua` | `MULTI` | 6 |
| `argerr/calls_rc1.lua` | `RC1` | 34 |
| `argerr/calls_rc1_rc2.lua` | `RC1_RC2` | 5 |
| `argerr/calls_rc2.lua` | `RC2` | 5 |
| `argerr/calls_rc8.lua` | `RC8` | 1 |
| `argerr/insidemeta_rc2.lua` | `RC2` | 2 |
| `argerr/stdlib_sweep_multi.lua` | `MULTI` | 23 |
| `argerr/stdlib_sweep_rc1.lua` | `RC1` | 410 |
| `argerr/stdlib_sweep_rc1_rc2.lua` | `RC1_RC2` | 199 |
| `argerr/stdlib_sweep_rc2.lua` | `RC2` | 88 |
| `argerr/sweep_field_rc1_rc2.lua` | `RC1_RC2` | 17 |
| `argerr/sweep_field_rc2.lua` | `RC2` | 293 |
| `debug/getinfo_co_rc2.lua` | `RC2` | 2 |
| `debug/getinfo_fn_rc2.lua` | `RC2` | 7 |
| `debug/getlocal_rc2.lua` | `RC2` | 4 |
| `debug/hooks_rc2.lua` | `RC2` | 1 |
| `debug/metauv_rc2.lua` | `RC2` | 6 |
| `debug/metauv_rc22.lua` | `RC22` | 4 |
| `debug/traceback_names_rc1.lua` | `RC1` | 2 |
| `debug/traceback_rc1.lua` | `RC1` | 2 |
| `debug/traceback_rc2.lua` | `RC2` | 3 |
| `debug/upvalue_rc2.lua` | `RC2` | 4 |
| `errors/cside_rc15.lua` | `RC15` | 1 |
| `errors/cside_rc2.lua` | `RC2` | 2 |
| `errors/loadmsg_rc4.lua` | `RC4` | 6 |
| `errors/pcallmisc_rc1_rc2.lua` | `RC1_RC2` | 1 |
| `errors/runtime_rc15.lua` | `RC15` | 1 |
| `errors/syntax_rc4.lua` | `RC4` | 1 |
| `errors/toplevel_multi.lua` | `MULTI` | 1 |
| `errors/traceback_multi.lua` | `MULTI` | 1 |
| `errors/traceback_rc1.lua` | `RC1` | 2 |
| `errors/traceback_rc1_rc2.lua` | `RC1_RC2` | 4 |
| `errors/xpcall_rc2.lua` | `RC2` | 5 |
| `gc/options_rc2.lua` | `RC2` | 1 |
| `ioos/closed_rc2.lua` | `RC2` | 4 |
| `ioos/closed_rc21.lua` | `RC21` | 1 |
| `ioos/exitcodes_rc1.lua` | `RC1` | 2 |
| `ioos/iomisc_rc2.lua` | `RC2` | 1 |
| `ioos/iomisc_rc8.lua` | `RC8` | 3 |
| `ioos/lines_rc2.lua` | `RC2` | 2 |
| `ioos/lines_rc6.lua` | `RC6` | 131 |
| `ioos/neighbours_multi.lua` | `MULTI` | 1 |
| `ioos/neighbours_rc1.lua` | `RC1` | 6 |
| `ioos/neighbours_rc1_rc2.lua` | `RC1_RC2` | 1 |
| `ioos/neighbours_rc2.lua` | `RC2` | 24 |
| `ioos/neighbours_rc6.lua` | `RC6` | 2 |
| `ioos/neighbours_rc8.lua` | `RC8` | 19 |
| `ioos/osdate_rc2.lua` | `RC2` | 3 |
| `ioos/osmisc_rc8.lua` | `RC8` | 8 |
| `ioos/ostime_rc1.lua` | `RC1` | 4 |
| `ioos/ostime_rc1_rc2.lua` | `RC1_RC2` | 2 |
| `ioos/seek_rc1.lua` | `RC1` | 3 |
| `ioos/seek_rc2.lua` | `RC2` | 2 |
| `ioos/seek_rc8.lua` | `RC8` | 2 |
| `ioos/writefile_rc1.lua` | `RC1` | 4 |
| `ioos/writefile_rc8.lua` | `RC8` | 6 |
| `loadpkg/chunkid_multi.lua` | `MULTI` | 4 |
| `loadpkg/chunkid_rc18.lua` | `RC18` | 10 |
| `loadpkg/dump_debug_multi.lua` | `MULTI` | 1 |
| `loadpkg/dump_fuzz_rc4.lua` | `RC4` | 349 |
| `loadpkg/dump_rc4.lua` | `RC4` | 28 |
| `loadpkg/load_text_multi.lua` | `MULTI` | 1 |
| `loadpkg/package_misc_rc18.lua` | `RC18` | 2 |
| `loadpkg/package_misc_rc22.lua` | `RC22` | 6 |
| `loadpkg/require_paths_rc8.lua` | `RC8` | 5 |
| `loadpkg/require_rc2.lua` | `RC2` | 2 |
| `loadpkg/require_rc22.lua` | `RC22` | 2 |
| `memlimit/limits_rc14.lua` | `RC14` | 10 |
| `memlimit/limits_rc2.lua` | `RC2` | 14 |
| `meta/arith_rc15.lua` | `RC15` | 1 |
| `meta/concat_len_multi.lua` | `MULTI` | 2 |
| `meta/neighbors_rc15.lua` | `RC15` | 1 |
| `meta/primitives_mt_multi.lua` | `MULTI` | 1 |
| `meta/primitives_mt_rc2.lua` | `RC2` | 4 |
| `meta/tostring_name_multi.lua` | `MULTI` | 1 |
| `meta/tostring_name_rc2.lua` | `RC2` | 5 |
| `numbers/coerce_rc15.lua` | `RC15` | 1 |
| `numbers/divzero_rc2.lua` | `RC2` | 1 |
| `numbers/mathargs_rc1_rc2.lua` | `RC1_RC2` | 1 |
| `numbers/mathargs_rc2.lua` | `RC2` | 73 |
| `numbers/mathlib_rc1_rc2.lua` | `RC1_RC2` | 1 |
| `numbers/mathlib_rc2.lua` | `RC2` | 8 |
| `numbers/strarith_rc15.lua` | `RC15` | 4 |
| `string/concat_rc15.lua` | `RC15` | 1 |
| `string/find_rc2.lua` | `RC2` | 1 |
| `string/fmt_nb_multi.lua` | `MULTI` | 12 |
| `string/fmt_nb_rc14.lua` | `RC14` | 24 |
| `string/format_float_rc2.lua` | `RC2` | 1 |
| `string/format_int_rc14.lua` | `RC14` | 1 |
| `string/format_int_rc2.lua` | `RC2` | 1 |
| `string/gsub_rc2.lua` | `RC2` | 5 |
| `string/neighbours_rc14.lua` | `RC14` | 12 |
| `string/neighbours_rc1_rc2.lua` | `RC1_RC2` | 8 |
| `string/neighbours_rc2.lua` | `RC2` | 185 |
| `string/pack_rc14.lua` | `RC14` | 1 |
| `string/pack_rc2.lua` | `RC2` | 25 |
| `string/rep_sub_byte_rc2.lua` | `RC2` | 1 |
| `tables/cfunc_runerror_rc2.lua` | `RC2` | 1 |
| `tables/concat_unpack_rc2.lua` | `RC2` | 4 |
| `tables/create_keys_rc2.lua` | `RC2` | 6 |
| `tables/insert_remove_rc2.lua` | `RC2` | 2 |
| `tables/iter_rc1_rc2.lua` | `RC1_RC2` | 1 |
| `tables/iter_rc2.lua` | `RC2` | 1 |
| `tables/len_rc2.lua` | `RC2` | 4 |
| `tables/move_rc2.lua` | `RC2` | 1 |
| `tables/sort_multi.lua` | `MULTI` | 2 |
| `tables/sort_rc2.lua` | `RC2` | 3 |
| `tables/tablib_args_rc1_rc2.lua` | `RC1_RC2` | 9 |
| `tables/tablib_args_rc2.lua` | `RC2` | 77 |

</details>
