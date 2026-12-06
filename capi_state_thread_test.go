package moelua_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/yuchanns/moelua"
)

func TestCAPIVersionAndTypes(t *testing.T) {
	if moelua.VersionMajor != "5" || moelua.VersionMinor != "5" || moelua.VersionRelease != "1" {
		t.Fatalf("unexpected version parts: %s.%s.%s", moelua.VersionMajor, moelua.VersionMinor, moelua.VersionRelease)
	}
	if moelua.VersionNum != 505 || moelua.VersionReleaseNum != 50501 {
		t.Fatalf("unexpected numeric versions: %d / %d", moelua.VersionNum, moelua.VersionReleaseNum)
	}
	if moelua.Version != "Lua 5.5" || moelua.Release != "Lua 5.5.1" {
		t.Fatalf("unexpected version strings: %q / %q", moelua.Version, moelua.Release)
	}

	s := moelua.New()
	defer s.Close()

	if got := s.Version(); got != float64(moelua.VersionNum) {
		t.Fatalf("State.Version() = %v, want %v", got, float64(moelua.VersionNum))
	}
	if err := s.CheckVersion(); err != nil {
		t.Fatalf("State.CheckVersion() failed: %v", err)
	}

	// Verify TypeNone and every ValueType name.
	if moelua.TypeNone != -1 {
		t.Fatalf("TypeNone = %d, want -1", moelua.TypeNone)
	}
	none := moelua.None()
	if !none.IsNone() || none.Type() != moelua.TypeNone || none.TypeName() != "no value" {
		t.Fatalf("None() = (isNone=%v, type=%v, name=%q)", none.IsNone(), none.Type(), none.TypeName())
	}

	wantNames := map[moelua.ValueType]string{
		moelua.TypeNone:          "no value",
		moelua.TypeNil:           "nil",
		moelua.TypeBoolean:       "boolean",
		moelua.TypeLightUserdata: "userdata",
		moelua.TypeNumber:        "number",
		moelua.TypeString:        "string",
		moelua.TypeTable:         "table",
		moelua.TypeFunction:      "function",
		moelua.TypeUserdata:      "userdata",
		moelua.TypeThread:        "thread",
	}
	for tp, want := range wantNames {
		if got := s.TypeName(tp); got != want {
			t.Fatalf("TypeName(%v) = %q, want %q", tp, got, want)
		}
	}

	// Closed state CheckVersion returns ErrStateClosed.
	if err := s.Close(); err != nil {
		t.Fatalf("State.Close() failed: %v", err)
	}
	if err := s.CheckVersion(); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("closed CheckVersion() = %v, want ErrStateClosed", err)
	}
}

func TestCAPIStateCloserAndStructuredLuaError(t *testing.T) {
	// State implements io.Closer.
	var closer io.Closer = moelua.New()
	if err := closer.Close(); err != nil {
		t.Fatalf("io.Closer.Close() = %v", err)
	}
	// Idempotent second close.
	if err := closer.Close(); err != nil {
		t.Fatalf("second Close() = %v", err)
	}

	s := moelua.New()
	defer s.Close()

	// 1. Runtime error with string value.
	_, err := s.DoString(`error("boom-runtime", 0)`)
	le, ok := errors.AsType[*moelua.LuaError](err)
	if !ok {
		t.Fatalf("expected *moelua.LuaError, got %T (%v)", err, err)
	}
	if le.Kind != moelua.ErrRun || moelua.ErrorKindOf(err) != moelua.ErrRun {
		t.Fatalf("Kind = %v / ErrorKindOf = %v, want ErrRun", le.Kind, moelua.ErrorKindOf(err))
	}
	if le.Message != "boom-runtime" || le.Error() != "boom-runtime" {
		t.Fatalf("Message = %q, want boom-runtime", le.Message)
	}
	ev, hasVal := moelua.ErrorValue(err)
	if !hasVal || !ev.IsString() {
		t.Fatalf("ErrorValue = (%v, %v), want string", ev, hasVal)
	}
	if sv, sok := s.ToString(ev); !sok || sv != "boom-runtime" {
		t.Fatalf("ToString(ErrorValue) = (%q, %v)", sv, sok)
	}

	// 2. Arbitrary table error value via Lua error({...}) and Go RaiseValue.
	_, err = s.DoString(`error({ code = 503, tag = "overloaded" })`)
	le, ok = errors.AsType[*moelua.LuaError](err)
	if !ok || le.Kind != moelua.ErrRun {
		t.Fatalf("table error: ok=%v le=%+v", ok, le)
	}
	ev, hasVal = moelua.ErrorValue(err)
	if !hasVal || !ev.IsTable() {
		t.Fatalf("expected table ErrorValue, got (%v, %v)", ev, hasVal)
	}
	errTbl := s.TableOf(ev)
	if errTbl.GetString("code").Int() != 503 {
		t.Fatalf("error table code = %v, want 503", errTbl.GetString("code"))
	}

	// 3. Syntax error classification.
	_, synErr := s.LoadString(`local x = (`)
	if !moelua.IsSyntaxError(synErr) || moelua.ErrorKindOf(synErr) != moelua.ErrSyntax {
		t.Fatalf("expected ErrSyntax, got kind=%v err=%v", moelua.ErrorKindOf(synErr), synErr)
	}
	if le, ok := errors.AsType[*moelua.LuaError](synErr); !ok || le.Kind != moelua.ErrSyntax {
		t.Fatalf("expected *LuaError{Kind: ErrSyntax}, got ok=%v le=%+v", ok, le)
	}

	// 4. Memory error classification.
	sMem := moelua.New(moelua.WithMemoryLimit(4096))
	defer sMem.Close()
	_, memErr := sMem.TryString(strings.Repeat("x", 16384))
	if !moelua.IsMemoryError(memErr) || moelua.ErrorKindOf(memErr) != moelua.ErrMem {
		t.Fatalf("expected ErrMem, got kind=%v err=%v", moelua.ErrorKindOf(memErr), memErr)
	}

	// 5. Context error classification & Unwrap.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sCtx := moelua.New(moelua.WithContext(ctx))
	defer sCtx.Close()
	_, ctxErr := sCtx.DoString(`for i = 1, 1e6 do end`)
	if !moelua.IsContextError(ctxErr) || !errors.Is(ctxErr, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", ctxErr)
	}
	if moelua.ErrorKindOf(nil) != moelua.ErrOK {
		t.Fatalf("ErrorKindOf(nil) = %v, want ErrOK", moelua.ErrorKindOf(nil))
	}
}

func TestCAPIWithSeedAndFrozenStringIsolation(t *testing.T) {
	seed1 := moelua.MakeSeed()
	seed2 := seed1 ^ 0x9e3779b9
	if seed2 == seed1 {
		seed2 = seed1 + 1
	}

	for _, seed := range []uint32{0, 1, seed1, seed2, 0xffffffff} {
		s := moelua.New(moelua.WithSeed(seed))
		res, err := s.DoString(`
			-- Frozen stdlib keys must remain accessible under arbitrary per-State seeds.
			assert(type(math.sin) == "function")
			assert(type(string.format) == "function")
			assert(type(table.concat) == "function")
			assert(_VERSION == "Lua 5.5")

			-- Dynamic short & long strings must hash and compare consistently.
			local t = {}
			local longA = string.rep("seed-long-key-", 5) .. "A"
			local longB = string.rep("seed-long-key-", 5) .. "B"
			t["alpha"] = 1
			t["math"] = 2 -- collides lexically with frozen stdlib string
			t[longA] = 3
			t[longB] = 4
			assert(t["alpha"] == 1)
			assert(t["math"] == 2)
			assert(t[string.rep("seed-long-key-", 5) .. "A"] == 3)
			assert(t[string.rep("seed-long-key-", 5) .. "B"] == 4)
			return t["math"] + t[longA] + t[longB]
		`)
		if err != nil {
			s.Close()
			t.Fatalf("seed %#x failed: %v", seed, err)
		}
		if len(res) != 1 || res[0].Int() != 9 {
			s.Close()
			t.Fatalf("seed %#x unexpected result: %v", seed, res)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("seed %#x Close failed: %v", seed, err)
		}
	}
}

func TestCAPIExtraSpace(t *testing.T) {
	type hostCtx struct {
		tenant string
		reqID  int64
	}

	s1 := moelua.New()
	defer s1.Close()
	s2 := moelua.New()
	defer s2.Close()

	if _, ok := s1.Extra[*hostCtx](); ok {
		t.Fatalf("expected no extra initially")
	}

	hc := new(hostCtx{tenant: "acme", reqID: 77})
	s1.SetExtra(hc)

	got, ok := s1.Extra[*hostCtx]()
	if !ok || got != hc || got.tenant != "acme" || got.reqID != 77 {
		t.Fatalf("Extra[*hostCtx]() = (%v, %v), want %+v", got, ok, hc)
	}
	if _, ok := s1.Extra[string](); ok {
		t.Fatalf("Extra[string]() should return false for *hostCtx payload")
	}
	if _, ok := s2.Extra[*hostCtx](); ok {
		t.Fatalf("s2 must not see s1 extra space")
	}

	// Accessible inside Go callbacks invoked from Lua.
	if err := s1.RegisterFunc1("get_tenant", func(st *moelua.State, _ []moelua.Value) (moelua.Value, error) {
		ctx, ok := st.Extra[*hostCtx]()
		if !ok {
			return moelua.Nil(), errors.New("missing extra")
		}
		return st.String(ctx.tenant), nil
	}); err != nil {
		t.Fatal(err)
	}
	res, err := s1.DoString(`return get_tenant()`)
	if err != nil {
		t.Fatal(err)
	}
	if str, ok := s1.ToString(res[0]); !ok || str != "acme" {
		t.Fatalf("get_tenant() = (%q, %v), want acme", str, ok)
	}

	// Overwrite with nil clears extra.
	s1.SetExtra(nil)
	if _, ok := s1.Extra[*hostCtx](); ok {
		t.Fatalf("expected Extra to be cleared after SetExtra(nil)")
	}
}

func TestCAPIAtPanic(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	var panicCalls int
	var lastPanicErr error
	handler := func(st *moelua.State, err error) {
		if st != s {
			t.Errorf("AtPanic received unexpected State")
		}
		panicCalls++
		lastPanicErr = err
	}

	if prev := s.AtPanic(handler); prev != nil {
		t.Fatalf("expected initial AtPanic to be nil")
	}

	fn, err := s.LoadString(`error("unprotected-boom", 0)`)
	if err != nil {
		t.Fatal(err)
	}

	// Protected calls MUST NOT invoke AtPanic.
	_, perr := s.ProtectedCall(fn, moelua.Nil())
	if perr == nil {
		t.Fatalf("expected error from ProtectedCall")
	}
	if panicCalls != 0 {
		t.Fatalf("ProtectedCall triggered AtPanic %d times, want 0", panicCalls)
	}

	// Coroutine Resume is protected and MUST NOT invoke AtPanic.
	th, err := s.NewThread(fn)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, rerr := th.Resume(); rerr == nil {
		t.Fatalf("expected error from Resume")
	}
	if panicCalls != 0 {
		t.Fatalf("Thread.Resume triggered AtPanic %d times, want 0", panicCalls)
	}

	// Unprotected Call / Call1 MUST invoke AtPanic and still return the error cleanly.
	if _, cerr := s.Call(fn); cerr == nil {
		t.Fatalf("expected error from Call")
	}
	if panicCalls != 1 || lastPanicErr == nil || !strings.Contains(lastPanicErr.Error(), "unprotected-boom") {
		t.Fatalf("unprotected Call: panicCalls=%d err=%v", panicCalls, lastPanicErr)
	}

	if _, c1err := s.Call1(fn); c1err == nil {
		t.Fatalf("expected error from Call1")
	}
	if panicCalls != 2 {
		t.Fatalf("unprotected Call1: panicCalls=%d, want 2", panicCalls)
	}

	// Replacing AtPanic returns the previous callback and disables panic notifications when nil.
	prev := s.AtPanic(nil)
	if prev == nil {
		t.Fatalf("expected non-nil previous AtPanic handler")
	}
	if _, cerr := s.Call(fn); cerr == nil {
		t.Fatalf("expected error from Call after clearing AtPanic")
	}
	if panicCalls != 2 {
		t.Fatalf("cleared AtPanic still fired: panicCalls=%d", panicCalls)
	}
}

func TestCAPIThreadsMainCurrentResetAndResumeFrom(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// MainThread and CurrentThread on main.
	mainTh := s.MainThread()
	if mainTh == nil || !mainTh.Value().IsThread() {
		t.Fatalf("MainThread() = %v", mainTh)
	}
	curTh, isMain := s.CurrentThread()
	if !isMain || curTh == nil || !s.RawEqual(curTh.Value(), mainTh.Value()) {
		t.Fatalf("CurrentThread on main = (%v, %v)", curTh, isMain)
	}

	// NewThread() with 0 args creates an empty thread; TryNewThread matches.
	emptyTh, err := s.NewThread()
	if err != nil {
		t.Fatalf("NewThread() empty failed: %v", err)
	}
	if emptyTh.Status() != moelua.ThreadOK || !emptyTh.Value().IsThread() {
		t.Fatalf("empty thread status=%v val=%v", emptyTh.Status(), emptyTh.Value())
	}
	if s.RawEqual(emptyTh.Value(), mainTh.Value()) {
		t.Fatalf("empty thread must not equal main thread")
	}

	// CurrentThread inside coroutine returns that coroutine and isMain=false.
	var observedIsMain bool
	var observedSameAsCoro bool
	var targetCoroVal moelua.Value
	if err := s.RegisterFunc1("probe_thread", func(st *moelua.State, _ []moelua.Value) (moelua.Value, error) {
		ct, im := st.CurrentThread()
		observedIsMain = im
		observedSameAsCoro = ct != nil && st.RawEqual(ct.Value(), targetCoroVal)
		return moelua.Bool(!im && observedSameAsCoro), nil
	}); err != nil {
		t.Fatal(err)
	}

	fn, err := s.DoString(`
		closed_count = 0
		return function(fail)
			local _ <close> = setmetatable({}, {
				__close = function() closed_count = closed_count + 1 end
			})
			assert(probe_thread())
			local v = coroutine.yield("paused")
			if fail then
				error("coro-err", 0)
			end
			return v * 2
		end
	`)
	if err != nil {
		t.Fatal(err)
	}

	// ResumeFrom + normal completion.
	co, err := s.TryNewThread(fn[0])
	if err != nil {
		t.Fatal(err)
	}
	targetCoroVal = co.Value()
	out, st, err := co.ResumeFrom(s, moelua.Bool(false))
	if err != nil || st != moelua.ThreadSuspended || len(out) != 1 {
		t.Fatalf("ResumeFrom 1 = (%v, %v, %v)", out, st, err)
	}
	if observedIsMain || !observedSameAsCoro {
		t.Fatalf("CurrentThread inside coro mismatch: isMain=%v same=%v", observedIsMain, observedSameAsCoro)
	}
	out, st, err = co.Resume(moelua.Int(21))
	if err != nil || st != moelua.ThreadDead || len(out) != 1 || out[0].Int() != 42 {
		t.Fatalf("Resume 2 = (%v, %v, %v)", out, st, err)
	}

	// Reset on suspended coroutine closes <close> variables and clears thread state.
	co2, err := s.NewThread(fn[0])
	if err != nil {
		t.Fatal(err)
	}
	targetCoroVal = co2.Value()
	if _, st, err := co2.Resume(moelua.Bool(false)); err != nil || st != moelua.ThreadSuspended {
		t.Fatalf("co2 Resume 1: st=%v err=%v", st, err)
	}
	if err := co2.Reset(); err != nil {
		t.Fatalf("co2.Reset() failed: %v", err)
	}
	if cc, _ := s.GetGlobal("closed_count"); cc.Int() != 2 {
		t.Fatalf("expected closed_count=2 after Reset, got %v", cc)
	}

	// ResetFrom on errored coroutine returns the original error (matching lua_closethread)
	// and restores thread to clean non-error status.
	co3, err := s.NewThread(fn[0])
	if err != nil {
		t.Fatal(err)
	}
	targetCoroVal = co3.Value()
	if _, st, err := co3.Resume(moelua.Bool(true)); err != nil || st != moelua.ThreadSuspended {
		t.Fatalf("co3 Resume 1: st=%v err=%v", st, err)
	}
	if _, _, rerr := co3.Resume(); rerr == nil || !strings.Contains(rerr.Error(), "coro-err") {
		t.Fatalf("expected coro-err from co3 Resume 2, got %v", rerr)
	}
	if err := co3.ResetFrom(s); err == nil || !strings.Contains(err.Error(), "coro-err") {
		t.Fatalf("ResetFrom on errored thread should report original error, got %v", err)
	}
	if err := co3.ResetFrom(s); err != nil {
		t.Fatalf("second ResetFrom after clearing error should succeed, got %v", err)
	}
	if cc, _ := s.GetGlobal("closed_count"); cc.Int() != 3 {
		t.Fatalf("expected closed_count=3 after errored co3, got %v", cc)
	}
}

func TestCAPICheckStackOwnsAndMoveValues(t *testing.T) {
	s1 := moelua.New()
	defer s1.Close()
	s2 := moelua.New()
	defer s2.Close()

	// CheckStack normal & boundary cases.
	if !s1.CheckStack(0) || !s1.CheckStack(100) || !s1.CheckStack(4096) {
		t.Fatalf("CheckStack failed for reasonable sizes")
	}
	if s1.CheckStack(-1) {
		t.Fatalf("CheckStack(-1) should return false")
	}
	if s1.CheckStack(1 << 29) {
		t.Fatalf("CheckStack(huge) should return false")
	}

	// Owns distinguishes live VM objects vs unallocated/collected/kind-mismatched refs.
	for range 16 {
		_ = s1.NewTable(0, 1)
	}
	tbl1 := s1.NewTable(0, 1)
	_ = s1.SetGlobal("keep_tbl1", tbl1.Value())
	str1 := s1.String("owned-by-s1-unique-string-for-ownership-check")
	_ = s1.SetGlobal("keep_str1", str1)
	ephemeral := s1.NewTable(0, 1)

	for _, imm := range []moelua.Value{moelua.Nil(), moelua.Bool(true), moelua.Int(5), moelua.Float(1.5), moelua.LightUserdata(0x1234)} {
		if !s1.Owns(imm) || !s2.Owns(imm) {
			t.Fatalf("expected immediate %v to be owned by both states", imm)
		}
	}
	if !s1.Owns(tbl1.Value()) || !s1.Owns(str1) {
		t.Fatalf("s1 should own its own live GC objects")
	}
	if s2.Owns(tbl1.Value()) || s2.Owns(str1) {
		t.Fatalf("s2 must not claim ownership of unallocated refs from s1")
	}
	// Once ephemeral is swept by GC, s1 no longer owns it.
	s1.GCCollect()
	s1.GCCollect()
	if s1.Owns(ephemeral.Value()) {
		t.Fatalf("collected table must not be reported as owned")
	}

	// MoveValues within same VM succeeds; cross-VM MoveValues fails cleanly (matching lua_xmove).
	moved, err := s1.MoveValues(s1, moelua.Int(10), tbl1.Value(), str1)
	if err != nil || len(moved) != 3 || !s1.RawEqual(moved[1], tbl1.Value()) || !s1.RawEqual(moved[2], str1) {
		t.Fatalf("same-VM MoveValues failed: moved=%v err=%v", moved, err)
	}
	if _, err := s1.MoveValues(s2, tbl1.Value()); err == nil {
		t.Fatalf("expected error moving values across different VMs")
	}
	if _, err := s1.MoveValues(s2, moelua.Int(7)); err == nil {
		t.Fatalf("expected error calling MoveValues across different VMs")
	}
}
