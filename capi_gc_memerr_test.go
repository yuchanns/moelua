package moelua_test

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yuchanns/moelua"
)

func TestCAPIGCOpsModesAndParams(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// Initial GC state: running, incremental mode.
	if !s.GCIsRunning() {
		t.Fatalf("expected GC running initially")
	}
	if mode := s.GCMode(); mode != moelua.GCModeIncremental {
		t.Fatalf("initial GCMode = %v, want GCModeIncremental", mode)
	}

	// GCStop / GCRestart.
	s.GCStop()
	if s.GCIsRunning() {
		t.Fatalf("expected GC stopped after GCStop()")
	}
	s.GCRestart()
	if !s.GCIsRunning() {
		t.Fatalf("expected GC running after GCRestart()")
	}

	// GCCount returns (kb, remBytes) consistent with MemoryUsage().
	kb, rem := s.GCCount()
	if kb < 0 || rem < 0 || rem >= 1024 {
		t.Fatalf("GCCount() = (%d, %d), invalid range", kb, rem)
	}
	totalFromCount := int64(kb)*1024 + int64(rem)
	if usage := s.MemoryUsage(); totalFromCount != usage {
		t.Fatalf("GCCount total %d != MemoryUsage %d", totalFromCount, usage)
	}

	// Switch between Incremental and Generational modes and run GCStep + GCCollect.
	prev := s.SetGCMode(moelua.GCModeGenerational)
	if prev != moelua.GCModeIncremental || s.GCMode() != moelua.GCModeGenerational {
		t.Fatalf("SetGCMode(Gen) = prev %v, now %v", prev, s.GCMode())
	}
	if _, err := s.DoString(`local t = {}; for i = 1, 500 do t[i] = {i, "x" .. i} end`); err != nil {
		t.Fatal(err)
	}
	_ = s.GCStep(1024)
	s.GCCollect()

	prev2 := s.SetGCMode(moelua.GCModeIncremental)
	if prev2 != moelua.GCModeGenerational || s.GCMode() != moelua.GCModeIncremental {
		t.Fatalf("SetGCMode(Inc) = prev %v, now %v", prev2, s.GCMode())
	}
	// Run incremental steps until a full cycle finishes.
	finished := false
	for range 1000 {
		if s.GCStep(4096) {
			finished = true
			break
		}
	}
	if !finished {
		t.Fatalf("expected GCStep to complete an incremental GC cycle")
	}

	// All 6 Lua 5.5 GCParamKind get/set round-trips.
	params := []struct {
		p      moelua.GCParamKind
		newVal int
	}{
		{moelua.GCParamMinorMul, 25},
		{moelua.GCParamMajorMinor, 120},
		{moelua.GCParamMinorMajor, 80},
		{moelua.GCParamPause, 220},
		{moelua.GCParamStepMul, 250},
		{moelua.GCParamStepSize, 14},
	}
	for _, tc := range params {
		old := s.GCParam(tc.p)
		if old < 0 {
			t.Fatalf("GCParam(%v) = %d, want >= 0", tc.p, old)
		}
		ret := s.SetGCParam(tc.p, tc.newVal)
		if ret != old {
			t.Fatalf("SetGCParam(%v, %d) returned %d, want previous %d", tc.p, tc.newVal, ret, old)
		}
		// Lua 5.5 encodes GC params as 8-bit floating bytes (luaO_codeparam), so round-tripped
		// values may be quantized closely to tc.newVal; restoring old returns the exact prior value.
		cur := s.GCParam(tc.p)
		if cur <= 0 || cur < tc.newVal-8 || cur > tc.newVal+8 {
			t.Fatalf("GCParam(%v) after set(%d) = %d, outside quantized range", tc.p, tc.newVal, cur)
		}
		// Restore original.
		if prevSet := s.SetGCParam(tc.p, old); prevSet != cur {
			t.Fatalf("restore SetGCParam(%v, %d) returned %d, want %d", tc.p, old, prevSet, cur)
		}
		if restored := s.GCParam(tc.p); restored != old {
			t.Fatalf("GCParam(%v) after restore = %d, want %d", tc.p, restored, old)
		}
	}
}

func TestCAPIWarnFuncAndWarning(t *testing.T) {
	type warnEvt struct {
		msg    string
		toCont bool
	}
	var events []warnEvt
	hook := func(msg string, toCont bool) {
		events = append(events, warnEvt{msg: msg, toCont: toCont})
	}

	s := moelua.New(moelua.WithWarnFunc(hook))
	defer s.Close()

	// 1. Direct Warning with toCont continuation chunks and control messages.
	s.Warning("@on", false)
	s.Warning("part1-", true)
	s.Warning("part2", false)
	if len(events) != 3 || events[0].msg != "@on" || events[1].msg != "part1-" || !events[1].toCont || events[2].msg != "part2" || events[2].toCont {
		t.Fatalf("unexpected direct Warning events: %+v", events)
	}

	// 2. Lua warn() dispatches to the same WarnFunc with exact toCont semantics.
	events = nil
	if _, err := s.DoString(`warn("hello ", "world"); warn("@off"); warn("still-delivered-to-host-hook")`); err != nil {
		t.Fatal(err)
	}
	if len(events) < 4 || events[0] != (warnEvt{"hello ", true}) || events[1] != (warnEvt{"world", false}) || events[2] != (warnEvt{"@off", false}) {
		t.Fatalf("unexpected Lua warn() events: %+v", events)
	}

	// 3. __gc finalizer error emits a warning through the installed WarnFunc.
	events = nil
	if _, err := s.DoString(`
		do
			local _ = setmetatable({}, { __gc = function() error("finalizer-oops") end })
		end
		collectgarbage("collect")
	`); err != nil {
		t.Fatal(err)
	}
	var joined strings.Builder
	for _, ev := range events {
		joined.WriteString(ev.msg)
	}
	if !strings.Contains(joined.String(), "finalizer-oops") {
		t.Fatalf("expected __gc error warning via WarnFunc, got %q (%+v)", joined.String(), events)
	}

	// 4. SetWarnFunc replaces and clears hook cleanly.
	var second []string
	s.SetWarnFunc(func(msg string, _ bool) { second = append(second, msg) })
	s.Warning("replaced", false)
	if len(second) != 1 || second[0] != "replaced" {
		t.Fatalf("SetWarnFunc replacement failed: %v", second)
	}
	s.SetWarnFunc(nil)
	s.Warning("back-to-default", false)
}

func TestCAPIAllocHookDeterministicMemErrInjection(t *testing.T) {
	// Mirrors PUC-Rio third_party/lua/testes/memerr.lua:
	// deterministically fail the N-th allocation (for N = 1..maxStep) across core
	// VM/C API operations and assert:
	//   1. No panic, no crash, error is ErrMem when refused.
	//   2. External string release callbacks fire EXACTLY once per string (no leaks, no double-free).
	//   3. After removing AllocHook, the State remains healthy and fully usable.
	s := moelua.New(moelua.WithMemoryLimit(16 << 20))
	defer s.Close()

	if s.MemoryLimit() != 16<<20 {
		t.Fatalf("MemoryLimit() = %d, want %d", s.MemoryLimit(), 16<<20)
	}
	if s.AllocHook() != nil {
		t.Fatalf("expected nil initial AllocHook")
	}

	var calls atomic.Int64
	var failAt atomic.Int64
	hook := func(oldBytes, newBytes int64) bool {
		if newBytes <= oldBytes {
			return true
		}
		n := calls.Add(1)
		limit := failAt.Load()
		return limit <= 0 || n < limit
	}

	// Verify WithAllocHook option works on fresh State.
	var initHits atomic.Int64
	sOpt := moelua.New(moelua.WithAllocHook(func(_, _ int64) bool {
		initHits.Add(1)
		return true
	}))
	if sOpt.AllocHook() == nil {
		sOpt.Close()
		t.Fatalf("WithAllocHook did not install AllocHook")
	}
	_, _ = sOpt.DoString(`local t = {1, 2, 3}; return #t`)
	sOpt.Close()
	if initHits.Load() == 0 {
		t.Fatalf("WithAllocHook was never invoked")
	}

	s.SetAllocHook(hook)
	if s.AllocHook() == nil {
		t.Fatalf("AllocHook() returned nil after SetAllocHook")
	}

	workloads := []struct {
		name string
		run  func(st *moelua.State, step int) error
	}{
		{
			name: "lua_tables_closures_strings",
			run: func(st *moelua.State, step int) error {
				_, err := st.DoString(fmt.Sprintf(`
					local t = {}
					for i = 1, 12 do
						t[i] = string.rep("k%d_", 6) .. i
					end
					local fn = function(x) return t[1] .. tostring(x) end
					return fn(%d)
				`, step, step))
				return err
			},
		},
		{
			name: "external_strings_and_buffer",
			run: func(st *moelua.State, step int) error {
				var relShort, relLong atomic.Int64
				_, err1 := st.TryExternalString([]byte(fmt.Sprintf("short-%d", step)), func() { relShort.Add(1) })
				if relShort.Load() != 1 {
					return fmt.Errorf("short external string release count = %d (err=%v)", relShort.Load(), err1)
				}
				if err1 != nil {
					return err1
				}

				longBuf := []byte(strings.Repeat(fmt.Sprintf("L%02d_", step), 16))
				vLong, err2 := st.TryExternalString(longBuf, func() { relLong.Add(1) })
				if err2 != nil {
					if relLong.Load() != 1 {
						return fmt.Errorf("failed long external string release count = %d", relLong.Load())
					}
					return err2
				}
				pin := st.Pin(vLong)
				defer pin.Release()

				b, err3 := st.TryNewBufferSize(64)
				if err3 != nil {
					return err3
				}
				if err := b.AddString(strings.Repeat("buf", 30)); err != nil {
					return err
				}
				if _, err := b.TryResult(); err != nil {
					return err
				}
				return nil
			},
		},
		{
			name: "userdata_closure_and_coroutine",
			run: func(st *moelua.State, _ int) error {
				u, _, err := st.TryNewUserdataBytes(96, 2)
				if err != nil {
					return err
				}
				fn, err := st.TryNewClosure1("c", func(cur *moelua.State, _ []moelua.Value) (moelua.Value, error) {
					return cur.ClosureUpvalue(1), nil
				}, u)
				if err != nil {
					return err
				}
				th, err := st.NewThread(fn)
				if err != nil {
					return err
				}
				_, _, err = th.Resume()
				return err
			},
		},
	}

	for _, wl := range workloads {
		t.Run(wl.name, func(t *testing.T) {
			// Measure baseline allocations for this workload first so we deterministically
			// sweep every allocation point from 1 through completion.
			calls.Store(0)
			failAt.Store(0)
			if err := wl.run(s, 0); err != nil {
				t.Fatalf("baseline %s failed: %v", wl.name, err)
			}
			maxSteps := int(calls.Load()) + 4
			if maxSteps < 20 {
				maxSteps = 20
			}

			sawSuccess := false
			sawMemErr := false
			for step := 1; step <= maxSteps; step++ {
				calls.Store(0)
				failAt.Store(int64(step))
				err := wl.run(s, step)
				if err == nil {
					sawSuccess = true
					break
				}
				if !moelua.IsMemoryError(err) {
					t.Fatalf("step %d: expected memory error, got kind=%v err=%v", step, moelua.ErrorKindOf(err), err)
				}
				sawMemErr = true
			}
			// Disable hook and confirm state is clean and completely usable.
			failAt.Store(0)
			s.GCCollect()
			res, err := s.DoString(`return 20 + 22`)
			if err != nil || len(res) != 1 || res[0].Int() != 42 {
				t.Fatalf("State corrupted after %s memerr sweep: res=%v err=%v", wl.name, res, err)
			}
			if !sawMemErr || !sawSuccess {
				t.Fatalf("%s sweep incomplete: sawMemErr=%v sawSuccess=%v", wl.name, sawMemErr, sawSuccess)
			}
		})
	}
}
