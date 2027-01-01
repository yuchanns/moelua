package arena

import (
	"errors"
	"math"
	"math/bits"
	"unsafe"
)

// ErrGCStopped is returned when GC control is invoked while the collector is internally
// stopped (during GC work, a __gc finalizer, or State.Close teardown), matching PUC-Rio
// lapi.c:lua_gc returning -1 under GCSTPGC | GCSTPCLS.
var ErrGCStopped = errors.New("moelua: GC control unavailable while collector is internally stopped")

// GCState identifies the current phase of the incremental Lua 5.5.1 GC state machine
// (matching third_party/lua/lgc.h).
type GCState uint8

const (
	GCSPropagate GCState = iota
	GCSEnterAtomic
	GCSAtomic
	GCSSwpAllGC
	GCSSwpFinObj
	GCSSwpToBeFnz
	GCSSwpEnd
	GCSCallFin
	GCSPause
)

// GCMode identifies the active collection mode (matching KGC_INC / KGC_GENMINOR / KGC_GENMAJOR).
type GCMode uint8

const (
	ModeIncremental GCMode = iota
	ModeGenMinor
	ModeGenMajor
)

// WeakKind classifies a table's weak-reference mode during GC traversal.
type WeakKind uint8

const (
	WeakNone   WeakKind = iota
	WeakKeys            // ephemeron ('k')
	WeakValues          // weak values ('v')
	WeakAll             // weak keys and values ('kv')
)

// Lua 5.5.1 GC parameter indices (matching LUA_GCP*).
const (
	ParamMinorMul = iota
	ParamMajorMinor
	ParamMinorMajor
	ParamPause
	ParamStepMul
	ParamStepSize
	numGCParams
)

const (
	gcSweepMax = 20 // max objects swept per incremental singlestep (GCSWEEPMAX)
	cwuFin     = 10 // work units charged per finalizer invocation (CWUFIN)

	sweepListNone uint8 = iota
	sweepListAllGC
	sweepListFinObj
	sweepListToBeFnz
)

const (
	stepResAborted int64 = -4
	stepRes2Pause  int64 = -3
	stepResAtomic  int64 = -2
	stepRes2Minor  int64 = -1
)

// CodeGCParam encodes a GC parameter matching Lua 5.5.1 lobject.c:luaO_codeparam
// (4-bit exponent + 4-bit mantissa).
func CodeGCParam(p uint64) byte {
	const maxParam = (uint64(0x1F) << (0xF - 7 - 1)) * 100
	if p >= maxParam {
		return 0xFF
	}
	q := (p*128 + 99) / 100
	if q < 0x10 {
		return byte(q)
	}
	log := uint(bits.Len64(q) - 5)
	return byte(((q >> log) - 0x10) | (uint64(log+1) << 4))
}

// ApplyGCParam applies an encoded GC parameter to x matching Lua 5.5.1 lobject.c:luaO_applyparam.
func ApplyGCParam(p byte, x int64) int64 {
	if x <= 0 {
		return 0
	}
	m := int64(p & 0xF)
	e := int(p >> 4)
	if e > 0 {
		e--
		m += 0x10
	}
	e -= 7
	if e >= 0 {
		if x < (math.MaxInt64/0x1F)>>uint(e) {
			return (x * m) << uint(e)
		}
		return math.MaxInt64
	}
	sh := uint(-e)
	if x < math.MaxInt64/0x1F {
		return (x * m) >> sh
	}
	if (x >> sh) < math.MaxInt64/0x1F {
		return (x >> sh) * m
	}
	return math.MaxInt64
}

// Callbacks bridges object-layout-specific traversal, weak clearing, finalization,
// and cleanup into the generic Arena Lua 5.5.1 GC engine.
type Callbacks struct {
	// MarkRoots marks all root objects at the start of an incremental cycle and during atomic.
	MarkRoots func(c *Collector)

	// RemarkUpvalues re-marks captured values before traversing grayAgain.
	RemarkUpvalues func(c *Collector)

	// PreSweep optionally runs at the end of atomic() right after resurrection & weak-table
	// clearing and right before flipping currentWhite and sweeping. At this point every
	// surviving object (including resurrected finalizables and old-gen objects) is non-White
	// and every soon-to-be-freed object is White (ideal for pruning inline caches, shape
	// transition caches, and dead hash keys).
	PreSweep func(c *Collector)

	// AuxBytes optionally returns the number of auxiliary raw Arena bytes owned exclusively
	// by ref (e.g. a table's backing array/hash/slots or a thread's stack/frames) so
	// gcMarked and generational Old1 promotion accounting match Arena.AllocBytes().
	AuxBytes func(a *Arena, ref ObjRef) int64

	// Traverse marks outgoing ObjRefs from ref (which has already been popped from gray
	// and turned Black unless it is a thread or weak table). Returns work units (>= 1).
	Traverse func(c *Collector, ref ObjRef) int64

	// TraverseEphemeron propagates marks from non-white keys to values in an ephemeron table
	// and must report the table's remaining weak state via Collector.MarkEphemeron(ref, hasWW, hasClears).
	// dir alternates 0/1 across convergence passes. Returns true iff any value was marked.
	TraverseEphemeron func(c *Collector, ref ObjRef, dir int) bool

	// ClearByKeys clears entries with unmarked (non-string) keys from weak-k / all-weak table ref.
	ClearByKeys func(c *Collector, ref ObjRef)

	// ClearByValues clears entries with unmarked (non-string) values from weak-v / all-weak table ref.
	ClearByValues func(c *Collector, ref ObjRef)

	// IsThread reports whether ref is a coroutine/thread (threads remain gray on grayAgain
	// across generational cycles and are always re-traversed in atomic).
	IsThread func(ref ObjRef) bool

	// IsOpenUpval reports whether ref is an open upvalue (kept gray rather than black).
	IsOpenUpval func(ref ObjRef) bool

	// MarkLeaf optionally handles leaf objects (e.g. strings, 0-uvalue userdata, closed upvalues)
	// directly inside MarkObject without pushing them onto the gray stack. Return true if handled.
	MarkLeaf func(c *Collector, ref ObjRef) bool

	// FreeObject releases any auxiliary arena buffers, intern table entries, or GoRefs handles
	// owned by ref, and frees ref from the Arena. If nil, Collector calls a.Free(ref) directly.
	FreeObject func(a *Arena, ref ObjRef)

	// CanRunFinalizer optionally verifies before popping an entry from tobefnz that the VM
	// has sufficient C-call depth, CallFrames, and Lua stack slots (matching ldo.c:luaD_checkminstack).
	// Checked during normal/generational GC cycles; bypassed during FreeAll on State.Close.
	CanRunFinalizer func(c *Collector) bool

	// RunFinalizer invokes the __gc finalizer for ref (already moved back onto allgc with
	// MarkFinalized cleared). Returns true iff the running coroutine closed itself, aborting
	// remaining finalizer dispatch and leaving GCSTPGC set (matching lgc.c:GCTM longjmp).
	RunFinalizer func(c *Collector, ref ObjRef) bool

	// CheckSizes optionally shrinks internal tables (e.g. string intern table) at GCSswpend
	// when not in emergency mode.
	CheckSizes func(c *Collector)
}

// Collector implements PUC-Rio Lua 5.5.1's per-State incremental tri-color mark-sweep
// and generational minor/major garbage collector directly over a noscan Arena.
type Collector struct {
	arena  *Arena
	ledger *Ledger
	cb     Callbacks

	state         GCState
	mode          GCMode
	currentWhite  uint8
	running       bool
	inGC          bool
	gcStoppedByGC bool // PUC-Rio GCSTPGC: set during __gc, stays set if coroutine self-closes out of GCTM
	emergency     bool
	closing       bool
	freedAll      bool
	finDepth      uint16 // live call-stack nesting inside RunFinalizer (for re-entrant Close)

	// Intrusive GC object lists linked via GCHeader.Next (zero Go pointers).
	allgc   ObjRef
	finobj  ObjRef
	tobefnz ObjRef
	fixedgc ObjRef

	// Generational boundary cursors inside allgc and finobj (exact lgc.c layout).
	survival   ObjRef
	old1       ObjRef
	reallyold  ObjRef
	firstold1  ObjRef
	finobjsur  ObjRef
	finobjold1 ObjRef
	finobjrold ObjRef

	// Incremental sweep cursor (sweepPrev == NullRef points to list head).
	sweepList uint8
	sweepPrev ObjRef

	// Intrusive work lists, linked through WorkHeader.link.
	gray, grayAgain          ObjRef
	weak, allWeak, ephemeron ObjRef

	// Pacing and generational promotion accounting (exact lgc.c semantics).
	gcMarked     int64
	gcMajorMinor int64
	debt         int64
	debtThresh   int64
	params       [numGCParams]byte

	// Diagnostic counters for tests and observability.
	minorCycles uint64
	majorCycles uint64

	// Non-rooting per-object liveness tokens keyed by live ObjRef (allocated lazily only
	// when TrackLive is called, e.g. for non-string GC error objects in FormatError).
	liveTokens map[ObjRef]*LiveToken
}

// LiveToken tracks whether one specific Arena GC allocation is still live without
// rooting it. Alive flips to false when the Collector frees that allocation (even if
// its ObjRef slot is subsequently reused by a new object) or during FreeAll.
type LiveToken struct {
	alive bool
}

// Alive reports whether the tracked allocation has not been freed.
func (t *LiveToken) Alive() bool {
	return t != nil && t.alive
}

// TrackLive returns a non-rooting LiveToken for live GC object ref (or nil if ref is
// not currently live in this Collector's Arena).
func (c *Collector) TrackLive(ref ObjRef) *LiveToken {
	if c == nil || c.arena == nil || !c.arena.IsLive(ref) {
		return nil
	}
	if c.liveTokens == nil {
		c.liveTokens = make(map[ObjRef]*LiveToken, 4)
	}
	if tok := c.liveTokens[ref]; tok != nil {
		return tok
	}
	tok := &LiveToken{alive: true}
	c.liveTokens[ref] = tok
	c.arena.Header(ref).Mark |= MarkTracked
	return tok
}

//go:noinline
func (c *Collector) invalidateLiveToken(ref ObjRef) {
	if tok, ok := c.liveTokens[ref]; ok {
		tok.alive = false
		delete(c.liveTokens, ref)
	}
}

// NewCollector creates a Lua 5.5.1 Collector managing GC objects inside a.
func NewCollector(a *Arena, cb Callbacks) *Collector {
	return &Collector{
		arena:        a,
		cb:           cb,
		state:        GCSPause,
		mode:         ModeIncremental,
		currentWhite: MarkWhite0,
		running:      true,
		debtThresh:   9600,
		params: [numGCParams]byte{
			CodeGCParam(20),   // minormul
			CodeGCParam(50),   // majorminor
			CodeGCParam(70),   // minormajor
			CodeGCParam(250),  // pause
			CodeGCParam(200),  // stepmul
			CodeGCParam(9600), // stepsize
		},
	}
}

// State returns the current incremental GC state.
func (c *Collector) State() GCState { return c.state }

// Mode returns the current GC mode (ModeIncremental, ModeGenMinor, or ModeGenMajor).
func (c *Collector) Mode() GCMode { return c.mode }

// CurrentWhite returns the active white bit (MarkWhite0 or MarkWhite1).
func (c *Collector) CurrentWhite() uint8 { return c.currentWhite }

// OtherWhite returns the non-current (dead during sweep) white bit.
func (c *Collector) OtherWhite() uint8 { return c.currentWhite ^ MarkWhiteBits }

// IsInternallyStopped reports whether GC control is currently blocked because the
// collector is running GC work, a __gc finalizer (or coroutine self-close out of __gc),
// or State.Close teardown (matching PUC-Rio lapi.c:1175 GCSTPGC | GCSTPCLS).
func (c *Collector) IsInternallyStopped() bool {
	return c.inGC || c.gcStoppedByGC || c.closing
}

// IsRunning reports whether user-controlled automatic GC steps are enabled
// (matching !(gcstp & GCSTPUSR); callers check IsInternallyStopped separately).
func (c *Collector) IsRunning() bool { return c.running }

// Stop pauses automatic GC steps (matching lapi.c:LUA_GCSTOP).
// Returns ErrGCStopped without mutating state when internally stopped.
func (c *Collector) Stop() error {
	if c.IsInternallyStopped() {
		return ErrGCStopped
	}
	c.running = false
	return nil
}

// Restart resumes automatic GC steps and resets pacing debt to 0 (matching lapi.c:LUA_GCRESTART).
// Returns ErrGCStopped without mutating state when internally stopped.
func (c *Collector) Restart() error {
	if c.IsInternallyStopped() {
		return ErrGCStopped
	}
	c.setDebtTarget(0)
	c.running = true
	return nil
}

// InGC reports whether the collector is currently inside a GC step or full cycle.
func (c *Collector) InGC() bool { return c.inGC }

// IsEmergency reports whether the collector is currently inside an emergency GC cycle.
func (c *Collector) IsEmergency() bool { return c.emergency }

// InFinalizer reports whether a __gc finalizer callback is currently on the call stack.
func (c *Collector) InFinalizer() bool { return c.finDepth > 0 }

// IsClosing reports whether FreeAll has begun shutting down this Collector.
func (c *Collector) IsClosing() bool { return c.closing }

// ClearFinalizerGCStop clears the internal GCSTPGC bit after a __gc finalizer call returns
// and before luaE_warnerror emits finalizer-error warnings (matching PUC-Rio lgc.c:987).
// During State.Close teardown, c.closing remains true so GC control stays blocked.
func (c *Collector) ClearFinalizerGCStop() {
	c.gcStoppedByGC = false
}

// CollectorSnapshot captures the intrusive GC list heads of a quiescent Collector
// (in GCSPause, ModeIncremental) so a cloned Arena snapshot can initialize its Collector
// with zero pointer relocation or list reconstruction.
type CollectorSnapshot struct {
	AllGC        ObjRef
	FinObj       ObjRef
	FixedGC      ObjRef
	CurrentWhite uint8
}

// Snapshot returns the current intrusive list heads for template cloning.
func (c *Collector) Snapshot() CollectorSnapshot {
	return CollectorSnapshot{
		AllGC:        c.allgc,
		FinObj:       c.finobj,
		FixedGC:      c.fixedgc,
		CurrentWhite: c.currentWhite,
	}
}

// UnlinkAllGC removes every object matching pred from c.allgc.
// Callers must invoke this only while c is quiescent in GCSPause/ModeIncremental
// (e.g. during Template finalization).
func (c *Collector) UnlinkAllGC(pred func(ObjRef) bool) {
	var prev ObjRef
	a := c.arena
	for cur := c.allgc; cur != NullRef; {
		hdr := a.Header(cur)
		next := hdr.Next
		if pred(cur) {
			if prev == NullRef {
				c.allgc = next
			} else {
				a.Header(prev).Next = next
			}
			hdr.Next = NullRef
		} else {
			prev = cur
		}
		cur = next
	}
}

// RestoreSnapshot initializes a fresh Collector from a cloned Arena's template snapshot.
func (c *Collector) RestoreSnapshot(snap CollectorSnapshot) {
	c.allgc = snap.AllGC
	c.finobj = snap.FinObj
	c.fixedgc = snap.FixedGC
	c.tobefnz = NullRef
	c.currentWhite = snap.CurrentWhite
	if c.currentWhite != MarkWhite0 && c.currentWhite != MarkWhite1 {
		c.currentWhite = MarkWhite0
	}
	c.state = GCSPause
	c.mode = ModeIncremental
	c.gcStoppedByGC = false
	c.finDepth = 0
	c.closing = false
	c.freedAll = false
	c.survival, c.old1, c.reallyold, c.firstold1 = NullRef, NullRef, NullRef, NullRef
	c.finobjsur, c.finobjold1, c.finobjrold = NullRef, NullRef, NullRef
	c.sweepList = sweepListNone
	c.sweepPrev = NullRef
	c.clearGrayLists()
	c.gcMarked = c.liveBytes()
	c.gcMajorMinor = c.gcMarked
	c.setPause()
}

func (c *Collector) totalBytes() int64 {
	if c.ledger != nil {
		return c.ledger.GCBytes()
	}
	return c.arena.AllocBytes()
}

func (c *Collector) liveBytes() int64 {
	if c.ledger != nil {
		return c.ledger.Live()
	}
	return c.arena.AllocBytes()
}

// IsWhite reports whether ref is currently white (unmarked / dead during atomic weak clearing & PreSweep).
func (c *Collector) IsWhite(ref ObjRef) bool {
	return ref != NullRef && AsFast[GCHeader](c.arena, ref).IsWhite()
}

// MinorCycles returns the total number of generational minor collections completed.
func (c *Collector) MinorCycles() uint64 { return c.minorCycles }

// MajorCycles returns the total number of full/incremental atomic cycles completed.
func (c *Collector) MajorCycles() uint64 { return c.majorCycles }

// MarkedBytes returns bytes marked in the last/current cycle (or added old bytes in minor mode).
func (c *Collector) MarkedBytes() int64 { return c.gcMarked }

// SetParam reads (update == false) or updates (update == true) GC parameter idx,
// returning the previous decoded value (matching Lua 5.5 lua_gc(LUA_GCPARAM)) or
// ErrGCStopped when internally stopped. Callers must pass a valid 0 <= idx < numGCParams.
func (c *Collector) SetParam(idx int, val uint64, update bool) (uint64, error) {
	if c.IsInternallyStopped() {
		return 0, ErrGCStopped
	}
	prev := uint64(ApplyGCParam(c.params[idx], 100))
	if update {
		c.params[idx] = CodeGCParam(val)
	}
	return prev, nil
}

// AddDebt records bytes of allocation/growth debt toward the next automatic GC step.
func (c *Collector) AddDebt(bytes int64) {
	if bytes > 0 {
		if c.debt <= math.MaxInt64-bytes {
			c.debt += bytes
		} else {
			c.debt = math.MaxInt64
		}
	}
}

// AdjustDebt applies a signed allocation/reallocation/free byte delta to GC pacing debt
// (matching third_party/lua/lmem.c:154,187,212). Positive deltas advance toward the next
// automatic GC step; negative deltas credit freed bytes back.
func (c *Collector) AdjustDebt(delta int64) {
	next := c.debt + delta
	if (delta >= 0) == (next >= c.debt) {
		c.debt = next
	} else if delta > 0 {
		c.debt = math.MaxInt64
	} else {
		c.debt = math.MinInt64
	}
}

// NeedsStep reports whether automatic GC pacing is due at an official Lua allocation
// safepoint (matching lgc.h:luaC_condGC). When stopped by the user, Step resets debt
// to 20000 bytes once per 20000 bytes allocated (matching lgc.c:1744-1745).
func (c *Collector) NeedsStep() bool {
	return c.debt >= c.debtThresh && !c.inGC && !c.gcStoppedByGC && !c.closing
}

func (c *Collector) setDebtTarget(target int64) {
	if target < 0 {
		target = 0
	}
	c.debt = 0
	c.debtThresh = target
}

func (c *Collector) keepInvariant() bool {
	return c.state <= GCSAtomic
}

func (c *Collector) isSweepPhase() bool {
	return c.state >= GCSSwpAllGC && c.state <= GCSSwpEnd
}

// Alloc allocates a zeroed GC-managed object of at least size bytes in the Arena,
// initializes its GCHeader with currentWhite and AgeNew, links it onto allgc, and records debt.
// Objects not handled by MarkLeaf must start with WorkHeader.
func (c *Collector) Alloc(size int, kind uint8) (ObjRef, error) {
	if size < int(unsafe.Sizeof(GCHeader{})) || size > MaxAllocSize {
		return NullRef, ErrOutOfMemory
	}
	cls, need := SizeClassFor(size)
	ref, err := c.arena.allocClass(size, cls, need, true)
	if err != nil {
		return NullRef, err
	}
	// Read c.currentWhite AFTER allocClass so an emergency GC triggered inside
	// allocation cannot leave a stale white bit on the newly allocated object.
	return c.linkNewGCObject(ref, AsFast[GCHeader](c.arena, ref), cls, need, kind), nil
}

// AllocInTx allocates a zeroed GC-managed object inside an active ReserveTx,
// linking it onto allgc with the fresh post-allocation currentWhite.
func (c *Collector) AllocInTx(tx *ReserveTx, size int, kind uint8) (ObjRef, error) {
	if size < int(unsafe.Sizeof(GCHeader{})) || size > MaxAllocSize {
		return NullRef, ErrOutOfMemory
	}
	ref, err := c.arena.AllocInTx(tx, size, true)
	if err != nil {
		return NullRef, err
	}
	return c.LinkNewGCObject(ref, size, kind), nil
}

// LinkNewGCObject initializes hdr on an already-allocated zeroed Arena object and links
// it onto allgc with the current post-allocation white bit and AgeNew.
func (c *Collector) LinkNewGCObject(ref ObjRef, size int, kind uint8) ObjRef {
	cls, need := SizeClassFor(size)
	return c.linkNewGCObject(ref, AsFast[GCHeader](c.arena, ref), cls, need, kind)
}

func (c *Collector) linkNewGCObject(ref ObjRef, hdr *GCHeader, cls uint8, need int, kind uint8) ObjRef {
	hdr.Kind = kind
	hdr.Class = cls
	hdr.Mark = (c.currentWhite & MarkWhiteBits) | (AgeNew << AgeShift)
	hdr.Next = c.allgc
	c.allgc = ref
	if c.arena.ledger == nil {
		c.AddDebt(int64(need))
	}
	return ref
}

// Fix moves the most recently allocated object (must be at the head of allgc) onto fixedgc
// so it is never swept until FreeAll() (matching luaC_fix).
func (c *Collector) Fix(ref ObjRef) {
	if ref == NullRef || c.allgc != ref {
		return
	}
	hdr := c.arena.Header(ref)
	c.allgc = hdr.Next
	hdr.SetGray()
	hdr.SetAge(AgeOld)
	hdr.Next = c.fixedgc
	c.fixedgc = ref
}

// MarkObject reports whether it marked a previously white object.
func (c *Collector) MarkObject(ref ObjRef) bool {
	if !c.IsWhite(ref) {
		return false
	}
	c.reallyMarkObject(ref)
	return true
}

func (c *Collector) work(ref ObjRef) *WorkHeader {
	return AsFast[WorkHeader](c.arena, ref)
}

func (c *Collector) link(ref ObjRef, head *ObjRef) {
	obj := c.work(ref)
	obj.SetGray()
	obj.link, *head = *head, ref
}

func (c *Collector) reallyMarkObject(ref ObjRef) {
	hdr := c.arena.Header(ref)
	c.gcMarked += int64(c.arena.SlotSize(ref))
	if c.cb.AuxBytes != nil {
		if aux := c.cb.AuxBytes(c.arena, ref); aux > 0 {
			c.gcMarked += aux
		}
	}
	if c.cb.MarkLeaf != nil && c.cb.MarkLeaf(c, ref) {
		if c.cb.IsOpenUpval != nil && c.cb.IsOpenUpval(ref) {
			hdr.SetGray()
		} else {
			hdr.SetBlack()
		}
		return
	}
	c.link(ref, &c.gray)
}

// A weak table or thread may have already linked itself during traversal.
// Only objects still black need generational processing.
func (c *Collector) finishTraversal(ref ObjRef, obj *WorkHeader) {
	if !obj.IsBlack() {
		return
	}
	switch obj.Age() {
	case AgeTouched1:
		c.link(ref, &c.grayAgain)
	case AgeTouched2:
		obj.SetAge(AgeOld)
	}
}

// MarkGrayAgain transitions a black object back to gray and places it on grayAgain
// (used by Traverse for threads or tables requiring re-traversal in atomic).
func (c *Collector) MarkGrayAgain(ref ObjRef) {
	if ref == NullRef {
		return
	}
	hdr := c.arena.Header(ref)
	if hdr.IsGray() {
		return
	}
	c.link(ref, &c.grayAgain)
}

// MarkWeakValues links a weak-value table to the appropriate list after traversing its keys
// (matching lgc.c:traverseweakvalue).
func (c *Collector) MarkWeakValues(ref ObjRef, hasClears bool) {
	if ref == NullRef {
		return
	}
	if c.state == GCSPropagate {
		c.MarkGrayAgain(ref)
	} else if hasClears {
		c.link(ref, &c.weak)
	}
}

// MarkEphemeron links an ephemeron (weak-key) table to the appropriate list after traversal
// (matching lgc.c:traverseephemeron).
func (c *Collector) MarkEphemeron(ref ObjRef, hasWW, hasClears bool) {
	if ref == NullRef {
		return
	}
	if c.state == GCSPropagate {
		c.MarkGrayAgain(ref)
	} else if hasWW {
		c.link(ref, &c.ephemeron)
	} else if hasClears {
		c.link(ref, &c.allWeak)
	}
}

// MarkAllWeak links a weak-key+weak-value table to the appropriate list (matching lgc.c:traversetable case 3).
func (c *Collector) MarkAllWeak(ref ObjRef) {
	if ref == NullRef {
		return
	}
	if c.state == GCSPropagate {
		c.MarkGrayAgain(ref)
	} else {
		c.link(ref, &c.allWeak)
	}
}

// Barrier preserves the marking and generational invariants when a black
// parent acquires a live child (lgc.c:luaC_barrier_). Callers already hold
// the parent header and must check its color before calling.
func (c *Collector) Barrier(parent *GCHeader, child ObjRef) {
	ch := AsFast[GCHeader](c.arena, child)
	if !ch.IsWhite() {
		return
	}
	if c.keepInvariant() {
		c.reallyMarkObject(child)
		if parent.IsOld() {
			ch.SetAge(AgeOld0)
		}
	} else if c.mode != ModeGenMinor {
		parent.SetWhite(c.currentWhite)
	}
}

// BarrierBack implements the backward write barrier for tables (matching luaC_barrierback_):
// call whenever a black table is mutated to store a white key or value.
func (c *Collector) BarrierBack(tbl ObjRef) {
	if tbl == NullRef {
		return
	}
	hdr := c.arena.Header(tbl)
	if !hdr.IsBlack() {
		return
	}
	if hdr.Age() == AgeTouched2 {
		// Already present in grayAgain; paint gray to mark touched in this cycle.
		hdr.SetGray()
	} else {
		c.link(tbl, &c.grayAgain)
	}
	if hdr.IsOld() {
		hdr.SetAge(AgeTouched1)
	}
}

// RegisterFinalizer marks ref for __gc finalization and moves it from allgc to finobj
// (matching luaC_checkfinalizer). Preserves strict LIFO order and generational cursors.
func (c *Collector) RegisterFinalizer(ref ObjRef) {
	if ref == NullRef || c.closing {
		return
	}
	hdr := c.arena.Header(ref)
	if hdr.IsFinalized() {
		return
	}
	if c.isSweepPhase() {
		hdr.SetWhite(c.currentWhite)
		hdr.SetAge(AgeNew)
	} else {
		c.correctAllGCPointers(ref, hdr.Next)
	}

	// Unlink ref from allgc.
	var prev ObjRef
	found := false
	for cur := c.allgc; cur != NullRef; {
		if cur == ref {
			found = true
			break
		}
		prev = cur
		cur = c.arena.Header(cur).Next
	}
	if !found {
		return
	}
	if c.sweepList == sweepListAllGC && c.sweepPrev == ref {
		// Advance sweep past ref before unlinking it so incremental sweep stays anchored.
		c.sweepPrev = prev
	}
	if prev == NullRef {
		c.allgc = hdr.Next
	} else {
		c.arena.Header(prev).Next = hdr.Next
	}
	hdr.Next = c.finobj
	c.finobj = ref
	hdr.SetFinalized()
}

func (c *Collector) correctAllGCPointers(removed, next ObjRef) {
	if c.survival == removed {
		c.survival = next
	}
	if c.old1 == removed {
		c.old1 = next
	}
	if c.reallyold == removed {
		c.reallyold = next
	}
	if c.firstold1 == removed {
		c.firstold1 = next
	}
}

func (c *Collector) freeObj(ref ObjRef) {
	if c.liveTokens != nil && c.arena.Header(ref).Mark&MarkTracked != 0 {
		c.invalidateLiveToken(ref)
	}
	if c.cb.FreeObject != nil {
		c.cb.FreeObject(c.arena, ref)
		return
	}
	c.arena.Free(ref)
}

func (c *Collector) clearGrayLists() {
	c.gray, c.grayAgain = NullRef, NullRef
	c.weak, c.allWeak, c.ephemeron = NullRef, NullRef, NullRef
}

func (c *Collector) restartCollection(markExtra func(*Collector)) {
	c.clearGrayLists()
	c.gcMarked = 0
	if c.cb.MarkRoots != nil {
		c.cb.MarkRoots(c)
	}
	if markExtra != nil {
		markExtra(c)
	}
	c.markBeingFnz()
}

func (c *Collector) propagateOne() int64 {
	ref := c.gray
	hdr := c.work(ref)
	c.gray = hdr.link
	hdr.SetBlack()
	var work int64 = 1
	if c.cb.Traverse != nil {
		if w := c.cb.Traverse(c, ref); w > 0 {
			work = w
		}
	}
	c.finishTraversal(ref, hdr)
	return work
}

func (c *Collector) propagateAll() {
	for c.gray != NullRef {
		c.propagateOne()
	}
}

func (c *Collector) convergeEphemerons() {
	for dir := 0; c.ephemeron != NullRef; dir ^= 1 {
		list := c.ephemeron
		c.ephemeron = NullRef
		changed := false
		for list != NullRef {
			ref := list
			obj := c.work(ref)
			list = obj.link
			obj.SetBlack()
			marked := c.cb.TraverseEphemeron(c, ref, dir)
			c.finishTraversal(ref, obj)
			if marked {
				changed = true
				c.propagateAll()
			}
		}
		if !changed {
			return
		}
	}
}

func (c *Collector) separateToBeFnz(all bool) {
	// Find tail of tobefnz to append newly separated objects while preserving LIFO order.
	var tail ObjRef
	for cur := c.tobefnz; cur != NullRef; cur = c.arena.Header(cur).Next {
		tail = cur
	}
	limit := c.finobjold1
	if all {
		limit = NullRef
	}
	var prev ObjRef
	cur := c.finobj
	for cur != limit && cur != NullRef {
		hdr := c.arena.Header(cur)
		next := hdr.Next
		if !all && !hdr.IsWhite() {
			prev = cur
			cur = next
			continue
		}
		if cur == c.finobjsur {
			c.finobjsur = next
		}
		if cur == c.finobjold1 {
			c.finobjold1 = next
		}
		if cur == c.finobjrold {
			c.finobjrold = next
		}
		if prev == NullRef {
			c.finobj = next
		} else {
			c.arena.Header(prev).Next = next
		}
		hdr.Next = NullRef
		if tail == NullRef {
			c.tobefnz = cur
		} else {
			c.arena.Header(tail).Next = cur
		}
		tail = cur
		cur = next
	}
}

func (c *Collector) markBeingFnz() {
	for cur := c.tobefnz; cur != NullRef; cur = c.arena.Header(cur).Next {
		c.MarkObject(cur)
	}
}

func (c *Collector) clearWeak(head, stop ObjRef, clearTable func(*Collector, ObjRef)) {
	if clearTable == nil {
		return
	}
	for ref := head; ref != stop; ref = c.work(ref).link {
		clearTable(c, ref)
	}
}

func (c *Collector) atomic(markExtra func(*Collector)) {
	pending := c.grayAgain
	c.grayAgain = NullRef
	c.state = GCSAtomic
	if c.cb.MarkRoots != nil {
		c.cb.MarkRoots(c)
	}
	if markExtra != nil {
		markExtra(c)
	}
	c.propagateAll()
	if c.cb.RemarkUpvalues != nil {
		c.cb.RemarkUpvalues(c)
		c.propagateAll()
	}

	c.gray = pending
	c.propagateAll()
	c.convergeEphemerons()
	c.clearWeak(c.weak, NullRef, c.cb.ClearByValues)
	c.clearWeak(c.allWeak, NullRef, c.cb.ClearByValues)

	// Finalizers can resurrect objects and expose additional weak tables.
	// Save the heads so the second pass stops at the original tables.
	origWeak, origAll := c.weak, c.allWeak
	c.separateToBeFnz(false)
	c.markBeingFnz()
	c.propagateAll()
	c.convergeEphemerons()
	c.clearWeak(c.ephemeron, NullRef, c.cb.ClearByKeys)
	c.clearWeak(c.allWeak, NullRef, c.cb.ClearByKeys)
	c.clearWeak(c.weak, origWeak, c.cb.ClearByValues)
	c.clearWeak(c.allWeak, origAll, c.cb.ClearByValues)
	if c.cb.PreSweep != nil {
		c.cb.PreSweep(c)
	}

	// Flip current white for the upcoming sweep phase.
	c.currentWhite = c.OtherWhite()
	c.majorCycles++
}

func (c *Collector) listHeadPtr(listID uint8) *ObjRef {
	switch listID {
	case sweepListAllGC:
		return &c.allgc
	case sweepListFinObj:
		return &c.finobj
	case sweepListToBeFnz:
		return &c.tobefnz
	default:
		return nil
	}
}

func (c *Collector) sweepNextPtr(listID uint8, prev ObjRef) *ObjRef {
	if prev == NullRef {
		return c.listHeadPtr(listID)
	}
	return &c.arena.Header(prev).Next
}

// sweepListStep sweeps at most count objects starting at (listID, prev).
// Returns (nextPrev, done). When done is true, the entire list has been swept.
func (c *Collector) sweepListStep(listID uint8, prev ObjRef, count int) (ObjRef, bool) {
	ow := c.OtherWhite()
	cw := c.currentWhite
	for count > 0 {
		ptr := c.sweepNextPtr(listID, prev)
		if ptr == nil || *ptr == NullRef {
			return NullRef, true
		}
		cur := *ptr
		hdr := c.arena.Header(cur)
		if hdr.IsDead(ow) {
			*ptr = hdr.Next
			c.freeObj(cur)
		} else {
			hdr.SetWhite(cw)
			hdr.SetAge(AgeNew)
			prev = cur
		}
		count--
	}
	ptr := c.sweepNextPtr(listID, prev)
	if ptr == nil || *ptr == NullRef {
		return NullRef, true
	}
	return prev, false
}

// sweepToLive sweeps elements from the head of listID until a live element becomes sweepPrev
// (or the list empties), matching lgc.c:sweeptolive so objects allocated during sweep are not revisited.
func (c *Collector) sweepToLive(listID uint8) {
	c.sweepList = listID
	c.sweepPrev = NullRef
	for {
		prev, done := c.sweepListStep(listID, c.sweepPrev, 1)
		if done {
			c.sweepList = sweepListNone
			c.sweepPrev = NullRef
			return
		}
		if prev != NullRef {
			c.sweepPrev = prev
			return
		}
	}
}

func (c *Collector) enterSweep() {
	c.state = GCSSwpAllGC
	c.sweepToLive(sweepListAllGC)
}

func (c *Collector) sweepStep(nextState GCState, nextList uint8, fast bool) {
	if c.sweepList != sweepListNone {
		limit := gcSweepMax
		if fast {
			limit = math.MaxInt
		}
		prev, done := c.sweepListStep(c.sweepList, c.sweepPrev, limit)
		if done {
			c.sweepList = sweepListNone
			c.sweepPrev = NullRef
		} else {
			c.sweepPrev = prev
		}
		return
	}
	c.state = nextState
	if nextList != sweepListNone {
		c.sweepList = nextList
		c.sweepPrev = NullRef
	}
}

func (c *Collector) popFinalizer() ObjRef {
	ref := c.tobefnz
	hdr := c.arena.Header(ref)
	c.tobefnz = hdr.Next
	hdr.Next = c.allgc
	c.allgc = ref
	hdr.ClearFinalized()
	if c.isSweepPhase() {
		hdr.SetWhite(c.currentWhite)
		hdr.SetAge(AgeNew)
	} else if hdr.Age() == AgeOld1 {
		c.firstold1 = ref
	}
	return ref
}

func (c *Collector) runOneFinalizer() bool {
	ref := c.popFinalizer()
	if c.cb.RunFinalizer != nil {
		savedInGC := c.inGC
		savedGCStop := c.gcStoppedByGC
		c.inGC = false
		c.gcStoppedByGC = true
		c.finDepth++
		aborted := c.cb.RunFinalizer(c, ref)
		c.finDepth--
		c.inGC = savedInGC
		if !aborted {
			c.gcStoppedByGC = savedGCStop
		}
		return aborted
	}
	return false
}

func (c *Collector) callAllPendingFinalizers() bool {
	for c.tobefnz != NullRef && !c.emergency {
		if c.runOneFinalizer() {
			return true
		}
	}
	return false
}

// --- Generational collector (exact Lua 5.5.1 lgc.c) ---

var genNextAge = [...]uint8{
	AgeNew:      AgeSurvival,
	AgeSurvival: AgeOld1,
	AgeOld0:     AgeOld1,
	AgeOld1:     AgeOld,
	AgeOld:      AgeOld,
	AgeTouched1: AgeTouched1,
	AgeTouched2: AgeTouched2,
}

func (c *Collector) sweep2Old(head *ObjRef) {
	var prev ObjRef
	for {
		var cur ObjRef
		if prev == NullRef {
			cur = *head
		} else {
			cur = c.arena.Header(prev).Next
		}
		if cur == NullRef {
			return
		}
		hdr := c.arena.Header(cur)
		if hdr.IsWhite() {
			if prev == NullRef {
				*head = hdr.Next
			} else {
				c.arena.Header(prev).Next = hdr.Next
			}
			c.freeObj(cur)
			continue
		}
		hdr.SetAge(AgeOld)
		if c.cb.IsThread != nil && c.cb.IsThread(cur) {
			c.link(cur, &c.grayAgain)
		} else if c.cb.IsOpenUpval != nil && c.cb.IsOpenUpval(cur) {
			hdr.SetGray()
		} else {
			hdr.SetBlack()
		}
		prev = cur
	}
}

// sweepGen sweeps objects in [start..limit) for generational minor mode.
// Returns the prev ObjRef pointing to the slot holding limit (NullRef means *head).
func (c *Collector) sweepGen(head *ObjRef, startPrev ObjRef, limit ObjRef, firstOld1 *ObjRef, addedOld *int64) ObjRef {
	prev := startPrev
	cw := c.currentWhite
	for {
		var cur ObjRef
		if prev == NullRef {
			cur = *head
		} else {
			cur = c.arena.Header(prev).Next
		}
		if cur == limit || cur == NullRef {
			return prev
		}
		hdr := c.arena.Header(cur)
		if hdr.IsWhite() {
			if prev == NullRef {
				*head = hdr.Next
			} else {
				c.arena.Header(prev).Next = hdr.Next
			}
			c.freeObj(cur)
			continue
		}
		age := hdr.Age()
		if age == AgeNew {
			hdr.SetWhite(cw)
			hdr.SetAge(AgeSurvival)
		} else {
			nextAge := genNextAge[age]
			hdr.SetAge(nextAge)
			if nextAge == AgeOld1 {
				*addedOld += int64(c.arena.SlotSize(cur))
				if c.cb.AuxBytes != nil {
					if aux := c.cb.AuxBytes(c.arena, cur); aux > 0 {
						*addedOld += aux
					}
				}
				if firstOld1 != nil && *firstOld1 == NullRef {
					*firstOld1 = cur
				}
			}
		}
		prev = cur
	}
}

func (c *Collector) nextOf(head ObjRef, prev ObjRef) ObjRef {
	if prev == NullRef {
		return head
	}
	return c.arena.Header(prev).Next
}

func (c *Collector) correctGrayLists() {
	// Stitch the survivors together in Lua's list order. The tail always
	// points to the link that will receive the next survivor.
	tail := &c.grayAgain
	for _, head := range [...]ObjRef{c.grayAgain, c.weak, c.allWeak, c.ephemeron} {
		for ref := head; ref != NullRef; {
			obj := c.work(ref)
			next := obj.link
			switch {
			case obj.IsWhite():
			case obj.Age() == AgeTouched1:
				obj.SetBlack()
				obj.SetAge(AgeTouched2)
				*tail, tail = ref, &obj.link
			case c.cb.IsThread != nil && c.cb.IsThread(ref):
				*tail, tail = ref, &obj.link
			default:
				if obj.Age() == AgeTouched2 {
					obj.SetAge(AgeOld)
				}
				obj.SetBlack()
			}
			ref = next
		}
	}
	*tail = NullRef
	c.weak, c.allWeak, c.ephemeron = NullRef, NullRef, NullRef
}

func (c *Collector) markOld(from, to ObjRef) {
	for cur := from; cur != to && cur != NullRef; cur = c.arena.Header(cur).Next {
		hdr := c.arena.Header(cur)
		if hdr.Age() == AgeOld1 {
			hdr.SetAge(AgeOld)
			if hdr.IsBlack() {
				c.reallyMarkObject(cur)
			}
		}
	}
}

func (c *Collector) canRunFinalizer() bool {
	return c.cb.CanRunFinalizer == nil || c.cb.CanRunFinalizer(c)
}

func (c *Collector) finishGenCycle() bool {
	c.correctGrayLists()
	if !c.emergency && c.cb.CheckSizes != nil {
		c.cb.CheckSizes(c)
	}
	c.state = GCSPropagate
	if c.tobefnz != NullRef && !c.emergency && c.canRunFinalizer() {
		return c.callAllPendingFinalizers()
	}
	return false
}

func (c *Collector) minor2Inc(kind GCMode) {
	c.gcMajorMinor = c.gcMarked
	c.mode = kind
	c.reallyold, c.old1, c.survival, c.firstold1 = NullRef, NullRef, NullRef, NullRef
	c.finobjrold, c.finobjold1, c.finobjsur = NullRef, NullRef, NullRef
	c.enterSweep()
	c.setDebtTarget(ApplyGCParam(c.params[ParamStepSize], 100))
}

func (c *Collector) checkMinorMajor() bool {
	if c.params[ParamMinorMajor] == 0 {
		return false // special case: minormajor == 0 disables automatic major collections
	}
	limit := ApplyGCParam(c.params[ParamMinorMajor], c.gcMajorMinor)
	if limit == 0 {
		return c.gcMarked > 0
	}
	return c.gcMarked >= limit
}

func (c *Collector) checkMajorMinor() int64 {
	if c.mode == ModeGenMajor {
		numBytes := c.totalBytes()
		addedBytes := numBytes - c.gcMajorMinor
		limit := ApplyGCParam(c.params[ParamMajorMinor], addedBytes)
		toBeCollected := numBytes - c.gcMarked
		if toBeCollected > limit {
			if c.atomic2Gen() {
				return stepResAborted
			}
			c.setMinorDebt()
			return stepRes2Minor
		}
	}
	c.gcMajorMinor = c.gcMarked
	return 0
}

func (c *Collector) setMinorDebt() {
	target := ApplyGCParam(c.params[ParamMinorMul], c.gcMajorMinor)
	if target == 0 && c.params[ParamMinorMul] != 0 {
		target = ApplyGCParam(c.params[ParamStepSize], 100)
	}
	c.setDebtTarget(target)
}

func (c *Collector) setPause() {
	threshold := ApplyGCParam(c.params[ParamPause], c.gcMarked)
	wait := threshold - c.totalBytes()
	if wait < 0 {
		wait = 0
	}
	c.setDebtTarget(wait)
}

func (c *Collector) atomic2Gen() bool {
	c.clearGrayLists()
	c.state = GCSSwpAllGC
	c.sweep2Old(&c.allgc)
	c.reallyold = c.allgc
	c.old1 = c.allgc
	c.survival = c.allgc
	c.firstold1 = NullRef

	c.sweep2Old(&c.finobj)
	c.finobjrold = c.finobj
	c.finobjold1 = c.finobj
	c.finobjsur = c.finobj

	c.sweep2Old(&c.tobefnz)

	c.mode = ModeGenMinor
	c.gcMajorMinor = c.gcMarked
	c.gcMarked = 0
	return c.finishGenCycle()
}

func (c *Collector) youngCollection() bool {
	var addedOld1 int64
	marked := c.gcMarked
	if c.firstold1 != NullRef {
		c.markOld(c.firstold1, c.reallyold)
		c.firstold1 = NullRef
	}
	c.markOld(c.finobj, c.finobjrold)
	c.markOld(c.tobefnz, NullRef)

	c.atomic(nil)

	// Sweep nursery [allgc..survival) and survival [survival..old1).
	c.state = GCSSwpAllGC
	psurvival := c.sweepGen(&c.allgc, NullRef, c.survival, &c.firstold1, &addedOld1)
	c.sweepGen(&c.allgc, psurvival, c.old1, &c.firstold1, &addedOld1)
	c.reallyold = c.old1
	c.old1 = c.nextOf(c.allgc, psurvival)
	c.survival = c.allgc

	// Sweep finobj nursery & survival.
	pfinSur := c.sweepGen(&c.finobj, NullRef, c.finobjsur, nil, &addedOld1)
	c.sweepGen(&c.finobj, pfinSur, c.finobjold1, nil, &addedOld1)
	c.finobjrold = c.finobjold1
	c.finobjold1 = c.nextOf(c.finobj, pfinSur)
	c.finobjsur = c.finobj

	// Sweep tobefnz.
	c.sweepGen(&c.tobefnz, NullRef, NullRef, nil, &addedOld1)

	c.gcMarked = marked + addedOld1
	c.minorCycles++

	if c.checkMinorMajor() {
		c.minor2Inc(ModeGenMajor)
		c.gcMarked = 0
		return false
	}
	return c.finishGenCycle()
}

func (c *Collector) singleStep(fast bool, markExtra func(*Collector)) int64 {
	var res int64
	switch c.state {
	case GCSPause:
		c.restartCollection(markExtra)
		c.state = GCSPropagate
		res = 1
	case GCSPropagate:
		if fast || c.gray == NullRef {
			c.state = GCSEnterAtomic
			res = 1
		} else {
			res = c.propagateOne()
		}
	case GCSEnterAtomic:
		c.atomic(markExtra)
		if cmr := c.checkMajorMinor(); cmr != 0 {
			res = cmr
		} else {
			c.enterSweep()
			res = stepResAtomic
		}
	case GCSSwpAllGC:
		c.sweepStep(GCSSwpFinObj, sweepListFinObj, fast)
		res = gcSweepMax
	case GCSSwpFinObj:
		c.sweepStep(GCSSwpToBeFnz, sweepListToBeFnz, fast)
		res = gcSweepMax
	case GCSSwpToBeFnz:
		c.sweepStep(GCSSwpEnd, sweepListNone, fast)
		res = gcSweepMax
	case GCSSwpEnd:
		if !c.emergency && c.cb.CheckSizes != nil {
			c.cb.CheckSizes(c)
		}
		c.state = GCSCallFin
		res = gcSweepMax
	case GCSCallFin:
		if c.tobefnz != NullRef && !c.emergency && c.canRunFinalizer() {
			if c.runOneFinalizer() {
				return stepResAborted
			}
			res = cwuFin
		} else {
			c.state = GCSPause
			res = stepRes2Pause
		}
	}
	return res
}

func (c *Collector) runUntilState(target GCState, fast bool, markExtra func(*Collector)) bool {
	for c.state != target {
		if c.singleStep(fast, markExtra) == stepResAborted {
			return true
		}
	}
	return false
}

func (c *Collector) incStep(stepSize int64) bool {
	work2Do := ApplyGCParam(c.params[ParamStepMul], stepSize/8)
	fast := work2Do == 0
	for {
		stres := c.singleStep(fast, nil)
		if stres == stepResAborted {
			return true
		}
		if stres == stepRes2Minor {
			return false
		}
		if stres == stepRes2Pause {
			break
		}
		if stres == stepResAtomic && !fast {
			break
		}
		if stres > 0 {
			work2Do -= stres
		}
		if !fast && work2Do <= 0 {
			break
		}
	}
	if c.state == GCSPause {
		c.setPause()
	} else {
		c.setDebtTarget(ApplyGCParam(c.params[ParamStepSize], 100))
	}
	return false
}

func (c *Collector) enterGen(markExtra func(*Collector)) {
	if c.runUntilState(GCSPause, true, markExtra) {
		return
	}
	if c.runUntilState(GCSPropagate, true, markExtra) {
		return
	}
	c.atomic(markExtra)
	if c.atomic2Gen() {
		return
	}
	c.setMinorDebt()
}

// SetMode switches between ModeIncremental and ModeGenMinor (matching luaC_changemode),
// returning the previous mode or ErrGCStopped when internally stopped.
func (c *Collector) SetMode(newMode GCMode) (GCMode, error) {
	if c.IsInternallyStopped() {
		return c.mode, ErrGCStopped
	}
	prev := c.mode
	c.inGC = true
	defer func() { c.inGC = false }()
	c.setModeLocked(newMode)
	return prev, nil
}

func (c *Collector) setModeLocked(newMode GCMode) {
	if c.mode == ModeGenMajor {
		c.mode = ModeIncremental
	}
	if newMode == ModeGenMajor {
		newMode = ModeGenMinor
	}
	if newMode == c.mode {
		return
	}
	if newMode == ModeIncremental {
		c.minor2Inc(ModeIncremental)
	} else {
		c.enterGen(nil)
	}
}

func (c *Collector) stepModeLocked() bool {
	switch c.mode {
	case ModeIncremental, ModeGenMajor:
		stepSize := ApplyGCParam(c.params[ParamStepSize], 100)
		return c.incStep(stepSize)
	case ModeGenMinor:
		if c.youngCollection() {
			return true
		}
		// Match lgc.c:1753-1755: luaC_step always runs setminordebt after youngcollection,
		// including when youngcollection transitioned the collector into KGC_GENMAJOR.
		c.setMinorDebt()
	}
	return false
}

// Step performs one automatic GC step according to the active mode (matching luaC_step).
func (c *Collector) Step() {
	if c.IsInternallyStopped() {
		return
	}
	if !c.running {
		c.setDebtTarget(20000)
		return
	}
	c.inGC = true
	defer func() { c.inGC = false }()
	c.stepModeLocked()
}

// runExplicitStep executes one explicit GC step with user-stop temporarily cleared
// (matching PUC-Rio lapi.c:1203-1218: g->gcstp = 0; ...; g->gcstp = oldstp) and reports
// whether GC work ran and ended a collection cycle in GCSPause.
func (c *Collector) runExplicitStep() bool {
	if c.debt < c.debtThresh {
		return false
	}
	savedRunning := c.running
	c.running = true
	c.inGC = true
	aborted := false
	defer func() {
		c.inGC = false
		if !aborted {
			c.running = savedRunning
		}
	}()
	if c.stepModeLocked() {
		aborted = true
		return false
	}
	return c.state == GCSPause
}

// StepBytes performs an explicit GC step (matching Lua 5.5.1 lapi.c:LUA_GCSTEP):
//   - stepBytes <= 0 forces one basic step immediately;
//   - stepBytes > 0 advances GC debt by stepBytes and runs one basic step only when debt
//     reaches the threshold, using the configured ParamStepSize (never passing small n
//     directly into incStep where n/8 == 0 would trigger a full collection);
//   - returns (true, nil) iff work was performed and the collector ended in GCSPause,
//     or (false, ErrGCStopped) when internally stopped.
func (c *Collector) StepBytes(stepBytes int64) (bool, error) {
	if c.IsInternallyStopped() {
		return false, ErrGCStopped
	}
	if stepBytes <= 0 {
		if c.debt < c.debtThresh {
			c.debt = c.debtThresh
		}
	} else if c.debt <= math.MaxInt64-stepBytes {
		c.debt += stepBytes
	} else {
		c.debt = math.MaxInt64
	}
	return c.runExplicitStep(), nil
}

// StepIfDue runs one explicit GC step (ignoring user stop while honoring internal stop)
// when accumulated debt has already reached debtThresh, matching luaL_pushresult's
// lua_gc(L, LUA_GCSTEP, len) after the boxed result string has charged its allocation debt.
func (c *Collector) StepIfDue() {
	if !c.NeedsStep() {
		return
	}
	c.runExplicitStep()
}

// Full executes a complete garbage collection cycle (matching luaC_fullgc) and reports
// whether the collection ran. Non-emergency collections are ignored (returning false)
// while already inside GC, closing, or executing a __gc finalizer (matching Lua 5.5
// GCSTPGC/GCSTPCLS). When emergency is true, finalizers and cache shrinking are
// suppressed so allocation recovery never re-enters Lua code.
func (c *Collector) Full(emergency bool) bool {
	return c.FullWithRoots(emergency, nil)
}

// FullWithRoots behaves like Full while also invoking markExtra during root marking
// without retaining markExtra on Collector so caller-owned root slices never heap-escape.
func (c *Collector) FullWithRoots(emergency bool, markExtra func(*Collector)) bool {
	if c.inGC || c.closing || (c.gcStoppedByGC && !emergency) {
		return false
	}
	c.inGC = true
	prevEmergency := c.emergency
	c.emergency = emergency
	defer func() {
		c.emergency = prevEmergency
		c.inGC = false
	}()

	switch c.mode {
	case ModeGenMinor:
		c.minor2Inc(ModeIncremental)
		c.enterGen(markExtra)
	case ModeIncremental:
		c.fullInc(markExtra)
	case ModeGenMajor:
		c.mode = ModeIncremental
		if !c.fullInc(markExtra) {
			c.mode = ModeGenMajor
		}
	}
	return true
}

func (c *Collector) fullInc(markExtra func(*Collector)) bool {
	if c.keepInvariant() {
		// Turn existing black objects back to white before starting a fresh cycle.
		c.enterSweep()
	}
	if c.runUntilState(GCSPause, true, markExtra) {
		return true
	}
	if c.runUntilState(GCSCallFin, true, markExtra) {
		return true
	}
	if c.runUntilState(GCSPause, true, markExtra) {
		return true
	}
	c.setPause()
	return false
}

// FreeAll runs all remaining __gc finalizers in strict LIFO order and frees every
// arena object on allgc, tobefnz, and fixedgc (matching luaC_freeallobjects on State.Close).
func (c *Collector) FreeAll() {
	if c.freedAll {
		return
	}
	wasInFin := c.InFinalizer()
	if c.closing {
		if wasInFin {
			c.callAllPendingFinalizers()
			return
		}
	}
	c.closing = true
	c.inGC = true
	defer func() { c.inGC = false }()

	c.setModeLocked(ModeIncremental)
	c.separateToBeFnz(true)
	c.inGC = false
	c.callAllPendingFinalizers()
	if wasInFin {
		return
	}
	c.inGC = true

	freeList := func(head *ObjRef) {
		for *head != NullRef {
			cur := *head
			*head = c.arena.Header(cur).Next
			c.freeObj(cur)
		}
	}
	a := c.arena
	savedLedger := a.ledger
	var beforeLive, beforeMeta int64
	if savedLedger != nil {
		beforeLive = a.allocBytes
		beforeMeta = a.MetadataBytes()
		a.ledger = nil
	}
	freeList(&c.allgc)
	freeList(&c.finobj)
	freeList(&c.tobefnz)
	freeList(&c.fixedgc)
	for ref, tok := range c.liveTokens {
		tok.alive = false
		delete(c.liveTokens, ref)
	}
	c.liveTokens = nil
	if savedLedger != nil {
		a.ledger = savedLedger
		savedLedger.applyDelta(a.allocBytes-beforeLive, a.MetadataBytes()-beforeMeta, false)
	}
	c.clearGrayLists()
	c.sweepList = sweepListNone
	c.sweepPrev = NullRef
	c.freedAll = true
}
