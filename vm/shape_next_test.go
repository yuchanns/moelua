package vm

import (
	"fmt"
	"testing"

	"github.com/yuchanns/moelua/internal/arena"
)

func TestTableNextShapeOrderDeletionAndMixedPhases(t *testing.T) {
	s := NewTestState()
	defer s.Close()

	// Build tables across small (<=8) and indexed (>8 up to maxShapeProps=64) shapes,
	// verify exact insertion order, mid-iteration deletions, mixed array+shape+hash,
	// and invalid key error parity with Lua 5.5.1.
	for _, nProps := range []int{1, 4, 8, 9, 24, 64} {
		tbl, err := s.NewTable(2, nProps)
		if err != nil {
			t.Fatal(err)
		}
		MustNoErr(t, tbl.RawSetInt(s, 1, IntValue(101)))
		MustNoErr(t, tbl.RawSetInt(s, 2, IntValue(202)))

		wantKeys := make([]string, nProps)
		wantVals := make(map[string]int64, nProps)
		for i := range nProps {
			k := fmt.Sprintf("k%02d", i)
			wantKeys[i] = k
			wantVals[k] = int64(i + 1000)
			str1, err := s.Intern(k)
			if err != nil {
				t.Fatal(err)
			}
			MustNoErr(t, tbl.RawSetStr(s, str1, IntValue(int64(i+1000))))
		}

		// 1. Full traversal via Next() must visit array keys 1..2 then all shape keys in slot order.
		var gotInt []int64
		var gotStr []string
		k := NilValue()
		for {
			nk, nv, err := tbl.Next(s, k)
			if err != nil {
				t.Fatalf("nProps=%d Next failed: %v", nProps, err)
			}
			if nk.IsNil() {
				break
			}
			if nk.IsInt() {
				gotInt = append(gotInt, nk.Int())
			} else if nk.IsString() {
				ks := s.StringData(s.AsString(nk))
				gotStr = append(gotStr, ks)
				wantVal, ok := wantVals[ks]
				if !ok || nv.Int() != wantVal {
					t.Fatalf("nProps=%d key %q value=%d want=%d", nProps, ks, nv.Int(), wantVal)
				}
			} else {
				t.Fatalf("nProps=%d unexpected key type: %v", nProps, nk)
			}
			k = nk
		}
		if len(gotInt) != 2 || gotInt[0] != 1 || gotInt[1] != 2 {
			t.Fatalf("nProps=%d array keys=%v want [1 2]", nProps, gotInt)
		}
		if len(gotStr) != nProps {
			t.Fatalf("nProps=%d visited %d string keys, want %d", nProps, len(gotStr), nProps)
		}
		for i, wk := range wantKeys {
			if OptimizeEnabled && gotStr[i] != wk {
				t.Fatalf("nProps=%d slot %d got %q want %q", nProps, i, gotStr[i], wk)
			}
		}

		// 2. Deleting the current key during traversal must succeed without skipping remaining keys.
		seen := make(map[string]bool, nProps)
		k = NilValue()
		for {
			nk, _, err := tbl.Next(s, k)
			if err != nil {
				t.Fatalf("nProps=%d Next during deletion failed: %v", nProps, err)
			}
			if nk.IsNil() {
				break
			}
			if nk.IsString() {
				ks := s.StringData(s.AsString(nk))
				if seen[ks] {
					t.Fatalf("nProps=%d duplicate key %q during deletion", nProps, ks)
				}
				seen[ks] = true
				MustNoErr(t, tbl.RawSetStr(s, s.AsString(nk), NilValue()))
			}
			k = nk
		}
		if len(seen) != nProps {
			t.Fatalf("nProps=%d deleted traversal visited %d keys, want %d", nProps, len(seen), nProps)
		}

		// 3. Invalid key must still raise "invalid key to 'next'".
		str2, err := s.Intern("definitely_absent")
		if err != nil {
			t.Fatal(err)
		}
		missing := StringValue(str2)
		if _, _, err := tbl.Next(s, missing); err == nil {
			t.Fatalf("nProps=%d expected error for absent key in Next()", nProps)
		}
	}
}

func TestTableNextShapeZeroAllocs(t *testing.T) {
	if !OptimizeEnabled {
		t.Skip("shape tables disabled under moeluafaithful build tag")
	}
	s := NewTestState()
	defer s.Close()

	tbl, err := s.NewTable(0, 32)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 32 {
		str3, err := s.Intern(fmt.Sprintf("prop_%02d", i))
		if err != nil {
			t.Fatal(err)
		}
		MustNoErr(t, tbl.RawSetStr(s, str3, IntValue(int64(i))))
	}
	// Warm lazy shape index (built on 2nd lookup when shape length > 8).
	for range 2 {
		k := NilValue()
		for {
			nk, _, err := tbl.Next(s, k)
			if err != nil {
				t.Fatal(err)
			}
			if nk.IsNil() {
				break
			}
			k = nk
		}
	}

	allocs := testing.AllocsPerRun(500, func() {
		k := NilValue()
		for {
			nk, _, err := tbl.Next(s, k)
			if err != nil {
				t.Fatal(err)
			}
			if nk.IsNil() {
				break
			}
			k = nk
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 Go heap allocs iterating 32-key Shape table via Next(), got %.2f", allocs)
	}
}

func TestShapeDeletionDemotionReclaimAndCloneIsolation(t *testing.T) {
	if !OptimizeEnabled {
		t.Skip("shape tables disabled under moeluafaithful build tag")
	}

	// 1. Sparse full-capacity deletion demotes to a compact dict on new-key write and reclaims
	// external slots in both interpreter/ASM and JIT modes.
	for _, useJIT := range []bool{false, true} {
		s := NewTestState()
		if useJIT {
			s.SetJITEnabled(true)
			if !s.JITEnabled() {
				s.Close()
				continue
			}
		}
		res := runTableTestLua(t, s, "shape_demote", `
			local big = {}
			for i = 1, 32 do big["k" .. i] = i end
			for i = 1, 28 do big["k" .. i] = nil end
			big.fresh = 999
			assert(big.fresh == 999 and big.k29 == 29 and big.k32 == 32 and big.k1 == nil)
			return big
		`)
		big := s.asTable(res[0])
		if big.shapeRef != arena.NullRef || !big.hasHash() || arena.AsSmall[tableHash](s.arena, big.storageRef).size() != 8 {
			s.Close()
			t.Fatalf("jit=%v expected big demoted to 8-slot dict after 28/32 deletions", useJIT)
		}
		s.Close()
	}

	// 2. Under-capacity table (slotsLen < slotsCap) reuses cached shape transition with 0B allocation
	// even with deleted slots; full-capacity demotion OOM preserves original Shape and live entries.
	s := NewTestState()
	defer s.Close()
	k0, k1, k2, k4 := mustInternTest(t, s, "d0"), mustInternTest(t, s, "d1"), mustInternTest(t, s, "d2"), mustInternTest(t, s, "d4")
	warm := mustTableTest(t, s, 0, 4)
	for i, k := range []*LuaString{k0, k1, k2} {
		MustNoErr(t, warm.RawSetStr(s, k, IntValue(int64(i+1))))
	}
	tbl := mustTableTest(t, s, 0, 4)
	MustNoErr(t, tbl.RawSetStr(s, k0, IntValue(1)))
	MustNoErr(t, tbl.RawSetStr(s, k1, IntValue(2)))
	MustNoErr(t, tbl.RawSetStr(s, k0, NilValue()))
	MustNoErr(t, s.SetGlobalMM("KEEP_WARM", TableValue(warm)))
	MustNoErr(t, s.SetGlobalMM("KEEP_DEMOTE_OOM", TableValue(tbl)))
	MustNoErr(t, s.SetGlobalMM("KEEP_DEMOTE_KEY", StringValue(k4)))
	s.CollectFull()
	usageBefore := s.MemoryUsage()
	s.SetMemoryLimit(usageBefore)
	if err := tbl.RawSetStr(s, k2, IntValue(3)); err != nil {
		s.SetMemoryLimit(0)
		t.Fatalf("under-capacity cached transition allocated unexpectedly: %v", err)
	}
	s.SetMemoryLimit(0)
	if tbl.hasHash() || s.MemoryUsage() != usageBefore || tbl.RawGetStr(s, k2).Int() != 3 {
		t.Fatalf("expected 0B shape write under capacity, hasHash=%v usage=%d want=%d", tbl.hasHash(), s.MemoryUsage(), usageBefore)
	}
	// Fill to capacity (slotsLen == slotsCap == 4) with 3 dead slots (1 live -> 2-node dict 112B < 128B growth);
	// 5th key triggers demotion OOM and must preserve original Shape and live entries.
	k3 := mustInternTest(t, s, "d3")
	MustNoErr(t, tbl.RawSetStr(s, k3, IntValue(4)))
	MustNoErr(t, tbl.RawSetStr(s, k1, NilValue()))
	MustNoErr(t, tbl.RawSetStr(s, k2, NilValue()))
	origShape := tbl.shapeRef
	MustNoErr(t, s.SetGlobalMM("KEEP_WARM", NilValue()))
	s.CollectFull()
	s.SetMemoryLimit(s.MemoryUsage() + 1)
	oomErr := tbl.RawSetStr(s, k4, IntValue(5))
	s.SetMemoryLimit(0)
	if oomErr == nil {
		t.Fatalf("expected OOM when demoting full 4-slot shape to dict under tight limit")
	}
	if tbl.shapeRef != origShape || tbl.hasHash() || !tbl.RawGetStr(s, k2).IsNil() ||
		tbl.RawGetStr(s, k3).Int() != 4 || !tbl.RawGetStr(s, k4).IsNil() {
		t.Fatalf("failed demotion mutated table: shape=%d want %d hasHash=%v", tbl.shapeRef, origShape, tbl.hasHash())
	}

	// 3. Template.Clone isolates metaCacheRef, transHead, and proxyHead across clones.
	tmpl, err := BuildTemplate(LibBase, 0, nil, seedShapeCloneTemplate)
	if err != nil {
		t.Fatal(err)
	}
	c1, err := tmpl.Clone(true, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := tmpl.Clone(true, 0, nil)
	if err != nil {
		c1.Close()
		t.Fatal(err)
	}
	defer c1.Close()
	defer c2.Close()
	runTableTestLua(t, c1, "shape_clone_c1", `MT.__index = { v = 99 }; OBJ.b = 2; assert(OBJ.v == 99 and OBJ.a == 1 and OBJ.b == 2); collectgarbage("collect")`)
	runTableTestLua(t, c2, "shape_clone_c2", `assert(OBJ.v == 42 and OBJ.a == 1 and OBJ.b == nil); OBJ.c = 3; collectgarbage("collect"); assert(OBJ.v == 42 and OBJ.c == 3)`)
}

func seedShapeCloneTemplate(b *State) error {
	cl, err := b.LoadChunk([]byte(`PROTO = { v = 42 }; MT = { __index = PROTO }; OBJ = setmetatable({ a = 1 }, MT)`), "=shape_clone_seed")
	if err != nil {
		return err
	}
	_, err = b.Call(cl)
	return err
}

func BenchmarkTableNextShape(b *testing.B) {
	for _, nProps := range []int{8, 32} {
		b.Run(fmt.Sprintf("props_%d", nProps), func(b *testing.B) {
			s := NewTestState()
			defer s.Close()

			tbl, err := s.NewTable(0, nProps)
			if err != nil {
				b.Fatal(err)
			}
			for i := range nProps {
				str4, err := s.Intern(fmt.Sprintf("field_%02d", i))
				if err != nil {
					b.Fatal(err)
				}
				MustNoErr(b, tbl.RawSetStr(s, str4, IntValue(int64(i))))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				k := NilValue()
				for {
					nk, _, err := tbl.Next(s, k)
					if err != nil {
						b.Fatal(err)
					}
					if nk.IsNil() {
						break
					}
					k = nk
				}
			}
		})
	}
}
