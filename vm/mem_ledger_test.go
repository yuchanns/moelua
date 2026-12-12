package vm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

func mustRef(t *testing.T, s *State, v Value) int {
	t.Helper()
	id, err := s.Ref(v)
	if err != nil {
		t.Fatalf("Ref failed unexpectedly: %v", err)
	}
	return id
}

func TestPR02MemoryLedgerSeparatesActualAndReserved(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.CollectFull()

	baseStats := s.MemoryStats()
	if baseStats.ReservedBytes != 0 {
		t.Fatalf("fresh State ReservedBytes = %d, want 0", baseStats.ReservedBytes)
	}
	if baseStats.MetaBytes <= 0 {
		t.Fatalf("fresh State MetaBytes = %d, want > 0", baseStats.MetaBytes)
	}
	if baseStats.ActualBytes() != s.MemoryUsage() {
		t.Fatalf("ActualBytes()=%d != MemoryUsage()=%d", baseStats.ActualBytes(), s.MemoryUsage())
	}
	if baseStats.BudgetBytes() != s.BudgetUsage() {
		t.Fatalf("BudgetBytes()=%d != BudgetUsage()=%d", baseStats.BudgetBytes(), s.BudgetUsage())
	}

	const nseq = 1 << 16 // 65536 elements -> 512 KiB lazy arrHint reservation in OptimizeEnabled
	tbl, err := s.NewTable(nseq, 0)
	if err != nil {
		t.Fatalf("NewTable(%d, 0) failed: %v", nseq, err)
	}
	pin := mustRef(t, s, TableValue(tbl))

	afterCreate := s.MemoryStats()
	if OptimizeEnabled {
		wantReserved := int64(nseq) * 8
		if afterCreate.ReservedBytes != wantReserved {
			t.Fatalf("ReservedBytes after NewTable(%d,0) = %d, want %d", nseq, afterCreate.ReservedBytes, wantReserved)
		}
		if afterCreate.ActualBytes()-baseStats.ActualBytes() >= wantReserved {
			t.Fatalf("unmaterialized arrHint inflated ActualBytes: before=%d after=%d reserved=%d",
				baseStats.ActualBytes(), afterCreate.ActualBytes(), wantReserved)
		}
		// Lua collectgarbage("count") reports BudgetUsage (matching PUC-Rio Lua 5.5 table.create),
		// while MemoryUsage()/MemoryStats().ActualBytes() excludes unmaterialized reservations.
		cl, err := s.LoadChunk([]byte(`return collectgarbage("count")`), "=gc_count")
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Call(cl)
		if err != nil || len(res) != 1 {
			t.Fatalf("collectgarbage(count): res=%v err=%v", res, err)
		}
		reportedBytes := int64(math.Round(res[0].Float() * 1024.0))
		wantLuaMin := baseStats.ArenaBytes + baseStats.ExtraBytes + baseStats.TempBytes + wantReserved
		if reportedBytes < wantLuaMin {
			t.Fatalf("collectgarbage(count)=%d bytes, want >= %d (including table.create reservation)", reportedBytes, wantLuaMin)
		}

		// Materializing the array converts ReservedBytes into real ArenaBytes without inflating BudgetBytes.
		beforeMat := s.MemoryStats()
		tbl.RawSetInt(s, 1, IntValue(42))
		if err := s.ConsumeMemErr(); err != nil {
			t.Fatalf("materializing tbl[1]=42 failed: %v", err)
		}
		afterMat := s.MemoryStats()
		if afterMat.ReservedBytes != 0 {
			t.Fatalf("ReservedBytes after materialization = %d, want 0", afterMat.ReservedBytes)
		}
		if afterMat.ArenaBytes < beforeMat.ArenaBytes+wantReserved {
			t.Fatalf("ArenaBytes after materialization = %d, want >= %d", afterMat.ArenaBytes, beforeMat.ArenaBytes+wantReserved)
		}
	}

	s.Unref(pin)
	s.CollectFull()

	// Unmaterialized table swept by GC must release its reservation completely.
	tbl2, err := s.NewTable(nseq, 0)
	if err != nil {
		t.Fatalf("second NewTable(%d, 0) failed: %v", nseq, err)
	}
	_ = tbl2
	s.CollectFull()
	if got := s.ReservedMemory(); got != 0 {
		t.Fatalf("ReservedMemory after collecting unmaterialized table = %d, want 0", got)
	}
}

func TestPR02NewTableNoDoublePrecheck(t *testing.T) {
	if !OptimizeEnabled {
		t.Skip("lazy arrHint reservation applies to OptimizeEnabled mode")
	}
	s := NewState()
	defer s.Close()
	s.CollectFull()

	const nseq = 4096 // 32 KiB reservation; old double-precheck demanded 64 KiB
	base := s.BudgetUsage()
	exact := s.tablePreflightBytes(nseq, 0)

	// 1 byte below exact preflight must fail cleanly without leaking reservation.
	s.SetMemoryLimit(base + exact - 1)
	if _, err := s.NewTable(nseq, 0); !isMemError(err) {
		t.Fatalf("NewTable under exact-1 limit = %v, want not enough memory", err)
	}
	if s.ReservedMemory() != 0 {
		t.Fatalf("failed NewTable leaked ReservedMemory=%d", s.ReservedMemory())
	}

	// Re-measure baseline after the rejected call (which may lazily cache the fixed OOM error string).
	s.CollectFull()
	base = s.BudgetUsage()
	exact = s.tablePreflightBytes(nseq, 0)
	// Exact single preflight budget (NOT 2x) must succeed and stay within limit.
	s.SetMemoryLimit(base + exact)
	tbl, err := s.NewTable(nseq, 0)
	if err != nil {
		t.Fatalf("NewTable at exact single preflight (%d) failed (double pre-check regression?): %v", exact, err)
	}
	if tbl == nil {
		t.Fatal("NewTable returned nil table")
	}
	if budget := s.BudgetUsage(); budget > base+exact {
		t.Fatalf("BudgetUsage=%d exceeded exact limit=%d", budget, base+exact)
	}
}

func TestPR02LoweredLimitRejectsReservedMaterialization(t *testing.T) {
	if !OptimizeEnabled {
		t.Skip("lazy arrHint reservation applies to OptimizeEnabled mode")
	}
	s := NewState()
	defer s.Close()

	const nseq = 1 << 16 // 512 KiB reservation
	tbl, err := s.NewTable(nseq, 0)
	if err != nil {
		t.Fatal(err)
	}
	pin := mustRef(t, s, TableValue(tbl))
	defer s.Unref(pin)

	// Lower memLimit well below the reserved 512 KiB; materializing tbl[1] = 1 must fail.
	s.SetMemoryLimit(s.MemoryUsage() + 64*1024)
	tbl.RawSetInt(s, 1, IntValue(1))
	err = s.ConsumeMemErr()
	if !isMemError(err) {
		t.Fatalf("materializing reserved array under lowered limit = %v, want not enough memory", err)
	}
	if tbl.arrRef != 0 {
		t.Fatal("failed materialization must not attach array buffer")
	}
}

func TestPR02MetaBytesTracksGoRefsAndResetsIdleGCWorklists(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.CollectFull()

	baseGoRefsMeta := s.goRefs.MetaBytes()
	var pins []int
	for i := 0; i < 200; i++ {
		u, err := s.NewUserdata(i, 0)
		if err != nil {
			t.Fatal(err)
		}
		pins = append(pins, mustRef(t, s, u))
	}
	if got := s.goRefs.MetaBytes(); got <= baseGoRefsMeta {
		t.Fatalf("expected GoRefs.MetaBytes to grow after 200 userdata: before=%d after=%d", baseGoRefsMeta, got)
	}
	st := s.MemoryStats()
	if st.MetaBytes < s.arena.MetaBytes()+s.goRefs.MetaBytes() {
		t.Fatalf("MemoryStats.MetaBytes (%d) missing arena+goRefs meta (%d)", st.MetaBytes, s.arena.MetaBytes()+s.goRefs.MetaBytes())
	}
	for _, id := range pins {
		s.Unref(id)
	}
	s.CollectFull()
	if gcMeta := s.collector.MetaBytes(); gcMeta > 64*4*6 {
		t.Fatalf("idle Collector.MetaBytes() = %d, expected oversized worklists trimmed at GCSPause", gcMeta)
	}
}

func TestPR02TablePackAndVarargPrepEmergencyGCPinsNewTable(t *testing.T) {
	// 1. table.pack: ensure "n" is not yet interned, allocate reclaimable garbage, and set
	//    memLimit tight enough that s.Intern("n") inside nativeTablePack triggers emergency GC.
	s := NewState()
	defer s.Close()
	s.CollectFull()

	// Ensure "n" is not already interned (in a fresh State it is not a frozen stdlib string).
	if _, ok := s.intern.lookupExistingShort("n"); ok {
		t.Skip("'n' already pre-interned in template")
	}

	// Allocate 64 KiB of unreachable garbage so emergency GC can reclaim it while keeping t alive.
	if _, err := s.Intern(strings.Repeat("x", 64*1024)); err != nil {
		t.Fatal(err)
	}
	// Compute exact headroom so NewTable(3, 1) fits before emergency GC, then Intern("n")
	// (48B string + initial 32-bucket short-string table) crosses memLimit and triggers emergency GC.
	tblCost := s.tablePreflightBytes(3, 1)
	s.SetMemoryLimit(s.BudgetUsage() + tblCost + 16)

	res, err := nativeTablePack(s, []Value{IntValue(10), IntValue(20), IntValue(30)})
	if err != nil {
		t.Fatalf("nativeTablePack under emergency GC failed: %v", err)
	}
	if len(res) != 1 || !res[0].IsTable() || !s.IsLive(res[0]) {
		t.Fatalf("nativeTablePack returned dead or invalid table: %+v", res)
	}
	packed := s.AsTable(res[0])
	if packed.RawGetInt(s, 1) != IntValue(10) ||
		packed.RawGetInt(s, 2) != IntValue(20) ||
		packed.RawGetInt(s, 3) != IntValue(30) {
		t.Fatalf("packed array elements corrupted after emergency GC")
	}
	nKey, err := s.Intern("n")
	if err != nil {
		t.Fatal(err)
	}
	if gotN := packed.RawGetStr(s, nKey); gotN != IntValue(3) {
		t.Fatalf("packed.n = %v, want 3", gotN)
	}

	// 2. OP_VARARGPREP with named vararg table under the same emergency GC pressure.
	s2 := NewState()
	defer s2.Close()
	s2.CollectFull()
	fn, err := s2.LoadChunk([]byte(`
		local function f(...t)
			return t[1], t[2], t[3], t.n
		end
		return f
	`), "=varargprep_gc")
	if err != nil {
		t.Fatal(err)
	}
	fnRes, err := s2.Call(fn)
	if err != nil || len(fnRes) != 1 {
		t.Fatalf("load vararg fn: res=%v err=%v", fnRes, err)
	}
	pinFn := mustRef(t, s2, fnRes[0])
	defer s2.Unref(pinFn)
	s2.CollectFull()

	if _, err := s2.Intern(strings.Repeat("y", 64*1024)); err != nil {
		t.Fatal(err)
	}
	tblCost2 := s2.tablePreflightBytes(3, 1)
	s2.SetMemoryLimit(s2.BudgetUsage() + tblCost2 + 16)

	out, err := s2.Call(fnRes[0], IntValue(100), IntValue(200), IntValue(300))
	if err != nil {
		t.Fatalf("vararg table call under emergency GC failed: %v", err)
	}
	if len(out) != 4 || out[0] != IntValue(100) || out[1] != IntValue(200) || out[2] != IntValue(300) || out[3] != IntValue(3) {
		t.Fatalf("vararg table call returned %v, want [100 200 300 3]", out)
	}
}

func TestPR02NewNativeAndUserdataPreflightMatchesGoRefsGrowth(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.CollectFull()

	// Fill GoRefs up to the exact growth boundary (next Alloc will double GoRefs.slots).
	var pins []int
	for s.goRefs.NextAllocMetaDelta() == 0 {
		u, err := s.NewUserdata("pad", 0)
		if err != nil {
			t.Fatal(err)
		}
		pins = append(pins, mustRef(t, s, u))
	}
	defer func() {
		for _, id := range pins {
			s.Unref(id)
		}
	}()

	s.CollectFull()
	goRefsDelta := s.goRefs.NextAllocMetaDelta()
	if goRefsDelta <= 0 {
		t.Fatalf("expected positive GoRefs growth delta at boundary, got %d", goRefsDelta)
	}
	udObjSz := int(unsafe.Sizeof(Userdata{}))
	udArenaDelta := arenaAllocSize(int64(udObjSz)) + s.arena.NextAllocMetaDelta(udObjSz)
	exactUD := udArenaDelta + goRefsDelta
	base := s.BudgetUsage()

	// 1 byte below exact budget (including GoRefs growth) must fail cleanly without exceeding limit.
	s.SetMemoryLimit(base + exactUD - 1)
	if _, err := s.NewUserdata("overflow", 0); !isMemError(err) {
		t.Fatalf("NewUserdata under exact-1 limit = %v, want not enough memory", err)
	}
	if got := s.BudgetUsage(); got > base+exactUD-1 {
		t.Fatalf("BudgetUsage=%d exceeded limit=%d after rejected NewUserdata", got, base+exactUD-1)
	}

	// Exact budget succeeds and stays within limit.
	s.SetMemoryLimit(base + exactUD)
	u, err := s.NewUserdata("exact", 0)
	if err != nil {
		t.Fatalf("NewUserdata at exact limit failed: %v", err)
	}
	if got := s.BudgetUsage(); got > base+exactUD {
		t.Fatalf("BudgetUsage=%d exceeded exact limit=%d after NewUserdata", got, base+exactUD)
	}
	pins = append(pins, mustRef(t, s, u))

	// Advance GoRefs to the next growth boundary and test NewNative.
	s.SetMemoryLimit(0)
	for s.goRefs.NextAllocMetaDelta() == 0 {
		u2, err := s.NewUserdata("pad2", 0)
		if err != nil {
			t.Fatal(err)
		}
		pins = append(pins, mustRef(t, s, u2))
	}
	s.CollectFull()
	nf := &NativeFunc{Name: "dyn", Fn: func(s *State, args []Value) ([]Value, error) { return nil, nil }}
	goRefsDelta = s.goRefs.NextAllocMetaDelta()
	natObjSz := int(unsafe.Sizeof(ArenaNative{}))
	exactNat := arenaAllocSize(int64(natObjSz)) + s.arena.NextAllocMetaDelta(natObjSz) + goRefsDelta
	base = s.BudgetUsage()

	s.SetMemoryLimit(base + exactNat - 1)
	if _, err := s.NewNative(nf); !isMemError(err) {
		t.Fatalf("NewNative under exact-1 limit = %v, want not enough memory", err)
	}
	s.SetMemoryLimit(base + exactNat)
	nv, err := s.NewNative(nf)
	if err != nil {
		t.Fatalf("NewNative at exact limit failed: %v", err)
	}
	if got := s.BudgetUsage(); got > base+exactNat {
		t.Fatalf("BudgetUsage=%d exceeded exact limit=%d after NewNative", got, base+exactNat)
	}
	pins = append(pins, mustRef(t, s, nv))
}

func TestPR02PinnedInlineAndOverflowRetention(t *testing.T) {
	s := NewState()
	s.CollectFull()

	baseMeta := s.MemoryStats().MetaBytes
	inlineIDs := make([]int, 0, len(s.pinnedInline))
	for i := range len(s.pinnedInline) {
		inlineIDs = append(inlineIDs, mustRef(t, s, IntValue(int64(i))))
	}
	if got := s.MemoryStats().MetaBytes; got != baseMeta {
		t.Fatalf("inline pins unexpectedly grew MetaBytes: base=%d got=%d", baseMeta, got)
	}
	if s.pinnedOverflow != nil {
		t.Fatalf("expected nil pinnedOverflow for <= %d pins", len(s.pinnedInline))
	}

	// Spilling past inline slots grows pinnedOverflow and bills its backing capacity.
	overflowIDs := make([]int, 0, 12)
	for i := range 12 {
		overflowIDs = append(overflowIDs, mustRef(t, s, IntValue(int64(100+i))))
	}
	peakMeta := s.MemoryStats().MetaBytes
	if peakMeta <= baseMeta {
		t.Fatalf("expected MetaBytes to grow after spilling to pinnedOverflow: base=%d peak=%d", baseMeta, peakMeta)
	}

	// Unref retains pinnedOverflow backing capacity until Close() and reuses slots via free-list.
	for _, id := range overflowIDs[:6] {
		s.Unref(id)
	}
	if got := s.MemoryStats().MetaBytes; got != peakMeta {
		t.Fatalf("MetaBytes changed on partial Unref: peak=%d got=%d", peakMeta, got)
	}
	for _, id := range overflowIDs[6:] {
		s.Unref(id)
	}
	for _, id := range inlineIDs {
		s.Unref(id)
	}
	if got := s.MemoryStats().MetaBytes; got != peakMeta {
		t.Fatalf("MetaBytes dropped while pinnedOverflow backing array still retained: peak=%d got=%d", peakMeta, got)
	}

	// Re-pinning up to previous high-water mark must reuse free slots without growing MetaBytes.
	reused := make([]int, 0, 20)
	for i := range 20 {
		reused = append(reused, mustRef(t, s, IntValue(int64(200+i))))
	}
	if got := s.MemoryStats().MetaBytes; got != peakMeta {
		t.Fatalf("MetaBytes grew during free-list reuse: peak=%d got=%d", peakMeta, got)
	}
	for _, id := range reused {
		s.Unref(id)
	}

	// Close releases pinnedOverflow and zeroes all stats.
	s.Close()
	if got := s.MemoryStats().MetaBytes; got != 0 {
		t.Fatalf("MetaBytes after Close = %d, want 0", got)
	}
}

func TestPR02UnderlyingStateCloseZeroesMemoryStats(t *testing.T) {
	s := NewState()

	// Populate GoRefs, shapes (metaRoots/metaTrans/transShapes), pinnedRefs, and protos.
	cl, err := s.LoadChunk([]byte(`
		local mt = { __index = { x = 1 } }
		local t = setmetatable({ a = 1, b = 2 }, mt)
		return t
	`), "=close_test")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil || len(res) != 1 {
		t.Fatalf("Call: res=%v err=%v", res, err)
	}
	_ = mustRef(t, s, res[0])
	if _, err := s.NewUserdata("payload", 1); err != nil {
		t.Fatal(err)
	}

	before := s.MemoryStats()
	if before.ArenaBytes <= 0 || before.MetaBytes <= 0 {
		t.Fatalf("expected non-zero MemoryStats before Close, got %+v", before)
	}

	s.Close()
	after := s.MemoryStats()
	if after != (MemoryStats{}) {
		t.Fatalf("underlying vm.State.MemoryStats() after Close = %+v, want all zeros", after)
	}
	if s.goRefs != nil {
		t.Fatalf("expected s.goRefs == nil after Close")
	}
	if s.shapes.metaRoots != nil || s.shapes.metaTrans != nil || s.shapes.transShapes != nil || s.shapes.proxyShapes != nil {
		t.Fatalf("expected s.shapes containers cleared after Close")
	}
}

func TestPR02WithMetaBudgetBoundaryRootTransitionAndCache(t *testing.T) {
	s := NewState()
	defer s.Close()

	// Build a 2-key shape (a, b) directly so this test runs under both default and moeluafaithful builds.
	tbl, err := s.NewTable(0, 2)
	if err != nil {
		t.Fatal(err)
	}
	kA, err := s.Intern("a")
	if err != nil {
		t.Fatal(err)
	}
	kB, err := s.Intern("b")
	if err != nil {
		t.Fatal(err)
	}
	shA, err := s.shapes.Transition(s, s.shapes.rootRef, kA, TableValue(tbl), NilValue())
	if err != nil || shA == nil {
		t.Fatalf("Transition(a): sh=%v err=%v", shA, err)
	}
	shAB, err := s.shapes.Transition(s, shA.self, kB, TableValue(tbl), NilValue())
	if err != nil || shAB == nil || shAB.length != 2 {
		t.Fatalf("Transition(b): sh=%v err=%v", shAB, err)
	}
	tbl.shapeRef = shAB.self
	mt1, err := s.NewTable(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	mt2, err := s.NewTable(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	pTbl := mustRef(t, s, TableValue(tbl))
	pMT1 := mustRef(t, s, TableValue(mt1))
	pMT2 := mustRef(t, s, TableValue(mt2))
	defer func() {
		s.Unref(pTbl)
		s.Unref(pMT1)
		s.Unref(pMT2)
	}()

	// Ensure fresh shape slab has headroom for 3 shapes so we isolate shape+map deltas cleanly.
	s.CollectFull()
	// Clear metaTrans so the next insert would require a fresh map backing allocation.
	s.shapes.metaTrans = nil
	s.shapes.metaTransPeak = 0

	// Compute the exact cost of Root (1 Shape + metaRoots delta) + 2 Transitions (2 Shapes + transShapes growth)
	// EXCLUDING the optional metaTrans cache insert.
	metaTransDelta := nextMapMetaDelta(len(s.shapes.metaTrans), s.shapes.metaTransPeak, unsafe.Sizeof(metaTransKey{}), unsafe.Sizeof(arena.ObjRef(0)))
	if metaTransDelta <= 0 {
		t.Fatalf("expected positive metaTransDelta on empty metaTrans, got %d", metaTransDelta)
	}
	shapeSz := int(unsafe.Sizeof(Shape{}))
	rootAndTransCost := 3*arenaAllocSize(int64(shapeSz)) +
		s.arena.NextBatchMetaDelta(shapeSz, shapeSz, shapeSz) +
		nextMapMetaDelta(len(s.shapes.metaRoots), s.shapes.metaRootsPeak, unsafe.Sizeof(metaRootKey{}), unsafe.Sizeof(arena.ObjRef(0)))
	// Account for up to 2 trackTrans appends on newly created root + intermediate shape.
	tLen, tCap := len(s.shapes.transShapes), cap(s.shapes.transShapes)
	for range 2 {
		d := nextSliceMetaDelta(tLen, tCap, unsafe.Sizeof(arena.ObjRef(0)))
		if d > 0 {
			rootAndTransCost += d
			tCap = nextSliceCap(tCap, tLen+1)
		}
		tLen++
	}

	// Case 1: Limit fits Root + 2 Transitions, but leaves 1 byte too little for metaTrans cache.
	base := s.BudgetUsage()
	limitNoCache := base + rootAndTransCost + metaTransDelta - 1
	s.SetMemoryLimit(limitNoCache)
	sh1Ref, ok := s.shapes.WithMeta(s, tbl.shapeRef, mt1.self, false, TableValue(tbl), TableValue(mt1))
	if !ok || sh1Ref == arena.NullRef {
		t.Fatalf("WithMeta under tight root+transition budget failed: ok=%v", ok)
	}
	if got := s.BudgetUsage(); got > limitNoCache {
		t.Fatalf("WithMeta bypassed memLimit when caching metaTrans: budget=%d > limit=%d", got, limitNoCache)
	}
	sh1 := s.asShape(sh1Ref)
	if sh1.metaRef != mt1.self || sh1.length != 2 {
		t.Fatalf("WithMeta returned unexpected shape: metaRef=%v length=%d", sh1.metaRef, sh1.length)
	}
	if _, cached := s.shapes.metaTrans[metaTransKey{shapeRef: tbl.shapeRef, metaRef: mt1.self, metaProxy: false}]; cached {
		t.Fatalf("expected optional metaTrans cache insert to be skipped when over budget")
	}

	// Case 2: Limit fits Root + 2 Transitions + metaTrans cache -> succeeds AND caches within limit.
	s.SetMemoryLimit(0)
	s.CollectFull()
	base2 := s.BudgetUsage()
	metaTransDelta2 := nextMapMetaDelta(len(s.shapes.metaTrans), s.shapes.metaTransPeak, unsafe.Sizeof(metaTransKey{}), unsafe.Sizeof(arena.ObjRef(0)))
	cost2 := 3*arenaAllocSize(int64(shapeSz)) +
		s.arena.NextBatchMetaDelta(shapeSz, shapeSz, shapeSz) +
		nextMapMetaDelta(len(s.shapes.metaRoots), s.shapes.metaRootsPeak, unsafe.Sizeof(metaRootKey{}), unsafe.Sizeof(arena.ObjRef(0))) +
		metaTransDelta2
	tLen2, tCap2 := len(s.shapes.transShapes), cap(s.shapes.transShapes)
	for range 2 {
		d := nextSliceMetaDelta(tLen2, tCap2, unsafe.Sizeof(arena.ObjRef(0)))
		if d > 0 {
			cost2 += d
			tCap2 = nextSliceCap(tCap2, tLen2+1)
		}
		tLen2++
	}
	limitWithCache := base2 + cost2
	s.SetMemoryLimit(limitWithCache)
	sh2Ref, ok := s.shapes.WithMeta(s, tbl.shapeRef, mt2.self, false, TableValue(tbl), TableValue(mt2))
	if !ok || sh2Ref == arena.NullRef {
		t.Fatalf("WithMeta with full root+transition+cache budget failed: ok=%v", ok)
	}
	if got := s.BudgetUsage(); got > limitWithCache {
		t.Fatalf("WithMeta with cache exceeded limit: budget=%d > limit=%d", got, limitWithCache)
	}
	if gotCached := s.shapes.metaTrans[metaTransKey{shapeRef: tbl.shapeRef, metaRef: mt2.self, metaProxy: false}]; gotCached != sh2Ref {
		t.Fatalf("expected metaTrans cache entry %v, got %v", sh2Ref, gotCached)
	}
}

func TestPR02ExactSliceGrowthMatchesPreflight(t *testing.T) {
	const elemSz = unsafe.Sizeof(arena.ObjRef(0))
	var sl []arena.ObjRef

	// Verify empty slice first growth (0 -> 8), exhausted capacity doubling (8 -> 16 -> ... -> 256),
	// and large capacity growth (256 -> 512 -> 1024, where runtime.growslice would diverge from 2x).
	for i := range 1025 {
		beforeCap := cap(sl)
		wantDelta := nextSliceMetaDelta(len(sl), beforeCap, elemSz)
		sl = appendExact(sl, arena.ObjRef(i+1))
		afterCap := cap(sl)
		gotDelta := int64(afterCap-beforeCap) * int64(elemSz)
		if gotDelta != wantDelta {
			t.Fatalf("step %d (cap %d -> %d): got delta %d, want nextSliceMetaDelta %d",
				i, beforeCap, afterCap, gotDelta, wantDelta)
		}
		if sl[i] != arena.ObjRef(i+1) {
			t.Fatalf("step %d: corrupted element %v", i, sl[i])
		}
	}

	// End-to-end check on shapeRegistry.proxyShapes from nil through capacity exhaustion.
	s := NewState()
	defer s.Close()
	s.shapes.proxyShapes = nil
	for i := range 20 {
		mt, err := s.NewTable(0, 1)
		if err != nil {
			t.Fatal(err)
		}
		beforeCap := cap(s.shapes.proxyShapes)
		wantDelta := nextSliceMetaDelta(len(s.shapes.proxyShapes), beforeCap, elemSz)
		sh := s.shapes.Root(s, mt.self, true, TableValue(mt), TableValue(mt))
		if sh == nil {
			t.Fatalf("proxy Root #%d failed", i)
		}
		afterCap := cap(s.shapes.proxyShapes)
		gotDelta := int64(afterCap-beforeCap) * int64(elemSz)
		if gotDelta != wantDelta {
			t.Fatalf("proxyShapes #%d (cap %d -> %d): got delta %d, want %d",
				i, beforeCap, afterCap, gotDelta, wantDelta)
		}
	}
}

func TestPR02FileUDPreflightIncludesMetadataAndOpenFilesGrowth(t *testing.T) {
	s := NewState()
	defer s.Close()

	// Fill GoRefs to its exact growth boundary while keeping s.openFiles empty (at 0 -> 8 growth boundary).
	var pins []int
	for s.goRefs.NextAllocMetaDelta() == 0 {
		u, err := s.NewUserdata("pad", 0)
		if err != nil {
			t.Fatal(err)
		}
		pins = append(pins, mustRef(t, s, u))
	}
	defer func() {
		for _, id := range pins {
			s.Unref(id)
		}
	}()

	s.CollectFull()
	goRefsDelta := s.goRefs.NextAllocMetaDelta()
	openFilesDelta := nextSliceMetaDelta(len(s.openFiles), cap(s.openFiles), unsafe.Sizeof((*fileInner)(nil)))
	if goRefsDelta <= 0 || openFilesDelta <= 0 {
		t.Fatalf("expected positive growth deltas: goRefs=%d openFiles=%d", goRefsDelta, openFilesDelta)
	}

	lf := &luaFile{}
	objSz := int(unsafe.Sizeof(Userdata{}))
	exact := arenaAllocSize(int64(objSz)) + s.arena.NextAllocMetaDelta(objSz) + goRefsDelta + lf.memBytes() + openFilesDelta
	base := s.BudgetUsage()

	// 1 byte below exact budget (including GoRefs + openFiles metadata growth) must fail cleanly.
	s.SetMemoryLimit(base + exact - 1)
	if _, err := s.newFileUD(&luaFile{}); !isMemError(err) {
		t.Fatalf("newFileUD under exact-1 limit = %v, want not enough memory", err)
	}
	if got := s.BudgetUsage(); got > base+exact-1 {
		t.Fatalf("BudgetUsage=%d exceeded limit=%d after rejected newFileUD", got, base+exact-1)
	}

	// Exact budget succeeds and stays within limit.
	s.SetMemoryLimit(base + exact)
	v, err := s.newFileUD(&luaFile{})
	if err != nil {
		t.Fatalf("newFileUD at exact limit failed: %v", err)
	}
	if got := s.BudgetUsage(); got > base+exact {
		t.Fatalf("BudgetUsage=%d exceeded exact limit=%d after newFileUD", got, base+exact)
	}
	pins = append(pins, mustRef(t, s, v))
}

func TestPR02LoadMultiRoundShortStringBucketGrowth(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("return {")
	for i := range 2048 {
		fmt.Fprintf(&sb, "'s%04d',", i)
	}
	sb.WriteString("}")

	proto, err := defaultCompileFunc("@multi_str_grow", sb.String())
	if err != nil {
		t.Fatal(err)
	}

	s := NewState()
	defer s.Close()
	s.CollectFull()

	oldBuckets := len(s.intern.buckets)
	exact := s.loadPreflightBytes(proto, OptimizeEnabled)
	base := s.BudgetUsage()
	if exact <= 0 {
		t.Fatalf("expected positive loadPreflightBytes, got %d", exact)
	}

	// 1 byte below exact preflight (which must account for multi-round bucket doubling) must fail.
	s.SetMemoryLimit(base + exact - 1)
	if _, err := s.Load(proto); !isMemError(err) {
		t.Fatalf("Load under exact-1 limit = %v, want not enough memory", err)
	}
	if got := s.BudgetUsage(); got > base+exact-1 {
		t.Fatalf("BudgetUsage=%d exceeded limit=%d after rejected Load", got, base+exact-1)
	}

	// Exact budget must succeed and stay within limit even after multiple bucket doublings.
	s.SetMemoryLimit(base + exact)
	cl, err := s.Load(proto)
	if err != nil {
		t.Fatalf("Load at exact limit failed: %v", err)
	}
	if len(s.intern.buckets) <= oldBuckets*2 {
		t.Fatalf("expected multi-round string table growth: oldBuckets=%d newBuckets=%d", oldBuckets, len(s.intern.buckets))
	}
	if got := s.BudgetUsage(); got > base+exact {
		t.Fatalf("BudgetUsage=%d exceeded exact limit=%d after Load", got, base+exact)
	}
	_ = cl
}

func TestPR02FileUDOOMClosesFileAndRemovesTemp(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "moelua-oom-*")
	if err != nil {
		t.Fatal(err)
	}
	path := f.Name()

	s := NewState()
	defer s.Close()
	s.CollectFull()
	base := s.BudgetUsage()
	s.SetMemoryLimit(base)

	lf := &luaFile{f: f, removePath: path}
	if _, err := s.newFileUD(lf); !isMemError(err) {
		t.Fatalf("newFileUD under zero headroom = %v, want not enough memory", err)
	}
	if closeErr := f.Close(); !errors.Is(closeErr, os.ErrClosed) {
		t.Fatalf("expected OS file handle to be closed on OOM, Close err = %v", closeErr)
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected removePath temp file to be deleted on OOM, Stat err = %v", statErr)
	}
}

func TestPR02RefOverflowBudgetEnforcement(t *testing.T) {
	s := NewState()
	defer s.Close()

	var ids []int
	for i := range len(s.pinnedInline) {
		id, err := s.Ref(IntValue(int64(i)))
		if err != nil {
			t.Fatalf("inline Ref #%d failed: %v", i, err)
		}
		ids = append(ids, id)
	}
	defer func() {
		for _, id := range ids {
			s.Unref(id)
		}
	}()

	s.CollectFull()
	delta := nextSliceMetaDelta(len(s.pinnedOverflow), cap(s.pinnedOverflow), unsafe.Sizeof(pinnedSlot{}))
	if delta <= 0 {
		t.Fatalf("expected positive overflow growth delta, got %d", delta)
	}
	base := s.BudgetUsage()
	prevFreeHead := s.pinnedFreeHead
	prevOvLen, prevOvCap := len(s.pinnedOverflow), cap(s.pinnedOverflow)
	prevActive := s.pinnedActive

	s.SetMemoryLimit(base + delta - 1)
	if id, err := s.Ref(IntValue(999)); !isMemError(err) || id != 0 {
		t.Fatalf("Ref under exact-1 limit = (%d, %v), want (0, memory error)", id, err)
	}
	if got := s.BudgetUsage(); got > base+delta-1 {
		t.Fatalf("BudgetUsage=%d exceeded limit=%d after rejected Ref", got, base+delta-1)
	}
	if s.pinnedFreeHead != prevFreeHead || len(s.pinnedOverflow) != prevOvLen || cap(s.pinnedOverflow) != prevOvCap || s.pinnedActive != prevActive {
		t.Fatalf("rejected Ref mutated pin state: free=%d/%d ov=%d/%d cap=%d/%d active=%d/%d",
			s.pinnedFreeHead, prevFreeHead, len(s.pinnedOverflow), prevOvLen, cap(s.pinnedOverflow), prevOvCap, s.pinnedActive, prevActive)
	}

	s.SetMemoryLimit(base + delta)
	id, err := s.Ref(IntValue(999))
	if err != nil {
		t.Fatalf("Ref at exact limit failed: %v", err)
	}
	ids = append(ids, id)
	if got := s.BudgetUsage(); got > base+delta {
		t.Fatalf("BudgetUsage=%d exceeded exact limit=%d after Ref", got, base+delta)
	}
}

func TestPR02LoadAfterEmergencyGCRecomputesPreflight(t *testing.T) {
	const totalStrs = 2048
	var sb strings.Builder
	sb.WriteString("return {")
	for i := range totalStrs {
		fmt.Fprintf(&sb, "'r%04d',", i)
	}
	sb.WriteString("}")
	proto, err := defaultCompileFunc("@load_after_gc", sb.String())
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		keepCnt int
	}{
		{"all_pinned", totalStrs},
		{"partial_pinned", totalStrs / 2},
		{"none_pinned", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewState()
			defer s.Close()
			s.SetMemoryLimit(1 << 30)
			_ = s.intern.fixedErrorString("not enough memory")
			s.CollectFull()

			// Pre-intern all 2048 short strings; keep only tc.keepCnt strongly rooted in a table.
			var keepTbl *Table
			if tc.keepCnt > 0 {
				var err error
				keepTbl, err = s.NewTable(tc.keepCnt, 0)
				if err != nil {
					t.Fatal(err)
				}
				pinTbl := mustRef(t, s, TableValue(keepTbl))
				defer s.Unref(pinTbl)
			}
			for i := range totalStrs {
				ls, err := s.Intern(fmt.Sprintf("r%04d", i))
				if err != nil {
					t.Fatal(err)
				}
				if i < tc.keepCnt {
					keepTbl.RawSetInt(s, int64(i+1), StringValue(ls))
				}
			}

			// Pre-warm the singleton OOM error string so a rejected Load's memError() does not
			// distort the post-rejection live-byte assertion.
			_ = s.intern.fixedErrorString("not enough memory")

			// Set a limit below current BudgetUsage + pre-GC preflight so Load triggers emergency GC,
			// while still below what post-GC re-interning would require when strings are swept.
			preDelta := s.loadPreflightBytes(proto, OptimizeEnabled)
			cur := s.BudgetUsage()
			// Force emergency GC on Load by giving less than preDelta headroom above cur,
			// yet more than post-GC empty baseline + preDelta so stale-delta bug would falsely pass.
			limits := []int64{cur + preDelta - 1, cur}
			if tc.keepCnt < totalStrs {
				// Also probe right between pre-GC and post-GC requirement.
				limits = append(limits, cur-1024)
			}
			for _, limit := range limits {
				if limit <= 0 {
					continue
				}
				s.SetMemoryLimit(limit)
				cl, loadErr := s.Load(proto)
				if loadErr == nil {
					if got := s.BudgetUsage(); got > limit {
						t.Fatalf("limit=%d: Load succeeded but BudgetUsage=%d > limit=%d (overshoot=%d)", limit, got, limit, got-limit)
					}
					_ = cl
				} else if !isMemError(loadErr) {
					t.Fatalf("limit=%d: unexpected non-memory error: %v", limit, loadErr)
				} else if got := s.BudgetUsage(); got > limit {
					// Rejected Load must not leave BudgetUsage above limit after emergency GC unless live set already exceeded limit.
					s.CollectFull()
					if live := s.BudgetUsage(); live > limit && cur <= limit {
						t.Fatalf("limit=%d: rejected Load grew live BudgetUsage=%d > limit=%d", limit, live, limit)
					}
				}
			}
		})
	}
}

func TestPR02TrackHashedTablePreflightBoundaries(t *testing.T) {
	fillHashedBoundary := func(t *testing.T, s *State) []int {
		t.Helper()
		var pins []int
		for s.nextHashedTableMetaDelta() == 0 {
			tb, err := s.NewTable(0, 64)
			if err != nil {
				t.Fatal(err)
			}
			pins = append(pins, mustRef(t, s, TableValue(tb)))
		}
		s.CollectFull()
		if s.nextHashedTableMetaDelta() <= 0 {
			t.Fatalf("failed to position hashedTables at growth boundary")
		}
		return pins
	}

	t.Run("NewTable_dict", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		pins := fillHashedBoundary(t, s)
		defer func() {
			for _, id := range pins {
				s.Unref(id)
			}
		}()
		exact := s.tablePreflightBytes(0, 64)
		base := s.BudgetUsage()
		s.SetMemoryLimit(base + exact - 1)
		if _, err := s.NewTable(0, 64); !isMemError(err) {
			t.Fatalf("NewTable under exact-1 limit = %v, want not enough memory", err)
		}
		if got := s.BudgetUsage(); got > base+exact-1 {
			t.Fatalf("BudgetUsage=%d exceeded limit=%d", got, base+exact-1)
		}
		s.SetMemoryLimit(base + exact)
		tb, err := s.NewTable(0, 64)
		if err != nil {
			t.Fatalf("NewTable at exact limit failed: %v", err)
		}
		if got := s.BudgetUsage(); got > base+exact {
			t.Fatalf("BudgetUsage=%d exceeded exact limit=%d", got, base+exact)
		}
		pins = append(pins, mustRef(t, s, TableValue(tb)))
	})

	t.Run("resizeTable_first_hash", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		tb, err := s.NewTable(0, 0)
		if err != nil {
			t.Fatal(err)
		}
		pinTB := mustRef(t, s, TableValue(tb))
		defer s.Unref(pinTB)

		pins := fillHashedBoundary(t, s)
		defer func() {
			for _, id := range pins {
				s.Unref(id)
			}
		}()
		base := s.BudgetUsage()
		hashGrowth := s.nextHashedTableMetaDelta()
		// A boolean key bypasses shapes and triggers resizeTable with oldHashRef == NullRef.
		s.SetMemoryLimit(base + hashGrowth - 1)
		if err := tb.RawSet(s, BoolValue(true), IntValue(999)); !isMemError(err) {
			t.Fatalf("RawSet(bool) under tight limit = %v, want not enough memory", err)
		}
		if got := s.BudgetUsage(); got > base+hashGrowth-1 {
			t.Fatalf("BudgetUsage=%d exceeded limit=%d after rejected resizeTable", got, base+hashGrowth-1)
		}
	})

	if OptimizeEnabled {
		t.Run("demoteToDict", func(t *testing.T) {
			s := NewState()
			defer s.Close()
			tb, err := s.NewTable(0, 0)
			if err != nil {
				t.Fatal(err)
			}
			pinTB := mustRef(t, s, TableValue(tb))
			defer s.Unref(pinTB)
			for i := range maxShapeProps {
				k, err := s.Intern(fmt.Sprintf("k%02d", i))
				if err != nil {
					t.Fatal(err)
				}
				if err := tb.RawSet(s, StringValue(k), IntValue(int64(i))); err != nil {
					t.Fatal(err)
				}
			}
			triggerKey, err := s.Intern("k_demote_trigger")
			if err != nil {
				t.Fatal(err)
			}
			pinKey := mustRef(t, s, StringValue(triggerKey))
			defer s.Unref(pinKey)

			pins := fillHashedBoundary(t, s)
			defer func() {
				for _, id := range pins {
					s.Unref(id)
				}
			}()
			base := s.BudgetUsage()
			hashGrowth := s.nextHashedTableMetaDelta()
			s.SetMemoryLimit(base + hashGrowth - 1)
			if err := tb.RawSet(s, StringValue(triggerKey), IntValue(999)); !isMemError(err) {
				t.Fatalf("RawSet under tight limit = %v, want not enough memory", err)
			}
			if got := s.BudgetUsage(); got > base+hashGrowth-1 {
				t.Fatalf("BudgetUsage=%d exceeded limit=%d after rejected demoteToDict", got, base+hashGrowth-1)
			}
		})
	}
}

func TestPR02FindOrCreateUpvalTwupsPreflightBoundary(t *testing.T) {
	s := NewState()
	defer s.Close()

	fn, err := s.LoadChunk([]byte("return function() end"), "@twups_test")
	if err != nil {
		t.Fatal(err)
	}
	pinFn := mustRef(t, s, fn)
	defer s.Unref(pinFn)

	// Create a fresh thread not yet in s.twups while s.twups is at its 0 -> 8 growth boundary.
	co, err := s.NewThread(fn)
	if err != nil {
		t.Fatal(err)
	}
	pinCo := mustRef(t, s, threadRefValue(co.self))
	defer s.Unref(pinCo)
	s.CollectFull()

	twupsDelta := nextSliceMetaDelta(len(s.twups), cap(s.twups), unsafe.Sizeof(arena.ObjRef(0)))
	if twupsDelta <= 0 {
		t.Fatalf("expected positive twups growth delta, got %d", twupsDelta)
	}
	uvSz := int(unsafe.Sizeof(Upvalue{}))
	arrSz := 4 * int(unsafe.Sizeof(arena.ObjRef(0)))
	exact := arenaAllocSize(int64(uvSz)) + arenaAllocSize(int64(arrSz)) + s.arena.NextBatchMetaDelta(uvSz, arrSz) + twupsDelta
	base := s.BudgetUsage()

	s.SetMemoryLimit(base + exact - 1)
	if uv := co.findOrCreateUpvalPinned(s, 0, NilValue()); uv != nil {
		t.Fatalf("expected findOrCreateUpvalPinned to fail under exact-1 limit")
	}
	if co.hdr.Flags&thFlagInTwups != 0 {
		t.Fatalf("thread unexpectedly marked thFlagInTwups after OOM")
	}
	if got := s.BudgetUsage(); got > base+exact-1 {
		t.Fatalf("BudgetUsage=%d exceeded limit=%d after rejected upval", got, base+exact-1)
	}

	s.memExceeded = false
	s.SetMemoryLimit(base + exact)
	uv := co.findOrCreateUpvalPinned(s, 0, NilValue())
	if uv == nil {
		t.Fatalf("findOrCreateUpvalPinned at exact limit failed")
	}
	if co.hdr.Flags&thFlagInTwups == 0 {
		t.Fatalf("expected thread to be tracked in twups")
	}
	if got := s.BudgetUsage(); got > base+exact {
		t.Fatalf("BudgetUsage=%d exceeded exact limit=%d after upval", got, base+exact)
	}
}

func TestPR02TempRootsSpillAndImmUpvalTokensAccounting(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.CollectFull()

	// 1. tempRoots heap spill (> len(tempRootsBuf)) is reflected in MetaBytes.
	tb, err := s.NewTable(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	tbVal := TableValue(tb)
	mark := s.PinTempMark()
	baseMeta := s.MemoryStats().MetaBytes
	for range len(s.tempRootsBuf) {
		s.PinTemp(tbVal)
	}
	if got := s.MemoryStats().MetaBytes; got != baseMeta {
		t.Fatalf("inline tempRoots grew MetaBytes: base=%d got=%d", baseMeta, got)
	}
	for range 8 {
		s.PinTemp(tbVal)
	}
	spillMeta := s.MemoryStats().MetaBytes
	wantSpill := baseMeta + int64(cap(s.tempRoots))*int64(unsafe.Sizeof(arena.ObjRef(0)))
	if spillMeta != wantSpill {
		t.Fatalf("spilled tempRoots MetaBytes = %d, want %d", spillMeta, wantSpill)
	}
	s.UnpinTemp(mark)
	if got := s.MemoryStats().MetaBytes; got != baseMeta {
		t.Fatalf("UnpinTemp(0) retained spilled tempRoots: got MetaBytes=%d, want %d", got, baseMeta)
	}

	// Nested spill and restore back into inline tempRootsBuf preserves outer roots.
	outerMark := s.PinTempMark()
	for range 3 {
		s.PinTemp(tbVal)
	}
	innerMark := s.PinTempMark()
	for range 16 {
		s.PinTemp(tbVal)
	}
	if cap(s.tempRoots) <= len(s.tempRootsBuf) {
		t.Fatalf("expected nested PinTemp to spill tempRoots, cap=%d", cap(s.tempRoots))
	}
	s.UnpinTemp(innerMark)
	if len(s.tempRoots) != 3 || cap(s.tempRoots) != len(s.tempRootsBuf) {
		t.Fatalf("nested UnpinTemp did not restore inline tempRootsBuf: len=%d cap=%d", len(s.tempRoots), cap(s.tempRoots))
	}
	for i := range 3 {
		if s.tempRoots[i] != tb.self {
			t.Fatalf("outer tempRoot[%d] corrupted after nested restore: got %v, want %v", i, s.tempRoots[i], tb.self)
		}
	}
	if got := s.MemoryStats().MetaBytes; got != baseMeta {
		t.Fatalf("nested UnpinTemp retained spilled tempRoots: got MetaBytes=%d, want %d", got, baseMeta)
	}
	s.UnpinTemp(outerMark)

	// 2. immUpvalTokens budget check & MetaBytes billing.
	nf := &NativeFunc{Name: "upval_test", NumUpvals: 4, Fn: func(*State, []Value) ([]Value, error) { return nil, nil }}
	fnVal := s.allocStaticNative(nf)
	s.CollectFull()

	mapDelta := nextMapMetaDelta(len(s.immUpvalTokens), s.immUpvalTokensPeak, unsafe.Sizeof(uint32(0)), unsafe.Sizeof([]uint64(nil)))
	sliceDelta := int64(4) * int64(unsafe.Sizeof(uint64(0)))
	exact := mapDelta + sliceDelta
	base := s.BudgetUsage()

	s.SetMemoryLimit(base + exact - 1)
	if _, err := s.nativeUpvalID(fnVal, 0); !isMemError(err) {
		t.Fatalf("nativeUpvalID under exact-1 limit = %v, want not enough memory", err)
	}
	if got := s.BudgetUsage(); got > base+exact-1 {
		t.Fatalf("BudgetUsage=%d exceeded limit=%d after rejected nativeUpvalID", got, base+exact-1)
	}

	s.SetMemoryLimit(base + exact)
	id, err := s.nativeUpvalID(fnVal, 0)
	if err != nil || id == 0 {
		t.Fatalf("nativeUpvalID at exact limit = (%d, %v), want non-zero token", id, err)
	}
	if got := s.BudgetUsage(); got > base+exact {
		t.Fatalf("BudgetUsage=%d exceeded exact limit=%d after nativeUpvalID", got, base+exact)
	}

	// 3. Template.Clone syncs immUpvalTokensPeak & immUpvalTokenSliceBytes.
	tmpl, err := BuildTemplate(LibDebug, func(b *State) error {
		b.SetGlobal("ufn", b.allocStaticNative(&NativeFunc{
			Name:      "tmpl_upval_test",
			NumUpvals: 3,
			Fn:        func(*State, []Value) ([]Value, error) { return nil, nil },
		}))
		cl, err := b.LoadChunk([]byte(`return debug.upvalueid(ufn, 1)`), "@tmpl_upval")
		if err != nil {
			return err
		}
		_, err = b.Call(cl)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	cloned := tmpl.Clone(false)
	defer cloned.Close()
	if cloned.immUpvalTokensPeak != len(cloned.immUpvalTokens) || cloned.immUpvalTokensPeak == 0 {
		t.Fatalf("cloned immUpvalTokensPeak = %d, len = %d", cloned.immUpvalTokensPeak, len(cloned.immUpvalTokens))
	}
	if want := upvalTokensSliceBytes(cloned.immUpvalTokens); cloned.immUpvalTokenSliceBytes != want || want == 0 {
		t.Fatalf("cloned immUpvalTokenSliceBytes = %d, want %d", cloned.immUpvalTokenSliceBytes, want)
	}
}

func TestPR02LoadEmergencyGCSkipsFinalizers(t *testing.T) {
	s := NewState()
	defer s.Close()

	// Stop automatic GC, create an unreachable table with a __gc finalizer plus
	// reclaimable garbage so emergency GC frees headroom for Load("return 1").
	setup, err := s.LoadChunk([]byte(`
		collectgarbage("stop")
		gc_ran = 0
		do
			local dead = setmetatable({}, {
				__gc = function()
					gc_ran = gc_ran + 1
				end,
			})
			local pad = string.rep("x", 8192)
			_ = dead
			_ = pad
		end
	`), "@emg_fin_setup")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(setup); err != nil {
		t.Fatal(err)
	}

	// Set limit to current BudgetUsage so Load must run emergency GC.
	s.SetMemoryLimit(s.BudgetUsage())
	if _, err := s.LoadChunk([]byte("return 1"), "@emg_fin_load"); err != nil {
		t.Fatalf("LoadChunk after emergency GC failed: %v", err)
	}
	if got := s.GetGlobal("gc_ran").Int(); got != 0 {
		t.Fatalf("emergency GC during Load executed __gc finalizer: gc_ran=%d, want 0", got)
	}

	// Normal CollectFull must still execute the finalizer, and only once.
	s.SetMemoryLimit(0)
	s.CollectFull()
	s.CollectFull()
	if got := s.GetGlobal("gc_ran").Int(); got != 1 {
		t.Fatalf("normal CollectFull finalizer count = %d, want 1", got)
	}
}

func TestPR02SetUserdataGCRefsPreflightIncludesArenaMeta(t *testing.T) {
	for _, n := range []int{2, 8, 32, 128, 2048} {
		t.Run(fmt.Sprintf("refs_%d", n), func(t *testing.T) {
			s := NewState()
			defer s.Close()
			uVal, err := s.NewUserdata("ud", 0)
			if err != nil {
				t.Fatal(err)
			}
			pinU := mustRef(t, s, uVal)
			defer s.Unref(pinU)
			u := s.AsUserdata(uVal)

			refs := make([]Value, n)
			for i := range refs {
				refs[i] = IntValue(int64(i + 1))
			}

			s.CollectFull()
			reqBytes := int64(n) * int64(unsafe.Sizeof(Value{}))
			exact := arenaAllocSize(reqBytes) + s.arena.NextAllocMetaDelta(int(reqBytes))
			base := s.BudgetUsage()

			s.SetMemoryLimit(base + exact - 1)
			if err := s.SetUserdataGCRefs(u, refs); !isMemError(err) {
				t.Fatalf("SetUserdataGCRefs(%d) under exact-1 limit = %v, want memory error", n, err)
			}
			if got := s.BudgetUsage(); got > base+exact-1 {
				t.Fatalf("BudgetUsage=%d exceeded limit=%d after rejected SetUserdataGCRefs(%d)", got, base+exact-1, n)
			}
			if u.nGCRefs != 0 || u.gcRefsRef != arena.NullRef {
				t.Fatalf("rejected SetUserdataGCRefs(%d) mutated userdata: nGCRefs=%d ref=%v", n, u.nGCRefs, u.gcRefsRef)
			}

			s.SetMemoryLimit(base + exact)
			if err := s.SetUserdataGCRefs(u, refs); err != nil {
				t.Fatalf("SetUserdataGCRefs(%d) at exact limit failed: %v", n, err)
			}
			if got := s.BudgetUsage(); got > base+exact {
				t.Fatalf("BudgetUsage=%d exceeded exact limit=%d after SetUserdataGCRefs(%d)", got, base+exact, n)
			}
			if int(u.nGCRefs) != n {
				t.Fatalf("u.nGCRefs = %d, want %d", u.nGCRefs, n)
			}
		})
	}

	t.Run("replace_failure_atomicity", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		uVal, err := s.NewUserdata("ud_replace", 0)
		if err != nil {
			t.Fatal(err)
		}
		pinU := mustRef(t, s, uVal)
		defer s.Unref(pinU)
		u := s.AsUserdata(uVal)

		orig := []Value{IntValue(11), IntValue(22)}
		if err := s.SetUserdataGCRefs(u, orig); err != nil {
			t.Fatal(err)
		}
		origRef := u.gcRefsRef

		replacement := make([]Value, 32)
		for i := range replacement {
			replacement[i] = IntValue(int64(100 + i))
		}
		s.CollectFull()
		reqBytes := int64(len(replacement)) * int64(unsafe.Sizeof(Value{}))
		oldBytes := int64(s.arena.SlotSize(u.gcRefsRef))
		exact := (arenaAllocSize(reqBytes) - oldBytes) + s.arena.NextAllocMetaDelta(int(reqBytes))
		base := s.BudgetUsage()

		s.SetMemoryLimit(base + exact - 1)
		if err := s.SetUserdataGCRefs(u, replacement); !isMemError(err) {
			t.Fatalf("replacing SetUserdataGCRefs under exact-1 limit = %v, want memory error", err)
		}
		if u.gcRefsRef != origRef || u.nGCRefs != 2 {
			t.Fatalf("failed replace mutated existing refs: ref=%v/%v nGCRefs=%d", u.gcRefsRef, origRef, u.nGCRefs)
		}
		got := arena.SliceFast[Value](s.arena, u.gcRefsRef, 0, int(u.nGCRefs))
		if got[0].Int() != 11 || got[1].Int() != 22 {
			t.Fatalf("existing refs corrupted after failed replace: got [%d, %d]", got[0].Int(), got[1].Int())
		}
	})
}

func TestPR02SetUserdataGCRefsShrinkAndTempRootCleanup(t *testing.T) {
	// 1. Shrinking from 128 GC-object refs to 2/8/16/32 under limit == BudgetUsage must succeed
	//    (oldBytes offsets newBytes + metaDelta) and keep BudgetUsage <= limit.
	for _, n := range []int{2, 8, 16, 32} {
		t.Run(fmt.Sprintf("shrink_128_to_%d", n), func(t *testing.T) {
			s := NewState()
			defer s.Close()
			uVal, err := s.NewUserdata("ud_shrink", 0)
			if err != nil {
				t.Fatal(err)
			}
			pinU := mustRef(t, s, uVal)
			defer s.Unref(pinU)
			u := s.AsUserdata(uVal)

			initRefs := make([]Value, 128)
			for i := range initRefs {
				initRefs[i] = uVal
			}
			if err := s.SetUserdataGCRefs(u, initRefs); err != nil {
				t.Fatal(err)
			}
			s.CollectFull()
			s.CollectFull()

			limit := s.BudgetUsage()
			s.SetMemoryLimit(limit)
			shrinkRefs := make([]Value, n)
			for i := range shrinkRefs {
				shrinkRefs[i] = uVal
			}
			if err := s.SetUserdataGCRefs(u, shrinkRefs); err != nil {
				t.Fatalf("shrinking SetUserdataGCRefs(128 -> %d) under exact limit=%d failed: %v", n, limit, err)
			}
			if got := s.BudgetUsage(); got > limit {
				t.Fatalf("shrinking SetUserdataGCRefs(128 -> %d) exceeded limit: budget=%d > limit=%d", n, got, limit)
			}
			if int(u.nGCRefs) != n {
				t.Fatalf("u.nGCRefs = %d, want %d", u.nGCRefs, n)
			}
		})
	}

	// 2. Failing SetUserdataGCRefs with 8/16/32 GC-object refs must not leave spilled tempRoots
	//    billed over limit after OOM rejection.
	for _, n := range []int{8, 16, 32} {
		t.Run(fmt.Sprintf("oom_gc_refs_%d_no_overshoot", n), func(t *testing.T) {
			s := NewState()
			defer s.Close()
			uVal, err := s.NewUserdata("ud_oom", 0)
			if err != nil {
				t.Fatal(err)
			}
			pinU := mustRef(t, s, uVal)
			defer s.Unref(pinU)
			u := s.AsUserdata(uVal)

			orig := []Value{uVal, uVal}
			if err := s.SetUserdataGCRefs(u, orig); err != nil {
				t.Fatal(err)
			}
			origRef := u.gcRefsRef
			s.CollectFull()
			s.CollectFull()

			limit := s.BudgetUsage()
			s.SetMemoryLimit(limit)
			refs := make([]Value, n)
			for i := range refs {
				refs[i] = uVal
			}
			if err := s.SetUserdataGCRefs(u, refs); !isMemError(err) {
				t.Fatalf("SetUserdataGCRefs(%d) under zero headroom = %v, want memory error", n, err)
			}
			if got := s.BudgetUsage(); got > limit {
				t.Fatalf("rejected SetUserdataGCRefs(%d) left BudgetUsage=%d > limit=%d (overshoot=%d, tempRoots cap=%d)",
					n, got, limit, got-limit, cap(s.tempRoots))
			}
			if u.gcRefsRef != origRef || u.nGCRefs != 2 {
				t.Fatalf("rejected SetUserdataGCRefs(%d) mutated userdata: ref=%v/%v nGCRefs=%d", n, u.gcRefsRef, origRef, u.nGCRefs)
			}
		})
	}

	// 3. Emergency GC during SetUserdataGCRefs with 16 unpinned GC-object refs must keep all refs
	//    alive while reclaiming unrelated garbage and release spilled tempRoots before post-GC check.
	t.Run("emergency_gc_roots_16_refs_and_cleans_spill", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		uVal, err := s.NewUserdata("ud_emg", 0)
		if err != nil {
			t.Fatal(err)
		}
		pinU := mustRef(t, s, uVal)
		defer s.Unref(pinU)
		u := s.AsUserdata(uVal)

		refs := make([]Value, 16)
		for i := range refs {
			tb, err := s.NewTable(0, 0)
			if err != nil {
				t.Fatal(err)
			}
			refs[i] = TableValue(tb)
		}
		// Allocate reclaimable garbage so emergency GC frees headroom.
		if _, err := s.Intern(strings.Repeat("z", 32*1024)); err != nil {
			t.Fatal(err)
		}

		// Limit equals current usage so SetUserdataGCRefs must trigger emergency GC.
		limit := s.BudgetUsage()
		s.SetMemoryLimit(limit)
		if err := s.SetUserdataGCRefs(u, refs); err != nil {
			t.Fatalf("SetUserdataGCRefs(16) with reclaimable garbage failed: %v", err)
		}
		if got := s.BudgetUsage(); got > limit {
			t.Fatalf("BudgetUsage=%d > limit=%d after SetUserdataGCRefs(16)", got, limit)
		}
		if cap(s.tempRoots) > len(s.tempRootsBuf) {
			t.Fatalf("spilled tempRoots not restored after SetUserdataGCRefs(16): cap=%d", cap(s.tempRoots))
		}
		for i, rv := range u.gcRefsSlice(s.arena) {
			if !s.IsLive(rv) {
				t.Fatalf("ref[%d] was swept during emergency GC", i)
			}
		}
	})
}

func TestPR02GMatchIteratorValidUnderTightMemory(t *testing.T) {
	// Sweep tight headrooms around string.gmatch('ab', '.') construction:
	// every call must either fail cleanly with OOM or return a working iterator
	// whose upvalue #3 carries a valid *gmatchState and yields "a", "b", nil.
	var oomCount, finiteOkCount int
	headrooms := make([]int64, 0, 128)
	for h := int64(0); h <= 2048; h += 8 {
		headrooms = append(headrooms, h)
	}
	headrooms = append(headrooms, -1) // unlimited control

	for _, headroom := range headrooms {
		s := NewState()
		cl, err := s.LoadChunk([]byte(`return string.gmatch('ab', '.')`), "=gmatch_tight")
		if err != nil {
			s.Close()
			t.Fatal(err)
		}
		pinCL := mustRef(t, s, cl)
		s.CollectFull()
		s.CollectFull()

		if headroom >= 0 {
			s.SetMemoryLimit(s.BudgetUsage() + headroom)
		}
		res, callErr := s.Call(cl)
		s.SetMemoryLimit(0)
		s.Unref(pinCL)

		if callErr != nil {
			if headroom < 0 {
				s.Close()
				t.Fatalf("unlimited gmatch failed: %v", callErr)
			}
			if !isMemError(callErr) {
				s.Close()
				t.Fatalf("headroom=%d: unexpected non-memory error: %v", headroom, callErr)
			}
			oomCount++
			s.Close()
			continue
		}
		if headroom >= 0 {
			finiteOkCount++
		}
		if len(res) != 1 || !res[0].IsNative() {
			s.Close()
			t.Fatalf("headroom=%d: unexpected gmatch return %v", headroom, res)
		}
		iter := res[0]
		pinIter := mustRef(t, s, iter)

		uv, ok := s.nativeUpvalGet(iter, 2)
		if !ok || !uv.IsUserdata() {
			s.Unref(pinIter)
			s.Close()
			t.Fatalf("headroom=%d: missing gmatch state userdata upvalue", headroom)
		}
		if gs, ok := s.UserdataData[*gmatchState](s.AsUserdata(uv)); !ok || gs == nil {
			s.Unref(pinIter)
			s.Close()
			t.Fatalf("headroom=%d: gmatch upvalue #3 lost *gmatchState payload", headroom)
		}

		for step, want := range []string{"a", "b"} {
			out, ierr := s.Call(iter)
			if ierr != nil || len(out) != 1 || !out[0].IsString() || s.AsString(out[0]).Str() != want {
				s.Unref(pinIter)
				s.Close()
				t.Fatalf("headroom=%d step=%d: got (%v, %v), want %q", headroom, step, out, ierr, want)
			}
		}
		out, ierr := s.Call(iter)
		s.Unref(pinIter)
		s.Close()
		if ierr != nil || len(out) != 0 {
			t.Fatalf("headroom=%d end: got (%v, %v), want 0 results", headroom, out, ierr)
		}
	}
	if oomCount == 0 || finiteOkCount == 0 {
		t.Fatalf("expected both OOM and finite-limit success across sweep: oom=%d finiteOk=%d", oomCount, finiteOkCount)
	}

	// NewNative must also root nf.upvals across emergency GC and propagate cancellation errors.
	t.Run("new_native_roots_upvals_and_propagates_cancel", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		uVal, err := s.NewUserdata("payload", 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Intern(strings.Repeat("g", 32*1024)); err != nil {
			t.Fatal(err)
		}
		s.SetMemoryLimit(s.BudgetUsage())
		nf := &NativeFunc{
			Name:        "test_upval_root",
			NumUpvals:   1,
			Collectable: true,
			upvals:      []Value{uVal},
			Fn:          func(*State, []Value) ([]Value, error) { return nil, nil },
		}
		nv, err := s.NewNative(nf)
		if err != nil {
			t.Fatalf("NewNative with reclaimable garbage failed: %v", err)
		}
		uv, ok := s.nativeUpvalGet(nv, 0)
		if !ok || !uv.IsUserdata() || !s.IsLive(uv) {
			t.Fatalf("upvalue swept during NewNative emergency GC")
		}
		if got, ok := s.UserdataData[string](s.AsUserdata(uv)); !ok || got != "payload" {
			t.Fatalf("userdata payload lost: got (%q, %v)", got, ok)
		}

		// Pin nv so uVal stays live across CollectFull, then test pre-canceled context propagation.
		pinNV := mustRef(t, s, nv)
		defer s.Unref(pinNV)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		s.SetContext(ctx)
		s.CollectFull()
		s.SetMemoryLimit(s.BudgetUsage())
		if _, err := s.NewNative(&NativeFunc{
			Name:        "test_cancel",
			NumUpvals:   1,
			Collectable: true,
			upvals:      []Value{uVal},
			Fn:          func(*State, []Value) ([]Value, error) { return nil, nil },
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from NewNative, got %v", err)
		}
	})
}

func TestPR02NestedTempRootsNoOvershoot(t *testing.T) {
	setupOuter := func(t *testing.T, s *State, depth int) ([]arena.ObjRef, int) {
		t.Helper()
		mark := s.PinTempMark()
		outer := make([]arena.ObjRef, depth)
		for i := range depth {
			tb, err := s.NewTable(0, 0)
			if err != nil {
				t.Fatal(err)
			}
			s.PinTemp(TableValue(tb))
			outer[i] = tb.self
		}
		return outer, mark
	}
	verifyOuter := func(t *testing.T, s *State, outer []arena.ObjRef, wantCap int, limit int64, label string) {
		t.Helper()
		if got := s.BudgetUsage(); got > limit {
			t.Fatalf("%s: BudgetUsage=%d > limit=%d (overshoot=%d, tempRoots len=%d cap=%d wantCap=%d)",
				label, got, limit, got-limit, len(s.tempRoots), cap(s.tempRoots), wantCap)
		}
		if len(s.tempRoots) != len(outer) || cap(s.tempRoots) != wantCap {
			t.Fatalf("%s: tempRoots len/cap = %d/%d, want %d/%d", label, len(s.tempRoots), cap(s.tempRoots), len(outer), wantCap)
		}
		for i, want := range outer {
			if s.tempRoots[i] != want {
				t.Fatalf("%s: outer tempRoot[%d] = %v, want %v", label, i, s.tempRoots[i], want)
			}
		}
	}

	for _, depth := range []int{0, 8, 9, 16, 17} {
		t.Run(fmt.Sprintf("outer_%d", depth), func(t *testing.T) {
			// Case 1: replace with 16 GC-object refs under limit == BudgetUsage -> OOM, 0 overshoot.
			t.Run("replace_16_oom", func(t *testing.T) {
				s := NewState()
				defer s.Close()
				uVal, err := s.NewUserdata("ud", 0)
				if err != nil {
					t.Fatal(err)
				}
				pinU := mustRef(t, s, uVal)
				defer s.Unref(pinU)
				u := s.AsUserdata(uVal)
				if err := s.SetUserdataGCRefs(u, []Value{uVal, uVal}); err != nil {
					t.Fatal(err)
				}
				origRef := u.gcRefsRef

				outer, mark := setupOuter(t, s, depth)
				defer s.UnpinTemp(mark)
				s.CollectFull()
				s.CollectFull()

				outerCap := cap(s.tempRoots)
				limit := s.BudgetUsage()
				s.SetMemoryLimit(limit)
				refs := make([]Value, 16)
				for i := range refs {
					refs[i] = uVal
				}
				if err := s.SetUserdataGCRefs(u, refs); !isMemError(err) {
					t.Fatalf("expected memory error, got %v", err)
				}
				verifyOuter(t, s, outer, outerCap, limit, "replace_16_oom")
				if u.gcRefsRef != origRef || u.nGCRefs != 2 {
					t.Fatalf("failed replace mutated userdata")
				}
			})

			// Case 2: empty userdata set 2 string refs under limit == BudgetUsage -> OOM, 0 overshoot.
			t.Run("empty_ud_2_strings_oom", func(t *testing.T) {
				s := NewState()
				defer s.Close()
				uVal, err := s.NewUserdata("ud2", 0)
				if err != nil {
					t.Fatal(err)
				}
				pinU := mustRef(t, s, uVal)
				defer s.Unref(pinU)
				s1, err := s.Intern("alpha_nested_ref")
				if err != nil {
					t.Fatal(err)
				}
				s2, err := s.Intern("beta_nested_ref")
				if err != nil {
					t.Fatal(err)
				}
				pin1 := mustRef(t, s, StringValue(s1))
				pin2 := mustRef(t, s, StringValue(s2))
				defer s.Unref(pin1)
				defer s.Unref(pin2)

				outer, mark := setupOuter(t, s, depth)
				defer s.UnpinTemp(mark)
				s.CollectFull()
				s.CollectFull()

				outerCap := cap(s.tempRoots)
				limit := s.BudgetUsage()
				s.SetMemoryLimit(limit)
				if err := s.SetUserdataGCRefs(s.AsUserdata(uVal), []Value{StringValue(s1), StringValue(s2)}); !isMemError(err) {
					t.Fatalf("expected memory error, got %v", err)
				}
				verifyOuter(t, s, outer, outerCap, limit, "empty_ud_2_strings_oom")
			})

			// Case 3: 9th Ref (checkMemWithRoots overflow path) under limit == BudgetUsage -> OOM, 0 overshoot.
			t.Run("ref_9th_oom", func(t *testing.T) {
				s := NewState()
				defer s.Close()
				var pins []int
				for range len(s.pinnedInline) {
					tb, err := s.NewTable(0, 0)
					if err != nil {
						t.Fatal(err)
					}
					pins = append(pins, mustRef(t, s, TableValue(tb)))
				}
				defer func() {
					for _, id := range pins {
						s.Unref(id)
					}
				}()
				outer, mark := setupOuter(t, s, depth)
				defer s.UnpinTemp(mark)
				s.CollectFull()
				s.CollectFull()

				extraTbl, err := s.NewTable(0, 0)
				if err != nil {
					t.Fatal(err)
				}
				outerCap := cap(s.tempRoots)
				limit := s.BudgetUsage()
				s.SetMemoryLimit(limit)
				if id, err := s.Ref(TableValue(extraTbl)); !isMemError(err) || id != 0 {
					t.Fatalf("expected (0, memory error), got (%d, %v)", id, err)
				}
				if !s.IsLive(TableValue(extraTbl)) {
					t.Fatalf("ref_9th_oom: extraTbl was swept during emergency GC")
				}
				verifyOuter(t, s, outer, outerCap, limit, "ref_9th_oom")
			})

			// Case 4: success path under emergency GC and cancellation path both restore outer slice header.
			t.Run("success_and_cancel_restore_outer", func(t *testing.T) {
				s := NewState()
				defer s.Close()
				uVal, err := s.NewUserdata("ud_sc", 0)
				if err != nil {
					t.Fatal(err)
				}
				pinU := mustRef(t, s, uVal)
				defer s.Unref(pinU)

				outer, mark := setupOuter(t, s, depth)
				defer s.UnpinTemp(mark)
				outerCap := cap(s.tempRoots)

				// Allocate reclaimable garbage so emergency GC succeeds.
				if _, err := s.Intern(strings.Repeat("q", 32*1024)); err != nil {
					t.Fatal(err)
				}
				limit := s.BudgetUsage()
				s.SetMemoryLimit(limit)
				refs := make([]Value, 16)
				for i := range refs {
					refs[i] = uVal
				}
				if err := s.SetUserdataGCRefs(s.AsUserdata(uVal), refs); err != nil {
					t.Fatalf("expected success after reclaiming garbage, got %v", err)
				}
				verifyOuter(t, s, outer, outerCap, limit, "success_restore_outer")

				// Cancellation path via checkMemWithRoots (9th Ref) with pre-canceled context.
				s.SetMemoryLimit(0)
				var pins []int
				for len(pins) < len(s.pinnedInline)-1 {
					pins = append(pins, mustRef(t, s, IntValue(1)))
				}
				defer func() {
					for _, id := range pins {
						s.Unref(id)
					}
				}()
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				s.SetContext(ctx)
				s.CollectFull()
				limit2 := s.BudgetUsage()
				s.SetMemoryLimit(limit2)
				if _, err := s.Ref(uVal); !errors.Is(err, context.Canceled) {
					t.Fatalf("expected context.Canceled from 9th Ref, got %v", err)
				}
				verifyOuter(t, s, outer, outerCap, limit2, "cancel_restore_outer")
			})
		})
	}
}

func TestPR02SubClosureArenaMetaBudget(t *testing.T) {
	s := NewState()
	defer s.Close()

	fn, err := s.LoadChunk([]byte(`
		return function()
			return function() return 1 end
		end
	`), "=subclosure_meta")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(fn)
	if err != nil || len(res) != 1 {
		t.Fatalf("load factory: res=%v err=%v", res, err)
	}
	factory := res[0]
	pinFactory := mustRef(t, s, factory)
	defer s.Unref(pinFactory)

	// Collect the top-level chunk before filling the Closure size-class page so
	// subsequent CollectFull does not free a 32B slot on the page we just filled.
	s.CollectFull()
	s.CollectFull()

	// Fill the Closure size-class page until the next Closure allocation opens a new page.
	clSz := int(unsafe.Sizeof(Closure{}))
	var pads []int
	for s.arena.NextAllocMetaDelta(clSz) == 0 {
		padRes, err := s.Call(factory)
		if err != nil || len(padRes) != 1 {
			t.Fatalf("pad sub-closure: res=%v err=%v", padRes, err)
		}
		pads = append(pads, mustRef(t, s, padRes[0]))
	}
	defer func() {
		for _, id := range pads {
			s.Unref(id)
		}
	}()
	s.CollectFull()
	s.CollectFull()

	metaDelta := s.arena.NextAllocMetaDelta(clSz)
	if metaDelta <= 0 {
		t.Fatalf("expected positive Closure page metadata delta, got %d", metaDelta)
	}
	exact := arenaRoundedBytes(clSz) + metaDelta
	base := s.BudgetUsage()

	s.SetMemoryLimit(base + exact - 1)
	if _, err := s.Call(factory); !isMemError(err) {
		t.Fatalf("sub-closure under exact-1 limit = %v, want memory error", err)
	}
	if got := s.BudgetUsage(); got > base+exact-1 {
		t.Fatalf("sub-closure OOM overshot limit: budget=%d > limit=%d", got, base+exact-1)
	}

	s.SetMemoryLimit(base + exact)
	out, err := s.Call(factory)
	if err != nil || len(out) != 1 || !out[0].IsClosure() {
		t.Fatalf("sub-closure at exact limit = (%v, %v), want closure", out, err)
	}
	if got := s.BudgetUsage(); got > base+exact {
		t.Fatalf("sub-closure at exact limit overshot: budget=%d > limit=%d", got, base+exact)
	}
}

func TestPR02DebugUpvalueIDDynamicNativeArenaMetaBudget(t *testing.T) {
	s := NewState()
	defer s.Close()

	cl, err := s.LoadChunk([]byte(`return string.gmatch('ab', '.')`), "=upvalid_meta")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil || len(res) != 1 || !res[0].IsNative() {
		t.Fatalf("gmatch: res=%v err=%v", res, err)
	}
	iter := res[0]
	pinIter := mustRef(t, s, iter)
	defer s.Unref(pinIter)
	an := s.asArenaNative(iter)
	total := max(int(an.nUpvals), int(an.numUpvals))
	needBytes := total * 8

	// Fill the size class for upvalIDsRef until the next allocation opens a new page.
	var refs []arena.ObjRef
	for s.arena.NextAllocMetaDelta(needBytes) == 0 {
		r, err := s.arena.Alloc(needBytes)
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, r)
	}
	defer func() {
		for _, r := range refs {
			s.arena.Free(r)
		}
	}()
	s.CollectFull()
	s.CollectFull()

	if s.arena.NextAllocMetaDelta(needBytes) <= 0 {
		t.Fatalf("expected positive page metadata delta for %d bytes", needBytes)
	}
	exact := s.arenaAllocCost(needBytes)
	base := s.BudgetUsage()

	s.SetMemoryLimit(base + exact - 1)
	if _, err := an.upvalID(s, 0); !isMemError(err) {
		t.Fatalf("upvalID under exact-1 limit = %v, want memory error", err)
	}
	if an.upvalIDsRef != arena.NullRef {
		t.Fatalf("rejected upvalID attached upvalIDsRef=%v", an.upvalIDsRef)
	}
	if got := s.BudgetUsage(); got > base+exact-1 {
		t.Fatalf("upvalID OOM overshot limit: budget=%d > limit=%d", got, base+exact-1)
	}

	s.SetMemoryLimit(base + exact)
	id, err := an.upvalID(s, 0)
	if err != nil || id == 0 {
		t.Fatalf("upvalID at exact limit = (%d, %v), want non-zero token", id, err)
	}
	if got := s.BudgetUsage(); got > base+exact {
		t.Fatalf("upvalID at exact limit overshot: budget=%d > limit=%d", got, base+exact)
	}
}

func TestPR02BorrowedStackGrowthDeferredFreesBudget(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.CollectFull()
	s.CollectFull()

	th := s.mainThread()
	origRef := th.stackRef
	origLen := th.stackLen
	// Simulate an active borrowed-stack native call.
	th.nativeArgsDepth = 1
	defer func() {
		if th.nativeArgsDepth > 0 {
			_ = th.finishNativeArgs(s, nil)
		}
	}()

	// Non-emergency CollectFull must not shrink or free a borrowed stack.
	s.CollectFull()
	if th.stackRef != origRef {
		t.Fatalf("CollectFull replaced borrowed stackRef: got %v, want %v", th.stackRef, origRef)
	}

	// Trigger stack growth while deferredStackFrees is at its 0 -> 8 growth boundary.
	need := th.stackLen + 1
	newSize := th.stackLen * 2
	for newSize < need+stackSlack {
		newSize *= 2
	}
	deferDelta := nextSliceMetaDelta(len(s.deferredStackFrees), cap(s.deferredStackFrees), unsafe.Sizeof(deferredStackFree{}))
	if deferDelta <= 0 {
		t.Fatalf("expected positive deferredStackFrees growth delta, got %d", deferDelta)
	}
	exact := s.arenaAllocCost(newSize*int(unsafe.Sizeof(Value{}))) + deferDelta
	base := s.BudgetUsage()

	s.SetMemoryLimit(base + exact - 1)
	if err := th.ensureStack(s, need); !isMemError(err) {
		t.Fatalf("borrowed ensureStack under exact-1 limit = %v, want memory error", err)
	}
	if th.stackRef != origRef || th.stackLen != origLen || len(s.deferredStackFrees) != 0 {
		t.Fatalf("rejected borrowed ensureStack mutated state: ref=%v/%v len=%d/%d deferred=%d",
			th.stackRef, origRef, th.stackLen, origLen, len(s.deferredStackFrees))
	}
	if got := s.BudgetUsage(); got > base+exact-1 {
		t.Fatalf("borrowed ensureStack OOM overshot limit: budget=%d > limit=%d", got, base+exact-1)
	}

	s.SetMemoryLimit(base + exact)
	if err := th.ensureStack(s, need); err != nil {
		t.Fatalf("borrowed ensureStack at exact limit failed: %v", err)
	}
	if len(s.deferredStackFrees) != 1 || s.deferredStackFrees[0].ref != origRef {
		t.Fatalf("expected old stack queued in deferredStackFrees, got %+v", s.deferredStackFrees)
	}
	if got := s.BudgetUsage(); got > base+exact {
		t.Fatalf("borrowed ensureStack at exact limit overshot: budget=%d > limit=%d", got, base+exact)
	}

	// finishNativeArgs releases the deferred stack buffer cleanly.
	_ = th.finishNativeArgs(s, nil)
	if len(s.deferredStackFrees) != 0 || s.arena.IsLive(origRef) {
		t.Fatalf("finishNativeArgs did not free deferred stack: len=%d live=%v", len(s.deferredStackFrees), s.arena.IsLive(origRef))
	}
}

func TestPR02NestedEnsureStackAndFramesNoTempRootsOvershoot(t *testing.T) {
	for _, depth := range []int{0, 8, 9, 16, 17} {
		t.Run(fmt.Sprintf("outer_%d", depth), func(t *testing.T) {
			s := NewState()
			defer s.Close()
			th := s.mainThread()

			mark := s.PinTempMark()
			defer s.UnpinTemp(mark)
			outer := make([]arena.ObjRef, depth)
			for i := range depth {
				tb, err := s.NewTable(0, 0)
				if err != nil {
					t.Fatal(err)
				}
				s.PinTemp(TableValue(tb))
				outer[i] = tb.self
			}
			args := make([]Value, 16)
			for i := range args {
				args[i] = ThreadValue(th)
			}

			s.CollectFull()
			s.CollectFull()
			outerCap := cap(s.tempRoots)
			limit := s.BudgetUsage()
			s.SetMemoryLimit(limit)

			if err := s.ensureStackWithRoots(th, th.stackLen+128, ThreadValue(th), args); !isMemError(err) {
				t.Fatalf("ensureStackWithRoots under zero headroom = %v, want memory error", err)
			}
			if got := s.BudgetUsage(); got > limit || len(s.tempRoots) != depth || cap(s.tempRoots) != outerCap {
				t.Fatalf("ensureStackWithRoots leaked tempRoots: budget=%d/%d len=%d/%d cap=%d/%d",
					got, limit, len(s.tempRoots), depth, cap(s.tempRoots), outerCap)
			}
			if err := s.ensureFrameCapWithRoots(th, th.framesCap+16, maxFrames, ThreadValue(th), args); !isMemError(err) {
				t.Fatalf("ensureFrameCapWithRoots under zero headroom = %v, want memory error", err)
			}
			if got := s.BudgetUsage(); got > limit || len(s.tempRoots) != depth || cap(s.tempRoots) != outerCap {
				t.Fatalf("ensureFrameCapWithRoots leaked tempRoots: budget=%d/%d len=%d/%d cap=%d/%d",
					got, limit, len(s.tempRoots), depth, cap(s.tempRoots), outerCap)
			}
			for i, want := range outer {
				if s.tempRoots[i] != want {
					t.Fatalf("outer tempRoot[%d] = %v, want %v", i, s.tempRoots[i], want)
				}
			}
		})
	}
}

func TestPR02LargeSpanReplaceFreeLargeIDsBudget(t *testing.T) {
	t.Run("arena_next_replace_meta_delta_exact", func(t *testing.T) {
		a := arena.New()
		defer a.Close()

		// Allocate 5 large spans so freeing them tests freeLargeIDs 0->4 and 4->8 transitions.
		const largeSz = arena.MaxSmallSize + 64
		var refs [5]arena.ObjRef
		for i := range refs {
			r, err := a.Alloc(largeSz)
			if err != nil {
				t.Fatal(err)
			}
			refs[i] = r
		}
		// Replace large -> large when freeLargeIDs is empty (cap 0 -> 4): Free grows freeLargeIDs.
		before := a.MetaBytes()
		want := a.NextReplaceMetaDelta(refs[0], largeSz+64)
		nr, err := a.Alloc(largeSz + 64)
		if err != nil {
			t.Fatal(err)
		}
		a.Free(refs[0])
		got := a.MetaBytes() - before
		if got != want {
			t.Fatalf("large replace (freeLargeIDs 0->4): got meta delta %d, want %d", got, want)
		}
		// Fill freeLargeIDs to cap=4 (already 1 from refs[0]), free 3 more -> len=4, cap=4.
		a.Free(refs[1])
		a.Free(refs[2])
		a.Free(refs[3])
		// Replace large -> small when freeLargeIDs is full (4 -> 8): Free grows freeLargeIDs.
		before2 := a.MetaBytes()
		want2 := a.NextReplaceMetaDelta(refs[4], 64)
		nr2, err := a.Alloc(64)
		if err != nil {
			t.Fatal(err)
		}
		a.Free(refs[4])
		got2 := a.MetaBytes() - before2
		if got2 != want2 {
			t.Fatalf("large->small replace (freeLargeIDs 4->8): got meta delta %d, want %d", got2, want2)
		}
		a.Free(nr)
		a.Free(nr2)
	})

	t.Run("set_userdata_gc_refs_large_replace_and_same_len_reuse", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		uVal, err := s.NewUserdata("ud_large", 0)
		if err != nil {
			t.Fatal(err)
		}
		pinU := mustRef(t, s, uVal)
		defer s.Unref(pinU)
		u := s.AsUserdata(uVal)

		// 2049 values * 16 bytes = 32784 bytes > MaxSmallSize (32768) -> large span.
		const nLarge = 2049
		refs1 := make([]Value, nLarge)
		for i := range refs1 {
			refs1[i] = IntValue(int64(i))
		}
		if err := s.SetUserdataGCRefs(u, refs1); err != nil {
			t.Fatal(err)
		}
		origRef := u.gcRefsRef
		if !origRef.IsLarge() {
			t.Fatalf("expected large gcRefsRef, got %v", origRef)
		}
		s.CollectFull()
		s.CollectFull()

		// Same-length update reuses u.gcRefsRef in-place with zero overshoot under exact budget.
		limitSame := s.BudgetUsage()
		s.SetMemoryLimit(limitSame)
		refsSame := make([]Value, nLarge)
		for i := range refsSame {
			refsSame[i] = uVal
		}
		if err := s.SetUserdataGCRefs(u, refsSame); err != nil {
			t.Fatalf("same-length SetUserdataGCRefs under exact limit failed: %v", err)
		}
		if u.gcRefsRef != origRef {
			t.Fatalf("same-length SetUserdataGCRefs reallocated: got %v, want %v", u.gcRefsRef, origRef)
		}
		if got := s.BudgetUsage(); got > limitSame {
			t.Fatalf("same-length SetUserdataGCRefs overshot limit: budget=%d > limit=%d", got, limitSame)
		}

		// Different-length large replacement accounts for freeLargeIDs growth (0 -> 4 = 16 bytes).
		s.SetMemoryLimit(0)
		s.CollectFull()
		refs2 := make([]Value, nLarge+1)
		for i := range refs2 {
			refs2[i] = IntValue(int64(i + 10))
		}
		reqBytes := len(refs2) * int(unsafe.Sizeof(Value{}))
		exact := s.arenaReplaceCost(u.gcRefsRef, reqBytes)
		base := s.BudgetUsage()

		s.SetMemoryLimit(base + exact - 1)
		if err := s.SetUserdataGCRefs(u, refs2); !isMemError(err) {
			t.Fatalf("large replace under exact-1 limit = %v, want memory error", err)
		}
		if u.gcRefsRef != origRef || int(u.nGCRefs) != nLarge {
			t.Fatalf("rejected large replace mutated userdata")
		}
		if got := s.BudgetUsage(); got > base+exact-1 {
			t.Fatalf("rejected large replace overshot limit: budget=%d > limit=%d", got, base+exact-1)
		}

		s.SetMemoryLimit(base + exact)
		if err := s.SetUserdataGCRefs(u, refs2); err != nil {
			t.Fatalf("large replace at exact limit failed: %v", err)
		}
		if got := s.BudgetUsage(); got > base+exact {
			t.Fatalf("large replace at exact limit overshot: budget=%d > limit=%d", got, base+exact)
		}
		if int(u.nGCRefs) != nLarge+1 {
			t.Fatalf("u.nGCRefs = %d, want %d", u.nGCRefs, nLarge+1)
		}
	})
}

func TestPR02SetHostHookBudgetAndInPlaceReuse(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.CollectFull()

	// Fill goRefs until the next allocation will trigger a GoRefs slice growth.
	for s.goRefs.NextAllocMetaDelta() == 0 {
		u, err := s.NewUserdata(struct{}{}, 0)
		if err != nil {
			t.Fatalf("NewUserdata failed: %v", err)
		}
		mustRef(t, s, u)
	}
	growDelta := s.goRefs.NextAllocMetaDelta()
	if growDelta <= 0 {
		t.Fatalf("expected positive GoRefs NextAllocMetaDelta, got %d", growDelta)
	}

	s.CollectFull()
	base := s.BudgetUsage()
	limit := base + growDelta - 1
	s.SetMemoryLimit(limit)

	calledA := 0
	hookA := func(_ *State, _ *Thread, _ HookEvent, _ int) error {
		calledA++
		return nil
	}
	if err := s.SetHostHook(nil, hookA, HookMaskCount, 1); !isMemError(err) {
		t.Fatalf("SetHostHook under GoRefs growth exact-1 = %v, want memory error", err)
	}
	if got := s.BudgetUsage(); got > limit {
		t.Fatalf("rejected SetHostHook overshot limit: budget=%d > limit=%d", got, limit)
	}
	if mt := s.mainThread(); mt.hostHookRef != 0 || mt.hookMask != 0 {
		t.Fatalf("rejected SetHostHook mutated hook state: ref=%d mask=%d", mt.hostHookRef, mt.hookMask)
	}

	// Installing hookA succeeds once the GoRefs growth fits.
	s.SetMemoryLimit(base + growDelta)
	if err := s.SetHostHook(nil, hookA, HookMaskCount, 1); err != nil {
		t.Fatalf("SetHostHook at exact limit failed: %v", err)
	}
	origRef := s.mainThread().hostHookRef
	if origRef == 0 {
		t.Fatalf("expected non-zero hostHookRef after SetHostHook")
	}

	// Fill goRefs again to next growth boundary, then replace hookA with hookB at 0 headroom.
	// In-place slot reuse must succeed with 0 net growth.
	s.SetMemoryLimit(0)
	for s.goRefs.NextAllocMetaDelta() == 0 {
		u, err := s.NewUserdata(struct{}{}, 0)
		if err != nil {
			t.Fatalf("NewUserdata failed: %v", err)
		}
		mustRef(t, s, u)
	}
	s.CollectFull()
	zeroHeadroomLimit := s.BudgetUsage()
	s.SetMemoryLimit(zeroHeadroomLimit)

	calledB := 0
	hookB := func(_ *State, _ *Thread, _ HookEvent, _ int) error {
		calledB++
		return nil
	}
	if err := s.SetHostHook(nil, hookB, HookMaskCount, 1); err != nil {
		t.Fatalf("in-place SetHostHook replacement at 0 headroom failed: %v", err)
	}
	if s.mainThread().hostHookRef != origRef {
		t.Fatalf("expected in-place hostHookRef reuse (%d), got %d", origRef, s.mainThread().hostHookRef)
	}
	if got := s.BudgetUsage(); got > zeroHeadroomLimit {
		t.Fatalf("in-place SetHostHook overshot limit: budget=%d > limit=%d", got, zeroHeadroomLimit)
	}

	// Verify a fresh thread cannot bypass GoRefs growth on SetHostHook either.
	s.SetMemoryLimit(0)
	coFn, err := s.LoadChunk([]byte(`return function() end`), "=co_hook")
	if err != nil {
		t.Fatalf("LoadChunk failed: %v", err)
	}
	coRes, err := s.Call(coFn)
	if err != nil || len(coRes) != 1 {
		t.Fatalf("Call failed: res=%v err=%v", coRes, err)
	}
	co, err := s.NewThread(coRes[0])
	if err != nil {
		t.Fatalf("NewThread failed: %v", err)
	}
	mustRef(t, s, ThreadValue(co))
	for s.goRefs.NextAllocMetaDelta() == 0 {
		u, err := s.NewUserdata(struct{}{}, 0)
		if err != nil {
			t.Fatalf("NewUserdata failed: %v", err)
		}
		mustRef(t, s, u)
	}
	s.CollectFull()
	coLimit := s.BudgetUsage()
	s.SetMemoryLimit(coLimit)
	if err := s.SetHostHook(co, hookA, HookMaskCount, 1); !isMemError(err) {
		t.Fatalf("thread SetHostHook at 0 headroom = %v, want memory error", err)
	}
	if got := s.BudgetUsage(); got > coLimit {
		t.Fatalf("rejected thread SetHostHook overshot limit: budget=%d > limit=%d", got, coLimit)
	}
	if co.hostHookRef != 0 || co.hookMask != 0 {
		t.Fatalf("rejected thread SetHostHook mutated thread hook state")
	}
	_ = calledA
	_ = calledB
}

func TestPR02DebugSetHookAndStdlibInternBudget(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	fn, err := s.LoadChunk([]byte(`return function() debug.sethook(function() end, "l") end`), "=debug_sethook")
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	res, err := s.Call(fn)
	if err != nil || len(res) != 1 {
		t.Fatalf("setup call failed: res=%v err=%v", res, err)
	}
	mustRef(t, s, res[0])

	s.CollectFull()
	limit := s.BudgetUsage()
	s.SetMemoryLimit(limit)

	_, callErr := s.Call(res[0])
	if !isMemError(callErr) {
		t.Fatalf("debug.sethook at 0 headroom = %v, want memory error", callErr)
	}
	if got := s.BudgetUsage(); got > limit {
		t.Fatalf("debug.sethook overshot limit: budget=%d > limit=%d", got, limit)
	}
}

func TestPR02CheckMemDynamicRecomputesAfterEmergencyGC(t *testing.T) {
	s := NewState()
	defer s.Close()

	// Anchor one live short string of the same size class so its arena page stays mapped
	// across emergency GC, then fill the short-string table with dead short strings until
	// nextBucketGrowDelta() > 0. Emergency GC sweeps the dead short strings so post-GC
	// nextBucketGrowDelta() drops to 0, allowing s.Intern to succeed even though pre-GC
	// delta exceeded the headroom.
	anchor, err := s.Intern("surviving_anchor_00")
	if err != nil {
		t.Fatalf("anchor Intern failed: %v", err)
	}
	mustRef(t, s, StringValue(anchor))
	for i := 0; s.intern.nextBucketGrowDelta() == 0 && i < 20000; i++ {
		if _, err := s.Intern(fmt.Sprintf("dead_short_%08d", i)); err != nil {
			t.Fatalf("setup Intern failed: %v", err)
		}
	}
	growBefore := s.intern.nextBucketGrowDelta()
	if growBefore <= 0 {
		t.Fatalf("failed to reach short-string bucket growth boundary")
	}

	// Set a limit strictly below (BudgetUsage + growBefore) so pre-GC preflight triggers
	// emergency GC; after dead short strings are swept, post-GC calcNeed() fits easily.
	before := s.BudgetUsage()
	limit := before + growBefore - 1
	s.SetMemoryLimit(limit)

	ls, err := s.Intern("surviving_fresh_key")
	if err != nil {
		t.Fatalf("s.Intern after emergency GC bucket reclaim failed: %v", err)
	}
	if ls.Str() != "surviving_fresh_key" {
		t.Fatalf("unexpected interned string %q", ls.Str())
	}
	if got := s.BudgetUsage(); got > limit {
		t.Fatalf("s.Intern overshot limit: budget=%d > limit=%d", got, limit)
	}
}

func TestPR02TableBatchReplaceAndDemoteBudget(t *testing.T) {
	t.Run("NextBatchReplaceMetaDeltaExact", func(t *testing.T) {
		a := arena.New()
		defer a.Close()

		// Allocate two large buffers and keep references, plus fill largeFree to capacity.
		const largeSz = 16384
		var refs []arena.ObjRef
		for i := 0; i < 64; i++ {
			r, err := a.Alloc(largeSz)
			if err != nil {
				t.Fatalf("Alloc failed: %v", err)
			}
			refs = append(refs, r)
		}
		// Free half to populate largeFree slice.
		for i := 0; i < len(refs); i += 2 {
			a.Free(refs[i])
		}
		freeBatch := []arena.ObjRef{refs[1], refs[3]}
		allocSizes := []int{largeSz * 2, 64}
		predicted := a.NextBatchReplaceMetaDelta(freeBatch, allocSizes...)
		beforeMeta := a.MetaBytes()
		r1, err := a.Alloc(allocSizes[0])
		if err != nil {
			t.Fatalf("Alloc 0 failed: %v", err)
		}
		r2, err := a.Alloc(allocSizes[1])
		if err != nil {
			t.Fatalf("Alloc 1 failed: %v", err)
		}
		for _, fr := range freeBatch {
			a.Free(fr)
		}
		actualDelta := a.MetaBytes() - beforeMeta
		if actualDelta > predicted {
			t.Fatalf("NextBatchReplaceMetaDelta underpredicted: actual=%d > predicted=%d", actualDelta, predicted)
		}
		_ = r1
		_ = r2
	})

	t.Run("TableArrayGrowthExactBoundary", func(t *testing.T) {
		s := NewState()
		defer s.Close()

		tbl, err := s.NewTable(0, 0)
		if err != nil {
			t.Fatalf("NewTable failed: %v", err)
		}
		mustRef(t, s, TableValue(tbl))
		// Grow dense int array to a large span (> 4KB) so freeing old arrRef enters largeFree.
		for i := int64(1); i <= 1024; i++ {
			tbl.RawSetInt(s, i, IntValue(i))
		}
		if s.ConsumeMemErr() != nil {
			t.Fatalf("setup RawSetInt failed")
		}
		s.CollectFull()

		elemSize := int64(8)
		if tbl.arrKind == arrGeneric {
			elemSize = 16
		}
		nextCapN := nextCap(int(tbl.arrCap), int(tbl.arrLen)+1)
		exact := tbl.arrGrowthDelta(s, nextCapN, elemSize)
		if exact <= 0 {
			t.Fatalf("expected positive arrGrowthDelta, got %d", exact)
		}
		base := s.BudgetUsage()

		// Exact - 1 must reject without mutating table or overshooting.
		s.SetMemoryLimit(base + exact - 1)
		origRef := tbl.arrRef
		origLen := tbl.arrLen
		tbl.RawSetInt(s, int64(origLen)+1, IntValue(9999))
		if !isMemError(s.ConsumeMemErr()) {
			t.Fatalf("expected memory error at exact-1 limit")
		}
		if tbl.arrRef != origRef || tbl.arrLen != origLen {
			t.Fatalf("rejected array growth mutated table: ref=%v len=%d", tbl.arrRef, tbl.arrLen)
		}
		if got := s.BudgetUsage(); got > base+exact-1 {
			t.Fatalf("rejected array growth overshot limit: budget=%d > limit=%d", got, base+exact-1)
		}

		// Exact limit must succeed without overshooting.
		s.SetMemoryLimit(base + exact)
		tbl.RawSetInt(s, int64(origLen)+1, IntValue(9999))
		if err := s.ConsumeMemErr(); err != nil {
			t.Fatalf("array growth at exact limit failed: %v", err)
		}
		if got := s.BudgetUsage(); got > base+exact {
			t.Fatalf("array growth at exact limit overshot: budget=%d > limit=%d", got, base+exact)
		}
		if tbl.arrLen != origLen+1 {
			t.Fatalf("tbl.arrLen = %d, want %d", tbl.arrLen, origLen+1)
		}
	})
}

func TestPR02NestedTempRootsShrinksCapacity(t *testing.T) {
	s := NewState()
	defer s.Close()

	tbl, err := s.NewTable(0, 0)
	if err != nil {
		t.Fatalf("NewTable failed: %v", err)
	}
	v := TableValue(tbl)

	outerMark := s.PinTempMark()
	for i := 0; i < 10; i++ {
		s.PinTemp(v)
	}
	outerCap := cap(s.tempRoots)
	if len(s.tempRoots) != 10 {
		t.Fatalf("outer len = %d, want 10", len(s.tempRoots))
	}

	innerMark := s.PinTempMark()
	for i := 0; i < 40; i++ {
		s.PinTemp(v)
	}
	peakCap := cap(s.tempRoots)
	if peakCap <= outerCap {
		t.Fatalf("expected inner spill to grow tempRoots cap beyond %d, got %d", outerCap, peakCap)
	}

	s.UnpinTemp(innerMark)
	if len(s.tempRoots) != 10 {
		t.Fatalf("after inner UnpinTemp len = %d, want 10", len(s.tempRoots))
	}
	if cap(s.tempRoots) >= peakCap {
		t.Fatalf("expected nested UnpinTemp (mark=%d > 8) to shrink tempRoots cap below %d, got %d", innerMark, peakCap, cap(s.tempRoots))
	}

	s.UnpinTemp(outerMark)
	if len(s.tempRoots) != 0 {
		t.Fatalf("after outer UnpinTemp len = %d, want 0", len(s.tempRoots))
	}
	if cap(s.tempRoots) > 8 {
		t.Fatalf("after outer UnpinTemp cap = %d, want <= 8", cap(s.tempRoots))
	}
}

func TestPR02IncrementalGCStepZeroHeadroom(t *testing.T) {
	for _, mode := range []string{"incremental", "generational"} {
		t.Run(mode, func(t *testing.T) {
			s := NewState()
			defer s.Close()
			s.OpenLibs(LibAll)

			setup, err := s.LoadChunk([]byte(fmt.Sprintf(`
				collectgarbage(%q)
				local root = {}
				for i = 1, 200 do
					local node = { idx = i, payload = string.rep("x", 64) .. tostring(i) }
					node.self = node
					root[i] = node
				end
				-- Also create unreachable cyclic garbage for GC to sweep.
				for i = 1, 200 do
					local g = { idx = i, payload = string.rep("y", 64) .. tostring(i) }
					g.self = g
				end
				_G.live_root = root
				return function()
					return collectgarbage("step", 0)
				end
			`, mode)), "=gc_step_zero")
			if err != nil {
				t.Fatalf("compile failed: %v", err)
			}
			res, err := s.Call(setup)
			if err != nil || len(res) != 1 {
				t.Fatalf("setup call failed: res=%v err=%v", res, err)
			}
			mustRef(t, s, res[0])

			limit := s.BudgetUsage()
			s.SetMemoryLimit(limit)

			completed := false
			reclaimed := false
			for step := 0; step < 5000; step++ {
				out, callErr := s.Call(res[0])
				if callErr != nil {
					t.Fatalf("mode=%s step=%d failed under 0 headroom: %v", mode, step, callErr)
				}
				got := s.BudgetUsage()
				if got > limit {
					t.Fatalf("mode=%s step=%d overshot 0-headroom limit: budget=%d > limit=%d", mode, step, got, limit)
				}
				if got < limit {
					reclaimed = true
				}
				if len(out) == 1 && out[0].IsTrue() {
					completed = true
					break
				}
				if mode == "generational" && reclaimed && step >= 10 {
					// In Lua 5.5 generational minor mode, finishGenCycle ends in GCSPropagate
					// (so step returns false), while still completing minor cycles and reclaiming garbage.
					completed = true
					break
				}
			}
			if !completed || !reclaimed {
				t.Fatalf("mode=%s collectgarbage('step', 0) did not complete/reclaim under 0 headroom (completed=%v reclaimed=%v)", mode, completed, reclaimed)
			}
		})
	}
}
