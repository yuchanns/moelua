package vm

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

func runTableTestLua(t *testing.T, s *State, name, src string) []Value {
	t.Helper()
	cl, err := s.LoadChunk([]byte(src), "="+name)
	if err != nil {
		t.Fatalf("%s load: %v", name, err)
	}
	res, err := s.Call(cl)
	if err != nil {
		t.Fatalf("%s call failed: %v", name, err)
	}
	return res
}

// TestTableRehashOccupancyAndShrinking verifies Lua 5.5.1 ltable.c Brent hashing,
// capacity/rehash rules, in-place dead keys, upfront NewTable sizing, and bounded
// memory under sliding windows, sparse keys, peak deletion, and weak-table shrink.
func TestTableRehashOccupancyAndShrinking(t *testing.T) {
	t.Run("brent_relocation", func(t *testing.T) {
		s := NewTestState()
		defer s.Close()

		tbl, err := s.NewTable(0, 0)
		if err != nil || !tbl.setNodeVectorInTx(s, nil, 8) {
			t.Fatalf("init 8-node hash failed: %v", err)
		}
		h := arena.AsSmall[tableHash](s.arena, tbl.storageRef)
		nodes := h.nodesSlice(s.arena)

		for _, tc := range []struct {
			k    Value
			want int
		}{
			{BoolValue(false), 0}, {BoolValue(true), 1},
			{FloatValue(math.Inf(1)), 0}, {FloatValue(math.Inf(-1)), 0},
		} {
			if got := s.mainPosition(h, tc.k); got != tc.want {
				t.Fatalf("mainPosition(%v) = %d, want %d", tc.k, got, tc.want)
			}
		}
		// Keys 0, 7, 14 collide at mp=0 (mod 7) -> slots 0 -> 6 -> 7.
		// Key 6 (mp=6) must relocate key 14 (othern=0 != 6) from slot 6 to 5 and bump dictGen.
		gen0 := h.dictGen
		for _, kv := range [][2]int64{{0, 100}, {7, 107}, {14, 114}} {
			if err := tbl.RawSet(s, IntValue(kv[0]), IntValue(kv[1])); err != nil {
				t.Fatal(err)
			}
		}
		if nodes[0].key != IntValue(0) || nodes[6].key != IntValue(14) || nodes[7].key != IntValue(7) || h.dictGen != gen0 {
			t.Fatalf("unexpected pre-relocation state: [0]=%v [6]=%v [7]=%v gen=%d/%d", nodes[0].key, nodes[6].key, nodes[7].key, h.dictGen, gen0)
		}
		if err := tbl.RawSet(s, IntValue(6), IntValue(106)); err != nil {
			t.Fatal(err)
		}
		if h.dictGen <= gen0 || nodes[6].key != IntValue(6) || nodes[6].next != 0 ||
			nodes[5].key != IntValue(14) || 5+int(nodes[5].next) != 7 || int(nodes[0].next) != 5 {
			t.Fatalf("Brent relocation broken: gen=%d/%d [0].next=%d [5]=(%v,%d) [6]=(%v,%d)",
				gen0, h.dictGen, nodes[0].next, nodes[5].key, nodes[5].next, nodes[6].key, nodes[6].next)
		}
	})

	t.Run("ltable_dims_and_dictgen", func(t *testing.T) {
		s := NewTestState()
		defer s.Close()

		checkDims := func(label string, tb *Table, wantArr uint32, wantHash int) {
			t.Helper()
			gotHash := 0
			if tb.hasHash() {
				gotHash = arena.AsSmall[tableHash](s.arena, tb.storageRef).size()
			}
			if tb.arrCap != wantArr || gotHash != wantHash {
				t.Fatalf("%s: got (arrCap=%d, hashCap=%d), want (%d, %d)", label, tb.arrCap, gotHash, wantArr, wantHash)
			}
		}

		// Dynamic array/hash transitions & sparse shrink (ltable.c / nextvar.lua).
		a, _ := s.NewTable(0, 0)
		MustNoErr(t, a.RawSetInt(s, 2, IntValue(1)))
		checkDims("a[2]=1", a, 2, 0)

		a, _ = s.NewTable(0, 0)
		MustNoErr(t, a.RawSetInt(s, 0, IntValue(1)))
		checkDims("a[0]=1", a, 0, 1)
		MustNoErr(t, a.RawSetInt(s, 2, IntValue(1)))
		checkDims("a[0]=1;a[2]=1", a, 2, 1)

		a, _ = s.NewTable(0, 0)
		MustNoErr(t, a.RawSetInt(s, 0, IntValue(1)))
		MustNoErr(t, a.RawSetInt(s, 1, IntValue(1)))
		checkDims("a[0]=1;a[1]=1", a, 1, 1)

		// Specialized and generic arrays follow exact 1<<ceilLog2 capacities.
		for _, tc := range []struct {
			name string
			val  func(int64) Value
			kind arrKind
		}{
			{"int", func(i int64) Value { return IntValue(i) }, arrInt},
			{"float", func(i int64) Value { return FloatValue(float64(i) + 0.5) }, arrFloat},
			{"bool", func(i int64) Value { return BoolValue(i%2 == 0) }, arrBool},
			{"generic", func(i int64) Value { sub, _ := s.NewTable(0, 0); return TableValue(sub) }, arrGeneric},
		} {
			tb, _ := s.NewTable(0, 0)
			for i := int64(1); i <= 17; i++ {
				MustNoErr(t, tb.RawSetInt(s, i, tc.val(i)))
				checkDims(tc.name, tb, uint32(1)<<ceilLog2(uint32(i)), 0)
				if OptimizeEnabled && tb.arrKind != tc.kind {
					t.Fatalf("%s: arrKind=%d, want %d", tc.name, tb.arrKind, tc.kind)
				}
			}
		}
		// Generic array with nil holes at cap boundary must fall back to computesizes().
		gh, _ := s.NewTable(0, 0)
		for i := int64(1); i <= 4; i++ {
			sub, _ := s.NewTable(0, 0)
			MustNoErr(t, gh.RawSetInt(s, i, TableValue(sub)))
		}
		for i := int64(1); i <= 3; i++ {
			MustNoErr(t, gh.RawSetInt(s, i, NilValue()))
		}
		sub5, _ := s.NewTable(0, 0)
		MustNoErr(t, gh.RawSetInt(s, 5, TableValue(sub5)))
		checkDims("generic nil-hole shrink", gh, 0, 2)

		// Sparse shrink: 1..100 -> delete 5..95 -> a[129]=1 => (4, 8).
		a, _ = s.NewTable(0, 0)
		for i := int64(1); i <= 100; i++ {
			MustNoErr(t, a.RawSetInt(s, i, IntValue(i)))
		}
		for i := int64(5); i <= 95; i++ {
			MustNoErr(t, a.RawSetInt(s, i, NilValue()))
		}
		MustNoErr(t, a.RawSetInt(s, 129, IntValue(1)))
		checkDims("sparse shrink", a, 4, 8)

		// Non-power-of-two preallocation grows 100 -> 128; variadic OP_SETLIST sizes to exact 5.
		pre, _ := s.NewTable(100, 0)
		checkDims("NewTable(100,0)", pre, 100, 0)
		for i := int64(1); i <= 101; i++ {
			MustNoErr(t, pre.RawSetInt(s, i, IntValue(i)))
		}
		checkDims("100->128", pre, 128, 0)

		res := runTableTestLua(t, s, "setlist_cap", `local src = {1,2,3,4,5}; return {table.unpack(src, 1, 5)}`)
		checkDims("variadic SETLIST", s.asTable(res[0]), 5, 0)

		// Deleted-entry +25% hash slack: 256 keys, delete 1, collide -> 512.
		dh, _ := s.NewTable(0, 0)
		for i := int64(0); i < 256; i++ {
			MustNoErr(t, dh.RawSetInt(s, -i-1, IntValue(i)))
		}
		MustNoErr(t, dh.RawSetInt(s, -256, NilValue()))
		MustNoErr(t, dh.RawSetInt(s, -1-255*10, IntValue(999)))
		checkDims("deleted +25% slack", dh, 0, 512)

		// Releasing tableHash when newHashCap==0 preserves monotonic dictGen (State & Template.Clone)
		// so stale icEnvSlot entries never collide on a smaller replacement nodes buffer.
		mv, _ := s.NewTable(0, 0)
		k1, _ := s.Intern("env_k1")
		k2, _ := s.Intern("env_k2")
		kOther, _ := s.Intern("env_other")
		MustNoErr(t, mv.RawSetInt(s, -1, IntValue(1)))
		MustNoErr(t, mv.RawSetStr(s, k1, IntValue(11)))
		MustNoErr(t, mv.RawSetStr(s, k2, IntValue(22)))
		gen0 := arena.AsSmall[tableHash](s.arena, mv.storageRef).dictGen
		envFn, err := s.LoadChunk([]byte(`return env_k1, env_k2`), "=ic_env_reuse")
		if err != nil {
			t.Fatal(err)
		}
		s.asUpvalue(s.asClosure(envFn).upvalsSlice(s.arena)[0]).set(s, TableValue(mv))
		for range 2 {
			if out, err := s.Call(envFn); err != nil || len(out) != 2 || out[0] != IntValue(11) || out[1] != IntValue(22) {
				t.Fatalf("warm icEnvSlot failed: out=%v err=%v", out, err)
			}
		}
		MustNoErr(t, mv.RawSetInt(s, -1, NilValue()))
		MustNoErr(t, mv.RawSetStr(s, k1, NilValue()))
		MustNoErr(t, mv.RawSetStr(s, k2, NilValue()))
		for i := int64(1); i <= 5; i++ {
			MustNoErr(t, mv.RawSetInt(s, i, IntValue(i*10)))
		}
		checkDims("release tableHash", mv, 8, 0)
		if mv.hasHash() || mv.storageRef != arena.NullRef {
			t.Fatalf("tableHash not released: hasHash=%v ref=%v", mv.hasHash(), mv.storageRef)
		}
		MustNoErr(t, mv.RawSetStr(s, kOther, IntValue(99)))
		checkDims("recreated 1-slot hash", mv, 8, 1)
		if gen1 := arena.AsSmall[tableHash](s.arena, mv.storageRef).dictGen; gen1 <= gen0 {
			t.Fatalf("dictGen regressed after release/recreate: %d -> %d", gen0, gen1)
		}
		if out, err := s.Call(envFn); err != nil || len(out) != 2 || !out[0].IsNil() || !out[1].IsNil() {
			t.Fatalf("stale icEnvSlot hit: out=%v err=%v", out, err)
		}

		tmpl, err := BuildTemplate(0, 0, nil, func(b *State) error {
			tb, err := b.NewTable(0, 0)
			if err != nil {
				return err
			}
			tk, _ := b.Intern("tkey")
			MustNoErr(t, tb.RawSetInt(b, -1, IntValue(1)))
			MustNoErr(t, tb.RawSetStr(b, tk, IntValue(7)))
			MustNoErr(t, b.GlobalEnv().RawSetStr(b, tk, TableValue(tb)))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		cloned, err := tmpl.Clone(true, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cloned.Close()
		tkc, _ := cloned.Intern("tkey")
		ctb := cloned.asTable(cloned.GlobalEnv().RawGetStr(cloned, tkc))
		cGen0 := arena.AsSmall[tableHash](cloned.arena, ctb.storageRef).dictGen
		MustNoErr(t, ctb.RawSetInt(cloned, -1, NilValue()))
		MustNoErr(t, ctb.RawSetStr(cloned, tkc, NilValue()))
		for i := int64(1); i <= 3; i++ {
			MustNoErr(t, ctb.RawSetInt(cloned, i, IntValue(i)))
		}
		if ctb.hasHash() {
			t.Fatal("cloned tableHash not released")
		}
		MustNoErr(t, ctb.RawSetStr(cloned, tkc, IntValue(8)))
		if cGen1 := arena.AsSmall[tableHash](cloned.arena, ctb.storageRef).dictGen; cGen1 <= cGen0 {
			t.Fatalf("cloned Template dictGen regressed: %d -> %d", cGen0, cGen1)
		}
	})

	t.Run("newtable_exact_fit_and_rehash_oom", func(t *testing.T) {
		s, err := NewStateWithLibs(0, true, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.CollectFull()

		const nseq, nrec = 64, 100
		sizes := []int{int(unsafe.Sizeof(Table{})), nseq * 16, hashSizeFor(nrec) * int(unsafe.Sizeof(hashNode{})), int(unsafe.Sizeof(tableHash{}))}
		allocLive, allocMeta, _, _, ok := s.arena.ReplaceCost(sizes, nil)
		if !ok {
			t.Fatal("ReplaceCost failed")
		}
		base, need := s.MemoryUsage(), allocLive+allocMeta
		s.SetMemoryLimit(base + need - 1)
		if tbl, err := s.NewTable(nseq, nrec); err == nil || tbl != nil || s.MemoryStats().Used() != base || s.MemoryStats().Reserved != 0 {
			t.Fatalf("1B-short NewTable mismatch: tbl=%v err=%v stats=%+v", tbl, err, s.MemoryStats())
		}
		s.SetMemoryLimit(base + need)
		tbl, err := s.NewTable(nseq, nrec)
		if err != nil {
			t.Fatalf("exact-fit NewTable failed: %v", err)
		}
		mark := s.PinTempMark()
		if err := s.PinTemp(TableValue(tbl)); err != nil {
			t.Fatalf("PinTemp: %v", err)
		}
		defer s.UnpinTemp(mark)
		if st := s.MemoryStats(); st.Used() != base+need || st.Reserved != 0 {
			t.Fatalf("exact-fit stats mismatch: %+v", st)
		}
		for i := int64(1); i <= nseq; i++ {
			if err := tbl.RawSetInt(s, i, IntValue(i*10)); err != nil {
				t.Fatalf("in-place seq write failed: %v", err)
			}
		}
		for i := int64(1); i <= nrec; i++ {
			if err := tbl.RawSetInt(s, -i, IntValue(i)); err != nil {
				t.Fatalf("in-place hash write failed: %v", err)
			}
		}
		if err := s.consumeMemErr(); err != nil || s.MemoryUsage() != base+need {
			t.Fatalf("in-place writes failed or allocated: err=%v used=%d/%d", err, s.MemoryUsage(), base+need)
		}
		s.SetMemoryLimit(0)

		// Hash grow (4 -> 8) and shrink-to-hash (array 8 -> hash 4) OOM rollback.
		ht, _ := s.NewTable(0, 0)
		htPin, err := s.Ref(TableValue(ht))
		if err != nil {
			t.Fatal(err)
		}
		defer s.Unref(htPin)
		for i := int64(-4); i < 0; i++ {
			MustNoErr(t, ht.RawSetInt(s, i, IntValue(-i)))
		}
		h := arena.AsSmall[tableHash](s.arena, ht.storageRef)
		oldNodes := h.nodesRef
		s.CollectFull()
		gBase := s.MemoryUsage()
		al, am, fl, fm, _ := s.arena.ReplaceCost([]int{8 * int(unsafe.Sizeof(hashNode{}))}, []arena.ObjRef{oldNodes})
		s.SetMemoryLimit(gBase + (al + am) - (fl + fm) - 1)
		if err := ht.RawSetInt(s, -5, IntValue(5)); err == nil || h.nodesRef != oldNodes || s.MemoryUsage() != gBase || ht.RawGetInt(s, -4) != IntValue(4) {
			t.Fatalf("hash grow OOM rollback failed: err=%v nodes=%v/%v used=%d/%d", err, h.nodesRef, oldNodes, s.MemoryUsage(), gBase)
		}
		s.SetMemoryLimit(0)

		stbl, _ := s.NewTable(0, 0)
		stPin, err := s.Ref(TableValue(stbl))
		if err != nil {
			t.Fatal(err)
		}
		defer s.Unref(stPin)
		for i := int64(1); i <= 8; i++ {
			MustNoErr(t, stbl.RawSetInt(s, i, IntValue(i)))
		}
		for i := int64(1); i <= 6; i++ {
			MustNoErr(t, stbl.RawSetInt(s, i, NilValue()))
		}
		oldArr := stbl.arrRef
		s.CollectFull()
		sBase := s.MemoryUsage()
		s.SetMemoryLimit(sBase + 1)
		if err := stbl.RawSetInt(s, 100, IntValue(100)); err == nil || stbl.arrRef != oldArr || stbl.hasHash() || s.MemoryUsage() != sBase || stbl.RawGetInt(s, 7) != IntValue(7) {
			t.Fatalf("shrink-to-hash OOM rollback failed: err=%v arr=%v/%v hasHash=%v used=%d/%d", err, stbl.arrRef, oldArr, stbl.hasHash(), s.MemoryUsage(), sBase)
		}
	})

	t.Run("dead_key_inplace_bits", func(t *testing.T) {
		for _, gen := range []bool{false, true} {
			s := NewTestState()
			if gen {
				if _, err := s.SetGCMode(GCGenerational); err != nil {
					t.Fatal(err)
				}
			}
			tbl, _ := s.NewTable(0, 0)
			k1, _ := s.NewTable(0, 0)
			k2, _ := s.Intern(strings.Repeat("deadkey_", 16))
			k3, _ := s.NewTable(0, 0)
			k1Val, k2Val, k3Val := TableValue(k1), StringValue(k2), TableValue(k3)
			pins, err := s.RefAll(TableValue(tbl), k1Val, k2Val, k3Val)
			if err != nil {
				t.Fatalf("gen=%v: RefAll: %v", gen, err)
			}
			tblPin, k1Pin, k2Pin, k3Pin := pins[0], pins[1], pins[2], pins[3]
			MustNoErr(t, tbl.RawSet(s, k1Val, IntValue(1)))
			MustNoErr(t, tbl.RawSet(s, k2Val, IntValue(2)))
			MustNoErr(t, tbl.RawSet(s, k3Val, IntValue(3)))
			MustNoErr(t, tbl.RawSet(s, k1Val, NilValue()))
			MustNoErr(t, tbl.RawSet(s, k2Val, NilValue()))
			s.CollectFull()

			nodes := arena.AsSmall[tableHash](s.arena, tbl.storageRef).nodesSlice(s.arena)
			dead := 0
			for i := range nodes {
				if nodes[i].key.tag == tagDeadKey {
					dead++
					if nodes[i].key.bits != k1Val.bits && nodes[i].key.bits != k2Val.bits {
						t.Fatalf("gen=%v: dead key lost ObjRef bits: %x", gen, nodes[i].key.bits)
					}
				}
			}
			if dead != 2 || !tbl.RawGet(s, k1Val).IsNil() || !tbl.RawGet(s, k2Val).IsNil() {
				t.Fatalf("gen=%v: unexpected dead key state: dead=%d", gen, dead)
			}
			if _, _, err := tbl.Next(s, k1Val); err != nil {
				t.Fatalf("gen=%v: Next(k1) after clearkey: %v", gen, err)
			}
			if _, _, err := tbl.Next(s, k2Val); err != nil {
				t.Fatalf("gen=%v: Next(k2) after clearkey: %v", gen, err)
			}
			s.Unref(k1Pin)
			s.Unref(k2Pin)
			s.CollectFull()
			if s.IsLive(k1Val) || s.IsLive(k2Val) {
				t.Fatalf("gen=%v: deleted dead keys leaked: k1=%v k2=%v", gen, s.IsLive(k1Val), s.IsLive(k2Val))
			}
			s.Unref(k3Pin)
			s.Unref(tblPin)
			s.Close()
		}
	})

	for _, tc := range []struct {
		name     string
		limit    int64
		gcRounds int
		src      string
	}{
		{"active_window_W32", 2 << 20, 1, `
			local t, W, n = {}, 32, 0
			for i = 1, 400000 do t[i] = i; if i > W then t[i - W] = nil end end
			for k, v in pairs(t) do assert(k > 400000 - W and k <= 400000 and v == k); n = n + 1 end
			assert(n == W)
		`},
		{"sparse_doubling_21_keys", 1 << 20, 1, `
			for _, withOne in ipairs({false, true}) do
				local t, k, n, seen = {}, 16, 0, 0
				if withOne then t[1] = 1 end
				while k < (1 << 24) do t[k] = k; n = n + 1; k = k * 2 - 1 end
				for key, val in pairs(t) do assert(val == key); seen = seen + 1 end
				assert(seen >= n)
			end
		`},
		{"hash_shrink_after_peak_delete", 0, 12, `
			local t, cnt = {}, 0
			for i = 1, 65536 do t["k" .. i] = i end
			for i = 1, 65535 do t["k" .. i] = nil end
			t[0], t[65535 * 100000] = 1, 2
			t[0], t[65535 * 100000] = nil, nil
			for _ in pairs(t) do cnt = cnt + 1 end
			assert(t["k65536"] == 65536 and cnt == 1)
			_G._kept_hash = t
		`},
		{"table_create_out_of_range_reclaims", 0, 1, `
			local t = table.create(100000)
			t[100001] = "only"
			assert(t[100001] == "only")
			_G._kept_create = t
		`},
		{"weak_table_hash_shrink", 0, 1, `
			local w = setmetatable({}, { __mode = "k" })
			do
				local pin = {}
				for i = 1, 65536 do local k = {}; pin[i] = k; w[k] = i end
			end
			collectgarbage("collect")
			w[0], w[65535 * 100000] = 1, 2
			w[0], w[65535 * 100000] = nil, nil
			collectgarbage("collect")
			assert(next(w) == nil)
			_G._kept_weak = w
		`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewTestState()
			defer s.Close()
			if tc.limit > 0 {
				s.SetMemoryLimit(tc.limit)
			}
			s.CollectFull()
			baseline := s.MemoryUsage()
			runTableTestLua(t, s, tc.name, tc.src)
			for range tc.gcRounds {
				s.CollectFull()
			}
			if delta := s.MemoryUsage() - baseline; delta > 64*1024 {
				t.Fatalf("%s retained %d bytes (expected <= 64 KiB)", tc.name, delta)
			}
		})
	}

	t.Run("shape_plus_array_and_demote", func(t *testing.T) {
		s := NewTestState()
		defer s.Close()
		runTableTestLua(t, s, "shape_plus_array", `
			local t = { x = 10, y = 20 }
			for i = 1, 100 do t[i] = i end
			assert(t.x == 10 and t.y == 20 and #t == 100)
			for i = 1, 99 do t[i] = nil end
			t[1000] = 1000
			local seen = {}
			for k, v in pairs(t) do seen[k] = v end
			assert(seen.x == 10 and seen.y == 20 and seen[100] == 100 and seen[1000] == 1000)
		`)
	})

	t.Run("typed_array_tail_pop_zero_oom_and_pairs_safe", func(t *testing.T) {
		for _, tc := range []struct{ name, val string }{
			{"int", "i"}, {"float", "i + 0.5"}, {"bool", "(i % 2 == 0)"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := NewTestState()
				defer s.Close()
				s.CollectFull()
				headroom := int64(48 * 1024)
				if !OptimizeEnabled {
					headroom = 128 * 1024
				}
				s.SetMemoryLimit(s.MemoryUsage() + headroom)
				runTableTestLua(t, s, "tail_pop_"+tc.name, fmt.Sprintf(`
					local t = {}
					for i = 1, 3500 do t[i] = %s end
					t[#t] = nil
					table.remove(t)
					table.remove(t, 1)
					assert(#t == 3497)
					local visited = 0
					for k in pairs(t) do
						visited = visited + 1
						if k == 3497 then t[k] = nil end
					end
					assert(visited == 3497 and #t == 3496)
				`, tc.val))
			})
		}
	})
}

func benchTableLua(b *testing.B, name, src string) {
	b.Helper()
	s := NewTestState()
	defer s.Close()
	cl, err := s.LoadChunk([]byte(src), "="+name)
	if err != nil {
		b.Fatal(err)
	}
	ref, err := s.Ref(cl)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Unref(ref)
	b.ResetTimer()
	for b.Loop() {
		if _, err := s.Call(cl); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTableDenseAppendInt(b *testing.B) {
	benchTableLua(b, "dense_int", `local t = {}; for i = 1, 10000 do t[i] = i end; return #t`)
}

func BenchmarkTableDenseAppendGeneric(b *testing.B) {
	benchTableLua(b, "dense_gen", `local t, v = {}, "x"; for i = 1, 10000 do t[i] = v end; return #t`)
}

func BenchmarkTableSlidingWindow(b *testing.B) {
	benchTableLua(b, "sliding_bench", `local t = {}; for i = 1, 50000 do t[i] = i; t[i] = nil end`)
}
