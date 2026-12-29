package vm

import (
	"math"
	"testing"

	"github.com/yuchanns/moelua/internal/arena"
)

func TestProxyIndexMetatableShapeSharingAndPoisoning(t *testing.T) {
	t.Run("per_instance_metatable_shares_proxy_shape_and_preserves_protoEpoch", func(t *testing.T) {
		if !OptimizeEnabled {
			t.Skip("shape optimization disabled in faithful mode")
		}
		s := NewTestState()
		defer s.Close()

		cl, err := s.LoadChunk([]byte(`
			local Ball = {}
			function Ball:step()
				self.x = self.x + self.vx
				return self.x
			end
			local balls = {}
			for i = 1, 64 do
				balls[i] = setmetatable({ x = i, vx = 2 }, { __index = Ball })
			end
			local sum = 0
			for i = 1, 64 do
				sum = sum + balls[i]:step()
			end
			assert(not rawequal(getmetatable(balls[1]), getmetatable(balls[2])))
			assert(rawequal(getmetatable(balls[1]).__index, Ball))
			return balls, sum
		`), "=proxy_share")
		if err != nil {
			t.Fatal(err)
		}
		epochBefore := s.protoEpoch
		res, err := s.Call(cl)
		if err != nil {
			t.Fatal(err)
		}
		if res[1].Int() != 64*(65+4)/2 {
			t.Fatalf("unexpected sum: got %v", res[1])
		}
		if s.protoEpoch != epochBefore {
			t.Fatalf("per-instance {__index = Ball} should not bump protoEpoch: before=%d after=%d", epochBefore, s.protoEpoch)
		}
		balls := s.asTable(res[0])
		b1 := s.asTable(balls.RawGetInt(s, 1))
		b2 := s.asTable(balls.RawGetInt(s, 2))
		b64 := s.asTable(balls.RawGetInt(s, 64))
		if b1.shapeRef == arena.NullRef || b1.shapeRef != b2.shapeRef || b1.shapeRef != b64.shapeRef {
			t.Fatalf("expected all instances to share one proxy shape, got b1=%d b2=%d b64=%d", b1.shapeRef, b2.shapeRef, b64.shapeRef)
		}
		sh := b1.shapePtr(s.arena)
		if !sh.isMetaProxy() {
			t.Fatalf("expected shapeFlagMetaProxy on shared proxy shape")
		}
		if b1.metaRef == b2.metaRef {
			t.Fatalf("expected distinct underlying metatable tables per instance")
		}
	})

	t.Run("in_place_proxy_mt_index_mutation_invalidates_and_isolates_instances", func(t *testing.T) {
		s := NewTestState()
		defer s.Close()

		// Critical soundness test: mutate mt1.__index = Other, then read t2.m BEFORE t1.m.
		// If proxy shape were re-cached on t2 without poisoning, t1.m would wrongly read Ball.m!
		cl, err := s.LoadChunk([]byte(`
			local Ball = { kind = "ball" }
			local Other = { kind = "other" }
			function Ball:tag() return "B:" .. self.id end
			function Other:tag() return "O:" .. self.id end

			local function readKind(o) return o.kind end
			local function callTag(o) return o:tag() end
			local function readId(o) return o.id end

			local mt1 = { __index = Ball }
			local mt2 = { __index = Ball }
			local t1 = setmetatable({ id = 1 }, mt1)
			local t2 = setmetatable({ id = 2 }, mt2)

			-- Warm monomorphic ICs on the shared proxy shape.
			assert(readKind(t1) == "ball" and readKind(t2) == "ball")
			assert(callTag(t1) == "B:1" and callTag(t2) == "B:2")
			assert(readId(t1) == 1 and readId(t2) == 2)

			-- Mutate mt1 in place!
			mt1.__index = Other

			-- Exercise t2 FIRST (still points to Ball), THEN t1 (now points to Other).
			assert(readKind(t2) == "ball")
			assert(callTag(t2) == "B:2")
			assert(readKind(t1) == "other")
			assert(callTag(t1) == "O:1")
			assert(readId(t1) == 1 and readId(t2) == 2)

			-- Future instances using {__index = Ball} must still behave identically.
			local t3 = setmetatable({ id = 3 }, { __index = Ball })
			assert(readKind(t3) == "ball" and callTag(t3) == "B:3")
			return "ok"
		`), "=proxy_poison_index")
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Call(cl)
		if err != nil || len(res) != 1 || s.FormatValue(res[0]) != "ok" {
			t.Fatalf("unexpected result: res=%v err=%v", res, err)
		}
	})

	t.Run("in_place_proxy_mt_newindex_and_setmetatable_and_rawset", func(t *testing.T) {
		s := NewTestState()
		defer s.Close()

		cl, err := s.LoadChunk([]byte(`
			local C1 = { v = 10 }
			local mt1 = { __index = C1 }
			local mt2 = { __index = C1 }
			local a = setmetatable({ x = 1 }, mt1)
			local b = setmetatable({ x = 2 }, mt2)

			local function setY(o, v) o.y = v end
			local function setZ(o, v) o.z = v end
			-- Warm icAddSlot on shared proxy shape (transitioning proxy shape must preserve proxy flag).
			setY(a, 100)
			setY(b, 200)
			assert(a.y == 100 and b.y == 200)

			-- Add __newindex to mt1 in place, then write to b BEFORE a.
			local logged = {}
			mt1.__newindex = function(self, k, v) logged[k] = v end
			setZ(b, 20)
			setZ(a, 10)
			assert(b.z == 20 and rawget(a, "z") == nil and logged.z == 10)

			-- Also test setting a metatable onto a proxy metatable + rawset integer/table keys.
			local C2 = { k = "c2" }
			local pm = { __index = C2 }
			local p = setmetatable({}, pm)
			assert(p.k == "c2")
			setmetatable(pm, { __index = { extra = 1 } })
			pm[1] = 42
			pm[{}] = 99
			assert(p.k == "c2")

			-- Self-referential metatable must not trigger proxy canonicalization bug.
			local selfMT = { __index = C2 }
			setmetatable(selfMT, selfMT)
			assert(selfMT.k == "c2")
			return "ok"
		`), "=proxy_poison_newindex")
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Call(cl)
		if err != nil || len(res) != 1 || s.FormatValue(res[0]) != "ok" {
			t.Fatalf("unexpected result: res=%v err=%v", res, err)
		}
	})

	t.Run("proxy_shape_gc_reclaims_wrapper_mt_and_poison_oom_safe", func(t *testing.T) {
		s := NewTestState()
		defer s.Close()

		proto, err := s.NewTable(0, 1)
		if err != nil {
			t.Fatal(err)
		}
		str1, err := s.intern.Intern("v")
		if err != nil {
			t.Fatal(err)
		}
		MustNoErr(t, proto.RawSetStr(s, str1, IntValue(7)))
		str2, err := s.intern.Intern("PROTO")
		if err != nil {
			t.Fatal(err)
		}
		MustNoErr(t, s.GlobalEnv().RawSetStr(s, str2, TableValue(proto)))

		mt, err := s.NewTable(0, 1)
		if err != nil {
			t.Fatal(err)
		}
		str3, err := s.intern.Intern("__index")
		if err != nil {
			t.Fatal(err)
		}
		MustNoErr(t, mt.RawSetStr(s, str3, TableValue(proto)))
		mtRef := mt.self
		obj, err := s.NewTable(0, 1)
		if err != nil {
			t.Fatal(err)
		}
		str4, err := s.intern.Intern("x")
		if err != nil {
			t.Fatal(err)
		}
		MustNoErr(t, obj.RawSetStr(s, str4, IntValue(1)))
		s.setMetatable(obj, mt)
		mt = nil
		obj = nil

		s.CollectFull()
		if s.arena.IsLive(mtRef) {
			t.Fatalf("dropped proxy wrapper metatable was retained by shape caches")
		}

		// Verify poisoned proxy migration under tight memory limit falls back safely without stale memExceeded.
		cl, err := s.LoadChunk([]byte(`
			local P = { val = "P" }
			local Q = { val = "Q" }
			local m1 = { __index = P }
			local o1 = setmetatable({ a = 1 }, m1)
			local function getV(o) return o.val end
			assert(getV(o1) == "P")
			m1.__index = Q
			return getV, o1
		`), "=proxy_oom")
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Call(cl)
		if err != nil {
			t.Fatal(err)
		}
		// Tight cap equal to current usage so optional non-proxy shape migration cannot allocate.
		s.SetMemoryLimit(s.MemoryUsage())
		v, err := s.Call1(res[0], res[1])
		s.SetMemoryLimit(0)
		if err != nil {
			t.Fatalf("poisoned proxy read failed under tight memLimit: %v", err)
		}
		if s.FormatValue(v) != "Q" {
			t.Fatalf("expected Q after in-place __index update under tight memLimit, got %q", s.FormatValue(v))
		}
		if s.memExceeded {
			t.Fatalf("expected memExceeded to stay cleared after optional proxy migration skip")
		}
	})

	t.Run("clearing_proxy_index_releases_prototype_for_weak_tables_without_reaccessing_instances", func(t *testing.T) {
		s := NewTestState()
		defer s.Close()

		cl, err := s.LoadChunk([]byte(`
			local weak = setmetatable({}, { __mode = "v" })
			local function getX(o) return o.x end
			local mt, instIdle, instOwn
			do
				local proto = { method = function() return 42 end }
				weak[1] = proto
				mt = { __index = proto }
				instIdle = setmetatable({ x = 1 }, mt)
				instOwn = setmetatable({ x = 2 }, { __index = proto })
				-- Warm own-slot IC on instOwn; leave instIdle untouched after construction.
				assert(getX(instOwn) == 2)
				-- Replace/clear __index on both metatables without touching instIdle or slow-accessing instOwn.
				mt.__index = nil
				getmetatable(instOwn).__index = nil
			end

			-- Even with instIdle idle and instOwn only hitting own-slot IC, proto must be collected!
			assert(getX(instOwn) == 2)
			collectgarbage("collect")
			collectgarbage("collect")
			assert(weak[1] == nil, "stale proxy Shape retained old prototype across GC")

			-- Both instances remain completely valid afterward (and no longer see old proto method).
			assert(instIdle.x == 1 and instIdle.method == nil)
			assert(instOwn.x == 2 and instOwn.method == nil)
			return "ok"
		`), "=proxy_weak_release")
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Call(cl)
		if err != nil || len(res) != 1 || s.FormatValue(res[0]) != "ok" {
			t.Fatalf("unexpected result: res=%v err=%v", res, err)
		}
	})
}

func TestTableSortCustomComparatorAndSetTabUpIC(t *testing.T) {
	s := NewTestState()
	defer s.Close()

	cl, err := s.LoadChunk([]byte(`
		-- 1. Global counter via OP_SETTABUP IC inside custom 2-arg comparator.
		cmpCount = 0
		local a, x = {}, 42
		for idx = 1, 2000 do
			x = (x * 16807) % 2147483647
			a[idx] = x / 2147483647
		end
		table.sort(a, function(u, v)
			cmpCount = cmpCount + 1
			return v < u
		end)
		assert(cmpCount > 0)
		for idx = 2, #a do
			assert(a[idx - 1] >= a[idx])
		end

		-- 2. Deleting global key invalidates OP_SETTABUP IC (respects __newindex afterward).
		local function bump() cmpCount = (cmpCount or 0) + 1 end
		bump()
		local prev = cmpCount
		cmpCount = nil
		local intercepted = 0
		setmetatable(_ENV, {
			__newindex = function(t, k, v)
				intercepted = intercepted + 1
				rawset(t, k, v)
			end
		})
		bump()
		assert(intercepted == 1 and cmpCount == 1 and prev > 1)
		setmetatable(_ENV, nil)

		-- 3. 0-param, 1-param, vararg, and __call-table comparators.
		local t0 = {3, 1, 2}
		table.sort(t0, function() return false end)
		assert(#t0 == 3)

		local seen = 0
		local t1 = {3, 1, 2}
		table.sort(t1, function(a) seen = seen + 1; return false end)
		assert(seen > 0)

		local tv = {5, 1, 4, 2, 3}
		table.sort(tv, function(...)
			local x, y = ...
			return x < y
		end)
		for i = 1, 5 do assert(tv[i] == i) end

		local tc = {5, 1, 4, 2, 3}
		local okTbl, errTbl = pcall(table.sort, tc, setmetatable({}, { __call = function(_, x, y) return x > y end }))
		assert(not okTbl and tostring(errTbl):find("function expected"))

		local tn = {5, 1, 4, 2, 3}
		table.sort(tn, math.ult)
		for i = 1, 5 do assert(tn[i] == i) end

		-- 4. Float sort with NaN follows PUC-Rio auxsort.
		local tnan = {3.0, 1.0, 0/0, 2.0, 4.0}
		table.sort(tnan)
		assert(tnan[1] == 2.0 and tnan[2] == 3.0 and tnan[3] ~= tnan[3] and tnan[4] == 1.0 and tnan[5] == 4.0)
		local tmany = {0/0, 5.5, 0/0, 1.5, 0/0, 3.5, 2.5, 0/0}
		table.sort(tmany)
		assert(tmany[1] ~= tmany[1] and tmany[2] ~= tmany[2] and tmany[3] ~= tmany[3] and
			tmany[4] == 1.5 and tmany[5] == 2.5 and tmany[6] == 3.5 and tmany[7] == 5.5 and tmany[8] ~= tmany[8])
		return "ok"
	`), "=sort_settabup")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil || len(res) != 1 || s.FormatValue(res[0]) != "ok" {
		t.Fatalf("unexpected result: res=%v err=%v", res, err)
	}
}

func TestTableSortAuxSortParity(t *testing.T) {
	s := NewTestState()
	defer s.Close()

	sortFn, err := s.GetField(GetGlobalRaw(s, "table"), "sort")
	if err != nil {
		t.Fatal(err)
	}
	demoteStr, err := s.Intern("demote")
	if err != nil {
		t.Fatal(err)
	}
	assertFloatParity := func(name string, vals []float64, wantBits []uint64) {
		t.Helper()
		tf, err := s.NewTable(0, 0)
		if err != nil {
			t.Fatal(err)
		}
		tg, err := s.NewTable(0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for i, v := range vals {
			MustNoErr(t, tf.RawSetInt(s, int64(i+1), FloatValue(v)))
			MustNoErr(t, tg.RawSetInt(s, int64(i+1), FloatValue(v)))
		}
		if OptimizeEnabled && tf.arrKind != arrFloat {
			t.Fatalf("%s: expected arrFloat before sort, got %v", name, tf.arrKind)
		}
		MustNoErr(t, tg.RawSetInt(s, int64(len(vals)+1), StringValue(demoteStr)))
		MustNoErr(t, tg.RawSetInt(s, int64(len(vals)+1), NilValue()))
		if tg.arrKind != arrGeneric {
			t.Fatalf("%s: expected arrGeneric demoted table, got %v", name, tg.arrKind)
		}
		if _, err := s.Call(sortFn, TableValue(tf)); err != nil {
			t.Fatalf("%s: arrFloat sort err: %v", name, err)
		}
		if _, err := s.Call(sortFn, TableValue(tg)); err != nil {
			t.Fatalf("%s: arrGeneric sort err: %v", name, err)
		}
		if OptimizeEnabled && tf.arrKind != arrFloat {
			t.Fatalf("%s: expected arrFloat after sort, got %v", name, tf.arrKind)
		}
		for i := range vals {
			b1 := math.Float64bits(tf.RawGetInt(s, int64(i+1)).Float())
			b2 := math.Float64bits(tg.RawGetInt(s, int64(i+1)).Float())
			if b1 != b2 {
				t.Fatalf("%s slot %d: arrFloat=%016x arrGeneric=%016x", name, i+1, b1, b2)
			}
			if wantBits != nil && b1 != wantBits[i] {
				t.Fatalf("%s slot %d: got %016x want %016x", name, i+1, b1, wantBits[i])
			}
		}
	}

	negZero := math.Copysign(0, -1)
	nan := math.NaN()

	// 1. Genuine arrFloat N=20 -0.0/+0.0 exact PUC-Rio Lua 5.5.1 sign-bit order
	//    (diverged under parent slices.Sort), NaN parity, and skewed N=400
	//    triggering nextSortPivotRng on round 1 (p=2, (400-3)/128 = 3 > 1).
	zeros20 := make([]float64, 20)
	for i := range zeros20 {
		if (i+1)%2 == 0 {
			zeros20[i] = negZero
		}
	}
	zeros20[0], zeros20[9], zeros20[19] = 1.0, -1.0, 0.5
	want20 := []float64{
		-1.0, negZero, 0.0, 0.0, 0.0, 0.0, negZero, negZero, 0.0, 0.0,
		0.0, 0.0, negZero, negZero, negZero, negZero, 0.0, negZero, 0.5, 1.0,
	}
	want20Bits := make([]uint64, len(want20))
	for i, v := range want20 {
		want20Bits[i] = math.Float64bits(v)
	}
	assertFloatParity("zeros20", zeros20, want20Bits)
	assertFloatParity("nan_mixed", []float64{3.0, 1.0, nan, 2.0, 4.0, negZero, 0.0, nan}, nil)

	skew400 := make([]float64, 400)
	for i := range skew400 {
		switch i % 3 {
		case 0:
			skew400[i] = negZero
		case 1:
			skew400[i] = 0.0
		default:
			skew400[i] = float64(i)
		}
	}
	skew400[0], skew400[199], skew400[399] = -2.0, -1.0, 500.0
	assertFloatParity("skew400_rng", skew400, nil)

	// 2. Genuine arrInt prototype table notifies onProtoMutate when sorted via auxSortNumSmall.
	proto, err := s.NewTable(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range []int64{3, 1, 2} {
		MustNoErr(t, proto.RawSetInt(s, int64(i+1), IntValue(v)))
	}
	mt, err := s.NewTable(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	idxKey, err := s.Intern("__index")
	if err != nil {
		t.Fatal(err)
	}
	MustNoErr(t, mt.RawSet(s, StringValue(idxKey), TableValue(proto)))
	child, err := s.NewTable(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	s.setMetatable(child, mt)
	if v, err := s.tableGetInt(TableValue(child), 1); err != nil || v.Int() != 3 {
		t.Fatalf("child[1] before sort = %v, err=%v", v, err)
	}
	if OptimizeEnabled && (proto.arrKind != arrInt || !proto.isProto()) {
		t.Fatalf("expected proto arrInt before sort, got kind=%v isProto=%v", proto.arrKind, proto.isProto())
	}
	epochBefore := s.protoEpoch
	if _, err := s.Call(sortFn, TableValue(proto)); err != nil {
		t.Fatalf("proto arrInt sort err: %v", err)
	}
	if OptimizeEnabled && (proto.arrKind != arrInt || s.protoEpoch == epochBefore) {
		t.Fatalf("expected arrInt onProtoMutate bump: kind=%v epoch=%d->%d", proto.arrKind, epochBefore, s.protoEpoch)
	}
	for i := int64(1); i <= 3; i++ {
		if v, err := s.tableGetInt(TableValue(child), i); err != nil || v.Int() != i {
			t.Fatalf("child[%d] after sort = %v, err=%v", i, v, err)
		}
	}

	// 3. Genuine arrFloat with custom comparator exercises popSet arrFloat fast path
	//    on the first two swaps, then demotes to arrGeneric mid-sort on call #3.
	tfDemote, err := s.NewTable(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range []float64{3.0, 1.0, 4.0, 2.0} {
		MustNoErr(t, tfDemote.RawSetInt(s, int64(i+1), FloatValue(v)))
	}
	if OptimizeEnabled && tfDemote.arrKind != arrFloat {
		t.Fatalf("expected arrFloat before custom sort, got %v", tfDemote.arrKind)
	}
	MustNoErr(t, s.SetGlobalMM("tfDemote", TableValue(tfDemote)))

	// 4. Lua-level PUC-Rio 5.5.1 parity: exact comparison/proxy order, j<i invalid order,
	//    error priority, string table-like sort, debug.setlocal live slot 2, and HookMaskRet
	//    on genuine arrInt/arrFloat tables.
	cl, err := s.LoadChunk([]byte(`
		-- Mid-sort demotion of genuine arrFloat after popSet arrFloat swaps.
		do
			local calls = 0
			table.sort(tfDemote, function(x, y)
				calls = calls + 1
				if calls == 3 then tfDemote[5] = "demote" end
				return x < y
			end)
			assert(tfDemote[1] == 1.0 and tfDemote[2] == 2.0 and tfDemote[3] == 3.0 and
				tfDemote[4] == 4.0 and tfDemote[5] == "demote")
		end

		-- Exact comparison sequence (N=10).
		do
			local a, log = {5, 3, 8, 1, 9, 2, 7, 4, 6, 3}, {}
			table.sort(a, function(x, y)
				log[#log + 1] = x .. "," .. y
				return x < y
			end)
			assert(table.concat(log, ";") ==
				"3,5;9,3;5,9;3,5;8,5;5,4;1,5;6,5;5,7;5,2;6,5;5,2;9,7;8,7;9,8;6,8;8,8;8,6;6,7;2,3;4,2;3,4;3,3;3,1;3,3;3,1;4,3;1,2")
		end

		-- Exact proxy __len/__index/__newindex sequence.
		do
			local backing, ops = {5, 2, 4, 1, 3}, {}
			local proxy = setmetatable({}, {
				__len = function() ops[#ops + 1] = "L"; return #backing end,
				__index = function(_, k) ops[#ops + 1] = "G" .. k; return backing[k] end,
				__newindex = function(_, k, v) ops[#ops + 1] = "S" .. k .. "=" .. v; backing[k] = v end,
			})
			table.sort(proxy)
			assert(table.concat(backing, ",") == "1,2,3,4,5")
			assert(table.concat(ops, ";") ==
				"L;G1;G5;S1=3;S5=5;G3;G1;G5;G3;G4;S3=1;S4=4;G2;G3;G4;G3;S4=4;S4=4;G1;G3;S1=1;S3=3;G2;G1;G3")
		end

		-- Backward j<i invalid order path (distinct from always-true i==up-1).
		do
			local c = 0
			local ok, err = pcall(function()
				table.sort({1, 2, 3, 4}, function(x, y)
					c = c + 1
					if c <= 3 then return x < y end
					if c == 4 then return false end
					return true
				end)
			end)
			assert(not ok and c == 6 and tostring(err):find("invalid order function for sorting", 1, true))
		end

		-- Error priority: array too big precedes arg #2 type check.
		do
			local big = setmetatable({}, { __len = function() return (1 << 31) - 1 end })
			local ok, err = pcall(table.sort, big, 5)
			assert(not ok and tostring(err):find("array too big", 1, true))
		end

		-- Lua 5.5.1 string sort with __index/__newindex, plus checktab failure
		-- keeping pushed slots and re-checking live slot 1 after __gc mutation.
		do
			local mt = getmetatable("")
			local oldIdx, oldNew = mt.__index, mt.__newindex
			local log = {}
			mt.__index = function(str, k)
				if type(k) == "number" then return string.byte(str, k) end
				return oldIdx[k]
			end
			mt.__newindex = function(_, k, v) log[#log + 1] = k .. "=" .. v end
			local ok, err = pcall(function() table.sort("cba") end)
			mt.__index, mt.__newindex = oldIdx, oldNew
			assert(ok, tostring(err))
			assert(table.concat(log, ",") == "1=97,3=99,2=99,1=98")

			local function runDrop(twoArgs)
				local t = {3, 1, 2}
				mt.__newindex = function() error("unexpected", 0) end
				collectgarbage("incremental")
				collectgarbage("param", "stepmul", 0)
				collectgarbage("collect")
				collectgarbage("stop")
				setmetatable({}, { __gc = function()
					if debug.getinfo(2, "f").func == table.sort then
						mt.__newindex = nil
						debug.setlocal(2, 1, t)
					end
				end })
				collectgarbage("restart")
				local okDrop, errDrop
				if twoArgs then okDrop, errDrop = pcall(table.sort, "x", nil)
				else okDrop, errDrop = pcall(table.sort, "x") end
				mt.__newindex = oldNew
				return okDrop, errDrop, t
			end
			local ok2, err2, t2 = runDrop(true)
			assert(ok2 and err2 == nil and t2[1] == 1 and t2[2] == 2 and t2[3] == 3)
			local ok1, err1 = runDrop(false)
			assert(not ok1 and tostring(err1):find("bad argument #2", 1, true) and tostring(err1):find("got table", 1, true))
		end

		-- Live slot 2 mutation via debug.setlocal in __len and comparator.
		do
			local a, called = {3, 1, 2}, 0
			setmetatable(a, {
				__len = function()
					debug.setlocal(2, 2, function(x, y) called = called + 1; return x > y end)
					return 3
				end
			})
			table.sort(a, nil)
			assert(called > 0 and a[1] == 3 and a[2] == 2 and a[3] == 1)

			local b = {3, 1, 2}
			setmetatable(b, {
				__len = function()
					debug.setlocal(2, 2, "bad")
					return 3
				end
			})
			local okBad, eBad = pcall(function() table.sort(b, nil) end)
			assert(not okBad and tostring(eBad):find("function expected, got string", 1, true))

			local c, switched = {5, 1, 4, 2, 3}, 0
			table.sort(c, function(x, y)
				switched = switched + 1
				debug.setlocal(2, 2, nil)
				return x < y
			end)
			assert(switched == 1 and table.concat(c, ",") == "1,2,3,4,5")
		end

		-- Return hook sees lua_settop(L, 2) on genuine arrInt/arrFloat (ftransfer=3, ntransfer=0).
		do
			local function checkRetHook(t, ...)
				local info
				debug.sethook(function(ev)
					if ev == "return" then
						local d = debug.getinfo(2, "nr")
						if d.name == "sort" then
							info = d.ftransfer .. "," .. d.ntransfer
						end
					end
				end, "r")
				table.sort(t, ...)
				debug.sethook()
				return info
			end
			local ti, tf = {}, {}
			for i = 1, 3 do ti[i] = 4 - i; tf[i] = (4 - i) * 1.0 end
			assert(checkRetHook(ti) == "3,0")
			assert(checkRetHook(ti, nil, "extra") == "3,0")
			assert(checkRetHook(tf) == "3,0")
			assert(checkRetHook({1}) == "2,0")
		end
		return "ok"
	`), "=sort_auxsort_parity")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil || len(res) != 1 || s.FormatValue(res[0]) != "ok" {
		t.Fatalf("unexpected result: res=%v err=%v", res, err)
	}
	if tfDemote.arrKind != arrGeneric {
		t.Fatalf("expected tfDemote to demote to arrGeneric, got %v", tfDemote.arrKind)
	}
}
