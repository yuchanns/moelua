package vm

import (
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/jit/execmem"
)

const (
	// jitEntryCold marks a protoIdx that has not yet been JIT-compiled.
	jitEntryCold uintptr = 0
	// jitEntrySkip marks a protoIdx that could not be compiled and should stay interpreted.
	jitEntrySkip uintptr = 1
	// jitCompileThreshold is the call count before compiling loop-free functions.
	// Functions containing backward branches or numeric/generic loops compile on first entry.
	jitCompileThreshold = 4
)

var (
	jitProbeOnce sync.Once
	jitProbeOK   bool
)

// jitRuntimeAvailable probes OS W^X executable page creation once on first opt-in so
// restricted environments (e.g. hardened containers or SELinux execmem denial) fall back
// cleanly to the Plan 9 / Go interpreter instead of failing mid-execution.
func jitRuntimeAvailable() bool {
	if !jitLayoutSupported || !execmem.Supported() {
		return false
	}
	jitProbeOnce.Do(func() {
		var retStub []byte
		switch runtime.GOARCH {
		case "arm64":
			retStub = []byte{0xc0, 0x03, 0x5f, 0xd6} // RET
		case "amd64":
			retStub = []byte{0xc3} // RET
		default:
			return
		}
		reg, err := execmem.Publish(retStub)
		if err != nil {
			return
		}
		reg.Free()
		jitProbeOK = true
	})
	return jitProbeOK
}

// JITSupported reports whether the native JIT backend is supported in this build.
// Note that OS security policies may still deny PROT_EXEC at runtime, in which case
// SetJITEnabled(true) gracefully falls back to the interpreter.
func JITSupported() bool {
	return jitLayoutSupported && execmem.Supported()
}

// jitCode owns one sealed RX executable code region and its per-PC native entry table.
// Tier-1 compiled code is state-independent and reference-counted across States via the
// shared code cache; Tier-2 code holds State-specific feedback (ShapeRefs/ProtoIdxs) and
// is owned exclusively by one State (refs == 1).
type jitCode struct {
	region    *execmem.Region
	pcEntries []uintptr
	refs      atomic.Int32
}

func newJITCode(reg *execmem.Region, entries []uintptr) *jitCode {
	c := &jitCode{
		region:    reg,
		pcEntries: entries,
	}
	c.refs.Store(1)
	return c
}

func (c *jitCode) retain() *jitCode {
	if c == nil {
		return nil
	}
	c.refs.Add(1)
	return c
}

func (c *jitCode) release() {
	if c == nil {
		return
	}
	if c.refs.Add(-1) == 0 {
		if c.region != nil {
			c.region.Free()
			c.region = nil
		}
		c.pcEntries = nil
	}
}

// jitFunc binds a compiled jitCode to one State's protoIdx slot.
type jitFunc struct {
	proto        *bytecode.Proto
	code         *jitCode
	pcEntries    []uintptr      // len == len(proto.Code); direct immutable view of code.pcEntries
	depShapes    []arena.ObjRef // Shape ObjRefs embedded in Tier-2 OpGuardShape guards
	depCallees   []uint32       // protoIdx values embedded in Tier-2 OpGuardCalleePro inlined callees
	tier         uint8          // 1 = baseline + static SSA loops (shareable); 2 = State-specific feedback
	hasFeedbackQ bool           // true when proto contains loops with GETFIELD/SETFIELD/CALL that benefit from Tier-2 feedback
}

const (
	jitStateHeaderBytes = int64(unsafe.Sizeof(jitState{}))
	jitSlotBytes        = int64(unsafe.Sizeof(uintptr(0)))*2 + int64(unsafe.Sizeof(uint16(0))) + int64(unsafe.Sizeof((*jitFunc)(nil)))
	jitFuncStructBytes  = int64(unsafe.Sizeof(jitFunc{}))
	jitCodeStructBytes  = int64(unsafe.Sizeof(jitCode{}))
)

func (f *jitFunc) hasDeps() bool {
	return len(f.depShapes) > 0 || len(f.depCallees) > 0
}

// ownedBytes returns the per-State Go/execmem bytes exclusively owned by f.
// Tier-1 jitCode is shared process-wide via globalJITCache, so a State only accounts
// its own *jitFunc descriptor; Tier-2 jitCode is exclusive to one State (refs == 1),
// so its executable region, PC table, and dependency lists are billed in full.
func (f *jitFunc) ownedBytes() int64 {
	if f == nil {
		return 0
	}
	n := jitFuncStructBytes
	if f.tier == 2 {
		if f.code != nil {
			n += jitCodeStructBytes + int64(cap(f.code.pcEntries))*int64(unsafe.Sizeof(uintptr(0)))
			if f.code.region != nil {
				n += int64(f.code.region.Size())
			}
		}
		n += int64(cap(f.depShapes)) * int64(unsafe.Sizeof(arena.ObjRef(0)))
		n += int64(cap(f.depCallees)) * int64(unsafe.Sizeof(uint32(0)))
	}
	return n
}

func (f *jitFunc) free() {
	if f == nil {
		return
	}
	if f.code != nil {
		f.code.release()
		f.code = nil
	}
	f.pcEntries = nil
	f.depShapes = nil
	f.depCallees = nil
	f.proto = nil
}

// jitState holds optional per-State JIT code regions and compilation tables.
// It stays nil unless a caller opts in via SetJITEnabled(true) / moelua.WithJIT(),
// keeping idle and noJIT States at zero extra memory and zero dispatch overhead.
type jitState struct {
	enabled       bool
	disableSIMD   bool       // optional toggle for scalar-vs-SIMD A/B benchmarking
	tier2DepCount int        // number of live Tier-2 jitFuncs with Shape/Callee GC dependencies
	metaBytes     int64      // exact State-owned JIT metadata + exclusive Tier-2 code bytes
	entries       []uintptr  // indexed by protoIdx: 0=cold, 1=skip, >=4096=pcEntries[0]
	pcTables      []uintptr  // indexed by protoIdx: &funcs[i].pcEntries[0] (0 if uncompiled)
	hotness       []uint16   // indexed by protoIdx: call count for loop-free functions & Tier-2 feedback trigger
	funcs         []*jitFunc // indexed by protoIdx
}

func (s *State) jitMetaBytes() int64 {
	if s.jit == nil {
		return 0
	}
	return s.jit.metaBytes
}

func (j *jitState) adjustMeta(s *State, delta int64) {
	if delta == 0 {
		return
	}
	j.metaBytes += delta
	if s != nil {
		s.mem.AdjustMetadata(delta)
	}
}

func (j *jitState) ensureIdx(s *State, idx uint32) bool {
	need := int(idx) + 1
	if need <= len(j.entries) {
		return true
	}
	newCap := max(need, len(j.entries)*2, 16)
	delta := int64(newCap-cap(j.entries)) * jitSlotBytes
	if s != nil && s.memLimit > 0 && !s.mem.CanFit(delta) {
		return false
	}
	growU := func(sl []uintptr) []uintptr {
		n := make([]uintptr, newCap)
		copy(n, sl)
		return n
	}
	j.entries = growU(j.entries)
	j.pcTables = growU(j.pcTables)
	nh := make([]uint16, newCap)
	copy(nh, j.hotness)
	j.hotness = nh
	nf := make([]*jitFunc, newCap)
	copy(nf, j.funcs)
	j.funcs = nf
	j.adjustMeta(s, delta)
	return true
}

func (j *jitState) invalidateProto(s *State, idx uint32) {
	if j == nil || int(idx) >= len(j.entries) {
		return
	}
	if f := j.funcs[idx]; f != nil {
		freed := f.ownedBytes()
		if f.hasDeps() && j.tier2DepCount > 0 {
			j.tier2DepCount--
		}
		f.free()
		j.funcs[idx] = nil
		j.adjustMeta(s, -freed)
	}
	j.entries[idx] = jitEntryCold
	j.pcTables[idx] = 0
	j.hotness[idx] = 0
}

func (j *jitState) shrinkTo(s *State, targetCap int) {
	if j == nil || len(j.entries) == 0 {
		return
	}
	if targetCap <= 0 {
		var freedFuncs int64
		for i, f := range j.funcs {
			if f != nil {
				freedFuncs += f.ownedBytes()
				f.free()
				j.funcs[i] = nil
			}
		}
		oldSlots := int64(cap(j.entries)) * jitSlotBytes
		j.tier2DepCount = 0
		j.entries = nil
		j.pcTables = nil
		j.hotness = nil
		j.funcs = nil
		j.adjustMeta(s, -(oldSlots + freedFuncs))
		return
	}
	if cap(j.entries) < 32 || targetCap >= cap(j.entries) {
		return
	}
	targetCap = max(targetCap, 16)
	var freedFuncs int64
	for i := targetCap; i < len(j.funcs); i++ {
		if f := j.funcs[i]; f != nil {
			freedFuncs += f.ownedBytes()
			if f.hasDeps() && j.tier2DepCount > 0 {
				j.tier2DepCount--
			}
			f.free()
			j.funcs[i] = nil
		}
	}
	oldCap := cap(j.entries)
	ne := make([]uintptr, targetCap)
	copy(ne, j.entries)
	np := make([]uintptr, targetCap)
	copy(np, j.pcTables)
	nh := make([]uint16, targetCap)
	copy(nh, j.hotness)
	nf := make([]*jitFunc, targetCap)
	copy(nf, j.funcs)
	j.entries = ne
	j.pcTables = np
	j.hotness = nh
	j.funcs = nf
	j.adjustMeta(s, int64(targetCap-oldCap)*jitSlotBytes-freedFuncs)
}

// invalidateTier2Deps invalidates any Tier-2 JIT function that embedded a Shape ObjRef or
// inlined callee protoIdx about to be reclaimed by GC. Called in gcPreSweep before any white
// object is freed so reused ObjRefs/protoIdxs can never match stale native guards.
func (j *jitState) invalidateTier2Deps(s *State, c *arena.Collector) {
	if j == nil || j.tier2DepCount <= 0 {
		return
	}
	for idx, f := range j.funcs {
		if f == nil || !f.hasDeps() {
			continue
		}
		stale := false
		for _, shRef := range f.depShapes {
			if c.IsWhite(shRef) {
				stale = true
				break
			}
		}
		if !stale {
			for _, calleeIdx := range f.depCallees {
				if int(calleeIdx) >= len(s.protos) || s.protos[calleeIdx] == nil || c.IsWhite(s.protos[calleeIdx].arenaRef) {
					stale = true
					break
				}
			}
		}
		if stale {
			j.invalidateProto(s, uint32(idx))
			if j.tier2DepCount <= 0 {
				return
			}
		}
	}
}

// invalidateCallersOf invalidates any Tier-2 JIT function that inlined calleeIdx.
func (j *jitState) invalidateCallersOf(s *State, calleeIdx uint32) {
	if j == nil || j.tier2DepCount <= 0 {
		return
	}
	for idx, f := range j.funcs {
		if f == nil || len(f.depCallees) == 0 {
			continue
		}
		if slices.Contains(f.depCallees, calleeIdx) {
			j.invalidateProto(s, uint32(idx))
			if j.tier2DepCount <= 0 {
				return
			}
		}
	}
}

func (j *jitState) close(s *State) {
	if j == nil {
		return
	}
	for i, f := range j.funcs {
		if f != nil {
			f.free()
			j.funcs[i] = nil
		}
	}
	j.tier2DepCount = 0
	j.entries = nil
	j.pcTables = nil
	j.hotness = nil
	j.funcs = nil
	j.enabled = false
	freed := j.metaBytes
	j.metaBytes = 0
	if s != nil && freed != 0 && !s.IsClosed() {
		s.mem.AdjustMetadata(-freed)
	}
}

// SetJITEnabled enables or disables the optional native JIT tier for this State.
// On unsupported platforms, -tags moeluanojit builds, or OS environments denying W^X
// executable memory, enabling JIT is a safe no-op that falls back to the interpreter.
func (s *State) SetJITEnabled(enabled bool) {
	if !enabled {
		if s.jit != nil {
			s.jit.enabled = false
		}
		return
	}
	if !jitRuntimeAvailable() {
		return
	}
	if s.jit == nil {
		if s.memLimit > 0 && !s.mem.CanFit(jitStateHeaderBytes) {
			return
		}
		s.jit = &jitState{metaBytes: jitStateHeaderBytes}
		s.mem.AdjustMetadata(jitStateHeaderBytes)
	}
	s.jit.enabled = true
}

// JITEnabled reports whether the native JIT tier is currently active on this State.
func (s *State) JITEnabled() bool {
	return s.jit != nil && s.jit.enabled
}

// SetJITSIMDEnabled controls whether the optimizing JIT auto-vectorizes eligible stride-1
// loops using ARM64 NEON / AMD64 SSE2 (enabled by default when JIT is enabled).
func (s *State) SetJITSIMDEnabled(enabled bool) {
	if s.jit == nil {
		if !enabled {
			if s.memLimit > 0 && !s.mem.CanFit(jitStateHeaderBytes) {
				return
			}
			s.jit = &jitState{disableSIMD: true, metaBytes: jitStateHeaderBytes}
			s.mem.AdjustMetadata(jitStateHeaderBytes)
		}
		return
	}
	s.jit.disableSIMD = !enabled
}

func (s *State) closeJIT() {
	if s.jit != nil {
		s.jit.close(s)
		s.jit = nil
	}
}
