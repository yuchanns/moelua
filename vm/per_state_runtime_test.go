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
	t.Run("short_copied_and_released_immediately", func(t *testing.T) {
		s := NewState()
		defer s.Close()

		buf := []byte("short external string")
		released := 0
		v, err := s.TryExternalString(buf, func() { released++ })
		if err != nil {
			t.Fatalf("TryExternalString short failed: %v", err)
		}
		if released != 1 {
			t.Fatalf("expected immediate release for <=40B external string, got %d", released)
		}
		ls := s.AsString(v)
		if !ls.IsShort() || s.StringOf(ls) != "short external string" {
			t.Fatalf("unexpected short string: short=%v val=%q", ls.IsShort(), s.StringOf(ls))
		}
		// Mutating buf after immediate copy must not affect the Lua string.
		buf[0] = 'X'
		if s.StringOf(ls) != "short external string" {
			t.Fatalf("short string aliased caller buffer: %q", s.StringOf(ls))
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
