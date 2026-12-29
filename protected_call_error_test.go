package moelua_test

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/yuchanns/moelua"
	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/vm"
)

func prefixHandler(prefix string) moelua.MessageHandler {
	return func(s *moelua.State, v moelua.Value) (moelua.Value, error) {
		return s.NewString(prefix + s.FormatValue(v))
	}
}

func assertErrorKind(t *testing.T, label string, err error, want moelua.ErrorKind) {
	t.Helper()
	if kind, ok := moelua.ErrorKindOf(err); !ok || kind != want {
		t.Fatalf("%s: ErrorKindOf(%v) = (%v, %v), want (%v, true)", label, err, kind, ok, want)
	}
}

func TestErrorKindClassification(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	// Nil and non-Lua errors return (0, false).
	if kind, ok := moelua.ErrorKindOf(nil); ok || kind != 0 {
		t.Fatalf("ErrorKindOf(nil) = (%v, %v), want (0, false)", kind, ok)
	}
	if kind, ok := moelua.ErrorKindOf(moelua.ErrStateClosed); ok || kind != 0 {
		t.Fatalf("ErrorKindOf(ErrStateClosed) = (%v, %v), want (0, false)", kind, ok)
	}

	// ErrorSyntax: compile syntax error, corrupt binary chunk, and text-only binary rejection.
	_, err := s.Compile("=bad", "local =")
	assertErrorKind(t, "Compile syntax", err, moelua.ErrorSyntax)
	_, err = moelua.LoadChunk([]byte("\x1bLuaBAD"))
	assertErrorKind(t, "LoadChunk corrupt binary", err, moelua.ErrorSyntax)
	_, err = s.Raw().LoadChunk([]byte("\x1bLua"), "=bin", vm.LoadOptions{HasMode: true, Mode: "t"})
	assertErrorKind(t, "LoadChunk binary mode", err, moelua.ErrorSyntax)
	if !strings.Contains(err.Error(), "binary chunk") {
		t.Fatalf("LoadChunk binary mode err = %v, want mode mismatch", err)
	}

	// ErrorFile: missing file, streaming I/O errors (both *bufio.Reader and plain io.Reader),
	// trailing-byte preservation on caller-owned *bufio.Reader, and wrapped io.ErrUnexpectedEOF.
	_, err = s.DoFile("/nonexistent/moelua_pr13_missing.lua")
	assertErrorKind(t, "DoFile missing", err, moelua.ErrorFile)

	ch, err := s.Compile("=bin", "return 42")
	if err != nil {
		t.Fatal(err)
	}
	dumped, err := ch.Dump(false)
	if err != nil {
		t.Fatal(err)
	}
	dumpedTail := append(append([]byte(nil), dumped...), "TAIL"...)
	brBin := bufio.NewReader(bytes.NewReader(dumpedTail))
	if _, err := s.LoadReader("=bin", brBin); err != nil {
		t.Fatalf("LoadReader(*bufio.Reader binary) failed: %v", err)
	}
	if tail, err := io.ReadAll(brBin); err != nil || string(tail) != "TAIL" {
		t.Fatalf("trailing bytes after LoadReader(*bufio.Reader) = (%q, %v), want (\"TAIL\", nil)", string(tail), err)
	}
	ioBoom := errors.New("disk read boom")
	brBinErr := bufio.NewReaderSize(io.MultiReader(bytes.NewReader(dumped[:8]), iotest.ErrReader(ioBoom)), 8)
	_, err = s.LoadReader("=binerr", brBinErr)
	assertErrorKind(t, "LoadReader(*bufio.Reader read err)", err, moelua.ErrorFile)
	if !errors.Is(err, ioBoom) {
		t.Fatalf("LoadReader(*bufio.Reader read err) = %v, want ioBoom", err)
	}
	_, err = s.LoadReader("=ioerr", io.MultiReader(strings.NewReader("return "), iotest.ErrReader(ioBoom)))
	assertErrorKind(t, "LoadReader(plain io.Reader err)", err, moelua.ErrorFile)
	if !errors.Is(err, ioBoom) {
		t.Fatalf("LoadReader(plain io.Reader err) = %v, want ioBoom", err)
	}

	brChunk := bufio.NewReader(bytes.NewReader(dumpedTail))
	if _, err := moelua.LoadChunkReader(brChunk); err != nil {
		t.Fatalf("LoadChunkReader(*bufio.Reader) failed: %v", err)
	}
	if rem, err := io.ReadAll(brChunk); err != nil || string(rem) != "TAIL" {
		t.Fatalf("trailing bytes after LoadChunkReader(*bufio.Reader) = (%q, %v), want (\"TAIL\", nil)", string(rem), err)
	}
	_, err = moelua.LoadChunkReader(bytes.NewReader(dumped[:len(dumped)-1]))
	assertErrorKind(t, "LoadChunkReader truncated", err, moelua.ErrorSyntax)
	_, err = moelua.LoadChunkReader(bufio.NewReaderSize(io.MultiReader(bytes.NewReader(dumped[:8]), iotest.ErrReader(io.ErrUnexpectedEOF)), 8))
	assertErrorKind(t, "LoadChunkReader unexpected EOF", err, moelua.ErrorFile)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("LoadChunkReader unexpected EOF err = %v, want io.ErrUnexpectedEOF", err)
	}

	// ErrorRuntime: non-callable protected call and direct runtime C-stack overflow.
	_, err = s.CallProtected(moelua.Int(123), moelua.Nil())
	assertErrorKind(t, "non-callable CallProtected", err, moelua.ErrorRuntime)
	if !strings.Contains(err.Error(), "call") {
		t.Fatalf("non-callable CallProtected err = %v, want call error", err)
	}
	gsubRec, err := s.DoString(`return function() local f; f = function() return string.gsub("a", "a", f) end; return f() end`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.CallProtected(gsubRec[0], moelua.Nil())
	assertErrorKind(t, "runtime C-stack overflow", err, moelua.ErrorRuntime)
	if !errors.Is(err, compiler.ErrCStackOverflow) {
		t.Fatalf("direct C-stack overflow err = %v, want ErrCStackOverflow", err)
	}

	// ErrorMemory: s.Error("not enough memory") bypasses handlers, coroutine Resume/Close preserve
	// ErrorMemory (while dead re-resume is ErrorRuntime), and OOM interning a Go error becomes ErrorMemory.
	memStr, err := s.NewString("not enough memory")
	if err != nil {
		t.Fatal(err)
	}
	memPin, err := s.Pin(memStr)
	if err != nil {
		t.Fatal(err)
	}
	defer memPin.Release()
	goMemFn, err := s.NewFunc("raise_mem", func(s *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		return nil, s.Error(memPin.Value())
	})
	if err != nil {
		t.Fatal(err)
	}
	goMemPin, err := s.Pin(goMemFn)
	if err != nil {
		t.Fatal(err)
	}
	defer goMemPin.Release()
	msghCalled := false
	_, err = s.CallProtectedWithHandler(goMemPin.Value(), func(s *moelua.State, v moelua.Value) (moelua.Value, error) {
		msghCalled = true
		return s.NewString("handled:" + s.FormatValue(v))
	})
	assertErrorKind(t, "s.Error('not enough memory')", err, moelua.ErrorMemory)
	if msghCalled {
		t.Fatal("s.Error('not enough memory') must bypass message handler")
	}

	coMem, err := s.NewThread(goMemPin.Value())
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = coMem.Resume()
	assertErrorKind(t, "coMem.Resume()", err, moelua.ErrorMemory)
	_, _, err = coMem.Resume()
	assertErrorKind(t, "dead coMem.Resume()", err, moelua.ErrorRuntime)
	assertErrorKind(t, "coMem.Close()", coMem.Close(), moelua.ErrorMemory)

	bigGoErr := errors.New(strings.Repeat("x", 16*1024))
	goBigErrFn, err := s.NewFunc("big_err", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		return nil, bigGoErr
	})
	if err != nil {
		t.Fatal(err)
	}
	goBigPin, err := s.Pin(goBigErrFn)
	if err != nil {
		t.Fatal(err)
	}
	defer goBigPin.Release()
	s.CollectGarbage()
	s.SetMemoryLimit(s.MemoryUsage() + 4096)
	bigMsghCalled := false
	_, err = s.CallProtected1WithHandler(goBigPin.Value(), func(_ *moelua.State, _ moelua.Value) (moelua.Value, error) {
		bigMsghCalled = true
		return moelua.Int(73), nil
	})
	s.SetMemoryLimit(0)
	assertErrorKind(t, "OOM interning error message", err, moelua.ErrorMemory)
	if bigMsghCalled || errors.Is(err, bigGoErr) {
		t.Fatalf("OOM interning error message: called=%v isOrig=%v err=%v", bigMsghCalled, errors.Is(err, bigGoErr), err)
	}

	// ErrorHandler & __close re-run semantics: exact 1 call per error, ErrorHandler on loop, ErrorMemory on __close OOM.
	boomFn, err := s.DoString(`return function() error("boom") end`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.CallProtectedWithHandler(boomFn[0], func(_ *moelua.State, _ moelua.Value) (moelua.Value, error) {
		return moelua.Nil(), errors.New("handler fail")
	})
	assertErrorKind(t, "endless handler failure", err, moelua.ErrorHandler)
	if err.Error() != "error in error handling" {
		t.Fatalf("endless handler failure err = %q, want %q", err.Error(), "error in error handling")
	}
	closeErrFn, err := s.DoString(`return function()
		local a <close> = setmetatable({}, {__close = function() error("second", 0) end})
		local b <close> = setmetatable({}, {__close = function() error("first", 0) end})
		error("init", 0)
	end`)
	if err != nil {
		t.Fatal(err)
	}
	closeErrPin, err := s.Pin(closeErrFn[0])
	if err != nil {
		t.Fatal(err)
	}
	defer closeErrPin.Release()
	closeCalls := 0
	_, err = s.CallProtected1WithHandler(closeErrPin.Value(), func(s *moelua.State, v moelua.Value) (moelua.Value, error) {
		closeCalls++
		return s.NewString("h:" + s.FormatValue(v))
	})
	if closeCalls != 3 || err == nil || err.Error() != "h:second" {
		t.Fatalf("CallProtected1WithHandler multi-__close = (calls=%d, err=%v), want (3, h:second)", closeCalls, err)
	}
	calls := 0
	_, err = s.CallProtectedWithHandler(closeErrPin.Value(), func(s *moelua.State, v moelua.Value) (moelua.Value, error) {
		calls++
		if calls == 1 {
			return s.NewString("first:" + s.FormatValue(v))
		}
		return moelua.Nil(), errors.New("close-handler-loop")
	})
	assertErrorKind(t, "__close re-run handler failure", err, moelua.ErrorHandler)

	closeMemFn, err := s.DoString(`return function()
		local c <close> = setmetatable({}, {__close = function() error("not enough memory", 0) end})
		error("body-boom")
	end`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.CallProtectedWithHandler(closeMemFn[0], prefixHandler("first:"))
	assertErrorKind(t, "__close OOM", err, moelua.ErrorMemory)
}

func TestLuaValueErrorsAndPropagation(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	// Arbitrary Lua values round-trip via s.Error(v) with exact RawEqual identity.
	tbl, err := s.NewTable(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	tblPin, err := s.Pin(tbl.Value())
	if err != nil {
		t.Fatal(err)
	}
	defer tblPin.Release()
	ud, err := s.NewUserdata("payload", 0)
	if err != nil {
		t.Fatal(err)
	}
	udPin, err := s.Pin(ud)
	if err != nil {
		t.Fatal(err)
	}
	defer udPin.Release()
	raiseVal, err := s.NewFunc("raise_val", func(s *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return nil, s.Error(args[0])
	})
	if err != nil {
		t.Fatal(err)
	}
	raiseValPin, err := s.Pin(raiseVal)
	if err != nil {
		t.Fatal(err)
	}
	defer raiseValPin.Release()

	var le *moelua.LuaError
	for _, want := range []moelua.Value{tblPin.Value(), udPin.Value(), moelua.Int(42), moelua.Bool(false)} {
		_, err = s.CallProtected(raiseValPin.Value(), moelua.Nil(), want)
		if !errors.As(err, &le) || !s.RawEqual(le.Value(), want) || le.Kind() != moelua.ErrorRuntime {
			t.Fatalf("s.Error(%v) => err=%v, want *LuaError(val=%v, runtime)", want, err, want)
		}
	}

	// Nil error object passes raw Nil() to handler and normalizes to "<no error object>" if unreplaced.
	sawRawNil := false
	_, err = s.CallProtectedWithHandler(raiseValPin.Value(), func(_ *moelua.State, v moelua.Value) (moelua.Value, error) {
		sawRawNil = v.IsNil()
		return moelua.Nil(), nil
	}, moelua.Nil())
	if !sawRawNil || !errors.As(err, &le) || le.Error() != "<no error object>" {
		t.Fatalf("nil error handling: sawRawNil=%v err=%v", sawRawNil, err)
	}

	// Sentinel Go error unwraps through CallProtected(fn, Nil()) and clears when handler replaces it.
	sentinel := errors.New("host-sentinel")
	raiseSentinel, err := s.NewFunc("raise_sentinel", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		return nil, sentinel
	})
	if err != nil {
		t.Fatal(err)
	}
	raiseSentinelPin, err := s.Pin(raiseSentinel)
	if err != nil {
		t.Fatal(err)
	}
	defer raiseSentinelPin.Release()
	_, err = s.CallProtected(raiseSentinelPin.Value(), moelua.Nil())
	if !errors.Is(err, sentinel) || !errors.As(err, &le) {
		t.Fatalf("expected wrapped sentinel + *LuaError, got %v", err)
	}
	_, err = s.CallProtectedWithHandler(raiseSentinelPin.Value(), prefixHandler("wrapped:"))
	if err == nil || errors.Is(err, sentinel) || !strings.Contains(err.Error(), "wrapped:") {
		t.Fatalf("handler-replaced error should clear sentinel cause, got %v", err)
	}

	// Nested Go handlers stay isolated, and re-throwing a caught *LuaError invokes the outer handler (xpHandled cleared).
	innerFail, err := s.DoString(`return function() error("inner") end`)
	if err != nil {
		t.Fatal(err)
	}
	innerFailPin, err := s.Pin(innerFail[0])
	if err != nil {
		t.Fatal(err)
	}
	defer innerFailPin.Release()
	rethrowGo, err := s.NewFunc("rethrow", func(s *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		_, err := s.CallProtectedWithHandler(innerFailPin.Value(), prefixHandler("innerH:"))
		return nil, err
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.CallProtectedWithHandler(rethrowGo, prefixHandler("outerH:"))
	if err == nil || !strings.Contains(err.Error(), "outerH:innerH:") {
		t.Fatalf("re-thrown caught error did not invoke outer handler: err=%v", err)
	}
}

func TestCallProtectedAndMessageHandler(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	// Non-function msgh rejection, multi-return CallProtected, and 0-alloc single-return hot paths.
	fn, err := s.DoString(`return function(a, b) return a + b, a * b end`)
	if err != nil {
		t.Fatal(err)
	}
	fnPin, err := s.Pin(fn[0])
	if err != nil {
		t.Fatal(err)
	}
	defer fnPin.Release()
	fnV := fnPin.Value()
	if _, err := s.CallProtected(fnV, moelua.Int(1), moelua.Int(3), moelua.Int(4)); err == nil || !strings.Contains(err.Error(), "error handler") {
		t.Fatalf("CallProtected(non-function msgh) = %v, want error handler type error", err)
	}
	res, err := s.CallProtected(fnV, moelua.Nil(), moelua.Int(3), moelua.Int(4))
	if err != nil || len(res) != 2 || res[0].Int() != 7 || res[1].Int() != 12 {
		t.Fatalf("CallProtected = (%v, %v), want ([7 12], nil)", res, err)
	}
	noopMsgh := func(_ *moelua.State, v moelua.Value) (moelua.Value, error) { return v, nil }
	fastAddFn, err := s.NewFunc1("fast_add", func(_ *moelua.State, args []moelua.Value) (moelua.Value, error) {
		return moelua.Int(args[0].Int() + args[1].Int()), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	fastPin, err := s.Pin(fastAddFn)
	if err != nil {
		t.Fatal(err)
	}
	defer fastPin.Release()
	fastV := fastPin.Value()
	a, b := moelua.Int(10), moelua.Int(20)
	if allocs := testing.AllocsPerRun(50, func() {
		v, err := s.CallProtected1(fnV, moelua.Nil(), a, b)
		if err != nil || v.Int() != 30 {
			t.Fatalf("unexpected (%v, %v)", v, err)
		}
	}); allocs != 0 {
		t.Fatalf("CallProtected1(Lua) hot path allocs = %v, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		v, err := s.CallProtected1WithHandler(fastV, noopMsgh, a, b)
		if err != nil || v.Int() != 30 {
			t.Fatalf("unexpected (%v, %v)", v, err)
		}
	}); allocs != 0 {
		t.Fatalf("CallProtected1WithHandler(NewFunc1) hot path allocs = %v, want 0", allocs)
	}
	voidFn, err := s.DoString(`return function() end`)
	if err != nil {
		t.Fatal(err)
	}
	if v0, err := s.CallProtected1WithHandler(voidFn[0], noopMsgh); err != nil || !v0.IsNil() {
		t.Fatalf("CallProtected1WithHandler(void) = (%v, %v), want (nil, nil)", v0, err)
	}

	// Go MessageHandler observes live call stack via s.Traceback(nil, msg, 1) before unwind.
	failChunk, err := s.DoString(`
		local function deep_fail()
			error("kaboom")
		end
		return function()
			local v = deep_fail()
			return v
		end
	`)
	if err != nil {
		t.Fatal(err)
	}
	failPin, err := s.Pin(failChunk[0])
	if err != nil {
		t.Fatal(err)
	}
	defer failPin.Release()
	_, err = s.CallProtectedWithHandler(failPin.Value(), func(s *moelua.State, v moelua.Value) (moelua.Value, error) {
		tb, tbErr := s.Traceback(nil, s.FormatValue(v), 1)
		if tbErr != nil {
			return moelua.Nil(), tbErr
		}
		return s.NewString(tb)
	})
	if err == nil || !strings.Contains(err.Error(), "kaboom") || !strings.Contains(err.Error(), "deep_fail") {
		t.Fatalf("expected live traceback containing deep_fail, got: %v", err)
	}

	// Recursive Go MessageHandler: errors once then recovers on 2nd call; OOM does not re-enter.
	attempts := 0
	_, err = s.CallProtectedWithHandler(failPin.Value(), func(s *moelua.State, v moelua.Value) (moelua.Value, error) {
		attempts++
		if attempts == 1 {
			return moelua.Nil(), errors.New("h1")
		}
		return s.NewString("recovered:" + s.FormatValue(v))
	})
	if attempts != 2 || err == nil || !strings.Contains(err.Error(), "recovered:h1") {
		t.Fatalf("recursive Go handler recovery: attempts=%d err=%v", attempts, err)
	}
	memAttempts := 0
	_, err = s.CallProtectedWithHandler(failPin.Value(), func(s *moelua.State, _ moelua.Value) (moelua.Value, error) {
		memAttempts++
		ms, _ := s.NewString("not enough memory")
		return moelua.Nil(), s.Error(ms)
	})
	assertErrorKind(t, "OOM inside Go handler", err, moelua.ErrorMemory)
	if memAttempts != 1 {
		t.Fatalf("OOM inside Go handler must not re-enter: attempts=%d", memAttempts)
	}

	// Mutating an inner xpcall handler slot to integer 1 via debug.setlocal must never invoke an outer Go handler.
	liveXP, err := s.DoString(`return function()
		debug.setmetatable(1, {__call = function(self, e) return "num:" .. tostring(self) .. ":" .. tostring(e) end})
		local ok, res = xpcall(function()
			debug.setlocal(2, 2, 1)
			error("body", 0)
		end, function(e) return "orig:" .. tostring(e) end)
		debug.setmetatable(1, nil)
		return ok, res
	end`)
	if err != nil {
		t.Fatal(err)
	}
	outerLiveCalls := 0
	liveRes, err := s.CallProtectedWithHandler(liveXP[0], func(s *moelua.State, v moelua.Value) (moelua.Value, error) {
		outerLiveCalls++
		return s.NewString("outer:" + s.FormatValue(v))
	})
	if err != nil || outerLiveCalls != 0 || len(liveRes) != 2 || !liveRes[0].IsFalsy() || s.FormatValue(liveRes[1]) != "num:1:body" {
		t.Fatalf("inner xpcall setlocal int 1 => res=%v err=%v outerCalls=%d", liveRes, err, outerLiveCalls)
	}

	// Single-return CallProtected1WithHandler inside SetHostHook must preserve inner errors.
	hookInner, err := s.DoString(`return function() error(42, 0) end, function() local a = 1; local b = 2; return a + b end`)
	if err != nil {
		t.Fatal(err)
	}
	hookInnerPin, err := s.Pin(hookInner[0])
	if err != nil {
		t.Fatal(err)
	}
	defer hookInnerPin.Release()
	var hookErr error
	hookFired := false
	if err := s.SetHostHook(func(cur *moelua.State, _ moelua.HookEvent, _ int) error {
		if hookFired {
			return nil
		}
		hookFired = true
		_, hookErr = cur.CallProtected1WithHandler(hookInnerPin.Value(), func(_ *moelua.State, v moelua.Value) (moelua.Value, error) {
			return moelua.Int(v.Int() * 2), nil
		})
		return nil
	}, moelua.HookMaskLine, 0); err != nil {
		t.Fatal(err)
	}
	outerRet, err := s.Call1(hookInner[1])
	_ = s.SetHostHook(nil, 0, 0)
	var hookLE *moelua.LuaError
	if err != nil || outerRet.Int() != 3 || !errors.As(hookErr, &hookLE) || hookLE.Value().Int() != 84 {
		t.Fatalf("CallProtected1WithHandler in hook => outer=(%v,%v) inner=%v", outerRet, err, hookErr)
	}

	// Nested Go message handlers beyond inline [4] budget metadata, enforce SetMemoryLimit,
	// and shrink back to the inline buffer on unwind.
	var baseMeta, peakMeta int64
	var oomErr error
	var nestFn moelua.Value
	nestFn, err = s.NewFunc1("nest_prot", func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
		depth := int(args[0].Int())
		if depth == 5 {
			peakMeta = st.MemoryStats().Metadata
			return moelua.Int(int64(depth)), nil
		}
		if depth == 4 && oomErr == nil {
			st.CollectGarbage()
			baseMeta = st.MemoryStats().Metadata
			st.SetMemoryLimit(st.MemoryUsage())
			_, oomErr = st.CallProtected1WithHandler(nestFn, noopMsgh, moelua.Int(5))
			st.SetMemoryLimit(0)
		}
		return st.CallProtected1WithHandler(nestFn, noopMsgh, moelua.Int(int64(depth+1)))
	})
	if err != nil {
		t.Fatal(err)
	}
	nestPin, err := s.Pin(nestFn)
	if err != nil {
		t.Fatal(err)
	}
	defer nestPin.Release()
	nestOut, err := s.CallProtected1WithHandler(nestPin.Value(), noopMsgh, moelua.Int(1))
	if err != nil || nestOut.Int() != 5 {
		t.Fatalf("nested CallProtected1WithHandler = (%v, %v), want (5, nil)", nestOut, err)
	}
	assertErrorKind(t, "5th nested Go handler OOM", oomErr, moelua.ErrorMemory)
	if peakMeta <= baseMeta {
		t.Fatalf("expected Metadata growth on 5th nested Go handler: base=%d peak=%d", baseMeta, peakMeta)
	}
	if afterMeta := s.MemoryStats().Metadata; afterMeta >= peakMeta {
		t.Fatalf("expected Metadata shrink after nested Go handler unwind: peak=%d after=%d", peakMeta, afterMeta)
	}

	// Reentrant Close() inside a Go __gc finalizer must not clear the wrapper before outer Close finishes,
	// and subsequent protected calls on a closed state return ErrStateClosed.
	sClosed := mustNewState(t)
	var finOrder []int
	if err := sClosed.RegisterFunc("reclose", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		id := int(args[0].Int())
		finOrder = append(finOrder, id)
		if id == 2 {
			st.Close()
		}
		if st.Raw() == nil {
			t.Errorf("finalizer %d observed nil Raw() during reentrant Close", id)
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := sClosed.DoString(`
		local a = setmetatable({}, {__gc = function() reclose(1) end})
		local b = setmetatable({}, {__gc = function() reclose(2) end})
		_G._keep = {a, b}
	`); err != nil {
		t.Fatal(err)
	}
	sClosed.Close()
	if sClosed.Raw() != nil || len(finOrder) != 2 || finOrder[0] != 2 || finOrder[1] != 1 {
		t.Fatalf("reentrant Close: raw=%v finOrder=%v, want (nil, [2 1])", sClosed.Raw(), finOrder)
	}
	if _, err := sClosed.CallProtected1WithHandler(moelua.Nil(), nil); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("closed CallProtected1WithHandler = %v, want ErrStateClosed", err)
	}
}

func TestProtectedCallAndLuaErrorGCAnchoring(t *testing.T) {
	// 1. Unpinned table returned via s.Error(tbl) survives GC inside MessageHandler and <close>,
	// and unpinned table returned by Go MessageHandler survives GC inside <close>.
	s := mustNewState(t)
	defer s.Close()
	if err := s.RegisterFunc("raise_unpinned", func(s *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		tbl, err := s.NewTable(0, 1)
		if err != nil {
			return nil, err
		}
		if err := tbl.SetString("tag", moelua.Int(777)); err != nil {
			return nil, err
		}
		return nil, s.Error(tbl.Value())
	}); err != nil {
		t.Fatal(err)
	}
	runner, err := s.DoString(`return function()
		local c <close> = setmetatable({}, {__close = function(_, err)
			collectgarbage("collect")
			collectgarbage("collect")
			assert(type(err) == "table" and err.wrapped == 888, "handler table collected before __close")
		end})
		raise_unpinned()
	end`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.CallProtectedWithHandler(runner[0], func(s *moelua.State, v moelua.Value) (moelua.Value, error) {
		s.CollectGarbage()
		s.CollectGarbage()
		orig := s.TableOf(v)
		if orig == nil || orig.GetString("tag").Int() != 777 {
			return moelua.Nil(), errors.New("error table collected before handler")
		}
		out, err := s.NewTable(0, 1)
		if err != nil {
			return moelua.Nil(), err
		}
		if err := out.SetString("wrapped", moelua.Int(888)); err != nil {
			return moelua.Nil(), err
		}
		return out.Value(), nil
	})
	var le *moelua.LuaError
	if !errors.As(err, &le) {
		t.Fatalf("expected *LuaError, got %v", err)
	}
	outTbl := s.TableOf(le.Value())
	if outTbl == nil || outTbl.GetString("wrapped").Int() != 888 {
		t.Fatalf("handler table corrupted/collected after __close: %v", le.Value())
	}

	// 2. Unpinned fn, Lua msgh, and table args survive stack growth + emergency GC under tight memLimit.
	sMem := mustNewState(t)
	defer sMem.Close()
	inputs, err := sMem.DoString(`
		for i = 1, 64 do local _ = string.rep("g", 1024) .. tostring(i) end
		return function(...) local t = select(1, ...); assert(select("#", ...) == 160 and t.k == 99); error("ok-survived", 0) end,
			function(e) return "M:" .. tostring(e) end, { k = 99 }
	`)
	if err != nil {
		t.Fatal(err)
	}
	args := make([]moelua.Value, 160)
	args[0] = inputs[2]
	for i := 1; i < len(args); i++ {
		args[i] = moelua.Int(int64(i))
	}
	sMem.SetMemoryLimit(sMem.MemoryUsage() + 256)
	_, err = sMem.CallProtected(inputs[0], inputs[1], args...)
	if err == nil || err.Error() != "M:ok-survived" {
		t.Fatalf("CallProtected with unpinned fn/msgh/args under memLimit = %v, want M:ok-survived", err)
	}

	// 3. Go callback forwarding its live stack-backed args slice into a nested CallProtected
	// that triggers stack growth preserves every forwarded argument (nativeArgsDepth/deferredStacks).
	sFwd := mustNewState(t)
	defer sFwd.Close()
	innerSum, err := sFwd.DoString(`return function(...) local n = select("#", ...); return n, select(1, ...), select(n, ...) end`)
	if err != nil {
		t.Fatal(err)
	}
	innerPin, err := sFwd.Pin(innerSum[0])
	if err != nil {
		t.Fatal(err)
	}
	defer innerPin.Release()
	if err := sFwd.RegisterFunc("fwd_pcall", func(st *moelua.State, callArgs []moelua.Value) ([]moelua.Value, error) {
		return st.CallProtected(innerPin.Value(), moelua.Nil(), callArgs...)
	}); err != nil {
		t.Fatal(err)
	}
	fwdRes, err := sFwd.DoString(`
		local t = {}
		for i = 1, 180 do t[i] = i end
		return fwd_pcall(table.unpack(t))
	`)
	if err != nil || len(fwdRes) != 3 || fwdRes[0].Int() != 180 || fwdRes[1].Int() != 1 || fwdRes[2].Int() != 180 {
		t.Fatalf("forwarded nested CallProtected stack growth = (%v, %v), want ([180 1 180], nil)", fwdRes, err)
	}
}
