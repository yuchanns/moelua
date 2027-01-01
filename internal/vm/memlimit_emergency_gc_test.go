package vm

import (
	"fmt"
	"strings"
	"testing"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/compiler"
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
	s := NewTestState()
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

// TestMemLimitOPTBCAndSyncCloseAtFullLimit verifies that in-stack TBC marking and
// closing allocate zero Arena bytes at exact full memory limit: OP_TBC succeeds,
// full-memory pcall error(17, 0) preserves 17 (both with and without <close>), and
// replaced GC error tables remain rooted without creating pinnedRefs.
func TestMemLimitOPTBCAndSyncCloseAtFullLimit(t *testing.T) {
	bindLimitHelpers := func(st *State) {
		MustNoErr(t, st.SetGlobalMM("tighten", st.allocStaticNative(&NativeFunc{
			Name: "tighten",
			Fn: func(s *State, _ []Value) ([]Value, error) {
				s.CollectFull()
				s.SetMemoryLimit(s.MemoryUsage())
				return nil, nil
			},
		})))
		MustNoErr(t, st.SetGlobalMM("relax", st.allocStaticNative(&NativeFunc{
			Name: "relax",
			Fn: func(s *State, _ []Value) ([]Value, error) {
				s.SetMemoryLimit(0)
				return nil, nil
			},
		})))
	}

	s := NewTestState()
	defer s.Close()
	bindLimitHelpers(s)

	// 1. No-<close> full-memory pcall error(17, 0) must preserve 17 (never allocate syncCloseRef).
	runMemLimitLua(t, s, "full_mem_pcall_no_tbc", `
		local ok, err = pcall(function()
			tighten()
			error(17, 0)
		end)
		relax()
		assert(not ok and err == 17, "expected error 17, got: " .. tostring(err))
	`)

	// 2. OP_TBC and synchronous close at exact 0-byte headroom allocate zero Arena bytes
	// and preserve error 17 across all 5 <close> variables.
	runMemLimitLua(t, s, "full_mem_op_tbc_and_close", `
		local closed = 0
		local sawErr = 0
		local closer = setmetatable({}, {
			__close = function(_, e)
				closed = closed + 1
				if e == 17 then sawErr = sawErr + 1 end
			end,
		})
		local ok, err = pcall(function()
			tighten()
			local c1 <close> = closer
			local c2 <close> = closer
			local c3 <close> = closer
			local c4 <close> = closer
			local c5 <close> = closer
			error(17, 0)
		end)
		relax()
		assert(not ok and err == 17, "expected error 17, got: " .. tostring(err))
		assert(closed == 5 and sawErr == 5, "expected 5 closes seeing 17, got " .. closed .. "/" .. sawErr)
	`)

	// 3. Replaced error table inside __close remains GC-rooted across outer __close without pinnedRefs.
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
	if s.pins.ref != arena.NullRef {
		t.Fatalf("closeAllSync created pinTable")
	}
}

// TestMemLimitNativeUpvalIDAndUserdataGCRefs verifies that ArenaNative.upvalID
// and State.SetUserdataGCRefs enforce SetMemoryLimit via checkMem.
func TestMemLimitNativeUpvalIDAndUserdataGCRefs(t *testing.T) {
	t.Run("native_upvalID", func(t *testing.T) {
		s := NewTestState()
		defer s.Close()
		s.CollectFull()

		// Create a dynamic native closure with MaxNativeUpvals so upvalIDsRef is noticeable.
		ups := make([]Value, MaxNativeUpvals)
		fn, err := s.NewNativeWithUpvals(&NativeFunc{
			Name: "many_ups",
			Fn:   func(*State, []Value) ([]Value, error) { return nil, nil },
		}, ups)
		if err != nil {
			t.Fatalf("NewNative: %v", err)
		}
		pin, err := s.Ref(fn)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Unref(pin)

		// Tight limit: allocating 255 * 8 = 2040 bytes (2048 B slot) for upvalIDsRef must fail with OOM.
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
		s := NewTestState()
		defer s.Close()
		s.CollectFull()

		udVal, err := s.NewUserdata("payload", 0)
		if err != nil {
			t.Fatalf("NewUserdata: %v", err)
		}
		pin, err := s.Ref(udVal)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Unref(pin)
		ud := s.asUserdata(udVal)

		initial := []Value{IntValue(1), IntValue(2)}
		if err := s.setUserdataGCRefs(ud, initial); err != nil {
			t.Fatalf("initial setUserdataGCRefs: %v", err)
		}

		// Attempting to replace with a large ref slice over limit must fail atomically,
		// keeping the old gcRefsRef intact.
		big := make([]Value, 2048)
		s.SetMemoryLimit(s.MemoryUsage() + 256)
		if err := s.setUserdataGCRefs(ud, big); !isMemError(err) {
			t.Fatalf("expected memory error from setUserdataGCRefs, got %v", err)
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
		s := NewTestState()
		defer s.Close()
		s.CollectFull()
		runMemLimitLua(t, s, "emergency_fin_setup", `
			finRan = false
			do local _ = setmetatable({}, {__gc = function() finRan = true end}) end
		`)
		// Create enough unique short strings to grow si.buckets past minStrBuckets.
		for i := range 2000 {
			if _, err := s.Intern(fmt.Sprintf("sh_%d", i)); err != nil {
				t.Fatalf("Intern(%d): %v", i, err)
			}
		}
		grownBuckets := int64(len(s.intern.buckets)) * int64(unsafe.Sizeof(arena.ObjRef(0)))
		if grownBuckets < 2048*4 {
			t.Fatalf("expected bucket bytes >= %d, got %d", 2048*4, grownBuckets)
		}

		// Emergency GC must NOT resize/allocate string buckets (lgc.c:936 !g->gcemergency)
		// and must NOT invoke __gc finalizers mid-allocation.
		s.collectEmergency()
		if got := int64(len(s.intern.buckets)) * int64(unsafe.Sizeof(arena.ObjRef(0))); got != grownBuckets {
			t.Fatalf("emergency GC resized string buckets: got %d, want unchanged %d", got, grownBuckets)
		}
		if GetGlobalRaw(s, "finRan").IsTrue() {
			t.Fatalf("emergency GC unexpectedly invoked __gc finalizer")
		}

		// Normal full GC halves oversized buckets per cycle (lgc.c:937-938) and drains finalizers.
		s.CollectFull()
		if got := int64(len(s.intern.buckets)) * int64(unsafe.Sizeof(arena.ObjRef(0))); got != grownBuckets/2 {
			t.Fatalf("normal GC did not halve string buckets: got %d, want %d", got, grownBuckets/2)
		}
		if !GetGlobalRaw(s, "finRan").IsTrue() {
			t.Fatalf("normal CollectFull did not drain deferred __gc finalizer")
		}
		// CollectFull #2 sweeps the finalized table/metatable/closure from cycle #1 and halves buckets again;
		// CollectFull #3 has zero remaining dead objects, so Arena AllocBytes and Ledger Live must drop
		// by the exact halved bucket size.
		s.CollectFull()
		allocBefore := s.ArenaStats().AllocBytes
		liveBefore := s.mem.Stats().Live
		s.CollectFull()
		wantDrop := grownBuckets / 8
		if got := int64(len(s.intern.buckets)) * int64(unsafe.Sizeof(arena.ObjRef(0))); got != wantDrop {
			t.Fatalf("third normal GC did not halve string buckets: got %d, want %d", got, wantDrop)
		}
		if allocBefore-s.ArenaStats().AllocBytes != wantDrop || liveBefore-s.mem.Stats().Live != wantDrop {
			t.Fatalf("bucket shrink accounting mismatch: allocDrop=%d liveDrop=%d want=%d",
				allocBefore-s.ArenaStats().AllocBytes, liveBefore-s.mem.Stats().Live, wantDrop)
		}
	})

	t.Run("io_fail_honors_memlimit", func(t *testing.T) {
		s := NewTestState()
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
	s := NewTestState()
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
	s := NewTestState()
	defer s.Close()
	for _, imm := range []Value{NilValue(), BoolValue(true), IntValue(42), FloatValue(3.14)} {
		if err := s.PinTemp(imm); err != nil {
			t.Fatalf("PinTemp(%v): %v", imm, err)
		}
	}
	if s.pins.ref != arena.NullRef || s.tempRoots.len != 0 || s.tempRoots.ref != arena.NullRef {
		t.Fatalf("fresh state root anomaly: pinsRef=%v len=%d ref=%v", s.pins.ref, s.tempRoots.len, s.tempRoots.ref)
	}
	newTagged := func(tag int64) *Table {
		tb, _ := s.NewTable(0, 2)
		MustNoErr(t, tb.RawSetInt(s, 1, IntValue(tag)))
		return tb
	}
	armPressure := func(garbage int) {
		s.SetMemoryLimit(0)
		for range garbage {
			_, _ = s.Intern(strings.Repeat("g", 1024))
		}
		s.SetMemoryLimit(s.MemoryUsage() + 1)
	}

	// 1. First trigger + retry success: unrooted table, key, value stay live with zero pinTable or tempRoot spill.
	tbl, valTbl := newTagged(1), newTagged(4242)
	keyLS, _ := s.Intern(strings.Repeat("k", 96))
	armPressure(32)
	if err := s.checkMemWithRoots(512, []Value{TableValue(tbl), StringValue(keyLS), TableValue(valTbl)}); err != nil {
		t.Fatalf("first-trigger checkMemWithRoots retry failed: %v", err)
	}
	if s.pins.ref != arena.NullRef || s.tempRoots.len != 0 || s.tempRoots.ref != arena.NullRef {
		t.Fatalf("first-trigger root state: pinsRef=%v len=%d ref=%v", s.pins.ref, s.tempRoots.len, s.tempRoots.ref)
	}
	s.SetMemoryLimit(0)
	MustNoErr(t, tbl.RawSetStr(s, keyLS, TableValue(valTbl)))
	if got := tbl.RawGetStr(s, keyLS); !got.IsTable() || s.asTable(got).RawGetInt(s, 1).Int() != 4242 {
		t.Fatalf("table/key/value corrupted after emergency GC: %v", got)
	}

	// 2. Nested > inline tempRoots (12 unrooted tables) across stack/frame/native retry fail & success,
	// plus direct PinTemp spill budget enforcement and shrink back to inline on UnpinTemp.
	s.CollectFull()
	roots := make([]Value, 12)
	for i := range roots {
		roots[i] = TableValue(newTagged(int64(100 + i)))
	}
	outerMark := s.PinTempMark()
	for i := range 6 {
		if err := s.PinTemp(roots[i]); err != nil {
			t.Fatalf("PinTemp[%d]: %v", i, err)
		}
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
	if _, err := s.NewNativeWithUpvals(&NativeFunc{Name: "pinned_upvals", Fn: func(*State, []Value) ([]Value, error) { return nil, nil }}, roots[6:]); err != nil {
		t.Fatalf("NewNative upvals retry: %v", err)
	}
	if s.pins.ref != arena.NullRef || s.tempRoots.len != 6 {
		t.Fatalf("root stack corrupted: pinsRef=%v len=%d", s.pins.ref, s.tempRoots.len)
	}
	for i, rv := range roots {
		if !s.arena.IsLive(rv.Ref()) || s.asTable(rv).RawGetInt(s, 1).Int() != int64(100+i) {
			t.Fatalf("root[%d] lost or corrupted across emergency GC", i)
		}
	}

	// 2b. Direct PinTemp spill past 8 inline slots keeps all operands rooted across emergency GC,
	// enforces SetMemoryLimit, and releases the Arena block on UnpinTemp.
	s.SetMemoryLimit(0)
	spillMark := s.PinTempMark()
	if err := s.PinTemp(roots[6], roots[7]); err != nil {
		t.Fatalf("PinTemp[6..7]: %v", err)
	}
	s.CollectFull()
	for i := 8; i < len(roots); i++ {
		roots[i] = TableValue(newTagged(int64(100 + i)))
	}
	s.SetMemoryLimit(s.MemoryUsage())
	if err := s.PinTemp(roots[8:]...); !isMemError(err) || s.tempRoots.len != 8 || s.tempRoots.ref != arena.NullRef {
		t.Fatalf("expected PinTemp spill OOM at 0 headroom: err=%v len=%d ref=%v", err, s.tempRoots.len, s.tempRoots.ref)
	}
	s.SetMemoryLimit(0)
	for i := 8; i < len(roots); i++ {
		if !s.arena.IsLive(roots[i].Ref()) || s.asTable(roots[i]).RawGetInt(s, 1).Int() != int64(100+i) {
			t.Fatalf("root[%d] collected during PinTemp spill OOM emergency GC", i)
		}
	}
	if err := s.PinTemp(roots[8:]...); err != nil {
		t.Fatalf("PinTemp[8..11] spill: %v", err)
	}
	if s.tempRoots.ref == arena.NullRef || s.tempRoots.len != 12 {
		t.Fatalf("expected spilled tempRoots in Arena: ref=%v len=%d", s.tempRoots.ref, s.tempRoots.len)
	}
	s.CollectFull()
	for i, rv := range roots {
		if !s.arena.IsLive(rv.Ref()) || s.asTable(rv).RawGetInt(s, 1).Int() != int64(100+i) {
			t.Fatalf("spilled root[%d] lost across CollectFull", i)
		}
	}
	s.UnpinTemp(spillMark)
	if s.tempRoots.ref != arena.NullRef || s.tempRoots.len != 6 {
		t.Fatalf("expected UnpinTemp(6) to free spilled Arena buffer: ref=%v len=%d", s.tempRoots.ref, s.tempRoots.len)
	}

	// 3. Outer exit restores len=0, keeps inline storage, and releases roots.
	s.UnpinTemp(outerMark)
	if s.tempRoots.len != 0 || s.tempRoots.ref != arena.NullRef {
		t.Fatalf("UnpinTemp(0) shrink: len=%d ref=%v", s.tempRoots.len, s.tempRoots.ref)
	}
	s.CollectFull()
	for i, rv := range roots {
		if s.arena.IsLive(rv.Ref()) {
			t.Fatalf("root[%d] leaked after UnpinTemp(0)", i)
		}
	}

	// 4. Static builtin NewNative returns original static reference without allocating even under 1B limit.
	static := GetGlobalRaw(s, "type")
	s.SetMemoryLimit(1)
	if got, err := s.NewNative(s.asNative(static)); err != nil || got != static {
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
	s := NewTestState()
	defer s.Close()
	s.CollectFull()

	checkStats := func(label string) {
		t.Helper()
		st := s.MemoryStats()
		if s.MemoryUsage() != st.Used() || st.Reserved != 0 ||
			st.Metadata != s.arena.MetadataBytes()+s.goRefs.MetadataBytes()+s.vmMetadataBytes() ||
			st.Live != s.arena.AllocBytes()+s.extraMemBytes {
			t.Fatalf("%s: stats mismatch: usage=%d stats=%+v", label, s.MemoryUsage(), st)
		}
	}

	var pins []PinRef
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
		s.SetMemoryLimit(0)
		p, perr := s.Ref(StringValue(ls))
		if perr != nil {
			t.Fatalf("case %d Ref: %v", i, perr)
		}
		pins = append(pins, p)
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
	tblPin, err := s.Ref(TableValue(tbl))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Unref(tblPin)
	for i := int64(1); i <= 8; i++ {
		MustNoErr(t, tbl.RawSetInt(s, i, IntValue(i*10)))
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
	if err := tbl.RawSetInt(s, 9, IntValue(90)); !isMemError(err) || tbl.arrRef != oldRef || tbl.arrLen != 8 || s.MemoryUsage() != base {
		t.Fatalf("1B-short table Realloc corrupted state: err=%v ref=%v used=%d", err, tbl.arrRef, s.MemoryUsage())
	}
	s.SetMemoryLimit(base + liveD + metaD)
	if err := tbl.RawSetInt(s, 9, IntValue(90)); err != nil || tbl.RawGetInt(s, 9).Int() != 90 || s.MemoryUsage() != base+liveD+metaD {
		t.Fatalf("exact-fit table Realloc failed: err=%v v9=%v used=%d", err, tbl.RawGetInt(s, 9), s.MemoryUsage())
	}
	checkStats("final")
}

// TestPR07ArenaIndexAndGoRefsLifecycle verifies VM-specific PR 07 invariants:
// joint ReserveTx budget for NewUserdata, emergency GC GoRef slot reuse, nil->non-nil
// SetUserdataData OOM rollback, and shrink phase gates (emergency GC & __gc finalizers
// vs normal CollectFull).
func TestPR07ArenaIndexAndGoRefsLifecycle(t *testing.T) {
	s, err := NewStateWithLibs(0, true, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.CollectFull()

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var udPins []PinRef
	fillToGoRefBoundary := func() {
		for {
			if d, ok := s.goRefs.AllocCost(); ok && d > 0 {
				return
			}
			v, err := s.NewUserdata("fill", 0)
			must(err)
			p, perr := s.Ref(v)
			must(perr)
			udPins = append(udPins, p)
		}
	}

	// 1. Real SetUserdataData(nil->non-nil) OOM + joint ReserveTx NewUserdata 1B-short/exact-fit.
	nilUD, err := s.NewUserdata(nil, 0)
	must(err)
	nilPin, err := s.Ref(nilUD)
	must(err)
	udPins = append(udPins, nilPin)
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
	s.SetMemoryLimit(0)
	exactPin, err := s.Ref(vExact)
	must(err)
	udPins = append(udPins, exactPin)

	// Emergency GC must reclaim a dead userdata's GoRef slot without growing GoRefs.
	fillToGoRefBoundary()
	goMetaBeforeReuse := s.goRefs.MetadataBytes()
	s.Unref(udPins[len(udPins)-1])
	udPins = udPins[:len(udPins)-1]
	s.SetMemoryLimit(s.MemoryUsage() + udLiveD)
	if v, err := s.NewUserdata("reused", 0); err != nil || s.goRefs.MetadataBytes() != goMetaBeforeReuse {
		t.Fatalf("emergency GC slot reuse: err=%v goMeta %d->%d", err, goMetaBeforeReuse, s.goRefs.MetadataBytes())
	} else {
		s.SetMemoryLimit(0)
		p, perr := s.Ref(v)
		must(perr)
		udPins = append(udPins, p)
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
	anchorPin1, err := s.Ref(StringValue(anchorStr))
	must(err)
	anchorPin2, err := s.Ref(anchorUD)
	must(err)
	defer s.Unref(anchorPin1)
	defer s.Unref(anchorPin2)

	var spikePins []PinRef
	for i := range 80 {
		u, err := s.NewUserdata(i, 0)
		must(err)
		p, perr := s.Ref(u)
		must(perr)
		spikePins = append(spikePins, p)
	}
	for i := range 24 {
		ls, err := s.Intern(strings.Repeat(string(rune('a'+i%26)), arena.MaxSmallSize+128+i))
		must(err)
		p, perr := s.Ref(StringValue(ls))
		must(perr)
		spikePins = append(spikePins, p)
	}
	for _, p := range spikePins {
		s.Unref(p)
	}
	peakGoMeta := s.goRefs.MetadataBytes()
	peakPinCap := s.pins.cap
	peakPageCap, peakLargeCap := cap(s.arena.PagePtrs()), cap(s.arena.LargeSpans())

	s.collectEmergency()
	if cap(s.arena.PagePtrs()) != peakPageCap || cap(s.arena.LargeSpans()) != peakLargeCap || s.goRefs.MetadataBytes() != peakGoMeta || s.pins.cap != peakPinCap {
		t.Fatalf("emergency GC shrunk: pages %d->%d large %d->%d goMeta %d->%d pins %d->%d",
			peakPageCap, cap(s.arena.PagePtrs()), peakLargeCap, cap(s.arena.LargeSpans()), peakGoMeta, s.goRefs.MetadataBytes(), peakPinCap, s.pins.cap)
	}
	s.CollectFull() // arms 1-cycle idle for Arena/GoRefs and shrinks pinTable
	usageBeforeShrink := s.MemoryUsage()
	s.CollectFull() // reclaims high-water Arena/GoRefs capacity
	if cap(s.arena.LargeSpans()) >= peakLargeCap || s.goRefs.MetadataBytes() >= peakGoMeta || s.pins.cap >= peakPinCap || s.MemoryUsage() >= usageBeforeShrink {
		t.Fatalf("CollectFull did not shrink: large %d->%d goRefs %d->%d pins %d->%d usage %d->%d",
			peakLargeCap, cap(s.arena.LargeSpans()), peakGoMeta, s.goRefs.MetadataBytes(), peakPinCap, s.pins.cap, usageBeforeShrink, s.MemoryUsage())
	}
	lookupPinned := func(ref PinRef) (Value, bool) {
		idx, gen := splitPinRef(ref)
		if idx == 0 || idx > s.pins.used || s.pins.ref == arena.NullRef {
			return NilValue(), false
		}
		sl := arena.SliceFast[pinSlot](s.arena, s.pins.ref, 0, int(s.pins.used))[idx-1]
		if sl.nextFree != pinSlotLive || sl.gen != gen {
			return NilValue(), false
		}
		return sl.val, true
	}
	av1, ok1 := lookupPinned(anchorPin1)
	av2, ok2 := lookupPinned(anchorPin2)
	if !ok1 || !ok2 || s.asString(av1).self != anchorStrRef || s.asUserdata(av2).self != anchorUDRef {
		t.Fatal("live ObjRef identity changed across shrink")
	}
	if payload, ok := s.UserdataData[string](s.asUserdata(av2)); !ok || payload != "anchor" {
		t.Fatalf("anchor payload corrupted: (%q, %v)", payload, ok)
	}

	// 3. Re-entrant CollectFull inside __gc finalizer (normal GC and Close) must not trim idle sparePage.
	for _, closing := range []bool{false, true} {
		fs, err := NewStateWithLibs(0, true, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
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
		must(fs.SetMetatableOf(ud, mt))
		if !closing {
			fs.CollectFull()
		}
		fs.Close()
		if called != 1 {
			t.Fatalf("closing=%v: finalizer called %d times, want 1", closing, called)
		}
	}
}

// TestStringInternHashResizeAndOOM covers PR 08 boundaries:
//   - PUC-Rio luaS_hash vectors and natural zero-hash caching (strFlagUnhashed).
//   - Arena-owned short-string buckets: preflight & mid-init rollback, grow-failure keeping old buckets,
//     and shrink-failure restoring chains.
//   - Zero-headroom first-result-string OOM vs fixed reserved-word success, and __tostring reuse.
//   - nativeStringUnpack stack-rooting of dead-but-unswept dynamic short strings across emergency GC.
func TestStringInternHashResizeAndOOM(t *testing.T) {
	// 1. Exact PUC-Rio Lua 5.5.1 lstring.c:luaS_hash vectors + natural zero-hash caching.
	vectors := []struct {
		s    string
		seed uint32
		want uint32
	}{
		{"", 0x12345678, 0x12345678},
		{"hello", 0x12345678, 0xb99f49b3},
		{"__index", 0x9e3779b9, 0x0fdcb11b},
		{strings.Repeat("A", 50), 0xdeadbeef, 0x6c4dfd7e},
	}
	for _, tc := range vectors {
		if got := luaSHash(tc.s, tc.seed); got != tc.want {
			t.Fatalf("luaSHash(%q, 0x%08x) = 0x%08x, want 0x%08x", tc.s, tc.seed, got, tc.want)
		}
	}
	// Clean State with seed=48: luaS_hash(48 zero bytes, 48) == 0; calling hashStr twice catches
	// any fallback that treats Hash==0 as unhashed (since luaS_hash(48 zero bytes, 0) != 0).
	zs, err := NewStateWithLibs(0, false, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	zs.intern.seed = 48
	zls, err := zs.Intern(strings.Repeat("\x00", 48))
	if err != nil {
		zs.Close()
		t.Fatal(err)
	}
	if h1, h2 := zs.hashStr(zls), zs.hashStr(zls); h1 != 0 || h2 != 0 || zls.hdr.Flags&strFlagUnhashed != 0 {
		zs.Close()
		t.Fatalf("zero hash recomputed or unmarked: h1=0x%x h2=0x%x flags=%d", h1, h2, zls.hdr.Flags)
	}
	zs.Close()

	// 2. Initial bucket failure (preflight 1B-short + low-level bucket-succeeds/string-fails rollback)
	// and grow failure keeping old buckets.
	s, err := NewStateWithLibs(0, false, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.intern.seed = 0x9e3779b9
	s.CollectFull()
	if s.intern.bucketsRef != arena.NullRef || len(s.intern.buckets) != 0 {
		t.Fatalf("fresh State should start with lazy nil buckets: ref=%v len=%d", s.intern.bucketsRef, len(s.intern.buckets))
	}
	base := s.MemoryUsage()
	initBucketBytes := minStrBuckets * int(unsafe.Sizeof(arena.ObjRef(0)))
	firstKey := "first_dyn_short"
	liveD, metaD, ok := s.arena.AllocBatchCost(initBucketBytes, luaStringHeaderSize+len(firstKey))
	if !ok {
		t.Fatal("AllocBatchCost failed")
	}
	s.SetMemoryLimit(base + liveD + metaD - 1)
	if ls, err := s.Intern(firstKey); !isMemError(err) || ls != nil || s.intern.bucketsRef != arena.NullRef || s.MemoryUsage() != base {
		t.Fatalf("1B-short initial bucket alloc failed rollback: ls=%v err=%v ref=%v used=%d base=%d",
			ls, err, s.intern.bucketsRef, s.MemoryUsage(), base)
	}
	s.SetMemoryLimit(0)
	// Exercise actual mid-init rollback where initBucketsInTx succeeds and string alloc fails.
	rb, err := NewStateWithLibs(0, false, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	rb.CollectFull()
	bLive, _, ok := rb.arena.AllocCost(initBucketBytes)
	if !ok {
		rb.Close()
		t.Fatal("AllocCost(initBucketBytes) failed")
	}
	rbAllocBase := rb.arena.AllocBytes()
	rb.arena.SetLimit(rbAllocBase + bLive)
	if ls, err := rb.Intern(firstKey); err == nil || ls != nil || rb.intern.bucketsRef != arena.NullRef ||
		len(rb.intern.buckets) != 0 || rb.arena.AllocBytes() != rbAllocBase {
		gotRef, gotLen, gotAlloc := rb.intern.bucketsRef, len(rb.intern.buckets), rb.arena.AllocBytes()
		rb.Close()
		t.Fatalf("mid-init rollback failed: ls=%v err=%v ref=%v len=%d alloc=%d base=%d",
			ls, err, gotRef, gotLen, gotAlloc, rbAllocBase)
	}
	rb.arena.SetLimit(0)
	if ls, err := rb.Intern(firstKey); err != nil || ls == nil || rb.intern.bucketsRef == arena.NullRef {
		rb.Close()
		t.Fatalf("retry after mid-init rollback failed: ls=%v err=%v", ls, err)
	}
	rb.Close()

	s.SetMemoryLimit(base + liveD + metaD)
	ls0, err := s.Intern(firstKey)
	if err != nil || ls0 == nil || s.intern.bucketsRef == arena.NullRef || len(s.intern.buckets) != minStrBuckets {
		t.Fatalf("exact-fit initial bucket alloc failed: ls=%v err=%v ref=%v len=%d",
			ls0, err, s.intern.bucketsRef, len(s.intern.buckets))
	}
	s.SetMemoryLimit(0)

	// Fill to minStrBuckets live pinned dynamic short strings, then trigger grow failure.
	p0, err := s.Ref(StringValue(ls0))
	if err != nil {
		t.Fatal(err)
	}
	pins := []PinRef{p0}
	keys := []string{firstKey}
	ptrs := []*LuaString{ls0}
	for len(keys) < minStrBuckets {
		k := fmt.Sprintf("fill_k_%02d", len(keys))
		ls, err := s.Intern(k)
		if err != nil {
			t.Fatal(err)
		}
		p, perr := s.Ref(StringValue(ls))
		if perr != nil {
			t.Fatal(perr)
		}
		pins = append(pins, p)
		keys = append(keys, k)
		ptrs = append(ptrs, ls)
	}
	oldRef := s.intern.bucketsRef
	oldLen := len(s.intern.buckets)
	overKey := "over_32_fits_without_grow"
	strLive, strMeta, ok := s.arena.AllocCost(luaStringHeaderSize + len(overKey))
	if !ok {
		t.Fatal("AllocCost failed")
	}
	growLive, growMeta, ok := s.arena.ReallocCost(oldRef, oldLen*2*int(unsafe.Sizeof(arena.ObjRef(0))))
	if !ok || growLive+growMeta <= 0 {
		t.Fatalf("expected positive grow cost, got ok=%v %d+%d", ok, growLive, growMeta)
	}
	s.SetMemoryLimit(s.MemoryUsage() + strLive + strMeta)
	overLS, err := s.Intern(overKey)
	if err != nil || overLS == nil {
		t.Fatalf("Intern failed when grow failed but string itself fit: err=%v", err)
	}
	if s.intern.bucketsRef != oldRef || len(s.intern.buckets) != oldLen {
		t.Fatalf("grow failure did not keep old buckets: ref %v->%v len %d->%d", oldRef, s.intern.bucketsRef, oldLen, len(s.intern.buckets))
	}
	s.SetMemoryLimit(0)
	pOver, err := s.Ref(StringValue(overLS))
	if err != nil {
		t.Fatal(err)
	}
	pins = append(pins, pOver)
	keys = append(keys, overKey)
	ptrs = append(ptrs, overLS)
	for i, k := range keys {
		got, err := s.Intern(k)
		if err != nil || got != ptrs[i] {
			t.Fatalf("post-grow-fail lookup[%d] %q mismatch: got=%p want=%p err=%v", i, k, got, ptrs[i], err)
		}
	}

	// 3. Shrink failure restores old buckets & all chains intact; lifting limit shrinks cleanly.
	s.SetMemoryLimit(0)
	for i := range 200 {
		if _, err := s.Intern(fmt.Sprintf("ephem_grow_%03d", i)); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range pins[6:] {
		s.Unref(p)
	}
	pins, keys, ptrs = pins[:6], keys[:6], ptrs[:6]
	s.collectEmergency()
	bigLen := len(s.intern.buckets)
	bigRef := s.intern.bucketsRef
	if bigLen <= minStrBuckets*2 {
		t.Fatalf("expected oversized buckets before shrink test, got %d", bigLen)
	}
	halfBytes := (bigLen / 2) * int(unsafe.Sizeof(arena.ObjRef(0)))
	var fillers []arena.ObjRef
	// Share bigRef's slab page so shrink cannot reclassify in-place and exercises page allocation failure.
	if comp, err := s.arena.AllocZeroed(bigLen * int(unsafe.Sizeof(arena.ObjRef(0)))); err != nil {
		t.Fatal(err)
	} else {
		fillers = append(fillers, comp)
	}
	for range 64 {
		liveD, metaD, ok := s.arena.ReallocCost(bigRef, halfBytes)
		if ok && liveD+metaD > 0 {
			break
		}
		fillSz := arena.MaxSmallSize
		if fillSz == halfBytes {
			fillSz = 16384
		}
		r, err := s.arena.AllocZeroed(fillSz)
		if err != nil {
			t.Fatal(err)
		}
		fillers = append(fillers, r)
	}
	if liveDShrink, metaDShrink, okShrink := s.arena.ReallocCost(bigRef, halfBytes); !okShrink || liveDShrink+metaDShrink <= 0 {
		t.Fatalf("failed to reach shrink metadata-growth boundary: ok=%v liveD=%d metaD=%d", okShrink, liveDShrink, metaDShrink)
	}
	s.SetMemoryLimit(s.MemoryUsage())
	beforeUsage := s.MemoryUsage()
	if s.intern.resizeBuckets(bigLen/2, false) {
		t.Fatal("expected shrink Realloc to fail when page-table metadata growth exceeds limit")
	}
	if s.intern.bucketsRef != bigRef || len(s.intern.buckets) != bigLen || s.MemoryUsage() != beforeUsage {
		t.Fatalf("shrink failure corrupted buckets or ledger: ref %v->%v len %d->%d usage %d->%d",
			bigRef, s.intern.bucketsRef, bigLen, len(s.intern.buckets), beforeUsage, s.MemoryUsage())
	}
	for i, k := range keys {
		got, ok := s.intern.lookupExistingShort(k)
		if !ok || got != ptrs[i] {
			t.Fatalf("shrink failure lost/corrupted key[%d] %q", i, k)
		}
	}
	s.SetMemoryLimit(0)
	for _, r := range fillers {
		s.arena.Free(r)
	}
	s.CollectFull()
	if len(s.intern.buckets) != bigLen/2 {
		t.Fatalf("normal GC did not halve buckets after lifting limit: got %d want %d", len(s.intern.buckets), bigLen/2)
	}
	for i, k := range keys {
		got, ok := s.intern.lookupExistingShort(k)
		if !ok || got != ptrs[i] {
			t.Fatalf("post-shrink lookup[%d] %q failed", i, k)
		}
	}
	for _, p := range pins {
		s.Unref(p)
	}

	// 4. Zero-headroom first-result-string OOM vs fixed reserved-word success (matching Lua 5.5.1 luaX_init).
	limitCases := []struct {
		name  string
		setup string
		call  string
		want  string // empty => expect OOM; non-empty => expect fixed string with 0 memory delta
	}{
		{"type_num", "", "return type(1)", ""},
		{"math.type_int", "", "return math.type(1)", ""},
		{"math.type_float", "", "return math.type(1.5)", ""},
		{"io.type_open", "", "return io.type(io.stdout)", ""},
		{"io.type_closed", "F = io.tmpfile(); F:close()", "return io.type(F)", ""},
		{"os.setlocale", "", "return os.setlocale()", ""},
		{"tostring_num", "", "return tostring(12345)", ""},
		{"tostring_nil", "", "return tostring(nil)", "nil"},
		{"tostring_true", "", "return tostring(true)", "true"},
		{"tostring_false", "", "return tostring(false)", "false"},
		{"type_nil", "", "return type(nil)", "nil"},
		{"type_fn", "", "return type(tostring)", "function"},
		{"tostring_mm_existing", `S = string.rep("L", 60); O = setmetatable({}, {__tostring = function() return S end})`, "return tostring(O)", strings.Repeat("L", 60)},
		{"tostring_mm_num", `A = setmetatable({}, {__tostring = function() return 12345 end})`, "return tostring(A)", ""},
	}
	for _, tc := range limitCases {
		fs := NewTestStateNoEnv()
		if tc.setup != "" {
			cl, err := fs.LoadChunk([]byte(tc.setup), "=setup")
			if err != nil {
				fs.Close()
				t.Fatalf("%s setup load: %v", tc.name, err)
			}
			if _, err := fs.Call(cl); err != nil {
				fs.Close()
				t.Fatalf("%s setup call: %v", tc.name, err)
			}
		}
		cl, err := fs.LoadChunk([]byte(tc.call), "=call")
		if err != nil {
			fs.Close()
			t.Fatalf("%s call load: %v", tc.name, err)
		}
		pin, err := fs.Ref(cl)
		if err != nil {
			t.Fatalf("%s Ref: %v", tc.name, err)
		}
		fs.CollectFull()
		before := fs.MemoryUsage()
		fs.SetMemoryLimit(before)
		res, cerr := fs.Call(cl)
		fs.Unref(pin)
		if tc.want == "" {
			if !isMemError(cerr) {
				fs.Close()
				t.Fatalf("%s at zero headroom: err=%v, want memError", tc.name, cerr)
			}
		} else if cerr != nil || len(res) != 1 || !res[0].IsString() || fs.StringData(fs.asString(res[0])) != tc.want {
			fs.Close()
			t.Fatalf("%s at zero headroom: res=%v err=%v, want %q", tc.name, res, cerr, tc.want)
		}
		if after := fs.MemoryUsage(); after != before {
			fs.Close()
			t.Fatalf("%s at zero headroom mutated memory: before=%d after=%d", tc.name, before, after)
		}
		fs.SetMemoryLimit(0)
		fs.Close()
	}

	// 5. nativeStringUnpack dead-but-unswept dynamic short strings must take stack-rooted Pass 2.
	for _, tc := range []struct {
		slack   int64
		wantOOM bool
	}{
		{-176, true},
		{-128, false},
	} {
		us := NewTestStateNoEnv()
		clSetup, err := us.LoadChunk([]byte(`
			local unpack, sub, rep = string.unpack, string.sub, string.rep
			local buf = "alpha_dyn_short_str_one\0beta_dyn_short_str_two\0" .. rep("P", 20)
			PREP = function() local _1, _2, _3 = sub(buf, 1, 23), sub(buf, 25, 46), rep("J", 80) end
			RUN = function() return unpack("zz", buf) end
			collectgarbage("collect")
			collectgarbage("stop")
		`), "=unpack_dead")
		if err != nil {
			us.Close()
			t.Fatal(err)
		}
		if _, err := us.Call(clSetup); err != nil {
			us.Close()
			t.Fatal(err)
		}
		us.CollectFull()
		if _, err := us.Call(GetGlobalRaw(us, "PREP")); err != nil {
			us.Close()
			t.Fatal(err)
		}
		us.SetMemoryLimit(us.MemoryUsage() + tc.slack)
		ures, uerr := us.Call(GetGlobalRaw(us, "RUN"))
		us.SetMemoryLimit(0)
		if tc.wantOOM {
			if !isMemError(uerr) {
				us.Close()
				t.Fatalf("unpack slack=%d: got res=%v err=%v, want memError", tc.slack, ures, uerr)
			}
		} else {
			if uerr != nil || len(ures) != 3 || !ures[0].IsString() || !ures[1].IsString() || !ures[2].IsInt() ||
				!us.arena.IsLive(ures[0].Ref()) || !us.arena.IsLive(ures[1].Ref()) ||
				us.StringData(us.asString(ures[0])) != "alpha_dyn_short_str_one" ||
				us.StringData(us.asString(ures[1])) != "beta_dyn_short_str_two" ||
				ures[2].Int() != 48 {
				us.Close()
				t.Fatalf("unpack slack=%d: unexpected res=%v err=%v", tc.slack, ures, uerr)
			}
			if s1, err := us.Intern("alpha_dyn_short_str_one"); err != nil || ures[0] != StringValue(s1) {
				us.Close()
				t.Fatalf("unpack slack=%d: result[0] lost canonical interning: err=%v", tc.slack, err)
			}
		}
		us.Close()
	}
}
