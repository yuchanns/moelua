package arena_test

import (
	"errors"
	"math"
	"math/rand/v2"
	"runtime"
	"slices"
	"testing"
	"time"
	"unsafe"
	"weak"

	"github.com/yuchanns/moelua/internal/arena"
)

type testCallbacks struct {
	MarkRoots         func(c *arena.Collector)
	MarkAtomicRoots   func(c *arena.Collector)
	AfterGrayAgain    func(c *arena.Collector)
	PreSweep          func(c *arena.Collector)
	AuxBytes          func(a *arena.Arena, ref arena.ObjRef) int64
	Traverse          func(c *arena.Collector, ref arena.ObjRef) int64
	TraverseEphemeron func(c *arena.Collector, ref arena.ObjRef, dir int) bool
	ClearByKeys       func(c *arena.Collector, ref arena.ObjRef)
	ClearByValues     func(c *arena.Collector, ref arena.ObjRef)
	IsThread          func(ref arena.ObjRef) bool
	IsOpenUpval       func(ref arena.ObjRef) bool
	MarkLeaf          func(c *arena.Collector, ref arena.ObjRef) bool
	FreeObject        func(a *arena.Arena, ref arena.ObjRef)
	RunFinalizer      func(c *arena.Collector, ref arena.ObjRef)
	CanRunFinalizer   func() bool
	CheckSizes        func(c *arena.Collector)
	CancelCheck       func() error
}

type testCallbacksClient struct {
	cb testCallbacks
}

func (cc *testCallbacksClient) MarkRoots(c *arena.Collector) {
	if cc.cb.MarkRoots != nil {
		cc.cb.MarkRoots(c)
	}
}

func (cc *testCallbacksClient) MarkAtomicRoots(c *arena.Collector) {
	if cc.cb.MarkAtomicRoots != nil {
		cc.cb.MarkAtomicRoots(c)
	} else if cc.cb.MarkRoots != nil {
		cc.cb.MarkRoots(c)
	}
}

func (cc *testCallbacksClient) AfterGrayAgain(c *arena.Collector) {
	if cc.cb.AfterGrayAgain != nil {
		cc.cb.AfterGrayAgain(c)
	}
}

func (cc *testCallbacksClient) PreSweep(c *arena.Collector) {
	if cc.cb.PreSweep != nil {
		cc.cb.PreSweep(c)
	}
}

func (cc *testCallbacksClient) AuxBytes(a *arena.Arena, ref arena.ObjRef) int64 {
	if cc.cb.AuxBytes != nil {
		return cc.cb.AuxBytes(a, ref)
	}
	return 0
}

func (cc *testCallbacksClient) Traverse(c *arena.Collector, ref arena.ObjRef) int64 {
	if cc.cb.Traverse != nil {
		return cc.cb.Traverse(c, ref)
	}
	return 1
}

func (cc *testCallbacksClient) TraverseEphemeron(c *arena.Collector, ref arena.ObjRef, dir int) bool {
	if cc.cb.TraverseEphemeron != nil {
		return cc.cb.TraverseEphemeron(c, ref, dir)
	}
	return false
}

func (cc *testCallbacksClient) ClearByKeys(c *arena.Collector, ref arena.ObjRef) {
	if cc.cb.ClearByKeys != nil {
		cc.cb.ClearByKeys(c, ref)
	}
}

func (cc *testCallbacksClient) ClearByValues(c *arena.Collector, ref arena.ObjRef) {
	if cc.cb.ClearByValues != nil {
		cc.cb.ClearByValues(c, ref)
	}
}

func (cc *testCallbacksClient) IsThread(ref arena.ObjRef) bool {
	return cc.cb.IsThread != nil && cc.cb.IsThread(ref)
}

func (cc *testCallbacksClient) IsOpenUpval(ref arena.ObjRef) bool {
	return cc.cb.IsOpenUpval != nil && cc.cb.IsOpenUpval(ref)
}

func (cc *testCallbacksClient) MarkLeaf(c *arena.Collector, ref arena.ObjRef) bool {
	return cc.cb.MarkLeaf != nil && cc.cb.MarkLeaf(c, ref)
}

func (cc *testCallbacksClient) FreeObject(a *arena.Arena, ref arena.ObjRef) {
	if cc.cb.FreeObject != nil {
		cc.cb.FreeObject(a, ref)
		return
	}
	a.Free(ref)
}

func (cc *testCallbacksClient) RunFinalizer(c *arena.Collector, ref arena.ObjRef) {
	if cc.cb.RunFinalizer != nil {
		cc.cb.RunFinalizer(c, ref)
	}
}

func (cc *testCallbacksClient) CanRunFinalizer() bool {
	return cc.cb.CanRunFinalizer == nil || cc.cb.CanRunFinalizer()
}

func (cc *testCallbacksClient) CheckSizes(c *arena.Collector) {
	if cc.cb.CheckSizes != nil {
		cc.cb.CheckSizes(c)
	}
}

func (cc *testCallbacksClient) CancelCheck() error {
	if cc.cb.CancelCheck != nil {
		return cc.cb.CancelCheck()
	}
	return nil
}

func newTestCollector(a *arena.Arena, cb testCallbacks) *arena.Collector {
	return arena.NewCollectorClient(a, &testCallbacksClient{cb: cb})
}

const (
	toyKindTable uint8 = 1
	toyKindStr   uint8 = 2
	toyKindUD    uint8 = 3
	toyKindTh    uint8 = 4
)

type toyEntry struct {
	key arena.ObjRef
	val arena.ObjRef
}

type toyTable struct {
	hdr     arena.GCHeader
	id      uint32
	weak    arena.WeakKind
	len     uint32
	entries [8]toyEntry
}

type toyString struct {
	hdr arena.GCHeader
	id  uint32
}

type toyUserdata struct {
	hdr    arena.GCHeader
	id     uint32
	goRef  arena.GoHandle
	meta   arena.ObjRef
	resRef arena.ObjRef // optional object kept alive via finalizer resurrection
}

type toyThread struct {
	hdr  arena.GCHeader
	id   uint32
	slot arena.ObjRef
}

type toyVM struct {
	a       *arena.Arena
	goRefs  *arena.GoRefs
	gc      *arena.Collector
	roots   []arena.ObjRef
	nextID  uint32
	finLog  []uint32
	onFin   func(id uint32, ref arena.ObjRef)
	freed   map[uint32]bool
}

func newToyVM() *toyVM {
	vm := &toyVM{
		a:      arena.New(),
		goRefs: arena.NewGoRefs(),
		freed:  make(map[uint32]bool),
	}
	traverseEph := func(c *arena.Collector, ref arena.ObjRef, dir int) bool {
		tbl := arena.As[toyTable](vm.a, ref)
		marked := false
		hasWW := false
		hasClears := false
		for step := range int(tbl.len) {
			i := step
			if dir != 0 {
				i = int(tbl.len) - 1 - step
			}
			k, v := tbl.entries[i].key, tbl.entries[i].val
			if k == arena.NullRef || v == arena.NullRef {
				continue
			}
			if vm.isCleared(k) {
				hasClears = true
				if vm.a.Header(v).IsWhite() {
					hasWW = true
				}
			} else if vm.a.Header(v).IsWhite() {
				c.MarkObject(v)
				marked = true
			}
		}
		c.MarkEphemeron(ref, hasWW, hasClears)
		return marked
	}

	vm.gc = newTestCollector(vm.a, testCallbacks{
		MarkRoots: func(c *arena.Collector) {
			for _, r := range vm.roots {
				c.MarkObject(r)
			}
		},
		MarkAtomicRoots: func(c *arena.Collector) {
			for _, r := range vm.roots {
				c.MarkObject(r)
			}
		},
		IsThread: func(ref arena.ObjRef) bool {
			return vm.a.Header(ref).Kind == toyKindTh
		},
		MarkLeaf: func(c *arena.Collector, ref arena.ObjRef) bool {
			return vm.a.Header(ref).Kind == toyKindStr
		},
		Traverse: func(c *arena.Collector, ref arena.ObjRef) int64 {
			switch vm.a.Header(ref).Kind {
			case toyKindTable:
				tbl := arena.As[toyTable](vm.a, ref)
				switch tbl.weak {
				case arena.WeakNone:
					for i := range tbl.len {
						c.MarkObject(tbl.entries[i].key)
						c.MarkObject(tbl.entries[i].val)
					}
				case arena.WeakKeys:
					traverseEph(c, ref, 0)
				case arena.WeakValues:
					hasClears := false
					for i := range tbl.len {
						k, v := tbl.entries[i].key, tbl.entries[i].val
						if k == arena.NullRef || v == arena.NullRef {
							continue
						}
						c.MarkObject(k)
						if !hasClears && vm.isCleared(v) {
							hasClears = true
						}
					}
					c.MarkWeakValues(ref, hasClears)
				case arena.WeakAll:
					c.MarkAllWeak(ref)
				}
				return int64(tbl.len) + 1
			case toyKindUD:
				u := arena.As[toyUserdata](vm.a, ref)
				c.MarkObject(u.meta)
				c.MarkObject(u.resRef)
				return 2
			case toyKindTh:
				th := arena.As[toyThread](vm.a, ref)
				if vm.a.Header(ref).IsOld() || c.State() == arena.GCSPropagate {
					c.MarkGrayAgain(ref)
				}
				c.MarkObject(th.slot)
				return 2
			default:
				return 1
			}
		},
		TraverseEphemeron: traverseEph,
		ClearByKeys: func(c *arena.Collector, ref arena.ObjRef) {
			tbl := arena.As[toyTable](vm.a, ref)
			for i := range tbl.len {
				if vm.isCleared(tbl.entries[i].key) {
					tbl.entries[i] = toyEntry{}
				}
			}
		},
		ClearByValues: func(c *arena.Collector, ref arena.ObjRef) {
			tbl := arena.As[toyTable](vm.a, ref)
			for i := range tbl.len {
				if vm.isCleared(tbl.entries[i].val) {
					tbl.entries[i] = toyEntry{}
				}
			}
		},
		FreeObject: func(a *arena.Arena, ref arena.ObjRef) {
			hdr := a.Header(ref)
			switch hdr.Kind {
			case toyKindTable:
				vm.freed[arena.As[toyTable](a, ref).id] = true
			case toyKindStr:
				vm.freed[arena.As[toyString](a, ref).id] = true
			case toyKindUD:
				u := arena.As[toyUserdata](a, ref)
				vm.freed[u.id] = true
				if !u.goRef.IsNull() {
					vm.goRefs.Free(u.goRef)
				}
			case toyKindTh:
				vm.freed[arena.As[toyThread](a, ref).id] = true
			}
			a.Free(ref)
		},
		RunFinalizer: func(c *arena.Collector, ref arena.ObjRef) {
			var id uint32
			switch vm.a.Header(ref).Kind {
			case toyKindTable:
				id = arena.As[toyTable](vm.a, ref).id
			case toyKindUD:
				id = arena.As[toyUserdata](vm.a, ref).id
			}
			vm.finLog = append(vm.finLog, id)
			if vm.onFin != nil {
				vm.onFin(id, ref)
			}
		},
	})
	return vm
}

func (vm *toyVM) isCleared(ref arena.ObjRef) bool {
	if ref == arena.NullRef {
		return false
	}
	hdr := vm.a.Header(ref)
	if hdr.Kind == toyKindStr {
		vm.gc.MarkObject(ref) // Lua 5.5: strings are values, never weak!
		return false
	}
	return hdr.IsWhite()
}

func (vm *toyVM) newTable(wk arena.WeakKind) (arena.ObjRef, uint32) {
	ref, err := vm.gc.Alloc(int(unsafe.Sizeof(toyTable{})), toyKindTable)
	if err != nil {
		panic(err)
	}
	vm.nextID++
	t := arena.As[toyTable](vm.a, ref)
	t.id = vm.nextID
	t.weak = wk
	return ref, vm.nextID
}

func (vm *toyVM) newStr() (arena.ObjRef, uint32) {
	ref, err := vm.gc.Alloc(int(unsafe.Sizeof(toyString{})), toyKindStr)
	if err != nil {
		panic(err)
	}
	vm.nextID++
	arena.As[toyString](vm.a, ref).id = vm.nextID
	return ref, vm.nextID
}

func (vm *toyVM) newUD(goVal any) (arena.ObjRef, uint32) {
	ref, err := vm.gc.Alloc(int(unsafe.Sizeof(toyUserdata{})), toyKindUD)
	if err != nil {
		panic(err)
	}
	vm.nextID++
	u := arena.As[toyUserdata](vm.a, ref)
	u.id = vm.nextID
	if goVal != nil {
		u.goRef = vm.goRefs.Alloc(goVal)
	}
	return ref, vm.nextID
}

func (vm *toyVM) newThread() (arena.ObjRef, uint32) {
	ref, err := vm.gc.Alloc(int(unsafe.Sizeof(toyThread{})), toyKindTh)
	if err != nil {
		panic(err)
	}
	vm.nextID++
	arena.As[toyThread](vm.a, ref).id = vm.nextID
	return ref, vm.nextID
}

func (vm *toyVM) setEntry(tblRef arena.ObjRef, k, v arena.ObjRef) {
	tbl := arena.As[toyTable](vm.a, tblRef)
	for i := range tbl.len {
		if tbl.entries[i].key == k {
			tbl.entries[i].val = v
			if v != arena.NullRef {
				vm.gc.BarrierBack(tblRef)
			}
			return
		}
	}
	idx := tbl.len
	tbl.entries[idx] = toyEntry{key: k, val: v}
	tbl.len++
	if k != arena.NullRef || v != arena.NullRef {
		vm.gc.BarrierBack(tblRef)
	}
}

func (vm *toyVM) lookup(tblRef, k arena.ObjRef) arena.ObjRef {
	tbl := arena.As[toyTable](vm.a, tblRef)
	for i := range tbl.len {
		if tbl.entries[i].key == k {
			return tbl.entries[i].val
		}
	}
	return arena.NullRef
}

func TestGCWeakTablesEphemeronsLIFOFinalizersAndResurrection(t *testing.T) {
	for _, mode := range []arena.GCMode{arena.ModeIncremental, arena.ModeGenMinor} {
		name := "incremental"
		if mode == arena.ModeGenMinor {
			name = "generational"
		}
		t.Run(name, func(t *testing.T) {
			vm := newToyVM()
			defer vm.a.Close()
			if mode == arena.ModeGenMinor {
				vm.gc.SetMode(arena.ModeGenMinor)
			}

			// Root tables: ephemeron (weak-k), weak-v, all-weak.
			eph, _ := vm.newTable(arena.WeakKeys)
			wv, _ := vm.newTable(arena.WeakValues)
			wkv, _ := vm.newTable(arena.WeakAll)
			vm.roots = append(vm.roots, eph, wv, wkv)

			// 1. Ephemeron chain: rootKey -> mid -> leaf (must ALL survive),
			//    deadKey -> deadVal referencing deadKey (ephemeron cycle -> must be collected!).
			rootKey, rootKeyID := vm.newTable(arena.WeakNone)
			vm.roots = append(vm.roots, rootKey)
			mid, midID := vm.newTable(arena.WeakNone)
			leaf, leafID := vm.newTable(arena.WeakNone)
			vm.setEntry(eph, rootKey, mid)
			vm.setEntry(eph, mid, leaf)

			deadKey, deadKeyID := vm.newTable(arena.WeakNone)
			deadVal, deadValID := vm.newTable(arena.WeakNone)
			vm.setEntry(deadVal, deadKey, deadKey)
			vm.setEntry(eph, deadKey, deadVal)

			// 2. Weak-v entry vs string value (strings are never cleared!).
			strK, _ := vm.newStr()
			strV, strVID := vm.newStr()
			vm.setEntry(wv, strK, strV)

			// 3. Object with __gc in BOTH weak-v (value) and ephemeron (key):
			//    Lua 5.5 rule: weak-v MUST be cleared BEFORE __gc runs,
			//    while weak-k MUST still contain the object DURING __gc!
			type goRes struct {
				tag int
				pad [64]byte // >16B so Go's tiny allocator never batches it with unrelated live objects
			}
			gObj := &goRes{tag: 77}
			wpGo := weak.Make(gObj)
			ud1, id1 := vm.newUD(gObj)
			gObj = nil
			ud2, id2 := vm.newUD(nil)
			vm.gc.RegisterFinalizer(ud1)
			vm.gc.RegisterFinalizer(ud2)

			markerK, _ := vm.newStr()
			vm.roots = append(vm.roots, markerK)
			vm.setEntry(wv, markerK, ud1)
			vm.setEntry(eph, ud1, markerK)

			var sawWVDuringFin, sawEphDuringFin arena.ObjRef
			vm.onFin = func(id uint32, ref arena.ObjRef) {
				if id == id1 {
					sawWVDuringFin = vm.lookup(wv, markerK)
					sawEphDuringFin = vm.lookup(eph, ref)
				}
			}

			// First full cycle: runs __gc in strict LIFO order [id2, id1], clears wv BEFORE __gc,
			// keeps eph key alive DURING __gc!
			vm.gc.Full(false)

			if !slices.Equal(vm.finLog, []uint32{id2, id1}) {
				t.Fatalf("finalizer LIFO order = %v, want [%d %d]", vm.finLog, id2, id1)
			}
			if sawWVDuringFin != arena.NullRef {
				t.Fatalf("weak-v entry must be cleared BEFORE __gc, got %v", sawWVDuringFin)
			}
			if sawEphDuringFin != markerK {
				t.Fatalf("weak-k entry must remain visible DURING __gc, got %v", sawEphDuringFin)
			}
			if vm.freed[rootKeyID] || vm.freed[midID] || vm.freed[leafID] || vm.freed[strVID] {
				t.Fatalf("live ephemeron chain or string was prematurely freed")
			}
			if !vm.freed[deadKeyID] || !vm.freed[deadValID] {
				t.Fatalf("unreachable ephemeron cycle was not collected: deadKey=%v deadVal=%v",
					vm.freed[deadKeyID], vm.freed[deadValID])
			}
			// ud1 was resurrected for __gc in cycle 1, so it is freed on cycle 2 (along with GoRef!).
			if vm.freed[id1] {
				t.Fatalf("ud1 freed in same cycle it was finalized")
			}

			// Second full cycle: ud1 & ud2 now have FINALIZEDBIT cleared and are unreachable -> freed + GoRef released!
			vm.gc.Full(false)
			if !vm.freed[id1] || !vm.freed[id2] {
				t.Fatalf("finalized userdata not collected on second cycle: id1=%v id2=%v", vm.freed[id1], vm.freed[id2])
			}
			if vm.lookup(eph, ud1) != arena.NullRef {
				t.Fatalf("weak-k entry for collected ud1 was not cleared on cycle 2")
			}
			if vm.goRefs.LiveCount() != 0 {
				t.Fatalf("GoRefs.LiveCount = %d, want 0 after ud1 swept", vm.goRefs.LiveCount())
			}
			reclaimed := false
			for range 20 {
				runtime.GC()
				if wpGo.Value() == nil {
					reclaimed = true
					break
				}
				time.Sleep(time.Millisecond)
			}
			if !reclaimed {
				t.Fatalf("Go payload not reclaimed by Go GC after Arena GC swept owning userdata")
			}
		})
	}
}

func TestGCGenerationalMinorVsMajorAndOldToYoungBarrier(t *testing.T) {
	vm := newToyVM()
	defer vm.a.Close()

	// Create a long-lived old root table + thread and enter generational mode.
	oldTbl, oldID := vm.newTable(arena.WeakNone)
	th, thID := vm.newThread()
	vm.roots = append(vm.roots, oldTbl, th)
	vm.gc.SetParam(arena.ParamMinorMajor, 0, true) // keep in pure minor mode while verifying age transitions
	vm.gc.SetMode(arena.ModeGenMinor)

	if vm.gc.Mode() != arena.ModeGenMinor {
		t.Fatalf("expected ModeGenMinor, got %v", vm.gc.Mode())
	}
	if vm.a.Header(oldTbl).Age() != arena.AgeOld {
		t.Fatalf("expected oldTbl to be AgeOld after entering gen mode, got %d", vm.a.Header(oldTbl).Age())
	}

	// Mutate oldTbl to point to a brand-new young table (triggers BarrierBack -> AgeTouched1).
	youngKeep, youngKeepID := vm.newTable(arena.WeakNone)
	keyStr, _ := vm.newStr()
	vm.setEntry(oldTbl, keyStr, youngKeep)
	if vm.a.Header(oldTbl).Age() != arena.AgeTouched1 {
		t.Fatalf("expected oldTbl AgeTouched1 after BarrierBack, got %d", vm.a.Header(oldTbl).Age())
	}

	// Also point thread slot to another young object (threads stay gray on grayAgain).
	thYoung, thYoungID := vm.newTable(arena.WeakNone)
	arena.As[toyThread](vm.a, th).slot = thYoung

	// Allocate 100 short-lived garbage tables in the nursery.
	deadIDs := make([]uint32, 100)
	for i := range deadIDs {
		_, deadIDs[i] = vm.newTable(arena.WeakNone)
	}

	// Run one minor collection via StepBytes.
	vm.gc.StepBytes(0)
	if vm.gc.MinorCycles() < 1 {
		t.Fatalf("expected minor cycle to run")
	}

	// All 100 nursery garbage objects must be swept; oldTbl, th, youngKeep, thYoung MUST survive!
	for _, id := range deadIDs {
		if !vm.freed[id] {
			t.Fatalf("nursery garbage id=%d survived minor collection", id)
		}
	}
	if vm.freed[oldID] || vm.freed[thID] || vm.freed[youngKeepID] || vm.freed[thYoungID] {
		t.Fatalf("live old/young objects prematurely freed during minor GC")
	}
	if vm.a.Header(oldTbl).Age() != arena.AgeTouched2 {
		t.Fatalf("expected oldTbl to advance AgeTouched1 -> AgeTouched2, got %d", vm.a.Header(oldTbl).Age())
	}
	if vm.a.Header(youngKeep).Age() != arena.AgeSurvival {
		t.Fatalf("expected youngKeep to advance AgeNew -> AgeSurvival, got %d", vm.a.Header(youngKeep).Age())
	}

	// Second minor collection: youngKeep promotes Survival -> Old1, oldTbl advances Touched2 -> Old.
	vm.gc.StepBytes(0)
	if vm.a.Header(youngKeep).Age() != arena.AgeOld1 {
		t.Fatalf("expected youngKeep AgeOld1 after 2nd minor GC, got %d", vm.a.Header(youngKeep).Age())
	}
	if vm.a.Header(oldTbl).Age() != arena.AgeOld {
		t.Fatalf("expected oldTbl AgeOld after 2nd minor GC, got %d", vm.a.Header(oldTbl).Age())
	}

	// Third minor collection: markOld promotes youngKeep Old1 -> Old!
	vm.gc.StepBytes(0)
	if vm.a.Header(youngKeep).Age() != arena.AgeOld {
		t.Fatalf("expected youngKeep AgeOld after 3rd minor GC, got %d", vm.a.Header(youngKeep).Age())
	}
}

func TestGCGenerationalMinorToMajorAndBackToMinor(t *testing.T) {
	vm := newToyVM()
	defer vm.a.Close()

	// Seed a baseline old root and enter generational minor mode with default parameters.
	root, _ := vm.newTable(arena.WeakNone)
	vm.roots = append(vm.roots, root)
	vm.gc.SetMode(arena.ModeGenMinor)
	if vm.gc.Mode() != arena.ModeGenMinor {
		t.Fatalf("expected ModeGenMinor, got %v", vm.gc.Mode())
	}

	// Promote enough surviving objects to exceed minormajor (70%) of baseline old bytes.
	promoted := make([]arena.ObjRef, 0, 16)
	for range 16 {
		obj, _ := vm.newTable(arena.WeakNone)
		promoted = append(promoted, obj)
		vm.roots = append(vm.roots, obj)
	}
	vm.gc.StepBytes(0) // AgeNew -> AgeSurvival
	vm.gc.StepBytes(0) // AgeSurvival -> AgeOld1 -> exceeds minormajor -> shifts to ModeGenMajor!
	if vm.gc.Mode() != arena.ModeGenMajor {
		t.Fatalf("expected automatic shift ModeGenMinor -> ModeGenMajor, got %v", vm.gc.Mode())
	}

	// Drop the promoted objects so major collection reclaims > majorminor% of added bytes
	// and automatically shifts back to ModeGenMinor!
	vm.roots = vm.roots[:1]
	_ = promoted
	returnedToMinor := false
	for range 200 {
		vm.gc.StepBytes(512)
		if vm.gc.Mode() == arena.ModeGenMinor {
			returnedToMinor = true
			break
		}
	}
	if !returnedToMinor {
		t.Fatalf("expected automatic return ModeGenMajor -> ModeGenMinor after reclaiming old garbage, stuck in %v (state=%v)",
			vm.gc.Mode(), vm.gc.State())
	}
	if vm.a.LiveObjects() != 1 {
		t.Fatalf("expected only root live after major->minor return, got %d", vm.a.LiveObjects())
	}
}

func TestGCGenerationalEmptyBaselineTriggersMajorAndReclaimsOld(t *testing.T) {
	vm := newToyVM()
	defer vm.a.Close()

	// Enter generational mode while the arena is completely empty (gcMajorMinor == 0).
	vm.gc.SetMode(arena.ModeGenMinor)
	if vm.gc.Mode() != arena.ModeGenMinor {
		t.Fatalf("expected ModeGenMinor, got %v", vm.gc.Mode())
	}
	if vm.gc.NeedsStep() {
		t.Fatalf("expected non-zero minor debt threshold on empty arena")
	}

	// Allocate and promote a rooted table through minor collections; with default
	// non-zero ParamMinorMajor, promotion must trigger ModeGenMajor rather than getting stuck.
	tbl, tblID := vm.newTable(arena.WeakNone)
	vm.roots = append(vm.roots, tbl)
	vm.gc.StepBytes(0) // AgeNew -> AgeSurvival
	vm.gc.StepBytes(0) // AgeSurvival -> AgeOld1 -> shifts to ModeGenMajor
	if vm.gc.Mode() != arena.ModeGenMajor {
		t.Fatalf("expected ModeGenMajor after promotion from empty baseline, got %v", vm.gc.Mode())
	}

	// Drop the root and step until major collection reclaims the old table.
	vm.roots = nil
	for range 200 {
		vm.gc.StepBytes(512)
		if vm.freed[tblID] {
			break
		}
	}
	if !vm.freed[tblID] || vm.a.LiveObjects() != 0 {
		t.Fatalf("old object allocated after empty gen baseline was not reclaimed: freed=%v live=%d",
			vm.freed[tblID], vm.a.LiveObjects())
	}
}

func TestGCFinalizerReentryGuardsNormalFullAndSetMode(t *testing.T) {
	vm := newToyVM()
	defer vm.a.Close()

	u1, id1 := vm.newUD(nil)
	u2, id2 := vm.newUD(nil)
	vm.gc.RegisterFinalizer(u1)
	vm.gc.RegisterFinalizer(u2)

	reentered := false
	vm.onFin = func(id uint32, ref arena.ObjRef) {
		if id == id2 {
			// Attempting Full(false) or SetMode inside __gc must be ignored (Lua 5.5 GCSTPGC).
			vm.gc.Full(false)
			vm.gc.SetMode(arena.ModeGenMinor)
			if vm.freed[id] {
				reentered = true
			}
		}
	}

	vm.gc.Full(false)
	if reentered {
		t.Fatalf("Full(false) inside RunFinalizer prematurely swept the executing object")
	}
	if vm.gc.Mode() != arena.ModeIncremental {
		t.Fatalf("SetMode inside RunFinalizer unexpectedly changed mode to %v", vm.gc.Mode())
	}
	if !slices.Equal(vm.finLog, []uint32{id2, id1}) {
		t.Fatalf("finalizer order corrupted by reentrant Full(false): got %v, want [%d %d]", vm.finLog, id2, id1)
	}
}

func TestGCEmergencySuppressesFinalizersAndFreeAllRunsLIFO(t *testing.T) {
	vm := newToyVM()
	defer vm.a.Close()

	u1, id1 := vm.newUD(nil)
	u2, id2 := vm.newUD(nil)
	vm.gc.RegisterFinalizer(u1)
	vm.gc.RegisterFinalizer(u2)

	// Emergency GC must NOT invoke __gc finalizers.
	vm.gc.Full(true)
	if len(vm.finLog) != 0 {
		t.Fatalf("emergency GC ran finalizers: %v", vm.finLog)
	}

	// FreeAll (State.Close) must run remaining finalizers in strict LIFO order and release all arena memory.
	vm.gc.FreeAll()
	if !slices.Equal(vm.finLog, []uint32{id2, id1}) {
		t.Fatalf("FreeAll finalizers = %v, want [%d %d]", vm.finLog, id2, id1)
	}
	if vm.a.LiveObjects() != 0 || vm.a.AllocBytes() != 0 {
		t.Fatalf("FreeAll leaked arena objects: live=%d bytes=%d", vm.a.LiveObjects(), vm.a.AllocBytes())
	}
}

// TestGCRandomizedIncrementalAndGenerationalSoundness mutates a random object graph while
// interleaving incremental steps, mode switches, forward/backward write barriers, and full
// collections, verifying ZERO premature frees (dangling refs) and ZERO unreachable leaks.
func TestGCRandomizedIncrementalAndGenerationalSoundness(t *testing.T) {
	vm := newToyVM()
	defer vm.a.Close()

	rng := rand.New(rand.NewPCG(2026, 551))
	const rootSlots = 16
	vm.roots = make([]arena.ObjRef, rootSlots)

	for step := range 5000 {
		op := rng.IntN(100)
		switch {
		case op < 35:
			// Allocate a table and link it into a random root slot or existing root table.
			ref, _ := vm.newTable(arena.WeakNone)
			slot := rng.IntN(rootSlots)
			if vm.roots[slot] == arena.NullRef || rng.IntN(3) == 0 {
				vm.roots[slot] = ref
			} else {
				parent := vm.roots[slot]
				if vm.a.Header(parent).Kind == toyKindTable {
					pt := arena.As[toyTable](vm.a, parent)
					if pt.len < 8 {
						k, _ := vm.newStr()
						vm.setEntry(parent, k, ref)
					} else {
						idx := rng.IntN(int(pt.len))
						pt.entries[idx].val = ref
						vm.gc.BarrierBack(parent)
					}
				}
			}
		case op < 55:
			// Allocate a userdata pointing to a random existing root via forward Barrier.
			ref, _ := vm.newUD(step)
			if target := vm.roots[rng.IntN(rootSlots)]; target != arena.NullRef {
				u := arena.As[toyUserdata](vm.a, ref)
				u.meta = target
				vm.gc.Barrier(ref, target)
			}
			vm.roots[rng.IntN(rootSlots)] = ref
		case op < 70:
			// Allocate unreachable garbage.
			_, _ = vm.newTable(arena.WeakNone)
			_, _ = vm.newStr()
		case op < 80:
			// Drop a root slot.
			vm.roots[rng.IntN(rootSlots)] = arena.NullRef
		case op < 95:
			// Advance incremental or minor GC step.
			vm.gc.StepBytes(128)
		case op < 98:
			// Switch GC mode mid-flight.
			if vm.gc.Mode() == arena.ModeIncremental {
				vm.gc.SetMode(arena.ModeGenMinor)
			} else {
				vm.gc.SetMode(arena.ModeIncremental)
			}
		default:
			vm.gc.Full(false)
		}

		// Verify every reachable object from roots is still live in Arena (ZERO premature collection!).
		for _, r := range vm.roots {
			if r == arena.NullRef {
				continue
			}
			if !vm.a.IsLive(r) {
				t.Fatalf("step %d: root ref %v was prematurely freed!", step, r)
			}
			if vm.a.Header(r).Kind == toyKindTable {
				tbl := arena.As[toyTable](vm.a, r)
				for i := range tbl.len {
					if tbl.entries[i].key != arena.NullRef && !vm.a.IsLive(tbl.entries[i].key) {
						t.Fatalf("step %d: table key %v was prematurely freed!", step, tbl.entries[i].key)
					}
					if tbl.entries[i].val != arena.NullRef && !vm.a.IsLive(tbl.entries[i].val) {
						t.Fatalf("step %d: table val %v was prematurely freed!", step, tbl.entries[i].val)
					}
				}
			} else if vm.a.Header(r).Kind == toyKindUD {
				u := arena.As[toyUserdata](vm.a, r)
				if u.meta != arena.NullRef && !vm.a.IsLive(u.meta) {
					t.Fatalf("step %d: userdata meta %v was prematurely freed!", step, u.meta)
				}
			}
		}
	}

	// Clear all roots and run full GC -> ZERO live objects or GoRefs must remain!
	clear(vm.roots)
	vm.gc.Full(false)
	vm.gc.Full(false)
	if vm.a.LiveObjects() != 0 || vm.a.AllocBytes() != 0 || vm.goRefs.LiveCount() != 0 {
		t.Fatalf("post-clear leak: live=%d bytes=%d goRefs=%d",
			vm.a.LiveObjects(), vm.a.AllocBytes(), vm.goRefs.LiveCount())
	}
}

func TestGCAtomicHooksAndAuxBytesAccounting(t *testing.T) {
	a := arena.New()
	defer a.Close()

	type auxObj struct {
		hdr    arena.GCHeader
		bufRef arena.ObjRef
		auxSz  int64
	}

	var (
		rootObj     arena.ObjRef
		remarkedObj arena.ObjRef
		deadObj     arena.ObjRef
		finObj      arena.ObjRef
		order       []string
		preSweepSaw struct {
			rootWhite     bool
			remarkedWhite bool
			finWhite      bool
			deadWhite     bool
			deadStillLive bool
		}
	)

	var c *arena.Collector
	c = newTestCollector(a, testCallbacks{
		MarkRoots: func(c *arena.Collector) {
			c.MarkObject(rootObj)
		},
		AfterGrayAgain: func(c *arena.Collector) {
			order = append(order, "afterGrayAgain")
			c.MarkObject(remarkedObj)
		},
		PreSweep: func(c *arena.Collector) {
			order = append(order, "preSweep")
			preSweepSaw.rootWhite = c.IsWhite(rootObj)
			preSweepSaw.remarkedWhite = c.IsWhite(remarkedObj)
			preSweepSaw.finWhite = c.IsWhite(finObj)
			preSweepSaw.deadWhite = c.IsWhite(deadObj)
			preSweepSaw.deadStillLive = a.IsLive(deadObj)
		},
		AuxBytes: func(a *arena.Arena, ref arena.ObjRef) int64 {
			return arena.As[auxObj](a, ref).auxSz
		},
		FreeObject: func(a *arena.Arena, ref arena.ObjRef) {
			obj := arena.As[auxObj](a, ref)
			if obj.bufRef != arena.NullRef {
				a.Free(obj.bufRef)
			}
			a.Free(ref)
			order = append(order, "free")
		},
		RunFinalizer: func(c *arena.Collector, ref arena.ObjRef) {
			order = append(order, "finalizer")
		},
	})

	allocAux := func(bufBytes int) arena.ObjRef {
		ref, err := c.Alloc(int(unsafe.Sizeof(auxObj{})), 1)
		if err != nil {
			t.Fatal(err)
		}
		if bufBytes > 0 {
			bufRef, err := a.AllocZeroed(bufBytes)
			if err != nil {
				t.Fatal(err)
			}
			obj := arena.As[auxObj](a, ref)
			obj.bufRef = bufRef
			obj.auxSz = int64(a.SlotSize(bufRef))
		}
		return ref
	}

	rootObj = allocAux(4096)
	remarkedObj = allocAux(1024)
	finObj = allocAux(0)
	c.RegisterFinalizer(finObj)
	deadObj = allocAux(2048)

	c.Full(false)

	if preSweepSaw.rootWhite || preSweepSaw.remarkedWhite || preSweepSaw.finWhite {
		t.Fatalf("PreSweep saw surviving/resurrected object as white: %+v", preSweepSaw)
	}
	if !preSweepSaw.deadWhite || !preSweepSaw.deadStillLive {
		t.Fatalf("PreSweep expected dead object white & still live before sweep: %+v", preSweepSaw)
	}
	// Verify order: afterGrayAgain -> preSweep -> free -> finalizer.
	wantOrder := []string{"afterGrayAgain", "preSweep", "free", "finalizer"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("hook order = %v, want %v", order, wantOrder)
	}
	// Verify MarkedBytes included both GC headers and auxiliary buffer sizes (4096 + 1024).
	wantMinMarked := int64(a.SlotSize(rootObj)+a.SlotSize(remarkedObj)) + 4096 + 1024
	if c.MarkedBytes() < wantMinMarked {
		t.Fatalf("MarkedBytes = %d, want >= %d (including AuxBytes)", c.MarkedBytes(), wantMinMarked)
	}
	if a.IsLive(deadObj) {
		t.Fatalf("deadObj was not freed after PreSweep")
	}

	// Verify generational minor cycle also invokes PreSweep with dead young objects white and old objects non-white.
	c.SetMode(arena.ModeGenMinor)
	order = order[:0]
	deadObj = allocAux(512)
	finObj = arena.NullRef
	if finished := c.StepBytes(0); finished {
		t.Fatalf("generational minor StepBytes(0) should return false (state stays GCSPropagate, matching Lua 5.5.1)")
	}
	if !preSweepSaw.deadWhite || !preSweepSaw.deadStillLive || preSweepSaw.rootWhite {
		t.Fatalf("generational PreSweep invariant violated: %+v", preSweepSaw)
	}
	if a.IsLive(deadObj) {
		t.Fatalf("generational deadObj was not freed")
	}
	c.FreeAll()
}

func TestGCSnapshotRestoreCloneIsolation(t *testing.T) {
	tmpl := newToyVM()
	defer tmpl.a.Close()

	rootTbl, rootID := tmpl.newTable(arena.WeakNone)
	childStr, childID := tmpl.newStr()
	tmpl.setEntry(rootTbl, childStr, childStr)
	finObj, finID := tmpl.newUD(nil)
	tmpl.gc.RegisterFinalizer(finObj)
	tmpl.roots = append(tmpl.roots, rootTbl, finObj)

	fixedRef, fixedID := tmpl.newStr()
	tmpl.gc.Fix(fixedRef)

	// Bring template to quiescent GCSPause state before snapshotting.
	tmpl.gc.Full(false)
	snap := tmpl.gc.Snapshot()

	newClonedVM := func() *toyVM {
		clonedArena := tmpl.a.CloneSnapshot()
		cvm := &toyVM{
			a:      clonedArena,
			goRefs: arena.NewGoRefs(),
			roots:  []arena.ObjRef{rootTbl, finObj},
			nextID: tmpl.nextID,
			freed:  make(map[uint32]bool),
		}
		cvm.gc = newTestCollector(clonedArena, testCallbacks{
			MarkRoots: func(c *arena.Collector) {
				for _, r := range cvm.roots {
					c.MarkObject(r)
				}
			},
			MarkLeaf: func(c *arena.Collector, ref arena.ObjRef) bool {
				return cvm.a.Header(ref).Kind == toyKindStr
			},
			Traverse: func(c *arena.Collector, ref arena.ObjRef) int64 {
				switch cvm.a.Header(ref).Kind {
				case toyKindTable:
					tbl := arena.As[toyTable](cvm.a, ref)
					for i := range tbl.len {
						c.MarkObject(tbl.entries[i].key)
						c.MarkObject(tbl.entries[i].val)
					}
					return int64(tbl.len) + 1
				case toyKindUD:
					u := arena.As[toyUserdata](cvm.a, ref)
					c.MarkObject(u.meta)
					c.MarkObject(u.resRef)
					return 2
				default:
					return 1
				}
			},
			FreeObject: func(a *arena.Arena, ref arena.ObjRef) {
				switch a.Header(ref).Kind {
				case toyKindTable:
					cvm.freed[arena.As[toyTable](a, ref).id] = true
				case toyKindStr:
					cvm.freed[arena.As[toyString](a, ref).id] = true
				case toyKindUD:
					cvm.freed[arena.As[toyUserdata](a, ref).id] = true
				}
				a.Free(ref)
			},
			RunFinalizer: func(c *arena.Collector, ref arena.ObjRef) {
				if cvm.a.Header(ref).Kind == toyKindUD {
					cvm.finLog = append(cvm.finLog, arena.As[toyUserdata](cvm.a, ref).id)
				}
			},
		})
		cvm.gc.RestoreSnapshot(snap)
		return cvm
	}

	c1 := newClonedVM()
	defer c1.a.Close()
	c2 := newClonedVM()
	defer c2.a.Close()

	// Drop finObj in clone 1 only; verify clone 1 finalizes & frees it while clone 2 and template keep it alive.
	c1.roots = []arena.ObjRef{rootTbl}
	c1.gc.Full(false)
	if !slices.Equal(c1.finLog, []uint32{finID}) {
		t.Fatalf("clone 1 finLog = %v, want [%d]", c1.finLog, finID)
	}
	c1.gc.Full(false)
	if !c1.freed[finID] || c1.freed[rootID] || c1.freed[childID] || c1.freed[fixedID] {
		t.Fatalf("clone 1 unexpected freed state: fin=%v root=%v child=%v fixed=%v",
			c1.freed[finID], c1.freed[rootID], c1.freed[childID], c1.freed[fixedID])
	}

	// Clone 2 still has finObj rooted and unaffected.
	c2.gc.Full(false)
	if len(c2.finLog) != 0 || c2.freed[finID] || !c2.a.IsLive(finObj) || !tmpl.a.IsLive(finObj) {
		t.Fatalf("clone 2 or template affected by clone 1 collection")
	}

	// FreeAll on clone 1 releases fixed objects and leaves zero live objects.
	c1.gc.FreeAll()
	if !c1.freed[fixedID] || c1.a.LiveObjects() != 0 || c1.a.AllocBytes() != 0 {
		t.Fatalf("clone 1 FreeAll leak: fixedFreed=%v live=%d bytes=%d",
			c1.freed[fixedID], c1.a.LiveObjects(), c1.a.AllocBytes())
	}
	c2.gc.FreeAll()
	if !slices.Equal(c2.finLog, []uint32{finID}) || c2.a.LiveObjects() != 0 {
		t.Fatalf("clone 2 FreeAll failed: finLog=%v live=%d", c2.finLog, c2.a.LiveObjects())
	}
}

func TestGCInFinalizerIsClosingAndReentrantFreeAll(t *testing.T) {
	vm := newToyVM()
	defer vm.a.Close()

	u1, id1 := vm.newUD(101)
	u2, id2 := vm.newUD(202)
	u3, id3 := vm.newUD(303)
	vm.gc.RegisterFinalizer(u1)
	vm.gc.RegisterFinalizer(u2)
	vm.gc.RegisterFinalizer(u3)

	if vm.gc.InFinalizer() || vm.gc.IsClosing() {
		t.Fatalf("expected InFinalizer=false IsClosing=false before GC")
	}

	var sawInFin, sawClosingInSecond bool
	vm.onFin = func(id uint32, ref arena.ObjRef) {
		if id == id3 {
			sawInFin = vm.gc.InFinalizer()
			// Simulate os.exit(0, true) / re-entrant State.Close() from inside a finalizer.
			vm.gc.FreeAll()
		} else if id == id2 {
			sawClosingInSecond = vm.gc.IsClosing() && vm.gc.InFinalizer()
		}
	}

	// First full cycle starts executing id3's finalizer, which invokes re-entrant FreeAll().
	vm.gc.Full(false)
	if !sawInFin || !sawClosingInSecond || !vm.gc.IsClosing() || vm.gc.InFinalizer() {
		t.Fatalf("unexpected flags: sawInFin=%v sawClosingInSecond=%v closing=%v inFin=%v",
			sawInFin, sawClosingInSecond, vm.gc.IsClosing(), vm.gc.InFinalizer())
	}
	if !slices.Equal(vm.finLog, []uint32{id3, id2, id1}) {
		t.Fatalf("re-entrant FreeAll finalizer order = %v, want [%d %d %d]", vm.finLog, id3, id2, id1)
	}
	// Arena must NOT have been freed while executing inside id3's finalizer.
	if vm.a.LiveObjects() == 0 {
		t.Fatalf("re-entrant FreeAll freed arena prematurely while inside finalizer")
	}

	// Outer FreeAll() (after unwinding out of finalizer) must release all remaining arena objects & GoRefs.
	vm.gc.FreeAll()
	if vm.a.LiveObjects() != 0 || vm.a.AllocBytes() != 0 || vm.goRefs.LiveCount() != 0 {
		t.Fatalf("outer FreeAll after re-entrant FreeAll leaked resources: live=%d bytes=%d goRefs=%d",
			vm.a.LiveObjects(), vm.a.AllocBytes(), vm.goRefs.LiveCount())
	}
	// Idempotent repeated FreeAll.
	vm.gc.FreeAll()
}

func TestGCCancelPreservesFinalizersAndLiveObjectsAcrossModes(t *testing.T) {
	errCanceled := errors.New("canceled")

	t.Run("separateToBeFnz_and_callFin_preserve_all_finalizers", func(t *testing.T) {
		a := arena.New()
		defer a.Close()

		var (
			cancelNow bool
			finCount  int
		)
		var c *arena.Collector
		c = newTestCollector(a, testCallbacks{
			CancelCheck: func() error {
				if cancelNow {
					return errCanceled
				}
				return nil
			},
			FreeObject: func(a *arena.Arena, ref arena.ObjRef) {
				a.Free(ref)
			},
			RunFinalizer: func(c *arena.Collector, ref arena.ObjRef) {
				finCount++
				if finCount == 10 {
					// Cancel mid-GCSCallFin after 10 finalizers.
					cancelNow = true
				}
			},
		})

		const total = 4500 // > 2048 so separateToBeFnz hits its cooperative CancelCheck poll
		for range total {
			ref, err := c.Alloc(int(unsafe.Sizeof(toyUserdata{})), toyKindUD)
			if err != nil {
				t.Fatal(err)
			}
			c.RegisterFinalizer(ref)
		}

		// 1. Cancel during separateToBeFnz -> must abort before flipping white and lose ZERO finalizers.
		cancelNow = true
		c.Full(false)
		if !c.HasCancelErr() || !errors.Is(c.CancelErr(), errCanceled) {
			t.Fatalf("expected cancel error from separateToBeFnz")
		}
		if c.HasCancelErr() {
			t.Fatalf("CancelErr() must clear stored error")
		}
		if finCount != 0 {
			t.Fatalf("expected 0 finalizers run while canceled, got %d", finCount)
		}

		// 2. Resume; RunFinalizer sets cancelNow after 10 finalizers -> GCSCallFin must stop cleanly.
		cancelNow = false
		c.Full(false)
		if !errors.Is(c.CancelErr(), errCanceled) {
			t.Fatalf("expected cancel error from GCSCallFin")
		}
		if finCount != 10 {
			t.Fatalf("expected exactly 10 finalizers before GCSCallFin cancel, got %d", finCount)
		}

		// 3. Resume cleanly -> all remaining finalizers must run with ZERO lost.
		cancelNow = false
		c.Full(false)
		if err := c.CancelErr(); err != nil {
			t.Fatalf("unexpected cancel error on resumed Full: %v", err)
		}
		if finCount != total {
			t.Fatalf("finalizer count = %d, want %d (lost finalizers across cancel)", finCount, total)
		}
		c.FreeAll()
		if a.LiveObjects() != 0 {
			t.Fatalf("expected 0 live objects after FreeAll, got %d", a.LiveObjects())
		}
	})

	t.Run("traverse_setCancelErr_in_gen_minor_and_enterGen_keeps_live_objects", func(t *testing.T) {
		a := arena.New()
		defer a.Close()

		var (
			roots     []arena.ObjRef
			cancelTrv bool
		)
		var c *arena.Collector
		c = newTestCollector(a, testCallbacks{
			MarkRoots: func(c *arena.Collector) {
				for _, r := range roots {
					c.MarkObject(r)
				}
			},
			Traverse: func(c *arena.Collector, ref arena.ObjRef) int64 {
				if cancelTrv {
					c.SetCancelErr(errCanceled)
					return 1
				}
				tbl := arena.As[toyTable](a, ref)
				for i := range tbl.len {
					c.MarkObject(tbl.entries[i].key)
					c.MarkObject(tbl.entries[i].val)
				}
				return int64(tbl.len) + 1
			},
			FreeObject: func(a *arena.Arena, ref arena.ObjRef) {
				a.Free(ref)
			},
		})

		allocTbl := func() arena.ObjRef {
			ref, err := c.Alloc(int(unsafe.Sizeof(toyTable{})), toyKindTable)
			if err != nil {
				t.Fatal(err)
			}
			return ref
		}

		root := allocTbl()
		child := allocTbl()
		rt := arena.As[toyTable](a, root)
		rt.entries[0] = toyEntry{key: child, val: child}
		rt.len = 1
		roots = append(roots, root)

		// Cancel during SetMode(ModeGenMinor) (enterGen) -> must NOT enter sweep2Old and free child!
		cancelTrv = true
		c.SetMode(arena.ModeGenMinor)
		if !errors.Is(c.CancelErr(), errCanceled) {
			t.Fatalf("expected cancel error from SetMode(ModeGenMinor)")
		}
		if !a.IsLive(root) || !a.IsLive(child) {
			t.Fatalf("canceled enterGen prematurely freed live objects: root=%v child=%v", a.IsLive(root), a.IsLive(child))
		}

		// Now switch cleanly to generational minor mode.
		cancelTrv = false
		c.SetMode(arena.ModeGenMinor)
		if c.Mode() != arena.ModeGenMinor {
			t.Fatalf("expected ModeGenMinor after un-canceled SetMode, got %v", c.Mode())
		}

		// Link a brand-new young object into old root via BarrierBack, then cancel mid-minor GC!
		youngLive := allocTbl()
		rt.entries[1] = toyEntry{key: youngLive, val: youngLive}
		rt.len = 2
		c.BarrierBack(root)
		deadYoung := allocTbl()

		cancelTrv = true
		if finished := c.StepBytes(0); finished {
			t.Fatalf("canceled generational minor StepBytes reported finished=true")
		}
		if !errors.Is(c.CancelErr(), errCanceled) {
			t.Fatalf("expected cancel error from generational minor StepBytes")
		}
		if !a.IsLive(youngLive) {
			t.Fatalf("canceled minor collection prematurely freed reachable youngLive!")
		}

		// Resume minor GC cleanly -> youngLive survives (BarrierBack grayAgain preserved!), deadYoung is collected!
		cancelTrv = false
		if finished := c.StepBytes(0); finished {
			t.Fatalf("resumed generational minor StepBytes(0) reported finished=true (expected false in GCSPropagate)")
		}
		if err := c.CancelErr(); err != nil {
			t.Fatalf("unexpected cancel error on resumed minor StepBytes(0): %v", err)
		}
		if !a.IsLive(root) || !a.IsLive(child) || !a.IsLive(youngLive) {
			t.Fatalf("resumed minor GC lost reachable object: root=%v child=%v youngLive=%v",
				a.IsLive(root), a.IsLive(child), a.IsLive(youngLive))
		}
		if a.IsLive(deadYoung) {
			t.Fatalf("resumed minor GC failed to collect unreachable deadYoung")
		}
		c.FreeAll()
	})

	t.Run("incremental_traverse_cancel_requeues_parent_and_keeps_child", func(t *testing.T) {
		a := arena.New()
		defer a.Close()

		var (
			parent    arena.ObjRef
			cancelTrv bool
		)
		var c *arena.Collector
		c = newTestCollector(a, testCallbacks{
			MarkRoots: func(c *arena.Collector) {
				c.MarkObject(parent)
			},
			Traverse: func(c *arena.Collector, ref arena.ObjRef) int64 {
				if cancelTrv && ref == parent {
					// Simulate interrupting Traverse before marking outgoing child refs.
					c.SetCancelErr(errCanceled)
					return 1
				}
				tbl := arena.As[toyTable](a, ref)
				for i := range tbl.len {
					c.MarkObject(tbl.entries[i].key)
					c.MarkObject(tbl.entries[i].val)
				}
				return int64(tbl.len) + 1
			},
			FreeObject: func(a *arena.Arena, ref arena.ObjRef) {
				a.Free(ref)
			},
		})

		allocTbl := func() arena.ObjRef {
			ref, err := c.Alloc(int(unsafe.Sizeof(toyTable{})), toyKindTable)
			if err != nil {
				t.Fatal(err)
			}
			return ref
		}
		parent = allocTbl()
		child := allocTbl()
		dead := allocTbl()
		pt := arena.As[toyTable](a, parent)
		pt.entries[0] = toyEntry{key: child, val: child}
		pt.len = 1

		// Step into GCSPropagate and cancel parent's Traverse before it marks child.
		cancelTrv = true
		for range 10 {
			c.StepBytes(0)
			if c.HasCancelErr() {
				break
			}
		}
		if !errors.Is(c.CancelErr(), errCanceled) {
			t.Fatalf("expected cancel error from interrupted incremental Traverse")
		}

		// Clear cancellation and resume via incremental StepBytes until cycle finishes.
		cancelTrv = false
		finished := false
		for range 100 {
			if c.StepBytes(0) {
				finished = true
				break
			}
		}
		if !finished {
			t.Fatalf("incremental StepBytes did not complete after Traverse cancel; state=%v", c.State())
		}
		if !a.IsLive(parent) || !a.IsLive(child) {
			t.Fatalf("resumed incremental GC prematurely swept live object: parent=%v child=%v",
				a.IsLive(parent), a.IsLive(child))
		}
		if a.IsLive(dead) {
			t.Fatalf("resumed incremental GC failed to sweep unreachable dead object")
		}
		c.FreeAll()
	})

	t.Run("late_atomic_callback_cancel_remains_resumable", func(t *testing.T) {
		for _, hook := range []string{"clearByValues", "clearByKeys", "preSweep"} {
			t.Run(hook, func(t *testing.T) {
				a := arena.New()
				defer a.Close()

				var (
					root      arena.ObjRef
					weakValT  arena.ObjRef
					weakKeyT  arena.ObjRef
					cancelNow bool
				)
				var c *arena.Collector
				c = newTestCollector(a, testCallbacks{
					MarkRoots: func(c *arena.Collector) {
						c.MarkObject(root)
						c.MarkObject(weakValT)
						c.MarkObject(weakKeyT)
					},
					Traverse: func(c *arena.Collector, ref arena.ObjRef) int64 {
						tbl := arena.As[toyTable](a, ref)
						switch tbl.weak {
						case arena.WeakValues:
							c.MarkWeakValues(ref, true)
						case arena.WeakKeys:
							c.MarkEphemeron(ref, false, true)
						}
						return 1
					},
					ClearByValues: func(c *arena.Collector, ref arena.ObjRef) {
						if hook == "clearByValues" && cancelNow {
							c.SetCancelErr(errCanceled)
						}
					},
					ClearByKeys: func(c *arena.Collector, ref arena.ObjRef) {
						if hook == "clearByKeys" && cancelNow {
							c.SetCancelErr(errCanceled)
						}
					},
					PreSweep: func(c *arena.Collector) {
						if hook == "preSweep" && cancelNow {
							c.SetCancelErr(errCanceled)
						}
					},
					FreeObject: func(a *arena.Arena, ref arena.ObjRef) {
						a.Free(ref)
					},
				})

				allocTbl := func(wk arena.WeakKind) arena.ObjRef {
					ref, err := c.Alloc(int(unsafe.Sizeof(toyTable{})), toyKindTable)
					if err != nil {
						t.Fatal(err)
					}
					arena.As[toyTable](a, ref).weak = wk
					return ref
				}
				root = allocTbl(arena.WeakNone)
				weakValT = allocTbl(arena.WeakValues)
				weakKeyT = allocTbl(arena.WeakKeys)
				dead := allocTbl(arena.WeakNone)

				// Cancel inside the late atomic callback via incremental StepBytes.
				cancelNow = true
				for range 50 {
					c.StepBytes(0)
					if c.HasCancelErr() {
						break
					}
				}
				if !errors.Is(c.CancelErr(), errCanceled) {
					t.Fatalf("hook %s did not trigger expected cancel error", hook)
				}
				if c.State() == arena.GCSAtomic {
					t.Fatalf("hook %s left collector stranded in GCSAtomic", hook)
				}

				// Clear cancellation and verify Full(false) finishes cleanly (no infinite loop!) and sweeps dead.
				cancelNow = false
				c.Full(false)
				if err := c.CancelErr(); err != nil {
					t.Fatalf("unexpected cancel error on resumed Full: %v", err)
				}
				if c.State() != arena.GCSPause {
					t.Fatalf("expected GCSPause after resumed Full, got %v", c.State())
				}
				if !a.IsLive(root) || !a.IsLive(weakValT) || !a.IsLive(weakKeyT) {
					t.Fatalf("live roots swept after %s cancel recovery", hook)
				}
				if a.IsLive(dead) {
					t.Fatalf("unreachable dead object not swept after %s cancel recovery", hook)
				}
				c.FreeAll()
			})
		}
	})

	t.Run("atomic_abort_requeues_weak_tables_for_subsequent_strong_keys", func(t *testing.T) {
		a := arena.New()
		defer a.Close()

		var (
			weakValRoot arena.ObjRef
			cancelAfter bool
		)
		var c *arena.Collector
		c = newTestCollector(a, testCallbacks{
			MarkAtomicRoots: func(c *arena.Collector) {
				// Root discovered only during atomic phase (not in savedGrayAgain).
				c.MarkObject(weakValRoot)
			},
			Traverse: func(c *arena.Collector, ref arena.ObjRef) int64 {
				tbl := arena.As[toyTable](a, ref)
				if tbl.weak == arena.WeakValues {
					for i := range tbl.len {
						c.MarkObject(tbl.entries[i].key)
					}
					c.MarkWeakValues(ref, false)
				}
				return int64(tbl.len) + 1
			},
			AfterGrayAgain: func(c *arena.Collector) {
				if cancelAfter {
					c.SetCancelErr(errCanceled)
				}
			},
			FreeObject: func(a *arena.Arena, ref arena.ObjRef) {
				a.Free(ref)
			},
		})

		allocTbl := func(wk arena.WeakKind) arena.ObjRef {
			ref, err := c.Alloc(int(unsafe.Sizeof(toyTable{})), toyKindTable)
			if err != nil {
				t.Fatal(err)
			}
			arena.As[toyTable](a, ref).weak = wk
			return ref
		}
		weakValRoot = allocTbl(arena.WeakValues)

		// Drive into atomic where weakValRoot is discovered by MarkAtomicRoots and AfterGrayAgain cancels.
		cancelAfter = true
		for range 50 {
			c.StepBytes(0)
			if c.HasCancelErr() {
				break
			}
		}
		if !errors.Is(c.CancelErr(), errCanceled) {
			t.Fatalf("expected cancel error in AfterGrayAgain")
		}

		// Mutator inserts a brand-new strong key into the already-gray weak-v table while canceled.
		newStrongKey := allocTbl(arena.WeakNone)
		wt := arena.As[toyTable](a, weakValRoot)
		wt.entries[0] = toyEntry{key: newStrongKey, val: weakValRoot}
		wt.len = 1
		c.BarrierBack(weakValRoot) // no-op when weakValRoot is already gray

		// Resume incremental collection -> weakValRoot MUST be re-traversed and keep newStrongKey alive!
		cancelAfter = false
		finished := false
		for range 100 {
			if c.StepBytes(0) {
				finished = true
				break
			}
		}
		if !finished {
			t.Fatalf("resumed StepBytes did not complete; state=%v", c.State())
		}
		if !a.IsLive(weakValRoot) || !a.IsLive(newStrongKey) {
			t.Fatalf("weak table strong key swept after atomic abort: weakValRoot=%v newStrongKey=%v",
				a.IsLive(weakValRoot), a.IsLive(newStrongKey))
		}
		c.FreeAll()
	})

	t.Run("generational_finalizer_setCancelErr_stops_draining_remaining_finalizers", func(t *testing.T) {
		a := arena.New()
		defer a.Close()

		var (
			cancelOnFirst = true
			finOrder      []uint32
		)
		var c *arena.Collector
		c = newTestCollector(a, testCallbacks{
			FreeObject: func(a *arena.Arena, ref arena.ObjRef) {
				a.Free(ref)
			},
			RunFinalizer: func(c *arena.Collector, ref arena.ObjRef) {
				id := arena.As[toyUserdata](a, ref).id
				finOrder = append(finOrder, id)
				if cancelOnFirst {
					c.SetCancelErr(errCanceled)
				}
			},
		})

		c.SetParam(arena.ParamMinorMajor, 0, true) // stay in minor mode across resumed StepBytes
		c.SetMode(arena.ModeGenMinor)
		for i := uint32(1); i <= 3; i++ {
			ref, err := c.Alloc(int(unsafe.Sizeof(toyUserdata{})), toyKindUD)
			if err != nil {
				t.Fatal(err)
			}
			arena.As[toyUserdata](a, ref).id = i
			c.RegisterFinalizer(ref)
		}

		// First minor collection runs only the first (LIFO id=3) finalizer, which calls SetCancelErr.
		if finished := c.StepBytes(0); finished {
			t.Fatalf("expected StepBytes to report finished=false after finalizer SetCancelErr")
		}
		if !errors.Is(c.CancelErr(), errCanceled) {
			t.Fatalf("expected cancel error from generational RunFinalizer")
		}
		if !slices.Equal(finOrder, []uint32{3}) {
			t.Fatalf("expected only first finalizer [3] to run before stopping, got %v", finOrder)
		}

		// Clear cancellation and resume -> remaining finalizers [2, 1] must still run in LIFO order.
		cancelOnFirst = false
		if finished := c.StepBytes(0); finished {
			t.Fatalf("expected resumed generational minor StepBytes(0) to return false in GCSPropagate")
		}
		if err := c.CancelErr(); err != nil {
			t.Fatalf("unexpected cancel error on resumed generational StepBytes(0): %v", err)
		}
		if !slices.Equal(finOrder, []uint32{3, 2, 1}) {
			t.Fatalf("expected all 3 finalizers in LIFO order [3 2 1], got %v", finOrder)
		}
		c.FreeAll()
	})
}

func TestCollectorSubDebtSignedCredit(t *testing.T) {
	a := arena.New()
	defer a.Close()
	c := newTestCollector(a, testCallbacks{})
	c.Full(false)

	// SubDebt past 0 must retain signed credit (matching PUC-Rio lmem.c:154,187),
	// so subsequent AddDebt smaller than the credit does not prematurely trigger NeedsStep.
	c.SubDebt(100_000)
	c.AddDebt(80_000)
	if c.NeedsStep() {
		t.Fatalf("expected signed credit from SubDebt to offset AddDebt without triggering NeedsStep")
	}
	c.AddDebt(100_000)
	if !c.NeedsStep() {
		t.Fatalf("expected NeedsStep once net debt crosses debtThresh")
	}

	// Guard against int64 underflow wraparound.
	c.Full(false)
	c.SubDebt(math.MaxInt64)
	c.SubDebt(math.MaxInt64)
	if c.NeedsStep() {
		t.Fatalf("SubDebt underflow wrapped into positive debt")
	}
	c.FreeAll()
}

type noopTestClient struct {
	roots []arena.ObjRef
}

func (n *noopTestClient) MarkRoots(c *arena.Collector) {
	for _, r := range n.roots {
		c.MarkObject(r)
	}
}
func (n *noopTestClient) MarkAtomicRoots(c *arena.Collector)             { n.MarkRoots(c) }
func (n *noopTestClient) AfterGrayAgain(*arena.Collector)                {}
func (n *noopTestClient) PreSweep(*arena.Collector)                      {}
func (n *noopTestClient) AuxBytes(*arena.Arena, arena.ObjRef) int64      { return 0 }
func (n *noopTestClient) Traverse(*arena.Collector, arena.ObjRef) int64  { return 1 }
func (n *noopTestClient) TraverseEphemeron(*arena.Collector, arena.ObjRef, int) bool {
	return false
}
func (n *noopTestClient) ClearByKeys(*arena.Collector, arena.ObjRef)   {}
func (n *noopTestClient) ClearByValues(*arena.Collector, arena.ObjRef) {}
func (n *noopTestClient) IsThread(arena.ObjRef) bool                   { return false }
func (n *noopTestClient) IsOpenUpval(arena.ObjRef) bool                { return false }
func (n *noopTestClient) MarkLeaf(*arena.Collector, arena.ObjRef) bool { return false }
func (n *noopTestClient) FreeObject(a *arena.Arena, ref arena.ObjRef)  { a.Free(ref) }
func (n *noopTestClient) RunFinalizer(*arena.Collector, arena.ObjRef)  {}
func (n *noopTestClient) CanRunFinalizer() bool                        { return true }
func (n *noopTestClient) CheckSizes(*arena.Collector)                  {}
func (n *noopTestClient) CancelCheck() error                           { return nil }

func TestCollectorInitClientZeroAllocAndForEachAllGC(t *testing.T) {
	a := arena.New()
	client := &noopTestClient{}
	var c arena.Collector

	allocs := testing.AllocsPerRun(100, func() {
		c.InitClient(a, client)
	})
	if allocs != 0 {
		t.Fatalf("InitClient allocated %.1f times, want 0", allocs)
	}

	r1, err := c.Alloc(16, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := c.Alloc(16, 1)
	if err != nil {
		t.Fatal(err)
	}
	client.roots = []arena.ObjRef{r1}

	var visited []arena.ObjRef
	c.ForEachAllGC(func(ref arena.ObjRef) {
		visited = append(visited, ref)
	})
	if len(visited) != 2 || visited[0] != r2 || visited[1] != r1 {
		t.Fatalf("ForEachAllGC visited %v, want [%d %d]", visited, r2, r1)
	}

	c.Full(false)
	visited = visited[:0]
	c.ForEachAllGC(func(ref arena.ObjRef) {
		visited = append(visited, ref)
	})
	if len(visited) != 1 || visited[0] != r1 {
		t.Fatalf("after GC ForEachAllGC visited %v, want [%d]", visited, r1)
	}

	c.FreeAll()
	c.ReleaseWorklists()
}
