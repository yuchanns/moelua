//go:build (arm64 || amd64) && !moeluanojit && !moeluafloatnil && !moeluafaithful && !moeluaregcheck

package vm

import (
	"fmt"
	"testing"
	"unsafe"

	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/internal/arena"
)

// TestP0Tier2JITUpvalStackIdx32BitLoad verifies that Tier-2 JIT loop preheader loading of
// an open Upvalue uses a 32-bit sign-extending load (LDRSW / MOVSLQ) on Upvalue.stackIdx,
// ignoring non-zero garbage bytes in the trailing 4-byte struct padding (recycled Arena slot).
func TestP0Tier2JITUpvalStackIdx32BitLoad(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)
	s.SetJITEnabled(true)

	// Expose a Go helper that corrupts the trailing 4B padding after Upvalue.stackIdx on every
	// open upvalue on the current thread (simulating a recycled 48B Arena slot with non-zero bytes).
	poisonFn := s.NativeValue(&NativeFunc{
		Name: "poison_upval_pad",
		Fn: func(s *State, _ []Value) ([]Value, error) {
			th := s.cur()
			poisoned := 0
			for _, uvRef := range th.openUpvalsSlice(s.arena) {
				uv := arena.AsSmall[Upvalue](s.arena, uvRef)
				padPtr := (*uint32)(unsafe.Add(unsafe.Pointer(uv), unsafe.Offsetof(Upvalue{}.stackIdx)+4))
				*padPtr = 0xdeadbeef
				poisoned++
			}
			return []Value{IntValue(int64(poisoned))}, nil
		},
	})
	s.SetGlobal("poison_upval_pad", poisonFn)

	res := runLuaP0(t, s, "=tier2_upval_pad", `
		local arr = {}
		for i = 1, 64 do arr[i] = i end
		-- 'arr' is an OPEN upvalue while driver() runs sum() inside it!
		local function sum()
			local acc = 0
			for i = 1, 64 do
				acc = acc + arr[i]
			end
			return acc
		end
		assert(poison_upval_pad() >= 1)
		local total = 0
		for round = 1, 20 do
			total = sum()
		end
		return total
	`)
	if len(res) != 1 || res[0].intVal() != 2080 {
		t.Fatalf("Tier-2 open upvalue load failed: got %v, want 2080", res)
	}
}

// TestP0JITMemoryBudgetBoundedCacheAndDisableRelease verifies V1:
//   - JIT RX code bytes are accounted in State.MemoryUsage() and bounded by SetMemoryLimit,
//   - SetJITEnabled(false) immediately releases compiled RX regions and drops MemoryUsage(),
//   - Calling SetJITEnabled(false) mid-execution from a Go callback falls back safely,
//   - globalJITCache.byProto and per-State JIT funcs stay strictly bounded across >300 unique protos.
func TestP0JITMemoryBudgetBoundedCacheAndDisableRelease(t *testing.T) {
	t.Run("accounting_and_disable_release", func(t *testing.T) {
		clearSharedJITCodeCache()
		t.Cleanup(clearSharedJITCodeCache)

		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)
		s.SetJITEnabled(true)

		before := s.MemoryUsage()
		res := runLuaP0(t, s, "=jit_account", `
			local sum = 0
			for i = 1, 200 do sum = sum + i end
			return sum
		`)
		if len(res) != 1 || res[0].intVal() != 20100 {
			t.Fatalf("unexpected result: %v", res)
		}
		if s.jit.trackedBytes() <= 0 || s.jit.liveFuncs <= 0 {
			t.Fatalf("expected positive JIT trackedBytes/liveFuncs, got bytes=%d funcs=%d", s.jit.trackedBytes(), s.jit.liveFuncs)
		}
		withJIT := s.MemoryUsage()
		if withJIT <= before {
			t.Fatalf("expected MemoryUsage to increase with JIT code: before=%d withJIT=%d", before, withJIT)
		}

		s.SetJITEnabled(false)
		if s.jit.trackedBytes() != 0 || s.jit.liveFuncs != 0 || len(s.jit.funcs) != 0 {
			t.Fatalf("SetJITEnabled(false) did not release JIT code: bytes=%d funcs=%d len=%d",
				s.jit.trackedBytes(), s.jit.liveFuncs, len(s.jit.funcs))
		}
		after := s.MemoryUsage()
		if after >= withJIT {
			t.Fatalf("expected MemoryUsage to drop after SetJITEnabled(false): withJIT=%d after=%d", withJIT, after)
		}
	})

	t.Run("disable_mid_execution_safe", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)
		s.SetJITEnabled(true)

		s.SetGlobal("disable_jit_now", s.NativeValue(&NativeFunc{
			Name: "disable_jit_now",
			Fn: func(s *State, _ []Value) ([]Value, error) {
				s.SetJITEnabled(false)
				return []Value{IntValue(1)}, nil
			},
		}))
		res := runLuaP0(t, s, "=jit_disable_mid", `
			local sum = 0
			for i = 1, 50 do
				if i == 25 then
					disable_jit_now()
				end
				sum = sum + i
			end
			return sum
		`)
		if len(res) != 1 || res[0].intVal() != 1275 {
			t.Fatalf("mid-execution SetJITEnabled(false) failed: %v", res)
		}
		if s.JITEnabled() || s.jit.trackedBytes() != 0 {
			t.Fatalf("expected JIT disabled and released, enabled=%v bytes=%d", s.JITEnabled(), s.jit.trackedBytes())
		}
	})

	t.Run("memlimit_dynamic_load_loop_bounded", func(t *testing.T) {
		clearSharedJITCodeCache()
		t.Cleanup(clearSharedJITCodeCache)

		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)
		s.SetJITEnabled(true)
		limit := s.MemoryUsage() + (256 << 10)
		s.SetMemoryLimit(limit)

		res := runLuaP0(t, s, "=jit_memlimit_loop", `
			local total = 0
			for i = 1, 150 do
				local fn = assert(load("local acc = 0; for j = 1, 3 do acc = acc + " .. i .. " end; return acc"))
				total = total + fn()
			end
			return total
		`)
		want := int64(3 * (150 * 151 / 2))
		if len(res) != 1 || res[0].intVal() != want {
			t.Fatalf("unexpected total: got %v want %d", res, want)
		}
		if s.jit.trackedBytes() > limit {
			t.Fatalf("JIT code bytes %d exceeded State memLimit %d", s.jit.trackedBytes(), limit)
		}
		globalJITCache.mu.RLock()
		protoCount := len(globalJITCache.byProto)
		globalJITCache.mu.RUnlock()
		if protoCount != 0 {
			t.Fatalf("memLimit-sandboxed State should not pollute globalJITCache.byProto, got %d entries", protoCount)
		}
	})

	t.Run("unbounded_unique_protos_global_cache_bounded", func(t *testing.T) {
		clearSharedJITCodeCache()
		t.Cleanup(clearSharedJITCodeCache)

		s := NewState()
		defer s.Close()
		s.SetJITEnabled(true)

		// Compile and execute 300 distinct live loop protos: with memLimit == 0 there is no
		// artificial per-State 256-proto cap, while globalJITCache stays bounded.
		kept := s.NewTable(300, 0)
		s.SetGlobal("kept", TableValue(kept))
		var sum int64
		for i := 1; i <= 300; i++ {
			src := fmt.Sprintf("local a = 0; for j = 1, 2 do a = a + %d end; return a", i)
			p, err := compiler.Compile(fmt.Sprintf("=u%d", i), src)
			if err != nil {
				t.Fatal(err)
			}
			cl, err := s.Load(p)
			if err != nil {
				t.Fatal(err)
			}
			kept.RawSetInt(s, int64(i), ClosureValue(cl))
			r, err := s.Call(ClosureValue(cl))
			if err != nil || len(r) != 1 || r[0].intVal() != int64(2*i) {
				t.Fatalf("proto %d failed: %v %v", i, r, err)
			}
			sum += r[0].intVal()
		}
		if sum != 2*(300*301/2) {
			t.Fatalf("unexpected sum %d", sum)
		}
		if s.jit.liveFuncs != 300 {
			t.Fatalf("expected all 300 unique protos JIT-compiled without artificial cap, got %d", s.jit.liveFuncs)
		}
		globalJITCache.mu.RLock()
		byProtoLen := len(globalJITCache.byProto)
		byHashLen := globalJITCache.lruLen
		globalJITCache.mu.RUnlock()
		if byProtoLen > maxWeakProtoCacheEntries {
			t.Fatalf("globalJITCache.byProto=%d exceeded cap %d", byProtoLen, maxWeakProtoCacheEntries)
		}
		if byHashLen > maxStructuralCacheEntries {
			t.Fatalf("globalJITCache.lruLen=%d exceeded cap %d", byHashLen, maxStructuralCacheEntries)
		}
	})
}
