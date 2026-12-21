package moelua_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/yuchanns/moelua"
)

func TestCloseScopeAndCloseSlot(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	var log []string
	if err := s.RegisterFunc("record_close", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		entry := st.FormatValue(args[0])
		if !args[1].IsNil() {
			entry += ":" + st.FormatValue(args[1])
		}
		log = append(log, entry)
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	mkRes, err := s.DoString(`return function(id)
		return setmetatable({ id = id, closed = false }, {
			__close = function(self, err)
				self.closed = true
				record_close(self.id, err == self and "self" or err)
			end,
		})
	end`)
	if err != nil {
		t.Fatal(err)
	}
	mkPin, err := s.Pin(mkRes[0])
	if err != nil {
		t.Fatal(err)
	}
	defer mkPin.Release()

	register := func(sc *moelua.CloseScope, id int64) moelua.CloseSlot {
		t.Helper()
		v, err := s.Call1(mkPin.Value(), moelua.Int(id))
		if err != nil {
			t.Fatal(err)
		}
		slot, err := sc.ToClose(v)
		if err != nil {
			t.Fatal(err)
		}
		return slot
	}

	sc := s.OpenCloseScope()
	slot1 := register(&sc, 1)
	nilSlot, err := sc.ToClose(moelua.Nil())
	if err != nil {
		t.Fatalf("ToClose(nil): %v", err)
	}
	if _, err := sc.ToClose(moelua.Bool(false)); err != nil {
		t.Fatalf("ToClose(false): %v", err)
	}
	if _, err := sc.ToClose(moelua.Int(32)); err == nil || !strings.Contains(err.Error(), "variable '(C temporary)' got a non-closable value") {
		t.Fatalf("ToClose(32) = %v, want (C temporary) non-closable error", err)
	}
	slot2 := register(&sc, 2)
	s.CollectGarbage()

	if err := sc.CloseSlot(slot1); err == nil {
		t.Fatal("expected out-of-order CloseSlot(slot1) to fail")
	}
	if err := sc.CloseSlot(nilSlot); err == nil {
		t.Fatal("expected CloseSlot(nilSlot) to fail")
	}
	if len(log) != 0 {
		t.Fatalf("unexpected closes after rejected CloseSlot: %v", log)
	}

	// Early close slot2, reuse vacated stack slot for slot2b, and reject stale slot2 handle.
	if err := sc.CloseSlot(slot2); err != nil {
		t.Fatalf("CloseSlot(slot2): %v", err)
	}
	slot2b := register(&sc, 22)
	if err := sc.CloseSlot(slot2); err == nil {
		t.Fatal("expected stale CloseSlot(slot2) after slot reuse to fail")
	}
	if err := sc.CloseSlot(slot2b); err != nil {
		t.Fatalf("CloseSlot(slot2b): %v", err)
	}

	// Nested scope closes its own slots without closing outer slot1.
	nested := s.OpenCloseScope()
	register(&nested, 3)
	if err := sc.CloseSlot(slot1); err == nil {
		t.Fatal("expected outer CloseSlot while nested scope is active to fail")
	}
	if err := nested.Close(nil); err != nil {
		t.Fatalf("nested.Close: %v", err)
	}
	if err := sc.Close(nil); err != nil {
		t.Fatalf("sc.Close: %v", err)
	}
	if err := sc.Close(nil); err != nil {
		t.Fatalf("second sc.Close: %v", err)
	}
	if want := []string{"2", "22", "3", "1"}; !slices.Equal(log, want) {
		t.Fatalf("close order = %v, want %v", log, want)
	}

	// Interleaving Lua <close> and Go CloseScope, yieldable native-return TBC (ldo.c:581-594,
	// locals.lua:1108-1177), and non-yieldable CloseSlot (lapi.c:206-215).
	log = nil
	if err := s.RegisterFunc("go_explicit_scope", func(st *moelua.State, args []moelua.Value) (res []moelua.Value, retErr error) {
		gsc := st.OpenCloseScope()
		defer func() { retErr = gsc.Close(retErr) }()
		if _, err := gsc.ToClose(args[0]); err != nil {
			return nil, err
		}
		return st.Call(args[1])
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterFunc("go_return_tbc", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		gsc := st.OpenCloseScope()
		if _, err := gsc.ToClose(args[0]); err != nil {
			return nil, err
		}
		if args[1].IsTrue() {
			return nil, st.Error(args[0])
		}
		if len(args) == 2 {
			return []moelua.Value{args[0], moelua.Nil()}, nil
		}
		if _, err := gsc.ToClose(args[1]); err != nil {
			return nil, err
		}
		return args[2:], nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterFunc1("go_return_yield_fast", func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
		gsc := st.OpenCloseScope()
		if _, err := gsc.ToClose(args[0]); err != nil {
			return moelua.Nil(), err
		}
		return args[1], nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterFunc("go_closeslot_sync", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		gsc := st.OpenCloseScope()
		sl, err := gsc.ToClose(args[0])
		if err != nil {
			return nil, err
		}
		return nil, gsc.CloseSlot(sl)
	}); err != nil {
		t.Fatal(err)
	}
	interleaveFn, err := s.DoString(`return function(mk)
		local ok, err = pcall(function()
			local outer <close> = mk("lua-outer")
			go_explicit_scope(mk("go-explicit"), function()
				local inner <close> = mk("lua-inner")
				error("kaboom", 0)
			end)
		end)
		assert(not ok and err == "kaboom", "unexpected pcall result: " .. tostring(err))

		local ret1, ret2 = go_return_tbc(mk("go-ret"), false)
		assert(ret1.closed == true and ret2 == nil, "unclosed native TBC must run before return")

		local obj = mk("go-ret")
		local ok2, err2 = pcall(go_return_tbc, obj, true)
		assert(not ok2 and err2 == obj and err2.closed == true, "unclosed native TBC must run on error")

		-- Yieldable __close across two native-return TBC resources with GC between resumes (locals.lua:1110-1134).
		local token, count, wasYieldable = 0, 0, false
		local yobj = setmetatable({}, {
			__close = function()
				wasYieldable = coroutine.isyieldable()
				count = count + 1
				token = coroutine.yield(count, token)
			end,
		})
		local co = coroutine.create(go_return_tbc)
		local r1, a1, b1 = coroutine.resume(co, yobj, yobj, 10, 20, 30)
		assert(r1 and wasYieldable and a1 == 1 and b1 == 0)
		collectgarbage("collect")
		local r2, a2, b2 = coroutine.resume(co, 100)
		assert(r2 and wasYieldable and a2 == 2 and b2 == 100)
		collectgarbage("collect")
		local r3, x1, x2, x3 = coroutine.resume(co, 200)
		assert(r3 and x1 == 10 and x2 == 20 and x3 == 30 and token == 200)

		-- FastFn (GoFunc1) normal return is also yieldable when called from Lua in a coroutine.
		local fco = coroutine.create(function(o) return go_return_yield_fast(o, 77) end)
		local f1, fa = coroutine.resume(fco, yobj)
		assert(f1 and wasYieldable and fa == 3)
		collectgarbage("collect")
		local f2, fv = coroutine.resume(fco, 300)
		assert(f2 and fv == 77 and token == 300)

		-- Explicit CloseSlot remains non-yieldable (locals.lua:1162-1170).
		local sco = coroutine.create(go_closeslot_sync)
		local s1, serr = coroutine.resume(sco, yobj)
		assert(not s1 and not wasYieldable and string.find(serr, "attempt to yield across", 1, true), tostring(serr))
	end`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(interleaveFn[0], mkPin.Value()); err != nil {
		t.Fatalf("interleaving script failed: %v", err)
	}
	wantLog := []string{"lua-inner:kaboom", "go-explicit:kaboom", "lua-outer:kaboom", "go-ret", "go-ret:self"}
	if !slices.Equal(log, wantLog) {
		t.Fatalf("interleaving = %v, want %v", log, wantLog)
	}
}

// TestCloseReplacementPreservesGoCause verifies that when __close replaces an original
// error with a Go sentinel error, errors.Is recognizes the closing sentinel (and not the
// replaced original error) across Call, Call1, CallProtected, and CloseScope.
func TestCloseReplacementPreservesGoCause(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	origSentinel := errors.New("orig-sentinel")
	closeSentinel := errors.New("close-sentinel")

	if err := s.RegisterFunc("fail_orig", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		return nil, origSentinel
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterFunc("fail_close", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		return nil, closeSentinel
	}); err != nil {
		t.Fatal(err)
	}

	fn, err := s.DoString(`return function()
		local c <close> = setmetatable({}, { __close = function() fail_close() end })
		fail_orig()
	end`)
	if err != nil {
		t.Fatal(err)
	}
	fnPin, err := s.Pin(fn[0])
	if err != nil {
		t.Fatal(err)
	}
	defer fnPin.Release()

	checkReplaced := func(label string, got error) {
		t.Helper()
		if !errors.Is(got, closeSentinel) || errors.Is(got, origSentinel) {
			t.Fatalf("%s: got %v (isClose=%v, isOrig=%v), want closeSentinel only",
				label, got, errors.Is(got, closeSentinel), errors.Is(got, origSentinel))
		}
	}
	_, err = s.Call(fnPin.Value())
	checkReplaced("Call", err)
	_, err = s.Call1(fnPin.Value())
	checkReplaced("Call1", err)
	_, err = s.CallProtected(fnPin.Value(), moelua.Nil())
	checkReplaced("CallProtected", err)

	_, err = s.CallProtectedWithHandler(fnPin.Value(), prefixHandler("h:"))
	if err == nil || errors.Is(err, closeSentinel) || errors.Is(err, origSentinel) || !strings.Contains(err.Error(), "h:") {
		t.Fatalf("CallProtectedWithHandler replaced = %v, want handler-transformed without sentinel cause", err)
	}

	okRes, err := s.DoString(`return setmetatable({}, { __close = function() end }),
		setmetatable({}, { __close = function() fail_close() end })`)
	if err != nil {
		t.Fatal(err)
	}
	bad, err := s.Pin(okRes[1])
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Release()

	scKeep := s.OpenCloseScope()
	if _, err := scKeep.ToClose(okRes[0]); err != nil {
		t.Fatal(err)
	}
	if got := scKeep.Close(origSentinel); !errors.Is(got, origSentinel) {
		t.Fatalf("CloseScope unreplaced error = %v, want origSentinel", got)
	}

	scRep := s.OpenCloseScope()
	if _, err := scRep.ToClose(bad.Value()); err != nil {
		t.Fatal(err)
	}
	checkReplaced("CloseScope.Close", scRep.Close(origSentinel))

	scEarly := s.OpenCloseScope()
	sl, err := scEarly.ToClose(bad.Value())
	if err != nil {
		t.Fatal(err)
	}
	checkReplaced("CloseSlot", scEarly.CloseSlot(sl))
	if err := scEarly.Close(nil); err != nil {
		t.Fatalf("Close after failed CloseSlot = %v, want nil", err)
	}
}
