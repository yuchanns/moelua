package vm

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/luastdlib"
)

func runLuaP1(t *testing.T, s *State, name, src string) []Value {
	t.Helper()
	p, err := compiler.Compile(name, src)
	if err != nil {
		t.Fatalf("compile %s: %v", name, err)
	}
	cl, err := s.Load(p)
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	res, err := s.Call(ClosureValue(cl))
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	return res
}

// TestP1ProtoGoBytesSharedSourceDedup verifies C2: shared p.Source and debug strings
// across nested protos are deduplicated in protoTreeBytes and bindProtoWithCache,
// avoiding quadratic false OOM under WithMemoryLimit.
func TestP1ProtoGoBytesSharedSourceDedup(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("local t = {}\n")
	for i := range 60 {
		fmt.Fprintf(&sb, "t[%d] = function(x) return x + %d end\n", i+1, i)
	}
	// Pad source with a 64 KiB comment so p.Source (full source string) is ~66 KiB.
	sb.WriteString("-- " + strings.Repeat("A", 64<<10) + "\n")
	sb.WriteString("return #t, t[60](1)\n")
	src := sb.String()

	p, err := compiler.Compile(src, src)
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	est := protoTreeBytes(p, OptimizeEnabled)
	// Without dedup, 61 protos * 66 KiB ~= 4 MiB; with dedup it must stay well below 512 KiB.
	if est > 512<<10 {
		t.Fatalf("protoTreeBytes failed to deduplicate shared Source: got %d bytes (> 512 KiB)", est)
	}

	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)
	s.CollectFull()
	// Give 512 KiB headroom: would OOM at ~4 MiB without C2 dedup.
	s.SetMemoryLimit(s.MemoryUsage() + (512 << 10))
	cl, err := s.Load(p)
	if err != nil {
		t.Fatalf("Load under 512 KiB headroom failed (quadratic Source accounting?): %v", err)
	}
	res, err := s.Call(ClosureValue(cl))
	if err != nil || len(res) != 2 || res[0].Int() != 60 || res[1].Int() != 60 {
		t.Fatalf("Call failed: res=%v err=%v", res, err)
	}
}

// TestP1WeakTableDeadKeyStringCollection verifies #7: ephemeron (__mode="k") and all-weak
// (__mode="kv") tables do not eagerly mark non-weak strings paired with dead keys/values,
// reclaiming them in the very first GC cycle while preserving live/resurrected entries.
func TestP1WeakTableDeadKeyStringCollection(t *testing.T) {
	t.Run("ephemeron_dead_key_big_string_reclaimed_in_one_cycle", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		res := runLuaP1(t, s, "=eph_str", `
			local eph = setmetatable({}, { __mode = "k" })
			collectgarbage("collect")
			local base = collectgarbage("count")
			do
				local deadKey = {}
				eph[deadKey] = string.rep("E", 256 * 1024)
			end
			-- A SINGLE collection cycle must reclaim both deadKey and its 256 KiB string value!
			collectgarbage("collect")
			local after1 = collectgarbage("count")
			return after1 - base, next(eph) == nil
		`)
		if len(res) != 2 || res[0].Float() > 64 || res[1].IsFalsy() {
			t.Fatalf("ephemeron dead-key string survived 1st GC cycle: deltaKB=%.2f empty=%v", res[0].Float(), res[1])
		}
	})

	t.Run("all_weak_dead_ends_reclaimed_and_live_strings_preserved", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)

		res := runLuaP1(t, s, "=allweak_str", `
			local aw = setmetatable({}, { __mode = "kv" })
			local resurrected
			aw["liveK"] = "liveV"
			aw[1] = "liveArr"
			collectgarbage("collect")
			local base = collectgarbage("count")
			do
				local dk1 = {}
				local dv2 = {}
				aw[dk1] = string.rep("X", 256 * 1024)
				aw[string.rep("Y", 256 * 1024)] = dv2
				local resKey = setmetatable({ tag = "res" }, {
					__gc = function(self) resurrected = self end
				})
				aw[resKey] = "survives-resurrection"
			end
			-- Single GC cycle reclaims both 256 KiB strings while keeping live & resurrected entries!
			collectgarbage("collect")
			local after1 = collectgarbage("count")
			return after1 - base, aw["liveK"], aw[1], aw[resurrected]
		`)
		if len(res) != 4 || res[0].Float() > 64 ||
			s.asString(res[1]).Str() != "liveV" ||
			s.asString(res[2]).Str() != "liveArr" ||
			s.asString(res[3]).Str() != "survives-resurrection" {
			t.Fatalf("all-weak behavior unexpected: deltaKB=%.2f res=%v", res[0].Float(), res)
		}
	})
}

// TestP1GCMarkedUnitAlignmentWithArena verifies #8: gcAuxBytes only counts Arena-backed
// buffers so Collector.gcMarked never exceeds Arena.AllocBytes() even with large arrHint
// tables and loaded protos.
func TestP1GCMarkedUnitAlignmentWithArena(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	runLuaP1(t, s, "=gc_unit_align", `
		KEEP_ARR = table.create(16384, 0)
		KEEP_FN = function(x) return x + 1 end
		collectgarbage("generational")
		collectgarbage("collect")
	`)
	// Verify every Arena object's gcAuxBytes sums to <= arena.AllocBytes().
	allocBytes := s.arena.AllocBytes()
	var sumAux int64
	if keep := s.GetGlobal("KEEP_ARR"); keep.IsTable() {
		sumAux += s.gcAuxBytes(s.arena, keep.Ref())
	}
	if sumAux > allocBytes {
		t.Fatalf("gcAuxBytes (%d) exceeded arena.AllocBytes (%d)", sumAux, allocBytes)
	}
	// In OptimizeEnabled mode, an unused lazy arrHint table has arrRef == NullRef and must report 0 Arena aux bytes.
	if OptimizeEnabled {
		if keep := s.GetGlobal("KEEP_ARR"); keep.IsTable() {
			if got := s.gcAuxBytes(s.arena, keep.Ref()); got != 0 {
				t.Fatalf("unused arrHint table reported non-Arena gcAuxBytes=%d, want 0", got)
			}
		}
	}
}

// TestP1FinalizerDeferredOnCStackLimit verifies #9: when C-call recursion headroom is
// exhausted, pending __gc finalizers are deferred (NOT popped/dropped) and run once the
// C stack unwinds.
func TestP1FinalizerDeferredOnCStackLimit(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	runLuaP1(t, s, "=fin_setup", `
		FIN_COUNT = 0
		do
			local o = setmetatable({}, {
				__gc = function()
					FIN_COUNT = FIN_COUNT + 1
				end
			})
		end
	`)

	// Simulate near-exhausted C-call stack during CollectFull: finalizer must be deferred, not lost.
	savedNesting := s.nesting
	s.nesting = maxNesting - 2
	s.CollectFull()
	s.nesting = savedNesting

	if got := s.GetGlobal("FIN_COUNT").Int(); got != 0 {
		t.Fatalf("expected finalizer deferred at nesting=%d, got FIN_COUNT=%d", maxNesting-2, got)
	}

	// Once C stack unwinds, the queued finalizer must still run!
	s.CollectFull()
	if got := s.GetGlobal("FIN_COUNT").Int(); got != 1 {
		t.Fatalf("deferred finalizer was permanently dropped: got FIN_COUNT=%d, want 1", got)
	}
}

// TestP1TemplateCloneNoPolyICLeak verifies #10: cloning a Template whose protos hold
// allocated polymorphic IC polyRef slots frees those slots cleanly in the cloned Arena.
func TestP1TemplateCloneNoPolyICLeak(t *testing.T) {
	if !OptimizeEnabled {
		t.Skip("inline caches require OptimizeEnabled")
	}
	var polyBytes int64
	tmpl, err := BuildTemplate(LibAll, func(b *State) error {
		// Warm a polymorphic GETFIELD IC (3 distinct shapes kept alive in globals so BuildTemplate's
		// final CollectFull preserves the polyRef inside tmpl.arena until Clone() runs).
		p, err := compiler.Compile("=warm_poly", `
			function GET_X(o) return o.x end
			S1 = { x = 1 }
			S2 = { a = 0, x = 2 }
			S3 = { b = 0, c = 0, x = 3 }
			for i = 1, 20 do
				assert(GET_X(S1) == 1)
				assert(GET_X(S2) == 2)
				assert(GET_X(S3) == 3)
			end
		`)
		if err != nil {
			return err
		}
		cl, err := b.Load(p)
		if err != nil {
			return err
		}
		if _, err := b.Call(ClosureValue(cl)); err != nil {
			return err
		}
		for _, bp := range b.protos {
			if bp == nil {
				continue
			}
			for i := range bp.ic {
				if bp.ic[i].polyRef != arena.NullRef {
					polyBytes += int64(b.arena.SlotSize(bp.ic[i].polyRef))
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("BuildTemplate failed: %v", err)
	}
	if polyBytes == 0 {
		t.Fatalf("expected warmed polymorphic IC polyRef in template builder")
	}
	beforeClone := tmpl.arena.AllocBytes()
	cloned := tmpl.Clone(false)
	defer cloned.Close()
	afterClone := cloned.arena.AllocBytes()

	if afterClone > beforeClone-polyBytes {
		t.Fatalf("Template.Clone leaked polyRef slots: before=%d after=%d freedPoly=%d",
			beforeClone, afterClone, polyBytes)
	}
	// Cloned function must still execute accurately after IC reset.
	res := runLuaP1(t, cloned, "=use_cloned", `return GET_X({ x = 42 })`)
	if len(res) != 1 || res[0].Int() != 42 {
		t.Fatalf("cloned GET_X failed: %v", res)
	}
}

// TestP1SideTableShrinkingAndGoRefsTrim verifies #11: Go-heap metadata (s.protos,
// s.shapes.metaRoots/metaTrans, s.goRefs) shrinks after churn + GC instead of retaining O(peak).
func TestP1SideTableShrinkingAndGoRefsTrim(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	// Retain 300 protos and 300 metatables/shapes simultaneously to build peak metadata,
	// then drop all references and verify GC shrinks every side table back down.
	runLuaP1(t, s, "=churn_meta", `
		KEEP_CHURN = {}
		for i = 1, 300 do
			local f = assert(load("return " .. i))
			assert(f() == i)
			local mt = { k = i }
			local t = setmetatable({ a = i }, mt)
			assert(t.a == i)
			KEEP_CHURN[i] = { f, t }
		end
	`)
	for i := range 300 {
		_, err := s.TryNewUserdata(i, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	peakProtos := len(s.protos)
	peakGoRefs := s.goRefs.SlotCount()
	if peakProtos < 250 || peakGoRefs < 250 {
		t.Fatalf("expected churn growth: peakProtos=%d peakGoRefs=%d", peakProtos, peakGoRefs)
	}
	s.SetGlobal("KEEP_CHURN", NilValue())

	s.CollectFull()
	s.CollectFull()

	if len(s.protos) >= peakProtos/2 {
		t.Fatalf("s.protos did not shrink after GC: peak=%d after=%d", peakProtos, len(s.protos))
	}
	if s.goRefs.SlotCount() >= peakGoRefs/2 {
		t.Fatalf("GoRefs did not trim after GC: peak=%d after=%d", peakGoRefs, s.goRefs.SlotCount())
	}
	if len(s.shapes.metaRoots) > 32 || len(s.shapes.metaTrans) > 32 {
		t.Fatalf("shape meta maps retained dead entries: metaRoots=%d metaTrans=%d",
			len(s.shapes.metaRoots), len(s.shapes.metaTrans))
	}
}

// TestP1ReentrantBuilderTempBytesAccounting verifies #27: reentrant callbacks inside
// table.concat, string.gsub, string.format, and require observe live accumulated builder
// bytes via s.tempBytes under WithMemoryLimit, and always restore s.tempBytes == 0.
func TestP1ReentrantBuilderTempBytesAccounting(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)
	s.CollectFull()
	s.SetMemoryLimit(s.MemoryUsage() + (256 << 10))

	res := runLuaP1(t, s, "=reentrant_tempbytes", `
		local chunk = string.rep("a", 48 * 1024)

		-- 1. table.concat __index observes accumulated sb.Len() in collectgarbage("count")
		local sawConcatGrowth = false
		local baseKB = collectgarbage("count")
		local proxy = setmetatable({}, {
			__len = function() return 4 end,
			__index = function(_, k)
				if k == 3 and collectgarbage("count") > baseKB + 80 then
					sawConcatGrowth = true
				end
				return chunk
			end,
		})
		local c = table.concat(proxy)
		assert(#c == 4 * #chunk and sawConcatGrowth, "table.concat did not account sb in tempBytes")
		c = nil
		collectgarbage("collect")

		-- 2. string.gsub callback observes accumulated output bytes in tempBytes
		local sawGsubGrowth = false
		baseKB = collectgarbage("count")
		local g = string.gsub("1234", ".", function(ch)
			if ch == "3" and collectgarbage("count") > baseKB + 80 then
				sawGsubGrowth = true
			end
			return chunk
		end)
		assert(#g == 4 * #chunk and sawGsubGrowth, "string.gsub did not account builder in tempBytes")
		g = nil
		collectgarbage("collect")

		-- 3. string.format __tostring callback observes accumulated output bytes in tempBytes
		local sawFmtGrowth = false
		baseKB = collectgarbage("count")
		local o1 = setmetatable({}, { __tostring = function() return chunk end })
		local o2 = setmetatable({}, { __tostring = function() return chunk end })
		local o3 = setmetatable({}, {
			__tostring = function()
				if collectgarbage("count") > baseKB + 80 then
					sawFmtGrowth = true
				end
				return "ok"
			end
		})
		local f = string.format("%s%s%s", o1, o2, o3)
		assert(#f == 2 * #chunk + 2 and sawFmtGrowth, "string.format did not account builder in tempBytes")
		f = nil
		collectgarbage("collect")

		-- 4. require searcher callback observes accumulated error buffer in tempBytes
		local sawReqGrowth = false
		baseKB = collectgarbage("count")
		local savedSearchers = package.searchers
		package.searchers = {
			function() return chunk end,
			function() return chunk end,
			function()
				if collectgarbage("count") > baseKB + 80 then
					sawReqGrowth = true
				end
				return "done"
			end,
		}
		local ok = pcall(require, "missing_reentrant_mod")
		package.searchers = savedSearchers
		assert(not ok and sawReqGrowth, "require did not account errBuf in tempBytes")

		return "ok"
	`)
	if len(res) != 1 || s.asString(res[0]).Str() != "ok" {
		t.Fatalf("reentrant tempBytes test failed: %v", res)
	}
	if s.tempBytes != 0 {
		t.Fatalf("s.tempBytes leaked non-zero value: %d", s.tempBytes)
	}
}

// TestP1ToStringAndStringOpsNoPreCloneOOM verifies #28: tostring() with __tostring
// returning a cached large string returns it directly without cloning/re-interning,
// and string.reverse/lower/upper check memory BEFORE cloning.
func TestP1ToStringAndStringOpsNoPreCloneOOM(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	res := runLuaP1(t, s, "=tostring_cached_big", `
		BIG_STR = string.rep("Z", 128 * 1024)
		BIG_OBJ = setmetatable({}, { __tostring = function() return BIG_STR end })
		collectgarbage("collect")
		return #BIG_STR
	`)
	if len(res) != 1 || res[0].Int() != 128*1024 {
		t.Fatalf("setup failed: %v", res)
	}

	// Only 32 KiB headroom remaining (< 128 KiB): tostring(BIG_OBJ) must NOT OOM,
	// while string.reverse/lower/upper(BIG_STR) MUST cleanly fail with "not enough memory".
	s.SetMemoryLimit(s.MemoryUsage() + (32 << 10))
	res2 := runLuaP1(t, s, "=tostring_tight_limit", `
		local s1 = tostring(BIG_OBJ)
		assert(s1 == BIG_STR and #s1 == 128 * 1024)

		local ok1, err1 = pcall(string.reverse, BIG_STR)
		assert(not ok1 and tostring(err1):find("not enough memory"), tostring(err1))
		local ok2, err2 = pcall(string.lower, BIG_STR)
		assert(not ok2 and tostring(err2):find("not enough memory"), tostring(err2))
		local ok3, err3 = pcall(string.upper, BIG_STR)
		assert(not ok3 and tostring(err3):find("not enough memory"), tostring(err3))
		return "ok"
	`)
	if len(res2) != 1 || s.asString(res2[0]).Str() != "ok" {
		t.Fatalf("tight-limit tostring/string ops failed: %v", res2)
	}
}

// TestP1PackMemLimitAndStdinAccounting verifies:
//   - PackWithControls enforces checkSize cleanly when configured (and respects MAX_SIZE),
//   - ensureFileReader accounts the 4 KiB bufio.Reader buffer for io.stdin.
func TestP1PackHardGuardAndStdinAccounting(t *testing.T) {
	oomSentinel := errors.New("not enough memory")
	_, err := luastdlib.PackWithControls("c1048576", func(n int64) error {
		if n > 65536 {
			return oomSentinel
		}
		return nil
	}, nil, luastdlib.PackValue{Kind: luastdlib.PackString, Str: ""})
	if !errors.Is(err, oomSentinel) {
		t.Fatalf("PackWithControls(c1048576, checkSize<=64KiB) = %v, want %v", err, oomSentinel)
	}

	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)
	lf, ok := s.asLuaFile(s.stdinInput)
	if !ok {
		t.Fatalf("expected stdin luaFile")
	}
	before := s.MemoryUsage()
	if _, err := s.ensureFileReader(lf); err != nil {
		t.Fatalf("ensureFileReader(stdin) failed: %v", err)
	}
	after := s.MemoryUsage()
	if after-before < 4096 {
		t.Fatalf("expected io.stdin bufio.Reader 4096B accounting, got delta=%d", after-before)
	}

	// Verify real Lua-level io.stdin:read("l") accounts the 4 KiB bufio.Reader buffer,
	// and BuildTemplate deducts lf.r.Size() cleanly when detaching std files.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	if _, err := pw.WriteString("hello-stdin\nsecond-line\n"); err != nil {
		pw.Close()
		t.Fatal(err)
	}
	pw.Close()

	origStdin := os.Stdin
	os.Stdin = pr
	sLua := NewState()
	os.Stdin = origStdin
	defer sLua.Close()

	beforeLua := sLua.MemoryUsage()
	res := runLuaP1(t, sLua, "=stdin_read_acct", `return io.stdin:read("l")`)
	if len(res) != 1 || !res[0].IsString() || sLua.asString(res[0]).Str() != "hello-stdin" {
		t.Fatalf("unexpected io.stdin:read result: %v", res)
	}
	afterLua := sLua.MemoryUsage()
	if afterLua-beforeLua < 4096 {
		t.Fatalf("expected Lua io.stdin:read to account 4096B bufio.Reader, got delta=%d", afterLua-beforeLua)
	}

	// Verify StdinReader falls back to raw lf.f (no unaccounted bufio.Reader) when memLimit blocks allocation.
	pr2, pw2, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr2.Close()
	_, _ = pw2.WriteString("x\n")
	pw2.Close()

	origStdin = os.Stdin
	os.Stdin = pr2
	sLim := NewState()
	os.Stdin = origStdin
	defer sLim.Close()
	sLim.SetMemoryLimit(sLim.MemoryUsage() + 64)
	rFallback := sLim.StdinReader()
	if rFallback != pr2 {
		t.Fatalf("expected StdinReader to fall back to raw lf.f under tight memLimit, got %T", rFallback)
	}
	lfLim, _ := sLim.asLuaFile(sLim.stdinInput)
	if lfLim.r != nil {
		t.Fatalf("expected lf.r to remain nil after memLimit rejection")
	}

	// Verify BuildTemplate deducts stdin lf.r.Size() when setup read from stdin.
	pr3, pw3, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr3.Close()
	_, _ = pw3.WriteString("tmpl-line\n")
	pw3.Close()

	origStdin = os.Stdin
	os.Stdin = pr3
	tmpl, err := BuildTemplate(LibAll, func(b *State) error {
		p, cerr := compiler.Compile("=tmpl_stdin", `assert(io.stdin:read("l") == "tmpl-line")`)
		if cerr != nil {
			return cerr
		}
		cl, lerr := b.Load(p)
		if lerr != nil {
			return lerr
		}
		_, rerr := b.Call(ClosureValue(cl))
		return rerr
	})
	os.Stdin = origStdin
	if err != nil {
		t.Fatalf("BuildTemplate(stdin read): %v", err)
	}
	sClone := tmpl.Clone(false)
	defer sClone.Close()
	if sClone.extraMemBytes < 0 {
		t.Fatalf("unexpected negative extraMemBytes after template clone: %d", sClone.extraMemBytes)
	}
}

// TestP1ArenaNativeWithUpvalsIsCollectableInWeakTable verifies that an ArenaNative
// carrying upvalues (even when nf.Collectable is left false) has natFlagCollectable set
// so weak-key / all-weak tables never leave gray ArenaNatives past atomic propagation.
func TestP1ArenaNativeWithUpvalsIsCollectableInWeakTable(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.OpenLibs(LibAll)

	upTbl := s.NewTable(0, 2)
	upTbl.RawSetStr(s, s.intern.Intern("tag"), StringValue(s.intern.Intern("alive")))
	nf := &NativeFunc{
		Name:      "upval_host",
		NumUpvals: 1,
		upvals:    []Value{TableValue(upTbl)},
		Fn: func(st *State, _ []Value) ([]Value, error) {
			return []Value{IntValue(1)}, nil
		},
	}
	fnVal, err := s.TryAllocNative(nf)
	if err != nil {
		t.Fatalf("TryAllocNative: %v", err)
	}
	an := arena.AsSmall[ArenaNative](s.arena, fnVal.Ref())
	if !an.isCollectable() {
		t.Fatalf("expected ArenaNative with upvals to have natFlagCollectable set")
	}

	// Place fnVal as value in both __mode="kv" and __mode="k" tables under a live key,
	// run full GC cycles, and verify the captured upvalue table stays live and intact.
	s.SetGlobal("fn_with_upval", fnVal)
	runLuaP1(t, s, "=weak_native_upval", `
		local liveKey = {}
		local wkv = setmetatable({ [liveKey] = fn_with_upval }, { __mode = "kv" })
		local wk  = setmetatable({ [liveKey] = fn_with_upval }, { __mode = "k" })
		local deadKey = {}
		local wkvDead = setmetatable({ [deadKey] = fn_with_upval }, { __mode = "kv" })
		deadKey = nil
		fn_with_upval = nil
		collectgarbage("collect")
		collectgarbage("collect")
		assert(wk[liveKey] ~= nil, "live-key entry in __mode='k' must survive")
		assert(wkv[liveKey] == wk[liveKey], "live native must survive in __mode='kv'")
		assert(next(wkvDead) == nil, "dead-key entry in __mode='kv' must be cleared")
		local _, uv = debug.getupvalue(wk[liveKey], 1)
		assert(type(uv) == "table" and uv.tag == "alive", "captured upvalue must stay live and intact")
		wk = nil
		collectgarbage("collect")
		collectgarbage("collect")
		assert(wkv[liveKey] == nil, "collectable upvalue-carrying native must be cleared from __mode='kv' once unreachable")
	`)
}

// TestP1FinalizerDeferredWhenStackOrFramesCannotGrowUnderMemLimit verifies ldo.c:228-240
// (luaD_checkminstack): when memLimit prevents pre-growing the 2 required CallInfos or
// BASIC_STACK_SIZE (40) Lua stack slots, gcCanRunFinalizer returns false before popping
// tobefnz so the finalizer is deferred (never dropped with "error in __gc (not enough memory)").
func TestP1FinalizerDeferredWhenStackOrFramesCannotGrowUnderMemLimit(t *testing.T) {
	t.Run("frames_memlimit", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)
		var warnBuf bytes.Buffer
		s.SetWarnings(true)
		s.SetErrOutput(&warnBuf)

		runLuaP1(t, s, "=fin_frames_setup", `
			FIN_RAN = 0
			VICTIM = setmetatable({}, { __gc = function() FIN_RAN = FIN_RAN + 1 end })
		`)
		// Flush all compilation/setup garbage first so the next CollectFull only separates VICTIM.
		s.CollectFull()

		mt := s.mainThread()
		// Grow frames to a LargeClass boundary (256 * 200B = 51200B) so growing by even 1 frame
		// strictly increases MemoryUsage() by 200B.
		if err := mt.ensureFrameCap(s, 256, maxFrames); err != nil {
			t.Fatalf("ensureFrameCap(256): %v", err)
		}
		s.SetGlobal("VICTIM", NilValue())

		savedNframe := mt.nframe
		// Leave only 1 free callFrame slot (luaD_checkminstack requires 2).
		mt.nframe = mt.framesCap - 1
		s.SetMemoryLimit(s.MemoryUsage() + 64)

		s.CollectFull()

		mt.nframe = savedNframe
		if got := s.GetGlobal("FIN_RAN").Int(); got != 0 {
			t.Fatalf("expected finalizer deferred when frames cannot grow under memLimit, got FIN_RAN=%d", got)
		}
		if warnBuf.Len() != 0 {
			t.Fatalf("unexpected __gc warning during deferred frame-limit collection: %q", warnBuf.String())
		}

		// Relax limit: deferred finalizer must still be in tobefnz and run cleanly.
		s.SetMemoryLimit(0)
		s.CollectFull()
		if got := s.GetGlobal("FIN_RAN").Int(); got != 1 {
			t.Fatalf("expected deferred finalizer to run after relaxing memLimit, got FIN_RAN=%d", got)
		}
		if warnBuf.Len() != 0 {
			t.Fatalf("unexpected __gc warning after relaxing memLimit: %q", warnBuf.String())
		}
	})

	t.Run("stack_memlimit", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.OpenLibs(LibAll)
		var warnBuf bytes.Buffer
		s.SetWarnings(true)
		s.SetErrOutput(&warnBuf)

		runLuaP1(t, s, "=fin_stack_setup", `
			FIN_RAN = 0
			VICTIM = setmetatable({}, { __gc = function() FIN_RAN = FIN_RAN + 1 end })
		`)
		s.CollectFull()
		s.SetGlobal("VICTIM", NilValue())

		mt := s.mainThread()
		// Grow stack into LargeClass (>32 KiB) so growing by even 1 slot strictly
		// increases MemoryUsage().
		if err := mt.ensureStack(s, 2048); err != nil {
			t.Fatalf("ensureStack(2048): %v", err)
		}
		savedTop := mt.top
		// Leave fewer than BASIC_STACK_SIZE (40) usable stack slots before stackSlack.
		mt.top = mt.stackLen - stackSlack - 10
		if mt.top < 0 {
			mt.top = 0
		}
		s.SetMemoryLimit(s.MemoryUsage() + 64)

		s.CollectFull()

		mt.top = savedTop
		if got := s.GetGlobal("FIN_RAN").Int(); got != 0 {
			t.Fatalf("expected finalizer deferred when stack cannot grow under memLimit, got FIN_RAN=%d", got)
		}
		if warnBuf.Len() != 0 {
			t.Fatalf("unexpected __gc warning during deferred stack-limit collection: %q", warnBuf.String())
		}

		s.SetMemoryLimit(0)
		s.CollectFull()
		if got := s.GetGlobal("FIN_RAN").Int(); got != 1 {
			t.Fatalf("expected deferred finalizer to run after relaxing memLimit, got FIN_RAN=%d", got)
		}
		if warnBuf.Len() != 0 {
			t.Fatalf("unexpected __gc warning after relaxing memLimit: %q", warnBuf.String())
		}
	})
}

// TestP1LongString64BitLenAndTableCaps verifies:
//   - LuaString preserves exact 64-bit byte lengths >= 4 GiB via the Len==math.MaxUint32
//     sentinel across Go, Plan 9 asm, and native JIT OP_LEN / rawlen / string.len without
//     widening the 32-byte LuaString header,
//   - Table array/hash limits align with PUC-Rio MAXASIZE (1<<31) and MAXHSIZE (1<<30)
//     and report table overflow instead of silently clamping at 1<<26.
func TestP1LongString64BitLenAndTableCaps(t *testing.T) {
	t.Run("long_string_64bit_length_sentinel", func(t *testing.T) {
		const fakeLen = int64(1)<<33 + 123
		for _, jitOn := range []bool{false, true} {
			s := NewState()
			defer s.Close()
			s.OpenLibs(LibAll)
			s.SetJITEnabled(jitOn)

			ls := s.Intern(strings.Repeat("x", 41))
			origLen, origID := ls.Len, ls.ID
			ls.Len = math.MaxUint32
			ls.ID = uint64(fakeLen)
			defer func() {
				ls.Len = origLen
				ls.ID = origID
			}()
			if got := int64(ls.ByteLen()); got != fakeLen {
				t.Fatalf("ByteLen() = %d, want %d", got, fakeLen)
			}
			s.SetGlobal("HUGE_LEN_STR", StringValue(ls))
			res := runLuaP1(t, s, "=long_str_64bit_len", `
				local last1, last2, last3
				for i = 1, 10 do
					last1 = #HUGE_LEN_STR
					last2 = rawlen(HUGE_LEN_STR)
					last3 = string.len(HUGE_LEN_STR)
				end
				return last1, last2, last3
			`)
			if len(res) != 3 || res[0].Int() != fakeLen || res[1].Int() != fakeLen || res[2].Int() != fakeLen {
				t.Fatalf("jit=%v got %v, want (%d, %d, %d)", jitOn, res, fakeLen, fakeLen, fakeLen)
			}
		}
	})

	t.Run("table_maxasize_and_maxhsize", func(t *testing.T) {
		var ct tableCounters
		ct.countInt(1 << 31)
		if ct.nums[31] != 1 || ct.na != 1 {
			t.Fatalf("countInt(1<<31) = nums[31]=%d na=%d, want 1, 1", ct.nums[31], ct.na)
		}
		if sz, ok := hashCapForLive(1<<27, false); !ok || sz != 1<<28 {
			t.Fatalf("hashCapForLive(1<<27) = (%d, %v), want (%d, true)", sz, ok, 1<<28)
		}
		if sz, ok := hashCapForLive((1<<29)+1, false); !ok || sz != maxHashSize {
			t.Fatalf("hashCapForLive(1<<29+1) = (%d, %v), want (%d, true)", sz, ok, maxHashSize)
		}
		if sz, ok := hashCapForLive(maxHashSize, false); ok || sz != 0 {
			t.Fatalf("hashCapForLive(MAXHSIZE) = (%d, %v), want (0, false)", sz, ok)
		}
		if got := hashCapForNew(maxHashSize - 1); got != maxHashSize {
			t.Fatalf("hashCapForNew(MAXHSIZE-1) = %d, want %d", got, maxHashSize)
		}
		// At MAXHSIZE nodes a table can no longer grow, so it must keep accepting
		// keys past the 70% threshold (no rehash on every insert) until full.
		full := &tableHash{mask: maxHashSize - 1, count: maxHashSize * 8 / 10, live: maxHashSize * 8 / 10}
		if hashShouldRehash(full) {
			t.Fatal("hashShouldRehash at 80% of MAXHSIZE = true, want false")
		}
		full.count, full.live = maxHashSize-1, maxHashSize-1
		if !hashShouldRehash(full) {
			t.Fatal("hashShouldRehash with one free node at MAXHSIZE = false, want true")
		}
	})
}
