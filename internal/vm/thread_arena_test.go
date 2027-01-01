package vm

import (
	"testing"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

func TestDeferredStackFreesScopedPerThread(t *testing.T) {
	s := NewTestState()
	defer s.Close()

	var (
		outerSawDeferred bool
		innerRan         bool
		parentCoro       *Thread
	)

	MustNoErr(t, s.registerStaticFunc(s.GlobalEnv(), &NativeFunc{Name: "inner_native", Fn: func(s *State, args []Value) ([]Value, error) {
		innerRan = true
		if len(args) != 1 {
			t.Errorf("inner_native: got %d args, want 1", len(args))
		}
		return []Value{IntValue(999)}, nil
	}}))

	MustNoErr(t, s.registerStaticFunc(s.GlobalEnv(), &NativeFunc{Name: "outer_native", Fn: func(s *State, args []Value) ([]Value, error) {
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
		parentTh := s.cur()
		if parentTh.deferredStacks == arena.NullRef {
			t.Fatalf("expected parent old stack to be deferred while nativeArgsDepth > 0")
		}
		parentDeferredRef := parentTh.deferredStacks
		parentCoro = parentTh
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

		// Parent thread's deferred stack buffer must STILL be live and preserved in parentTh.deferredStacks.
		found := false
		for ref, n := parentTh.deferredStacks, int(parentTh.deferredStackLen); ref != arena.NullRef; {
			if ref == parentDeferredRef {
				found = true
				break
			}
			ref, n = deferredStackNext(s.arena, ref, n)
		}
		if !found {
			t.Fatalf("parent deferred stack %v was prematurely removed by child coroutine native return", parentDeferredRef)
		}
		if !s.arena.IsLive(parentDeferredRef) {
			t.Fatalf("parent deferred stack %v was prematurely freed by child coroutine native return", parentDeferredRef)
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
	}}))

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
	if parentCoro == nil || parentCoro.deferredStacks != arena.NullRef {
		t.Fatalf("parent coroutine deferredStacks leaked after return: coro=%v", parentCoro)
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

	// Verify a single real GC shrink while nested natives borrow the stack chains the
	// exact retired old stack onto th.deferredStacks using 0 extra bytes for the list,
	// keeps it alive until outer returns, and drains it on both normal and error exits.
	var (
		preShrinkRef arena.ObjRef
		sawNested    bool
		savedInner   []Value
	)
	shrunkBytes := stackBytesForSlots(40 + stackSlack)
	_, shrunkSlot := arena.SizeClassFor(shrunkBytes)
	MustNoErr(t, s.registerStaticFunc(s.GlobalEnv(), &NativeFunc{Name: "nested_inner", Fn: func(s *State, args []Value) ([]Value, error) {
		MustNoErr(t, s.RestartGC())
		th := s.cur()
		if th.deferredStacks != arena.NullRef || th.stackLen < 1024 {
			t.Errorf("pre-shrink state invalid: deferred=%v stackLen=%d", th.deferredStacks, th.stackLen)
		}
		preShrinkRef = th.stackRef
		preLen := th.stackLen
		// Allow only the shrunk target stack slot (+0 bytes for deferred list metadata).
		s.SetMemoryLimit(s.MemoryUsage() + int64(shrunkSlot))
		s.CollectFull()
		s.SetMemoryLimit(0)
		if th.stackRef == preShrinkRef || th.stackLen >= preLen {
			t.Errorf("expected real GC shrink: ref %v->%v len %d->%d", preShrinkRef, th.stackRef, preLen, th.stackLen)
		}
		if th.deferredStacks != preShrinkRef || !s.arena.IsLive(preShrinkRef) {
			t.Errorf("expected exact retired stack %v on deferredStacks, got %v (live=%v)",
				preShrinkRef, th.deferredStacks, s.arena.IsLive(preShrinkRef))
		}
		// Return borrowed args aliasing preShrinkRef; s.Call must detach before handing to Go.
		return args, nil
	}}))
	MustNoErr(t, s.registerStaticFunc(s.GlobalEnv(), &NativeFunc{Name: "nested_outer", Fn: func(s *State, args []Value) ([]Value, error) {
		th := s.cur()
		res, err := s.Call(GetGlobalRaw(s, "nested_inner"), IntValue(11), IntValue(42))
		if err != nil {
			return nil, err
		}
		savedInner = res
		if th.deferredStacks == preShrinkRef && s.arena.IsLive(preShrinkRef) {
			sawNested = true
		}
		if len(args) > 0 && args[0].Int() == -1 {
			return nil, s.Error(IntValue(77))
		}
		return res, nil
	}}))
	// Pre-warm one shrunk-class slab page (keep 1 slot live so the page stays resident)
	// so Arena.allocPage is not charged against the tight limit.
	warmKeep, err := s.arena.Alloc(shrunkBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer s.arena.Free(warmKeep)
	warmFree, err := s.arena.Alloc(shrunkBytes)
	if err != nil {
		t.Fatal(err)
	}
	s.arena.Free(warmFree)
	for _, script := range []string{`local a, b = nested_outer(55); assert(a == 11 and b == 42)`, `local ok, e = pcall(nested_outer, -1); assert(not ok and e == 77)`} {
		// Keep automatic steps from shrinking the pre-grown stack before nested_inner runs.
		MustNoErr(t, s.StopGC())
		if err := s.mainThread().ensureStack(s, 1024); err != nil {
			t.Fatal(err)
		}
		preShrinkRef = arena.NullRef
		savedInner = nil
		cl2, err := s.LoadChunk([]byte(script), "=deferred_shrink")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(cl2); err != nil {
			t.Fatalf("%s failed: %v", script, err)
		}
		if preShrinkRef == arena.NullRef || s.arena.IsLive(preShrinkRef) || s.mainThread().deferredStacks != arena.NullRef || s.mainThread().nativeArgsDepth != 0 {
			t.Fatalf("%s leaked deferred stack: old=%v live=%v head=%v depth=%d",
				script, preShrinkRef, s.arena.IsLive(preShrinkRef), s.mainThread().deferredStacks, s.mainThread().nativeArgsDepth)
		}
		// Reuse freed Arena memory with a large table and verify Go-saved nested s.Call results stay intact.
		tbl, err := s.NewTable(1024, 0)
		if err != nil {
			t.Fatal(err)
		}
		for i := int64(1); i <= 1024; i++ {
			MustNoErr(t, tbl.RawSetInt(s, i, IntValue(9001)))
		}
		if len(savedInner) != 2 || savedInner[0] != IntValue(11) || savedInner[1] != IntValue(42) {
			t.Fatalf("%s corrupted Go-saved nested Call result: %v", script, savedInner)
		}
	}
	if !sawNested {
		t.Fatal("inner return did not preserve outer deferred stack")
	}
}

func TestOpenUpvalTwupsZeroAllocAndResurrection(t *testing.T) {
	s0, err := NewStateWithLibs(0, true, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	s1, err := NewStateWithLibs(0, true, 0, nil)
	if err != nil {
		s0.Close()
		t.Fatal(err)
	}
	states := [2]*State{s0, s1}
	for _, s := range states {
		t.Cleanup(s.Close)
		seed, err := s.allocClosedUpvalInTx(nil, NilValue())
		if err != nil {
			t.Fatal(err)
		}
		s.tempRoots.inline[0] = seed.self
		s.tempRoots.len = 1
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
	s := NewTestState()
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
	s := NewTestState()
	defer s.Close()

	fn, err := s.LoadChunk([]byte(`return 1`), "=tiny_coro")
	if err != nil {
		t.Fatal(err)
	}
	fnPin, err := s.Ref(fn)
	if err != nil {
		t.Fatal(err)
	}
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
	coPin, err := s.Ref(ThreadValue(co))
	if err != nil {
		t.Fatal(err)
	}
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
	s := NewTestState()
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
	if deadCo.stackLen > 8 || deadCo.framesRef != arena.NullRef || deadCo.yieldCount != 0 {
		t.Fatalf("completed coroutine retained aux buffers: stackLen=%d framesRef=%v yieldCount=%d",
			deadCo.stackLen, deadCo.framesRef, deadCo.yieldCount)
	}
	if deadCo.openUpval != arena.NullRef {
		t.Fatalf("completed coroutine retained openUpval=%v", deadCo.openUpval)
	}
	if deadCo.tbclist != tbcEmpty {
		t.Fatalf("completed coroutine retained tbclist=%d", deadCo.tbclist)
	}

	errCo := s.asThread(res[1])
	if errCo.yieldCount != 0 {
		t.Fatalf("errored coroutine retained yieldCount=%d", errCo.yieldCount)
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
	s := NewTestState()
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

func TestCheckStackGrowAndOverflow(t *testing.T) {
	s := NewTestState()
	defer s.Close()

	th := s.mainThread()
	before := th.stackLen
	if err := s.CheckStack(200, "grow"); err != nil {
		t.Fatalf("CheckStack(200): %v", err)
	}
	if th.stackLen <= before {
		t.Fatalf("expected CheckStack(200) to grow stackLen beyond %d, got %d", before, th.stackLen)
	}
	if err := s.CheckStack(int64(maxStackSlots-th.top+1), "too many arguments to script"); err == nil ||
		err.Error() != "stack overflow (too many arguments to script)" {
		t.Fatalf("unexpected overflow err: %v", err)
	}
}
