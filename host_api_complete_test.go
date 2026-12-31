package moelua_test

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/yuchanns/moelua"
)

func TestHostThreadCallsAndStackValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []moelua.Option
	}{{"default", nil}, {"jit", []moelua.Option{moelua.WithJIT()}}} {
		t.Run(tc.name, func(t *testing.T) {
			s := mustNewState(t, tc.opts...)
			defer s.Close()

			// Empty thread via NewThread(): status=ThreadOK, StatusString="dead", empty stack.
			co, err := s.NewThread()
			mustOK(t, err)
			if sv, err := co.StackValues(); err != nil || len(sv) != 0 || co.Status() != moelua.ThreadOK || co.StatusString() != "dead" {
				t.Fatalf("NewThread() state=(%v,%q,%v,%v)", co.Status(), co.StatusString(), sv, err)
			}
			if _, _, err := co.Resume(); err == nil || !strings.Contains(err.Error(), "cannot resume dead coroutine") || co.Status() != moelua.ThreadOK {
				t.Fatalf("empty Resume err=%v status=%v", err, co.Status())
			}

			// Call / Call1 / CallProtected* on co observe running=co, ismain=false, isyieldable=false,
			// and main status="dead" at top level vs "normal" when called from Lua on main.
			mustOK(t, s.SetGlobal("co_ref", co.Value()))
			mustOK(t, s.SetGlobal("main_ref", s.MainThread().Value()))
			inspectFn, err := s.DoString(`return function(x, y) local cur, ismain = coroutine.running(); return cur == co_ref, ismain, coroutine.isyieldable(), coroutine.status(co_ref), coroutine.status(main_ref), x + y end`)
			mustOK(t, err)
			inspectPin, err := s.Pin(inspectFn[0])
			mustOK(t, err)
			defer inspectPin.Release()

			res, err := co.Call(inspectFn[0], moelua.Int(10), moelua.Int(32))
			mustOK(t, err)
			if len(res) != 6 || !res[0].IsTrue() || !res[1].IsFalse() || !res[2].IsFalse() || s.FormatValue(res[3]) != "running" || s.FormatValue(res[4]) != "dead" || res[5].Int() != 42 {
				t.Fatalf("top-level co.Call = %v", res)
			}
			if v1, err := co.Call1(inspectFn[0], moelua.Int(1), moelua.Int(2)); err != nil || !v1.IsTrue() {
				t.Fatalf("co.Call1 = (%v,%v), want true", v1, err)
			}
			mustOK(t, s.RegisterFunc("call_on_co", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
				return st.ThreadOf(args[0]).Call(args[1], args[2:]...)
			}))
			res, err = s.DoString(`return call_on_co(co_ref, function(a) return coroutine.status(co_ref), coroutine.status(main_ref), a * 2 end, 21)`)
			mustOK(t, err)
			if len(res) != 3 || s.FormatValue(res[0]) != "running" || s.FormatValue(res[1]) != "normal" || res[2].Int() != 42 {
				t.Fatalf("nested co.Call = %v", res)
			}

			// Protected calls with Lua & Go handlers leave co ThreadOK and immediately reusable.
			pf, err := s.DoString(`return function() error("kaboom") end, function(e) return "lua:" .. tostring(e) end`)
			mustOK(t, err)
			errFn, luaHandler := pf[0], pf[1]
			goH := func(st *moelua.State, v moelua.Value) (moelua.Value, error) {
				return st.NewString("go:" + st.FormatValue(v))
			}
			if _, e1 := co.CallProtected(errFn, luaHandler); e1 == nil || !strings.Contains(e1.Error(), "lua:") || !strings.Contains(e1.Error(), "kaboom") {
				t.Fatalf("co.CallProtected err = %v", e1)
			}
			if _, e2 := co.CallProtected1(errFn, luaHandler); e2 == nil || !strings.Contains(e2.Error(), "lua:") {
				t.Fatalf("co.CallProtected1 err = %v", e2)
			}
			if _, e3 := co.CallProtectedWithHandler(errFn, goH); e3 == nil || !strings.Contains(e3.Error(), "go:") {
				t.Fatalf("co.CallProtectedWithHandler err = %v", e3)
			}
			if _, e4 := co.CallProtected1WithHandler(errFn, goH); e4 == nil || !strings.Contains(e4.Error(), "go:") {
				t.Fatalf("co.CallProtected1WithHandler err = %v", e4)
			}
			if okVal, err := co.CallProtected1WithHandler(inspectFn[0], goH, moelua.Int(3), moelua.Int(4)); err != nil || !okVal.IsTrue() {
				t.Fatalf("co reuse after error = (%v,%v), want true", okVal, err)
			}

			// Top-level self-close on both an empty thread and a cleanly finished coroutine resets to ThreadOK/"dead".
			selfCloseFn, err := s.DoString(`tbc_log = {}; return function() local g <close> = setmetatable({}, {__close = function() tbc_log[#tbc_log+1] = "closed" end}); coroutine.close(coroutine.running()); tbc_log[#tbc_log+1] = "unreachable" end`)
			mustOK(t, err)
			if res, err := co.CallProtected(selfCloseFn[0], moelua.Nil()); err != nil || len(res) != 0 || co.Status() != moelua.ThreadOK || co.StatusString() != "dead" {
				t.Fatalf("self-close = (%v,%v,%v,%q)", res, err, co.Status(), co.StatusString())
			}
			if r, err := s.DoString(`return #tbc_log, tbc_log[1]`); err != nil || r[0].Int() != 1 || s.FormatValue(r[1]) != "closed" {
				t.Fatalf("self-close tbc_log = (%v, %v)", r, err)
			}
			finFn, err := s.DoString(`return function() return 1 end`)
			mustOK(t, err)
			reusedCo, err := s.NewThread(finFn[0], moelua.Int(999)) // extra args ignored
			mustOK(t, err)
			_, _, err = reusedCo.Resume()
			mustOK(t, err)
			if _, err := reusedCo.CallProtected(selfCloseFn[0], moelua.Nil()); err != nil || reusedCo.Status() != moelua.ThreadOK || reusedCo.StatusString() != "dead" {
				t.Fatalf("reused self-close err=%v status=(%v,%q)", err, reusedCo.Status(), reusedCo.StatusString())
			}

			// Cross-thread CallProtected on a ThreadNormal parent: coroutine.status(running)=="running" while self-close is rejected.
			var parent *moelua.Thread
			var normalCallErr error
			var depthBefore, depthAfter int
			var nestedStatus string
			mustOK(t, s.RegisterFunc("attack_parent", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
				child, _ := st.CurrentThread()
				if r, err := parent.CallProtected(args[1], moelua.Nil(), child.Value()); err != nil || len(r) != 2 {
					return nil, fmt.Errorf("nested status call = (%v,%v)", r, err)
				} else {
					nestedStatus = st.FormatValue(r[0]) + "," + st.FormatValue(r[1])
				}
				depthBefore, _ = parent.StackDepth()
				_, normalCallErr = parent.CallProtected(args[0], moelua.Nil())
				depthAfter, _ = parent.StackDepth()
				return []moelua.Value{moelua.Int(99)}, nil
			}))
			pRes, err := s.DoString(`local sc = function() coroutine.close(coroutine.running()) end; local cs = function(ch) return coroutine.status(coroutine.running()), coroutine.status(ch) end; local child = coroutine.create(function() return attack_parent(sc, cs) end); return coroutine.create(function() local ok, v = coroutine.resume(child); return "parent_after", ok, v end)`)
			mustOK(t, err)
			parent = s.ThreadOf(pRes[0])
			pr, py, perr := parent.Resume()
			mustOK(t, perr)
			if nestedStatus != "running,normal" || normalCallErr == nil || !strings.Contains(normalCallErr.Error(), "cannot close a normal coroutine") ||
				depthBefore != depthAfter || py || len(pr) != 3 || s.FormatValue(pr[0]) != "parent_after" || !pr[1].IsTrue() || pr[2].Int() != 99 {
				t.Fatalf("normal_selfclose mismatch: status=%q err=%v depth=%d->%d resume=(%v,y=%v)", nestedStatus, normalCallErr, depthBefore, depthAfter, pr, py)
			}

			// Active-coroutine self-close via Call/Call1/CallProtected/CallProtected1 unwinds frames cleanly for defers & LIFO <close>.
			callModes := []func(*moelua.Thread, moelua.Value) error{
				func(th *moelua.Thread, fn moelua.Value) error { _, e := th.Call(fn); return e },
				func(th *moelua.Thread, fn moelua.Value) error { _, e := th.Call1(fn); return e },
				func(th *moelua.Thread, fn moelua.Value) error { _, e := th.CallProtected(fn, moelua.Nil()); return e },
				func(th *moelua.Thread, fn moelua.Value) error { _, e := th.CallProtected1(fn, moelua.Nil()); return e },
			}
			for mode, invoke := range callModes {
				var bufCloseErr, scopeCloseErr error
				var dBefore, dAfter int
				mustOK(t, s.RegisterFunc("here_selfclose", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
					cur, _ := st.CurrentThread()
					b, err := st.NewBuffer(2048)
					if err != nil {
						return nil, err
					}
					defer func() { bufCloseErr = b.Close() }()
					sc := st.OpenCloseScope()
					defer func() { scopeCloseErr = sc.Close(nil) }()
					dBefore, _ = cur.StackDepth()
					er := invoke(cur, args[0])
					dAfter, _ = cur.StackDepth()
					return nil, er
				}))
				cr, err := s.DoString(`local log = {}; local c = coroutine.create(function() local h <close> = setmetatable({}, {__close = function() log[#log+1] = "outer" end}); here_selfclose(function() local g <close> = setmetatable({}, {__close = function() log[#log+1] = "inner" end}); coroutine.close() end); return "bad" end); local ok, v = coroutine.resume(c); return ok, v, table.concat(log, ","), coroutine.status(c)`)
				mustOK(t, err)
				if dBefore != dAfter || bufCloseErr != nil || scopeCloseErr != nil || !cr[0].IsTrue() || !cr[1].IsNil() || s.FormatValue(cr[2]) != "inner,outer" || s.FormatValue(cr[3]) != "dead" {
					t.Fatalf("mode %d active self-close: depth=%d->%d buf=%v scope=%v res=%v", mode, dBefore, dAfter, bufCloseErr, scopeCloseErr, cr)
				}
			}

			// Cross-thread switch under tight MemoryLimit + full inline tempRoots keeps target Thread rooted across spill GC.
			for _, prot := range []bool{false, true} {
				mustOK(t, s.RegisterFunc("switch_spill", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
					mark := st.PinTempMark()
					defer st.UnpinTemp(mark)
					for range 8 {
						mustOK(t, st.PinTemp(args[0]))
					}
					for i := range 32 {
						_, _ = st.NewString(fmt.Sprintf("spill-gc-%06d-%s", i, strings.Repeat("x", 160)))
					}
					dst, err := st.NewThread()
					mustOK(t, err)
					st.SetMemoryLimit(st.MemoryUsage() + 1)
					var rv moelua.Value
					if prot {
						rv, err = dst.CallProtected1(args[0], moelua.Nil(), moelua.Int(41))
					} else {
						rv, err = dst.Call1(args[0], moelua.Int(41))
					}
					st.SetMemoryLimit(0)
					return []moelua.Value{rv}, err
				}))
				sr, err := s.DoString(`local c = coroutine.create(function() return switch_spill(function(x) return x + 1 end) end); return coroutine.resume(c)`)
				mustOK(t, err)
				if !sr[0].IsTrue() || sr[1].Int() != 42 {
					t.Fatalf("switch_spill(prot=%v) = %v, want (true, 42)", prot, sr)
				}
			}

			// Calling on main from inside an unpinned resumed coroutine keeps parent rooted across GC.
			mustOK(t, s.RegisterFunc("call_main_gc", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
				fn, err := st.LoadString("=gc_on_main", `collectgarbage("collect"); local cur, ismain = coroutine.running(); return ismain`)
				if err != nil {
					return nil, err
				}
				return st.MainThread().Call(fn)
			}))
			if parentRes, err := s.DoString(`local c = coroutine.create(function() return call_main_gc() end); return coroutine.resume(c)`); err != nil || !parentRes[0].IsTrue() || !parentRes[1].IsTrue() {
				t.Fatalf("call_main_gc = (%v,%v), want (true, true)", parentRes, err)
			}

			// Thread.StackValues across lifecycles: fresh, suspended, finished, multi-slot dead error, OOM dead, CallProtectedK TBC yield.
			arithErrFn, err := s.DoString(`return function(t) local x = 72; return t + 5 end`)
			mustOK(t, err)
			cErr, err := s.NewThread(arithErrFn[0])
			mustOK(t, err)
			if sv, err := cErr.StackValues(); err != nil || len(sv) != 1 || !s.RawEqual(sv[0], arithErrFn[0]) {
				t.Fatalf("fresh NewThread StackValues = (%v,%v), want [fn]", sv, err)
			}
			tblArg, err := s.NewTable(0, 1)
			mustOK(t, err)
			if _, _, err := cErr.Resume(tblArg.Value()); err == nil {
				t.Fatal("expected arith error")
			}
			// Must match C 5.5.1 lua_gettop(co) on unclosed dead frame: [table, number, nil, string, string] (5 slots, keeping live table arg).
			sv, err := cErr.StackValues()
			mustOK(t, err)
			if len(sv) != 5 || !sv[0].IsTable() || !sv[1].IsNumber() || !sv[4].IsString() {
				t.Fatalf("unclosed dead arith StackValues = %d slots (%v), want 5 slots starting with table,number and ending with error string", len(sv), sv)
			}
			if _, err := cErr.Call(inspectFn[0], moelua.Int(1), moelua.Int(2)); err == nil {
				t.Fatal("expected error calling on unclosed errored coroutine")
			}
			if err := cErr.Close(); err == nil {
				t.Fatal("cErr.Close() should return pending error")
			}
			if sv, err := cErr.StackValues(); err != nil || len(sv) != 0 {
				t.Fatalf("closed StackValues = (%v,%v), want empty", sv, err)
			}
			if _, err := cErr.Call1(inspectFn[0], moelua.Int(1), moelua.Int(2)); err != nil {
				t.Fatalf("Call1 after Close failed: %v", err)
			}

			// OOM inside coroutine before Close must preserve active frame slots plus "not enough memory":
			// both inside a C/native call (string.rep) and inside a Lua frame holding a live table arg.
			mustOK(t, s.CollectGarbage())
			s.SetMemoryLimit(s.MemoryUsage() + 65536)
			oomRes, err := s.DoString(`local co1 = coroutine.create(function(t) local x = 72; local big = string.rep("z", 1048576); return #big, t, x end); coroutine.resume(co1, {k = 1}); local co2 = coroutine.create(function(t) local a = {}; for i = 1, 100000 do a[i] = i end; return #a, t end); coroutine.resume(co2, {k = 2}); return co1, co2`)
			s.SetMemoryLimit(0)
			mustOK(t, err)
			oomCo1, oomCo2 := s.ThreadOf(oomRes[0]), s.ThreadOf(oomRes[1])
			if oomSV1, err := oomCo1.StackValues(); err != nil || len(oomSV1) != 4 || !oomSV1[0].IsString() || !oomSV1[1].IsNumber() || !oomSV1[2].IsUserdata() || !strings.Contains(s.FormatValue(oomSV1[3]), "not enough memory") {
				t.Fatalf("OOM native-frame StackValues = (%v,%v)", oomSV1, err)
			}
			if oomSV2, err := oomCo2.StackValues(); err != nil || len(oomSV2) < 2 || !oomSV2[0].IsTable() || !strings.Contains(s.FormatValue(oomSV2[len(oomSV2)-1]), "not enough memory") {
				t.Fatalf("OOM Lua-frame StackValues = (%v,%v)", oomSV2, err)
			}
			_, _ = oomCo1.Close(), oomCo2.Close()

			// CallProtectedK error unwind yielding inside <close> must not expose synthetic topProtected bool sentinel.
			mustOK(t, s.RegisterFunc("pcallk_yield_tbc", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
				return nil, st.CallProtectedK(args[0], moelua.Nil(), func(_ *moelua.State, _ []moelua.Value, cerr error) ([]moelua.Value, error) { return nil, cerr })
			}))
			pkRes, err := s.DoString(`local co = coroutine.create(function() return pcallk_yield_tbc(function() local g <close> = setmetatable({}, {__close = function() coroutine.yield("in_close") end}); error("boom") end, "arg_tail") end); coroutine.resume(co); return co`)
			mustOK(t, err)
			pkCo := s.ThreadOf(pkRes[0])
			pkSV, err := pkCo.StackValues()
			mustOK(t, err)
			for _, v := range pkSV {
				if v.IsBool() {
					t.Fatalf("CallProtectedK TBC yield StackValues leaked bool sentinel: %v", pkSV)
				}
			}
			mustOK(t, pkCo.Close())
		})
	}
}

func TestHostRuntimeHelpersAndExtra(t *testing.T) {
	type hostCtx struct{ id int }
	ctx := &hostCtx{id: 77}

	// WithExtra, SetExtra, Extra[T], and Template non-retention.
	tmpl, err := moelua.NewTemplate(func(st *moelua.State) error {
		got, ok := st.Extra[*hostCtx]()
		if !ok || got != ctx {
			return fmt.Errorf("setup Extra = (%v,%v), want %v", got, ok, ctx)
		}
		return st.ReserveTempRoots(32)
	}, moelua.WithExtra(ctx), moelua.WithLibs(moelua.LibBase))
	mustOK(t, err)

	s, err := tmpl.NewState()
	mustOK(t, err)
	defer s.Close()
	if _, ok := s.Extra[*hostCtx](); ok {
		t.Fatal("Template clone unexpectedly retained setup WithExtra")
	}
	s.SetExtra(ctx)
	if got, ok := s.Extra[*hostCtx](); !ok || got != ctx {
		t.Fatalf("Extra[*hostCtx] = (%v,%v), want %v", got, ok, ctx)
	}
	s.SetExtra(nil)
	if _, ok := s.Extra[*hostCtx](); ok {
		t.Fatal("Extra should be empty after SetExtra(nil)")
	}

	// ReserveTempRoots keeps backing warm across nested PinTemp/UnpinTemp under exact MemoryLimit.
	s2 := mustNewState(t, moelua.WithExtra(ctx))
	defer s2.Close()
	mustOK(t, s2.ReserveTempRoots(32))
	vals := make([]moelua.Value, 32)
	for i := range vals {
		tbl, err := s2.NewTable(0, 0)
		mustOK(t, err)
		vals[i] = tbl.Value()
	}
	s2.SetMemoryLimit(s2.MemoryUsage())
	for range 3 {
		m := s2.PinTempMark()
		for _, v := range vals {
			mustOK(t, s2.PinTemp(v))
		}
		s2.UnpinTemp(m)
	}
	s2.SetMemoryLimit(0)
	mustOK(t, s2.ReserveTempRoots(0))

	// StringView, InChildExec, LoadReader/DoReader WithLoadFileHeader (BOM + #!), DoString custom name.
	sv, err := s2.NewString("hello\x00world")
	mustOK(t, err)
	if view, ok := s2.StringView(sv); !ok || view != "hello\x00world" || s2.InChildExec() {
		t.Fatalf("StringView/InChildExec = (%q,%v,%v)", view, ok, s2.InChildExec())
	}
	if r, err := s2.DoReader("=bom", strings.NewReader("\xEF\xBB\xBF#!/usr/bin/env lua\nreturn 123\n"), moelua.WithLoadMode("t"), moelua.WithLoadFileHeader()); err != nil || len(r) != 1 || r[0].Int() != 123 {
		t.Fatalf("DoReader WithLoadFileHeader = (%v,%v), want 123", r, err)
	}
	if ch, err := moelua.Compile("=c", "return 1"); err != nil {
		t.Fatal(err)
	} else if _, err := s2.Load(ch, moelua.WithLoadFileHeader()); err == nil {
		t.Fatal("Load(*Chunk, WithLoadFileHeader()) should fail")
	}
	if r, err := s2.DoString(`return debug.getinfo(1, "S").source`, "@named.lua", "@ignored.lua"); err != nil || s2.FormatValue(r[0]) != "@named.lua" {
		t.Fatalf("DoString custom name = (%v,%v)", r, err)
	}

	// Unprotected inside CallProtectedWithHandler (using variadic Traceback).
	mustOK(t, s2.SetGlobal("u_val", moelua.Int(9)))
	errFn, err := s2.LoadString("=uerr", `error(setmetatable({}, {__tostring = function() return "custom-meta-err" end}))`)
	mustOK(t, err)
	_, perr := s2.CallProtectedWithHandler(errFn, func(st *moelua.State, ev moelua.Value) (moelua.Value, error) {
		u := st.Unprotected()
		g, gerr := u.GetGlobal("u_val")
		if gerr != nil || g.Int() != 9 {
			return moelua.Nil(), fmt.Errorf("Unprotected.GetGlobal=(%v,%v)", g, gerr)
		}
		res, ok, cerr := u.CallToStringMeta(ev)
		if cerr != nil || !ok || st.FormatValue(res) != "custom-meta-err" {
			return moelua.Nil(), fmt.Errorf("CallToStringMeta=(%v,%v,%v)", res, ok, cerr)
		}
		return u.Traceback(nil, 1, st.FormatValue(res))
	})
	if perr == nil || !strings.Contains(s2.FormatError(perr), "custom-meta-err") || !strings.Contains(s2.FormatError(perr), "stack traceback:") {
		t.Fatalf("Unprotected MessageHandler FormatError = %q", s2.FormatError(perr))
	}

	// FormatError safety: wrapped errors, State.Error, CloseScope.Close, Unprotected errors, live pinned GC survival, stale post-GC reuse, cross-State.
	_, liveErr := s2.DoString(`LIVE_ERR = setmetatable({id=42}, {__tostring = function(t) return "id=" .. t.id end}); error(LIVE_ERR)`)
	var liveLE *moelua.LuaError
	if !errors.As(liveErr, &liveLE) || s2.FormatError(s2.Error(liveLE.Val)) != "id=42" {
		t.Fatalf("expected *LuaError id=42, got %T", liveErr)
	}
	var scFmt, rawStrFmt, rawStrMsg, rawTblFmt string
	uProbeFn, err := s2.NewFunc("uprobe", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		if args[0].Int() == 0 {
			sc := st.OpenCloseScope()
			scFmt = st.FormatError(sc.Close(st.Error(args[1])))
			return nil, nil
		}
		key := "str_k"
		if args[0].Int() == 2 {
			key = "tbl_k"
		}
		_, uerr := st.Unprotected().GetGlobal(key)
		if args[0].Int() == 1 {
			rawStrMsg, rawStrFmt = uerr.Error(), st.FormatError(uerr)
		} else {
			rawTblFmt = st.FormatError(uerr)
		}
		return nil, uerr
	})
	mustOK(t, err)
	_, err = s2.DoString(`setmetatable(_G, {__index = function(_, k) if k == "tbl_k" then error(LIVE_ERR) elseif k == "str_k" then error("custom_str_boom") end end})`)
	mustOK(t, err)
	_, err = s2.Call(uProbeFn, moelua.Int(0), liveLE.Val)
	mustOK(t, err)
	_, _ = s2.CallProtected(uProbeFn, moelua.Nil(), moelua.Int(1))
	_, _ = s2.CallProtected(uProbeFn, moelua.Nil(), moelua.Int(2))
	_, _ = s2.DoString(`setmetatable(_G, nil)`)
	if scFmt != "id=42" || !strings.Contains(rawStrMsg, "custom_str_boom") || !strings.Contains(rawStrFmt, "custom_str_boom") || rawTblFmt != "id=42" {
		t.Fatalf("materialized error mismatch: sc=%q str=(%q,%q) tbl=%q", scFmt, rawStrMsg, rawStrFmt, rawTblFmt)
	}
	livePin, err := s2.Pin(liveLE.Val)
	mustOK(t, err)
	_, err = s2.DoString(`local a = {}; for i = 1, 50 do a[i] = {} end; collectgarbage("collect")`)
	mustOK(t, err)
	if got := s2.FormatError(liveErr); got != "id=42" {
		t.Fatalf("FormatError on live pinned object after GC = %q, want id=42", got)
	}
	livePin.Release()

	_, objErr := s2.DoString(`error(setmetatable({tag="orig"}, {__tostring = function(t) return "ts:" .. tostring(t.tag) end}))`)
	if got := s2.FormatError(fmt.Errorf("wrapped: %w", objErr)); got != "ts:orig" {
		t.Fatalf("FormatError(wrapped) = %q, want ts:orig", got)
	}
	_, err = s2.DoString(`collectgarbage("collect"); collectgarbage("collect"); local mt = {__tostring = function() return "WRONG_OBJECT" end}; local t = {}; for i = 1, 32 do t[i] = setmetatable({}, mt) end`)
	mustOK(t, err)
	if afterGC, cross := s2.FormatError(objErr), s.FormatError(objErr); afterGC != "error object is a table value" || cross != "error object is a table value" {
		t.Fatalf("FormatError post-GC/cross = (%q,%q), want fallback", afterGC, cross)
	}

	// Interrupt flag on root State.
	var intr atomic.Bool
	intr.Store(true)
	s2.SetInterruptFlag(&intr)
	_, ierr := s2.DoString(`local n = 0; for i = 1, 10000 do n = n + i end; return n`)
	s2.SetInterruptFlag(nil)
	if ierr == nil || !strings.Contains(ierr.Error(), "interrupted!") {
		t.Fatalf("SetInterruptFlag err = %v, want interrupted!", ierr)
	}
}

func TestHostIntrospectionAndAux(t *testing.T) {
	if moelua.LuaVersionNum != 505 || moelua.Version() != 505 {
		t.Fatalf("version = (%d, %v), want 505", moelua.LuaVersionNum, moelua.Version())
	}

	s := mustNewState(t, moelua.WithSeed(0x12345678))
	defer s.Close()

	// RawLen, Pointer, NumberToString.
	r, err := s.DoString(`return setmetatable({10, 20, 30}, {__len = function() return 999 end}), "abc\0def", function() end`)
	mustOK(t, err)
	tblVal, strVal, fnVal := r[0], r[1], r[2]
	udVal, err := s.NewUserdata("payload", 0)
	mustOK(t, err)
	if s.RawLen(tblVal) != 3 || s.RawLen(strVal) != 7 || s.RawLen(udVal) != 0 || s.RawLen(fnVal) != 0 || s.RawLen(moelua.Int(5)) != 0 {
		t.Fatalf("RawLen mismatch")
	}
	if s.Pointer(tblVal) == 0 || s.Pointer(strVal) == 0 || s.Pointer(fnVal) == 0 || s.Pointer(udVal) == 0 ||
		s.Pointer(moelua.LightUserdata(0xBEEF)) != 0xBEEF || s.Pointer(moelua.Int(42)) != 0 {
		t.Fatal("Pointer mismatch")
	}
	numStr, _ := s.NewString("123")
	ns1, ok1 := s.NumberToString(moelua.Int(-42))
	ns2, ok2 := s.NumberToString(moelua.Float(3.0))
	if !ok1 || ns1 != "-42" || !ok2 || ns2 != "3.0" || func() bool { _, ok := s.NumberToString(numStr); return ok }() {
		t.Fatalf("NumberToString mismatch: (%q,%v) (%q,%v)", ns1, ok1, ns2, ok2)
	}

	// GetSubTable: create, reuse, overwrite non-table, and keep unpinned proxy rooted across GC inside __index.
	rootTbl, err := s.NewTable(0, 2)
	mustOK(t, err)
	sub1, existed, err := s.GetSubTable(rootTbl.Value(), "sub")
	if err != nil || existed || sub1 == nil {
		t.Fatalf("first GetSubTable = (%v,%v,%v), want (tbl,false,nil)", sub1, existed, err)
	}
	if sub2, ex2, err := s.GetSubTable(rootTbl.Value(), "sub"); err != nil || !ex2 || !s.RawEqual(sub1.Value(), sub2.Value()) {
		t.Fatalf("second GetSubTable = (%v,%v,%v)", sub2, ex2, err)
	}
	proxyRes, err := s.DoString(`seen_dead = false; return setmetatable({}, {__index = function(t) t = nil; collectgarbage("collect"); collectgarbage("collect"); return nil end, __newindex = rawset, __gc = function() seen_dead = true end})`)
	mustOK(t, err)
	proxySub, existed, err := s.GetSubTable(proxyRes[0], "sub")
	mustOK(t, err)
	if deadCheck, err := s.DoString(`return seen_dead`); err != nil || existed || proxySub == nil || deadCheck[0].IsTrue() {
		t.Fatalf("GetSubTable proxy root failed: existed=%v sub=%v dead=%v err=%v", existed, proxySub, deadCheck, err)
	}

	// SetFuncs: Fn, Fn1, nil placeholder -> false, shared upvalues, and atomic rooting under tight MemoryLimit.
	libTbl, err := s.NewTable(0, 4)
	mustOK(t, err)
	upVal, err := s.NewString("shared-up")
	mustOK(t, err)
	mustOK(t, s.SetFuncs(libTbl, []moelua.FuncReg{
		{Name: "multi", Fn: func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			uv, _ := st.Upvalue(1)
			return []moelua.Value{uv, moelua.Int(1)}, nil
		}},
		{Name: "single", Fn1: func(st *moelua.State, _ []moelua.Value) (moelua.Value, error) { uv, _ := st.Upvalue(1); return uv, nil }},
		{Name: "placeholder"},
	}, upVal))
	mustOK(t, s.SetGlobal("mylib", libTbl.Value()))
	if res, err := s.DoString(`local a, b = mylib.multi(); return a == "shared-up" and b == 1 and mylib.single() == "shared-up" and mylib.placeholder == false`); err != nil || !res[0].IsTrue() {
		t.Fatalf("SetFuncs verification failed: %v %v", res, err)
	}

	// SetFuncs atomic rooting: fill all 8 inline tempRoots slots and force emergency GC on spill.
	sAtom := mustNewState(t, moelua.WithLibs(moelua.LibBase))
	defer sAtom.Close()
	atomMark := sAtom.PinTempMark()
	atomTbl, err := sAtom.NewTable(0, 2)
	mustOK(t, err)
	atomPin, err := sAtom.Pin(atomTbl.Value())
	mustOK(t, err)
	defer atomPin.Release()
	for range 8 {
		mustOK(t, sAtom.PinTemp(atomPin.Value()))
	}
	for range 64 {
		_, _ = sAtom.NewString(strings.Repeat("garbage-", 20))
	}
	wantUp := strings.Repeat("upval-live-", 6)
	unpinnedUp, err := sAtom.NewString(wantUp)
	mustOK(t, err)
	sAtom.SetMemoryLimit(sAtom.MemoryUsage() + 64)
	sfErr := sAtom.SetFuncs(atomTbl, []moelua.FuncReg{{
		Name: "read_up",
		Fn1:  func(st *moelua.State, _ []moelua.Value) (moelua.Value, error) { uv, _ := st.Upvalue(1); return uv, nil },
	}}, unpinnedUp)
	sAtom.SetMemoryLimit(0)
	sAtom.UnpinTemp(atomMark)
	for range 64 {
		_, _ = sAtom.NewString(strings.Repeat("OVERWRITTEN!", 6))
	}
	if sfErr == nil {
		mustOK(t, sAtom.SetGlobal("atomlib", atomPin.Value()))
		if ar, err := sAtom.DoString(`return atomlib.read_up()`); err != nil || sAtom.FormatValue(ar[0]) != wantUp {
			t.Fatalf("SetFuncs upvalue corrupted across tempRoots spill: got (%v,%v), want %q", ar, err, wantUp)
		}
	}

	// FileResult & ExecResult.
	if frOK, err := s.FileResult(nil, "a.txt"); err != nil || len(frOK) != 1 || !frOK[0].IsTrue() {
		t.Fatalf("FileResult(nil) = (%v,%v)", frOK, err)
	}
	if frErr, err := s.FileResult(syscall.ENOENT, "missing.lua"); err != nil || len(frErr) != 3 || !frErr[0].IsNil() || !strings.HasPrefix(s.FormatValue(frErr[1]), "missing.lua: ") || frErr[2].Int() != int64(syscall.ENOENT) {
		t.Fatalf("FileResult(ENOENT) = (%v,%v)", frErr, err)
	}
	if erOK, err := s.ExecResult(nil); err != nil || len(erOK) != 3 || !erOK[0].IsTrue() || s.FormatValue(erOK[1]) != "exit" || erOK[2].Int() != 0 {
		t.Fatalf("ExecResult(nil) = (%v,%v)", erOK, err)
	}
	if runtime.GOOS != "windows" {
		if erFail, err := s.ExecResult(exec.Command("/bin/sh", "-c", "exit 7").Run()); err != nil || len(erFail) != 3 || !erFail[0].IsNil() || s.FormatValue(erFail[1]) != "exit" || erFail[2].Int() != 7 {
			t.Fatalf("ExecResult(exit 7) = (%v,%v)", erFail, err)
		}
	}
	if erSpawn, err := s.ExecResult(exec.Command("definitely_nonexistent_moelua_bin_141").Run()); err != nil || len(erSpawn) != 3 || !erSpawn[0].IsNil() || s.FormatValue(erSpawn[1]) == "exit" {
		t.Fatalf("ExecResult(spawn fail) = (%v,%v)", erSpawn, err)
	}

	// WithSeed determinism: mixed frozen stdlib keys + dynamic string keys hash order must match across New and NewTemplate/NewState,
	// and Template.NewState must reject a conflicting WithSeed override.
	hashOrderScript := `local t, s = {}, {}; t[s] = 1; t[s] = nil; local f = {'type','next','print','sub','min','max','error','pairs','tostring','tonumber','select','pcall','xpcall','rawget','rawset','rawequal'}; for i = 1, #f do t[f[i]] = i end; for i = 1, 24 do t['dyn_key_' .. i] = 100 + i end; local out = {}; for k in pairs(t) do out[#out+1] = k end; return table.concat(out, ',')`
	seedTmpl, err := moelua.NewTemplate(nil, moelua.WithSeed(0xCAFEBABE), moelua.WithNoEnv())
	mustOK(t, err)
	sTmpl, err := seedTmpl.NewState()
	mustOK(t, err)
	seedStates := []*moelua.State{
		mustNewState(t, moelua.WithSeed(0xCAFEBABE), moelua.WithNoEnv()),
		mustNewState(t, moelua.WithSeed(0xCAFEBABE), moelua.WithNoEnv()),
		sTmpl,
		mustNewState(t, moelua.WithSeed(0x11112222), moelua.WithNoEnv()),
	}
	var seqs [4]string
	for i, st := range seedStates {
		defer st.Close()
		out, err := st.DoString(hashOrderScript)
		mustOK(t, err)
		seqs[i] = st.FormatValue(out[0])
	}
	if seqs[0] != seqs[1] || seqs[0] != seqs[2] || seqs[0] == seqs[3] {
		t.Fatalf("WithSeed hash-order mismatch: New1=%s New2=%s Tmpl=%s Diff=%s", seqs[0], seqs[1], seqs[2], seqs[3])
	}
	if _, err := seedTmpl.NewState(moelua.WithSeed(0x33334444)); err == nil {
		t.Fatal("Template.NewState with conflicting WithSeed should return an error")
	}
}

func TestHostBufferAndGsub(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	// Basic Buffer operations + io.Writer / io.Closer / WriteByte / WriteValue / WriteGsub / Reset.
	var _ io.Closer = (*moelua.Buffer)(nil)
	b, err := s.NewBuffer()
	mustOK(t, err)
	defer func() { _ = b.Close() }()
	ls, err := s.NewString("mid\x00val")
	mustOK(t, err)
	_, err = fmt.Fprintf(b, "prefix:")
	mustOK(t, err)
	for _, werr := range []error{b.WriteByte('['), b.WriteValue(ls), b.WriteByte(','), b.WriteValue(moelua.Int(42)), b.WriteByte(','), b.WriteValue(moelua.Float(2.5)), b.WriteByte(']')} {
		mustOK(t, werr)
	}
	if b.WriteValue(moelua.Bool(true)) == nil || b.Len() != len("prefix:[mid\x00val,42,2.5]") {
		t.Fatalf("Buffer basic checks failed: len=%d", b.Len())
	}
	b.Reset()
	mustOK(t, b.WriteGsub("a-b-a-b", "a", "XX"))
	if val, err := b.Finish(); err != nil {
		t.Fatal(err)
	} else if got, ok := s.ToString(val); !ok || got != "XX-b-XX-b" {
		t.Fatalf("Buffer.Finish = (%q,%v), want XX-b-XX-b", got, ok)
	}
	if _, err := b.WriteString("after"); !errors.Is(err, moelua.ErrBufferClosed) {
		t.Fatalf("WriteString after Finish = %v, want ErrBufferClosed", err)
	}
	mustOK(t, b.Close()) // idempotent

	// Buffer + CloseScope.ToClose in the same Go callback must not fail with TBC out-of-order.
	mustOK(t, s.RegisterFunc("buf_with_scope", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		buf, err := st.NewBuffer()
		mustOK(t, err)
		defer func() { _ = buf.Close() }()
		sc := st.OpenCloseScope()
		defer sc.Close(nil)
		_, err = sc.ToClose(args[0])
		mustOK(t, err)
		_, err = buf.WriteString(strings.Repeat("x", 2048))
		mustOK(t, err)
		v, err := buf.Finish()
		return []moelua.Value{v}, err
	}))
	if res, err := s.DoString(`return #buf_with_scope(setmetatable({}, {__close = function() end}))`); err != nil || res[0].Int() != 2048 {
		t.Fatalf("buf_with_scope = (%v,%v), want 2048", res, err)
	}

	// Cross-thread Buffer.Close must reject without clobbering another Thread's TBC slot.
	var leakedBuf *moelua.Buffer
	var crossCloseErr error
	var co2ClosedEarly bool
	mustOK(t, s.RegisterFunc("step_on_co2", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		sc := st.OpenCloseScope()
		defer sc.Close(nil)
		_, err := sc.ToClose(args[0])
		mustOK(t, err)
		crossCloseErr = leakedBuf.Close()
		r, _ := st.DoString(`return co2_closed`)
		co2ClosedEarly = len(r) > 0 && r[0].IsTrue()
		return nil, nil
	}))
	mustOK(t, s.RegisterFunc("outer_on_main", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		var err error
		leakedBuf, err = st.NewBuffer(2048, 9999) // extra size ignored
		mustOK(t, err)
		defer func() { _ = leakedBuf.Close() }()
		co2, err := st.NewThread()
		mustOK(t, err)
		return co2.Call(args[0], args[1])
	}))
	if _, err := s.DoString(`co2_closed = false; outer_on_main(step_on_co2, setmetatable({}, {__close = function() co2_closed = true end}))`); err != nil || crossCloseErr == nil || co2ClosedEarly {
		t.Fatalf("cross-thread Buffer.Close err=%v cross=%v co2ClosedEarly=%v", err, crossCloseErr, co2ClosedEarly)
	}

	// Out-of-order Buffer.Close / Buffer.Finish before newer CloseScope.ToClose must error without clobbering newer TBC slots,
	// and WriteValue re-growth OOM must not overwrite or clear the newer ToClose slot at boxSlot+1.
	for _, finishFirst := range []bool{false, true} {
		mustOK(t, s.RegisterFunc("buf_lifo_check", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			b1, err := st.NewBuffer(2048)
			mustOK(t, err)
			_ = b1.WriteByte('A')
			sc := st.OpenCloseScope()
			slot, err := sc.ToClose(args[0])
			mustOK(t, err)
			st.SetMemoryLimit(1)
			wvErr := b1.WriteValue(args[1])
			st.SetMemoryLimit(0)
			var oooErr error
			if finishFirst {
				_, oooErr = b1.Finish()
			} else {
				oooErr = b1.Close()
			}
			if wvErr == nil || oooErr == nil {
				return nil, fmt.Errorf("expected OOM and out-of-order error: wv=%v ooo=%v", wvErr, oooErr)
			}
			if mid, err := st.GetGlobal("ooo_closed"); err != nil || mid.Int() != 0 {
				return nil, fmt.Errorf("newer TBC slot closed prematurely: %v (%v)", mid, err)
			}
			mustOK(t, errors.Join(sc.CloseSlot(slot), sc.Close(nil)))
			return nil, b1.Close()
		}))
		if cr, err := s.DoString(`ooo_closed = 0; buf_lifo_check(setmetatable({}, {__close = function() ooo_closed = ooo_closed + 1 end}), string.rep("X", 8192)); return ooo_closed`); err != nil || cr[0].Int() != 1 {
			t.Fatalf("buf_lifo_check(finishFirst=%v) closed=%v err=%v", finishFirst, cr, err)
		}
	}

	// Buffer.Close()/Finish() propagate late-replaced _UBOX*.__close errors, and spilled Buffer survives YieldK compaction.
	mustOK(t, s.RegisterFunc("late_ubox_buf", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		buf, err := st.NewBuffer(2048)
		mustOK(t, err)
		_, _ = buf.WriteString("ok")
		if len(args) > 1 && !args[1].IsNil() {
			_, err = st.Call(args[1])
			mustOK(t, err)
		}
		if args[0].IsTrue() {
			v, ferr := buf.Finish()
			return []moelua.Value{v}, ferr
		}
		return []moelua.Value{moelua.Int(1)}, buf.Close()
	}))
	uboxRes, err := s.DoString(`local hook = function() local o = debug.getregistry()["_UBOX*"].__close; debug.getregistry()["_UBOX*"].__close = function(u) o(u); error("ubox_close_boom") end end; local ok1, v1 = pcall(late_ubox_buf, false, hook); local ok2, v2 = pcall(late_ubox_buf, true); return ok1, tostring(v1), ok2, tostring(v2)`)
	mustOK(t, err)
	if uboxRes[0].IsTrue() || !strings.Contains(s.FormatValue(uboxRes[1]), "ubox_close_boom") || uboxRes[2].IsTrue() || !strings.Contains(s.FormatValue(uboxRes[3]), "ubox_close_boom") {
		t.Fatalf("late _UBOX*.__close bypass: %v", uboxRes)
	}
	sGsub := mustNewState(t, moelua.WithLibs(moelua.LibBase|moelua.LibCoroutine))
	defer sGsub.Close()
	g1, e1 := sGsub.Gsub("foo bar foo", "foo", "baz")
	g2, e2 := sGsub.Gsub("hello", "", "X")
	if e1 != nil || sGsub.FormatValue(g1) != "baz bar baz" || e2 != nil || sGsub.FormatValue(g2) != "hello" {
		t.Fatalf("Gsub mismatch: (%v,%v) (%v,%v)", g1, e1, g2, e2)
	}
	mustOK(t, sGsub.RegisterFunc("yieldk_buf", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		yb, err := st.NewBuffer(2048)
		mustOK(t, err)
		_, _ = yb.WriteString(st.FormatValue(args[0]) + ":")
		return nil, st.YieldK(func(kst *moelua.State, kargs []moelua.Value) ([]moelua.Value, error) {
			_, _ = yb.WriteString(kst.FormatValue(kargs[0]))
			v, ferr := yb.Finish()
			return []moelua.Value{v}, errors.Join(ferr, yb.Close())
		}, moelua.Int(1))
	}))
	if yr, err := sGsub.DoString(`local co = coroutine.create(function() return yieldk_buf("H") end); local o1, y1 = coroutine.resume(co); local o2, v = coroutine.resume(co, "T"); return o1 and y1 == 1 and o2, v`); err != nil || !yr[0].IsTrue() || sGsub.FormatValue(yr[1]) != "H:T" {
		t.Fatalf("YieldK spilled Buffer = (%v,%v)", yr, err)
	}

	// Default-heap spilled Buffer: zero scratch leak, real resizebox/WriteValue OOM retry, SetMemoryResource switch, and zero ObjRef ABA.
	sDef := mustNewState(t)
	defer sDef.Close()
	var escDef *moelua.Buffer
	mustOK(t, sDef.RegisterFunc("def_abandon", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		b, err := st.NewBuffer()
		mustOK(t, err)
		mode := args[0].Int()
		if mode >= 1 {
			_, _ = b.WriteString("PRE")
			mustOK(t, errors.Join(st.CollectGarbage(), st.CollectGarbage())) // sweep pending finalizers so resizebox OOM fires
			lim := int64(1)
			if mode == 1 {
				lim = st.MemoryUsage() + 256 // 48B _UBOX* succeeds, 2049B resizebox OOMs
			}
			st.SetMemoryLimit(lim)
			var oomErr error
			if mode == 2 {
				oomErr = b.WriteValue(args[1]) // transient NewUserdata OOM in WriteValue
			} else {
				_, oomErr = b.WriteString(strings.Repeat("A", 2048))
			}
			st.SetMemoryLimit(0)
			if oomErr == nil || b.Len() != 3 || string(b.Bytes()) != "PRE" {
				t.Fatalf("mode %d OOM/prefix check failed: oomErr=%v len=%d bytes=%q", mode, oomErr, b.Len(), b.Bytes())
			}
		}
		_, err = b.WriteString("STALE" + strings.Repeat("X", 2048))
		mustOK(t, err)
		escDef = b
		return nil, fmt.Errorf("abandon")
	}))
	mustOK(t, sDef.RegisterFunc("def_victim", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		b2, err := st.NewBuffer(2048)
		mustOK(t, err)
		defer func() { _ = b2.Close() }()
		_, err = b2.WriteString("LIVE2")
		mustOK(t, err)
		rejMR := newTestMemResource("switch-rej", 0)
		_, err = st.SetMemoryResource(rejMR)
		mustOK(t, err)
		rejMR.failAfter = 1
		a0 := rejMR.attempts
		_, swErr := b2.WriteString(strings.Repeat("Z", 8192))
		rejMR.failAfter = 0
		_, err = st.SetMemoryResource(nil)
		mustOK(t, err)
		if swErr == nil || rejMR.attempts == a0 || b2.Len() != 5 {
			t.Fatalf("SetMemoryResource switch bypassed: err=%v calls=%d len=%d", swErr, rejMR.attempts-a0, b2.Len())
		}
		if escDef.Len() != 0 || escDef.Bytes() != nil {
			t.Fatalf("udFlagBufBox ABA resurrected: len=%d", escDef.Len())
		}
		if _, err := escDef.WriteString("HIJACK"); !errors.Is(err, moelua.ErrBufferClosed) {
			t.Fatalf("ABA WriteString=%v, want ErrBufferClosed", err)
		}
		mustOK(t, escDef.Close())
		if v2, err := b2.Finish(); err != nil {
			t.Fatal(err)
		} else if got, ok := st.ToString(v2); !ok || got != "LIVE2" {
			t.Fatalf("ABA Close corrupted b2: %q (%v)", got, ok)
		}
		return nil, nil
	}))
	_, err = sDef.DoString(`local function chk(...) local ok, e = pcall(...); assert(not ok and tostring(e):find("abandon", 1, true), tostring(e)) end; chk(def_abandon, 0); collectgarbage("collect"); collectgarbage("collect"); def_victim(); chk(def_abandon, 1); chk(def_abandon, 2, string.rep("V", 2048)); collectgarbage("collect"); collectgarbage("collect")`)
	mustOK(t, err)
	memBeforeDef := sDef.MemoryUsage()
	_, err = sDef.DoString(`local function chk(...) local ok, e = pcall(...); assert(not ok and tostring(e):find("abandon", 1, true), tostring(e)) end; for i = 1, 200 do chk(def_abandon, 0) end; chk(def_abandon, 1); collectgarbage("collect"); collectgarbage("collect")`)
	mustOK(t, err)
	if got := sDef.MemoryUsage(); got > memBeforeDef+1024 {
		t.Fatalf("default-heap abandoned Buffer leaked arena scratch: before=%d after=%d", memBeforeDef, got)
	}
	udReuse, err := sDef.NewUserdata("unrelated", 0)
	mustOK(t, errors.Join(err, sDef.SetGlobal("keep_ud", udReuse)))
	mustOK(t, sDef.RegisterFunc("def_empty", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		if escDef.Len() != 0 || escDef.WriteByte('!') == nil {
			t.Fatal("OOM-retry escaped Buffer resurrected on unrelated userdata")
		}
		return nil, nil
	}))
	_, err = sDef.DoString(`local function d2() def_empty() end; d2()`)
	mustOK(t, err)

	checkMRClean := func(label string, r *testMemResource) {
		if r.liveBytes != 0 || len(r.live) != 0 || r.badFrees != 0 {
			t.Fatalf("%s MemoryResource leak/badFree: liveBytes=%d live=%d badFrees=%d", label, r.liveBytes, len(r.live), r.badFrees)
		}
	}
	// udFlagBufBox -> MemoryResource migration: enforce GoRefs+delta MemoryLimit and keep WriteValue rooted across emergency GC.
	sMig, migMR := mustNewState(t), newTestMemResource("mig", 0)
	var migHandles []*moelua.Handle
	pinUD := func(val int) int64 {
		u0 := sMig.MemoryUsage()
		uv, err := sMig.NewUserdata(val, 0)
		mustOK(t, err)
		jump := (sMig.MemoryUsage() - u0) - 48
		h, err := sMig.Pin(uv)
		mustOK(t, err)
		migHandles = append(migHandles, h)
		return jump
	}
	fillGoRefs := func(minJump int64) int64 {
		for i := 1; i <= 1100; i++ {
			if jump := pinUD(i); jump >= minJump && jump < 16384 && jump%32 == 0 {
				for j := 1; j < int(jump/32); j++ {
					pinUD(10000 + j)
				}
				return jump * 2
			}
		}
		t.Fatal("did not hit GoRefs capacity boundary")
		return 0
	}
	var nextMigMeta int64
	mustOK(t, sMig.RegisterFunc("mig_chk", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		if args[0].Int() == 0 {
			b, err := st.NewBuffer(2048)
			mustOK(t, err)
			defer func() { _ = b.Close() }()
			_, err = b.WriteString(strings.Repeat("A", 1900))
			mustOK(t, err)
			_, err = st.SetMemoryResource(migMR)
			mustOK(t, errors.Join(err, st.CollectGarbage(), st.CollectGarbage()))
			before := st.MemoryUsage()
			st.SetMemoryLimit(before + nextMigMeta + 150)
			_, wErr := b.WriteString(strings.Repeat("B", 500))
			after := st.MemoryUsage()
			st.SetMemoryLimit(0)
			_, _ = st.SetMemoryResource(nil)
			if wErr == nil || migMR.liveBytes != 0 || after != before || b.Len() != 1900 {
				t.Fatalf("migration MemoryLimit bypass: err=%v mrLive=%d memDelta=%d len=%d", wErr, migMR.liveBytes, after-before, b.Len())
			}
			return nil, nil
		}
		b, err := st.NewBuffer(5000)
		mustOK(t, err)
		defer func() { _ = b.Close() }()
		_, err = b.WriteString(strings.Repeat("P", 4500))
		mustOK(t, err)
		for k := range 16 {
			_, err = st.NewString(fmt.Sprintf("reclaim-%02d-%s", k, strings.Repeat("g", 4200)))
			mustOK(t, err)
		}
		want := "HEAD-" + strings.Repeat("V", 4300) + "-TAIL"
		unpinned, err := st.NewString(want)
		mustOK(t, err)
		_, err = st.SetMemoryResource(migMR)
		mustOK(t, err)
		st.SetMemoryLimit(st.MemoryUsage() + 5000)
		wErr := b.WriteValue(unpinned)
		st.SetMemoryLimit(0)
		if wErr != nil || string(b.Bytes()[4500:]) != want {
			t.Fatalf("WriteValue migration GC root failed: err=%v match=%v", wErr, wErr == nil && string(b.Bytes()[4500:]) == want)
		}
		return nil, nil
	}))
	nextMigMeta = fillGoRefs(1024)
	_, eMig0 := sMig.DoString(`mig_chk(0)`)
	fillGoRefs(4096)
	_, eMig1 := sMig.DoString(`mig_chk(1)`)
	mustOK(t, errors.Join(eMig0, eMig1))
	for _, h := range migHandles {
		h.Release()
	}
	_, _ = sMig.SetMemoryResource(nil)
	sMig.Close()
	checkMRClean("mig", migMR)

	// MemoryLimit & MemoryResource leak-free checks.
	mustOK(t, sGsub.CollectGarbage())
	baseMem := sGsub.MemoryUsage()
	sGsub.SetMemoryLimit(baseMem + 4096)
	ob, err := sGsub.NewBuffer()
	mustOK(t, err)
	if _, err := ob.WriteString(strings.Repeat("x", 16384)); err == nil {
		t.Fatal("expected Buffer OOM error under MemoryLimit")
	}
	mustOK(t, ob.Close())
	if got := sGsub.MemoryUsage(); got > baseMem+512 {
		t.Fatalf("memory leaked after Buffer OOM Close: base=%d after=%d", baseMem, got)
	}
	mr := newTestMemResource("buf", 0)
	sRes := mustNewState(t, moelua.WithMemoryResource(mr))
	var escapedBuf *moelua.Buffer
	mustOK(t, sRes.RegisterFunc("two_bufs", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		b1, err := st.NewBuffer(2048)
		mustOK(t, err)
		_, _ = b1.WriteString(strings.Repeat("A", 1500))
		escapedBuf = b1
		b2, err := st.NewBuffer(2048)
		mustOK(t, err)
		_, _ = b2.WriteString(strings.Repeat("B", 1500))
		if b1.Close() == nil {
			return nil, fmt.Errorf("expected out-of-order b1.Close error")
		}
		v, err := b2.Finish()
		mustOK(t, err)
		if got, ok := st.ToString(v); !ok || got != strings.Repeat("B", 1500) {
			return nil, fmt.Errorf("b2.Finish corrupted: len=%d", len(got))
		}
		return nil, b2.Close()
	}))
	if _, err := sRes.DoString(`two_bufs()`); err != nil || escapedBuf.Len() != 0 || escapedBuf.Bytes() != nil {
		t.Fatalf("two_bufs / escaped post-return: err=%v len=%d", err, escapedBuf.Len())
	}
	mustOK(t, sRes.RegisterFunc("same_frame_uaf", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		b, err := st.NewBuffer(2048)
		mustOK(t, err)
		_, _ = b.WriteString("HELLO")
		_, err = st.Call(args[0])
		mustOK(t, err)
		if b.Len() != 0 || b.Bytes() != nil || !errors.Is(b.WriteByte('!'), moelua.ErrBufferClosed) {
			return nil, fmt.Errorf("same-frame UAF/WriteByte mismatch: len=%d", b.Len())
		}
		if _, err := b.Finish(); !errors.Is(err, moelua.ErrBufferClosed) {
			return nil, fmt.Errorf("same-frame Finish=%v, want ErrBufferClosed", err)
		}
		return nil, b.Close()
	}))
	_, err = sRes.DoString(`same_frame_uaf(function() for i = 1, 10 do local n, v = debug.getlocal(2, i); if not n then break end; if type(v) == "userdata" then local mt = debug.getmetatable(v); if mt and mt.__close then mt.__close(v) end end end end)`)
	mustOK(t, err)
	// Buffer.Finish() OOM at final Intern closes armed _UBOX* (preserving CloseScope.CloseSlot and surfacing custom __close error).
	var lastFinishOOMErr error
	mustOK(t, sRes.RegisterFunc("finish_oom", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		sc := st.OpenCloseScope()
		defer sc.Close(nil)
		slot, err := sc.ToClose(args[0])
		mustOK(t, err)
		b, err := st.NewBuffer(2048)
		mustOK(t, err)
		_, _ = b.WriteString(strings.Repeat("Q", 1800))
		mr.failAfter = mr.attempts + 1
		_, lastFinishOOMErr = b.Finish()
		mr.failAfter = 0
		if lastFinishOOMErr == nil || b.Close() != nil {
			return nil, fmt.Errorf("finish_oom unexpected: finErr=%v", lastFinishOOMErr)
		}
		if err := sc.CloseSlot(slot); err != nil {
			return nil, fmt.Errorf("CloseSlot blocked by stranded _UBOX*: %w", err)
		}
		return []moelua.Value{moelua.Int(7)}, nil
	}))
	oomR, err := sRes.DoString(`local ok1, v1 = pcall(finish_oom, setmetatable({}, {__close = function() end})); local orig = debug.getregistry()["_UBOX*"].__close; debug.getregistry()["_UBOX*"].__close = function(u) orig(u); error("ubox_oom_boom") end; local ok2, v2 = pcall(finish_oom, setmetatable({}, {__close = function() end})); debug.getregistry()["_UBOX*"].__close = orig; return ok1, v1, ok2, v2`)
	mustOK(t, err)
	if !oomR[0].IsTrue() || oomR[1].Int() != 7 || !oomR[2].IsTrue() || oomR[3].Int() != 7 || lastFinishOOMErr == nil || !strings.Contains(lastFinishOOMErr.Error(), "ubox_oom_boom") {
		t.Fatalf("finish_oom results = %v lastErr=%v", oomR, lastFinishOOMErr)
	}
	rb, err := sRes.NewBuffer(2500)
	mustOK(t, err)
	_, err = rb.WriteString(strings.Repeat("c", 3000))
	mustOK(t, err)
	rVal, err := rb.Finish()
	if got, ok := sRes.ToString(rVal); err != nil || !ok || len(got) != 3000 {
		t.Fatalf("MemoryResource Buffer Finish = (%d,%v,%v)", len(got), ok, err)
	}
	ab, err := sRes.NewBuffer(2500)
	mustOK(t, err)
	_, err = ab.WriteString(strings.Repeat("d", 2500))
	mustOK(t, errors.Join(err, func() error { _, e := sRes.SetMemoryResource(nil); return e }()))
	sRes.Close()
	checkMRClean("State.Close", mr)
	mustOK(t, ab.Close())
	checkMRClean("Buffer.Close", mr)
	mrTmpl := newTestMemResource("tmpl-buf", 0)
	var setupBuf *moelua.Buffer
	_, err = moelua.NewTemplate(func(st *moelua.State) (berr error) { setupBuf, berr = st.NewBuffer(2500); return berr }, moelua.WithLibs(moelua.LibBase), moelua.WithMemoryResource(mrTmpl))
	mustOK(t, err)
	checkMRClean("NewTemplate", mrTmpl)
	mustOK(t, setupBuf.Close())
	checkMRClean("NewTemplate Buffer.Close", mrTmpl)
}

func TestHostInputRedirection(t *testing.T) {
	// WithInput wires io.read, io.stdin, loadfile(), debug.debug(), StdinReader, ReadStdinLine.
	var outBuf, errBuf bytes.Buffer
	in := strings.NewReader("line1\nline2\nprint('from-debug')\r\ncont\nafter-debug\n")
	s := mustNewState(t, moelua.WithInput(in), moelua.WithOutput(&outBuf), moelua.WithErrorOutput(&errBuf))
	defer s.Close()

	res, err := s.DoString(`local a, b = io.read("l"), io.stdin:read("l"); debug.debug(); local c = io.read("l"); local okSeek, _, errnoSeek = io.stdin:seek("cur", 0); local okFlush = io.stdin:flush(); io.stdin:setvbuf("full", 1024); local okWrite, _, errnoWrite = io.stdin:write("blocked"); return a, b, c, okSeek == nil and type(errnoSeek) == "number", okFlush, okWrite == nil and type(errnoWrite) == "number"`)
	mustOK(t, err)
	if s.FormatValue(res[0]) != "line1" || s.FormatValue(res[1]) != "line2" || s.FormatValue(res[2]) != "after-debug" ||
		!res[3].IsTrue() || !res[4].IsTrue() || !res[5].IsTrue() || !strings.Contains(outBuf.String(), "from-debug") || !strings.Contains(errBuf.String(), "lua_debug> ") {
		t.Fatalf("WithInput script mismatch: res=%v out=%q err=%q", res, outBuf.String(), errBuf.String())
	}

	// SetInput replaces stdin cleanly for loadfile(), ReadStdinLine, and StdinReader.
	s.SetInput(strings.NewReader("return 7 * 6\n"))
	if res, err := s.DoString(`return assert(loadfile())()`); err != nil || res[0].Int() != 42 {
		t.Fatalf("loadfile() from SetInput = (%v,%v), want 42", res, err)
	}
	s.SetInput(strings.NewReader("first\nsecond\n"))
	line, e1 := s.ReadStdinLine()
	rest, e2 := io.ReadAll(s.StdinReader())
	if e1 != nil || line != "first\n" || e2 != nil || string(rest) != "second\n" {
		t.Fatalf("ReadStdinLine/StdinReader = (%q,%v) (%q,%v)", line, e1, string(rest), e2)
	}

	// External large *bufio.Reader must not over-charge MemoryLimit or be mutated by SetInput Reset.
	mustOK(t, s.CollectGarbage())
	s.SetMemoryLimit(s.MemoryUsage() + 8192)
	extBR := bufio.NewReaderSize(strings.NewReader("original1\noriginal2\n"), 1<<18)
	s.SetInput(extBR)
	if l, err := s.ReadStdinLine(); err != nil || l != "original1\n" {
		t.Fatalf("ReadStdinLine(*bufio.Reader) = (%q, %v)", l, err)
	}
	s.SetMemoryLimit(0)
	s.SetInput(strings.NewReader("new1\nnew2\n"))
	extL, extE := extBR.ReadString('\n')
	newL, newE := s.ReadStdinLine()
	if extE != io.EOF || extL != "" || newE != nil || newL != "new1\n" {
		t.Fatalf("SetInput Reset mismatch: ext=(%q,%v) new=(%q,%v)", extL, extE, newL, newE)
	}

	// Child-process stdin safety (POSIX): real *os.File inherited by os.execute("cat"),
	// non-*os.File readers not pre-drained by os.execute("true"), open io.PipeReader must never hang,
	// and concurrent io.popen("r") + io.read("l") must be -race-clean.
	if runtime.GOOS != "windows" {
		outBuf.Reset()
		fr, fw, err := os.Pipe()
		mustOK(t, err)
		_, _ = fw.WriteString("piped-child-ok\n")
		_ = fw.Close()
		s.SetInput(fr)
		_, err = s.DoString(`assert(os.execute("cat"))`)
		_ = fr.Close()
		mustOK(t, err)
		if strings.TrimSpace(outBuf.String()) != "piped-child-ok" {
			t.Fatalf("os.execute inherited *os.File SetInput = %q", outBuf.String())
		}
		for _, inR := range []io.Reader{strings.NewReader("1\n2\n"), bytes.NewBufferString("1\n2\n")} {
			s.SetInput(inR)
			if rr, err := s.DoString(`local a = io.read("l"); assert(os.execute("true")); return a, io.read("l")`); err != nil || s.FormatValue(rr[0]) != "1" || s.FormatValue(rr[1]) != "2" {
				t.Fatalf("os.execute drained %T stdin: (%v,%v)", inR, rr, err)
			}
		}

		// Open io.PipeReader must not hang os.execute("true") or io.popen("echo hi", "r"):close().
		pr, pw := io.Pipe()
		sPipe := mustNewState(t, moelua.WithInput(pr))
		done := make(chan error, 1)
		go func() {
			r, e := sPipe.DoString(`assert(os.execute("true")); local p = assert(io.popen("echo hi", "r")); local t = p:read("a"); assert(p:close()); return t`)
			if e == nil && strings.TrimSpace(sPipe.FormatValue(r[0])) != "hi" {
				e = fmt.Errorf("popen got %q", sPipe.FormatValue(r[0]))
			}
			done <- e
		}()
		select {
		case perr := <-done:
			mustOK(t, perr)
		case <-time.After(3 * time.Second):
			_ = pw.Close()
			t.Fatal("open io.PipeReader hung os.execute or io.popen")
		}
		_, _ = pw.Close(), pr.Close()
		sPipe.Close()

		// Concurrent io.read("l") + io.popen("sleep 0.05", "r") + io.read("l") must have zero data race.
		sRace := mustNewState(t, moelua.WithInput(strings.NewReader(strings.Repeat("line-data\n", 1000))))
		if rRace, err := sRace.DoString(`local a = io.read("l"); local p = assert(io.popen("sleep 0.05", "r")); local b = io.read("l"); p:close(); return a, b`); err != nil || sRace.FormatValue(rRace[0]) != "line-data" || sRace.FormatValue(rRace[1]) != "line-data" {
			t.Fatalf("concurrent popen+read = (%v,%v)", rRace, err)
		}
		sRace.Close()
	}

	// LibBase without LibIO: ReadStdinLine still reads os.Stdin.
	rFile, wFile, err := os.Pipe()
	mustOK(t, err)
	_, _ = wFile.WriteString("from-os-stdin\n")
	origStdin := os.Stdin
	os.Stdin = rFile
	sNoIO := mustNewState(t, moelua.WithLibs(moelua.LibBase))
	gotLine, rerr := sNoIO.ReadStdinLine()
	sNoIO.Close()
	os.Stdin = origStdin
	_, _ = wFile.Close(), rFile.Close()
	if rerr != nil || gotLine != "from-os-stdin\n" {
		t.Fatalf("LibBase ReadStdinLine = (%q, %v), want (from-os-stdin\\n, nil)", gotLine, rerr)
	}

	// NewTemplate WithInput is setup-only and not retained on clones.
	tmpl, err := moelua.NewTemplate(func(st *moelua.State) error {
		if l, err := st.ReadStdinLine(); err != nil || l != "setup-only\n" {
			return fmt.Errorf("template setup ReadStdinLine = (%q,%v)", l, err)
		}
		return nil
	}, moelua.WithInput(strings.NewReader("setup-only\ntrailing\n")))
	mustOK(t, err)
	clone, err := tmpl.NewState(moelua.WithInput(strings.NewReader("clone-in\n")))
	mustOK(t, err)
	defer clone.Close()
	if clLine, err := clone.ReadStdinLine(); err != nil || clLine != "clone-in\n" {
		t.Fatalf("clone ReadStdinLine = (%q,%v), want clone-in\\n", clLine, err)
	}

	// Custom io.Reader calling State.Close() during Read returns ErrStateClosed without panic.
	for i, script := range []string{`return io.read("l")`, `return io.read("l")`, `return io.read("l", "l")`, `for _ in io.lines() do end`, ""} {
		sc, step, payload := mustNewState(t), 0, "first\nsecond\n"
		sc.SetInput(funcReader(func(p []byte) (int, error) {
			step++
			if (i == 2 && step == 2) || (i != 2 && step == 1) {
				sc.Close()
				if i == 1 {
					return 0, errors.New("boom")
				}
			}
			n := copy(p, payload[:strings.IndexByte(payload, '\n')+1])
			payload = payload[n:]
			return n, nil
		}))
		var cerr error
		if script != "" {
			_, cerr = sc.DoString(script)
		} else if line, rerr := sc.ReadStdinLine(); line != "" {
			t.Fatalf("ReadStdinLine after Close returned %q (%v)", line, rerr)
		} else {
			cerr = rerr
		}
		if !errors.Is(cerr, moelua.ErrStateClosed) {
			t.Fatalf("close-in-Read case %d: err=%v, want ErrStateClosed", i, cerr)
		}
	}
}
