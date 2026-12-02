# Go and Lua profiles

This optional module adds Lua stack snapshots to Go CPU profiles and samples Lua
Arena allocations. The MoeLua core module keeps zero third-party dependencies.

```go
import (
    "net/http"
    luaprof "github.com/yuchanns/moelua/contrib/pprof"
)

// Run alongside your application's existing MoeLua States.
go http.ListenAndServe("127.0.0.1:6060", luaprof.Handler())
```

Registering the handler does not start collection. There is no per-State setup.
Disabled collection still adds atomic enable checks at VM entry, existing native
polls and allocation sites. It does not read clocks, build stacks or acquire
profiler locks while disabled, but it is not a zero-overhead build. In particular,
very short portable-interpreter calls can show a measurable regression.

```sh
# Whole-process CPU profile, including Go frames and Lua stack snapshots.
go tool pprof -http=127.0.0.1:8080 \
  'http://127.0.0.1:6060/debug/pprof/profile?seconds=10'

# Ordinary Go heap, unchanged.
go tool pprof -http=127.0.0.1:8080 \
  http://127.0.0.1:6060/debug/pprof/heap

# Lua allocations made during this window.
go tool pprof -http=127.0.0.1:8080 \
  'http://127.0.0.1:6060/debug/pprof/lua/allocs?seconds=10'

# The subset of those window allocations still live at the end.
go tool pprof -http=127.0.0.1:8080 \
  'http://127.0.0.1:6060/debug/pprof/lua/heap?seconds=10'
```

Select **View → Flame Graph** in pprof. The remaining standard Go pprof routes,
including goroutine, block, mutex and trace, are also available. Mount the handler
on `/debug/pprof/` when sharing an application mux. Importing this module also
imports `net/http/pprof`, with its normal default-mux registration.

## What the profiles measure

CPU samples and weights come from `runtime/pprof`; all native samples, Go frames
and mappings are retained. Each executing State publishes its Lua stack on its
own goroutine at VM safepoints, targeting a 1 ms refresh. The corresponding Lua
frames are added at the innermost VM boundary. They are **the latest snapshot,
not an asynchronous unwind at the exact CPU interrupt**. Short calls can be
missed; inlined JIT work belongs to its containing Lua function. Where Go records
JIT execution as `runtime._ExternalCode`, that native frame is retained. Go can
also record JIT code below its executable as an unmapped, unsymbolized address
followed by `runtime._System` (observed on Windows); both locations are retained
and receive the same snapshot annotation. Unrelated
Go work, GC and profiler overhead remain visible. Independent child goroutines
with inherited labels receive no Lua frames unless their native stack contains
a VM boundary (or one of Go's opaque external-code forms above).
Go does not distinguish JIT code from other opaque external code in those forms;
an independently spawned host goroutine that inherits a Lua label and executes
other foreign code can therefore be attributed to the inherited Lua snapshot.

The portable Go interpreter switches to its existing hooked interpreter only
while collecting. An already-running, unhooked pure-Go loop picks up a new
capture on its next VM entry or slow/host-call return; until then the native Go
samples remain present without Lua snapshots. Native assembly and JIT loops,
and already-hooked Go execution, can pick up a capture at their regular polls.

CPU collection shares Go's process-wide profiler, so it cannot overlap another
Go CPU capture. It does not pin goroutines to OS threads. Preserving existing
caller labels uses Go 1.27's private profiler-label entry points and layout;
compatibility must be rechecked when upgrading the Go toolchain.

Lua memory collection samples Arena object allocations, with an average interval
of 512 KiB. Exported counts and bytes are statistical estimates; bytes include
Arena size-class rounding. This is a separate view from the Go heap backing the
Arena, and the two must not be added together. `inuse_*` includes only allocations
sampled during the current window, not objects already alive when it began.
Closed States release their tracked allocations. Only one Lua memory window runs
at a time. Go/JIT metadata allocated outside the Arena appears in Go heap profiles.

## File capture and example

`StartCPUProfile(io.Writer)` / `StopCPUProfile()` capture without HTTP.
`StartMemoryProfile(rate)` / `MemoryProfile.Stop(io.Writer)` provide the Lua memory
window; rate `0` selects the default and `1` records every allocation.

```sh
go run ./examples/hotspots -jit -listen 127.0.0.1:6060
```

The example repeatedly executes Lua functions with distinct compute and allocation
hotspots. Omitting `-jit` uses the interpreter. Profile it through the same routes
as an application; no special profile labels or fabricated samples are supplied by
the example.
