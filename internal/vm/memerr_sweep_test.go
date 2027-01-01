package vm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"unsafe"

	"github.com/yuchanns/moelua/internal/compiler"
)

// TestMemErrSweepVM implements a memerr.lua-style critical memory-limit sweep across
// allocating VM operations. For each operation, it sweeps memLimit across tight deltas
// above the post-GC baseline and verifies:
//   - zero panics
//   - zero leaked deferred memory error flags after the call
//   - subsequent no-alloc operations do not fail spuriously
//   - if the operation succeeds, post-GC MemoryUsage() stays within the configured limit
//   - operation-specific invariants (e.g. os.date("*t") never returns a truncated table)
func TestMemErrSweepVM(t *testing.T) {
	cases := []struct {
		name  string
		setup string
		op    string
		check string // optional assertion run when ok == true (with result in _res)
	}{
		{
			name: "table_create",
			op:   `return table.create(200, 32)`,
		},
		{
			name:  "table_pack",
			op:    `return table.pack(1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20)`,
			check: `assert(type(_res) == "table" and _res.n == 20 and _res[20] == 20)`,
		},
		{
			name: "os_date_table",
			op:   `return os.date("*t", 1700000000)`,
			check: `
				assert(type(_res) == "table")
				for _, k in ipairs({"year","month","day","hour","min","sec","wday","yday","isdst"}) do
					assert(_res[k] ~= nil, "truncated os.date table missing field: " .. k)
				end
			`,
		},
		{
			name: "shape_transitions_and_dict_demote",
			op: `
				local t = {}
				for i = 1, 80 do
					t["k" .. i] = i
				end
				return t
			`,
			check: `assert(_res.k1 == 1 and _res.k80 == 80)`,
		},
		{
			name: "typed_array_grow_and_promote",
			op: `
				local t = {}
				for i = 1, 200 do t[i] = i end
				t[50] = "promote"
				return t
			`,
			check: `assert(_res[1] == 1 and _res[50] == "promote" and _res[200] == 200)`,
		},
		{
			name: "hash_growth",
			op: `
				local t = {}
				for i = 1, 80 do t[i * 1000] = i end
				return t
			`,
			check: `assert(_res[1000] == 1 and _res[80000] == 80)`,
		},
		{
			name:  "concat_fast_and_slow",
			setup: `local a = string.rep("a", 64); local mt = setmetatable({}, {__concat = function(x, y) return tostring(y) end})`,
			op:    `local s = a .. a .. a .. a; return mt .. s .. a`,
			check: `assert(type(_res) == "string")`,
		},
		{
			name:  "string_gsub_and_format",
			setup: `local base = string.rep("ab", 120)`,
			op:    `local s = string.gsub(base, "a", "XYZ"); return string.format("%q", s)`,
			check: `assert(type(_res) == "string" and #_res > 200)`,
		},
		{
			name:  "string_gmatch",
			setup: `local src = "one two three four five"`,
			op: `
				local out = {}
				for w in string.gmatch(src, "%w+") do out[#out+1] = w end
				return out
			`,
			check: `assert(#_res == 5 and _res[5] == "five")`,
		},
		{
			name:  "string_pack_unpack",
			setup: `local packed = string.pack("s2s2s2", string.rep("x", 100), string.rep("y", 100), string.rep("z", 100))`,
			op:    `local a, b, c = string.unpack("s2s2s2", packed); return a .. b .. c`,
			check: `assert(#_res == 300)`,
		},
		{
			name:  "load_chunk",
			op:    `local f = assert(load("local x = {1,2,3,4,5}; return x[5]")); return f()`,
			check: `assert(_res == 5)`,
		},
		{
			name: "coroutine_create_resume_stack_grow",
			op: `
				local function rec(n) if n <= 0 then return 1 end local a,b,c,d = n,n,n,n return rec(n-1)+a-a+b-b+c-c+d-d end
				local co = coroutine.create(function() return rec(60) end)
				local ok, v = coroutine.resume(co)
				if not ok then error(v) end
				return v
			`,
			check: `assert(_res == 1)`,
		},
		{
			name: "setmetatable_with_meta",
			op: `
				local t = {a = 1, b = 2}
				local mt = {__index = {c = 3}}
				setmetatable(t, mt)
				return t.c
			`,
			check: `assert(_res == 3)`,
		},
		{
			name:  "vararg_table",
			setup: `local function make(...t) return t end`,
			op:    `return make(1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20)`,
			check: `assert(_res.n == 20 and _res[20] == 20)`,
		},
	}

	deltas := []int64{0, 64, 128, 256, 384, 512, 768, 1024, 1536, 2048, 3072, 4096, 6144, 8192, 16384, 32768, 65536, 131072, 262144}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sawOK := false
			sawOOM := false
			for _, delta := range deltas {
				s := NewTestState()
				src := fmt.Sprintf(`
					%s
					_sentinel = 1
					function _run()
						%s
					end
					function _verify(_res)
						%s
					end
				`, tc.setup, tc.op, tc.check)
				cl, err := s.LoadChunk([]byte(src), "=memerr_setup")
				if err != nil {
					s.Close()
					t.Fatalf("load setup: %v", err)
				}
				if _, err := s.Call(cl); err != nil {
					s.Close()
					t.Fatalf("run setup: %v", err)
				}
				// Enable a generous limit before measuring baseline so CollectFull counts
				// reachable strings consistently with active memLimit accounting.
				s.SetMemoryLimit(1 << 30)
				s.CollectFull()
				base := s.MemoryUsage()
				limit := base + delta
				s.SetMemoryLimit(limit)

				runFn := GetGlobalRaw(s, "_run")
				res, callErr := s.Call(runFn)

				// 1. Never leak deferred memory error after a call.
				if leaked := s.consumeMemErr(); leaked != nil {
					s.Close()
					t.Fatalf("delta=%d: leaked VM error: %v", delta, leaked)
				}

				// 2. Subsequent unrelated no-alloc global update must not fail spuriously.
				str1, err := s.Intern("_sentinel")
				if err != nil {
					t.Fatal(err)
				}
				if err := s.GlobalEnv().RawSetStr(s, str1, IntValue(2)); err != nil {
					s.Close()
					t.Fatalf("delta=%d: spurious error on no-alloc write after callErr=%v: %v", delta, callErr, err)
				}

				if callErr != nil {
					if !strings.Contains(callErr.Error(), "not enough memory") {
						s.Close()
						t.Fatalf("delta=%d: unexpected non-OOM error: %v", delta, callErr)
					}
					sawOOM = true
				} else {
					sawOK = true
					val := NilValue()
					if len(res) > 0 {
						val = res[0]
					}
					// Root result via PinTemp (inline slot) before verifying post-GC live bytes stay <= limit.
					mark := s.PinTempMark()
					if err := s.PinTemp(val); err != nil {
						t.Fatal(err)
					}
					s.CollectFull()
					after := s.MemoryUsage()
					s.UnpinTemp(mark)
					if after > limit {
						s.Close()
						t.Fatalf("delta=%d: succeeded with post-GC MemoryUsage=%d > limit=%d", delta, after, limit)
					}
					if tc.check != "" {
						s.SetMemoryLimit(0)
						if _, verr := s.Call(GetGlobalRaw(s, "_verify"), val); verr != nil {
							s.Close()
							t.Fatalf("delta=%d: invariant check failed on success: %v", delta, verr)
						}
					}
				}
				s.Close()
			}
			if !sawOOM {
				t.Errorf("%s: sweep never hit OOM (deltas may be too large)", tc.name)
			}
			if !sawOK {
				t.Errorf("%s: sweep never succeeded (deltas may be too small)", tc.name)
			}
		})
	}
}

// TestMemErrAddFSAndAddSearcherPreservesSearchers verifies that AddFS and AddSearcher
// under tight memory limits never corrupt package.searchers or leak memExceeded.
func TestMemErrAddFSAndAddSearcherPreservesSearchers(t *testing.T) {
	for _, delta := range []int64{0, 16, 48, 96, 160, 256, 512, 2048} {
		s := NewTestState()
		s.CollectFull()
		str2, err := s.Intern("searchers")
		if err != nil {
			t.Fatal(err)
		}
		origSearchers := s.AsTable(s.AsTable(GetGlobalRaw(s, "package")).RawGetStr(s, str2))
		origLen := origSearchers.Len(s)
		origVals := make([]Value, origLen)
		for i := int64(1); i <= origLen; i++ {
			origVals[i-1] = origSearchers.RawGetInt(s, i)
		}

		s.SetMemoryLimit(s.MemoryUsage() + delta)
		addErr := s.AddFS(fstest.MapFS{"m.lua": {Data: []byte("return 1")}})
		if leaked := s.consumeMemErr(); leaked != nil {
			s.Close()
			t.Fatalf("AddFS delta=%d leaked mem error: %v", delta, leaked)
		}

		// Every original searcher must still be present (either in-place on OOM, or shifted +1 on success).
		curLen := origSearchers.Len(s)
		if addErr != nil && curLen != origLen {
			s.Close()
			t.Fatalf("AddFS delta=%d failed (%v) but mutated searchers length: orig=%d cur=%d", delta, addErr, origLen, curLen)
		}
		if addErr == nil && curLen != origLen+1 {
			s.Close()
			t.Fatalf("AddFS delta=%d succeeded but searchers length unchanged: orig=%d cur=%d", delta, origLen, curLen)
		}
		if curLen == origLen {
			for i := int64(1); i <= origLen; i++ {
				if origSearchers.RawGetInt(s, i) != origVals[i-1] {
					s.Close()
					t.Fatalf("AddFS delta=%d OOM overwrote searcher slot %d", delta, i)
				}
			}
		} else {
			if origSearchers.RawGetInt(s, 1) != origVals[0] {
				s.Close()
				t.Fatalf("AddFS delta=%d moved preload searcher", delta)
			}
			for i := int64(2); i <= origLen; i++ {
				if origSearchers.RawGetInt(s, i+1) != origVals[i-1] {
					s.Close()
					t.Fatalf("AddFS delta=%d lost searcher %d", delta, i)
				}
			}
		}

		// Also exercise AddSearcher under tight memory.
		beforeLen := origSearchers.Len(s)
		nf := &NativeFunc{Name: "custom_searcher", Fn: func(*State, []Value) ([]Value, error) { return nil, nil }}
		_ = s.AddSearcher(nf)
		if leaked := s.consumeMemErr(); leaked != nil {
			s.Close()
			t.Fatalf("AddSearcher delta=%d leaked mem error: %v", delta, leaked)
		}
		if cur := origSearchers.Len(s); cur != beforeLen && cur != beforeLen+1 {
			s.Close()
			t.Fatalf("AddSearcher delta=%d corrupted searchers length: before=%d cur=%d", delta, beforeLen, cur)
		}
		s.Close()
	}

	// Deterministic typed arrInt -> arrGeneric widening OOM rollback inside AddFS.
	t.Run("typed_arrInt_rollback", func(t *testing.T) {
		if !OptimizeEnabled {
			t.Skip("typed arrays disabled under moeluafaithful")
		}
		s, err := NewStateWithLibs(LibBase|LibPackageSafe, true, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		arr, err := s.NewTable(0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for i := int64(1); i <= 3; i++ {
			if err := arr.RawSetInt(s, i, IntValue(i*10)); err != nil {
				t.Fatal(err)
			}
		}
		if arr.arrKind != arrInt || arr.arrCap < 4 {
			t.Fatalf("expected arrInt cap>=4, got kind=%d cap=%d", arr.arrKind, arr.arrCap)
		}
		if err := s.rawSetStrVal(s.activePackageTable(), "searchers", TableValue(arr)); err != nil {
			t.Fatal(err)
		}
		s.CollectFull()
		nLive, nMeta, ok := s.arena.AllocCost(int(unsafe.Sizeof(ArenaNative{})))
		if !ok {
			t.Fatal("AllocCost(ArenaNative) failed")
		}
		gMeta, ok := s.goRefs.AllocCost()
		if !ok {
			t.Fatal("GoRefs.AllocCost failed")
		}
		s.SetMemoryLimit(s.MemoryUsage() + nLive + nMeta + gMeta)
		err = s.AddFS(fstest.MapFS{"m.lua": {Data: []byte("return 1")}})
		s.SetMemoryLimit(0)
		if kind, ok := ErrorKindOf(err); !ok || kind != ErrorMemory {
			t.Fatalf("typed arrInt AddFS err = %v, want ErrorMemory", err)
		}
		if arr.Len(s) != 3 || arr.RawGetInt(s, 1).Int() != 10 || arr.RawGetInt(s, 2).Int() != 20 || arr.RawGetInt(s, 3).Int() != 30 {
			t.Fatalf("AddFS widening OOM corrupted typed searchers: len=%d [%v %v %v]",
				arr.Len(s), arr.RawGetInt(s, 1), arr.RawGetInt(s, 2), arr.RawGetInt(s, 3))
		}
	})
}

// TestGCDebtAutoStepWithoutMemLimit verifies that table growth, slow concat, io.read,
// and vararg/thread allocations all accumulate GC debt and trigger __gc/weak
// collection even when memLimit == 0 (matching PUC-Rio Lua 5.5.1).
func TestGCDebtAutoStepWithoutMemLimit(t *testing.T) {
	t.Run("table_growth", func(t *testing.T) {
		s := NewTestState()
		defer s.Close()
		cl, err := s.LoadChunk([]byte(`
			local fired = false
			setmetatable({}, {__gc = function() fired = true end})
			local wk = setmetatable({}, {__mode = "v"}); wk[1] = {}
			for i = 1, 80 do
				local t = {}
				for j = 1, 2000 do t[j] = j end
				if fired and wk[1] == nil then break end
			end
			assert(fired, "__gc must fire from table array growth debt without memLimit")
			assert(wk[1] == nil, "weak value must clear from table growth debt")
			return "ok"
		`), "=debt_table")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(cl); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("slow_concat", func(t *testing.T) {
		s := NewTestState()
		defer s.Close()
		cl, err := s.LoadChunk([]byte(`
			local obj = setmetatable({}, {__concat = function() return 1 end})
			local big = string.rep("x", 8192)
			collectgarbage()
			local fired = false
			setmetatable({}, {__gc = function() fired = true end})
			for i = 1, 500 do
				local _ = obj .. big .. big
				if fired then break end
			end
			assert(fired, "__gc must fire from slow concat string debt without memLimit")
			return "ok"
		`), "=debt_concat")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(cl); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("io_read", func(t *testing.T) {
		tmp := filepath.Join(t.TempDir(), "lines.txt")
		line := strings.Repeat("a", 512) + "\n"
		var b strings.Builder
		b.Grow(len(line) * 1500)
		for range 1500 {
			b.WriteString(line)
		}
		if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}

		s := NewTestState()
		defer s.Close()
		cl, err := s.LoadChunk([]byte(fmt.Sprintf(`
			local f = assert(io.open(%q, "r"))
			local fired = false
			setmetatable({}, {__gc = function() fired = true end})
			for i = 1, 1500 do
				local l = f:read("l")
				if not l or fired then break end
			end
			f:close()
			assert(fired, "__gc must fire from file:read('l') debt without memLimit")
			return "ok"
		`, tmp)), "=debt_ioread")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(cl); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("vararg_and_thread", func(t *testing.T) {
		s := NewTestState()
		defer s.Close()
		cl, err := s.LoadChunk([]byte(`
			local function mk(...t) return t end
			local fired = false
			setmetatable({}, {__gc = function() fired = true end})
			for i = 1, 1000 do
				local _ = mk(1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16)
				if fired then break end
			end
			assert(fired, "__gc must fire from OP_VARARGPREP debt without memLimit")
			return "ok"
		`), "=debt_vararg")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(cl); err != nil {
			t.Fatal(err)
		}
	})
}

// TestConcatFastPathRespectsTempBytes verifies that OP_CONCAT fast path accounts for
// active compiler tempBytes when checking memLimit (Track 2 P2-5 regression).
func TestConcatFastPathRespectsTempBytes(t *testing.T) {
	s := NewTestState()
	defer s.Close()
	const limit = int64(2_000_000)
	s.SetMemoryLimit(limit)
	cl, err := s.LoadChunk([]byte(`
		local x = string.rep("x", 16384)
		local keep = {}
		local n = 0
		local ok, err = pcall(function()
			local fn, lerr = load(function()
				n = n + 1
				if n == 1 then return "return '" end
				if n <= 40 then
					-- Build strings while compiler holds tempBytes for the unfinished literal.
					keep[#keep+1] = x .. x .. x .. x .. tostring(n)
					return string.rep("a", 8192)
				end
				if n == 41 then return "'" end
				return nil
			end)
			if not fn then error(lerr) end
		end)
		return ok, tostring(err)
	`), "=concat_tempbytes")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(cl); err != nil {
		t.Fatal(err)
	}
	if usage := s.MemoryUsage(); usage > limit {
		t.Fatalf("MemoryUsage=%d exceeded memLimit=%d after concat during load(reader)", usage, limit)
	}
}

// TestPackAndVarargHashAccounting verifies that table.pack and named vararg tables
// do not under-account their hash part in either optimization or faithful mode (Track 2 P2-7).
func TestPackAndVarargHashAccounting(t *testing.T) {
	s := NewTestState()
	defer s.Close()
	cl, err := s.LoadChunk([]byte(`
		local function mk(...t) return t end
		G_PACK = {}
		G_VAR = {}
		for i = 1, 200 do
			G_PACK[i] = table.pack(1,2,3,4,5,6,7,8,9,10)
			G_VAR[i] = mk(1,2,3,4,5,6,7,8,9,10)
		end
	`), "=pack_vararg_acct")
	if err != nil {
		t.Fatal(err)
	}
	clRef, err := s.Ref(cl)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Unref(clRef)
	s.SetMemoryLimit(64 * 1024 * 1024)
	s.CollectFull()
	if _, err := s.Call(cl); err != nil {
		t.Fatal(err)
	}
	before := s.MemoryUsage()
	s.CollectFull()
	after := s.MemoryUsage()
	// Recount must not jump upward (no under-accounted hash nodes in faithful or opt mode).
	if after > before+1024 {
		t.Fatalf("under-accounted table.pack/vararg tables: beforeGC=%d afterGC=%d (+%d bytes)", before, after, after-before)
	}
}

func TestTemplateInitAccountingAndOpenLibsRetry(t *testing.T) {
	for _, k := range []string{"LUA_PATH_5_5", "LUA_PATH", "LUA_CPATH_5_5", "LUA_CPATH"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}

	// 1. Precomputed cloneInitLive/cloneInitMeta match exact initial MemoryStats across
	// empty, full-stdlib, and rich custom templates (protos, gmatch, GoRefs, upvalIDs).
	richTmpl, err := BuildTemplate(LibAll, 0, nil, func(s *State) error {
		p, err := compiler.Compile("=rich", `
			local captured = 1
			fn = function(x) return x + captured end
			iter = string.gmatch("hello world", "%w+")
			tok = debug.upvalueid(iter, 1)
			frozen_big = string.rep("A", 128 * 1024)
		`)
		if err != nil {
			return err
		}
		cl, err := s.Load(p)
		if err != nil {
			return err
		}
		if _, err := s.Call(ClosureValue(cl)); err != nil {
			return err
		}
		ud, err := s.NewUserdata("host-data", 0)
		if err != nil {
			return err
		}
		return s.SetGlobalMM("ud", ud)
	})
	if err != nil {
		t.Fatalf("BuildTemplate(rich): %v", err)
	}
	if richTmpl.lastUpvalTokenID == 0 {
		t.Fatalf("expected non-zero richTmpl.lastUpvalTokenID")
	}
	if richTmpl.cloneInitLive >= 128*1024 {
		t.Fatalf("RichCustom cloneInitLive=%d should exclude 128 KiB frozen long string", richTmpl.cloneInitLive)
	}

	for _, tc := range []struct {
		name string
		tmpl *Template
	}{
		{"LibNone", getStdTemplate(LibNone)},
		{"LibAll", getStdTemplate(LibAll)},
		{"RichCustom", richTmpl},
	} {
		wantTotal := tc.tmpl.cloneInitLive + tc.tmpl.cloneInitMeta
		if _, err := tc.tmpl.Clone(false, wantTotal-1, nil); err == nil {
			t.Fatalf("%s: Clone(wantTotal-1) succeeded", tc.name)
		} else if kind, ok := ErrorKindOf(err); !ok || kind != ErrorMemory {
			t.Fatalf("%s: Clone(wantTotal-1) err = %v", tc.name, err)
		}
		s, err := tc.tmpl.Clone(false, wantTotal, nil)
		if err != nil {
			t.Fatalf("%s: Clone(wantTotal=%d): %v", tc.name, wantTotal, err)
		}
		st := s.MemoryStats()
		s.Close()
		if st.Live != tc.tmpl.cloneInitLive || st.Metadata != tc.tmpl.cloneInitMeta || st.Used() != wantTotal {
			t.Fatalf("%s: cloned MemoryStats = %+v, want Live=%d Meta=%d", tc.name, st, tc.tmpl.cloneInitLive, tc.tmpl.cloneInitMeta)
		}
	}

	// 2. BuildTemplate(setup == nil) enforces memLimit across bootstrap stages, nil Clone & closed VM methods error.
	unlim, err := newBootstrapStateWithLibsSeed(LibBase, 0, nil, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	bootNeed := unlim.MemoryUsage()
	unlim.Close()
	for _, lim := range []int64{1, 1024, 3072, 6144, 12288, bootNeed / 2} {
		if _, err := BuildTemplate(LibBase, lim, nil, nil); err == nil {
			t.Fatalf("BuildTemplate(LibBase, %d, nil) succeeded", lim)
		} else if kind, ok := ErrorKindOf(err); !ok || kind != ErrorMemory {
			t.Fatalf("BuildTemplate(LibBase, %d, nil) err = %v", lim, err)
		}
	}
	if _, err := BuildTemplate(LibBase, bootNeed, nil, nil); err != nil {
		t.Fatalf("BuildTemplate(LibBase, bootNeed=%d, nil): %v", bootNeed, err)
	}
	if _, err := (*Template)(nil).Clone(false, 0, nil); err == nil {
		t.Fatalf("(*Template)(nil).Clone succeeded")
	}
	cs := NewTestState()
	cs.Close()
	for name, err := range map[string]error{
		"OpenSelectedLibs": cs.OpenSelectedLibs(LibBase, 0),
		"PreloadLibs":      cs.PreloadLibs(LibMath),
		"SetNoEnv":         cs.SetNoEnv(),
		"ApplyPackageEnv":  cs.ApplyPackageEnv(),
		"AddFS":            cs.AddFS(fstest.MapFS{}),
		"AddSearcher":      cs.AddSearcher(&NativeFunc{Name: "x"}),
	} {
		if !errors.Is(err, ErrStateClosed) {
			t.Fatalf("closed %s = %v, want ErrStateClosed", name, err)
		}
	}

	// Idempotent SetNoEnv on a WithNoEnv template does 0 allocs at exact clone budget.
	noEnvTmpl, err := BuildTemplate(LibAll, 0, nil, func(s *State) error { return s.SetNoEnv() })
	if err != nil {
		t.Fatal(err)
	}
	exactNoEnv := noEnvTmpl.cloneInitLive + noEnvTmpl.cloneInitMeta
	sn, err := noEnvTmpl.Clone(true, exactNoEnv, nil)
	if err != nil || sn.MemoryUsage() != exactNoEnv {
		if sn != nil {
			sn.Close()
		}
		t.Fatalf("noEnvTmpl.Clone(true, %d) = (%v, %v)", exactNoEnv, sn, err)
	}
	sn.Close()

	// 3. Repeated OpenLibs OOM retries must not leak duplicate native descriptors or metadata
	// (covering both shared template natives COW-rollback and already-owned natives rollback).
	for _, tc := range []struct {
		name    string
		preOpen LibMask
		mask    LibMask
	}{
		{"LibString_shared", LibNone, LibString},
		{"LibString_owned", LibTable, LibString},
		{"LibPackage_shared", LibNone, LibPackage},
	} {
		ref, err := NewStateWithLibs(LibBase, true, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.preOpen != 0 {
			if err := ref.OpenSelectedLibs(tc.preOpen, 0); err != nil {
				ref.Close()
				t.Fatal(err)
			}
		}
		ref.CollectFull()
		before := ref.MemoryUsage()
		if err := ref.OpenSelectedLibs(tc.mask, 0); err != nil {
			ref.Close()
			t.Fatal(err)
		}
		ref.CollectFull()
		// Fail roughly halfway through the library's retained cost.
		margin := (ref.MemoryUsage() - before) / 2
		wantEntries := len(ref.natives.entries)
		wantMeta := ref.MemoryStats().Metadata
		ref.Close()

		retry, err := NewStateWithLibs(LibBase, true, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.preOpen != 0 {
			if err := retry.OpenSelectedLibs(tc.preOpen, 0); err != nil {
				retry.Close()
				t.Fatal(err)
			}
		}
		// Partial registrations that Lua keeps on error (e.g. registry._CLIBS) may let a
		// later attempt fit, so only the first attempt must fail.
		oomAttempts := 0
		for i := range 3 {
			retry.CollectFull()
			retry.SetMemoryLimit(retry.MemoryUsage() + margin)
			err := retry.OpenSelectedLibs(tc.mask, 0)
			retry.SetMemoryLimit(0)
			if err == nil {
				if i == 0 {
					retry.Close()
					t.Fatalf("%s: expected OOM at margin=%d", tc.name, margin)
				}
				break
			}
			if !isMemError(err) {
				retry.Close()
				t.Fatalf("%s: expected memory error at margin=%d, got %v", tc.name, margin, err)
			}
			oomAttempts++
			retry.CollectFull()
		}
		if err := retry.OpenSelectedLibs(tc.mask, 0); err != nil {
			retry.Close()
			t.Fatalf("%s retry OpenLibs: %v", tc.name, err)
		}
		retry.CollectFull()
		gotEntries := len(retry.natives.entries)
		gotMeta := retry.MemoryStats().Metadata
		retry.Close()
		if gotEntries != wantEntries || gotMeta != wantMeta {
			t.Fatalf("%s after %d OOM retries: natives=%d meta=%d, want natives=%d meta=%d",
				tc.name, oomAttempts, gotEntries, gotMeta, wantEntries, wantMeta)
		}
	}
}
