//go:build (arm64 || amd64) && !purego && !moeluafloatnil && !moeluafaithful && !moeluaregcheck

//go:generate go run ../internal/gen/layoutgen

package vm

const asmDispatchEnabled = true

// asmPollInterval bounds how many backward edges or fast Lua-to-Lua calls execute inside
// the NOSPLIT Plan 9 interpreter loop before yielding briefly to Go for GC/preemption safepoints.
const asmPollInterval = 8192

const (
	asmExitDone   uint64 = 0
	asmExitPoll   uint64 = 1
	asmExitReload uint64 = 2
	asmExitCold   uint64 = 3
)

// asmExecCtx is a pointer-free execution context passed on the Go stack to the Plan 9
// direct-threaded bytecode interpreter. Every backing buffer referenced by uintptr here
// is strongly rooted by State, Thread, and boundProto in (*State).runAsm and never moves
// while the leaf assembly loop runs (all allocations exit via asmExitCold).
type asmExecCtx struct {
	regs       uintptr // +0:   &stack[base] (frame R[0])
	insns      uintptr // +8:   &bp.insns[0]
	consts     uintptr // +16:  &bp.consts[0]
	pagePtrs   uintptr // +24:  &s.arena.pagePtrs[0]
	largeSpans uintptr // +32:  &s.arena.largeSpans[0] (24B span descriptors)
	stack      uintptr // +40:  &th.stack[0]
	frames     uintptr // +48:  &th.frames[0]
	protos     uintptr // +56:  &s.protos[0]
	ic         uintptr // +64:  &bp.ic[0]
	icSlots    uintptr // +72:  &bp.icSlots[0]
	clUpvals   uintptr // +80:  &cl.upvals[0] (0 if nUpvals == 0)
	curBP      uintptr // +88:  uintptr(unsafe.Pointer(ev.bp))
	th         uintptr // +96:  uintptr(unsafe.Pointer(th))
	protoEpoch uint64  // +104: s.protoEpoch
	pc         int64   // +112: current instruction index
	poll       int64   // +120: countdown budget before asmExitPoll
	ci         int64   // +128: active frame index (th.nframe - 1)
	base       int64   // +136: active frame register base
	entryDepth int64   // +144: return when th.nframe <= entryDepth
	thSelf     uint32  // +152: th.self (arena.ObjRef)
	sqrtIdx    uint32  // +156: staticNative idx for math.sqrt (0 if unregistered)
	absIdx     uint32  // +160: staticNative idx for math.abs (0 if unregistered)
	_          uint32  // +164: pad -> 168B exact
}
