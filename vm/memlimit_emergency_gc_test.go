package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/yuchanns/moelua/compiler"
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
// and openUpvalsRef growth enforce SetMemoryLimit via checkMem -> collectEmergency()
// without leaving dangling closures or panicking.
func TestMemLimitFindOrCreateUpvalAndOPClosure(t *testing.T) {
	s, err := NewState()
	if err != nil {
		t.Fatal(err)
	}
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

// TestMemLimitOPTBCPreservesMemError verifies that markTBC growing tbcRef enforces
// SetMemoryLimit via checkMem and that OP_TBC surfaces "not enough memory" instead
// of overwriting it with "variable '...' got a non-closable value".
func TestMemLimitOPTBCPreservesMemError(t *testing.T) {
	s, err := NewState()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.CollectFull()
	s.SetMemoryLimit(s.MemoryUsage() + 64*1024)

	runMemLimitLua(t, s, "tbc_memlimit", `
		local mt = { __close = function() end }
		local closer = setmetatable({}, mt)
		local ok, err = pcall(function()
			local function deep(n)
				local mycloser <close> = closer
				if n < 5000 then
					deep(n + 1)
				end
			end
			deep(1)
		end)
		collectgarbage("collect")
		assert(not ok, "expected OOM on deep <close> nesting")
		local msg = tostring(err)
		assert(msg:find("not enough memory", 1, true),
			"expected 'not enough memory' (not overwritten by non-closable error), got: " .. msg)
		assert(not msg:find("non-closable", 1, true),
			"OP_TBC overwrote memory error with non-closable error: " .. msg)

		-- Sanity check: real non-closable local still reports variable name.
		local ok2, err2 = pcall(function()
			local badvar <close> = 123
		end)
		assert(not ok2 and tostring(err2):find("variable 'badvar' got a non-closable value", 1, true),
			"expected named non-closable error, got: " .. tostring(err2))

		-- Stripped bytecode OP_TBC without local debug info reports '?' (lfunc.c:132).
		local stripped = load(string.dump(function() local x <close> = 123 end, true))
		local ok3, err3 = pcall(stripped)
		assert(not ok3 and tostring(err3):find("variable '?' got a non-closable value", 1, true),
			"expected '?' non-closable error in stripped chunk, got: " .. tostring(err3))

		-- OP_TFORPREP reports '(for state)' for non-closable 4th iterator result (lfunc.c:133).
		local ok4, err4 = pcall(function()
			for _ in function() return nil end, nil, nil, 123 do end
		end)
		assert(not ok4 and tostring(err4):find("variable '(for state)' got a non-closable value", 1, true),
			"expected '(for state)' non-closable error in OP_TFORPREP, got: " .. tostring(err4))

		-- Stripped OP_TFORPREP without local debug info reports '?'.
		local strippedFor = load(string.dump(function()
			for _ in function() return nil end, nil, nil, 123 do end
		end, true))
		local ok5, err5 = pcall(strippedFor)
		assert(not ok5 and tostring(err5):find("variable '?' got a non-closable value", 1, true),
			"expected '?' non-closable error in stripped OP_TFORPREP, got: " .. tostring(err5))
	`)

	// Direct OP_TBC tbcRef growth OOM (zero frame/stack growth; only markTBC allocates).
	t.Run("direct_op_tbc_growth_oom", func(t *testing.T) {
		s2, err := NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s2.Close()
		if err := s2.SetGlobal("tighten", s2.allocStaticNative(&NativeFunc{
			Name: "tighten",
			Fn: func(st *State, _ []Value) ([]Value, error) {
				st.CollectFull()
				st.SetMemoryLimit(st.MemoryUsage() + 8)
				return nil, nil
			},
		})); err != nil {
			t.Fatal(err)
		}
		if err := s2.SetGlobal("relax", s2.allocStaticNative(&NativeFunc{
			Name: "relax",
			Fn: func(st *State, _ []Value) ([]Value, error) {
				st.SetMemoryLimit(0)
				return nil, nil
			},
		})); err != nil {
			t.Fatal(err)
		}
		runMemLimitLua(t, s2, "direct_op_tbc_oom", `
			local closer = setmetatable({}, { __close = function() end })
			local ok, err = pcall(function()
				local c1 <close> = closer
				local c2 <close> = closer
				local c3 <close> = closer
				local c4 <close> = closer
				tighten()
				-- 5th <close> grows tbcRef (cap 4 -> 8, +16B > 8B limit) right inside OP_TBC.
				local c5 <close> = closer
				return c5
			end)
			relax()
			assert(not ok, "expected OOM on 5th <close> in OP_TBC")
			assert(err == "not enough memory", "OP_TBC must preserve 'not enough memory', got: " .. tostring(err))
		`)
	})

	// Direct pushSyncCloseErr memory-limit enforcement.
	t.Run("push_sync_close_err_memlimit", func(t *testing.T) {
		s2, err := NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s2.Close()
		s2.CollectFull()
		th := s2.mainThread()
		for range 4 {
			if slot := th.pushSyncCloseErr(s2, NilValue()); slot < 0 {
				t.Fatalf("expected initial 4 syncCloseErr slots to succeed")
			}
		}
		s2.SetMemoryLimit(s2.MemoryUsage() + 8)
		if slot := th.pushSyncCloseErr(s2, NilValue()); slot >= 0 {
			t.Fatalf("expected pushSyncCloseErr growth (4 -> 8) to fail under tight memLimit, got slot=%d", slot)
		}
		if !s2.memExceeded {
			t.Fatalf("expected s.memExceeded=true after pushSyncCloseErr OOM")
		}
		s2.SetMemoryLimit(0)
		s2.memExceeded = false
		th.popSyncCloseErr(s2, 0)
	})

	// Fallback pin refresh when pushSyncCloseErr fails OOM and an inner __close raises a GC error table.
	t.Run("close_all_sync_fallback_err_pin_refresh", func(t *testing.T) {
		s2, err := NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s2.Close()
		s2.CollectFull()
		th := s2.mainThread()
		// Pre-fill initial 4 syncCloseErr slots so the next closeAllSyncWithKind fails pushSyncCloseErr under tight limit.
		for range 4 {
			if slot := th.pushSyncCloseErr(s2, NilValue()); slot < 0 {
				t.Fatalf("pre-fill pushSyncCloseErr failed")
			}
		}
		defer th.popSyncCloseErr(s2, 0)
		if err := s2.SetGlobal("tighten_sync", s2.allocStaticNative(&NativeFunc{
			Name: "tighten_sync",
			Fn: func(st *State, _ []Value) ([]Value, error) {
				st.CollectFull()
				st.SetMemoryLimit(st.MemoryUsage() + 8)
				return nil, nil
			},
		})); err != nil {
			t.Fatal(err)
		}
		if err := s2.SetGlobal("relax_sync", s2.allocStaticNative(&NativeFunc{
			Name: "relax_sync",
			Fn: func(st *State, _ []Value) ([]Value, error) {
				st.SetMemoryLimit(0)
				return nil, nil
			},
		})); err != nil {
			t.Fatal(err)
		}
		runMemLimitLua(t, s2, "fallback_err_pin", `
			local sawTag
			local ok, err = pcall(function()
				local outer <close> = setmetatable({}, {
					__close = function(_, e)
						collectgarbage("collect")
						if type(e) == "table" then sawTag = e.tag end
					end,
				})
				local inner <close> = setmetatable({}, {
					__close = function()
						relax_sync()
						error({ tag = "replaced_gc_err" })
					end,
				})
				tighten_sync()
				error("trigger")
			end)
			relax_sync()
			assert(not ok and type(err) == "table" and err.tag == "replaced_gc_err")
			assert(sawTag == "replaced_gc_err", "outer __close lost replaced GC error table: " .. tostring(sawTag))
		`)
	})
}

// TestMemLimitNativeUpvalIDAndUserdataGCRefs verifies that ArenaNative.upvalID
// and State.SetUserdataGCRefs enforce SetMemoryLimit via checkMem.
func TestMemLimitNativeUpvalIDAndUserdataGCRefs(t *testing.T) {
	t.Run("native_upvalID", func(t *testing.T) {
		s, err := NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.CollectFull()

		// Create a dynamic native closure with many upvalues so upvalIDsRef is noticeable.
		ups := make([]Value, 1024)
		fn, err := s.AllocNative(&NativeFunc{
			Name:   "many_ups",
			upvals: ups,
			Fn:     func(*State, []Value) ([]Value, error) { return nil, nil },
		})
		if err != nil {
			t.Fatalf("AllocNative: %v", err)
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
		s, err := NewState()
		if err != nil {
			t.Fatal(err)
		}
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
// emergency GC bucket shrinking, Intern bounds (including memLimit==0 >1GiB),
// ioFail memory enforcement, and no panic/NullRef fallback on Arena failure.
func TestMemLimitStringBucketsAndNoPanic(t *testing.T) {
	t.Run("buckets_accounted_and_shrunk_on_emergency_gc", func(t *testing.T) {
		s, err := NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.CollectFull()
		baseline := s.MemoryUsage()

		// Create enough unique short strings to grow si.buckets past minStrBuckets.
		for i := range 2000 {
			if _, err := s.Intern(fmt.Sprintf("sh_%d", i)); err != nil {
				t.Fatalf("Intern(%d): %v", i, err)
			}
		}
		if got := s.intern.bucketBytes(); got < 2048*4 {
			t.Fatalf("expected bucketBytes >= %d, got %d", 2048*4, got)
		}
		if s.MemoryUsage() < baseline+s.intern.bucketBytes() {
			t.Fatalf("MemoryUsage (%d) does not include bucketBytes (%d)", s.MemoryUsage(), s.intern.bucketBytes())
		}

		// Trigger emergency GC: all unreferenced short strings are collected AND buckets shrink back.
		s.collectEmergency()
		if got := s.intern.bucketBytes(); got > int64(minStrBuckets)*4 {
			t.Fatalf("emergency GC did not shrink string buckets: got %d bytes", got)
		}
	})

	t.Run("tryintern_arena_limit_no_panic_no_nullref", func(t *testing.T) {
		s, err := NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.CollectFull()

		// Lock Arena at current bytes so both short and long Alloc fail.
		s.arena.SetLimit(s.arena.AllocBytes())
		defer s.arena.SetLimit(0)

		if ls, err := s.Intern("brand_new_short_str_1"); err == nil || ls != nil || !isMemError(err) {
			t.Fatalf("short Intern under Arena limit: ls=%v err=%v", ls, err)
		}
		if ls, err := s.Intern(strings.Repeat("x", 128)); err == nil || ls != nil || !isMemError(err) {
			t.Fatalf("long Intern under Arena limit: ls=%v err=%v", ls, err)
		}
		// Intern() fallback must not panic or produce a NullRef frozen string.
		fb, err := s.intern.Intern("brand_new_short_str_2")
		if err != nil {
			t.Fatal(err)
		}
		if fb == nil || fb.self == 0 {
			t.Fatalf("Intern fallback returned invalid LuaString: %+v", fb)
		}
		fbLong, err := s.intern.Intern(strings.Repeat("y", 128))
		if err != nil {
			t.Fatal(err)
		}
		if fbLong == nil || fbLong.self == 0 {
			t.Fatalf("Intern long fallback returned invalid LuaString: %+v", fbLong)
		}
	})

	t.Run("io_fail_honors_memlimit", func(t *testing.T) {
		s, err := NewState()
		if err != nil {
			t.Fatal(err)
		}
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

// TestDeadCoroStackReclaimedImmediatelyAndUnderEmergencyGC verifies that completed
// and closed coroutines immediately shrink their stackRef and free framesRef
// (aligned with luaE_resetthread -> luaD_reallocstack), so memory is reclaimed
// even when GC is stopped or under emergency GC.
func TestDeadCoroStackReclaimedImmediatelyAndUnderEmergencyGC(t *testing.T) {
	t.Run("completed_coroutine_reclaims_stack_immediately", func(t *testing.T) {
		s, err := NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.CollectFull()
		baseline := s.MemoryUsage()

		// Even with GC stopped, completing a deep coroutine must immediately release its stack/frames.
		runMemLimitLua(t, s, "dead_coro_complete", `
			collectgarbage("stop")
			local function deep(n)
				local a, b, c, d = n, n+1, n+2, n+3
				if n == 0 then return a + b + c + d end
				return deep(n - 1)
			end
			local co = coroutine.create(deep)
			local ok, res = coroutine.resume(co, 2000)
			assert(ok and res == 6)
			assert(coroutine.status(co) == "dead")
			_G._kept_dead_co = co
		`)
		// 2000 frames of stack (~160 KiB+) + frames (~192 KiB+) would keep delta > 350 KiB if unshrunk.
		if delta := s.MemoryUsage() - baseline; delta > 64*1024 {
			t.Fatalf("completed dead coroutine retained oversized stack/frames: delta=%d bytes", delta)
		}
	})

	t.Run("closed_coroutine_reclaims_stack_under_tight_memlimit", func(t *testing.T) {
		s, err := NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.CollectFull()
		// Tight limit: 1 deep coroutine fits (~400 KiB), 10 sequential coroutines would OOM if stacks aren't reclaimed.
		s.SetMemoryLimit(s.MemoryUsage() + 1024*1024)

		runMemLimitLua(t, s, "dead_coro_close_memlimit", `
			local function deepYield(n)
				local a, b, c, d, e, f = n, n, n, n, n, n
				if n == 0 then
					coroutine.yield(a + b + c + d + e + f)
					return
				end
				deepYield(n - 1)
			end
			local kept = {}
			for i = 1, 15 do
				local co = coroutine.create(deepYield)
				local ok, v = coroutine.resume(co, 1500)
				assert(ok and v == 0)
				local cok = coroutine.close(co)
				assert(cok == true)
				kept[i] = co -- keep dead coroutine objects strongly referenced!
			end
			-- Allocation near limit must succeed via emergency GC because closed stacks were freed.
			local big = string.rep("a", 512 * 1024)
			assert(#big == 512 * 1024)
		`)
	})

	t.Run("errored_then_closed_coroutine_reclaims_stack", func(t *testing.T) {
		s, err := NewState()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.CollectFull()
		baseline := s.MemoryUsage()

		runMemLimitLua(t, s, "dead_coro_err_close", `
			local function deepErr(n)
				local a, b, c, d = n, n, n, n
				if n == 0 then error("boom") end
				deepErr(n - 1)
			end
			local co = coroutine.create(deepErr)
			local ok = coroutine.resume(co, 2000)
			assert(not ok)
			local cok, cerr = coroutine.close(co)
			assert(not cok and tostring(cerr):find("boom", 1, true))
			_G._kept_err_co = co
		`)
		s.CollectFull()
		if delta := s.MemoryUsage() - baseline; delta > 64*1024 {
			t.Fatalf("errored+closed coroutine retained oversized stack/frames: delta=%d bytes", delta)
		}
	})
}
