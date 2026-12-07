// Package moelua provides a zero-CGo, zero-dependency Lua 5.5.1 compiler,
// bytecode loader/verifier, Plan 9 direct-threaded virtual machine, optional
// opt-in ARM64/AMD64 native JIT (WithJIT), per-State noscan Arena with a
// PUC-Rio Lua 5.5.1 incremental and generational garbage collector, and a
// full Go Host API covering Lua 5.5.1's C API and auxiliary library semantics.
//
// Build with -tags moeluanojit to omit the native JIT backend, or
// -tags "purego moeluanojit" for a 100% pure-Go build with zero assembly.
//
// # Concurrency and Templates
//
// Each *State is strictly single-goroutine (matching PUC-Rio Lua's lua_State)
// and completely lock-free across States. Compiled *Chunk values and
// preconfigured *Template snapshots (created via NewTemplate) are immutable
// and safe to share concurrently across goroutines to spawn isolated States in
// microseconds.
//
// # Value Types and Zero-Allocation Paths
//
// Value, Table, Thread, and Handle are compact value types with zero wrapper
// heap allocations. Single-return callbacks (GoFunc1 / NewFunc1 / RegisterFunc1),
// single-return calls (Call1), byte-block userdata (NewUserdataBytes /
// Userdata[[]byte] / TestUserdata[[]byte] / CheckUserdata[[]byte]), and
// Handle pinning operate without heap allocations on steady-state hot paths.
//
// # Standard Library Control and Sandboxing
//
// By default New opens the complete Lua 5.5.1 standard library (LibAll).
// Embedders can open a restricted subset via WithLibs (for example
// WithLibs(LibSafe | LibPackageSafe) combined with WithFS and WithPreload for
// an in-memory sandboxed require), register lazy standard libraries via
// WithPreloadLibs / PreloadLibs / OpenSelectedLibs, or eagerly register custom
// host modules via RequireLib.
package moelua
