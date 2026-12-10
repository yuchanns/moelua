// Package moelua embeds a pure-Go Lua 5.5.1 virtual machine in Go 1.27 applications.
//
// Each *State is an isolated, lock-free, single-goroutine Lua 5.5.1 runtime with a
// noscan per-State Arena and incremental/generational garbage collector. For high-concurrency
// multi-worker embedding, compile scripts once into an immutable *Chunk (Compile /
// CompileReader / LoadChunk) or snapshot preconfigured libraries into an immutable *Template
// (NewTemplate) and call (*Template).NewState concurrently from any number of goroutines.
//
// The package exposes idiomatic Go 1.27 equivalents of the complete PUC-Rio Lua 5.5.1
// lua.h, lauxlib.h, and lualib.h host API:
//   - Value-type Table (with iter.Seq2 All/Seq), Thread, and GC-root Handle;
//   - Zero-allocation single-return GoFunc1 / NewFunc1 / RegisterFunc1 / Call1 fast paths;
//   - Generic *State methods (Extra[T], Userdata[T], TestUserdata[T], CheckUserdata[T]);
//   - Full external strings (ExternalString / ExternalStringReadOnly), streaming Buffer,
//     yieldable continuations (YieldCont / CallCont / PCallCont), frame-scoped <close>
//     slots (ToClose / CloseSlot), all 10 GC operations & 6 parameters, debug/upvalue
//     inspection, HostHook, AllocHook, WarnFunc, AtPanic, and cooperative cancellation.
package moelua
