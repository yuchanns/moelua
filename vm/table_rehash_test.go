package vm_test

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/vm"
)

func runTableTestLua(t *testing.T, s *vm.State, name, src string) []vm.Value {
	t.Helper()
	p, err := compiler.Compile("="+name, src)
	if err != nil {
		t.Fatalf("%s compile: %v", name, err)
	}
	cl, err := s.Load(p)
	if err != nil {
		t.Fatalf("%s load: %v", name, err)
	}
	res, err := s.Call(vm.ClosureValue(cl))
	if err != nil {
		t.Fatalf("%s call failed: %v", name, err)
	}
	return res
}

// TestTableSlidingWindow3M verifies that monotonic integer-key insert-then-delete
// churn (the exact production bcn 64 MiB sandbox OOM pattern) stays within a tiny
// constant KB-level memory bound across 3,000,000 iterations for every value kind
// (int, float, bool, string, table, thread), in both interpreter and JIT modes.
func TestTableSlidingWindow3M(t *testing.T) {
	modes := []struct {
		name string
		jit  bool
	}{
		{"interp", false},
	}
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
		modes = append(modes, struct {
			name string
			jit  bool
		}{"jit", true})
	}

	const memLimit = 2 * 1024 * 1024 // 2 MiB hard sandbox cap

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			cases := []struct {
				name string
				init string
				val  string
			}{
				{"int", "", "i"},
				{"float", "", "1.5"},
				{"bool", "", "true"},
				{"string", `local v = "payload"`, "v"},
				{"table", `local v = { a = 1 }`, "v"},
				{"thread", `local v = coroutine.create(function() end)`, "v"},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					s, err := vm.NewState()
					if err != nil {
						t.Fatal(err)
					}
					defer s.Close()
					if mode.jit {
						s.SetJITEnabled(true)
					}
					s.SetMemoryLimit(memLimit)

					baseline := s.MemoryUsage()
					src := fmt.Sprintf(`
						local t = {}
						%s
						for i = 1, 3000000 do
							t[i] = %s
							t[i] = nil
						end
						assert(next(t) == nil, "table should be empty after sliding window")
						return #t
					`, tc.init, tc.val)
					res := runTableTestLua(t, s, "sliding_3m_"+mode.name+"_"+tc.name, src)
					if len(res) != 1 || !res[0].IsInt() || res[0].Int() != 0 {
						t.Fatalf("unexpected #t result: %v", res)
					}
					s.CollectFull()
					delta := s.MemoryUsage() - baseline
					if delta > 32*1024 {
						t.Fatalf("memory grew excessively after 3M sliding window: delta=%d bytes (baseline=%d now=%d)",
							delta, baseline, s.MemoryUsage())
					}
				})
			}
		})
	}
}

// TestTableRehashOccupancyAndShrinking verifies Lua ltable.c computesizes (> 50%
// occupancy), sparse array shrinking + hash migration, reverse-order hash->array
// promotion, active sliding window bounds, 21-key adversarial doubling bounds,
// hash shrinking after peak deletion, pairs() delete-during-iteration safety,
// table.create preallocation, and atomic OOM rollback.
func TestTableRehashOccupancyAndShrinking(t *testing.T) {
	t.Run("active_window_W32", func(t *testing.T) {
		s, err := vm.NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.SetMemoryLimit(2 * 1024 * 1024)
		baseline := s.MemoryUsage()
		runTableTestLua(t, s, "active_window", `
			local t = {}
			local W = 32
			for i = 1, 400000 do
				t[i] = i
				if i > W then
					t[i - W] = nil
				end
			end
			local count = 0
			for k, v in pairs(t) do
				assert(k > 400000 - W and k <= 400000 and v == k)
				count = count + 1
			end
			assert(count == W, "expected " .. W .. " live keys, got " .. count)
		`)
		s.CollectFull()
		if delta := s.MemoryUsage() - baseline; delta > 64*1024 {
			t.Fatalf("active window W=32 retained too much memory: delta=%d bytes", delta)
		}
	})

	t.Run("sparse_doubling_21_keys_no_256mb_blowup", func(t *testing.T) {
		for _, withOne := range []bool{false, true} {
			s, err := vm.NewState()
			if err != nil {
				t.Fatal(err)
			}
			s.SetMemoryLimit(1 * 1024 * 1024)
			baseline := s.MemoryUsage()
			prefix := ""
			if withOne {
				prefix = "t[1] = 1\n"
			}
			runTableTestLua(t, s, "sparse_doubling", `
				local t = {}
				`+prefix+`
				local k = 16
				local n = 0
				while k < (1 << 24) do
					t[k] = k
					n = n + 1
					k = k * 2 - 1
				end
				local seen = 0
				for key, val in pairs(t) do
					assert(val == key)
					seen = seen + 1
				end
				assert(seen >= n)
			`)
			s.CollectFull()
			delta := s.MemoryUsage() - baseline
			s.Close()
			if delta > 64*1024 {
				t.Fatalf("withOne=%v: 21 sparse keys retained %d bytes (expected < 64 KiB)", withOne, delta)
			}
		}
	})

	t.Run("dense_to_sparse_shrink_and_hash_migration", func(t *testing.T) {
		s, err := vm.NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.CollectFull()
		baseline := s.MemoryUsage()

		runTableTestLua(t, s, "dense_to_sparse", `
			local t = {}
			for i = 1, 20000 do t[i] = i end
			for i = 1, 19995 do t[i] = nil end
			-- Trigger rehash beyond current arrCap (32768)
			t[40000] = 40000
			for i = 19996, 20000 do
				assert(t[i] == i, "surviving key lost: " .. i)
			end
			assert(t[40000] == 40000)
			local cnt = 0
			for _ in pairs(t) do cnt = cnt + 1 end
			assert(cnt == 6, "expected 6 surviving keys, got " .. cnt)
			_G._kept_sparse = t
		`)
		s.CollectFull()
		delta := s.MemoryUsage() - baseline
		if delta > 64*1024 {
			t.Fatalf("dense-to-sparse shrink retained %d bytes (expected < 64 KiB)", delta)
		}
	})

	t.Run("reverse_fill_promotes_hash_to_array", func(t *testing.T) {
		s, err := vm.NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.CollectFull()
		baseline := s.MemoryUsage()

		runTableTestLua(t, s, "reverse_fill", `
			local t = {}
			for i = 25000, 1, -1 do
				t[i] = i * 2
			end
			assert(#t == 25000, "expected #t==25000, got " .. #t)
			for i = 1, 25000 do
				assert(t[i] == i * 2)
			end
			_G._kept_rev = t
		`)
		s.CollectFull()
		delta := s.MemoryUsage() - baseline
		// In hash (40B/node at 65536 slots), 25k ints would take ~2.6 MiB.
		// Promoted into array (32768 * 16B = 512 KiB), delta must stay well under 900 KiB.
		if delta > 900*1024 {
			t.Fatalf("reverse-filled table did not promote to compact array: delta=%d bytes", delta)
		}
	})

	t.Run("hash_shrink_after_peak_delete", func(t *testing.T) {
		s, err := vm.NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.CollectFull()
		baseline := s.MemoryUsage()

		runTableTestLua(t, s, "hash_shrink", `
			local t = {}
			for i = 1, 50000 do t["k" .. i] = i end
			for i = 1, 49999 do t["k" .. i] = nil end
			-- Trigger rehash by inserting enough keys to cross load factor or churn
			for i = 1, 60000 do
				local k = "c" .. i
				t[k] = i
				t[k] = nil
			end
			assert(t["k50000"] == 50000)
			local cnt = 0
			for _ in pairs(t) do cnt = cnt + 1 end
			assert(cnt == 1, "expected 1 surviving key, got " .. cnt)
			_G._kept_hash = t
		`)
		for range 12 {
			s.CollectFull()
		}
		delta := s.MemoryUsage() - baseline
		if delta > 64*1024 {
			t.Fatalf("hash did not shrink after peak delete: delta=%d bytes", delta)
		}
	})

	t.Run("shape_plus_array_and_demote", func(t *testing.T) {
		s, err := vm.NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		runTableTestLua(t, s, "shape_plus_array", `
			local t = { x = 10, y = 20 }
			for i = 1, 100 do t[i] = i end
			assert(t.x == 10 and t.y == 20 and #t == 100)
			for i = 1, 99 do t[i] = nil end
			t[1000] = 1000
			assert(t.x == 10 and t.y == 20 and t[100] == 100 and t[1000] == 1000)
			local seen = {}
			for k, v in pairs(t) do seen[k] = v end
			assert(seen.x == 10 and seen.y == 20 and seen[100] == 100 and seen[1000] == 1000)
		`)
	})

	t.Run("pairs_delete_during_iteration_all_kinds", func(t *testing.T) {
		s, err := vm.NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		runTableTestLua(t, s, "pairs_delete", `
			local function testDelete(t, expected)
				local visited = 0
				for k, v in pairs(t) do
					assert(v ~= nil)
					visited = visited + 1
					t[k] = nil
				end
				assert(visited == expected, "expected " .. expected .. " visited, got " .. visited)
				assert(next(t) == nil, "table not empty after delete-all")
			end

			local ti = {}
			for i = 1, 200 do ti[i] = i end
			testDelete(ti, 200)

			local tf = {}
			for i = 1, 200 do tf[i] = i + 0.5 end
			testDelete(tf, 200)

			local tb = {}
			for i = 1, 200 do tb[i] = (i % 2 == 0) end
			testDelete(tb, 200)

			local tg = {}
			for i = 1, 200 do tg[i] = { i } end
			testDelete(tg, 200)

			local tm = { a = 1, b = 2, c = 3 }
			for i = 1, 50 do tm[i] = i end
			for i = 1000, 1049 do tm[i] = i end
			testDelete(tm, 103)
		`)
	})

	t.Run("table_create_out_of_range_reclaims_hint", func(t *testing.T) {
		s, err := vm.NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.CollectFull()
		baseline := s.MemoryUsage()

		runTableTestLua(t, s, "table_create_reclaim", `
			local t = table.create(100000)
			t[100001] = "only"
			assert(t[100001] == "only")
			_G._kept_create = t
		`)
		s.CollectFull()
		delta := s.MemoryUsage() - baseline
		if delta > 64*1024 {
			t.Fatalf("unused table.create preallocation not reclaimed on out-of-range rehash: delta=%d bytes", delta)
		}
	})

	t.Run("oom_during_rehash_leaves_table_intact", func(t *testing.T) {
		s, err := vm.NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.CollectFull()
		s.SetMemoryLimit(s.MemoryUsage() + 96*1024)

		runTableTestLua(t, s, "oom_atomic", `
			local t = {}
			local marker = { 42 }
			local last = 0
			local ok, err = pcall(function()
				for i = 1, 200000 do
					t[i] = marker
					last = i
				end
			end)
			if ok then
				error("expected OOM")
			end
			if err ~= "not enough memory" then
				error("unexpected error")
			end
			if last <= 0 then
				error("expected last > 0")
			end
			for i = 1, last do
				if t[i] ~= marker then
					error("corrupted entry")
				end
			end
			-- Freeing all entries then shrinking must succeed without OOM
			for i = 1, last do t[i] = nil end
			t[last + 100000] = "ok"
			if t[last + 100000] ~= "ok" then
				error("missing post-shrink entry")
			end
		`)
	})

	t.Run("border_consistency_after_rehash", func(t *testing.T) {
		s, err := vm.NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		runTableTestLua(t, s, "border_rehash", `
			local t = {}
			for i = 1, 50 do t[i] = i end
			for i = 10, 50 do t[i] = nil end
			assert(#t == 9, "expected 9, got " .. #t)
			-- Trigger shrink/rehash with sparse key
			t[500] = 500
			assert(#t == 9, "expected 9 after rehash, got " .. #t)
			for i = 10, 20 do t[i] = i end
			assert(#t == 20, "expected 20 after refill, got " .. #t)
		`)
	})

	t.Run("lua55_arrayXhash_one_third_occupancy", func(t *testing.T) {
		s, err := vm.NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		runTableTestLua(t, s, "arrayXhash", `
			-- Lua 5.5.1 arrayXhash(twotoi, a): twotoi <= a * 3 (>= 1/3 occupancy).
			-- {[2]=1, [4]=1}: 2 elements in 1..4 satisfies 4 <= 2*3 = 6 -> stays in array.
			local t = {}
			t[2] = 10
			t[4] = 20
			assert(t[2] == 10 and t[4] == 20 and t[1] == nil and t[3] == nil)
			-- Trigger rehash with a 3rd key so computesizes runs over {2, 4, 8}.
			t[8] = 30
			assert(t[2] == 10 and t[4] == 20 and t[8] == 30)
			-- Verify pairs sees all 3 keys cleanly.
			local seen = {}
			for k, v in pairs(t) do seen[k] = v end
			assert(seen[2] == 10 and seen[4] == 20 and seen[8] == 30)
		`)
	})

	t.Run("typed_array_tail_pop_zero_oom_and_pairs_safe", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			val  string
		}{
			{"int", "i"},
			{"float", "i + 0.5"},
			{"bool", "(i % 2 == 0)"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, err := vm.NewState()
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				s.CollectFull()
				// Tight limit: specialized array fits, promoting to 2x-16x arrGeneric would OOM.
				headroom := int64(48 * 1024)
				if !vm.OptimizeEnabled {
					headroom = 128 * 1024
				}
				s.SetMemoryLimit(s.MemoryUsage() + headroom)
				runTableTestLua(t, s, "tail_pop_"+tc.name, fmt.Sprintf(`
					local t = {}
					for i = 1, 3500 do t[i] = %s end
					-- Popping from tail and table.remove(t, 1) must succeed with 0 allocation / 0 OOM.
					t[#t] = nil
					assert(#t == 3499)
					table.remove(t)
					assert(#t == 3498)
					table.remove(t, 1)
					assert(#t == 3497)
					-- Deleting only the tail key during pairs() must keep next(t, tail) valid.
					local visited = 0
					for k, v in pairs(t) do
						visited = visited + 1
						if k == 3497 then t[k] = nil end
					end
					assert(visited == 3497 and #t == 3496)
				`, tc.val))
			})
		}
	})

	t.Run("hash_border_maxinteger_binary_search", func(t *testing.T) {
		s, err := vm.NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		runTableTestLua(t, s, "hash_border_maxint", `
			-- Power-of-2 chain up to math.maxinteger must finish in O(log N) steps, not linear scan.
			local t = {}
			local k = 1
			while k <= math.maxinteger // 2 do
				t[k] = 1
				k = k * 2
			end
			t[k] = 1
			t[math.maxinteger] = 1
			local n = #t
			-- Border invariant: t[n] ~= nil and (n == math.maxinteger or t[n+1] == nil)
			assert(n >= 1 and t[n] ~= nil and (n == math.maxinteger or t[n + 1] == nil), "invalid border: " .. tostring(n))
		`)
	})

	t.Run("weak_table_hash_shrink", func(t *testing.T) {
		s, err := vm.NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.CollectFull()
		baseline := s.MemoryUsage()

		runTableTestLua(t, s, "weak_shrink", `
			local w = setmetatable({}, { __mode = "k" })
			do
				local pin = {}
				for i = 1, 40000 do
					local k = {}
					pin[i] = k
					w[k] = i
				end
			end
			collectgarbage("collect")
			-- Churn enough inserts to cross the old table's load factor and trigger shrink rehash.
			for i = 1, 60000 do
				local k = {}
				w[k] = i
				w[k] = nil
			end
			collectgarbage("collect")
			assert(next(w) == nil)
			_G._kept_weak = w
		`)
		s.CollectFull()
		delta := s.MemoryUsage() - baseline
		if delta > 64*1024 {
			t.Fatalf("weak table hash did not shrink after GC clear + rehash: delta=%d bytes", delta)
		}
	})
}

func BenchmarkTableDenseAppendInt(b *testing.B) {
	s, err := vm.NewState()
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	p, err := compiler.Compile("=dense_int", `
		local t = {}
		for i = 1, 10000 do t[i] = i end
		return #t
	`)
	if err != nil {
		b.Fatal(err)
	}
	cl, err := s.Load(p)
	if err != nil {
		b.Fatal(err)
	}
	clVal := vm.ClosureValue(cl)
	ref := s.Ref(clVal)
	defer s.Unref(ref)
	b.ResetTimer()
	for b.Loop() {
		if _, err := s.Call(clVal); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTableDenseAppendGeneric(b *testing.B) {
	s, err := vm.NewState()
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	p, err := compiler.Compile("=dense_gen", `
		local t = {}
		local v = "x"
		for i = 1, 10000 do t[i] = v end
		return #t
	`)
	if err != nil {
		b.Fatal(err)
	}
	cl, err := s.Load(p)
	if err != nil {
		b.Fatal(err)
	}
	clVal := vm.ClosureValue(cl)
	ref := s.Ref(clVal)
	defer s.Unref(ref)
	b.ResetTimer()
	for b.Loop() {
		if _, err := s.Call(clVal); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTableSlidingWindow(b *testing.B) {
	s, err := vm.NewState()
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	p, err := compiler.Compile("=sliding_bench", `
		local t = {}
		for i = 1, 50000 do
			t[i] = i
			t[i] = nil
		end
	`)
	if err != nil {
		b.Fatal(err)
	}
	cl, err := s.Load(p)
	if err != nil {
		b.Fatal(err)
	}
	clVal := vm.ClosureValue(cl)
	ref := s.Ref(clVal)
	defer s.Unref(ref)
	b.ResetTimer()
	for b.Loop() {
		if _, err := s.Call(clVal); err != nil {
			b.Fatal(err)
		}
	}
}
