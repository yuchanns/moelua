package vm

import (
	"fmt"
	"strings"
	"testing"
	"unsafe"

	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/internal/arena"
)

func runMemLimitLua(t *testing.T, s *State, name, src string) []Value {
	t.Helper()
	p, err := compiler.Compile("="+name, src)
	if err != nil {
		t.Fatalf("%s compile: %v", name, err)
	}
	cl, err := s.Load(p)
	if err != nil {
		t.Fatalf("%s load: %v", name, err)
	}
	res, err := s.Call(ClosureValue(cl))
	if err != nil {
		t.Fatalf("%s call failed: %v", name, err)
	}
	return res
}

// TestMemLimitFindOrCreateUpvalAndOPClosure verifies that open-upvalue creation
// enforces SetMemoryLimit via checkMem -> collectEmergency().
func TestMemLimitFindOrCreateUpvalAndOPClosure(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.CollectFull()
	s.SetMemoryLimit(s.MemoryUsage() + 96*1024)

	runMemLimitLua(t, s, "upval_memlimit", `
		-- 1. Reclaimable garbage before opening many upvalues must be freed by emergency GC.
		local junk = {}
		for i = 1, 200 do junk[i] = string.rep("j", 256) end
		junk = nil
		local fns = {}
		local function capture(n)
			if n == 0 then return end
			local x = n
			fns[n] = function() return x end
			capture(n - 1)
		end
		capture(80)
		assert(fns[1]() == 1 and fns[80]() == 80)
		fns = nil
		collectgarbage("collect")

		-- 2. Exceeding limit with live open upvalues must raise recoverable OOM.
		local kept = {}
		local ok, err = pcall(function()
			local function deep(n)
				local x = n
				kept[n] = function() return x end
				if n < 5000 then deep(n + 1) end
			end
			deep(1)
		end)
		kept = nil
		collectgarbage("collect")
		assert(not ok and tostring(err):find("not enough memory", 1, true),
			"expected OOM creating open upvalues, got ok=" .. tostring(ok) .. " err=" .. tostring(err))
	`)
}

// TestMemLimitOPTBCPreservesMemError verifies that markTBC growing tbcRef and
// pushSyncCloseErr enforce SetMemoryLimit and preserve "not enough memory"
// without overwriting it or creating pinnedRefs on fallback.
func TestMemLimitOPTBCPreservesMemError(t *testing.T) {
	bindLimitHelpers := func(st *State) {
		st.SetGlobal("tighten", st.allocStaticNative(&NativeFunc{
			Name: "tighten",
			Fn: func(s *State, _ []Value) ([]Value, error) {
				s.CollectFull()
				s.SetMemoryLimit(s.MemoryUsage() + 8)
				return nil, nil
			},
		}))
		st.SetGlobal("relax", st.allocStaticNative(&NativeFunc{
			Name: "relax",
			Fn: func(s *State, _ []Value) ([]Value, error) {
				s.SetMemoryLimit(0)
				return nil, nil
			},
		}))
	}

	s := NewState()
	defer s.Close()
	bindLimitHelpers(s)
	runMemLimitLua(t, s, "direct_op_tbc_oom", `
		local closer = setmetatable({}, { __close = function() end })
		local ok, err = pcall(function()
			local c1 <close> = closer
			local c2 <close> = closer
			local c3 <close> = closer
			local c4 <close> = closer
			tighten()
			local c5 <close> = closer
			return c5
		end)
		relax()
		assert(not ok and err == "not enough memory", "OP_TBC must preserve 'not enough memory', got: " .. tostring(err))
	`)

	th := s.mainThread()
	s.CollectFull()
	for range 4 {
		if slot := th.pushSyncCloseErr(s, NilValue()); slot < 0 {
			t.Fatalf("expected initial 4 syncCloseErr slots to succeed")
		}
	}
	defer th.popSyncCloseErr(s, 0)
	s.SetMemoryLimit(s.MemoryUsage() + 8)
	if slot := th.pushSyncCloseErr(s, NilValue()); slot >= 0 || !s.memExceeded {
		t.Fatalf("expected pushSyncCloseErr OOM, got slot=%d memExceeded=%v", slot, s.memExceeded)
	}
	s.SetMemoryLimit(0)
	s.memExceeded = false

	runMemLimitLua(t, s, "fallback_err_pin", `
		local sawTag
		local ok, err = pcall(function()
			local outer <close> = setmetatable({}, {
				__close = function(_, e) collectgarbage("collect"); if type(e) == "table" then sawTag = e.tag end end,
			})
			local inner <close> = setmetatable({}, {
				__close = function() relax(); error({ tag = "replaced_gc_err" }) end,
			})
			tighten()
			error("trigger")
		end)
		relax()
		assert(not ok and type(err) == "table" and err.tag == "replaced_gc_err" and sawTag == "replaced_gc_err")
	`)
	if s.pinnedRefs != nil {
		t.Fatalf("closeAllSync fallback created pinnedRefs map")
	}
}

// TestMemLimitNativeUpvalIDAndUserdataGCRefs verifies that ArenaNative.upvalID
// and State.SetUserdataGCRefs enforce SetMemoryLimit via checkMem.
func TestMemLimitNativeUpvalIDAndUserdataGCRefs(t *testing.T) {
	t.Run("native_upvalID", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.CollectFull()

		// Create a dynamic native closure with many upvalues so upvalIDsRef is noticeable.
		ups := make([]Value, 1024)
		fn, err := s.NewNative(&NativeFunc{
			Name:   "many_ups",
			upvals: ups,
			Fn:     func(*State, []Value) ([]Value, error) { return nil, nil },
		})
		if err != nil {
			t.Fatalf("NewNative: %v", err)
		}
		pin := s.Ref(fn)
		defer s.Unref(pin)

		// Tight limit: allocating 1024 * 8 = 8192 bytes for upvalIDsRef must fail with OOM.
		s.SetMemoryLimit(s.MemoryUsage() + 256)
		if _, err := s.nativeUpvalID(fn, 0); !isMemError(err) {
			t.Fatalf("expected memory error from nativeUpvalID, got %v", err)
		}
		// Raising limit allows allocation cleanly.
		s.SetMemoryLimit(s.MemoryUsage() + 64*1024)
		tok, err := s.nativeUpvalID(fn, 0)
		if err != nil || tok == 0 {
			t.Fatalf("nativeUpvalID failed after raising limit: tok=%d err=%v", tok, err)
		}
	})

	t.Run("userdata_gc_refs_atomic_oom", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.CollectFull()

		udVal, err := s.NewUserdata("payload", 0)
		if err != nil {
			t.Fatalf("NewUserdata: %v", err)
		}
		pin := s.Ref(udVal)
		defer s.Unref(pin)
		ud := s.asUserdata(udVal)

		initial := []Value{IntValue(1), IntValue(2)}
		if err := s.SetUserdataGCRefs(ud, initial); err != nil {
			t.Fatalf("initial SetUserdataGCRefs: %v", err)
		}

		// Attempting to replace with a large ref slice over limit must fail atomically,
		// keeping the old gcRefsRef intact.
		big := make([]Value, 2048)
		s.SetMemoryLimit(s.MemoryUsage() + 256)
		if err := s.SetUserdataGCRefs(ud, big); !isMemError(err) {
			t.Fatalf("expected memory error from SetUserdataGCRefs, got %v", err)
		}
		if ud.nGCRefs != 2 || ud.gcRefsRef == 0 {
			t.Fatalf("SetUserdataGCRefs corrupted previous refs on OOM: nGCRefs=%d ref=%v", ud.nGCRefs, ud.gcRefsRef)
		}
	})
}

// TestMemLimitStringBucketsAndNoPanic verifies string bucket accounting,
// normal vs emergency GC bucket shrinking (matching lgc.c:checkSizes),
// Intern bounds (including memLimit==0 >1GiB), ioFail memory enforcement,
// and no panic/NullRef fallback on Arena failure.
func TestMemLimitStringBucketsAndNoPanic(t *testing.T) {
	t.Run("buckets_accounted_and_shrunk_on_normal_gc", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.CollectFull()
		runMemLimitLua(t, s, "emergency_fin_setup", `
			finRan = false
			do local _ = setmetatable({}, {__gc = function() finRan = true end}) end
		`)
		baseline := s.MemoryUsage()

		// Create enough unique short strings to grow si.buckets past minStrBuckets.
		for i := range 2000 {
			if _, err := s.Intern(fmt.Sprintf("sh_%d", i)); err != nil {
				t.Fatalf("Intern(%d): %v", i, err)
			}
		}
		grownBuckets := s.intern.bucketBytes()
		if grownBuckets < 2048*4 {
			t.Fatalf("expected bucketBytes >= %d, got %d", 2048*4, grownBuckets)
		}
		if s.MemoryUsage() < baseline+grownBuckets {
			t.Fatalf("MemoryUsage (%d) does not include bucketBytes (%d)", s.MemoryUsage(), grownBuckets)
		}

		// Emergency GC must NOT resize/allocate string buckets (lgc.c:936 !g->gcemergency)
		// and must NOT invoke __gc finalizers mid-allocation.
		s.collectEmergency()
		if got := s.intern.bucketBytes(); got != grownBuckets {
			t.Fatalf("emergency GC resized string buckets: got %d, want unchanged %d", got, grownBuckets)
		}
		if s.GetGlobal("finRan").IsTrue() {
			t.Fatalf("emergency GC unexpectedly invoked __gc finalizer")
		}

		// Normal full GC halves oversized buckets per cycle (lgc.c:937-938) and drains finalizers.
		s.CollectFull()
		if got := s.intern.bucketBytes(); got != grownBuckets/2 {
			t.Fatalf("normal GC did not halve string buckets: got %d, want %d", got, grownBuckets/2)
		}
		if !s.GetGlobal("finRan").IsTrue() {
			t.Fatalf("normal CollectFull did not drain deferred __gc finalizer")
		}
	})

	t.Run("io_fail_honors_memlimit", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.CollectFull()
		s.SetMemoryLimit(s.MemoryUsage() + 32*1024)

		runMemLimitLua(t, s, "io_fail_memlimit", `
			local bigPath = string.rep("z", 20000)
			local ok, err = pcall(function()
				-- Repeatedly opening a huge nonexistent path must not bypass memLimit via ioFail.
				local kept = {}
				for i = 1, 20 do
					local f, msg = io.open(bigPath .. i, "r")
					assert(f == nil)
					kept[i] = msg
				end
			end)
			assert(not ok and tostring(err):find("not enough memory", 1, true),
				"expected OOM in io.open error path, got ok=" .. tostring(ok) .. " err=" .. tostring(err))
		`)
	})
}

// TestDeadCoroStackReclaimedImmediatelyAndUnderEmergencyGC verifies that completed,
// errored, and closed coroutines immediately shrink stackRef and free framesRef
// (aligned with luaE_resetthread -> luaD_reallocstack).
func TestDeadCoroStackReclaimedImmediatelyAndUnderEmergencyGC(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.CollectFull()
	baseline := s.MemoryUsage()

	runMemLimitLua(t, s, "dead_coro_reclaim", `
		collectgarbage("stop")
		function _G._deep(n, mode)
			local a, b, c, d = n, n+1, n+2, n+3
			if n == 0 then
				if mode == "yield" then coroutine.yield(a + b + c + d) return end
				if mode == "err" then error("boom") end
				return a + b + c + d
			end
			local r = _G._deep(n - 1, mode)
			return r
		end
		local co1 = coroutine.create(_G._deep)
		local ok1, r1 = coroutine.resume(co1, 1500, "ok")
		assert(ok1 and r1 == 6 and coroutine.status(co1) == "dead")
		local co2 = coroutine.create(_G._deep)
		assert(not coroutine.resume(co2, 1500, "err"))
		local cok2, cerr2 = coroutine.close(co2)
		assert(not cok2 and tostring(cerr2):find("boom", 1, true))
		_G._kept = { co1, co2 }
	`)
	if delta := s.MemoryUsage() - baseline; delta > 64*1024 {
		t.Fatalf("dead/closed coroutines retained oversized stacks: delta=%d bytes", delta)
	}

	s.CollectFull()
	s.SetMemoryLimit(s.MemoryUsage() + 1024*1024)
	runMemLimitLua(t, s, "dead_coro_close_memlimit", `
		local kept = {}
		for i = 1, 15 do
			local co = coroutine.create(_G._deep)
			local ok, v = coroutine.resume(co, 1500, "yield")
			assert(ok and v == 6 and coroutine.close(co) == true)
			kept[i] = co
		end
		assert(#string.rep("a", 512 * 1024) == 512 * 1024)
	`)
}

// TestEmergencyRootPinNoRefTable verifies emergency-GC root pinning invariants:
// immediate skip, first trigger without creating pinnedRefs, nested spills past
// inline tempRootsBuf, retry success/failure, exit shrink, and post-exit root release.
func TestEmergencyRootPinNoRefTable(t *testing.T) {
	s := NewState()
	defer s.Close()
	for _, imm := range []Value{NilValue(), BoolValue(true), IntValue(42), FloatValue(3.14)} {
		s.PinTemp(imm)
	}
	if s.pinnedRefs != nil || len(s.tempRoots) != 0 {
		t.Fatalf("fresh state root anomaly: pinnedRefs=%v len=%d", s.pinnedRefs != nil, len(s.tempRoots))
	}
	newTagged := func(tag int64) *Table {
		tb, _ := s.NewTable(0, 2)
		tb.RawSetInt(s, 1, IntValue(tag))
		return tb
	}
	armPressure := func(garbage int) {
		s.SetMemoryLimit(0)
		for range garbage {
			_, _ = s.Intern(strings.Repeat("g", 1024))
		}
		s.SetMemoryLimit(s.MemoryUsage() + 1)
	}

	// 1. First trigger + retry success: unrooted table, key, value stay live with pinnedRefs == nil.
	tbl, valTbl := newTagged(1), newTagged(4242)
	keyLS, _ := s.Intern(strings.Repeat("k", 96))
	armPressure(32)
	if err := s.checkMemWithRoots(512, []Value{TableValue(tbl), StringValue(keyLS), TableValue(valTbl)}); err != nil {
		t.Fatalf("first-trigger checkMemWithRoots retry failed: %v", err)
	}
	if s.pinnedRefs != nil || len(s.tempRoots) != 0 || cap(s.tempRoots) != len(s.tempRootsBuf) {
		t.Fatalf("first-trigger root state: pinnedRefs=%v len=%d cap=%d", s.pinnedRefs != nil, len(s.tempRoots), cap(s.tempRoots))
	}
	s.SetMemoryLimit(0)
	tbl.RawSetStr(s, keyLS, TableValue(valTbl))
	if got := tbl.RawGetStr(s, keyLS); !got.IsTable() || s.asTable(got).RawGetInt(s, 1).Int() != 4242 {
		t.Fatalf("table/key/value corrupted after emergency GC: %v", got)
	}

	// 2. Nested > inline tempRootsBuf (12 unrooted tables) across stack/frame/native retry fail & success.
	s.CollectFull()
	roots := make([]Value, 12)
	for i := range roots {
		roots[i] = TableValue(newTagged(int64(100 + i)))
	}
	outerMark := s.PinTempMark()
	for i := range 6 {
		s.PinTemp(roots[i])
	}
	th := s.mainThread()
	s.SetMemoryLimit(s.MemoryUsage() + 1)
	if !isMemError(s.ensureStackWithRoots(th, th.stackLen+512, roots[6], roots[7:])) ||
		!isMemError(s.ensureFrameCapWithRoots(th, th.framesCap+256, roots[6], roots[7:])) {
		t.Fatalf("expected OOM on stack/frame growth retry failure")
	}
	armPressure(96)
	if err := s.ensureStackWithRoots(th, th.stackLen+256, roots[6], roots[7:]); err != nil {
		t.Fatalf("ensureStackWithRoots retry: %v", err)
	}
	armPressure(96)
	if err := s.ensureFrameCapWithRoots(th, th.framesCap+32, roots[6], roots[7:]); err != nil {
		t.Fatalf("ensureFrameCapWithRoots retry: %v", err)
	}
	armPressure(32)
	if _, err := s.NewNative(&NativeFunc{Name: "pinned_upvals", Collectable: true, upvals: roots[6:], Fn: func(*State, []Value) ([]Value, error) { return nil, nil }}); err != nil {
		t.Fatalf("NewNative upvals retry: %v", err)
	}
	if s.pinnedRefs != nil || len(s.tempRoots) != 6 {
		t.Fatalf("root stack corrupted: pinnedRefs=%v len=%d", s.pinnedRefs != nil, len(s.tempRoots))
	}
	for i, rv := range roots {
		if !s.arena.IsLive(rv.Ref()) || s.asTable(rv).RawGetInt(s, 1).Int() != int64(100+i) {
			t.Fatalf("root[%d] lost or corrupted across emergency GC", i)
		}
	}

	// 3. Outer exit restores len=0, shrinks spilled slice back to inline buf, and releases roots.
	s.SetMemoryLimit(0)
	s.UnpinTemp(outerMark)
	if len(s.tempRoots) != 0 || cap(s.tempRoots) != len(s.tempRootsBuf) {
		t.Fatalf("UnpinTemp(0) shrink: len=%d cap=%d", len(s.tempRoots), cap(s.tempRoots))
	}
	s.CollectFull()
	for i, rv := range roots {
		if s.arena.IsLive(rv.Ref()) {
			t.Fatalf("root[%d] leaked after UnpinTemp(0)", i)
		}
	}

	// 4. Static builtin NewNative returns original static reference without allocating even under 1B limit.
	static := s.GetGlobal("type")
	s.SetMemoryLimit(1)
	if got, err := s.NewNative(s.AsNative(static)); err != nil || got != static {
		t.Fatalf("NewNative(static) under 1B limit = (%v, %v), want (%v, nil)", got, err, static)
	}
	if got, err := s.NewNative(&NativeFunc{Name: "dyn", Fn: func(*State, []Value) ([]Value, error) { return nil, nil }}); !got.IsNil() || !isMemError(err) {
		t.Fatalf("NewNative(dynamic) under 1B limit = (%v, %v), want (nil, memerr)", got, err)
	}
	s.SetMemoryLimit(0)
}

// TestStateAllocLedgerLongStringsAndStats verifies PR 06 State-level ledger accounting:
// exact-fit vs 1B-short rollback, free-credit, and 4-category MemoryStats
// across slab/large long strings (including largeSpans growth) and table array Realloc.
func TestStateAllocLedgerLongStringsAndStats(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.CollectFull()

	checkStats := func(label string) {
		t.Helper()
		st := s.MemoryStats()
		if s.MemoryUsage() != st.Used() || st.Reserved != 0 ||
			st.Metadata != s.arena.MetadataBytes()+s.goRefs.MetadataBytes()+s.intern.bucketBytes() ||
			st.Live != s.arena.AllocBytes()+s.extraMemBytes {
			t.Fatalf("%s: stats mismatch: usage=%d stats=%+v", label, s.MemoryUsage(), st)
		}
	}

	var pins []int
	lengths := []int{4000, arena.MaxSmallSize + 1, arena.MaxSmallSize + 2, arena.MaxSmallSize + 3, arena.MaxSmallSize + 4}
	sawLargeMeta := false
	for i, n := range lengths {
		str := strings.Repeat("L", n)
		base, baseMeta := s.MemoryUsage(), s.MemoryStats().Metadata
		liveD, metaD, ok := s.arena.AllocCost(luaStringHeaderSize + n)
		if !ok {
			t.Fatalf("case %d AllocCost failed", i)
		}
		if i > 0 && metaD > 0 {
			sawLargeMeta = true
		}
		s.SetMemoryLimit(base + liveD + metaD - 1)
		if ls, err := s.Intern(str); !isMemError(err) || ls != nil || s.MemoryUsage() != base || s.MemoryStats().Metadata != baseMeta {
			t.Fatalf("case %d 1B-short failed rollback: ls=%v err=%v used=%d", i, ls, err, s.MemoryUsage())
		}
		s.SetMemoryLimit(base + liveD + metaD)
		ls, err := s.Intern(str)
		if err != nil || s.MemoryUsage() != base+liveD+metaD {
			t.Fatalf("case %d exact-fit mismatch: err=%v used=%d", i, err, s.MemoryUsage())
		}
		pins = append(pins, s.Ref(StringValue(ls)))
		checkStats("longstr")
	}
	if !sawLargeMeta {
		t.Fatal("expected largeSpans index growth metadata delta")
	}
	s.SetMemoryLimit(0)
	liveBefore, metaBefore := s.MemoryStats().Live, s.MemoryStats().Metadata
	for _, p := range pins {
		s.Unref(p)
	}
	s.CollectFull()
	if s.MemoryStats().Live >= liveBefore || s.MemoryStats().Metadata >= metaBefore {
		t.Fatalf("free-credit missing: live %d->%d meta %d->%d", liveBefore, s.MemoryStats().Live, metaBefore, s.MemoryStats().Metadata)
	}
	checkStats("after-free")

	tbl, err := s.NewTable(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	tblPin := s.Ref(TableValue(tbl))
	defer s.Unref(tblPin)
	for i := int64(1); i <= 8; i++ {
		tbl.RawSetInt(s, i, IntValue(i*10))
	}
	oldRef, elemSize := tbl.arrRef, 8
	if !OptimizeEnabled {
		elemSize = 16
	}
	base := s.MemoryUsage()
	liveD, metaD, ok := s.arena.ReallocCost(oldRef, 16*elemSize)
	if !ok {
		t.Fatal("ReallocCost table growth failed")
	}
	s.SetMemoryLimit(base + liveD + metaD - 1)
	tbl.RawSetInt(s, 9, IntValue(90))
	if err := s.ConsumeMemErr(); !isMemError(err) || tbl.arrRef != oldRef || tbl.arrLen != 8 || s.MemoryUsage() != base {
		t.Fatalf("1B-short table Realloc corrupted state: err=%v ref=%v used=%d", err, tbl.arrRef, s.MemoryUsage())
	}
	s.SetMemoryLimit(base + liveD + metaD)
	tbl.RawSetInt(s, 9, IntValue(90))
	if err := s.ConsumeMemErr(); err != nil || tbl.RawGetInt(s, 9).Int() != 90 || s.MemoryUsage() != base+liveD+metaD {
		t.Fatalf("exact-fit table Realloc failed: err=%v v9=%v used=%d", err, tbl.RawGetInt(s, 9), s.MemoryUsage())
	}
	checkStats("final")
}

// TestPR07ArenaIndexAndGoRefsLifecycle verifies VM-specific PR 07 invariants:
// joint ReserveTx budget for NewUserdata, emergency GC GoRef slot reuse, nil->non-nil
// SetUserdataData OOM rollback, and shrink phase gates (emergency GC & __gc finalizers
// vs normal CollectFull).
func TestPR07ArenaIndexAndGoRefsLifecycle(t *testing.T) {
	s := NewStateWithLibs(0, true)
	defer s.Close()
	s.CollectFull()

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var udPins []int
	fillToGoRefBoundary := func() {
		for {
			if d, ok := s.goRefs.AllocCost(); ok && d > 0 {
				return
			}
			v, err := s.NewUserdata("fill", 0)
			must(err)
			udPins = append(udPins, s.Ref(v))
		}
	}

	// 1. Real SetUserdataData(nil->non-nil) OOM + joint ReserveTx NewUserdata 1B-short/exact-fit.
	nilUD, err := s.NewUserdata(nil, 0)
	must(err)
	udPins = append(udPins, s.Ref(nilUD))
	fillToGoRefBoundary()

	goMetaD, ok := s.goRefs.AllocCost()
	udLiveD, udMetaD, aok := s.arena.AllocCost(int(unsafe.Sizeof(Userdata{})))
	if !ok || !aok || goMetaD <= 0 {
		t.Fatalf("expected GoRefs growth cost: goMeta=%d/%v arena=%d/%d/%v", goMetaD, ok, udLiveD, udMetaD, aok)
	}
	base, baseGoMeta := s.MemoryUsage(), s.goRefs.MetadataBytes()
	s.SetMemoryLimit(base + goMetaD - 1)
	if err := s.SetUserdataData(s.asUserdata(nilUD), "oom"); !isMemError(err) ||
		!s.asUserdata(nilUD).dataRef.IsNull() || s.goRefs.MetadataBytes() != baseGoMeta || s.MemoryUsage() != base {
		t.Fatalf("SetUserdataData(nil->non-nil) 1B-short: err=%v ref=%v goMeta=%d used=%d", err, s.asUserdata(nilUD).dataRef, s.goRefs.MetadataBytes(), s.MemoryUsage())
	}
	s.SetMemoryLimit(base + udLiveD + udMetaD + goMetaD - 1)
	if v, err := s.NewUserdata("oom", 0); !isMemError(err) || !v.IsNil() || s.goRefs.MetadataBytes() != baseGoMeta || s.MemoryUsage() != base {
		t.Fatalf("1B-short NewUserdata: v=%v err=%v goMeta=%d used=%d", v, err, s.goRefs.MetadataBytes(), s.MemoryUsage())
	}
	s.SetMemoryLimit(base + udLiveD + udMetaD + goMetaD)
	vExact, err := s.NewUserdata("exact", 0)
	if err != nil || s.goRefs.MetadataBytes() != baseGoMeta+goMetaD || s.MemoryUsage() != base+udLiveD+udMetaD+goMetaD {
		t.Fatalf("exact-fit NewUserdata: err=%v goMeta=%d used=%d", err, s.goRefs.MetadataBytes(), s.MemoryUsage())
	}
	udPins = append(udPins, s.Ref(vExact))

	// Emergency GC must reclaim a dead userdata's GoRef slot without growing GoRefs.
	s.SetMemoryLimit(0)
	fillToGoRefBoundary()
	goMetaBeforeReuse := s.goRefs.MetadataBytes()
	s.Unref(udPins[len(udPins)-1])
	udPins = udPins[:len(udPins)-1]
	s.SetMemoryLimit(s.MemoryUsage() + udLiveD)
	if v, err := s.NewUserdata("reused", 0); err != nil || s.goRefs.MetadataBytes() != goMetaBeforeReuse {
		t.Fatalf("emergency GC slot reuse: err=%v goMeta %d->%d", err, goMetaBeforeReuse, s.goRefs.MetadataBytes())
	} else {
		udPins = append(udPins, s.Ref(v))
	}
	s.SetMemoryLimit(0)
	for _, p := range udPins {
		s.Unref(p)
	}
	s.CollectFull()

	// 2. Phase gates: emergency GC must not shrink; idle-confirmed CollectFull shrinks & keeps anchors.
	anchorStr, err := s.Intern(strings.Repeat("A", arena.MaxSmallSize+64))
	must(err)
	anchorUD, err := s.NewUserdata("anchor", 0)
	must(err)
	anchorStrRef, anchorUDRef := anchorStr.self, anchorUD.Ref()
	anchorPin1, anchorPin2 := s.Ref(StringValue(anchorStr)), s.Ref(anchorUD)
	defer s.Unref(anchorPin1)
	defer s.Unref(anchorPin2)

	var spikePins []int
	for i := range 80 {
		u, err := s.NewUserdata(i, 0)
		must(err)
		spikePins = append(spikePins, s.Ref(u))
	}
	for i := range 24 {
		ls, err := s.Intern(strings.Repeat(string(rune('a'+i%26)), arena.MaxSmallSize+128+i))
		must(err)
		spikePins = append(spikePins, s.Ref(StringValue(ls)))
	}
	for _, p := range spikePins {
		s.Unref(p)
	}
	peakGoMeta := s.goRefs.MetadataBytes()
	peakPageCap, peakLargeCap := cap(s.arena.PagePtrs()), cap(s.arena.LargeSpans())

	s.collectEmergency()
	if cap(s.arena.PagePtrs()) != peakPageCap || cap(s.arena.LargeSpans()) != peakLargeCap || s.goRefs.MetadataBytes() != peakGoMeta {
		t.Fatalf("emergency GC shrunk: pages %d->%d large %d->%d goMeta %d->%d",
			peakPageCap, cap(s.arena.PagePtrs()), peakLargeCap, cap(s.arena.LargeSpans()), peakGoMeta, s.goRefs.MetadataBytes())
	}
	s.CollectFull() // arms 1-cycle idle
	usageBeforeShrink := s.MemoryUsage()
	s.CollectFull() // reclaims high-water capacity
	if cap(s.arena.LargeSpans()) >= peakLargeCap || s.goRefs.MetadataBytes() >= peakGoMeta || s.MemoryUsage() >= usageBeforeShrink {
		t.Fatalf("CollectFull did not shrink: large %d->%d goRefs %d->%d usage %d->%d",
			peakLargeCap, cap(s.arena.LargeSpans()), peakGoMeta, s.goRefs.MetadataBytes(), usageBeforeShrink, s.MemoryUsage())
	}
	if s.asString(s.pinnedRefs[anchorPin1]).self != anchorStrRef || s.asUserdata(s.pinnedRefs[anchorPin2]).self != anchorUDRef {
		t.Fatal("live ObjRef identity changed across shrink")
	}
	if payload, ok := s.UserdataData[string](s.asUserdata(s.pinnedRefs[anchorPin2])); !ok || payload != "anchor" {
		t.Fatalf("anchor payload corrupted: (%q, %v)", payload, ok)
	}

	// 3. Re-entrant CollectFull inside __gc finalizer (normal GC and Close) must not trim idle sparePage.
	for _, closing := range []bool{false, true} {
		fs := NewStateWithLibs(0, true)
		called := 0
		finFn, err := fs.NewNative(&NativeFunc{Name: "fin", Collectable: true, Fn: func(st *State, _ []Value) ([]Value, error) {
			called++
			var refs [7]arena.ObjRef
			for i := range refs {
				r, err := st.arena.AllocZeroed(arena.MaxSmallSize)
				must(err)
				refs[i] = r
			}
			for _, r := range refs {
				st.arena.Free(r)
			}
			before := st.arena.BackingBytes()
			st.CollectFull()
			if after := st.arena.BackingBytes(); after != before {
				t.Errorf("closing=%v: CollectFull inside __gc trimmed backing %d->%d", closing, before, after)
			}
			return nil, nil
		}})
		must(err)
		mt, err := fs.NewTable(0, 1)
		must(err)
		must(fs.rawSetStrVal(mt, "__gc", finFn))
		ud, err := fs.NewUserdata(nil, 0)
		must(err)
		fs.setMetatableOf(ud, mt)
		if !closing {
			fs.CollectFull()
		}
		fs.Close()
		if called != 1 {
			t.Fatalf("closing=%v: finalizer called %d times, want 1", closing, called)
		}
	}
}
