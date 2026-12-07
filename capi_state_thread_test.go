package moelua_test

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yuchanns/moelua"
)

func TestCAPIStateExtraSeedWarningsPanic(t *testing.T) {
	type hostCtx struct {
		tenant string
		calls  int
	}

	// Extra space via WithExtra and SetExtra.
	hc := &hostCtx{tenant: "alpha"}
	seed := moelua.MakeSeed()
	if seed == 0 {
		t.Fatalf("MakeSeed returned 0")
	}

	var warnBuf strings.Builder
	var warnEvents []string
	s := moelua.New(
		moelua.WithExtra(hc),
		moelua.WithSeed(seed),
		moelua.WithWarnFunc(func(msg string, toCont bool) {
			warnEvents = append(warnEvents, fmt.Sprintf("%q:%v", msg, toCont))
			warnBuf.WriteString(msg)
			if !toCont {
				warnBuf.WriteByte('\n')
			}
		}),
	)
	defer s.Close()

	if moelua.VersionMajor != "5" || moelua.VersionMinor != "5" || moelua.VersionRelease != "1" ||
		moelua.VersionNum != 505 || moelua.VersionReleaseNum != 50501 ||
		moelua.Version != "Lua 5.5" || moelua.Release != "Lua 5.5.1" || s.Version() != 505 {
		t.Fatalf("version metadata mismatch: %s / %s / %v", moelua.Version, moelua.Release, s.Version())
	}

	if got, ok := s.Extra[*hostCtx](); !ok || got != hc {
		t.Fatalf("Extra[*hostCtx] = (%v, %v), want (%v, true)", got, ok, hc)
	}
	if _, ok := s.Extra[string](); ok {
		t.Fatalf("Extra[string] unexpectedly matched *hostCtx")
	}
	s.SetExtra("replaced")
	if got, ok := s.Extra[string](); !ok || got != "replaced" {
		t.Fatalf("Extra[string] after SetExtra = (%q, %v)", got, ok)
	}
	s.SetExtra(nil)
	if _, ok := s.Extra[string](); ok {
		t.Fatalf("Extra after SetExtra(nil) should return false")
	}

	if s.Seed() != seed {
		t.Fatalf("Seed() = %#x, want %#x", s.Seed(), seed)
	}
	// Populate tables/strings, change seed, and confirm lookups remain intact after rehash.
	if _, err := s.DoString(`
		m = {}
		for i = 1, 64 do
			m["key_" .. i] = i * 3
		end
	`); err != nil {
		t.Fatalf("populate map: %v", err)
	}
	newSeed := seed ^ 0x9e3779b9
	if newSeed == 0 {
		newSeed = 1
	}
	s.SetSeed(newSeed)
	if s.Seed() != newSeed {
		t.Fatalf("Seed() after SetSeed = %#x, want %#x", s.Seed(), newSeed)
	}
	if _, err := s.DoString(`
		for i = 1, 64 do
			assert(m["key_" .. i] == i * 3)
		end
	`); err != nil {
		t.Fatalf("lookup after SetSeed failed: %v", err)
	}

	// Streaming Warning and WarnFunc getter/setter.
	if s.WarnFunc() == nil {
		t.Fatalf("WarnFunc() should be non-nil")
	}
	s.Warning("part1-", true)
	s.Warning("part2", false)
	if _, err := s.DoString(`warn("from-", "lua")`); err != nil {
		t.Fatalf("warn() call failed: %v", err)
	}
	if !strings.Contains(warnBuf.String(), "part1-part2\n") || !strings.Contains(warnBuf.String(), "from-lua\n") {
		t.Fatalf("unexpected warn buffer: %q (events=%v)", warnBuf.String(), warnEvents)
	}

	// Default stderr writer with @off / @on / SetWarnings.
	var errOut bytes.Buffer
	s.SetWarnFunc(nil)
	s.SetErrorOutput(&errOut)
	s.SetWarnings(false)
	s.Warning("silenced", false)
	if errOut.Len() != 0 {
		t.Fatalf("expected silenced warning, got %q", errOut.String())
	}
	s.SetWarnings(true)
	s.Warning("visible", false)
	if !strings.Contains(errOut.String(), "visible") {
		t.Fatalf("expected visible warning in errOut, got %q", errOut.String())
	}
	errOut.Reset()
	s.Warning("@off", false)
	s.Warning("muted-by-ctrl", false)
	s.Warning("@on", false)
	s.Warning("resumed", false)
	if strings.Contains(errOut.String(), "muted-by-ctrl") || !strings.Contains(errOut.String(), "resumed") {
		t.Fatalf("control @off/@on mismatch: %q", errOut.String())
	}

	// SetAtPanic: returns previous handler and fires on unprotected error.
	var panicMsgs []string
	prev := s.SetAtPanic(func(st *moelua.State, err error) {
		panicMsgs = append(panicMsgs, err.Error())
	})
	if prev != nil {
		t.Fatalf("expected initial SetAtPanic previous handler to be nil")
	}
	if _, err := s.DoString(`error("unprotected-boom", 0)`); err == nil {
		t.Fatalf("expected error from DoString")
	}
	if len(panicMsgs) != 1 || panicMsgs[0] != "unprotected-boom" {
		t.Fatalf("AtPanic observed %v, want [unprotected-boom]", panicMsgs)
	}
	// Protected pcall must NOT trigger AtPanic.
	if _, err := s.DoString(`local ok = pcall(error, "caught"); assert(not ok)`); err != nil {
		t.Fatalf("pcall failed: %v", err)
	}
	if len(panicMsgs) != 1 {
		t.Fatalf("protected pcall triggered AtPanic: %v", panicMsgs)
	}
	// Replacing returns previous handler; clearing to nil stops notifications.
	prev2 := s.SetAtPanic(nil)
	if prev2 == nil {
		t.Fatalf("expected non-nil previous panic handler")
	}
	if _, err := s.DoString(`error("no-hook", 0)`); err == nil {
		t.Fatalf("expected error")
	}
	if len(panicMsgs) != 1 {
		t.Fatalf("cleared AtPanic still fired: %v", panicMsgs)
	}
}

func TestCAPIStateOwnsCheckStackToPointer(t *testing.T) {
	s1 := moelua.New()
	defer s1.Close()
	s2 := moelua.New()
	defer s2.Close()

	if !s1.CheckStack(64) {
		t.Fatalf("CheckStack(64) returned false")
	}
	if s1.CheckStack(1 << 28) {
		t.Fatalf("CheckStack(huge) unexpectedly returned true")
	}

	// Primitives (except None) are valid in any State; None is rejected; Arena objects only in their owning State.
	if s1.Owns(moelua.None()) {
		t.Fatalf("s1.Owns(None()) = true, want false")
	}
	for _, prim := range []moelua.Value{
		moelua.Nil(), moelua.Bool(false), moelua.Bool(true),
		moelua.Int(42), moelua.Float(3.5), moelua.LightUserdata(0x1234),
	} {
		if !s1.Owns(prim) {
			t.Fatalf("s1.Owns(%v) = false, want true", prim)
		}
	}
	tbl1, err := s1.NewTable(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !s1.Owns(tbl1.Value()) {
		t.Fatalf("s1.Owns(tbl1) = false")
	}
	// Cross-State large table ref is rejected by Owns when outside s2's arena or mismatched.
	var bigObjs []moelua.Handle
	for range 64 {
		tt, err := s1.NewTable(0, 1)
		if err != nil {
			t.Fatal(err)
		}
		bigObjs = append(bigObjs, s1.Pin(tt.Value()))
	}
	defer func() {
		for i := range bigObjs {
			bigObjs[i].Release()
		}
	}()
	if s2.Owns(bigObjs[len(bigObjs)-1].Value()) {
		t.Fatalf("s2.Owns unexpectedly accepted object beyond s2 arena")
	}

	// ToPointer semantics: 0 for nil/none/bool/number; non-zero and matching string.format("%p") for objects.
	for _, zeroVal := range []moelua.Value{moelua.None(), moelua.Nil(), moelua.Bool(true), moelua.Int(1), moelua.Float(1.5)} {
		if ptr := s1.ToPointer(zeroVal); ptr != 0 {
			t.Fatalf("ToPointer(%v) = %#x, want 0", zeroVal, ptr)
		}
	}
	strVal, err := s1.String("topointer-string-test-value-longer-than-40-bytes-0123456789")
	if err != nil {
		t.Fatal(err)
	}
	udVal, err := s1.NewUserdata("payload")
	if err != nil {
		t.Fatal(err)
	}
	fnVal, err := s1.NewFunc1("tp_fn", func(*moelua.State, []moelua.Value) (moelua.Value, error) { return moelua.Nil(), nil })
	if err != nil {
		t.Fatal(err)
	}
	thVal, err := s1.NewThread()
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[uintptr]bool)
	for _, obj := range []moelua.Value{tbl1.Value(), strVal, udVal, fnVal, thVal.Value(), moelua.LightUserdata(0xbeef)} {
		p := s1.ToPointer(obj)
		if p == 0 {
			t.Fatalf("ToPointer(%v) = 0, want non-zero", obj.TypeName())
		}
		if seen[p] {
			t.Fatalf("duplicate ToPointer address %#x", p)
		}
		seen[p] = true
	}

	// Verify exact match with Lua string.format("%p", x).
	if err := s1.SetGlobal("probe_tbl", tbl1.Value()); err != nil {
		t.Fatal(err)
	}
	res, err := s1.DoString(`return string.format("%p", probe_tbl)`)
	if err != nil {
		t.Fatal(err)
	}
	gotFmt, _ := s1.ToString(res[0])
	wantFmt := fmt.Sprintf("0x%x", s1.ToPointer(tbl1.Value()))
	if gotFmt != wantFmt {
		t.Fatalf("string.format('%%p') = %q, ToPointer = %q", gotFmt, wantFmt)
	}
}

func TestCAPIThreadLifecycleAndReuse(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	mainTh := s.MainThread()
	if mainTh.IsZero() {
		t.Fatalf("MainThread() is zero")
	}
	if cur := s.CurrentThread(); cur.Value() != mainTh.Value() {
		t.Fatalf("outside coroutine CurrentThread() != MainThread()")
	}
	if mainTh.IsYieldable() {
		t.Fatalf("main thread should not be yieldable")
	}

	// NewThread() with no entry starts in ThreadOK ("dead" in coroutine.status) and supports Call directly.
	th, err := s.NewThread()
	if err != nil {
		t.Fatalf("NewThread(): %v", err)
	}
	pin := s.Pin(th.Value())
	defer pin.Release()

	if th.Status() != moelua.ThreadOK || th.StatusString() != "dead" {
		t.Fatalf("fresh empty thread status = (%v, %q), want (ThreadOK, dead)", th.Status(), th.StatusString())
	}
	if !th.CheckStack(32) {
		t.Fatalf("th.CheckStack(32) failed")
	}

	fnRes, err := s.DoString(`return function(a, b) return a + b, a * b end`)
	if err != nil {
		t.Fatal(err)
	}
	callOut, err := th.Call(fnRes[0], moelua.Int(6), moelua.Int(7))
	if err != nil || len(callOut) != 2 {
		t.Fatalf("th.Call = (%v, %v)", callOut, err)
	}
	if v0, _ := callOut[0].Int(); v0 != 13 {
		t.Fatalf("callOut[0] = %d, want 13", v0)
	}
	if v1, _ := callOut[1].Int(); v1 != 42 {
		t.Fatalf("callOut[1] = %d, want 42", v1)
	}

	// Start + Resume with yields + Close running <close> + reuse.
	if err := s.RegisterFunc1("check_current_thread", func(cur *moelua.State, _ []moelua.Value) (moelua.Value, error) {
		return cur.CurrentThread().Value(), nil
	}); err != nil {
		t.Fatal(err)
	}
	coroFn, err := s.DoString(`
		close_count = 0
		return function(x)
			local g <close> = setmetatable({}, { __close = function() close_count = close_count + 1 end })
			local me = check_current_thread()
			local y = coroutine.yield(me, x + 1)
			return y * 2
		end
	`)
	if err != nil {
		t.Fatal(err)
	}
	if err := th.Start(coroFn[0]); err != nil {
		t.Fatalf("th.Start: %v", err)
	}
	if th.StatusString() != "suspended" {
		t.Fatalf("after Start status = %q, want suspended", th.StatusString())
	}
	r1, status, err := th.Resume(moelua.Int(10))
	if err != nil || status != moelua.ThreadSuspended || len(r1) != 2 {
		t.Fatalf("Resume 1 = (%v, %v, %v)", r1, status, err)
	}
	if r1[0] != th.Value() {
		t.Fatalf("CurrentThread inside coroutine did not match th")
	}
	if v, _ := r1[1].Int(); v != 11 {
		t.Fatalf("yielded value = %d, want 11", v)
	}
	if th.StackDepth() < 1 || !th.HasStack(0) {
		t.Fatalf("suspended thread should have active stack frame")
	}
	if err := th.Close(); err != nil {
		t.Fatalf("th.Close: %v", err)
	}
	if th.Status() != moelua.ThreadOK || th.StatusString() != "dead" {
		t.Fatalf("after Close status = (%v, %q), want (ThreadOK, dead)", th.Status(), th.StatusString())
	}
	cc, err := s.GetGlobal("close_count")
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := cc.Int(); n != 1 {
		t.Fatalf("close_count = %d, want 1", n)
	}

	// Reuse the closed thread cleanly via Start + Resume through completion.
	if err := th.Start(coroFn[0]); err != nil {
		t.Fatalf("reuse th.Start: %v", err)
	}
	if _, st, err := th.Resume(moelua.Int(20)); err != nil || st != moelua.ThreadSuspended {
		t.Fatalf("reuse Resume 1: status=%v err=%v", st, err)
	}
	r2, st, err := th.Resume(moelua.Int(21))
	if err != nil || st != moelua.ThreadDead || len(r2) != 1 {
		t.Fatalf("reuse Resume 2: res=%v status=%v err=%v", r2, st, err)
	}
	if v, _ := r2[0].Int(); v != 42 {
		t.Fatalf("reuse result = %d, want 42", v)
	}
	if th.Status() != moelua.ThreadDead {
		t.Fatalf("completed thread status = %v, want ThreadDead", th.Status())
	}
	// Close a dead thread resets it back to reusable ThreadOK.
	if err := th.Close(); err != nil {
		t.Fatalf("Close dead thread: %v", err)
	}
	if th.Status() != moelua.ThreadOK {
		t.Fatalf("after Close(dead) status = %v, want ThreadOK", th.Status())
	}

	// Erroring coroutine: Close returns the thread's original error (matching lua_closethread)
	// while still resetting status to reusable ThreadOK.
	errFn, err := s.DoString(`return function() error("coro-err", 0) end`)
	if err != nil {
		t.Fatal(err)
	}
	if err := th.Start(errFn[0]); err != nil {
		t.Fatal(err)
	}
	if _, _, err := th.Resume(); err == nil || err.Error() != "coro-err" {
		t.Fatalf("expected coro-err, got %v", err)
	}
	if err := th.Close(); err == nil || err.Error() != "coro-err" {
		t.Fatalf("Close errored thread = %v, want coro-err", err)
	}
	if th.Status() != moelua.ThreadOK {
		t.Fatalf("after Close(errored) status = %v, want ThreadOK", th.Status())
	}
	if err := th.Close(); err != nil {
		t.Fatalf("second Close after reset = %v, want nil", err)
	}
}

func TestCAPIMultiCoreIndependentStatesRace(t *testing.T) {
	tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
		_, err := s.DoString(`
			function compute(id, n)
				local acc = id
				local t = {}
				for i = 1, n do
					t["k" .. i] = i + id
					acc = acc + t["k" .. i]
				end
				warn("done-" .. id)
				return acc
			end
		`)
		return err
	}, moelua.WithLibs(moelua.LibSafe))
	if err != nil {
		t.Fatalf("NewTemplate: %v", err)
	}

	const workers = 16
	const iters = 8
	var wg sync.WaitGroup
	var totalWarns atomic.Int64
	errCh := make(chan error, workers)

	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for it := range iters {
				seed := moelua.MakeSeed()
				var localWarn string
				var allocCount int
				var s *moelua.State
				if (id+it)%2 == 0 {
					s = tmpl.NewState(
						moelua.WithSeed(seed),
						moelua.WithExtra(id*100+it),
						moelua.WithWarnFunc(func(msg string, _ bool) {
							localWarn += msg
							totalWarns.Add(1)
						}),
						moelua.WithAllocHook(func(_, _ int64) bool {
							allocCount++
							return true
						}),
					)
				} else {
					s = moelua.New(
						moelua.WithLibs(moelua.LibSafe),
						moelua.WithSeed(seed),
						moelua.WithExtra(id*100+it),
						moelua.WithWarnFunc(func(msg string, _ bool) {
							localWarn += msg
							totalWarns.Add(1)
						}),
					)
					if _, err := s.DoString(`function compute(id, n) local acc = id; for i = 1, n do acc = acc + i + id end; warn("done-" .. id); return acc end`); err != nil {
						s.Close()
						errCh <- err
						return
					}
				}
				ext, ok := s.Extra[int]()
				if !ok || ext != id*100+it {
					s.Close()
					errCh <- errors.New("extra space mismatch")
					return
				}
				fn, err := s.GetGlobal("compute")
				if err != nil {
					s.Close()
					errCh <- err
					return
				}
				out, err := s.Call1(fn, moelua.Int(int64(id)), moelua.Int(25))
				if err != nil {
					s.Close()
					errCh <- err
					return
				}
				want := int64(id + 25*26/2 + 25*id)
				if got, ok := out.Int(); !ok || got != want {
					s.Close()
					errCh <- fmt.Errorf("worker %d: got %d want %d", id, got, want)
					return
				}
				if localWarn != fmt.Sprintf("done-%d", id) {
					s.Close()
					errCh <- fmt.Errorf("worker %d: warn=%q", id, localWarn)
					return
				}
				s.Close()
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if totalWarns.Load() != workers*iters {
		t.Fatalf("totalWarns = %d, want %d", totalWarns.Load(), workers*iters)
	}
}
