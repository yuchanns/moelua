package vm

import (
	"testing"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

func TestDeferredStackFreesScopedPerThread(t *testing.T) {
	s := NewState()
	defer s.Close()

	var (
		outerSawDeferred bool
		innerRan         bool
	)

	s.registerFunc(s.GlobalEnv(), "inner_native", 0, func(s *State, args []Value) ([]Value, error) {
		innerRan = true
		if len(args) != 1 {
			t.Errorf("inner_native: got %d args, want 1", len(args))
		}
		return []Value{IntValue(999)}, nil
	})

	s.registerFunc(s.GlobalEnv(), "outer_native", 0, func(s *State, args []Value) ([]Value, error) {
		if len(args) != 6 {
			t.Fatalf("outer_native: got %d args, want 6", len(args))
		}
		coVal := args[3]
		growFn := args[4]
		coResume := args[5]

		// Grow the parent thread's stack while outer_native borrows args from the old stack.
		if _, err := s.Call(growFn); err != nil {
			return nil, err
		}
		if len(s.deferredStackFrees) == 0 {
			t.Fatalf("expected parent old stack to be deferred while nativeArgsDepth > 0")
		}
		parentDeferredRef := s.deferredStackFrees[0].ref
		parentDeferredLen := s.deferredStackFrees[0].len
		parentThreadRef := s.curRef
		outerSawDeferred = true

		// Resume a second coroutine whose native call returns and drops its own nativeArgsDepth to 0.
		res, err := s.Call(coResume, coVal)
		if err != nil {
			return nil, err
		}
		if len(res) < 2 || res[0].IsFalsy() {
			t.Fatalf("coroutine.resume failed: %v", res)
		}
		if v, ok := res[1].ToInt(); !ok || v != 999 {
			t.Fatalf("coroutine.resume result = %v, want 999", res[1])
		}

		// Parent thread's deferred stack buffer must STILL be live and preserved in deferredStackFrees.
		found := false
		for _, df := range s.deferredStackFrees {
			if df.ref == parentDeferredRef && df.owner == parentThreadRef {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("parent deferred stack %v was prematurely removed by child coroutine native return", parentDeferredRef)
		}
		if !s.arena.IsLive(parentDeferredRef) {
			t.Fatalf("parent deferred stack %v was prematurely freed by child coroutine native return", parentDeferredRef)
		}

		// Allocate same-sized Arena buffers and overwrite them to catch any premature free/reuse.
		clobberSize := parentDeferredLen * int(unsafe.Sizeof(Value{}))
		var scratch []arena.ObjRef
		for range 8 {
			ref, aerr := s.arena.Alloc(clobberSize)
			if aerr != nil {
				t.Fatalf("clobber alloc failed: %v", aerr)
			}
			fill := arena.SliceFast[Value](s.arena, ref, 0, parentDeferredLen)
			for i := range fill {
				fill[i] = IntValue(-123456)
			}
			scratch = append(scratch, ref)
		}
		for _, ref := range scratch {
			s.arena.Free(ref)
		}

		// Borrowed args slice must still hold its original uncorrupted values, and returning a
		// subslice aliasing the deferred buffer must survive outer_native's finishNativeArgs.
		for i, want := range []int64{11, 22, 33} {
			got, ok := args[i].ToInt()
			if !ok || got != want {
				t.Fatalf("borrowed args[%d] corrupted: got %v, want %d", i, args[i], want)
			}
		}
		return args[:3], nil
	})

	cl, err := s.LoadChunk([]byte(`
		local function grow(n)
			if n <= 0 then return 0 end
			local a, b, c, d, e, f, g, h = 1, 2, 3, 4, 5, 6, 7, 8
			return grow(n - 1) + a - a + b - b + c - c + d - d + e - e + f - f + g - g + h - h
		end
		local child = coroutine.create(function()
			return inner_native(42)
		end)
		local parent = coroutine.create(function()
			local a, b, c = outer_native(11, 22, 33, child, function() return grow(60) end, coroutine.resume)
			return a, b, c
		end)
		local ok, r1, r2, r3 = coroutine.resume(parent)
		assert(ok, r1)
		return r1, r2, r3
	`), "=deferred_stack_per_thread")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil {
		t.Fatalf("Call failed: %v", err)
	}
	if !outerSawDeferred || !innerRan {
		t.Fatalf("test did not exercise expected path: outerSawDeferred=%v innerRan=%v", outerSawDeferred, innerRan)
	}
	if len(s.deferredStackFrees) != 0 {
		t.Fatalf("deferredStackFrees leaked after parent native returned: len=%d", len(s.deferredStackFrees))
	}
	if len(res) != 3 {
		t.Fatalf("got %d return values, want 3", len(res))
	}
	for i, want := range []int64{11, 22, 33} {
		got, ok := res[i].ToInt()
		if !ok || got != want {
			t.Fatalf("res[%d] = %v, want %d", i, res[i], want)
		}
	}
}

func TestOpenUpvalTwupsZeroAllocAndResurrection(t *testing.T) {
	states := [2]*State{NewStateWithLibs(0, true), NewStateWithLibs(0, true)}
	for _, s := range states {
		t.Cleanup(s.Close)
		seed, err := s.allocClosedUpvalInTx(nil, NilValue())
		if err != nil {
			t.Fatal(err)
		}
		s.tempRoots = append(s.tempRoots, seed.self)
		s.mainThread().top = 12
		_, uvSz := arena.SizeClassFor(int(unsafe.Sizeof(Upvalue{})))
		s.SetMemoryLimit(s.MemoryUsage() + 16*int64(uvSz))
	}
	cur, batches := states[0], [2][]int{{6, 2, 10, 4, 6, 2}, {3}}
	for _, runs := range []int{1, 3} {
		if n := testing.AllocsPerRun(runs, func() {
			th := cur.mainThread()
			for _, batch := range batches {
				for _, idx := range batch {
					if th.findOrCreateUpval(cur, idx) == nil {
						t.Fatal("findOrCreateUpval failed")
					}
				}
				th.closeUpvals(cur, 0)
				cur.CollectFull()
			}
			cur = states[1]
		}); n != 0 {
			t.Fatalf("runs=%d allocs=%v", runs, n)
		}
	}
	s := NewState()
	defer s.Close()
	runMemLimitLua(t, s, "twups_resurrect", `local saved, get, set
		local co = coroutine.create(function() local v={1}; get,set=function() return v end,function(x) v=x end; coroutine.yield() end)
		assert(coroutine.resume(co)); local c = setmetatable({t=co},{__gc=function(self) saved=self.t end})
		co, c = nil, nil; collectgarbage("collect")
		local fresh={2}; local wf=setmetatable({fresh},{__mode="v"}); set(fresh); fresh=nil
		local wc=setmetatable({saved},{__mode="v"}); saved=nil; collectgarbage("collect")
		assert(wc[1]==nil and wf[1]~=nil and get()[1]==2)`)
}

func TestThreadAllocMemoryLimitAccountsArenaSizeClasses(t *testing.T) {
	s := NewState()
	defer s.Close()

	fn, err := s.LoadChunk([]byte(`return 1`), "=tiny_coro")
	if err != nil {
		t.Fatal(err)
	}
	fnPin := s.Ref(fn)
	defer s.Unref(fnPin)
	s.CollectFull()

	base := s.MemoryUsage()
	live, meta, ok := s.arena.AllocBatchCost(
		int(unsafe.Sizeof(Thread{})),
		stackBytesForSlots(defaultStackSlots),
		defaultFrameCap*int(unsafe.Sizeof(callFrame{})),
	)
	if !ok {
		t.Fatal("AllocBatchCost failed")
	}
	est := live + meta

	// Setting the limit 1 byte below the rounded Arena cost must reject NewThread without overshooting.
	s.SetMemoryLimit(base + est - 1)
	if co, err := s.NewThread(fn); err == nil {
		t.Fatalf("NewThread unexpectedly succeeded under limit=%d (est=%d, usage=%d, co=%v)",
			base+est-1, est, s.MemoryUsage(), co)
	}
	if usage := s.MemoryUsage(); usage > base+est-1 {
		t.Fatalf("MemoryUsage=%d exceeded limit=%d after rejected NewThread", usage, base+est-1)
	}

	// Setting the limit to the exact rounded Arena cost must allow NewThread and stay within budget.
	s.SetMemoryLimit(base + est)
	co, err := s.NewThread(fn)
	if err != nil {
		t.Fatalf("NewThread failed at exact rounded budget (base=%d est=%d): %v", base, est, err)
	}
	if usage := s.MemoryUsage(); usage > base+est {
		t.Fatalf("NewThread succeeded while exceeding memory limit: usage=%d > limit=%d (base=%d est=%d)",
			usage, base+est, base, est)
	}
	coPin := s.Ref(ThreadValue(co))
	defer s.Unref(coPin)

	// Frame growth check must also use exact rounded Arena slot + metadata deltas.
	beforeGrow := s.MemoryUsage()
	growNeed := defaultFrameCap + 1
	liveDelta, metaDelta, ok := s.arena.ReallocCost(co.framesRef, defaultFrameCap*2*int(unsafe.Sizeof(callFrame{})))
	if !ok {
		t.Fatal("ReallocCost overflow")
	}
	growDelta := liveDelta + metaDelta
	s.SetMemoryLimit(beforeGrow + growDelta - 1)
	if err := co.ensureFrameCap(s, growNeed); err == nil {
		t.Fatalf("ensureFrameCap unexpectedly succeeded under limit=%d (usage=%d)",
			beforeGrow+growDelta-1, s.MemoryUsage())
	}
	s.SetMemoryLimit(beforeGrow + growDelta)
	if err := co.ensureFrameCap(s, growNeed); err != nil {
		t.Fatalf("ensureFrameCap failed at exact rounded delta=%d: %v", growDelta, err)
	}
	if usage := s.MemoryUsage(); usage > beforeGrow+growDelta {
		t.Fatalf("ensureFrameCap exceeded limit: usage=%d > limit=%d", usage, beforeGrow+growDelta)
	}
}

func TestDeadCoroutineReleasesAuxiliaryArenaBuffers(t *testing.T) {
	s := NewState()
	defer s.Close()

	cl, err := s.LoadChunk([]byte(`
		local function make_vals(n)
			local t = {}
			for i = 1, n do t[i] = i end
			return t
		end
		local big = make_vals(5000)
		local closable = setmetatable({}, { __close = function() end })

		-- Normal completion: retain coroutine handle globally after yielding 5,000 values,
		-- opening upvalues, and marking a <close> variable.
		DEAD_CO = coroutine.create(function()
			local x = 42
			local f = function() return x end
			local c <close> = closable
			coroutine.yield(table.unpack(big))
			return f()
		end)
		local ok = coroutine.resume(DEAD_CO)
		assert(ok)
		local ok2, v = coroutine.resume(DEAD_CO)
		assert(ok2 and v == 42)

		-- Errored completion: retain errored coroutine handle globally after yielding 5,000 values.
		ERR_CO = coroutine.create(function()
			local c <close> = closable
			coroutine.yield(table.unpack(big))
			error("boom")
		end)
		assert(coroutine.resume(ERR_CO))
		local ok3 = coroutine.resume(ERR_CO)
		assert(not ok3)

		big = nil
		collectgarbage("collect")
		collectgarbage("collect")
		return DEAD_CO, ERR_CO
	`), "=dead_coro_aux_release")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil {
		t.Fatalf("Call failed: %v", err)
	}
	deadCo := s.asThread(res[0])
	if deadCo.yieldValsRef != arena.NullRef || deadCo.yieldValsCap != 0 {
		t.Fatalf("completed coroutine retained yieldValsRef=%v cap=%d", deadCo.yieldValsRef, deadCo.yieldValsCap)
	}
	if deadCo.openUpval != arena.NullRef {
		t.Fatalf("completed coroutine retained openUpval=%v", deadCo.openUpval)
	}
	if deadCo.tbclist != tbcEmpty {
		t.Fatalf("completed coroutine retained tbclist=%d", deadCo.tbclist)
	}

	errCo := s.asThread(res[1])
	if errCo.yieldValsRef != arena.NullRef || errCo.yieldValsCap != 0 {
		t.Fatalf("errored coroutine retained yieldValsRef=%v cap=%d", errCo.yieldValsRef, errCo.yieldValsCap)
	}
	if errCo.tbclist == tbcEmpty {
		t.Fatalf("errored coroutine should keep pending tbclist before coroutine.close")
	}

	// Closing the errored coroutine must also clear its TBC chain and close upvalues.
	closeCl, err := s.LoadChunk([]byte(`
		local ok, err = coroutine.close(ERR_CO)
		assert(not ok and string.find(tostring(err), "boom", 1, true))
		collectgarbage("collect")
	`), "=close_err_co")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(closeCl); err != nil {
		t.Fatalf("close_err_co failed: %v", err)
	}
	if errCo.tbclist != tbcEmpty || errCo.openUpval != arena.NullRef {
		t.Fatalf("closed errored coroutine retained tbclist=%d openUpval=%v", errCo.tbclist, errCo.openUpval)
	}
}

// TestInStackTBCDeltaChainDummyNodesAndShrink verifies PUC-Rio lfunc.c dummy-node links
// across gaps exceeding 65535 stack slots and confirms active-thread stack shrinking
// preserves live TBC deltas while reclaiming oversized stack memory.
func TestInStackTBCDeltaChainDummyNodesAndShrink(t *testing.T) {
	s := NewState()
	defer s.Close()

	th := s.mainThread()
	const (
		idx0 = 0
		idx1 = 1
		idx2 = tbcMaxDelta + 500    // requires 1 dummy node
		idx3 = 2*tbcMaxDelta + 1000 // requires another dummy node
	)
	if err := th.ensureStack(s, idx3+4); err != nil {
		t.Fatalf("ensureStack: %v", err)
	}
	st := th.stackSlice(s.arena)
	for _, idx := range []int{idx0, idx1, idx2, idx3} {
		st[idx] = IntValue(int64(idx))
		th.linkTBC(s.arena, idx)
	}
	th.top = idx3 + 1

	// Pop top two across dummy nodes, leaving idx1 and idx0 active.
	if got := th.popTBC(s.arena); got != idx3 {
		t.Fatalf("pop 1 = %d, want %d", got, idx3)
	}
	if got := th.popTBC(s.arena); got != idx2 {
		t.Fatalf("pop 2 = %d, want %d", got, idx2)
	}
	if int(th.tbclist) != idx1 {
		t.Fatalf("tbclist after popping dummy-chained slots = %d, want %d", th.tbclist, idx1)
	}

	// Shrink oversized active stack while idx0 and idx1 are still active at exact full limit.
	th.top = idx1 + 1
	beforeLen := th.stackLen
	beforeBytes := s.arena.SlotSize(th.stackRef)
	s.SetMemoryLimit(s.MemoryUsage())
	th.shrinkStack(s)
	s.SetMemoryLimit(0)
	if th.stackLen >= beforeLen || s.arena.SlotSize(th.stackRef) >= beforeBytes {
		t.Fatalf("expected active stack shrink with live TBC: len %d->%d bytes %d->%d",
			beforeLen, th.stackLen, beforeBytes, s.arena.SlotSize(th.stackRef))
	}
	if got := th.popTBC(s.arena); got != idx1 {
		t.Fatalf("post-shrink pop 1 = %d, want %d", got, idx1)
	}
	if got := th.popTBC(s.arena); got != idx0 {
		t.Fatalf("post-shrink pop 2 = %d, want %d", got, idx0)
	}
	if th.tbclist != tbcEmpty {
		t.Fatalf("tbclist = %d after draining all slots, want %d", th.tbclist, tbcEmpty)
	}
}
