package vm

import (
	"bytes"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"
)

func TestExternalStringsLifecycleAndTemplate(t *testing.T) {
	t.Run("short_and_empty_stay_external_until_gc_or_close", func(t *testing.T) {
		s := NewState()
		defer s.Close()

		// 0-byte external string stays external until GC.
		var relEmpty atomic.Int32
		vEmpty, err := s.TryExternalString(nil, func() { relEmpty.Add(1) })
		if err != nil {
			t.Fatalf("TryExternalString empty failed: %v", err)
		}
		lsEmpty := s.AsString(vEmpty)
		if !lsEmpty.IsExternal() || lsEmpty.IsShort() || s.StringOf(lsEmpty) != "" {
			t.Fatalf("empty extstr state unexpected: ext=%v short=%v val=%q", lsEmpty.IsExternal(), lsEmpty.IsShort(), s.StringOf(lsEmpty))
		}
		if relEmpty.Load() != 0 {
			t.Fatalf("expected 0B external string not released on push, got %d", relEmpty.Load())
		}
		if !s.RawEqual(vEmpty, StringValue(s.Intern(""))) {
			t.Fatalf("RawEqual(ext_empty, frozen_empty) = false, want true")
		}
		lsEmpty = nil
		vEmpty = NilValue()
		s.CollectFull()
		if relEmpty.Load() != 1 {
			t.Fatalf("expected 0B external string released once on GC, got %d", relEmpty.Load())
		}

		// <=40B external string stays external until GC (matching lstring.c:luaS_newextlstr).
		buf := []byte("short external string") // 21 bytes <= 40B
		var released atomic.Int32
		v, err := s.TryExternalString(buf, func() { released.Add(1) })
		if err != nil {
			t.Fatalf("TryExternalString short failed: %v", err)
		}
		if released.Load() != 0 {
			t.Fatalf("expected <=40B external string not released on push, got %d", released.Load())
		}
		ls := s.AsString(v)
		if !ls.IsExternal() || ls.IsShort() || s.StringOf(ls) != "short external string" {
			t.Fatalf("unexpected short extstr: ext=%v short=%v val=%q", ls.IsExternal(), ls.IsShort(), s.StringOf(ls))
		}
		if got := s.StringOf(ls); unsafe.StringData(got) != &buf[0] {
			t.Fatalf("expected zero-copy backing pointer into buf for <=40B external string")
		}
		if !s.RawEqual(v, StringValue(s.Intern("short external string"))) {
			t.Fatalf("RawEqual(ext_short, interned_short) = false, want true")
		}
		if s.RawEqual(v, StringValue(s.Intern("different short str"))) {
			t.Fatalf("RawEqual(ext_short, different) = true, want false")
		}
		ls = nil
		v = NilValue()
		s.CollectFull()
		if released.Load() != 1 {
			t.Fatalf("expected <=40B external string released once on GC, got %d", released.Load())
		}

		// Read-only <=40B external string anchored in _G releases once on Close().
		var relRO atomic.Int32
		vRO, err := s.TryExternalStringReadOnly("ro_short_40_bytes_exact_0123456789abcdef", func() { relRO.Add(1) })
		if err != nil {
			t.Fatalf("TryExternalStringReadOnly <=40B failed: %v", err)
		}
		if !s.AsString(vRO).IsExternal() || s.AsString(vRO).IsShort() {
			t.Fatalf("expected <=40B readonly external string to stay external")
		}
		if relRO.Load() != 0 {
			t.Fatalf("expected <=40B readonly external string alive before Close, got %d", relRO.Load())
		}
		s.SetGlobal("RO_SHORT", vRO)
		s.CollectFull()
		if relRO.Load() != 0 {
			t.Fatalf("expected rooted <=40B readonly external string to survive GC, got %d", relRO.Load())
		}
		s.Close()
		s.Close()
		if relRO.Load() != 1 {
			t.Fatalf("expected Close to release <=40B readonly external string once, got %d", relRO.Load())
		}
	})

	t.Run("short_external_equality_and_table_normalization", func(t *testing.T) {
		for _, useJIT := range []bool{false, true} {
			s := NewState()
			defer s.Close()
			s.SetJITEnabled(useJIT)
			// Use a non-default seed so frozen short strings ("tostring", "") exercise
			// cross-seed lookup and equality against <=40B external strings.
			s.SetSeed(MakeSeed() ^ 0x5a5a5a5a)

			// 1. Insert with <=40B external key normalizes to interned short key (luaS_normstr)
			//    on both shaped and hash-mode tables without pinning the external buffer.
			for _, dictMode := range []bool{false, true} {
				var tbl *Table
				if dictMode {
					tbl = s.NewDictTable(4)
				} else {
					tbl = s.NewTable(0, 0)
				}
				buf := []byte("norm_short_ext_key")
				var rel atomic.Int32
				extV, err := s.TryExternalString(buf, func() { rel.Add(1) })
				if err != nil {
					t.Fatal(err)
				}
				if err := tbl.RawSet(s, extV, IntValue(42)); err != nil {
					t.Fatalf("RawSet(ext_short): %v", err)
				}
				if rel.Load() != 0 {
					t.Fatalf("RawSet must not release external string, got %d", rel.Load())
				}
				internV := StringValue(s.Intern("norm_short_ext_key"))
				if got := tbl.RawGet(s, internV); !got.isInt() || got.intVal() != 42 {
					t.Fatalf("dict=%v t['same'] = %v, want 42", dictMode, got)
				}
				if got := tbl.RawGet(s, extV); !got.isInt() || got.intVal() != 42 {
					t.Fatalf("dict=%v t[ext_short] = %v, want 42", dictMode, got)
				}
				nk, nv, err := tbl.Next(s, NilValue())
				if err != nil || !nk.IsString() || !nv.isInt() || nv.intVal() != 42 {
					t.Fatalf("dict=%v next(t) = (%v, %v, %v)", dictMode, nk, nv, err)
				}
				if !s.AsString(nk).IsShort() || s.AsString(nk).IsExternal() {
					t.Fatalf("dict=%v next(t) key must be normalized short string, got ext=%v short=%v",
						dictMode, s.AsString(nk).IsExternal(), s.AsString(nk).IsShort())
				}
				nk2, _, err := tbl.Next(s, extV)
				if err != nil || !nk2.IsNil() {
					t.Fatalf("dict=%v next(t, ext_short) = (%v, %v), want (nil, nil)", dictMode, nk2, err)
				}

				// Anchor table in _G, drop extV, run GC: extV must be released while t still holds "same".
				s.SetGlobal("NORM_T", TableValue(tbl))
				extV = NilValue()
				s.CollectFull()
				if rel.Load() != 1 {
					t.Fatalf("dict=%v expected extV released on GC while table retains normalized key, got %d", dictMode, rel.Load())
				}
				if got := tbl.RawGet(s, internV); !got.isInt() || got.intVal() != 42 {
					t.Fatalf("dict=%v table entry lost after extV GC: %v", dictMode, got)
				}

				// Lookup with a fresh <=40B external string on pre-existing key and unseen key:
				// must find existing key, return nil on unseen key without interning, and not release.
				var relHit, relMiss atomic.Int32
				extHit, err := s.TryExternalString([]byte("norm_short_ext_key"), func() { relHit.Add(1) })
				if err != nil {
					t.Fatal(err)
				}
				extMiss, err := s.TryExternalString([]byte("unseen_short_ext_key_xyz"), func() { relMiss.Add(1) })
				if err != nil {
					t.Fatal(err)
				}
				shortBefore := s.intern.LiveDynamicShort()
				if got := tbl.RawGet(s, extHit); !got.isInt() || got.intVal() != 42 {
					t.Fatalf("dict=%v lookup existing with extHit = %v, want 42", dictMode, got)
				}
				if got := tbl.RawGet(s, extMiss); !got.IsNil() {
					t.Fatalf("dict=%v lookup unseen with extMiss = %v, want nil", dictMode, got)
				}
				if got := s.intern.LiveDynamicShort(); got != shortBefore {
					t.Fatalf("dict=%v lookup with unseen <=40B extstr interned a short string (%d -> %d)", dictMode, shortBefore, got)
				}
				if relHit.Load() != 0 || relMiss.Load() != 0 {
					t.Fatalf("dict=%v lookup must not trigger release: hit=%d miss=%d", dictMode, relHit.Load(), relMiss.Load())
				}
				s.SetGlobal("NORM_T", NilValue())
				extHit, extMiss = NilValue(), NilValue()
				s.CollectFull()
				if relHit.Load() != 1 || relMiss.Load() != 1 {
					t.Fatalf("dict=%v expected lookup extstrs released once on GC: hit=%d miss=%d", dictMode, relHit.Load(), relMiss.Load())
				}
			}

			// 2. Lua-level ==, rawequal, table lookup/insert (including frozen _G["tostring"] and "")
			//    across both interpreter and JIT paths.
			var relLua atomic.Int32
			extLua, err := s.TryExternalString([]byte("short string <= 40 bytes"), func() { relLua.Add(1) })
			if err != nil {
				t.Fatal(err)
			}
			extFrozen, err := s.TryExternalString([]byte("tostring"), func() { relLua.Add(1) })
			if err != nil {
				t.Fatal(err)
			}
			extZero, err := s.TryExternalString(nil, func() { relLua.Add(1) })
			if err != nil {
				t.Fatal(err)
			}
			s.SetGlobal("EXT_S", extLua)
			s.SetGlobal("EXT_F", extFrozen)
			s.SetGlobal("EXT_Z", extZero)
			cl, err := s.LoadChunk([]byte(`
				local ok = true
				for i = 1, 20 do
					assert(EXT_S == "short string <= 40 bytes")
					assert("short string <= 40 bytes" == EXT_S)
					assert(rawequal(EXT_S, "short string <= 40 bytes"))
					assert(EXT_S ~= "other short string")
					assert(EXT_F == "tostring")
					assert(_G[EXT_F] == tostring)
					assert(EXT_Z == "")
					assert(#EXT_Z == 0 and #EXT_S == 24)
					local t = { existing = 99 }
					t[EXT_S] = 42
					assert(t["short string <= 40 bytes"] == 42)
					assert(t[EXT_S] == 42)
					assert(rawget(t, EXT_S) == 42)
					t[EXT_Z] = 7
					assert(t[""] == 7 and t[EXT_Z] == 7)
				end
				return ok
			`), "=extstr_short_lua")
			if err != nil {
				t.Fatalf("jit=%v LoadChunk: %v", useJIT, err)
			}
			res, err := s.Call(cl)
			if err != nil || len(res) != 1 || res[0].isFalsy() {
				t.Fatalf("jit=%v Lua short extstr test failed: res=%v err=%v", useJIT, res, err)
			}
			if relLua.Load() != 0 {
				t.Fatalf("jit=%v expected 0 releases while rooted, got %d", useJIT, relLua.Load())
			}
			s.SetGlobal("EXT_S", NilValue())
			s.SetGlobal("EXT_F", NilValue())
			s.SetGlobal("EXT_Z", NilValue())
			extLua, extFrozen, extZero = NilValue(), NilValue(), NilValue()
			s.CollectFull()
			if relLua.Load() != 3 {
				t.Fatalf("jit=%v expected 3 releases after GC, got %d", useJIT, relLua.Load())
			}
		}
	})

	t.Run("short_released_even_on_oom", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.SetMemoryLimit(s.MemoryUsage() + 1)

		buf := []byte("short_oom_external_key_123456")
		released := 0
		_, err := s.TryExternalString(buf, func() { released++ })
		if err == nil {
			t.Fatalf("expected OOM error")
		}
		if released != 1 {
			t.Fatalf("expected release called once on short OOM, got %d", released)
		}
	})

	t.Run("long_zero_copy_gc_and_close_exact_once", func(t *testing.T) {
		s := NewState()
		defer s.Close()

		buf := []byte(strings.Repeat("ext-payload-", 10)) // 120 bytes > 40B
		var released atomic.Int32
		v, err := s.TryExternalString(buf, func() { released.Add(1) })
		if err != nil {
			t.Fatalf("TryExternalString long failed: %v", err)
		}
		ls := s.AsString(v)
		if ls.IsShort() {
			t.Fatalf("expected long external string")
		}
		if released.Load() != 0 {
			t.Fatalf("expected long external string still alive before GC, released=%d", released.Load())
		}
		got := s.StringOf(ls)
		if got != string(buf) {
			t.Fatalf("string content mismatch: got %q", got)
		}
		if unsafe.StringData(got) != &buf[0] {
			t.Fatalf("expected zero-copy backing pointer into buf")
		}

		// Drop Go reference and collect without Close(): GC sweep must invoke release exactly once.
		ls = nil
		v = NilValue()
		s.CollectFull()
		if released.Load() != 1 {
			t.Fatalf("expected GC sweep to invoke release once, got %d", released.Load())
		}

		// Second external string anchored in _G must survive GC and release once on Close().
		buf2 := []byte(strings.Repeat("pinned-ext-", 10))
		var released2 atomic.Int32
		v2, err := s.TryExternalString(buf2, func() { released2.Add(1) })
		if err != nil {
			t.Fatalf("TryExternalString long #2 failed: %v", err)
		}
		s.SetGlobal("EXT2", v2)
		s.CollectFull()
		if released2.Load() != 0 {
			t.Fatalf("expected rooted external string to survive GC, released=%d", released2.Load())
		}
		s.Close()
		s.Close() // idempotent
		if released2.Load() != 1 {
			t.Fatalf("expected Close to invoke release exactly once, got %d", released2.Load())
		}
	})

	t.Run("readonly_external_string", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		src := strings.Repeat("readonly-external-literal-", 4)
		var released atomic.Int32
		v, err := s.TryExternalStringReadOnly(src, func() { released.Add(1) })
		if err != nil {
			t.Fatalf("TryExternalStringReadOnly failed: %v", err)
		}
		got := s.StringOf(s.AsString(v))
		if got != src {
			t.Fatalf("mismatch: got %q", got)
		}
		if unsafe.StringData(got) != unsafe.StringData(src) {
			t.Fatalf("expected zero-copy readonly string")
		}
		v = NilValue()
		s.CollectFull()
		if released.Load() != 1 {
			t.Fatalf("expected readonly release called once on GC, got %d", released.Load())
		}
	})

	t.Run("template_materializes_external_strings", func(t *testing.T) {
		buf := []byte(strings.Repeat("template-ext-data-", 6))
		var released atomic.Int32
		tmpl, err := BuildTemplate(LibAll, func(src *State) error {
			v, err := src.TryExternalString(buf, func() { released.Add(1) })
			if err != nil {
				return err
			}
			src.SetGlobal("TPL_EXT", v)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if released.Load() != 1 {
			t.Fatalf("expected template source external string released once during BuildTemplate, got %d", released.Load())
		}

		// Overwrite original buffer to verify cloned State reads materialized frozen bytes.
		for i := range buf {
			buf[i] = 'Z'
		}
		c := tmpl.Clone(false)
		defer c.Close()
		gotV := c.GetGlobal("TPL_EXT")
		if !gotV.IsString() || c.StringOf(c.AsString(gotV)) != strings.Repeat("template-ext-data-", 6) {
			t.Fatalf("cloned State did not preserve materialized template external string: %v", gotV)
		}
	})
}

func TestPerStateSeedRehashAndLongFrozenConsistency(t *testing.T) {
	// Build a template containing a frozen long string (>40B) in _G.
	longKey := strings.Repeat("frozen_long_key_for_seed_test_", 3) // 90 bytes
	tmpl, err := BuildTemplate(LibAll, func(src *State) error {
		ls, err := src.TryIntern(longKey)
		if err != nil {
			return err
		}
		tbl := src.NewTable(0, 4)
		tbl.RawSetStr(src, ls, IntValue(777))
		src.SetGlobal("FROZEN_LONG", StringValue(ls))
		src.SetGlobal("FROZEN_TBL", TableValue(tbl))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Clone into a fresh State and change its seed via SetSeed.
	s := tmpl.Clone(false)
	defer s.Close()
	s.SetSeed(0x12345678)

	// Verify frozen long string, dynamic long string, and table lookup all agree under custom seed.
	cl, err := s.LoadChunk([]byte(`
		local dyn = string.rep("frozen_long_key_for_seed_test_", 3)
		assert(dyn == FROZEN_LONG, "equality failed")
		assert(FROZEN_TBL[FROZEN_LONG] == 777, "frozen lookup failed")
		assert(FROZEN_TBL[dyn] == 777, "dynamic lookup failed")
		local t = {}
		t[FROZEN_LONG] = "from_frozen"
		assert(t[dyn] == "from_frozen", "new table frozen->dyn lookup failed")
		t[dyn] = "updated_dyn"
		assert(t[FROZEN_LONG] == "updated_dyn", "new table dyn->frozen lookup failed")
		-- Short string rehash check
		local st = { alpha = 1, beta = 2, gamma = 3 }
		assert(st["alpha"] == 1 and st["beta"] == 2 and st["gamma"] == 3)
		return "ok"
	`), "=seed_test")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil || len(res) != 1 || s.StringOf(s.AsString(res[0])) != "ok" {
		t.Fatalf("seed consistency test failed: res=%v err=%v", res, err)
	}
}

func TestAllocHookEmergencyGCAndPanicSafety(t *testing.T) {
	t.Run("reject_and_recover_after_clear", func(t *testing.T) {
		s := NewState()
		defer s.Close()

		var calls int
		deny := true
		s.SetAllocHook(func(oldBytes, newBytes int64) bool {
			calls++
			if deny && newBytes > oldBytes {
				return false
			}
			return true
		})

		if _, err := s.TryIntern(strings.Repeat("a", 128)); err == nil {
			t.Fatalf("expected AllocHook rejection to return ErrMem")
		}
		if calls < 2 {
			t.Fatalf("expected AllocHook invoked at least twice (initial + post-emergency-GC retry), got %d", calls)
		}

		// Clearing AllocHook restores normal allocations.
		s.SetAllocHook(nil)
		if _, err := s.TryIntern(strings.Repeat("b", 128)); err != nil {
			t.Fatalf("expected allocation to succeed after clearing AllocHook, got %v", err)
		}
	})

	t.Run("panic_inside_alloc_hook_resets_guard", func(t *testing.T) {
		s := NewState()
		defer s.Close()

		shouldPanic := true
		s.SetAllocHook(func(oldBytes, newBytes int64) bool {
			if shouldPanic {
				shouldPanic = false
				panic("boom-in-alloc-hook")
			}
			return false
		})

		func() {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic from AllocHook")
				}
			}()
			_, _ = s.TryIntern(strings.Repeat("p", 128))
		}()

		// inAllocHook must have been cleared by defer so subsequent calls still invoke the hook.
		if _, err := s.TryIntern(strings.Repeat("q", 128)); err == nil {
			t.Fatalf("expected subsequent allocation to still invoke AllocHook and fail")
		}
	})
}

func TestStreamingWarnHookAndDefaultControl(t *testing.T) {
	t.Run("default_streaming_and_control", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		var buf bytes.Buffer
		s.SetErrOutput(&buf)

		// Default warnings are off until @on.
		s.Warning("ignored", false)
		if buf.Len() != 0 {
			t.Fatalf("expected warnings off initially, got %q", buf.String())
		}
		s.Warning("@on", false)
		s.Warning("part1-", true)
		s.Warning("part2", false)
		s.Warning("@unknown", false)
		s.Warning("@off", false)
		s.Warning("ignored2", false)

		want := "Lua warning: part1-part2\n"
		if buf.String() != want {
			t.Fatalf("got %q, want %q", buf.String(), want)
		}

		// Two-arg warn("@foo", "bar") is NOT a control message when warnings are on.
		buf.Reset()
		s.Warning("@on", false)
		cl, err := s.LoadChunk([]byte(`warn("@foo", "bar")`), "=warn_multi")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(cl); err != nil {
			t.Fatal(err)
		}
		if buf.String() != "Lua warning: @foobar\n" {
			t.Fatalf("multi-arg @ warn got %q", buf.String())
		}
	})

	t.Run("custom_warn_hook_receives_all_and_gc_errors", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		type entry struct {
			msg    string
			toCont bool
		}
		var got []entry
		s.SetWarnHook(func(msg string, toCont bool) {
			got = append(got, entry{msg: msg, toCont: toCont})
		})

		cl, err := s.LoadChunk([]byte(`
			warn("@off")
			warn("hello ", "world", 42)
			local u = setmetatable({}, { __gc = function() error("fin-boom") end })
			u = nil
			collectgarbage("collect")
		`), "=warn_hook")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(cl); err != nil {
			t.Fatal(err)
		}

		if len(got) < 5 {
			t.Fatalf("expected >=5 warn fragments, got %+v", got)
		}
		if got[0] != (entry{"@off", false}) ||
			got[1] != (entry{"hello ", true}) ||
			got[2] != (entry{"world", true}) ||
			got[3] != (entry{"42", false}) {
			t.Fatalf("unexpected warn sequence: %+v", got[:4])
		}
		// Finalizer warning must also be forwarded to WarnHook.
		var finMsg strings.Builder
		for _, e := range got[4:] {
			finMsg.WriteString(e.msg)
		}
		if !strings.Contains(finMsg.String(), "fin-boom") {
			t.Fatalf("expected __gc warning forwarded to WarnHook, got %q", finMsg.String())
		}
	})
}

func TestUserdataBytesArenaAndSetDataReset(t *testing.T) {
	s := NewState()
	defer s.Close()

	udVal, buf, err := s.TryNewUserdataBytes(64, 1)
	if err != nil {
		t.Fatalf("TryNewUserdataBytes failed: %v", err)
	}
	if len(buf) != 64 {
		t.Fatalf("len(buf) = %d, want 64", len(buf))
	}
	copy(buf, "hello-arena-bytes")

	u := s.AsUserdata(udVal)
	if s.UserdataBytesLen(u) != 64 {
		t.Fatalf("UserdataBytesLen = %d, want 64", s.UserdataBytesLen(u))
	}
	got, ok := s.UserdataBytes(u)
	if !ok || string(got[:17]) != "hello-arena-bytes" {
		t.Fatalf("UserdataBytes mismatch: ok=%v got=%q", ok, string(got[:17]))
	}
	// Replace data via SetUserdataData must clear udFlagBytes cleanly.
	s.SetUserdataData(u, "go-string-payload")
	if _, ok := s.UserdataBytes(u); ok {
		t.Fatalf("expected UserdataBytes to return false after SetUserdataData")
	}
	if s.UserdataBytesLen(u) != 0 {
		t.Fatalf("expected UserdataBytesLen == 0 after SetUserdataData")
	}
	if v, ok := s.UserdataData[string](u); !ok || v != "go-string-payload" {
		t.Fatalf("UserdataData mismatch: %v %v", v, ok)
	}
}

func TestConcurrentIndependentStatesPerStateRuntime(t *testing.T) {
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			s := NewState()
			defer s.Close()
			s.SetSeed(MakeSeed() ^ uint32(id+1))

			buf := []byte(strings.Repeat("worker-ext-", 8))
			var rel atomic.Int32
			v, err := s.TryExternalString(buf, func() { rel.Add(1) })
			if err != nil {
				errs <- err
				return
			}
			slot, gen := s.Pin(v)
			s.SetGlobal("EXT", v)
			cl, err := s.LoadChunk([]byte(`
				local t = {}
				for i = 1, 200 do
					t["k_" .. i] = i + #EXT
				end
				return t["k_200"]
			`), "=concurrent")
			if err != nil {
				errs <- err
				return
			}
			res, err := s.Call(cl)
			if err != nil {
				errs <- err
				return
			}
			if len(res) != 1 || res[0].intVal() != int64(200+len(buf)) {
				errs <- err
				return
			}
			s.Unpin(slot, gen)
			s.SetGlobal("EXT", NilValue())
			s.CollectFull()
			if rel.Load() != 1 {
				t.Errorf("worker %d: expected external string released once, got %d", id, rel.Load())
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestTemplateConcurrentMetaShapeMaps(t *testing.T) {
	runConcurrentClones := func(t *testing.T, tmpl *Template) {
		t.Helper()
		const workers = 8
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s := tmpl.Clone(false)
				defer s.Close()
				cl, err := s.LoadChunk([]byte(`
					for i = 1, 20 do
						local mt = { __index = { x = i } }
						local a = setmetatable({}, mt)
						local b = setmetatable({ y = i }, mt)
						assert(a.x == i and b.x == i and b.y == i)
					end
					collectgarbage("collect")
					return true
				`), "=concurrent_meta")
				if err != nil {
					t.Errorf("LoadChunk: %v", err)
					return
				}
				if res, err := s.Call(cl); err != nil || len(res) != 1 || res[0].isFalsy() {
					t.Errorf("Call failed: res=%v err=%v", res, err)
				}
			}()
		}
		wg.Wait()
	}

	t.Run("transient_metatables_normalized_to_nil", func(t *testing.T) {
		tmpl, err := BuildTemplate(LibAll, func(src *State) error {
			cl, err := src.LoadChunk([]byte(`
				do
					local mt = { __index = { k = 1 } }
					local a = setmetatable({}, mt)
					local b = setmetatable({ f = 2 }, mt)
					assert(a.k == 1 and b.k == 1 and b.f == 2)
				end
			`), "=transient_meta")
			if err != nil {
				return err
			}
			_, err = src.Call(cl)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if tmpl.metaRoots != nil || tmpl.metaTrans != nil {
			t.Fatalf("expected empty setup meta maps normalized to nil, got metaRoots=%v metaTrans=%v",
				tmpl.metaRoots != nil, tmpl.metaTrans != nil)
		}
		runConcurrentClones(t, tmpl)
	})

	t.Run("live_metatables_shared_copy_on_write", func(t *testing.T) {
		tmpl, err := BuildTemplate(LibAll, func(src *State) error {
			cl, err := src.LoadChunk([]byte(`
				local mt = { __index = { k = 7 } }
				LIVE_PLAIN = { f = 9 }
				LIVE_ROOT = setmetatable({}, mt)
				LIVE_TRANS = setmetatable({ f = 9 }, mt)
			`), "=live_meta")
			if err != nil {
				return err
			}
			_, err = src.Call(cl)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if OptimizeEnabled && (tmpl.metaRoots == nil || tmpl.metaTrans == nil) {
			t.Fatalf("expected live setup meta maps populated, got metaRoots=%v metaTrans=%v",
				tmpl.metaRoots != nil, tmpl.metaTrans != nil)
		}
		origRoots := len(tmpl.metaRoots)
		origTrans := len(tmpl.metaTrans)
		runConcurrentClones(t, tmpl)
		if len(tmpl.metaRoots) != origRoots || len(tmpl.metaTrans) != origTrans {
			t.Fatalf("template meta maps mutated by clones: roots %d->%d trans %d->%d",
				origRoots, len(tmpl.metaRoots), origTrans, len(tmpl.metaTrans))
		}
	})
}

func TestTemplateExternalStringTrimAndHoleReuse(t *testing.T) {
	t.Run("transient_extstr_trimmed_and_clone_keeps_nil_ext", func(t *testing.T) {
		tmpl, err := BuildTemplate(LibAll, func(src *State) error {
			cl, err := src.LoadChunk([]byte(`
				do
					local big = string.rep("A", 2048)
					assert(#big == 2048)
				end
			`), "=transient_extstr")
			if err != nil {
				return err
			}
			_, err = src.Call(cl)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if tmpl.extStrs != nil || tmpl.extStrFree != nil {
			t.Fatalf("expected transient setup extStrs trimmed to nil, got len(extStrs)=%d len(extStrFree)=%d",
				len(tmpl.extStrs), len(tmpl.extStrFree))
		}
		c := tmpl.Clone(false)
		defer c.Close()
		if c.ext != nil {
			t.Fatalf("expected cloned State to keep ext == nil when template has no live extStrs")
		}
	})

	t.Run("interior_hole_preserved_and_reused_in_clone", func(t *testing.T) {
		var rel1, rel2 atomic.Int32
		payload2 := strings.Repeat("S", 2048)
		tmpl, err := BuildTemplate(LibAll, func(src *State) error {
			// Slot 1: temporary external string (collected by BuildTemplate's CollectFull).
			if _, err := src.TryExternalString([]byte(strings.Repeat("T", 2048)), func() { rel1.Add(1) }); err != nil {
				return err
			}
			// Slot 2: surviving external string anchored in _G.
			v2, err := src.TryExternalString([]byte(payload2), func() { rel2.Add(1) })
			if err != nil {
				return err
			}
			src.SetGlobal("SURV_EXT", v2)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if rel1.Load() != 1 || rel2.Load() != 1 {
			t.Fatalf("expected both setup extstrs released once during BuildTemplate, got rel1=%d rel2=%d",
				rel1.Load(), rel2.Load())
		}
		if len(tmpl.extStrs) != 3 {
			t.Fatalf("len(tmpl.extStrs) = %d, want 3 (sentinel + hole 1 + live 2)", len(tmpl.extStrs))
		}
		if len(tmpl.extStrFree) != 1 || tmpl.extStrFree[0] != 1 {
			t.Fatalf("tmpl.extStrFree = %v, want [1]", tmpl.extStrFree)
		}
		c := tmpl.Clone(false)
		defer c.Close()
		if got := c.StringOf(c.AsString(c.GetGlobal("SURV_EXT"))); got != payload2 {
			t.Fatalf("cloned SURV_EXT mismatch (len=%d)", len(got))
		}
		var relNew atomic.Int32
		newPayload := strings.Repeat("N", 2048)
		vNew, err := c.TryExternalString([]byte(newPayload), func() { relNew.Add(1) })
		if err != nil {
			t.Fatal(err)
		}
		lsNew := c.AsString(vNew)
		if lsNew.ID != 1 {
			t.Fatalf("expected cloned State to reuse interior extStr hole slot 1, got slot %d", lsNew.ID)
		}
		if got := c.StringOf(lsNew); got != newPayload {
			t.Fatalf("new extstr content mismatch")
		}
		if got := c.StringOf(c.AsString(c.GetGlobal("SURV_EXT"))); got != payload2 {
			t.Fatalf("reusing hole slot 1 corrupted surviving slot 2")
		}
		vNew = NilValue()
		c.CollectFull()
		if relNew.Load() != 1 {
			t.Fatalf("expected reused slot 1 extstr released once on GC, got %d", relNew.Load())
		}
	})
}
