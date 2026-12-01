//go:build cgo && !nocext

package cext

/*
#cgo darwin LDFLAGS: -rdynamic
#cgo linux LDFLAGS: -rdynamic -ldl -lm
#cgo freebsd netbsd openbsd LDFLAGS: -rdynamic -lm
#cgo windows CFLAGS: -DLUA_BUILD_AS_DLL
#include <stdlib.h>
#include "moelua_capi.h"
*/
import "C"

import (
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/yuchanns/moelua/vm"
)

const cextSupported = true

// cReq mirrors struct moelua_req in moelua_capi.h (ptrdata == 0, zero Go write barriers).
type cReq struct {
	a0, a1, a2, a3 uint64
	r0, r1         uint64
	err            int32
	pad            int32
}

// cDebugInfo mirrors struct moelua_debug_info in moelua_capi.h.
type cDebugInfo struct {
	namePtr         uint64
	nameWhatPtr     uint64
	whatPtr         uint64
	sourcePtr       uint64
	srcLen          uint64
	currentLine     int32
	lineDefined     int32
	lastLineDefined int32
	nups            uint8
	nparams         uint8
	isVararg        uint8
	isTailCall      uint8
	extraArgs       uint8
	pad             [3]uint8
	fTransfer       int32
	nTransfer       int32
	shortSrc        [60]byte
}

// cGlobalHdr mirrors struct moelua_global_hdr in moelua_capi.h (lives in C-allocated memory).
type cGlobalHdr struct {
	strCacheEpoch    uint64
	arenaFreeEpoch   uint64
	registryVal      vm.Value
	otherWhite       uint8
	hasMemLimit      uint8
	disableFastPaths uint8
	pad              [5]byte
}

// cStackHdr mirrors struct moelua_stack_hdr in moelua_capi.h (lives in C-allocated memory).
type cStackHdr struct {
	stack         unsafe.Pointer // C-allocated *vm.Value array
	stackCap      int32
	base          int32
	top           int32
	tbcCount      int32
	nonYieldDepth int32
}

var anchoredSymbols uintptr

func init() {
	if unsafe.Sizeof(cReq{}) != C.sizeof_moelua_req {
		panic("cext: cReq layout mismatch with C moelua_req")
	}
	if unsafe.Sizeof(cDebugInfo{}) != C.sizeof_moelua_debug_info {
		panic("cext: cDebugInfo layout mismatch with C moelua_debug_info")
	}
	if unsafe.Sizeof(vm.Value{}) != C.sizeof_moelua_val {
		panic("cext: vm.Value layout mismatch with C moelua_val")
	}
	if unsafe.Sizeof(cGlobalHdr{}) != C.sizeof_moelua_global_hdr {
		panic("cext: cGlobalHdr layout mismatch with C moelua_global_hdr")
	}
	if unsafe.Sizeof(cStackHdr{}) != C.sizeof_moelua_stack_hdr {
		panic("cext: cStackHdr layout mismatch with C moelua_stack_hdr")
	}
	info := vm.ValueLayout()
	var cl C.moelua_layout
	cl.tag_int = C.uint64_t(info.TagInt)
	cl.tag_float = C.uint64_t(info.TagFloat)
	cl.tag_nil = C.uint64_t(info.TagNil)
	cl.tag_false = C.uint64_t(info.TagFalse)
	cl.tag_true = C.uint64_t(info.TagTrue)
	cl.tag_lightud = C.uint64_t(info.TagLightUD)
	cl.tag_tokenlud = C.uint64_t(info.TagTokenLightUD)
	cl.tag_staticnat = C.uint64_t(info.TagStaticNative)
	cl.tag_frozenstr = C.uint64_t(info.TagFrozenString)
	cl.tag_string = C.uint64_t(info.TagString)
	cl.tag_closure = C.uint64_t(info.TagClosure)
	cl.tag_native = C.uint64_t(info.TagNative)
	cl.tag_table = C.uint64_t(info.TagTable)
	cl.tag_userdata = C.uint64_t(info.TagUserdata)
	cl.tag_thread = C.uint64_t(info.TagThread)
	cl.tag_first_gc = C.uint64_t(info.TagFirstGC)
	cl.tag_last_gc = C.uint64_t(info.TagLastGC)
	if info.OptimizeEnabled {
		cl.optimize_enabled = 1
	}
	cl.mark_black = C.uint8_t(info.MarkBlack)
	cl.tbl_flag_isproto = C.uint8_t(info.TblFlagIsProto)
	cl.gckind_shortstr = C.uint8_t(info.GCKindShortStr)
	cl.node_live = C.uint8_t(info.NodeLive)
	C.moelua_capi_init_layout(&cl)

	anchoredSymbols = uintptr(C.moelua_capi_anchor_symbols())
	ctxAtom.Store(&ctxTable{slots: make([]*threadCtx, 1, 64)})
}

//export moeluaCapiDispatch
func moeluaCapiDispatch(stateID C.uintptr_t, op C.uintptr_t, req *C.moelua_req, p0 unsafe.Pointer, p1 unsafe.Pointer) C.uintptr_t {
	return C.uintptr_t(dispatchCallback(
		uintptr(stateID),
		uintptr(op),
		(*cReq)(unsafe.Pointer(req)),
		p0,
		p1,
	))
}

func cNewGlobal() (uintptr, *cGlobalHdr) {
	var rawHdr unsafe.Pointer
	g := C.moelua_capi_new_global(&rawHdr)
	return uintptr(g), (*cGlobalHdr)(rawHdr)
}

func cFreeGlobal(g uintptr) {
	if g != 0 {
		C.moelua_capi_free_global(C.uintptr_t(g))
	}
}

func cSetArenaPtrs(g uintptr, pages, large []uintptr) {
	if g == 0 {
		return
	}
	var pp, lp *C.uintptr_t
	if len(pages) > 0 {
		pp = (*C.uintptr_t)(unsafe.Pointer(&pages[0]))
	}
	if len(large) > 0 {
		lp = (*C.uintptr_t)(unsafe.Pointer(&large[0]))
	}
	C.moelua_capi_set_arena_ptrs(C.uintptr_t(g), pp, C.size_t(len(pages)), lp, C.size_t(len(large)))
}

func cSetFrozenPtrs(g uintptr, pages, large []uintptr) {
	if g == 0 {
		return
	}
	var pp, lp *C.uintptr_t
	if len(pages) > 0 {
		pp = (*C.uintptr_t)(unsafe.Pointer(&pages[0]))
	}
	if len(large) > 0 {
		lp = (*C.uintptr_t)(unsafe.Pointer(&large[0]))
	}
	C.moelua_capi_set_frozen_ptrs(C.uintptr_t(g), pp, C.size_t(len(pages)), lp, C.size_t(len(large)))
}

func cCacheUdata(g uintptr, v vm.Value, ptr uintptr, size uintptr) {
	if g == 0 || ptr == 0 {
		return
	}
	raw := (*[2]uint64)(unsafe.Pointer(&v))
	C.moelua_capi_cache_udata(C.uintptr_t(g), C.uint64_t(raw[0]), C.uintptr_t(ptr), C.size_t(size))
}

func cNewHandle(id uint64, g uintptr) (uintptr, *cStackHdr) {
	var rawHdr unsafe.Pointer
	h := C.moelua_capi_new_handle(C.uint64_t(id), C.uintptr_t(g), &rawHdr)
	return uintptr(h), (*cStackHdr)(rawHdr)
}

func cStackGrow(handle uintptr, extra int) bool {
	if handle == 0 {
		return false
	}
	return C.moelua_capi_stack_grow(C.uintptr_t(handle), C.int(extra)) != 0
}

func cGetExtraSpace(handle uintptr) uint64 {
	if handle == 0 {
		return 0
	}
	return uint64(C.moelua_capi_get_extraspace(C.uintptr_t(handle)))
}

func cSetExtraSpace(handle uintptr, val uint64) {
	if handle != 0 {
		C.moelua_capi_set_extraspace(C.uintptr_t(handle), C.uint64_t(val))
	}
}

func cFreeHandle(handle uintptr) {
	if handle != 0 {
		C.moelua_capi_free_handle(C.uintptr_t(handle))
	}
}

func cInvoke(handle uintptr, fnPtr uintptr) (status int32, nres int32) {
	var outNRes C.int
	st := C.moelua_capi_invoke(C.uintptr_t(handle), C.uintptr_t(fnPtr), &outNRes)
	return int32(st), int32(outNRes)
}

func cInvokeK(handle uintptr, kPtr uintptr, kStatus int, kCtx int64) (status int32, nres int32) {
	var outNRes C.int
	st := C.moelua_capi_invoke_k(C.uintptr_t(handle), C.uintptr_t(kPtr), C.int(kStatus), C.intptr_t(kCtx), &outNRes)
	return int32(st), int32(outNRes)
}

func cInvokeHook(handle uintptr, hookPtr uintptr, event int32, line int32, frameIdx int32) {
	C.moelua_capi_invoke_hook(C.uintptr_t(handle), C.uintptr_t(hookPtr), C.int(event), C.int(line), C.int(frameIdx))
}

func cInvokeWarn(fnPtr uintptr, ud uintptr, msg string, tocont bool) {
	cmsg := C.CString(msg)
	defer C.free(unsafe.Pointer(cmsg))
	tc := C.int(0)
	if tocont {
		tc = 1
	}
	C.moelua_capi_invoke_warn(C.uintptr_t(fnPtr), C.uintptr_t(ud), cmsg, tc)
}

func cCalloc(sz uintptr) uintptr {
	return uintptr(C.moelua_capi_calloc(C.size_t(sz)))
}

func cFree(p uintptr) {
	if p != 0 {
		C.moelua_capi_free(C.uintptr_t(p))
	}
}

func cStrdupBytes(b []byte) uintptr {
	if len(b) == 0 {
		return uintptr(C.moelua_capi_strdup(nil, 0))
	}
	return uintptr(C.moelua_capi_strdup(unsafe.Pointer(&b[0]), C.size_t(len(b))))
}

func cArenaStrdup(head *uintptr, str string) uintptr {
	// Pass a local C.uintptr_t rather than &f.strArena so Go never passes a pointer
	// inside a Go struct containing Go pointers across CGo (safe under cgocheck=2).
	h := C.uintptr_t(*head)
	var p C.uintptr_t
	if len(str) == 0 {
		p = C.moelua_capi_arena_strdup(&h, nil, 0)
	} else {
		p = C.moelua_capi_arena_strdup(&h, unsafe.Pointer(unsafe.StringData(str)), C.size_t(len(str)))
	}
	*head = uintptr(h)
	return uintptr(p)
}

func cArenaFree(head uintptr) {
	if head != 0 {
		C.moelua_capi_arena_free(C.uintptr_t(head))
	}
}

// Lock-free threadCtx registry keyed by 1-based uint64 handle ID.
// Hot-path lookups in dispatchCallback execute a single atomic pointer load with zero locks.
type ctxTable struct {
	slots []*threadCtx
}

var (
	ctxMu   sync.Mutex
	ctxFree []uint64
	ctxAtom atomic.Pointer[ctxTable]
)

func registerThreadCtx(tc *threadCtx) uint64 {
	ctxMu.Lock()
	defer ctxMu.Unlock()

	cur := ctxAtom.Load()
	var id uint64
	if n := len(ctxFree); n > 0 {
		id = ctxFree[n-1]
		ctxFree = ctxFree[:n-1]
		next := make([]*threadCtx, len(cur.slots))
		copy(next, cur.slots)
		next[id] = tc
		ctxAtom.Store(&ctxTable{slots: next})
		return id
	}
	id = uint64(len(cur.slots))
	next := make([]*threadCtx, len(cur.slots)+1)
	copy(next, cur.slots)
	next[id] = tc
	ctxAtom.Store(&ctxTable{slots: next})
	return id
}

func unregisterThreadCtx(id uint64) {
	if id == 0 {
		return
	}
	ctxMu.Lock()
	defer ctxMu.Unlock()

	cur := ctxAtom.Load()
	if int(id) >= len(cur.slots) || cur.slots[id] == nil {
		return
	}
	next := make([]*threadCtx, len(cur.slots))
	copy(next, cur.slots)
	next[id] = nil
	ctxAtom.Store(&ctxTable{slots: next})
	ctxFree = append(ctxFree, id)
}

func lookupThreadCtx(id uintptr) *threadCtx {
	tbl := ctxAtom.Load()
	if id == 0 || int(id) >= len(tbl.slots) {
		return nil
	}
	return tbl.slots[id]
}
