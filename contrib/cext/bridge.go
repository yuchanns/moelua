//go:build cgo && !nocext

package cext

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/yuchanns/moelua/vm"
)

const (
	luaRegistryIndex = -(2147483647/2 + 1000) // -(INT_MAX/2 + 1000) = -1073742823
	luaMultRet       = -1

	luaOK        = 0
	luaYield     = 1
	luaErrRun    = 2
	luaErrSyntax = 3
	luaErrMem    = 4
	luaErrErr    = 5

	luaTNone          = -1
	luaTNil           = 0
	luaTBoolean       = 1
	luaTLightUserdata = 2
	luaTNumber        = 3
	luaTString        = 4
	luaTTable         = 5
	luaTFunction      = 6
	luaTUserdata      = 7
	luaTThread        = 8

	luaOpEQ = 0
	luaOpLT = 1
	luaOpLE = 2
)

var bridges sync.Map // map[*vm.State]*bridge

// cUserdata owns a C-heap buffer allocated for lua_newuserdatauv.
// Its payload bytes are accounted in vm.State's memory budget and GC debt.
// FreeUserdata is invoked deterministically on the State's goroutine by Arena GC
// sweep and State.Close(), with a runtime.AddCleanup fallback releasing only the
// C buffer if a State is abandoned without Close().
type cUserdata struct {
	s       *vm.State
	ptr     *atomic.Uintptr
	size    uintptr
	charged int64
}

func newCUserdata(s *vm.State, sz uintptr) (*cUserdata, uintptr, error) {
	charge := int64(sz)
	if sz > math.MaxInt64 {
		charge = math.MaxInt64
	} else if charge == 0 {
		// moelua_capi_calloc allocates 1 byte for 0-byte full userdata.
		charge = 1
	}
	if err := s.ChargeExtraMem(charge); err != nil {
		return nil, 0, err
	}
	p := cCalloc(sz)
	if p == 0 {
		s.ReleaseExtraMem(charge)
		return nil, 0, s.MemError()
	}
	holder := new(atomic.Uintptr)
	holder.Store(p)
	ud := &cUserdata{
		s:       s,
		ptr:     holder,
		size:    sz,
		charged: charge,
	}
	runtime.AddCleanup(ud, func(ptr *atomic.Uintptr) {
		if raw := ptr.Swap(0); raw != 0 {
			cFree(raw)
		}
	}, holder)
	return ud, p, nil
}

func (u *cUserdata) FreeUserdata() {
	if u == nil || u.ptr == nil {
		return
	}
	if raw := u.ptr.Swap(0); raw != 0 {
		cFree(raw)
		if u.s != nil && u.charged > 0 {
			u.s.ReleaseExtraMem(u.charged)
			u.charged = 0
		}
	}
}

func (u *cUserdata) addr() uintptr {
	if u == nil || u.ptr == nil {
		return 0
	}
	return u.ptr.Load()
}

type loadedLib struct {
	handle uintptr
	global bool
}

// bridge attaches Lua 5.5 C extension state to a single *vm.State.
type bridge struct {
	s                *vm.State
	cGlobal          uintptr     // shared C moelua_global_state* across all threads
	gHdr             *cGlobalHdr // C-allocated header shared directly with C fast paths
	lastTableEpoch   uint64
	lastFreeEpoch    uint64
	lastStrFreeEpoch uint64
	pageScratch      []uintptr
	largeScratch     []uintptr
	threads          map[*vm.Thread]*threadCtx
	extraSpaces      map[*vm.Thread]uint64 // LUA_EXTRASPACE snapshots captured at VM coroutine creation time
	lightCFuncs      map[uintptr]vm.Value  // cached 0-upvalue C functions (rawequal + non-weak)
	libs             map[string]*loadedLib
	libOrder         []string
	warnBuf          string
	standalone       bool // true for lua_newstate()-created bridges owned directly by C
	closed           bool
}

type threadCtx struct {
	id         uint64
	b          *bridge
	th         *vm.Thread
	cHandle    uintptr    // C lua_State*
	hdr        *cStackHdr // C-allocated shared stack window header inside lua_State
	frames     []*cFrame
	freeFrames []*cFrame // reusable Go frame metadata pool (zero alloc per C call)
}

type cFrame struct {
	tc         *threadCtx
	prevBase   int32
	prevTop    int32
	prevTBC    int32
	vmFrameIdx int     // 0-based VM callFrame index for active C invocations, or -1 for base/hook frames
	strArena   uintptr // per-frame C bump arena head (moelua_str_chunk*); freed on frame pop
	tbc        []int   // strictly ascending 0-based stack indices relative to active frame base
	closure    vm.Value
	pendingErr error
	hasBase    bool // true for persistent base frame on a non-active coroutine (lua_xmove / lua_resume)
}

func getBridge(s *vm.State) *bridge {
	if v, ok := bridges.Load(s); ok {
		return v.(*bridge)
	}
	return nil
}

func getOrCreateBridge(s *vm.State) *bridge {
	if existing := getBridge(s); existing != nil {
		return existing
	}
	cg, ghdr := cNewGlobal()
	b := &bridge{
		s:              s,
		cGlobal:        cg,
		gHdr:           ghdr,
		lastTableEpoch:   ^uint64(0),
		lastFreeEpoch:    ^uint64(0),
		lastStrFreeEpoch: ^uint64(0),
		threads:        make(map[*vm.Thread]*threadCtx),
		lightCFuncs:    make(map[uintptr]vm.Value),
		libs:           make(map[string]*loadedLib),
	}
	if ghdr != nil {
		ghdr.registryVal = vm.TableValue(s.Registry())
		fPages, fLarge := s.SnapshotFrozenStringPtrs(nil, nil)
		cSetFrozenPtrs(cg, fPages, fLarge)
		b.syncArenaView()
	}
	bridges.Store(s, b)
	s.SetExtraRootMarker(b.markRoots)
	s.SetExtraThreadHooks(b.markThread, b.freeThread)
	s.SetThreadCreateHook(b.onThreadCreate)
	s.SetCoroEntryHook(b.coroEntry)
	s.AddCloseHook(b.close)
	return b
}

// syncArenaView keeps C's Arena page pointer snapshot, GC dead-white mask, memory-limit flag,
// and cache invalidation epochs synchronized with vm.State. In the common case (no new slab
// page opened and no Arena free), this does zero CGo calls.
//
// SAFETY: C caches the raw uintptr base addresses of State.arena's noscan []byte slabs and
// returns direct pointers into LuaString payloads across C API calls. This relies on Go's
// non-moving heap guarantee (heap []byte backing arrays never relocate while referenced by
// State.arena / frozenArena) and on tableEpoch/freeEpoch/strFreeEpoch invalidation before
// any freed slab or string slot can be reused.
func (b *bridge) syncArenaView() {
	if b.closed || b.gHdr == nil {
		return
	}
	tableEp, freeEp := b.s.ArenaEpochs()
	strFreeEp := b.s.StrFreeEpoch()
	b.gHdr.otherWhite = b.s.GCOtherWhite()
	if b.s.HasMemoryLimit() {
		b.gHdr.hasMemLimit = 1
	} else {
		b.gHdr.hasMemLimit = 0
	}
	if strFreeEp != b.lastStrFreeEpoch {
		b.lastStrFreeEpoch = strFreeEp
		b.gHdr.strCacheEpoch++
	}
	if freeEp != b.lastFreeEpoch {
		b.lastFreeEpoch = freeEp
		b.gHdr.arenaFreeEpoch++
	}
	if tableEp != b.lastTableEpoch {
		b.pageScratch, b.largeScratch, tableEp, freeEp = b.s.SnapshotArenaPtrs(b.pageScratch, b.largeScratch)
		b.lastTableEpoch = tableEp
		if freeEp != b.lastFreeEpoch {
			b.lastFreeEpoch = freeEp
			b.gHdr.arenaFreeEpoch++
		}
		cSetArenaPtrs(b.cGlobal, b.pageScratch, b.largeScratch)
	}
}

func (tc *threadCtx) rawStack() []vm.Value {
	if tc.hdr == nil || tc.hdr.stack == nil || tc.hdr.stackCap <= 0 {
		return nil
	}
	return unsafe.Slice((*vm.Value)(tc.hdr.stack), int(tc.hdr.stackCap))
}

func (tc *threadCtx) isIdleBase() bool {
	return len(tc.frames) == 0 || (len(tc.frames) == 1 && tc.frames[0].hasBase)
}

func (b *bridge) markFrameMeta(f *cFrame, mark func(vm.Value)) {
	mark(f.closure)
	if f.pendingErr != nil {
		var le *vm.LuaError
		if errors.As(f.pendingErr, &le) {
			mark(le.Val)
		}
	}
}

func (b *bridge) markRoots(mark func(vm.Value)) {
	if b.closed {
		return
	}
	for _, fn := range b.lightCFuncs {
		mark(fn)
	}
	// Root only active C invocation frames (and their owning threads) globally; persistent
	// base frames on coroutines are traced through markThread solely when reachable.
	for _, tc := range b.threads {
		hasActive := false
		for _, f := range tc.frames {
			if !f.hasBase {
				hasActive = true
				b.markFrameMeta(f, mark)
			}
		}
		if hasActive {
			if tc.hdr != nil && tc.hdr.top > 0 {
				st := tc.rawStack()
				top := min(int(tc.hdr.top), len(st))
				for i := 0; i < top; i++ {
					mark(st[i])
				}
			}
			mark(vm.ThreadValue(tc.th))
		}
	}
}

func (b *bridge) markThread(th *vm.Thread, mark func(vm.Value)) {
	if b.closed {
		return
	}
	tc := b.threads[th]
	if tc == nil {
		return
	}
	for _, f := range tc.frames {
		if f.hasBase {
			b.markFrameMeta(f, mark)
		}
	}
	if tc.isIdleBase() && tc.hdr != nil && tc.hdr.top > 0 {
		st := tc.rawStack()
		top := min(int(tc.hdr.top), len(st))
		for i := 0; i < top; i++ {
			mark(st[i])
		}
	}
}

func (b *bridge) onThreadCreate(th *vm.Thread) {
	if b.closed || th == nil {
		return
	}
	mainTh := b.s.MainThread()
	if mainTh == nil || th == mainTh {
		return
	}
	mainTC := b.threads[mainTh]
	if mainTC == nil || mainTC.cHandle == 0 {
		return
	}
	if v := cGetExtraSpace(mainTC.cHandle); v != 0 {
		if b.extraSpaces == nil {
			b.extraSpaces = make(map[*vm.Thread]uint64)
		}
		b.extraSpaces[th] = v
	}
}

func (b *bridge) freeThread(th *vm.Thread) {
	if b.closed {
		return
	}
	delete(b.extraSpaces, th)
	tc := b.threads[th]
	if tc == nil || !tc.isIdleBase() {
		return
	}
	for _, f := range tc.frames {
		f.releaseStrings()
	}
	tc.frames = nil
	tc.freeFrames = nil
	unregisterThreadCtx(tc.id)
	if tc.cHandle != 0 {
		cFreeHandle(tc.cHandle)
		tc.cHandle = 0
		tc.hdr = nil
	}
	delete(b.threads, th)
}

func (b *bridge) coroEntry(th *vm.Thread, consume bool) (vm.Value, bool) {
	if b.closed {
		return vm.NilValue(), false
	}
	tc := b.threads[th]
	if tc == nil || !tc.isIdleBase() || tc.hdr == nil || tc.hdr.top <= tc.hdr.base {
		return vm.NilValue(), false
	}
	f := tc.topFrame()
	if f.stackLen() <= 0 {
		return vm.NilValue(), false
	}
	if consume {
		return f.pop(), true
	}
	st := f.stackSlice()
	return st[len(st)-1], true
}

func (b *bridge) close() {
	if b.closed {
		return
	}
	b.closed = true
	bridges.Delete(b.s)

	for th, tc := range b.threads {
		for _, f := range tc.frames {
			f.releaseStrings()
		}
		tc.frames = nil
		tc.freeFrames = nil
		unregisterThreadCtx(tc.id)
		if tc.cHandle != 0 {
			cFreeHandle(tc.cHandle)
			tc.cHandle = 0
			tc.hdr = nil
		}
		delete(b.threads, th)
	}
	if b.cGlobal != 0 {
		cFreeGlobal(b.cGlobal)
		b.cGlobal = 0
		b.gHdr = nil
	}
	b.lightCFuncs = nil
	b.extraSpaces = nil

	// Unload dynamically opened extension libraries in reverse load order after all
	// Lua __gc finalizers have completed.
	for i := len(b.libOrder) - 1; i >= 0; i-- {
		path := b.libOrder[i]
		if lib := b.libs[path]; lib != nil && lib.handle != 0 {
			_ = closeDynamicLib(lib.handle)
			lib.handle = 0
		}
	}
	b.libs = nil
	b.libOrder = nil
}

func (b *bridge) threadCtxFor(th *vm.Thread) (*threadCtx, error) {
	if th == nil {
		th = b.s.CurrentThread()
	}
	if th == nil {
		th = b.s.MainThread()
	}
	if tc, ok := b.threads[th]; ok {
		return tc, nil
	}
	if b.cGlobal == 0 {
		return nil, fmt.Errorf("cext: failed to allocate global state")
	}
	tc := &threadCtx{
		b:  b,
		th: th,
	}
	tc.id = registerThreadCtx(tc)
	tc.cHandle, tc.hdr = cNewHandle(tc.id, b.cGlobal)
	if tc.cHandle == 0 || tc.hdr == nil {
		unregisterThreadCtx(tc.id)
		return nil, fmt.Errorf("cext: failed to allocate lua_State handle")
	}
	// Match PUC-Rio lstate.c:lua_newthread: coroutines inherit the main thread's
	// LUA_EXTRASPACE bytes as snapshotted at coroutine creation time.
	if v, ok := b.extraSpaces[th]; ok {
		cSetExtraSpace(tc.cHandle, v)
		delete(b.extraSpaces, th)
	}
	b.threads[th] = tc
	return tc, nil
}

func (tc *threadCtx) topFrame() *cFrame {
	if n := len(tc.frames); n > 0 {
		return tc.frames[n-1]
	}
	// Lazily create a base frame (used when C manipulates a fresh coroutine via lua_xmove/lua_resume
	// or a standalone lua_newstate()).
	f := &cFrame{
		tc:         tc,
		vmFrameIdx: -1,
		closure:    vm.NilValue(),
		hasBase:    true,
	}
	tc.frames = append(tc.frames, f)
	return f
}

func (tc *threadCtx) allocFrame() *cFrame {
	if n := len(tc.freeFrames); n > 0 {
		f := tc.freeFrames[n-1]
		tc.freeFrames = tc.freeFrames[:n-1]
		f.vmFrameIdx = -1
		return f
	}
	return &cFrame{tc: tc, vmFrameIdx: -1}
}

func (tc *threadCtx) recycleFrame(f *cFrame) {
	f.vmFrameIdx = -1
	f.closure = vm.NilValue()
	f.pendingErr = nil
	f.tbc = f.tbc[:0]
	f.strArena = 0
	f.hasBase = false
	if len(tc.freeFrames) < 16 {
		tc.freeFrames = append(tc.freeFrames, f)
	}
}

// frameStackBounds returns the [base, top) indices in tc.rawStack() for the active
// bridge C invocation frame matching VM call-frame index vmIdx, if any.
func (tc *threadCtx) frameStackBounds(vmIdx int) (base, top int, ok bool) {
	if vmIdx < 0 || tc.hdr == nil {
		return 0, 0, false
	}
	for i := len(tc.frames) - 1; i >= 0; i-- {
		cf := tc.frames[i]
		if !cf.hasBase && cf.vmFrameIdx == vmIdx {
			if i == len(tc.frames)-1 {
				return int(tc.hdr.base), int(tc.hdr.top), true
			}
			return int(tc.frames[i+1].prevBase), int(tc.frames[i+1].prevTop), true
		}
	}
	return 0, 0, false
}

func (f *cFrame) stackLen() int {
	return int(f.tc.hdr.top - f.tc.hdr.base)
}

func (f *cFrame) stackSlice() []vm.Value {
	h := f.tc.hdr
	return f.tc.rawStack()[h.base:h.top]
}

func (f *cFrame) setStackLen(n int) bool {
	h := f.tc.hdr
	cur := int(h.top - h.base)
	if n > cur {
		if int(h.base)+n > int(h.stackCap) {
			if !cStackGrow(f.tc.cHandle, n-cur) {
				return false
			}
		}
		st := f.tc.rawStack()
		nv := vm.NilValue()
		for i := int(h.top); i < int(h.base)+n; i++ {
			st[i] = nv
		}
	}
	h.top = h.base + int32(n)
	return true
}

func (f *cFrame) syncTBC() {
	f.tc.hdr.tbcCount = int32(len(f.tbc))
}

func (f *cFrame) push(v vm.Value) {
	h := f.tc.hdr
	if h.top >= h.stackCap {
		if !cStackGrow(f.tc.cHandle, 1) {
			return
		}
	}
	f.tc.rawStack()[h.top] = v
	h.top++
}

func (f *cFrame) pop() vm.Value {
	h := f.tc.hdr
	if h.top <= h.base {
		return vm.NilValue()
	}
	h.top--
	return f.tc.rawStack()[h.top]
}

func (f *cFrame) popN(count int) {
	if count <= 0 {
		return
	}
	h := f.tc.hdr
	avail := int(h.top - h.base)
	if count > avail {
		count = avail
	}
	h.top -= int32(count)
}

func (f *cFrame) releaseStrings() {
	if f.strArena != 0 {
		cArenaFree(f.strArena)
	}
	f.strArena = 0
}

func (f *cFrame) allocCStr(str string) uintptr {
	return cArenaStrdup(&f.strArena, str)
}

// resolveIndex resolves a Lua C stack index to a 0-based frame slice index (kind == 0),
// registry pseudo-index (kind == 1), 1-based upvalue index (kind == 2), or invalid (kind == -1).
func (f *cFrame) resolveIndex(idx int) (kind int, pos int) {
	n := f.stackLen()
	if idx > 0 {
		if idx <= n {
			return 0, idx - 1
		}
		return -1, 0
	}
	if idx > luaRegistryIndex {
		if idx == 0 {
			return -1, 0
		}
		p := n + idx
		if p >= 0 && p < n {
			return 0, p
		}
		return -1, 0
	}
	if idx == luaRegistryIndex {
		return 1, 0
	}
	return 2, luaRegistryIndex - idx
}

func (f *cFrame) getValue(s *vm.State, idx int) (vm.Value, bool) {
	kind, pos := f.resolveIndex(idx)
	switch kind {
	case 0:
		return f.tc.rawStack()[int(f.tc.hdr.base)+pos], true
	case 1:
		return vm.TableValue(s.Registry()), true
	case 2:
		if f.closure.IsDynNative() {
			return s.GetNativeUpvalue(f.closure, pos)
		}
		return vm.NilValue(), false
	default:
		return vm.NilValue(), false
	}
}

func (f *cFrame) setValue(s *vm.State, idx int, v vm.Value) {
	kind, pos := f.resolveIndex(idx)
	switch kind {
	case 0:
		f.tc.rawStack()[int(f.tc.hdr.base)+pos] = v
	case 2:
		if f.closure.IsDynNative() {
			s.SetNativeUpvalue(f.closure, pos, v)
		}
	}
}

// closeTBCFrom closes to-be-closed slots at or above level in LIFO order.
// It returns a non-nil error ONLY if a __close metamethod raises a replacement error
// (preserving the caller's original error and category when cleanup succeeds).
func (f *cFrame) closeTBCFrom(s *vm.State, level int, errVal vm.Value, hasErr bool) error {
	if len(f.tbc) == 0 {
		return nil
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	var retErr error
	if hasErr {
		s.PinTemp(errVal)
	}
	for len(f.tbc) > 0 && f.tbc[len(f.tbc)-1] >= level {
		slot := f.tbc[len(f.tbc)-1]
		f.tbc = f.tbc[:len(f.tbc)-1]
		f.syncTBC()
		if slot < 0 || slot >= f.stackLen() {
			continue
		}
		v := f.tc.rawStack()[int(f.tc.hdr.base)+slot]
		if v.IsNil() || v.IsFalse() {
			continue
		}
		tm := s.LookupMetamethod(v, vm.TMClose)
		if tm.IsNil() {
			continue
		}
		argErr := vm.NilValue()
		if hasErr {
			argErr = errVal
		}
		if _, err := s.CallOnThread(f.tc.th, tm, v, argErr); err != nil {
			if vm.IsUncatchableError(err) {
				return err
			}
			hasErr = true
			retErr = err
			var le *vm.LuaError
			if errors.As(err, &le) {
				errVal = le.Val
			} else if ls, ierr := s.TryIntern(err.Error()); ierr == nil {
				errVal = vm.StringValue(ls)
			} else {
				errVal = s.MemErrorValue()
			}
			s.PinTemp(errVal)
		}
	}
	return retErr
}

// wrapCClosure returns a Lua callable vm.Value backed by C function pointer fnPtr and
// upvalues (nil/empty for light C functions, which are cached per State for rawequal parity).
func (b *bridge) wrapCClosure(fnPtr uintptr, name string, upvals []vm.Value) (vm.Value, error) {
	if len(upvals) == 0 {
		if existing, ok := b.lightCFuncs[fnPtr]; ok {
			return existing, nil
		}
		var selfVal vm.Value
		nf := &vm.NativeFunc{
			Name:        name,
			ExtData:     fnPtr,
			Collectable: false,
			Fn: func(raw *vm.State, args []vm.Value) ([]vm.Value, error) {
				return b.invokeCFunc(raw, fnPtr, selfVal, args)
			},
		}
		v, err := b.s.TryAllocNative(nf)
		if err != nil {
			return vm.NilValue(), err
		}
		selfVal = v
		b.lightCFuncs[fnPtr] = v
		return v, nil
	}
	var selfVal vm.Value
	nf := &vm.NativeFunc{
		Name:        name,
		ExtData:     fnPtr,
		Collectable: true,
		Fn: func(raw *vm.State, args []vm.Value) ([]vm.Value, error) {
			return b.invokeCFunc(raw, fnPtr, selfVal, args)
		},
	}
	v, err := b.s.TryAllocNativeWithUpvals(nf, upvals)
	if err != nil {
		return vm.NilValue(), err
	}
	selfVal = v
	return v, nil
}

func (b *bridge) invokeCFunc(raw *vm.State, fnPtr uintptr, closureVal vm.Value, args []vm.Value) ([]vm.Value, error) {
	tc, err := b.threadCtxFor(raw.CurrentThread())
	if err != nil {
		return nil, err
	}

	b.syncArenaView()

	h := tc.hdr
	frame := tc.allocFrame()
	frame.tc = tc
	frame.prevBase = h.base
	frame.prevTop = h.top
	frame.prevTBC = h.tbcCount
	frame.vmFrameIdx = raw.FrameIndexAtLevel(tc.th, 0)
	frame.closure = closureVal
	frame.pendingErr = nil
	frame.tbc = frame.tbc[:0]
	frame.strArena = 0
	frame.hasBase = false

	need := int(h.top) + len(args) + 32
	if need > int(h.stackCap) {
		if !cStackGrow(tc.cHandle, len(args)+32) {
			tc.recycleFrame(frame)
			return nil, raw.MemError()
		}
	}
	h.base = h.top
	h.top = h.base + int32(len(args))
	h.tbcCount = 0
	if len(args) > 0 {
		copy(tc.rawStack()[h.base:h.top], args)
	}

	tc.frames = append(tc.frames, frame)

	runtime.LockOSThread()
	status, nres := cInvoke(tc.cHandle, fnPtr)
	runtime.UnlockOSThread()

	if status == 0 {
		var results []vm.Value
		if nres > 0 {
			n := int(nres)
			curLen := int(h.top - h.base)
			if n > curLen {
				n = curLen
			}
			if n > 0 {
				results = make([]vm.Value, n)
				copy(results, tc.rawStack()[int(h.top)-n:int(h.top)])
			}
		}
		var tbcErr error
		if len(frame.tbc) > 0 {
			tbcErr = frame.closeTBCFrom(raw, 0, vm.NilValue(), false)
		}
		frame.releaseStrings()
		h.base = frame.prevBase
		h.top = frame.prevTop
		h.tbcCount = frame.prevTBC
		tc.frames = tc.frames[:len(tc.frames)-1]
		tc.recycleFrame(frame)
		if tbcErr != nil {
			return nil, tbcErr
		}
		return results, nil
	}

	callErr := frame.pendingErr
	if callErr == nil {
		callErr = fmt.Errorf("C extension error")
	}
	if !vm.IsUncatchableError(callErr) && len(frame.tbc) > 0 {
		errVal := vm.NilValue()
		var le *vm.LuaError
		if errors.As(callErr, &le) {
			errVal = le.Val
		} else if ls, ierr := raw.TryIntern(callErr.Error()); ierr == nil {
			errVal = vm.StringValue(ls)
		} else {
			errVal = raw.MemErrorValue()
		}
		if tbcErr := frame.closeTBCFrom(raw, 0, errVal, true); tbcErr != nil {
			callErr = tbcErr
		}
	}
	frame.releaseStrings()
	h.base = frame.prevBase
	h.top = frame.prevTop
	h.tbcCount = frame.prevTBC
	tc.frames = tc.frames[:len(tc.frames)-1]
	tc.recycleFrame(frame)
	return nil, callErr
}

func luaTypeOf(v vm.Value) int {
	switch {
	case v.IsNil():
		return luaTNil
	case v.IsBool():
		return luaTBoolean
	case v.IsLightUD():
		return luaTLightUserdata
	case v.IsNumber():
		return luaTNumber
	case v.IsString():
		return luaTString
	case v.IsTable():
		return luaTTable
	case v.IsFunction():
		return luaTFunction
	case v.IsUserdata():
		return luaTUserdata
	case v.IsThread():
		return luaTThread
	default:
		return luaTNone
	}
}
