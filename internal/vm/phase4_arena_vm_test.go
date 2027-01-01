package vm

import (
	"fmt"
	"math"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"
	"weak"

	"github.com/yuchanns/moelua/internal/arena"
)

func assertTypeContainsNoGoPointers(t *testing.T, typ reflect.Type, path string) {
	t.Helper()
	switch typ.Kind() {
	case reflect.Ptr, reflect.UnsafePointer, reflect.String, reflect.Slice,
		reflect.Map, reflect.Chan, reflect.Func, reflect.Interface:
		t.Fatalf("Arena noscan type %s contains Go pointer-bearing kind %s (%s)", path, typ.Kind(), typ)
	case reflect.Array:
		assertTypeContainsNoGoPointers(t, typ.Elem(), path+"[]")
	case reflect.Struct:
		for i := range typ.NumField() {
			f := typ.Field(i)
			assertTypeContainsNoGoPointers(t, f.Type, path+"."+f.Name)
		}
	}
}

// TestPhase4NoscanArenaStructZeroPointers enforces at test time that every VM object stored
// inside per-State noscan Arena slabs contains zero Go pointers (ptrdata == 0), guaranteeing
// Go's GC never scans Lua VM heaps and writes emit zero Go write barriers.
func TestPhase4NoscanArenaStructZeroPointers(t *testing.T) {
	types := []any{
		Value{},
		LuaString{},
		Table{},
		tableHash{},
		hashNode{},
		Shape{},
		shapeRegistry{},
		shapeIndexEntry{},
		ICEntry{},
		polyEntry{},
		Closure{},
		Upvalue{},
		Userdata{},
		ArenaNative{},
		ArenaProto{},
		callFrame{},
		Thread{},
	}
	for _, sample := range types {
		rt := reflect.TypeOf(sample)
		assertTypeContainsNoGoPointers(t, rt, rt.Name())
	}
}

// TestPhase4GoRefsUserdataAndDynamicNativeReclamation verifies that Go host objects bridged
// via State.goRefs (Userdata payloads and dynamic NativeFunc closures) are released cleanly
// when Lua's Arena GC sweeps them and reclaimed by Go's GC.
func TestPhase4GoRefsUserdataAndDynamicNativeReclamation(t *testing.T) {
	s := NewTestState()
	defer s.Close()

	baseRefs := s.ArenaStats().GoRefsLive
	var wpUD, wpFn weak.Pointer[byte]
	var udCanary, fnCanary Value

	func() {
		udBuf := make([]byte, 32*1024)
		wpUD = weak.Make(&udBuf[0])
		udVal, err := s.NewUserdata(udBuf, 0)
		if err != nil {
			t.Fatal(err)
		}
		udCanary = udVal
		MustNoErr(t, s.SetGlobalMM("HOST_UD", udVal))

		fnBuf := make([]byte, 32*1024)
		wpFn = weak.Make(&fnBuf[0])
		captured := fnBuf
		fnVal, err := s.NewNative(&NativeFunc{
			Name: "ephemeral_cb",
			Fn: func(_ *State, _ []Value) ([]Value, error) {
				return []Value{IntValue(int64(len(captured)))}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		fnCanary = fnVal
		MustNoErr(t, s.SetGlobalMM("HOST_FN", fnVal))

		res, err := s.Call(fnVal)
		if err != nil || len(res) != 1 || res[0].Int() != 32*1024 {
			t.Fatalf("dynamic native call failed: res=%v err=%v", res, err)
		}
		if live := s.ArenaStats().GoRefsLive; live != baseRefs+2 {
			t.Fatalf("expected GoRefsLive=%d while userdata+native live, got %d", baseRefs+2, live)
		}
	}()
	MustNoErr(t, s.SetGlobalMM("HOST_UD", NilValue()))
	MustNoErr(t, s.SetGlobalMM("HOST_FN", NilValue()))
	s.CollectFull()

	if s.IsLive(udCanary) {
		t.Fatalf("unreachable userdata remained live in Arena after CollectFull")
	}
	if s.IsLive(fnCanary) {
		t.Fatalf("unreachable dynamic native remained live in Arena after CollectFull")
	}
	if live := s.ArenaStats().GoRefsLive; live != baseRefs {
		t.Fatalf("expected GoRefsLive to return to %d after sweep, got %d", baseRefs, live)
	}

	reclaimed := false
	for range 20 {
		runtime.GC()
		if wpUD.Value() == nil && wpFn.Value() == nil {
			reclaimed = true
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !reclaimed {
		t.Fatalf("Go host payloads bridged via GoRefs were not reclaimed by Go GC (ud=%v fn=%v)",
			wpUD.Value() != nil, wpFn.Value() != nil)
	}
}

// TestPhase4InlineCacheSweepAndShapeReuse verifies that Arena GC PreSweep invalidates
// stale monomorphic and polymorphic inline-cache entries before dead Shapes are swept and
// their Arena slots reused for unrelated new Shapes.
func TestPhase4InlineCacheSweepAndShapeReuse(t *testing.T) {
	s := NewTestState()
	defer s.Close()

	cl, err := s.LoadChunk([]byte(`
		local function getX(t) return t.x end
		local function setZ(t, v) t.z = v end

		-- Phase 1: warm monomorphic & polymorphic ICs with ephemeral shapes and prototypes.
		for round = 1, 20 do
			local proto = { x = "round_" .. round }
			local mt = { __index = proto }
			local o1 = setmetatable({ ["a" .. round] = 1 }, mt)
			local o2 = setmetatable({ ["b" .. round] = 2 }, mt)
			assert(getX(o1) == "round_" .. round)
			assert(getX(o2) == "round_" .. round)
			setZ(o1, round * 10)
			assert(o1.z == round * 10)
		end

		-- Sweep all dead shapes and proto values; Arena will reuse freed Shape slots.
		collectgarbage("collect")

		-- Phase 2: allocate completely different shapes reusing freed Arena slots.
		for round = 1, 20 do
			local fresh = { ["q" .. round] = 100, x = 900 + round }
			assert(getX(fresh) == 900 + round, "stale IC hit after Shape slot reuse at round " .. round)
			setZ(fresh, "ok_" .. round)
			assert(fresh.z == "ok_" .. round)
		end
		return "ok"
	`), "=ic_shape_reuse")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil || len(res) != 1 || s.StringData(s.AsString(res[0])) != "ok" {
		t.Fatalf("IC sweep & shape reuse failed: res=%v err=%v", res, err)
	}
}

// TestPhase4CloneSnapshotStateIsolation verifies that concurrent States cloned via
// Arena.CloneSnapshot() share frozen stdlib strings safely while keeping all mutable
// stdlib tables, metatables, shapes, and GC state strictly isolated per VM.
func TestPhase4CloneSnapshotStateIsolation(t *testing.T) {
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			s := NewTestState()
			defer s.Close()

			script := fmt.Sprintf(`
				-- Mutate stdlib tables, metatables, and package state uniquely per VM.
				math.worker_id = %d
				string.worker_tag = "vm_%d"
				package.loaded["mod_%d"] = { id = %d }
				local smt = getmetatable("")
				smt.__index.custom_%d = function(self) return self .. ":%d" end

				if (%d %% 2) == 0 then
					collectgarbage("generational")
				else
					collectgarbage("incremental")
				end
				local t = {}
				for i = 1, 200 do
					t["k" .. i] = ("hi"):custom_%d()
				end
				collectgarbage("collect")

				assert(math.worker_id == %d)
				assert(string.worker_tag == "vm_%d")
				assert(package.loaded["mod_%d"].id == %d)
				assert(t.k200 == "hi:%d")
				-- Ensure no other worker's mutations leaked into this VM.
				local other = (%d + 1) %% %d
				assert(package.loaded["mod_" .. other] == nil)
				assert(smt.__index["custom_" .. other] == nil)
				return "ok"
			`, id, id, id, id, id, id, id, id, id, id, id, id, id, id, workers)

			cl, err := s.LoadChunk([]byte(script), fmt.Sprintf("=iso_%d", id))
			if err != nil {
				errs <- fmt.Errorf("worker %d load: %w", id, err)
				return
			}
			res, err := s.Call(cl)
			if err != nil || len(res) != 1 || s.StringData(s.AsString(res[0])) != "ok" {
				errs <- fmt.Errorf("worker %d call: res=%v err=%v", id, res, err)
				return
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// TestPhase4HighDensityMultiVMGoGCIsolation exercises many live concurrent States holding
// rich Arena-backed object graphs across Go GC cycles and verifies clean teardown.
func TestPhase4HighDensityMultiVMGoGCIsolation(t *testing.T) {
	const numVMs = 128
	states := make([]*State, numVMs)
	for i := range numVMs {
		s := NewTestState()
		cl, err := s.LoadChunk([]byte(fmt.Sprintf(`
			STATE = {}
			for j = 1, 50 do
				STATE[j] = { id = %d, j = j, text = "item_" .. %d .. "_" .. j }
			end
			function SUM()
				local acc = 0
				for j = 1, #STATE do
					acc = acc + STATE[j].id + STATE[j].j
				end
				return acc
			end
		`, i, i)), fmt.Sprintf("=vm_%d", i))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(cl); err != nil {
			t.Fatal(err)
		}
		states[i] = s
	}

	runtime.GC()

	var wg sync.WaitGroup
	errs := make(chan error, numVMs)
	for i, s := range states {
		wg.Add(1)
		go func(id int, st *State) {
			defer wg.Done()
			v, err := st.Call1(GetGlobalRaw(st, "SUM"))
			want := int64(50*id + 50*51/2)
			if err != nil || !v.IsInt() || v.Int() != want {
				errs <- fmt.Errorf("vm %d SUM = (%v, %v), want %d", id, v, err, want)
				return
			}
			st.CollectFull()
		}(i, s)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	for i, s := range states {
		s.Close()
		st := s.ArenaStats()
		if st.BackingBytes != 0 || st.LiveObjects != 0 || st.GoRefsLive != 0 {
			t.Fatalf("vm %d did not release Arena/GoRefs on Close: %+v", i, st)
		}
	}
	// Ensure strings import is used in a sanity assertion on frozen stdlib strings.
	sCheck := NewTestState()
	defer sCheck.Close()
	if !strings.HasPrefix(sCheck.FormatValue(GetGlobalRaw(sCheck, "_VERSION")), "Lua 5.5") {
		t.Fatalf("unexpected _VERSION: %s", sCheck.FormatValue(GetGlobalRaw(sCheck, "_VERSION")))
	}
}

func mustInternTest(t *testing.T, s *State, name string) *LuaString {
	t.Helper()
	ls, err := s.Intern(name)
	if err != nil {
		t.Fatal(err)
	}
	return ls
}

func mustTableTest(t *testing.T, s *State, nseq, nrec int) *Table {
	t.Helper()
	tbl, err := s.NewTable(nseq, nrec)
	if err != nil {
		t.Fatal(err)
	}
	return tbl
}

func TestPhase4ShapeTransitionHashReuseAndWeakReclaim(t *testing.T) {
	if !OptimizeEnabled {
		t.Skip("shapes disabled under moeluafaithful")
	}
	s := NewTestState()
	defer s.Close()

	// 1. > 1024 transitions on rootSh promote to tableHash and reuse exact Shapes (zero orphans).
	if err := s.StopGC(); err != nil {
		t.Fatal(err)
	}
	const n = 1500
	holder := mustTableTest(t, s, n, 0)
	MustNoErr(t, s.SetGlobalMM("HOLDER", TableValue(holder)))
	for i := range n {
		tbl := mustTableTest(t, s, 0, 0)
		MustNoErr(t, tbl.RawSetStr(s, mustInternTest(t, s, fmt.Sprintf("k%d", i)), IntValue(int64(i+1))))
		MustNoErr(t, holder.RawSetInt(s, int64(i+1), TableValue(tbl)))
	}
	rootSh := arena.AsSmall[Shape](s.arena, s.shapes.rootRef)
	if rootSh.transRef == arena.NullRef || rootSh.nTrans() != 0 {
		t.Fatalf("expected rootSh to promote to tableHash, got transRef=%d nTrans=%d", rootSh.transRef, rootSh.nTrans())
	}
	for _, idx := range []int{0, 3, 4, 1023, 1024, 1025, n - 1} {
		orig := s.asTable(holder.RawGetInt(s, int64(idx+1)))
		k := mustInternTest(t, s, fmt.Sprintf("k%d", idx))
		if got := orig.RawGetStr(s, k); !got.IsInt() || got.Int() != int64(idx+1) {
			t.Fatalf("table %d key k%d = %v, want %d", idx, idx, got, idx+1)
		}
		reuse := mustTableTest(t, s, 0, 0)
		MustNoErr(t, reuse.RawSetStr(s, k, IntValue(99)))
		if reuse.shapeRef != orig.shapeRef {
			t.Fatalf("key k%d created orphan Shape %d != reused %d", idx, reuse.shapeRef, orig.shapeRef)
		}
	}

	// 2. Inline->tableHash spill OOM (+80B fits neither transition spill nor dict fallback)
	// must leave RawSetStr's table unchanged and create zero orphan Shapes; then reuse the same
	// parent Shape to verify hash promotion, inline demotion at <=4 survivors, and unlink at 0.
	parent := mustTableTest(t, s, 0, 1)
	kBase := mustInternTest(t, s, "oom_base")
	MustNoErr(t, parent.RawSetStr(s, kBase, IntValue(1)))
	MustNoErr(t, s.SetGlobalMM("OOM_PARENT", TableValue(parent)))
	kids := mustTableTest(t, s, 8, 0)
	MustNoErr(t, s.SetGlobalMM("SPILL_KIDS", TableValue(kids)))
	for i := range 4 {
		c := mustTableTest(t, s, 0, 2)
		MustNoErr(t, c.RawSetStr(s, kBase, IntValue(1)))
		MustNoErr(t, c.RawSetStr(s, mustInternTest(t, s, fmt.Sprintf("spill_%d", i)), IntValue(int64(i))))
		MustNoErr(t, kids.RawSetInt(s, int64(i+1), TableValue(c)))
	}
	kFresh := mustInternTest(t, s, "spill_4_oom")
	MustNoErr(t, s.SetGlobalMM("OOM_KEY", StringValue(kFresh)))
	if err := s.RestartGC(); err != nil {
		t.Fatal(err)
	}
	s.CollectFull()

	origRef, origNextID := parent.shapeRef, s.shapes.nextID
	s.SetMemoryLimit(s.MemoryUsage() + 80)
	oomErr := parent.RawSetStr(s, kFresh, IntValue(8))
	s.SetMemoryLimit(0)
	if oomErr == nil {
		t.Fatalf("expected OOM on shape write under +80B limit")
	}
	if parent.shapeRef != origRef || parent.RawGetStr(s, kBase).Int() != 1 || !parent.RawGetStr(s, kFresh).IsNil() {
		t.Fatalf("failed write mutated table: shape=%d want %d", parent.shapeRef, origRef)
	}
	if s.shapes.nextID != origNextID {
		t.Fatalf("failed write allocated orphan shape: nextID %d -> %d", origNextID, s.shapes.nextID)
	}

	// 3. Drop rootSh's 1500 tables -> rootSh transition hash shrinks; promote parent to 8 kids,
	// then prune to 2 (demotes inline) and to 0 (unlinks from transHead).
	origRootTransSize := arena.AsSmall[tableHash](s.arena, rootSh.transRef).size()
	MustNoErr(t, s.SetGlobalMM("HOLDER", NilValue()))
	MustNoErr(t, s.SetGlobalMM("OOM_KEY", NilValue()))
	for i := 4; i < 8; i++ {
		c := mustTableTest(t, s, 0, 2)
		MustNoErr(t, c.RawSetStr(s, kBase, IntValue(1)))
		MustNoErr(t, c.RawSetStr(s, mustInternTest(t, s, fmt.Sprintf("spill_%d", i)), IntValue(int64(i))))
		MustNoErr(t, kids.RawSetInt(s, int64(i+1), TableValue(c)))
	}
	parentSh := arena.AsSmall[Shape](s.arena, parent.shapeRef)
	if parentSh.transRef == arena.NullRef || parentSh.nTrans() != 0 {
		t.Fatalf("expected parentSh to promote to tableHash, got transRef=%d nTrans=%d", parentSh.transRef, parentSh.nTrans())
	}
	for i := 2; i < 8; i++ {
		MustNoErr(t, kids.RawSetInt(s, int64(i+1), NilValue()))
	}
	s.CollectFull()
	if parentSh.transRef != arena.NullRef || parentSh.nTrans() != 2 || !parentSh.isTracked() {
		t.Fatalf("expected parentSh to demote inline with 2 survivors, got transRef=%d nTrans=%d tracked=%v",
			parentSh.transRef, parentSh.nTrans(), parentSh.isTracked())
	}
	MustNoErr(t, s.SetGlobalMM("SPILL_KIDS", NilValue()))
	s.CollectFull()
	if rootSh.transRef != arena.NullRef {
		if shrunk := arena.AsSmall[tableHash](s.arena, rootSh.transRef).size(); shrunk >= origRootTransSize {
			t.Fatalf("expected rootSh transition hash to shrink after idle GC: before=%d after=%d", origRootTransSize, shrunk)
		}
	}
	if parentSh.transRef != arena.NullRef || parentSh.nTrans() != 0 || parentSh.isTracked() {
		t.Fatalf("expected parentSh transitions fully reclaimed and unlinked, got transRef=%d nTrans=%d tracked=%v",
			parentSh.transRef, parentSh.nTrans(), parentSh.isTracked())
	}
}

func TestPhase4LoadChunkICMemoryPreflightAccountsArenaRounding(t *testing.T) {
	if !OptimizeEnabled {
		t.Skip("IC tables are only allocated when OptimizeEnabled is true")
	}
	s := NewTestState()
	defer s.Close()

	var sb strings.Builder
	sb.WriteString("local n = 0\n")
	for range 47 {
		sb.WriteString("n = n + math.pi\n")
	}
	sb.WriteString("return n\n")

	p, err := s.CompileString("=ic_preflight", sb.String())
	if err != nil {
		t.Fatal(err)
	}
	if p.ICCount < 94 {
		t.Fatalf("expected >= 94 IC entries for 47 math.pi ops, got %d", p.ICCount)
	}

	s.CollectFull()
	base := s.MemoryUsage()
	baseStats := s.MemoryStats()
	baseArena := s.ArenaStats().AllocBytes

	// Unrounded logical IC size (4,512B for 94 entries) is strictly smaller than its 6,144B Arena slot;
	// loading under a limit equal to the unrounded estimate must fail rather than overshooting the limit.
	unroundedICBytes := int64(p.ICCount) * int64(unsafe.Sizeof(ICEntry{}))
	_, roundedIC := arena.SizeClassFor(int(unroundedICBytes))
	roundedICBytes := int64(roundedIC)
	if roundedICBytes <= unroundedICBytes {
		t.Fatalf("expected Arena rounding gap for ICCount=%d: unrounded=%d rounded=%d",
			p.ICCount, unroundedICBytes, roundedICBytes)
	}
	plan, _ := s.loadPreflightPlan(p, true, false, nil, math.MaxInt64)
	pLive, pMeta, ok := s.arena.AllocBatchCost(plan.sizes...)
	if !ok {
		t.Fatal("AllocBatchCost failed")
	}
	preflight := pLive + pMeta + plan.extraBytes + plan.protoMetaDelta + int64(plan.longStrCount)*goMapEntryMetaBytes
	unroundedLimit := base + preflight - (roundedICBytes - unroundedICBytes)
	s.SetMemoryLimit(unroundedLimit)
	if _, err := s.Load(p); err == nil {
		t.Fatalf("Load unexpectedly succeeded under unrounded limit=%d (usage=%d, preflight=%d)",
			unroundedLimit, s.MemoryUsage(), preflight)
	}
	if usage := s.MemoryUsage(); usage > unroundedLimit {
		t.Fatalf("MemoryUsage=%d exceeded limit=%d after rejected Load", usage, unroundedLimit)
	}

	// Setting the limit to base + preflight must succeed and stay within budget.
	s.SetMemoryLimit(base + preflight)
	cl, err := s.Load(p)
	if err != nil {
		t.Fatalf("Load failed at exact preflight budget=%d: %v", base+preflight, err)
	}
	if cl == nil {
		t.Fatal("Load returned nil closure")
	}
	if usage := s.MemoryUsage(); usage > base+preflight {
		t.Fatalf("Load succeeded while exceeding limit: usage=%d > limit=%d", usage, base+preflight)
	}
	cl = nil
	s.CollectFull()
	afterStats := s.MemoryStats()
	if afterStats.Live != baseStats.Live || s.ArenaStats().AllocBytes != baseArena || afterStats.Reserved != 0 {
		t.Fatalf("IC/proto memory leaked after unpinning and CollectFull: live=%d want=%d alloc=%d want=%d reserved=%d",
			afterStats.Live, baseStats.Live, s.ArenaStats().AllocBytes, baseArena, afterStats.Reserved)
	}
}

func TestPhase4FreshStateCompactedFootprint(t *testing.T) {
	s := NewTestState()
	defer s.Close()

	st := s.ArenaStats()
	if st.BackingBytes <= 0 || st.BackingBytes > 64*1024 {
		t.Fatalf("fresh NewTestState() Arena BackingBytes = %d, want (0, 65536] (compacted snapshot)", st.BackingBytes)
	}
	if st.AllocBytes > st.BackingBytes {
		t.Fatalf("fresh NewTestState() AllocBytes=%d > BackingBytes=%d", st.AllocBytes, st.BackingBytes)
	}

	// Verify frozen string arena is also compacted and shared read-only.
	tmpl := getStdTemplate(LibAll)
	if fb := tmpl.strArena.BackingBytes(); fb <= 0 || fb > 32*1024 {
		t.Fatalf("frozen stdlib strArena BackingBytes = %d, want (0, 32768]", fb)
	}

	// Verify mutating the cloned State allocates into fresh progressive runtime pages cleanly.
	cl, err := s.LoadChunk([]byte(`
		local t = {}
		for i = 1, 200 do
			t[i] = { x = i, y = i * 2, label = "item_" .. i }
		end
		local sum = 0
		for i = 1, #t do sum = sum + t[i].x + t[i].y end
		return sum
	`), "=compact_mutate")
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.Call1(cl)
	if err != nil || !v.IsInt() || v.Int() != 3*200*201/2 {
		t.Fatalf("compact_mutate returned (%v, %v), want %d", v, err, 3*200*201/2)
	}
	// Progressive runtime pages should keep small-script backing well below legacy 64 KiB-per-class overhead.
	if after := s.ArenaStats().BackingBytes; after > 256*1024 {
		t.Fatalf("small script Arena BackingBytes=%d unexpectedly high (> 256 KiB)", after)
	}
}

func TestPhase4CollectFullReleasesSparePageAndTrimsRamps(t *testing.T) {
	s := NewTestState()
	defer s.Close()

	// Create enough short-lived tables to ramp the 64B class up to full 64 KiB pages,
	// then drop references and trigger an explicit CollectFull (collectgarbage("collect")).
	cl, err := s.LoadChunk([]byte(`
		local tmp = {}
		for i = 1, 5000 do
			tmp[i] = { a = i, b = i + 1 }
		end
		tmp = nil
		collectgarbage("collect")
		return 1
	`), "=trim_idle")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call1(cl); err != nil {
		t.Fatal(err)
	}

	// After explicit collectgarbage("collect"), cached 64 KiB sparePage must be dropped
	// so BackingBytes settles tightly near AllocBytes (no 64 KiB hysteresis page retained).
	st := s.ArenaStats()
	if st.BackingBytes-st.AllocBytes > 32*1024 {
		t.Fatalf("post-CollectFull Arena slack too high (sparePage retained?): backing=%d alloc=%d diff=%d",
			st.BackingBytes, st.AllocBytes, st.BackingBytes-st.AllocBytes)
	}

	// Reallocating a single small table after CollectFull must open a compact page (<= 4 KiB),
	// not stay latched at a 64 KiB slab page from the earlier transient burst.
	beforeBacking := st.BackingBytes
	cl2, err := s.LoadChunk([]byte(`ONE_TBL = { x = 1 }`), "=one_tbl")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call1(cl2); err != nil {
		t.Fatal(err)
	}
	afterBacking := s.ArenaStats().BackingBytes
	if growth := afterBacking - beforeBacking; growth > 24*1024 {
		t.Fatalf("post-CollectFull small allocation grew Arena backing by %d bytes (latched at 64 KiB slab?)", growth)
	}
}
