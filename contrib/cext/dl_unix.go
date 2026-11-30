//go:build cgo && !nocext && !windows

package cext

/*
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>

typedef struct moelua_dl_res {
	uintptr_t   ptr;
	const char *err;
} moelua_dl_res;

static moelua_dl_res moelua_dlopen(const char *path, int global) {
	moelua_dl_res r = { 0, NULL };
	int flags = RTLD_NOW | (global ? RTLD_GLOBAL : RTLD_LOCAL);
	(void)dlerror();
	r.ptr = (uintptr_t)dlopen(path, flags);
	if (r.ptr == 0) {
		r.err = dlerror();
	}
	return r;
}

static moelua_dl_res moelua_dlsym(uintptr_t handle, const char *name) {
	moelua_dl_res r = { 0, NULL };
	(void)dlerror();
	r.ptr = (uintptr_t)dlsym((void *)handle, name);
	r.err = dlerror();
	return r;
}

static const char *moelua_dlclose(uintptr_t handle) {
	(void)dlerror();
	if (dlclose((void *)handle) != 0) {
		return dlerror();
	}
	return NULL;
}
*/
import "C"

import (
	"errors"
	"sync"
	"unsafe"
)

// dlMu serializes dlopen/dlsym/dlclose calls because dlerror() is thread/process-global
// on some Unix implementations.
var dlMu sync.Mutex

func openDynamicLib(path string, global bool) (uintptr, error) {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))

	g := C.int(0)
	if global {
		g = 1
	}

	dlMu.Lock()
	r := C.moelua_dlopen(cpath, g)
	var errMsg string
	if r.ptr == 0 {
		if r.err != nil {
			errMsg = C.GoString(r.err)
		} else {
			errMsg = "dlopen failed"
		}
	}
	dlMu.Unlock()

	if r.ptr == 0 {
		return 0, errors.New(errMsg)
	}
	return uintptr(r.ptr), nil
}

func lookupDynamicSym(handle uintptr, name string) (uintptr, error) {
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))

	dlMu.Lock()
	r := C.moelua_dlsym(C.uintptr_t(handle), cname)
	var errMsg string
	if r.err != nil {
		errMsg = C.GoString(r.err)
	}
	dlMu.Unlock()

	if errMsg != "" {
		return 0, errors.New(errMsg)
	}
	if r.ptr == 0 {
		return 0, errors.New("symbol not found")
	}
	return uintptr(r.ptr), nil
}

func closeDynamicLib(handle uintptr) error {
	if handle == 0 {
		return nil
	}
	dlMu.Lock()
	ep := C.moelua_dlclose(C.uintptr_t(handle))
	var errMsg string
	if ep != nil {
		errMsg = C.GoString(ep)
	}
	dlMu.Unlock()
	if errMsg != "" {
		return errors.New(errMsg)
	}
	return nil
}
