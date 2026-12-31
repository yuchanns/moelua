package moelua_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"weak"

	"github.com/yuchanns/moelua"
	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/compiler"
)

type funcReader func([]byte) (int, error)

func (f funcReader) Read(p []byte) (int, error) { return f(p) }

type funcWriter func([]byte) (int, error)

func (f funcWriter) Write(p []byte) (int, error) { return f(p) }

func mustCompileDump(t *testing.T, name, src string, strip bool) (*moelua.Chunk, []byte) {
	t.Helper()
	ch, err := moelua.Compile(name, src)
	mustOK(t, err)
	bin, err := ch.Dump(strip)
	mustOK(t, err)
	return ch, bin
}

func mustValFn(t *testing.T) func(moelua.Value, error) moelua.Value {
	return func(v moelua.Value, err error) moelua.Value {
		t.Helper()
		mustOK(t, err)
		return v
	}
}

func TestLoadHeaderModesEnvAndCallbacks(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()
	mustV := mustValFn(t)

	// Memory/stream VM loaders never strip UTF-8 BOM or '#' even when chunkName starts with '@'.
	for _, tc := range []struct{ src, want string }{
		{"\xef\xbb\xbfreturn 1", "<\\239>"},
		{"#!/usr/bin/env lua\nreturn 1", "'#'"},
	} {
		if _, err := s.LoadBytes("@f.lua", []byte(tc.src)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("LoadBytes err = %v, want %q", err, tc.want)
		}
		if _, err := s.LoadReader("@f.lua", strings.NewReader(tc.src)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("LoadReader err = %v, want %q", err, tc.want)
		}
	}

	const txtSrc = "return (x or 0) + 1"
	ch, binBytes := mustCompileDump(t, "=m", txtSrc, false)
	dir := t.TempDir()
	txtFile, binFile := filepath.Join(dir, "t.lua"), filepath.Join(dir, "b.luac")
	mustOK(t, os.WriteFile(txtFile, []byte(txtSrc), 0o600))
	mustOK(t, os.WriteFile(binFile, binBytes, 0o600))

	// Go API mode contracts: DoString text-only; Load(*Chunk) rejects WithLoadMode;
	// explicit "" & NUL-truncated "t\0b"; 'B' works on memory loaders and fails on streams.
	if _, err := s.DoString(string(binBytes)); err == nil || !strings.Contains(err.Error(), "mode is 't'") {
		t.Fatalf("DoString(bin) err = %v", err)
	}
	if _, err := s.Load(ch, moelua.WithLoadMode("t")); err == nil {
		t.Fatalf("Load(*Chunk, WithLoadMode) succeeded")
	}
	if _, err := s.LoadBytes("=m", []byte(txtSrc), moelua.WithLoadMode("")); err == nil || !strings.Contains(err.Error(), "mode is ''") {
		t.Fatalf("LoadBytes('') err = %v", err)
	}
	if _, err := s.LoadBytes("=m", binBytes, moelua.WithLoadMode("t\x00b")); err == nil || !strings.Contains(err.Error(), "mode is 't'") {
		t.Fatalf("LoadBytes('t\\0b') err = %v", err)
	}
	if res, err := s.Call1(mustV(s.LoadString("=m", string(binBytes), moelua.WithLoadMode("B")))); err != nil || res.Int() != 1 {
		t.Fatalf("LoadString(B) = (%v, %v)", res, err)
	}
	if _, err := s.LoadReader("@s.luac", bytes.NewReader(binBytes), moelua.WithLoadMode("B")); err == nil || err.Error() != "s.luac: bad binary format (truncated fixed buffer)" {
		t.Fatalf("LoadReader(bin, B) err = %v", err)
	}
	if _, err := s.LoadFile(binFile, moelua.WithLoadMode("B")); err == nil || !strings.Contains(err.Error(), "bad binary format (truncated fixed buffer)") {
		t.Fatalf("LoadFile(bin, B) err = %v", err)
	}

	// Custom _ENV: table on *Chunk, non-table, explicit nil, and 0-upvalue binary chunk.
	envTbl, err := s.NewTable(0, 1)
	mustOK(t, err)
	mustOK(t, envTbl.SetString("x", moelua.Int(41)))
	envPin, err := s.Pin(envTbl.Value())
	mustOK(t, err)
	defer envPin.Release()
	if res, err := s.Call1(mustV(s.Load(ch, moelua.WithLoadEnv(envPin.Value())))); err != nil || res.Int() != 42 {
		t.Fatalf("Load(*Chunk, env) = (%v, %v), want 42", res, err)
	}
	if res, err := s.DoBytes("=ei", []byte("return _ENV"), moelua.WithLoadEnv(moelua.Int(123))); err != nil || res[0].Int() != 123 {
		t.Fatalf("DoBytes(env=123) = (%v, %v)", res, err)
	}
	if res, err := s.DoBytes("=en", []byte("return _ENV"), moelua.WithLoadEnv(moelua.Nil())); err != nil || !res[0].IsNil() {
		t.Fatalf("DoBytes(env=nil) = (%v, %v)", res, err)
	}
	zeroRes, err := s.DoString(`return function() return 77 end`)
	mustOK(t, err)
	zeroBin, err := s.Dump(zeroRes[0], false)
	mustOK(t, err)
	if res, err := s.DoBytes("=z", zeroBin, moelua.WithLoadMode("B"), moelua.WithLoadEnv(envPin.Value())); err != nil || res[0].Int() != 77 {
		t.Fatalf("DoBytes(0-upval, B, env) = (%v, %v)", res, err)
	}

	// Unpinned custom env stays rooted across host Read GC and tight-limit prepareFileLoad InternKey.
	sr := mustNewState(t)
	rEnv, err := sr.NewTable(0, 1)
	mustOK(t, err)
	mustOK(t, rEnv.SetString("x", moelua.Int(41)))
	ranGC, srcR := false, strings.NewReader(txtSrc)
	rRes, err := sr.DoReader("=gr", funcReader(func(p []byte) (int, error) {
		if !ranGC {
			ranGC = true
			_ = sr.CollectGarbage()
			_ = sr.CollectGarbage()
			for i := range 16 {
				if tbl, e := sr.NewTable(0, 1); e == nil {
					_ = tbl.SetString("x", moelua.Int(900+int64(i)))
				}
			}
		}
		return srcR.Read(p)
	}), moelua.WithLoadEnv(rEnv.Value()))
	sr.Close()
	if err != nil || len(rRes) != 1 || rRes[0].Int() != 42 {
		t.Fatalf("DoReader(unpinned env) = (%v, %v), want 42", rRes, err)
	}

	sf := mustNewState(t)
	fEnv, err := sf.NewTable(0, 1)
	mustOK(t, err)
	mustOK(t, fEnv.SetString("x", moelua.Int(41)))
	fh, err := sf.Pin(fEnv.Value())
	mustOK(t, err)
	_, err = sf.NewString(strings.Repeat("x", 65536))
	mustOK(t, err)
	sf.SetMemoryLimit(sf.MemoryUsage() + 1)
	fh.Release()
	fRes, err := sf.DoFile(txtFile, moelua.WithLoadEnv(fEnv.Value()))
	sf.Close()
	if err != nil || len(fRes) != 1 || fRes[0].Int() != 42 {
		t.Fatalf("DoFile(unpinned env, tight limit) = (%v, %v), want 42", fRes, err)
	}

	// Host Read / SetCompiler closing State aborts immediately with ErrStateClosed on Go & Lua loads.
	sc1 := mustNewState(t)
	cr, reads := strings.NewReader("return 42"), 0
	if _, err := sc1.LoadReader("=cr", funcReader(func(p []byte) (int, error) {
		reads++
		if reads == 2 {
			sc1.Close()
		}
		return cr.Read(p[:min(len(p), 1)])
	})); !errors.Is(err, moelua.ErrStateClosed) || reads != 2 {
		t.Fatalf("LoadReader close = (err=%v, reads=%d), want (ErrStateClosed, 2)", err, reads)
	}
	sc2 := mustNewState(t)
	outerCh, _ := mustCompileDump(t, "=outer", `return load("return 1")`, false)
	outerFn := mustV(sc2.Load(outerCh))
	moelua.SetCompilerForTest(sc2, func(name, src string) (*bytecode.Proto, error) { sc2.Close(); return compiler.Compile(name, src) })
	if _, err := sc2.Call(outerFn); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("Lua load SetCompiler close err = %v, want ErrStateClosed", err)
	}
}

func TestFixedBufferModeB(t *testing.T) {
	mustV := mustValFn(t)
	buildDump := func(n int) []byte {
		src := strings.Repeat("X = X + 1; ", n) + fmt.Sprintf("Y = '%s'; local o = {v = 7}; function o:inc(d) self.v = self.v + d; return self.v end; return o:inc(3)", strings.Repeat("a", n))
		_, b := mustCompileDump(t, "name1", src, true)
		return b
	}
	dumpSmall, dumpLarge := buildDump(1000), buildDump(4000)
	measure := func(data []byte, mode string) (int64, int64, int) {
		s := mustNewState(t)
		defer s.Close()
		_, _ = s.DoString(`X = 0; Y = nil`)
		_ = s.CollectGarbage()
		_ = s.CollectGarbage()
		cycle := func() (int64, int64, int) {
			before, beforeRefs := s.MemoryUsage(), moelua.ArenaStatsForTest(s).GoRefsLive
			pin, err := s.Pin(mustV(s.LoadBytes("=fixed", data, moelua.WithLoadMode(mode))))
			mustOK(t, err)
			_ = s.CollectGarbage()
			delta := s.MemoryUsage() - before
			_ = s.SetGlobal("X", moelua.Int(0))
			if res, err := s.Call1(pin.Value()); err != nil || res.Int() != 10 {
				t.Fatalf("Call1(%s) = (%v, %v), want 10", mode, res, err)
			}
			pin.Release()
			_ = s.SetGlobal("Y", moelua.Nil())
			_ = s.CollectGarbage()
			_ = s.CollectGarbage()
			return delta, s.MemoryUsage() - before, moelua.ArenaStatsForTest(s).GoRefsLive - beforeRefs
		}
		d1, _, _ := cycle()
		_, leak, refLeak := cycle()
		return d1, leak, refLeak
	}
	normSmall, _, _ := measure(dumpSmall, "b")
	fixedSmall, leakS, refS := measure(dumpSmall, "B")
	fixedLarge, leakL, refL := measure(dumpLarge, "B")
	if fixedSmall >= normSmall/10 || fixedLarge-fixedSmall < -256 || fixedLarge-fixedSmall > 256 || leakS != 0 || leakL != 0 || refS != 0 || refL != 0 {
		t.Fatalf("fixed 'B' mem: norm=%d small=%d large=%d leak=(%d,%d) refs=(%d,%d)", normSmall, fixedSmall, fixedLarge, leakS, leakL, refS, refL)
	}

	// Short strings (<= 40 B) copied in 'B' mode are billed; long strings (> 40 B) alias zero-copy.
	measureSrc := func(n int) int64 {
		_, b := mustCompileDump(t, strings.Repeat("S", n), "return 1", false)
		sm := mustNewState(t)
		defer sm.Close()
		before := sm.MemoryUsage()
		mustV(sm.LoadBytes("=buf", b, moelua.WithLoadMode("B")))
		return sm.MemoryUsage() - before
	}
	if d2, d40, d41 := measureSrc(2), measureSrc(40), measureSrc(41); d40-d2 != 38 || d41 >= d2 {
		t.Fatalf("fixed 'B' source accounting deltas: 2B=%d 40B=%d 41B=%d", d2, d40, d41)
	}

	// Mode 'b' copies input; 'B' handles AbsLineInfo (:301:) on aligned/misaligned, coroutine return, and interrupt.
	s := mustNewState(t)
	defer s.Close()
	mutBin := append([]byte(nil), dumpSmall...)
	fnCopy := mustV(s.LoadBytes("=copy", mutBin, moelua.WithLoadMode("b")))
	clear(mutBin)
	_ = s.SetGlobal("X", moelua.Int(0))
	if res, err := s.Call1(fnCopy); err != nil || res.Int() != 10 {
		t.Fatalf("mode 'b' corrupted after mutating buffer: (%v, %v)", res, err)
	}

	_, dbgBin := mustCompileDump(t, "=name1", "X = 0\n"+strings.Repeat("X = X + 1\n", 299)+"X = X + {}", false)
	mis := append([]byte{0xAA}, dbgBin...)
	for _, buf := range [][]byte{dbgBin, mis[1:]} {
		if _, err := s.Call(mustV(s.LoadBytes("=name1", buf, moelua.WithLoadMode("B")))); err == nil || !strings.Contains(err.Error(), ":301:") {
			t.Fatalf("fixed debug err = %v, want :301:", err)
		}
	}

	_, err := s.DoString(`function ordinary() coroutine.yield(11); return 22 end; obj={x=20}`)
	mustOK(t, err)
	_, resBin := mustCompileDump(t, "=caller", `local n=ordinary(); return n+obj.x`, false)
	mustOK(t, s.SetGlobal("caller", mustV(s.LoadBytes("=caller", resBin, moelua.WithLoadMode("B")))))
	if r, err := s.DoString(`local c=coroutine.create(caller); local ok,n=coroutine.resume(c); assert(ok and n==11); return assert(coroutine.resume(c))`); err != nil || len(r) < 2 || r[1].Int() != 42 {
		t.Fatalf("coroutine resume to 'B' caller = (%v, %v), want 42", r, err)
	}
	_, loopBin := mustCompileDump(t, "=loop", `return function() local a=0; for i=1,1000 do a=a+i end; return a end`, false)
	loopInner := mustV(s.Call1(mustV(s.LoadBytes("=loop", loopBin, moelua.WithLoadMode("B")))))
	var intr atomic.Bool
	intr.Store(true)
	s.SetInterruptFlag(&intr)
	_, intrErr := s.Call1(loopInner)
	s.SetInterruptFlag(nil)
	if intrErr == nil || !strings.Contains(intrErr.Error(), "interrupted!") || intr.Load() {
		t.Fatalf("fixed 'B' interrupt = (err=%v, flag=%t), want (interrupted!, false)", intrErr, intr.Load())
	}

	// PUC-Rio lundump.c truncation boundaries: header/short-string vs fixed code/long-string.
	longLit := strings.Repeat("L", 64)
	_, trBin := mustCompileDump(t, "=tr", fmt.Sprintf("return %q, %q", "hi-123", longLit), false)
	shortOff, longOff := bytes.Index(trBin, []byte("hi-123")), bytes.Index(trBin, []byte(longLit))
	for _, tc := range []struct {
		cut  int
		want string
	}{
		{10, "case.luac: bad binary format (truncated chunk)"},
		{shortOff + 3, "case.luac: bad binary format (truncated chunk)"},
		{shortOff - 6, "case.luac: bad binary format (truncated fixed buffer)"},
		{longOff + 20, "case.luac: bad binary format (truncated fixed buffer)"},
	} {
		if _, err := s.LoadBytes("@case.luac", trBin[:tc.cut], moelua.WithLoadMode("B")); err == nil || err.Error() != tc.want {
			t.Fatalf("trunc(%d) err = %v, want %q", tc.cut, err, tc.want)
		} else if kind, ok := moelua.ErrorKindOf(err); !ok || kind != moelua.ErrorSyntax {
			t.Fatalf("trunc(%d) kind = (%v, %v), want ErrorSyntax", tc.cut, kind, ok)
		}
	}

	// Template clone with 'B' closure & JIT global cache release after State.Close.
	tmpl, err := moelua.NewTemplate(func(ts *moelua.State) error {
		fn, err := ts.LoadBytes("=tf", dumpSmall, moelua.WithLoadMode("B"))
		if err != nil {
			return err
		}
		return ts.SetGlobal("RUN_FIXED", fn)
	})
	mustOK(t, err)
	cs, err := tmpl.NewState()
	mustOK(t, err)
	defer cs.Close()
	if res, err := cs.DoString(`X = 0; local r = RUN_FIXED(); return r, X, #Y`); err != nil || len(res) != 3 || res[0].Int() != 10 || res[1].Int() != 1000 || res[2].Int() != 1000 {
		t.Fatalf("Template RUN_FIXED = (%v, %v)", res, err)
	}
	runJIT := func() (weak.Pointer[byte], bool) {
		sj := mustNewState(t, moelua.WithJIT())
		defer sj.Close()
		raw := make([]byte, len(trBin), 1<<20)
		copy(raw, trBin)
		wp := weak.Make(&raw[0])
		pin, err := sj.Pin(mustV(sj.LoadBytes("=jf", raw, moelua.WithLoadMode("B"))))
		mustOK(t, err)
		for range 12 {
			mustV(sj.Call1(pin.Value()))
		}
		pin.Release()
		_ = sj.CollectGarbage()
		_ = sj.CollectGarbage()
		runtime.KeepAlive(raw)
		return wp, sj.JITEnabled()
	}
	if wp, jitOn := runJIT(); jitOn {
		for range 4 {
			runtime.GC()
		}
		if wp.Value() != nil {
			t.Fatalf("JIT cache retained fixed-buffer backing array after State.Close")
		}
	}
}

func TestStateDumpAndRoundTrip(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()
	mustV := mustValFn(t)

	var nilState *moelua.State
	if _, err := nilState.Dump(moelua.Nil(), false); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("nil Dump err = %v", err)
	}
	printFn, _ := s.GetGlobal("print")
	goFn := mustV(s.NewFunc("g", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) { return nil, nil }))
	for _, bad := range []moelua.Value{moelua.Nil(), printFn, goFn} {
		if _, err := s.Dump(bad, false); err == nil || !strings.Contains(err.Error(), "Lua function expected") {
			t.Fatalf("Dump(%v) err = %v", bad, err)
		}
	}

	// Inner closure Dump/DumpTo parity vs string.dump, writer fail-fast, upvalue rebind, and PF_FIXED round-trip.
	res, err := s.DoString(`
		local a, b, long = 10, 20, string.rep("Z", 60)
		local fn = function(x, ...t) return a + b + x + t.n, long end
		return fn, string.dump(fn, false), string.dump(fn, true)
	`)
	mustOK(t, err)
	innerFn := res[0]
	wantFull, _ := s.ToString(res[1])
	wantStrip, _ := s.ToString(res[2])
	if err := s.DumpTo(nil, innerFn, false); err == nil {
		t.Fatalf("DumpTo(nil) succeeded")
	}
	gotFull, err := s.Dump(innerFn, false)
	mustOK(t, err)
	if string(gotFull) != wantFull {
		t.Fatalf("Dump(full) mismatch")
	}
	var streamed bytes.Buffer
	if err := s.DumpTo(&streamed, innerFn, true); err != nil || streamed.String() != wantStrip {
		t.Fatalf("DumpTo(strip) mismatch: %v", err)
	}
	boom, calls := errors.New("stop"), 0
	if err := s.DumpTo(funcWriter(func([]byte) (int, error) { calls++; return 0, boom }), innerFn, false); !errors.Is(err, boom) || calls != 1 {
		t.Fatalf("DumpTo fail: err=%v calls=%d", err, calls)
	}
	reloaded := mustV(s.LoadBytes("=ri", gotFull, moelua.WithLoadMode("b")))
	_, _, _ = s.SetFuncUpvalue(reloaded, 1, moelua.Int(100))
	_, _, _ = s.SetFuncUpvalue(reloaded, 2, moelua.Int(200))
	if r, err := s.Call(reloaded, moelua.Int(5), moelua.Int(1), moelua.Int(2)); err != nil || len(r) != 2 || r[0].Int() != 307 {
		t.Fatalf("reloaded call = (%v, %v)", r, err)
	}
	dumpedFixed, err := s.Dump(mustV(s.LoadBytes("=fi", gotFull, moelua.WithLoadMode("B"))), false)
	mustOK(t, err)
	diffs := 0
	for i := range gotFull {
		if dumpedFixed[i] != gotFull[i] {
			diffs++
			if dumpedFixed[i] != gotFull[i]|bytecode.PFFixed {
				t.Fatalf("byte %d = 0x%02x, want 0x%02x", i, dumpedFixed[i], gotFull[i]|bytecode.PFFixed)
			}
		}
	}
	if diffs != 1 {
		t.Fatalf("expected 1 PF_FIXED byte diff, got %d", diffs)
	}
	if da, err := s.Dump(mustV(s.LoadBytes("=rn", dumpedFixed, moelua.WithLoadMode("b"))), false); err != nil || !bytes.Equal(da, gotFull) {
		t.Fatalf("normal reload did not clear PF_FIXED: err=%v", err)
	}

	// GC + Arena churn inside multi-flush writer keeps unpinned closure live; close aborts on 1st Write.
	bigSrc := `return "` + strings.Repeat("A", 5000) + `", "` + strings.Repeat("B", 5000) + `"`
	bigFn := mustV(s.LoadString("=bg", bigSrc))
	wantBig, err := s.Dump(bigFn, false)
	mustOK(t, err)
	var gcOut bytes.Buffer
	gcCalls, liveChecked := 0, false
	if err := s.DumpTo(funcWriter(func(p []byte) (int, error) {
		gcCalls++
		_ = s.CollectGarbage()
		_ = s.CollectGarbage()
		for range 8 {
			_, _ = s.NewTable(0, 1)
		}
		if gcCalls == 2 {
			if r, err := s.Call(bigFn); err != nil || len(r) != 2 {
				return 0, fmt.Errorf("bigFn not live during DumpTo GC: res=%v err=%v", r, err)
			} else if a, _ := s.ToString(r[0]); len(a) != 5000 {
				return 0, fmt.Errorf("bigFn result[0] len = %d, want 5000", len(a))
			}
			liveChecked = true
		}
		return gcOut.Write(p)
	}), bigFn, false); err != nil || gcCalls < 2 || !liveChecked || !bytes.Equal(gcOut.Bytes(), wantBig) {
		t.Fatalf("DumpTo GC: err=%v calls=%d live=%v eq=%v", err, gcCalls, liveChecked, bytes.Equal(gcOut.Bytes(), wantBig))
	}
	for _, limit := range []int64{0, 1 << 20} {
		sc := mustNewState(t)
		if limit > 0 {
			sc.SetMemoryLimit(limit)
		}
		fn := mustV(sc.LoadString("=cw", bigSrc))
		wCalls := 0
		err := sc.DumpTo(funcWriter(func(p []byte) (int, error) {
			wCalls++
			if wCalls == 1 {
				sc.Close()
			}
			return len(p), nil
		}), fn, false)
		if !errors.Is(err, moelua.ErrStateClosed) || wCalls != 1 {
			t.Fatalf("DumpTo close(limit=%d): err=%v calls=%d", limit, err, wCalls)
		}
	}

	// Plain io.Writer (non-StringWriter) streams 256 KiB under 8 KiB headroom with <= 4096 B writes.
	recRes := newTestMemResource("dump", 0)
	sRes := mustNewState(t, moelua.WithMemoryResource(recRes))
	_, bigBin := mustCompileDump(t, "=rd", `return "`+strings.Repeat("Q", 256*1024)+`"`, false)
	pinRes, err := sRes.Pin(mustV(sRes.LoadBytes("=rd", bigBin, moelua.WithLoadMode("B"))))
	mustOK(t, err)
	_ = sRes.CollectGarbage()
	sRes.SetMemoryLimit(sRes.MemoryStats().Budget() + 8192)
	maxPiece, totalWrote := 0, 0
	if err := sRes.DumpTo(funcWriter(func(p []byte) (int, error) {
		maxPiece = max(maxPiece, len(p))
		totalWrote += len(p)
		return len(p), nil
	}), pinRes.Value(), false); err != nil || totalWrote != len(bigBin) || maxPiece > 4096 {
		t.Fatalf("DumpTo(plain) err=%v wrote=%d/%d maxPiece=%d", err, totalWrote, len(bigBin), maxPiece)
	}
	sRes.SetMemoryLimit(0)
	outBytes, err := sRes.Dump(pinRes.Value(), false)
	mustOK(t, err)
	pinRes.Release()
	sRes.Close()
	if len(recRes.live) != 0 || recRes.liveBytes != 0 || recRes.badFrees != 0 {
		t.Fatalf("MemoryResource leaked: live=%d bytes=%d badFrees=%d", len(recRes.live), recRes.liveBytes, recRes.badFrees)
	}
	_, err = moelua.LoadChunk(outBytes)
	mustOK(t, err)
}
