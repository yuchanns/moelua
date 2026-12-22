package moelua_test

import (
	"bufio"
	"bytes"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yuchanns/moelua"
)

type retainingWriter struct{ chunks []string }

func (w *retainingWriter) Write(p []byte) (int, error) {
	w.chunks = append(w.chunks, string(p))
	return len(p), nil
}

func (w *retainingWriter) WriteString(s string) (int, error) {
	w.chunks = append(w.chunks, s)
	return len(s), nil
}

func mustExtStr(t *testing.T, s *moelua.State, data []byte, rel func([]byte)) moelua.Value {
	t.Helper()
	v, err := s.NewExternalString(data, rel)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestExternalStringLua55Semantics(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	var ownedFreed int
	mustOK(t, s.RegisterFunc1("externKstr", func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
		str, ok := st.ToString(args[0])
		if !ok {
			return moelua.Nil(), errors.New("string expected")
		}
		return st.NewExternalString([]byte(str), nil)
	}))
	mustOK(t, s.RegisterFunc1("externstr", func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
		str, ok := st.ToString(args[0])
		if !ok {
			return moelua.Nil(), errors.New("string expected")
		}
		var called int
		return st.NewExternalString([]byte(str), func(b []byte) {
			called++
			if called != 1 {
				t.Errorf("release callback called %d times", called)
			}
			for i := range b {
				b[i] = 0xFF
			}
			ownedFreed++
		})
	}))
	mustOK(t, s.RegisterFunc1("freedCount", func(_ *moelua.State, _ []moelua.Value) (moelua.Value, error) {
		return moelua.Int(int64(ownedFreed)), nil
	}))

	// Mirror PUC-Rio Lua 5.5.1 testes/strings.lua:533-560 & testes/attrib.lua:335-352,
	// plus vararg, weak table, metamethod, frozen _G, stdlib, and concat/sub ownership checks.
	if _, err := s.DoString(`
		local t = {}
		for _, len in ipairs{0, 5, 40, 41, 1000} do
			local str = string.rep("a", len)
			local str1, str2 = externstr(str), externKstr(str)
			assert(type(str1) == "string" and #str1 == len and str == str1 and rawequal(str, str1) and rawequal(str1, str2))
			t[str1] = 20; assert(t[str] == 20 and t[str1] == 20)
			t[str] = 10; assert(t[str1] == 10 and t[str2] == 10)
			local tt = {[str1] = str1}
			assert(next(tt) == str1 and next(tt, str1) == nil and tt[str] == str and tt[str2] == str)
			t[str2] = nil; assert(t[str] == nil and t[str1] == nil)
		end

		local n, n0 = externstr("n"), externstr("n\0")
		local function aux(...t) assert(t[n0] == nil); return t[n] end
		local function auxMat(...t) local _ = next(t); assert(t[n0] == nil); return t[n] end
		assert(aux(10, 20, 30) == 3 and auxMat(10, 20, 30, 40) == 4)

		local wk = setmetatable({}, {[externstr("__mode")] = externstr("kv")})
		wk[{}] = externstr("dead-weak-val")
		collectgarbage()
		assert(next(wk) == nil)
		local wkStr = setmetatable({[externstr(string.rep("w", 64))] = 123}, {__mode = "k"})
		local wvStr = setmetatable({externstr(string.rep("v", 64))}, {__mode = "v"})
		collectgarbage()
		assert(wkStr[string.rep("w", 64)] == 123 and wvStr[1] == string.rep("v", 64))

		local mt = {}
		local obj = setmetatable({}, mt)
		assert(obj.field == nil)
		mt[externstr("__index")] = { field = 42 }
		assert(obj.field == 42 and _G[externstr("tostring")] == tostring and _G[externKstr("print")] == print)

		local s1 = externstr("abc123def")
		assert(string.sub(s1, 4, 6) == "123" and string.byte(s1, 1) == 97)
		assert(string.format("%s:%q", s1, externstr("hi")) == 'abc123def:"hi"')
		assert((string.gsub(s1, "%d+", externstr("XYZ"))) == "abcXYZdef")
		local pieces = {}
		for w in string.gmatch(externstr("k1=v1 k2=v2"), "%w+") do pieces[#pieces + 1] = w end
		assert(table.concat(pieces, externstr(",")) == "k1,v1,k2,v2")
		assert(tonumber(externstr("ff"), 16) == 255 and select(externstr("#"), 1, 2, 3) == 3)
		assert(assert(load(externstr("return 6 * 7"), externstr("=extchunk")))() == 42)
		local arr = {externstr("c"), externstr("a"), externstr("b")}
		table.sort(arr); assert(table.concat(arr) == "abc")

		-- Ownership (PUC-Rio lvm.c:671,699-703 & lstrlib.c:85-93): short "" retains external
		-- operand; empty external and full string.sub detach it.
		local function checkOwn(op, wantWhileLive)
			collectgarbage()
			local base, r = freedCount(), nil
			do local x = externstr(string.rep("z", 64)); r = op(x) end
			collectgarbage()
			assert(freedCount() - base == wantWhileLive and #r == 64)
			r = nil; collectgarbage()
			assert(freedCount() - base == 1)
		end
		checkOwn(function(x) return x .. "" end, 0)
		checkOwn(function(x) return "" .. x end, 0)
		checkOwn(function(x) return "" .. x .. "" end, 0)
		checkOwn(function(x) return x .. externKstr("") end, 1)
		checkOwn(function(x) return string.sub(x, 1) end, 1)
		-- External "not enough memory" is not the canonical short error object (lapi.c:1264):
		-- xpcall message handler must run for external strings and skip for detached short strings.
		local okExt, errExt = xpcall(error, function() return "handled" end, externstr("not enough memory"), 0)
		assert(not okExt and errExt == "handled")
		local okSub, errSub = xpcall(error, function() return "handled" end, externstr("not enough memory"):sub(1), 0)
		assert(not okSub and errSub == "not enough memory")
	`); err != nil {
		t.Fatalf("DoString failed: %v", err)
	}
	mustOK(t, s.CollectGarbage())
}

func TestExternalStringLifetimeAndAccounting(t *testing.T) {
	// 1. Nil and closed State invoke release once before returning ErrStateClosed.
	var nilState *moelua.State
	closed := mustNewState(t)
	closed.Close()
	for _, st := range []*moelua.State{nilState, closed} {
		var calls int
		if v, err := st.NewExternalString([]byte("x"), func([]byte) { calls++ }); !v.IsNil() || !errors.Is(err, moelua.ErrStateClosed) || calls != 1 {
			t.Fatalf("closed/nil state: v=%v err=%v calls=%d", v, err, calls)
		}
	}

	// 2. Incremental & generational GC: header-only billing, concat/sub under 64 KiB budget,
	// GoRefs slot reuse, string.format %s rooting across GC, and empty-slice release on Close.
	for _, mode := range []moelua.GCMode{moelua.GCIncremental, moelua.GCGenerational} {
		s := mustNewState(t)
		if _, err := s.SetGCMode(mode); err != nil {
			t.Fatal(err)
		}
		mustOK(t, s.CollectGarbage())
		baseLive := s.MemoryStats().Live
		s.SetMemoryLimit(s.MemoryUsage() + 64*1024)

		// Header-only Live accounting + ToString detachment + exact Live return after GC.
		var releaseCount int
		v := mustExtStr(t, s, bytes.Repeat([]byte("M"), 1<<20), func(b []byte) {
			releaseCount++
			b[0] = 'X'
		})
		if deltaLive := s.MemoryStats().Live - baseLive; deltaLive <= 0 || deltaLive > 128 {
			t.Fatalf("mode=%v deltaLive=%d, want (0, 128]", mode, deltaLive)
		}
		copied, ok := s.ToString(v)
		if !ok || len(copied) != 1<<20 || copied[0] != 'M' {
			t.Fatalf("ToString mismatch: ok=%v len=%d", ok, len(copied))
		}
		mustOK(t, s.CollectGarbage())
		if releaseCount != 1 || copied[0] != 'M' || s.MemoryStats().Live != baseLive {
			t.Fatalf("mode=%v post-GC: release=%d copied[0]=%q live=%d/%d", mode, releaseCount, copied[0], s.MemoryStats().Live, baseLive)
		}

		// Concat/sub MemoryLimit behavior on 1 MiB external string under 64 KiB budget.
		mustOK(t, s.SetGlobal("BIG", mustExtStr(t, s, bytes.Repeat([]byte("M"), 1<<20), nil)))
		mustOK(t, s.SetGlobal("EMPTY_EXT", mustExtStr(t, s, nil, nil)))
		for _, expr := range []string{`return BIG .. ""`, `return "" .. BIG`, `return "" .. BIG .. ""`} {
			if res, err := s.DoString(expr); err != nil || len(res) != 1 {
				t.Fatalf("mode=%v %s failed under 64 KiB budget: %v", mode, expr, err)
			}
		}
		for _, expr := range []string{`return string.sub(BIG, 1)`, `return BIG .. EMPTY_EXT`} {
			if _, err := s.DoString(expr); err == nil {
				t.Fatalf("mode=%v %s unexpectedly succeeded under 64 KiB budget", mode, expr)
			} else if kind, ok := moelua.ErrorKindOf(err); !ok || kind != moelua.ErrorMemory {
				t.Fatalf("mode=%v %s got err=%v, want ErrorMemory", mode, expr, err)
			}
		}
		mustOK(t, s.SetGlobal("BIG", moelua.Nil()))
		mustOK(t, s.SetGlobal("EMPTY_EXT", moelua.Nil()))
		s.SetMemoryLimit(0)
		mustOK(t, s.CollectGarbage())

		// GoRefs slot reuse: steady MemoryUsage and Live across create+GC cycles after warm-up.
		var warmUsage, warmLive int64
		for i := range 5 {
			var rel int
			mustExtStr(t, s, []byte("reuse-slot"), func([]byte) { rel++ })
			mustOK(t, s.CollectGarbage())
			if rel != 1 {
				t.Fatalf("mode=%v slot reuse[%d]: rel=%d want 1", mode, i, rel)
			}
			if i == 0 {
				warmUsage, warmLive = s.MemoryUsage(), s.MemoryStats().Live
			} else if s.MemoryUsage() != warmUsage || s.MemoryStats().Live != warmLive {
				t.Fatalf("mode=%v slot reuse[%d]: usage=%d/%d live=%d/%d", mode, i, s.MemoryUsage(), warmUsage, s.MemoryStats().Live, warmLive)
			}
		}

		// string.format("%s", obj) must keep __tostring's temporary external string rooted
		// across luaBufBox first-spill GC (lstrlib.c:1359-1374 + lauxlib.c:663-670).
		var fmtRel int
		mustOK(t, s.RegisterFunc1("makeFmtExt", func(st *moelua.State, _ []moelua.Value) (moelua.Value, error) {
			ev, err := st.NewExternalString(bytes.Repeat([]byte("X"), 4096), func(b []byte) {
				fmtRel++
				for i := range b {
					b[i] = '!'
				}
			})
			if err != nil {
				return moelua.Nil(), err
			}
			return ev, st.RestartGC()
		}))
		if _, err := s.SetGCParam(moelua.GCParamStepMul, 0); err != nil {
			t.Fatal(err)
		}
		fmtRes, err := s.DoString(`return string.format("%s", setmetatable({}, {__tostring = makeFmtExt}))`)
		if err != nil || len(fmtRes) != 1 {
			t.Fatalf("mode=%v string.format failed: %v", mode, err)
		}
		if got, ok := s.ToString(fmtRes[0]); !ok || got != strings.Repeat("X", 4096) {
			t.Fatalf("mode=%v string.format corrupted __tostring result (Xs=%d)", mode, strings.Count(got, "X"))
		}

		// Empty nil and non-nil slices with release callback fire once on idempotent Close.
		var emptyNilCalls, emptySliceCalls int
		mustOK(t, s.SetGlobal("e1", mustExtStr(t, s, nil, func(b []byte) {
			if b != nil {
				t.Errorf("expected nil slice back")
			}
			emptyNilCalls++
		})))
		mustOK(t, s.SetGlobal("e2", mustExtStr(t, s, []byte{}, func(b []byte) {
			if b == nil || len(b) != 0 {
				t.Errorf("expected non-nil empty slice back")
			}
			emptySliceCalls++
		})))
		s.Close()
		s.Close()
		if emptyNilCalls != 1 || emptySliceCalls != 1 || fmtRel != 1 {
			t.Fatalf("mode=%v Close release counts = (%d, %d, fmt=%d), want (1, 1, 1)", mode, emptyNilCalls, emptySliceCalls, fmtRel)
		}
	}

	// 3. Output boundary (print via *bufio.Writer forwarding + warn via direct io.StringWriter),
	// tight MemoryLimit rejection, and post-creation GC self-close ownership contract.
	{
		var outSink, errSink retainingWriter
		outBuf := bufio.NewWriterSize(&outSink, 2)
		s := mustNewState(t, moelua.WithOutput(outBuf), moelua.WithErrorOutput(&errSink))
		var outRel, limitCalls, selfRel int
		mustOK(t, s.SetGlobal("EXT", mustExtStr(t, s, []byte("blue"), func(b []byte) {
			outRel++
			copy(b, "red!")
		})))
		if _, err := s.DoString(`warn("@on"); print(EXT); warn(EXT); EXT = nil; collectgarbage()`); err != nil {
			t.Fatal(err)
		}
		mustOK(t, outBuf.Flush())
		if outRel != 1 || strings.Join(outSink.chunks, "") != "blue\n" || strings.Join(errSink.chunks, "") != "Lua warning: blue\n" {
			t.Fatalf("output escaped borrowed view: rel=%d out=%q err=%q", outRel, outSink.chunks, errSink.chunks)
		}

		catHit, err := s.DoString(`return function(x) return x .. "nt" end`)
		if err != nil {
			t.Fatal(err)
		}
		priExt := mustExtStr(t, s, []byte("pri"), nil)
		mustOK(t, s.SetGlobal("CAT_HIT", catHit[0]))
		mustOK(t, s.SetGlobal("PRI_EXT", priExt))
		mustOK(t, s.CollectGarbage())
		mustOK(t, s.CollectGarbage())
		baseLive := s.MemoryStats().Live
		s.SetMemoryLimit(s.MemoryUsage())
		if got, err := s.Call1(catHit[0], priExt); err != nil {
			t.Fatalf("short concat hit under 0 headroom failed: %v", err)
		} else if sv, ok := s.ToString(got); !ok || sv != "print" {
			t.Fatalf("short concat hit = %q (%v), want print", sv, ok)
		}
		if v, err := s.NewExternalString([]byte("too-tight"), func([]byte) { limitCalls++ }); !v.IsNil() || limitCalls != 1 {
			t.Fatalf("tight MemoryLimit: v=%v err=%v calls=%d", v, err, limitCalls)
		} else if kind, ok := moelua.ErrorKindOf(err); !ok || kind != moelua.ErrorMemory {
			t.Fatalf("tight MemoryLimit: err=%v, want ErrorMemory", err)
		}
		s.SetMemoryLimit(0)
		mustOK(t, s.CollectGarbage())
		if s.MemoryStats().Live != baseLive {
			t.Fatalf("tight MemoryLimit leaked Live: %d != %d", s.MemoryStats().Live, baseLive)
		}

		if _, err := s.SetGCParam(moelua.GCParamStepMul, 0); err != nil {
			t.Fatal(err)
		}
		var selfErr error
		var selfValNil bool
		mustOK(t, s.RegisterFunc1("makeSelfExt", func(st *moelua.State, _ []moelua.Value) (moelua.Value, error) {
			if err := st.RestartGC(); err != nil {
				return moelua.Nil(), err
			}
			v, err := st.NewExternalString([]byte("owned-on-self-close"), func([]byte) { selfRel++ })
			selfValNil, selfErr = v.IsNil(), err
			return v, err
		}))
		if _, err := s.DoString(`
			-- OP_CONCAT post-instruction checkGC (lvm.c:1636): fires on x.."" and after non-yielding
			-- __concat without arming intermediate native calls (math.abs inside __concat).
			collectgarbage("incremental")
			local flag = 0
			local obj = setmetatable({}, {__concat = function() math.abs(42); return flag end})
			local function probeGC(fn)
				collectgarbage(); collectgarbage("stop")
				flag = 0
				local t = setmetatable({}, {__gc = function() flag = 1 end}); t = nil
				collectgarbage("restart")
				local r = fn()
				return r, flag
			end
			local r1, a1 = probeGC(function() return PRI_EXT .. "" end)
			local r2, a2 = probeGC(function() return obj .. "x" .. "b" end)
			assert(r1 == "pri" and a1 == 1 and r2 == 0 and a2 == 1)

			collectgarbage("collect"); collectgarbage("stop")
			local co = coroutine.create(function()
				local u = setmetatable({}, {__gc = function() coroutine.close() end})
				u = nil
				return makeSelfExt()
			end)
			assert(coroutine.resume(co) == true and coroutine.status(co) == "dead")
		`); err != nil {
			t.Fatal(err)
		}
		if !selfValNil || selfErr == nil || selfRel != 0 {
			t.Fatalf("self-close: nil=%v err=%v selfRel=%d, want true, non-nil, 0", selfValNil, selfErr, selfRel)
		}
		s.Close()
		if selfRel != 1 {
			t.Fatalf("self-close release after Close = %d, want 1", selfRel)
		}
	}

	// 4. Capped MemoryResource OOM + emergency-GC recovery + clean release.
	{
		res := newTestMemResource("extstr-cap", 0)
		s := mustNewState(t, moelua.WithLibs(moelua.LibBase), moelua.WithMemoryResource(res))
		holder, err := s.NewTable(4096, 0)
		if err != nil {
			t.Fatal(err)
		}
		mustOK(t, s.SetGlobal("HOLDER", holder.Value()))
		seedVal, err := s.NewString("seed")
		if err != nil {
			t.Fatal(err)
		}
		for i := int64(1); i <= 4096; i++ {
			mustOK(t, holder.SetInt(i, seedVal))
		}
		mustOK(t, s.CollectGarbage())
		res.capBytes = res.liveBytes
		var keptCalls int
		var count int64
		oomHit := false
		for i := int64(1); i <= 4096; i++ {
			var calls int
			v, cerr := s.NewExternalString([]byte("res-capped"), func([]byte) { calls++; keptCalls++ })
			if cerr != nil {
				if kind, ok := moelua.ErrorKindOf(cerr); !ok || kind != moelua.ErrorMemory || calls != 1 {
					t.Fatalf("capped MemoryResource OOM: err=%v calls=%d", cerr, calls)
				}
				oomHit = true
				break
			}
			mustOK(t, holder.SetInt(i, v))
			count = i
		}
		if !oomHit || count == 0 {
			t.Fatalf("expected capped MemoryResource OOM (oomHit=%v count=%d)", oomHit, count)
		}
		mustOK(t, holder.SetInt(1, moelua.Nil()))
		var recoveredCalls int
		mustOK(t, holder.SetInt(1, mustExtStr(t, s, []byte("res-recovered"), func([]byte) { recoveredCalls++ })))
		res.capBytes = 0
		s.Close()
		if keptCalls != int(count+1) || recoveredCalls != 1 {
			t.Fatalf("release counts = (%d, %d), want (%d, 1)", keptCalls, recoveredCalls, count+1)
		}
		res.assertClean(t)
	}
}

func TestExternalStringTemplateDetachmentAndClones(t *testing.T) {
	var failedRel int
	if _, err := moelua.NewTemplate(func(s *moelua.State) error {
		mustOK(t, s.SetGlobal("ext", mustExtStr(t, s, []byte("aborted"), func([]byte) { failedRel++ })))
		return errors.New("abort setup")
	}); err == nil || failedRel != 1 {
		t.Fatalf("aborted template: err=%v failedRel=%d", err, failedRel)
	}

	var rels [6]atomic.Int32
	poison := func(idx int) func([]byte) {
		return func(b []byte) {
			rels[idx].Add(1)
			for i := range b {
				b[i] = 0xEE
			}
		}
	}
	unownedBuf := []byte("unowned-template-ext-data")
	tmplRes := newTestMemResource("tmpl-extstr", 0)
	tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
		mustExtStr(t, s, []byte("dead"), poison(0))
		mustOK(t, s.SetGlobal("E_SHORT", mustExtStr(t, s, []byte("not enough memory"), poison(1))))
		mustOK(t, s.SetGlobal("E_EMPTY", mustExtStr(t, s, []byte{}, poison(2))))
		mustOK(t, s.SetGlobal("E_LONG", mustExtStr(t, s, []byte(strings.Repeat("V", 80)), poison(3))))
		mustOK(t, s.SetGlobal("E_UNOWNED", mustExtStr(t, s, unownedBuf, nil)))
		tbl, err := s.NewTable(0, 2)
		if err != nil {
			return err
		}
		if err := tbl.Set(mustExtStr(t, s, []byte(strings.Repeat("K", 72)), poison(4)), moelua.Int(999)); err != nil {
			return err
		}
		mustOK(t, s.SetGlobal("E_TBL", tbl.Value()))
		mustOK(t, s.SetGlobal("E_GM_SRC", mustExtStr(t, s, []byte("a1 b2 c3"), poison(5))))
		_, err = s.DoString(`E_GM = string.gmatch(E_GM_SRC, "%a%d"); E_GM_SRC = nil`)
		return err
	}, moelua.WithMemoryResource(tmplRes))
	if err != nil {
		t.Fatalf("NewTemplate: %v", err)
	}
	tmplRes.assertClean(t)
	for i := range unownedBuf {
		unownedBuf[i] = 'Z'
	}
	checkRels := func(stage string) {
		for i := range rels {
			if got := rels[i].Load(); got != 1 {
				t.Fatalf("%s: rels[%d] = %d, want 1", stage, i, got)
			}
		}
	}
	checkRels("after NewTemplate")

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cs, err := tmpl.NewState()
			if err != nil {
				errCh <- err
				return
			}
			defer cs.Close()
			if _, err := cs.DoString(`
				local h = function(e) return "caught " .. e end
				local ok1, r1 = xpcall(error, h, E_SHORT, 0)
				local ok2, r2 = xpcall(error, h, E_SHORT .. "", 0)
				local ok3, r3 = xpcall(error, h, E_SHORT .. E_EMPTY, 0)
				assert(not ok1 and r1 == "caught not enough memory" and not ok2 and r2 == "caught not enough memory")
				assert(not ok3 and r3 == "not enough memory" and rawequal(E_SHORT, "not enough memory"))
				assert(E_EMPTY == "" and #E_EMPTY == 0 and E_LONG == string.rep("V", 80))
				assert(E_UNOWNED == "unowned-template-ext-data" and E_TBL[string.rep("K", 72)] == 999)
				local dynDict = {[true] = 1, [string.sub("unowned-template-ext-data", 1)] = 77}
				assert(dynDict[E_UNOWNED] == 77)
				local out = {}
				for tok in E_GM do out[#out + 1] = tok end
				assert(table.concat(out, ",") == "a1,b2,c3")
				E_SHORT, E_EMPTY, E_LONG, E_UNOWNED, E_TBL, E_GM = nil; collectgarbage()
			`); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("clone failed: %v", err)
	}
	checkRels("after 8 clones")
}
