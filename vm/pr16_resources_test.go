package vm

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/compiler"
)

func TestPR16TemporaryAndHostResourceBudgets(t *testing.T) {
	s := NewTestState()
	defer s.Close()
	dir := t.TempDir()
	mustIntern := func(st *State, str string) Value {
		t.Helper()
		ls, err := st.Intern(str)
		if err != nil {
			t.Fatal(err)
		}
		return StringValue(ls)
	}
	mustCall1 := func(st *State, fn Value) Value {
		t.Helper()
		v, err := st.Call1(fn)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	// 1. Streaming load(reader) observes Temporary > 0 mid-compile and returns to 0.
	bigChunk := "local a = [[" + strings.Repeat("x", 12*1024) + "]]\nreturn #a"
	step := 0
	var observedTemp int64
	rdr, err := s.NewNative(&NativeFunc{
		Name:        "reader",
		Collectable: true,
		Fn: func(st *State, _ []Value) ([]Value, error) {
			observedTemp = max(observedTemp, st.MemoryStats().Temporary)
			if step == 0 {
				step++
				ls, err := st.Intern(bigChunk)
				if err != nil {
					return nil, err
				}
				return []Value{StringValue(ls)}, nil
			}
			return []Value{NilValue()}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	MustNoErr(t, s.SetGlobalMM("rdr", rdr))
	res := runMemLimitLua(t, s, "load_rdr", `local f = assert(load(rdr)); return f()`)
	if len(res) != 1 || res[0].Int() != 12*1024 || observedTemp == 0 || s.MemoryStats().Temporary != 0 {
		t.Fatalf("load(rdr) = %v observedTemp=%d endTemp=%d", res, observedTemp, s.MemoryStats().Temporary)
	}

	// 2. string.dump and file:read("a") reject with exact memory error and release Temporary.
	p, err := compiler.Compile("=big", bigChunk)
	if err != nil {
		t.Fatal(err)
	}
	bigCl, err := s.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	MustNoErr(t, s.SetGlobalMM("bigf", ClosureValue(bigCl)))
	dataPath := filepath.Join(dir, "data.txt")
	if err := os.WriteFile(dataPath, []byte(strings.Repeat("a", 80*1024)), 0o600); err != nil {
		t.Fatal(err)
	}
	MustNoErr(t, s.SetGlobalMM("path", mustIntern(s, dataPath)))
	dumpFn := runMemLimitLua(t, s, "mkdump", `return function() return pcall(string.dump, bigf) end`)[0]
	MustNoErr(t, s.SetGlobalMM("dumpFn", dumpFn))
	readFn := runMemLimitLua(t, s, "mkread", `return function() local f = assert(io.open(path, "r")); local ok, e = pcall(function() return f:read("a") end); f:close(); return ok, e end`)[0]
	MustNoErr(t, s.SetGlobalMM("readFn", readFn))
	s.CollectFull()
	for _, tc := range []struct {
		name string
		fn   Value
		room int64
	}{{"string.dump", dumpFn, 4 * 1024}, {"file:read(a)", readFn, 24 * 1024}} {
		s.SetMemoryLimit(s.MemoryUsage() + tc.room)
		out, err := s.Call(tc.fn)
		s.SetMemoryLimit(0)
		if err != nil || len(out) < 2 || !out[0].IsFalsy() || !strings.Contains(s.FormatValue(out[1]), "not enough memory") {
			t.Fatalf("%s expected memory error, got out=%v err=%v", tc.name, out, err)
		}
		if st := s.MemoryStats(); st.Temporary != 0 || st.Reserved != 0 {
			t.Fatalf("%s leaked stats: %+v", tc.name, st)
		}
	}

	// 3. Pre-OS-open OOM preserves file; io.popen charges & clears payload; Close() keeps LIFO __gc; stripped __gc flushes on sweep.
	keepPath := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(keepPath, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	MustNoErr(t, s.SetGlobalMM("keep_path", mustIntern(s, keepPath)))
	openFn := runMemLimitLua(t, s, "mkopen", `return function() return io.open(keep_path, "w") end`)[0]
	MustNoErr(t, s.SetGlobalMM("openFn", openFn))
	s.CollectFull()
	s.SetMemoryLimit(s.MemoryUsage())
	if _, err := s.Call1(openFn); !isMemError(err) {
		t.Fatalf("io.open('w') at 0 headroom = %v, want memerr", err)
	}
	s.SetMemoryLimit(0)
	if got, err := os.ReadFile(keepPath); err != nil || string(got) != "keep" {
		t.Fatalf("io.open('w') mutated file on OOM: %q (%v)", got, err)
	}

	s.CollectFull()
	baseExtra := s.extraMemBytes
	pipePrefix := "true #"
	if runtime.GOOS == "windows" {
		pipePrefix = "rem "
	}
	ph := runMemLimitLua(t, s, "popen", `return assert(io.popen("`+pipePrefix+`" .. string.rep("p", 4096), "r"))`)[0]
	if s.extraMemBytes < baseExtra+4096 {
		t.Fatalf("open io.popen under-billed: extra=%d base=%d", s.extraMemBytes, baseExtra)
	}
	MustNoErr(t, s.SetGlobalMM("ph", ph))
	runMemLimitLua(t, s, "pclose", `assert(ph:close())`)
	s.CollectFull()
	if lf, ok := s.asLuaFile(ph); !ok || lf != closedLuaFile || s.extraMemBytes != baseExtra {
		t.Fatalf("closed io.popen retained payload/extraMem: lf=%p extra=%d want=%d", lf, s.extraMemBytes, baseExtra)
	}
	MustNoErr(t, s.SetGlobalMM("ph", NilValue()))

	orderPath := filepath.Join(dir, "order.txt")
	os2 := NewTestState()
	MustNoErr(t, os2.SetGlobalMM("order_path", mustIntern(os2, orderPath)))
	runMemLimitLua(t, os2, "close_order", `
		local f = assert(io.open(order_path, "w")); assert(f:setvbuf("full", 4096)); assert(f:write("persist")); _G.owner = f
		_G.witness = setmetatable({}, {__gc = function()
			local r = assert(io.open(order_path, "r")); local a = assert(r:read("a")); assert(r:close()); assert(a == "")
			local w = assert(io.open(order_path, "w")); assert(w:write("later")); assert(w:close())
		end})
	`)
	os2.Close()
	if got, err := os.ReadFile(orderPath); err != nil || string(got) != "persist" {
		t.Fatalf("State.Close() broke LIFO __gc flush order: %q (%v)", got, err)
	}

	stripPath := filepath.Join(dir, "strip.txt")
	MustNoErr(t, s.SetGlobalMM("strip_path", mustIntern(s, stripPath)))
	runMemLimitLua(t, s, "strip_gc", `local f = assert(io.open(strip_path, "w")); f:write("flushed-on-sweep"); debug.getmetatable(f).__gc = nil`)
	fi := s.openFiles[len(s.openFiles)-1]
	s.CollectFull()
	s.CollectFull()
	if !fi.isClosed() || s.openFiles != nil || s.extraMemBytes != baseExtra {
		t.Fatalf("stripped __gc file leaked: closed=%v openFiles=%d extra=%d want=%d", fi.isClosed(), len(s.openFiles), s.extraMemBytes, baseExtra)
	}
	if got, err := os.ReadFile(stripPath); err != nil || string(got) != "flushed-on-sweep" {
		t.Fatalf("stripped __gc file did not flush: %q (%v)", got, err)
	}

	// 4. Shared gmatch/lines descriptors; SetCompiler, DumpToWithLimit, ReadStdinLine, and 0-headroom CallProtected1 stay budgeted.
	gmFn := runMemLimitLua(t, s, "mkgm", `return function() return string.gmatch("a b c", "%w+") end`)[0]
	MustNoErr(t, s.SetGlobalMM("gmFn", gmFn))
	linesFn := runMemLimitLua(t, s, "mklines", `return function() return io.stdin:lines() end`)[0]
	MustNoErr(t, s.SetGlobalMM("linesFn", linesFn))
	errFn := runMemLimitLua(t, s, "mkerr", `return function() error(17, 0) end`)[0]
	MustNoErr(t, s.SetGlobalMM("errFn", errFn))
	s.CollectFull()
	baseExtra = s.extraMemBytes
	g1 := mustCall1(s, gmFn)
	MustNoErr(t, s.SetGlobalMM("g1", g1))
	g2 := mustCall1(s, gmFn)
	MustNoErr(t, s.SetGlobalMM("g2", g2))
	if s.asNative(g1) != s.asNative(g2) || s.extraMemBytes != baseExtra+2*gmatchStateBytes {
		t.Fatalf("gmatch descriptor/extraMem: same=%v extra=%d want=%d", s.asNative(g1) == s.asNative(g2), s.extraMemBytes, baseExtra+2*gmatchStateBytes)
	}
	if s.asNative(mustCall1(s, linesFn)) != s.asNative(mustCall1(s, linesFn)) {
		t.Fatal("io.lines allocated distinct NativeFunc descriptors")
	}
	MustNoErr(t, s.SetGlobalMM("g1", NilValue()))
	MustNoErr(t, s.SetGlobalMM("g2", NilValue()))
	s.CollectFull()
	if s.extraMemBytes != baseExtra {
		t.Fatalf("gmatch extraMem leaked: %d != %d", s.extraMemBytes, baseExtra)
	}
	limit := s.MemoryUsage()
	s.SetMemoryLimit(limit)
	_, cerr := s.CallProtected1(errFn, NilValue())
	s.SetMemoryLimit(0)
	if le, ok := cerr.(*LuaError); !ok || !le.Val.IsInt() || le.Val.Int() != 17 || s.MemoryUsage() > limit {
		t.Fatalf("CallProtected1 at 0 headroom: err=%v used=%d limit=%d", cerr, s.MemoryUsage(), limit)
	}
	MustNoErr(t, s.SetGlobalMM("big_src", mustIntern(s, "--"+strings.Repeat("c", 64*1024))))
	loadCustom := runMemLimitLua(t, s, "mkcustom", `return function() return load(big_src) end`)[0]
	MustNoErr(t, s.SetGlobalMM("loadCustom", loadCustom))
	calledCustom := false
	s.SetCompiler(func(name, src string) (*bytecode.Proto, error) {
		calledCustom = true
		return compiler.Compile(name, src)
	})
	s.CollectFull()
	s.SetMemoryLimit(s.MemoryUsage())
	if out, err := s.Call(loadCustom); err != nil || len(out) < 2 || !out[0].IsNil() || calledCustom || !strings.Contains(s.FormatValue(out[1]), "not enough memory") {
		t.Fatalf("SetCompiler at 0 headroom: out=%v err=%v called=%v", out, err, calledCustom)
	}
	s.SetMemoryLimit(0)
	s.SetCompiler(nil)

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_, _ = pw.WriteString(strings.Repeat("x", 16*1024) + "\n")
		_ = pw.Close()
	}()
	rs := NewTestState()
	if lf, ok := rs.stdinFile(); ok {
		lf.f = pr
	}
	rs.StdinReader()
	rs.CollectFull()
	rs.SetMemoryLimit(rs.MemoryUsage())
	if line, rerr := rs.ReadStdinLine(); !isMemError(rerr) || line != "" {
		t.Fatalf("ReadStdinLine at 0 headroom = (%d bytes, %v), want memerr", len(line), rerr)
	}
	rs.Close()
	_ = pr.Close()

	fp, err := compiler.Compile("=floats", "return {"+strings.Repeat("1.25,", 1000)+"}")
	if err != nil {
		t.Fatal(err)
	}
	var dumpBuf bytes.Buffer
	if err := bytecode.DumpTo(&dumpBuf, fp, true, func(n int64) error {
		if n > 4096 {
			t.Fatalf("DumpTo scratch=%d > 4096", n)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 5. JIT Tier-2 skips under tight budget before Publish, upgrades when unlimited, and shrinks on idle GC.
	if JITSupported() {
		js := NewTestState()
		defer js.Close()
		js.SetJITEnabled(true)
		if js.JITEnabled() {
			const jitLoopSrc = `local t = {x = 1}; return function() local u = t; local n = 0; for i = 1, 20000 do n = n + u.x end; return n end`
			loopFn := runMemLimitLua(t, js, "jit_loop", jitLoopSrc)[0]
			MustNoErr(t, js.SetGlobalMM("loopFn", loopFn))
			idx := js.asClosure(loopFn).protoIdx
			js.CollectFull()
			tight := js.MemoryUsage() + 16*jitSlotBytes + jitFuncStructBytes
			js.SetMemoryLimit(tight)
			for range 3 {
				if v := mustCall1(js, loopFn); v.Int() != 20000 {
					t.Fatalf("JIT tight call = %v", v)
				}
			}
			if jf := js.jit.funcs[idx]; jf == nil || jf.tier != 1 || jf.hasFeedbackQ || js.MemoryUsage() > tight {
				t.Fatalf("expected Tier-1 cap after Tier-2 skip: jf=%+v used=%d tight=%d", jf, js.MemoryUsage(), tight)
			}
			js.SetMemoryLimit(0)
			loopFn2 := runMemLimitLua(t, js, "jit_loop2", jitLoopSrc)[0]
			MustNoErr(t, js.SetGlobalMM("loopFn2", loopFn2))
			idx2 := js.asClosure(loopFn2).protoIdx
			for range 3 {
				if v := mustCall1(js, loopFn2); v.Int() != 20000 {
					t.Fatalf("JIT unlimited call = %v", v)
				}
			}
			if jf2 := js.jit.funcs[idx2]; jf2 == nil || jf2.tier != 2 {
				t.Fatalf("expected Tier-2 upgrade without budget cap: jf2=%+v", jf2)
			}
			MustNoErr(t, js.SetGlobalMM("loopFn", NilValue()))
			MustNoErr(t, js.SetGlobalMM("loopFn2", NilValue()))
			js.CollectFull()
			js.CollectFull()
			if js.jitMetaBytes() != jitStateHeaderBytes {
				t.Fatalf("JIT metadata after idle GC = %d, want %d", js.jitMetaBytes(), jitStateHeaderBytes)
			}
		}
	}
}
