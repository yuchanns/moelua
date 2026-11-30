//go:build cgo && !nocext

package cext_test

import (
	"bytes"
	"context"
	"debug/pe"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/yuchanns/moelua"
	"github.com/yuchanns/moelua/contrib/cext"
)

func findLuaIncludeDir(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs(".")
	if err != nil {
		t.Fatalf("abs .: %v", err)
	}
	if _, err := os.Stat(filepath.Join(abs, "lua.h")); err == nil {
		return abs
	}
	t.Skip("lua.h not found in package directory")
	return ""
}

func findCCompiler(t *testing.T) string {
	t.Helper()
	candidates := []string{"cc", "clang", "gcc"}
	if runtime.GOOS == "windows" {
		// Prefer MinGW gcc on Windows so test DLLs can link directly against lua55.dll.
		candidates = []string{"gcc", "cc", "clang"}
	}
	for _, cc := range candidates {
		if p, err := exec.LookPath(cc); err == nil {
			return p
		}
	}
	t.Skip("no C compiler (cc/clang/gcc) found in PATH")
	return ""
}

func extSuffix() string {
	if runtime.GOOS == "windows" {
		return ".dll"
	}
	return ".so"
}

// compileCExt compiles C source src into a Lua 5.5 C extension module inside dir.
func compileCExt(t *testing.T, dir, baseName, src string) string {
	t.Helper()
	cc := findCCompiler(t)
	incDir := findLuaIncludeDir(t)

	cPath := filepath.Join(dir, baseName+".c")
	if err := os.WriteFile(cPath, []byte(src), 0o644); err != nil {
		t.Fatalf("write %s: %v", cPath, err)
	}
	outPath := filepath.Join(dir, baseName+extSuffix())

	var args []string
	switch runtime.GOOS {
	case "darwin":
		args = []string{"-O2", "-bundle", "-undefined", "dynamic_lookup", "-I" + incDir, cPath, "-o", outPath}
	case "linux":
		args = []string{"-O2", "-shared", "-fPIC", "-I" + incDir, cPath, "-lm", "-o", outPath}
	case "windows":
		exePath, err := os.Executable()
		if err != nil {
			t.Fatalf("os.Executable: %v", err)
		}
		impLib := buildWindowsImportLib(t, cc, dir, exePath)
		args = []string{"-O2", "-shared", "-I" + incDir, cPath, impLib, "-o", outPath}
	default:
		t.Skipf("unsupported test OS %s", runtime.GOOS)
	}

	cmd := exec.Command(cc, args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile %s failed: %v\n%s", cPath, err, out)
	}
	return outPath
}

// buildWindowsImportLib extracts the PE export directory from exePath and builds a
// MinGW import library (.a) via dlltool so test DLLs link directly against the host .exe.
func buildWindowsImportLib(t *testing.T, cc, dir, exePath string) string {
	t.Helper()
	f, err := pe.Open(exePath)
	if err != nil {
		t.Fatalf("pe.Open(%s): %v", exePath, err)
	}
	defer f.Close()

	var expDir pe.DataDirectory
	switch oh := f.OptionalHeader.(type) {
	case *pe.OptionalHeader64:
		expDir = oh.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_EXPORT]
	case *pe.OptionalHeader32:
		expDir = oh.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_EXPORT]
	default:
		t.Fatalf("unsupported PE optional header %T", f.OptionalHeader)
	}
	if expDir.VirtualAddress == 0 || expDir.Size == 0 {
		t.Fatalf("%s has no PE export directory", exePath)
	}

	var sec *pe.Section
	for _, s := range f.Sections {
		if expDir.VirtualAddress >= s.VirtualAddress && expDir.VirtualAddress < s.VirtualAddress+s.VirtualSize {
			sec = s
			break
		}
	}
	if sec == nil {
		t.Fatalf("export directory RVA %#x not in any section of %s", expDir.VirtualAddress, exePath)
	}
	secData, err := sec.Data()
	if err != nil {
		t.Fatalf("read export section: %v", err)
	}
	rvaOff := func(rva uint32) int {
		return int(rva - sec.VirtualAddress)
	}
	eo := rvaOff(expDir.VirtualAddress)
	numNames := binary.LittleEndian.Uint32(secData[eo+24 : eo+28])
	namesRVA := binary.LittleEndian.Uint32(secData[eo+32 : eo+36])
	no := rvaOff(namesRVA)

	var def strings.Builder
	def.WriteString("EXPORTS\n")
	for i := range numNames {
		nrva := binary.LittleEndian.Uint32(secData[no+int(i)*4 : no+int(i)*4+4])
		start := rvaOff(nrva)
		end := bytes.IndexByte(secData[start:], 0)
		if end > 0 {
			def.Write(secData[start : start+end])
			def.WriteByte('\n')
		}
	}
	defPath := filepath.Join(dir, "host.def")
	if err := os.WriteFile(defPath, []byte(def.String()), 0o644); err != nil {
		t.Fatalf("write %s: %v", defPath, err)
	}

	dlltool := filepath.Join(filepath.Dir(cc), "dlltool.exe")
	if _, err := os.Stat(dlltool); err != nil {
		var lerr error
		dlltool, lerr = exec.LookPath("dlltool")
		if lerr != nil {
			t.Skip("dlltool not found in PATH for Windows import library generation")
		}
	}
	libPath := filepath.Join(dir, "libhost.a")
	dtCmd := exec.Command(dlltool, "-D", filepath.Base(exePath), "-d", defPath, "-l", libPath)
	dtCmd.Dir = dir
	if out, err := dtCmd.CombinedOutput(); err != nil {
		t.Fatalf("dlltool failed: %v\n%s", err, out)
	}
	return libPath
}

const fullTestExtC = `
#include <math.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include "lua.h"
#include "lauxlib.h"

#ifdef _WIN32
#define TEST_EXPORT __declspec(dllexport)
#else
#define TEST_EXPORT LUAMOD_API
#endif

static int g_gc_count = 0;

static int ext_add(lua_State *L) {
    lua_Integer a = luaL_checkinteger(L, 1);
    lua_Integer b = luaL_checkinteger(L, 2);
    lua_pushinteger(L, a + b);
    return 1;
}

static int ext_mul_float(lua_State *L) {
    lua_Number a = luaL_checknumber(L, 1);
    lua_Number b = luaL_checknumber(L, 2);
    lua_pushnumber(L, a * b);
    return 1;
}

static int ext_reverse_bytes(lua_State *L) {
    size_t len = 0;
    const char *s = luaL_checklstring(L, 1, &len);
    char *buf = (char *)malloc(len + 1);
    for (size_t i = 0; i < len; i++) {
        buf[i] = s[len - 1 - i];
    }
    lua_pushlstring(L, buf, len);
    free(buf);
    return 1;
}

static int ext_fmt(lua_State *L) {
    const char *s = luaL_checkstring(L, 1);
    lua_Integer n = luaL_checkinteger(L, 2);
    lua_Number f = luaL_checknumber(L, 3);
    lua_pushfstring(L, "s=%s d=%d I=%I f=%f U=%U %%", s, (int)n, n, f, (unsigned long)0x1F600);
    return 1;
}

static int ext_raise_str(lua_State *L) {
    const char *msg = luaL_optstring(L, 1, "boom");
    return luaL_error(L, "cext-err: %s (%d)", msg, 42);
}

static int ext_raise_obj(lua_State *L) {
    luaL_checkany(L, 1);
    lua_pushvalue(L, 1);
    return lua_error(L);
}

static int ext_call_cb(lua_State *L) {
    luaL_checktype(L, 1, LUA_TFUNCTION);
    int nargs = lua_gettop(L) - 1;
    lua_call(L, nargs, LUA_MULTRET);
    return lua_gettop(L);
}

static int ext_pcall_cb(lua_State *L) {
    luaL_checktype(L, 1, LUA_TFUNCTION);
    int nargs = lua_gettop(L) - 1;
    int status = lua_pcall(L, nargs, LUA_MULTRET, 0);
    lua_pushboolean(L, status == LUA_OK);
    lua_insert(L, 1);
    return lua_gettop(L);
}

/* Closure with mutable upvalue */
static int counter_step(lua_State *L) {
    lua_Integer step = luaL_optinteger(L, 1, 1);
    lua_Integer cur = lua_tointeger(L, lua_upvalueindex(1));
    cur += step;
    lua_pushinteger(L, cur);
    lua_copy(L, -1, lua_upvalueindex(1));
    return 1;
}

static int ext_make_counter(lua_State *L) {
    lua_Integer init = luaL_optinteger(L, 1, 0);
    lua_pushinteger(L, init);
    lua_pushcclosure(L, counter_step, 1);
    return 1;
}

static int ext_same_light_cfunc(lua_State *L) {
    lua_pushcfunction(L, ext_add);
    lua_pushcfunction(L, ext_add);
    lua_pushboolean(L, lua_rawequal(L, -1, -2));
    lua_pushboolean(L, lua_tocfunction(L, -2) == ext_add);
    return 2;
}

/* Full userdata with 2 uservalues, metamethods, and __gc */
#define VEC_MT "moelua.test.Vec2"

typedef struct {
    double x;
    double y;
} Vec2;

static int vec_new(lua_State *L) {
    double x = luaL_checknumber(L, 1);
    double y = luaL_checknumber(L, 2);
    Vec2 *v = (Vec2 *)lua_newuserdatauv(L, sizeof(Vec2), 2);
    v->x = x;
    v->y = y;
    luaL_setmetatable(L, VEC_MT);
    if (!lua_isnoneornil(L, 3)) {
        lua_pushvalue(L, 3);
        lua_setiuservalue(L, -2, 1);
    }
    lua_pushinteger(L, 777);
    lua_setiuservalue(L, -2, 2);
    return 1;
}

static int vec_add(lua_State *L) {
    Vec2 *a = (Vec2 *)luaL_checkudata(L, 1, VEC_MT);
    Vec2 *b = (Vec2 *)luaL_checkudata(L, 2, VEC_MT);
    Vec2 *r = (Vec2 *)lua_newuserdatauv(L, sizeof(Vec2), 1);
    r->x = a->x + b->x;
    r->y = a->y + b->y;
    luaL_setmetatable(L, VEC_MT);
    return 1;
}

static int vec_eq(lua_State *L) {
    Vec2 *a = (Vec2 *)luaL_checkudata(L, 1, VEC_MT);
    Vec2 *b = (Vec2 *)luaL_checkudata(L, 2, VEC_MT);
    lua_pushboolean(L, a->x == b->x && a->y == b->y);
    return 1;
}

static int vec_len(lua_State *L) {
    Vec2 *a = (Vec2 *)luaL_checkudata(L, 1, VEC_MT);
    lua_pushnumber(L, sqrt(a->x * a->x + a->y * a->y));
    return 1;
}

static int vec_tostring(lua_State *L) {
    Vec2 *a = (Vec2 *)luaL_checkudata(L, 1, VEC_MT);
    lua_pushfstring(L, "Vec2(%f,%f)", a->x, a->y);
    return 1;
}

static int vec_get_tag(lua_State *L) {
    luaL_checkudata(L, 1, VEC_MT);
    int idx = (int)luaL_optinteger(L, 2, 1);
    int tp = lua_getiuservalue(L, 1, idx);
    lua_pushinteger(L, tp);
    return 2;
}

static int vec_xy(lua_State *L) {
    Vec2 *a = (Vec2 *)luaL_checkudata(L, 1, VEC_MT);
    lua_pushnumber(L, a->x);
    lua_pushnumber(L, a->y);
    return 2;
}

static int vec_rawlen(lua_State *L) {
    luaL_checkudata(L, 1, VEC_MT);
    lua_pushinteger(L, (lua_Integer)lua_rawlen(L, 1));
    return 1;
}

static int vec_gc(lua_State *L) {
    Vec2 *a = (Vec2 *)luaL_checkudata(L, 1, VEC_MT);
    if (a != NULL) {
        g_gc_count++;
    }
    return 0;
}

static int ext_gc_count(lua_State *L) {
    lua_pushinteger(L, g_gc_count);
    return 1;
}

/* Large luaL_Buffer exercising UBox + lua_toclose + lua_pushexternalstring + lua_closeslot */
static int ext_big_buffer(lua_State *L) {
    lua_Integer n = luaL_checkinteger(L, 1);
    const char *pat = luaL_checkstring(L, 2);
    luaL_Buffer b;
    luaL_buffinit(L, &b);
    for (lua_Integer i = 0; i < n; i++) {
        luaL_addstring(&b, pat);
    }
    luaL_pushresult(&b);
    return 1;
}

/* Table iteration + lua_arith + lua_compare + lua_concat + lua_stringtonumber */
static int ext_sum_table(lua_State *L) {
    luaL_checktype(L, 1, LUA_TTABLE);
    lua_Integer sum = 0;
    lua_pushnil(L);
    while (lua_next(L, 1) != 0) {
        if (lua_isinteger(L, -1)) {
            sum += lua_tointeger(L, -1);
        }
        lua_pop(L, 1);
    }
    lua_pushinteger(L, sum);
    return 1;
}

static int ext_arith_demo(lua_State *L) {
    lua_pushvalue(L, 1);
    lua_pushvalue(L, 2);
    lua_arith(L, LUA_OPADD);
    lua_pushvalue(L, 1);
    lua_pushvalue(L, 2);
    lua_arith(L, LUA_OPBXOR);
    lua_pushvalue(L, 1);
    lua_arith(L, LUA_OPUNM);
    return 3;
}

static int ext_load_and_dump(lua_State *L) {
    size_t len = 0;
    const char *code = luaL_checklstring(L, 1, &len);
    int st = luaL_loadbuffer(L, code, len, "=cext_chunk");
    if (st != LUA_OK) {
        return lua_error(L);
    }
    lua_call(L, 0, 1);
    return 1;
}

static int ext_str_to_num(lua_State *L) {
    const char *s = luaL_checkstring(L, 1);
    size_t n = lua_stringtonumber(L, s);
    if (n == 0) {
        lua_pushnil(L);
    }
    lua_pushinteger(L, (lua_Integer)n);
    return 2;
}

/* Stress GC mid-C-call to verify C virtual stack GC rooting */
static int ext_gc_root_stress(lua_State *L) {
    lua_createtable(L, 100, 0);
    for (int i = 1; i <= 100; i++) {
        lua_pushfstring(L, "item-%d", i);
        lua_rawseti(L, -2, i);
    }
    /* Force full GC while the newly created table only lives on our C stack! */
    lua_gc(L, LUA_GCCOLLECT);
    lua_gc(L, LUA_GCCOLLECT);
    /* Verify table survived intact */
    lua_rawgeti(L, -1, 50);
    return 1;
}

/* Light userdata NULL sentinel (cjson.null pattern) + rawgetp/rawsetp */
static int ext_null_check(lua_State *L) {
    static int marker = 123;
    lua_pushlightuserdata(L, NULL);
    lua_pushvalue(L, 1);
    int is_null = lua_rawequal(L, -1, -2);
    lua_pop(L, 2);

    lua_createtable(L, 0, 1);
    lua_pushstring(L, "secret");
    lua_rawsetp(L, -2, &marker);
    lua_rawgetp(L, -1, &marker);
    lua_pushboolean(L, is_null);
    return 2;
}

/* luaL_ref / luaL_unref + lua_getextraspace */
static int ext_ref_and_extra(lua_State *L) {
    luaL_checkany(L, 1);
    int r = luaL_ref(L, LUA_REGISTRYINDEX);
    void **extra = (void **)lua_getextraspace(L);
    *extra = (void *)(uintptr_t)0xCAFEBABE;
    lua_rawgeti(L, LUA_REGISTRYINDEX, r);
    luaL_unref(L, LUA_REGISTRYINDEX, r);
    lua_pushboolean(L, *(void **)lua_getextraspace(L) == (void *)(uintptr_t)0xCAFEBABE);
    return 2;
}

/* lua_newthread + lua_xmove + lua_resume */
static int ext_run_coro(lua_State *L) {
    luaL_checktype(L, 1, LUA_TFUNCTION);
    lua_State *co = lua_newthread(L);
    lua_pushvalue(L, 1);
    lua_pushinteger(L, 10);
    lua_xmove(L, co, 2);
    int nres = 0;
    int st = lua_resume(co, L, 1, &nres);
    if (st != LUA_YIELD || nres != 1) {
        return luaL_error(L, "expected yield with 1 result, got st=%d nres=%d", st, nres);
    }
    lua_xmove(co, L, 1); /* yielded value on L */
    lua_pushinteger(L, 5);
    lua_xmove(L, co, 1);
    st = lua_resume(co, L, 1, &nres);
    if (st != LUA_OK || nres != 1) {
        return luaL_error(L, "expected ok with 1 result, got st=%d nres=%d", st, nres);
    }
    lua_xmove(co, L, 1); /* final value on L */
    return 2;
}

/* luaL_traceback + luaL_where */
static int ext_traceback(lua_State *L) {
    luaL_where(L, 1);
    luaL_traceback(L, L, "trace-msg", 1);
    return 2;
}

/* Hold hundreds of lua_tolstring pointers across lua_next pops (OpenResty lua-cjson sort_keys pattern) */
static int ext_hold_keys_across_next(lua_State *L) {
    luaL_checktype(L, 1, LUA_TTABLE);
    const char *ptrs[300];
    size_t lens[300];
    int count = 0;
    lua_pushnil(L);
    while (lua_next(L, 1) != 0) {
        if (count < 300 && lua_type(L, -2) == LUA_TSTRING) {
            ptrs[count] = lua_tolstring(L, -2, &lens[count]);
            count++;
        }
        lua_pop(L, 1);
    }
    lua_Integer matched = 0;
    for (int i = 0; i < count; i++) {
        lua_pushlstring(L, ptrs[i], lens[i]);
        lua_rawget(L, 1);
        if (lua_isinteger(L, -1)) {
            matched++;
        }
        lua_pop(L, 1);
    }
    lua_pushinteger(L, matched);
    return 1;
}

/* Multi-value lua_concat helper (tests GC rooting across __concat metamethods) */
static int ext_concat_all(lua_State *L) {
    int n = lua_gettop(L);
    lua_concat(L, n);
    return 1;
}

/* Resume a coroutine that hits instruction limit / cancellation (pass pass_from=0 or 1) */
static int ext_resume_loop(lua_State *L) {
    luaL_checktype(L, 1, LUA_TFUNCTION);
    int pass_from = lua_toboolean(L, 2);
    lua_State *co = lua_newthread(L);
    lua_pushvalue(L, 1);
    lua_xmove(L, co, 1);
    int nres = 0;
    int st = lua_resume(co, pass_from ? L : NULL, 0, &nres);
    lua_pushinteger(L, st);
    return 1;
}

/* Allocate a full userdata of arbitrary byte size (tests WithMemoryLimit accounting) */
static int ext_alloc_ud(lua_State *L) {
    lua_Integer sz = luaL_checkinteger(L, 1);
    if (sz < 0) sz = 0;
    void *p = lua_newuserdatauv(L, (size_t)sz, 0);
    if (sz > 0) {
        ((unsigned char *)p)[0] = 0x5A;
        ((unsigned char *)p)[(size_t)sz - 1] = 0xA5;
    }
    return 1;
}

/* Test lua_setupvalue & lua_setlocal stack preservation when index does not exist */
static int ext_invalid_set_preserve_stack(lua_State *L) {
    luaL_checktype(L, 1, LUA_TFUNCTION);
    lua_pushliteral(L, "sentinel-upv");
    int top_before_upv = lua_gettop(L);
    const char *u = lua_setupvalue(L, 1, 99);
    int top_after_upv = lua_gettop(L);

    lua_Debug ar;
    int has_frame = lua_getstack(L, 1, &ar);
    lua_pushliteral(L, "sentinel-loc");
    int top_before_loc = lua_gettop(L);
    const char *loc = has_frame ? lua_setlocal(L, &ar, 99) : NULL;
    int top_after_loc = lua_gettop(L);

    lua_pushboolean(L, u == NULL && top_after_upv == top_before_upv);
    lua_pushboolean(L, loc == NULL && top_after_loc == top_before_loc);
    return 2;
}

/* Test coroutine inherits main thread LUA_EXTRASPACE bytes on lua_newthread */
static int ext_coro_extraspace(lua_State *L) {
    void **main_extra = (void **)lua_getextraspace(L);
    void *prev = *main_extra;
    void *marker = (void *)(uintptr_t)0xDEADBEEF;
    *main_extra = marker;

    lua_State *co = lua_newthread(L);
    void *co_val = *(void **)lua_getextraspace(co);
    *main_extra = prev;

    lua_pushboolean(L, co_val == marker);
    return 1;
}

/* Test lua_pushcclosure + lua_setfield rooting under memory pressure */
static int upv_reader(lua_State *L) {
    lua_pushvalue(L, lua_upvalueindex(1));
    lua_getfield(L, -1, "k");
    return 1;
}

static int ext_rooting_stress(lua_State *L) {
    lua_Integer n = luaL_checkinteger(L, 1);
    lua_createtable(L, 0, 4); /* target table at idx 2 */
    for (lua_Integer i = 1; i <= n; i++) {
        /* Build fresh collectable table + unique field name to exercise TryIntern + GC */
        lua_createtable(L, 0, 1);
        lua_pushfstring(L, "val_%I_%s", i, "payload_padding_0123456789abcdef");
        lua_setfield(L, -2, "k");
        /* Push closure capturing the freshly allocated table only on f.stack */
        lua_pushcclosure(L, upv_reader, 1);
        char fname[64];
        snprintf(fname, sizeof(fname), "fn_field_%lld", (long long)i);
        lua_setfield(L, 2, fname);
    }
    /* Verify the last stored closure and its captured table survived intact */
    char last[64];
    snprintf(last, sizeof(last), "fn_field_%lld", (long long)n);
    lua_getfield(L, 2, last);
    lua_call(L, 0, 1);
    return 1;
}

/* Test lua_call(co, ...) and lua_pcall(co, ...) executing on co rather than caller thread */
static int ext_return_cur_thread(lua_State *L) {
    lua_pushthread(L);
    return 1;
}

static int ext_call_on_coro(lua_State *L) {
    luaL_checktype(L, 1, LUA_TFUNCTION);
    int use_pcall = lua_toboolean(L, 2);
    lua_State *co = lua_newthread(L); /* co at stack top of L */
    lua_pushvalue(L, 1);
    lua_pushcfunction(L, ext_return_cur_thread);
    lua_xmove(L, co, 2); /* co stack: fn, ext_return_cur_thread */
    if (use_pcall) {
        int st = lua_pcall(co, 1, 2, 0);
        if (st != LUA_OK) {
            lua_xmove(co, L, 1);
            return lua_error(L);
        }
    } else {
        lua_call(co, 1, 2);
    }
    lua_xmove(co, L, 2); /* running_th, c_th on L */
    /* Stack on L has: ..., co, running_th, c_th */
    int eq_lua = lua_rawequal(L, -3, -2);
    int eq_c   = lua_rawequal(L, -3, -1);
    lua_pushboolean(L, eq_lua);
    lua_pushboolean(L, eq_c);
    return 2;
}

/* Create a coroutine, leave a large C userdata + self cycle on its base frame, and abandon it */
static int ext_spawn_and_abandon_coro(lua_State *L) {
    lua_Integer sz = luaL_checkinteger(L, 1);
    lua_State *co = lua_newthread(L);
    /* Push large userdata + self-referential table onto co's persistent base frame */
    lua_newuserdatauv(co, (size_t)sz, 0);
    lua_createtable(co, 0, 1);
    lua_pushthread(co);
    lua_setfield(co, -2, "self");
    /* Discard co from L's stack so co becomes unreachable after return */
    lua_pop(L, 1);
    return 0;
}

/* Test lua_closethread / lua_resetthread resetting stack + making coroutine resumable again */
static int ext_reset_and_reuse_coro(lua_State *L) {
    luaL_checktype(L, 1, LUA_TFUNCTION);
    luaL_checktype(L, 2, LUA_TFUNCTION);
    lua_State *co = lua_newthread(L);
    /* Run fn1, which yields leaving values on co's stack */
    lua_pushvalue(L, 1);
    lua_xmove(L, co, 1);
    int nres = 0;
    int st = lua_resume(co, L, 0, &nres);
    if (st != LUA_YIELD) {
        return luaL_error(L, "expected LUA_YIELD, got %d", st);
    }
    /* Reset co: must clear co's C stack and return LUA_OK */
    int rst = lua_closethread(co, L);
    if (rst != LUA_OK || lua_gettop(co) != 0) {
        return luaL_error(L, "expected LUA_OK & top=0 after reset, got rst=%d top=%d", rst, lua_gettop(co));
    }
    /* Reuse co with fn2 */
    lua_pushvalue(L, 2);
    lua_xmove(L, co, 1);
    st = lua_resume(co, L, 0, &nres);
    if (st != LUA_OK || nres != 1) {
        return luaL_error(L, "expected LUA_OK after reuse, got st=%d nres=%d", st, nres);
    }
    lua_xmove(co, L, 1);
    return 1;
}

/* Test lua_load protecting a lua_Reader that pushes scratch values and raises a Lua error */
static const char *failing_reader(lua_State *L, void *ud, size_t *sz) {
    int *step = (int *)ud;
    if (*step == 0) {
        *step = 1;
        *sz = 7;
        return "return ";
    }
    lua_pushliteral(L, "scratch-1");
    lua_pushinteger(L, 99);
    luaL_error(L, "reader-boom");
    return NULL;
}

static int ext_load_failing_reader(lua_State *L) {
    int before = lua_gettop(L);
    int step = 0;
    int st = lua_load(L, failing_reader, &step, "=failing_reader", "t");
    if (lua_gettop(L) != before + 1) {
        return luaL_error(L, "expected top=%d after failing lua_load, got %d", before + 1, lua_gettop(L));
    }
    lua_pushinteger(L, st);
    lua_insert(L, -2);
    return 2; /* status, err_msg */
}

/* Test lua_setwarnf capturing VM warn() and __gc warnings */
typedef struct {
    char buf[512];
    size_t len;
} warn_cap_t;

static warn_cap_t g_warn_cap;

static void test_warn_cb(void *ud, const char *msg, int tocont) {
    warn_cap_t *c = (warn_cap_t *)ud;
    size_t mlen = strlen(msg);
    if (c->len + mlen + 2 < sizeof(c->buf)) {
        memcpy(c->buf + c->len, msg, mlen);
        c->len += mlen;
        if (!tocont) {
            c->buf[c->len++] = '|';
        }
        c->buf[c->len] = '\0';
    }
}

static int ext_install_warnf(lua_State *L) {
    int enable = lua_toboolean(L, 1);
    if (enable) {
        memset(&g_warn_cap, 0, sizeof(g_warn_cap));
        lua_setwarnf(L, test_warn_cb, &g_warn_cap);
    } else {
        lua_setwarnf(L, NULL, NULL);
    }
    return 0;
}

static int ext_get_warn_buf(lua_State *L) {
    lua_pushlstring(L, g_warn_cap.buf, g_warn_cap.len);
    return 1;
}

/* Test shared lua_setallocf/lua_getallocf across main thread & coroutines (including luaL_Buffer resizebox) */
typedef struct {
    int alloc_calls;
    int free_calls;
} counting_alloc_t;

static void *counting_alloc(void *ud, void *ptr, size_t osize, size_t nsize) {
    counting_alloc_t *ca = (counting_alloc_t *)ud;
    (void)osize;
    if (nsize == 0) {
        if (ptr != NULL) {
            ca->free_calls++;
            free(ptr);
        }
        return NULL;
    }
    ca->alloc_calls++;
    return realloc(ptr, nsize);
}

static int ext_test_shared_allocf(lua_State *L) {
    void *orig_ud = NULL;
    lua_Alloc orig_fn = lua_getallocf(L, &orig_ud);

    /* Create a coroutine BEFORE lua_setallocf */
    lua_State *co_before = lua_newthread(L);
    counting_alloc_t ca = {0, 0};
    lua_setallocf(L, counting_alloc, &ca);

    /* Create a coroutine AFTER lua_setallocf */
    lua_State *co_after = lua_newthread(L);

    void *ud1 = NULL, *ud2 = NULL;
    lua_Alloc f1 = lua_getallocf(co_before, &ud1);
    lua_Alloc f2 = lua_getallocf(co_after, &ud2);
    if (f1 != counting_alloc || ud1 != &ca || f2 != counting_alloc || ud2 != &ca) {
        lua_setallocf(L, orig_fn, orig_ud);
        return luaL_error(L, "coroutine lua_getallocf did not observe state allocator");
    }

    /* Exercise luaL_Buffer (resizebox/boxgc) on co_after so allocations & frees go through counting_alloc */
    luaL_Buffer b;
    luaL_buffinit(co_after, &b);
    for (int i = 0; i < 64; i++) {
        luaL_addlstring(&b, "0123456789abcdef0123456789abcdef", 32);
    }
    luaL_pushresult(&b);
    lua_pop(co_after, 1);

    /* Restore original allocator before returning (ca is stack-allocated) */
    lua_setallocf(L, orig_fn, orig_ud);
    lua_pushinteger(L, ca.alloc_calls);
    lua_pushinteger(L, ca.free_calls);
    return 2;
}

/* Test lua_load preserving explicitly empty mode "" and invalid mode "x" */
static int ext_load_with_mode(lua_State *L) {
    size_t slen = 0;
    const char *src = luaL_checklstring(L, 1, &slen);
    const char *mode = lua_isnil(L, 2) ? NULL : luaL_checkstring(L, 2);
    int st = luaL_loadbufferx(L, src, slen, "=mode_test", mode);
    lua_pushinteger(L, st);
    lua_insert(L, -2);
    return 2;
}

/* Test lua_sethook inheritance across lua_newthread and Lua coroutine.create */
static int g_hook_hits = 0;
static lua_State *g_last_hook_L = NULL;

static void test_count_hook(lua_State *L, lua_Debug *ar) {
    (void)ar;
    g_hook_hits++;
    g_last_hook_L = L;
}

static int ext_test_hook_inheritance(lua_State *L) {
    luaL_checktype(L, 1, LUA_TFUNCTION); /* fn to run inside coroutines */
    g_hook_hits = 0;
    g_last_hook_L = NULL;
    lua_sethook(L, test_count_hook, LUA_MASKCOUNT, 5);

    /* 1. C lua_newthread inherits hook/mask/count */
    lua_State *co = lua_newthread(L);
    if (lua_gethook(co) != test_count_hook || lua_gethookmask(co) != LUA_MASKCOUNT || lua_gethookcount(co) != 5) {
        lua_sethook(L, NULL, 0, 0);
        return luaL_error(L, "lua_newthread did not inherit C hook (mask=%d count=%d)", lua_gethookmask(co), lua_gethookcount(co));
    }

    lua_pushvalue(L, 1);
    lua_xmove(L, co, 1);
    int nres = 0;
    int st = lua_resume(co, L, 0, &nres);
    int hits_c = g_hook_hits;
    int matched_co = (g_last_hook_L == co) ? 1 : 0;
    if (st != LUA_OK) {
        lua_sethook(L, NULL, 0, 0);
        return luaL_error(L, "resume co failed: %d", st);
    }

    /* 2. Check Lua-created coroutine passed as arg 2 (if supplied) */
    int lua_co_inherited = 0;
    int hits_lua = 0;
    if (lua_isthread(L, 2)) {
        lua_State *lco = lua_tothread(L, 2);
        lua_co_inherited = (lua_gethook(lco) == test_count_hook && lua_gethookmask(lco) == LUA_MASKCOUNT && lua_gethookcount(lco) == 5) ? 1 : 0;
        g_hook_hits = 0;
        g_last_hook_L = NULL;
        st = lua_resume(lco, L, 0, &nres);
        hits_lua = (st == LUA_OK && g_last_hook_L == lco) ? g_hook_hits : -1;
    }

    lua_sethook(L, NULL, 0, 0);
    lua_pushinteger(L, hits_c);
    lua_pushboolean(L, matched_co);
    lua_pushboolean(L, lua_co_inherited);
    lua_pushinteger(L, hits_lua);
    return 4;
}

static int ext_install_count_hook(lua_State *L) {
    if (lua_toboolean(L, 1)) {
        lua_sethook(L, test_count_hook, LUA_MASKCOUNT, 5);
    } else {
        lua_sethook(L, NULL, 0, 0);
    }
    return 0;
}

static int ext_inspect_hook(lua_State *L) {
    lua_State *th = lua_isthread(L, 1) ? lua_tothread(L, 1) : L;
    lua_pushboolean(L, lua_gethook(th) != NULL);
    lua_pushinteger(L, lua_gethookmask(th));
    lua_pushinteger(L, lua_gethookcount(th));
    return 3;
}

static const luaL_Reg vec_methods[] = {
    {"__add", vec_add},
    {"__eq", vec_eq},
    {"__len", vec_len},
    {"__tostring", vec_tostring},
    {"__gc", vec_gc},
    {"tag", vec_get_tag},
    {"xy", vec_xy},
    {"rawlen", vec_rawlen},
    {NULL, NULL}
};

static const luaL_Reg ext_funcs[] = {
    {"add", ext_add},
    {"mul_float", ext_mul_float},
    {"reverse_bytes", ext_reverse_bytes},
    {"fmt", ext_fmt},
    {"raise_str", ext_raise_str},
    {"raise_obj", ext_raise_obj},
    {"call_cb", ext_call_cb},
    {"pcall_cb", ext_pcall_cb},
    {"make_counter", ext_make_counter},
    {"same_light_cfunc", ext_same_light_cfunc},
    {"vec", vec_new},
    {"gc_count", ext_gc_count},
    {"big_buffer", ext_big_buffer},
    {"sum_table", ext_sum_table},
    {"arith_demo", ext_arith_demo},
    {"load_and_dump", ext_load_and_dump},
    {"str_to_num", ext_str_to_num},
    {"gc_root_stress", ext_gc_root_stress},
    {"null_check", ext_null_check},
    {"ref_and_extra", ext_ref_and_extra},
    {"run_coro", ext_run_coro},
    {"traceback", ext_traceback},
    {"hold_keys", ext_hold_keys_across_next},
    {"concat_all", ext_concat_all},
    {"resume_loop", ext_resume_loop},
    {"alloc_ud", ext_alloc_ud},
    {"invalid_set_preserve_stack", ext_invalid_set_preserve_stack},
    {"coro_extraspace", ext_coro_extraspace},
    {"rooting_stress", ext_rooting_stress},
    {"call_on_coro", ext_call_on_coro},
    {"spawn_and_abandon_coro", ext_spawn_and_abandon_coro},
    {"reset_and_reuse_coro", ext_reset_and_reuse_coro},
    {"load_failing_reader", ext_load_failing_reader},
    {"install_warnf", ext_install_warnf},
    {"get_warn_buf", ext_get_warn_buf},
    {"test_shared_allocf", ext_test_shared_allocf},
    {"load_with_mode", ext_load_with_mode},
    {"test_hook_inheritance", ext_test_hook_inheritance},
    {"install_count_hook", ext_install_count_hook},
    {"inspect_hook", ext_inspect_hook},
    {NULL, NULL}
};

TEST_EXPORT int luaopen_testext(lua_State *L) {
    if (luaL_newmetatable(L, VEC_MT)) {
        luaL_setfuncs(L, vec_methods, 0);
        lua_pushvalue(L, -1);
        lua_setfield(L, -2, "__index");
    }
    lua_pop(L, 1);

    luaL_newlib(L, ext_funcs);
    lua_pushlightuserdata(L, NULL);
    lua_setfield(L, -2, "null");
    return 1;
}

/* Submodule for searcher_Croot test */
static int sub_ping(lua_State *L) {
    lua_pushliteral(L, "pong-from-sub");
    return 1;
}

TEST_EXPORT int luaopen_testext_sub(lua_State *L) {
    static const luaL_Reg sub_funcs[] = {
        {"ping", sub_ping},
        {NULL, NULL}
    };
    luaL_newlib(L, sub_funcs);
    return 1;
}
`

func TestCExtComprehensive(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	extPath := compileCExt(t, dir, "testext", fullTestExtC)

	s := moelua.New()
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("cext.Enable failed: %v", err)
	}
	// Idempotent second Enable call.
	if err := cext.Enable(s); err != nil {
		t.Fatalf("second cext.Enable failed: %v", err)
	}

	cpath := filepath.Join(dir, "?"+extSuffix())
	s.SetGlobal("TEST_CPATH", s.String(cpath))
	s.SetGlobal("TEST_EXT_PATH", s.String(extPath))

	script := `
package.cpath = TEST_CPATH

-- 1. require via package.cpath
local m = require("testext")
assert(m.add(19, 23) == 42)
assert(math.abs(m.mul_float(2.5, 4.0) - 10.0) < 1e-12)

-- Embedded NUL bytes in string
local rev = m.reverse_bytes("a\0b\0c")
assert(#rev == 5 and rev == "c\0b\0a")

-- lua_pushfstring specifiers
local fs = m.fmt("hi", -7, 3.5)
assert(fs == "s=hi d=-7 I=-7 f=3.5 U=\xF0\x9F\x98\x80 %", "got: " .. fs)

-- 2. searcher_Croot (dotted submodule in root shared library)
local sub = require("testext.sub")
assert(sub.ping() == "pong-from-sub")

-- 3. package.loadlib
local fn = assert(package.loadlib(TEST_EXT_PATH, "luaopen_testext_sub"))
assert(fn().ping() == "pong-from-sub")
assert(package.loadlib(TEST_EXT_PATH, "*") == true)
local f2, err2, where2 = package.loadlib(TEST_EXT_PATH, "nonexistent_sym_xyz")
assert(f2 == nil and type(err2) == "string" and where2 == "init")
local f3, err3, where3 = package.loadlib(TEST_EXT_PATH .. ".missing", "luaopen_x")
assert(f3 == nil and type(err3) == "string" and where3 == "open")

-- 4. lua_error / luaL_error + deep reentrant Lua -> C -> Lua -> C -> lua_error
local ok, err = pcall(m.raise_str, "kaboom")
assert(not ok and err:find("cext-err: kaboom (42)", 1, true), "got: " .. tostring(err))

local errTbl = { code = 503, tag = "custom" }
local okObj, gotObj = pcall(m.raise_obj, errTbl)
assert(not okObj and gotObj == errTbl)

-- Reentrant caught by inner Lua pcall
local r1 = m.call_cb(function(x)
    local okIn, errIn = pcall(function()
        return m.call_cb(function()
            m.raise_str("inner")
        end)
    end)
    assert(not okIn and errIn:find("inner", 1, true))
    return x * 2
end, 21)
assert(r1 == 42)

-- Reentrant uncaught propagating through outer C frame to outer pcall
local okDeep, errDeep = pcall(function()
    return m.call_cb(function()
        return m.call_cb(function()
            m.raise_obj(errTbl)
        end)
    end)
end)
assert(not okDeep and errDeep == errTbl)

-- C-side lua_pcall catching errors
local pok, perr = m.pcall_cb(function() error("lua-boom") end)
assert(pok == false and perr:find("lua-boom", 1, true))
local pok2, a, b = m.pcall_cb(function(x, y) return x + 1, y + 2 end, 10, 20)
assert(pok2 == true and a == 11 and b == 22)

-- 5. C closures + mutable upvalues + debug.getupvalue + light C function equality
local c = m.make_counter(100)
assert(c() == 101)
assert(c(5) == 106)
local uname, uval = debug.getupvalue(c, 1)
assert(uname == "" and uval == 106)
debug.setupvalue(c, 1, 200)
assert(c(1) == 201)

local sameEq, samePtr = m.same_light_cfunc()
assert(sameEq == true and samePtr == true)

-- 6. Full userdata + uservalues + metamethods + __gc
do
    local v1 = m.vec(3, 4, "hello-uv")
    local v2 = m.vec(1, 2)
    local v3 = v1 + v2
    local x, y = v3:xy()
    assert(x == 4 and y == 6)
    assert(v3 == m.vec(4, 6))
    assert(math.abs(#v1 - 5.0) < 1e-12)
    assert(tostring(v1) == "Vec2(3.0,4.0)", "got: " .. tostring(v1))
    assert(v1:rawlen() == 16)
    local uv1, tp1 = v1:tag(1)
    local uv2, tp2 = v1:tag(2)
    local uv3, tp3 = v1:tag(3)
    assert(uv1 == "hello-uv" and tp1 == 4) -- LUA_TSTRING
    assert(uv2 == 777 and tp2 == 3)        -- LUA_TNUMBER
    assert(uv3 == nil and tp3 == -1)       -- LUA_TNONE
end
collectgarbage("collect")
collectgarbage("collect")
assert(m.gc_count() >= 4, "expected __gc to run for Vec2 instances, got " .. m.gc_count())

-- 7. Large luaL_Buffer (> 100 KB, exercises UBox + lua_toclose + lua_pushexternalstring + lua_closeslot)
local big = m.big_buffer(20000, "abcdef")
assert(#big == 120000)
assert(big:sub(1, 12) == "abcdefabcdef")
assert(big:sub(-6) == "abcdef")

-- 8. lua_next, lua_arith, luaL_loadbuffer, lua_stringtonumber
assert(m.sum_table({ a = 10, b = 20, c = "skip", [1] = 12 }) == 42)
local addR, xorR, unmR = m.arith_demo(10, 3)
assert(addR == 13 and xorR == 9 and unmR == -10)
assert(m.load_and_dump("return 6 * 7") == 42)
local n1, sz1 = m.str_to_num("  0x2a  ")
assert(n1 == 42 and math.type(n1) == "integer" and sz1 == 9)
local n2, sz2 = m.str_to_num("notanumber")
assert(n2 == nil and sz2 == 0)

-- 9. GC rooting of values living only on the C virtual stack
assert(m.gc_root_stress() == "item-50")

-- 10. Light userdata NULL sentinel (cjson.null pattern) + rawgetp/rawsetp
assert(type(m.null) == "userdata" and m.null ~= nil and m.null == m.null)
local secret, isNull = m.null_check(m.null)
assert(secret == "secret" and isNull == true)
local _, isNotNull = m.null_check({})
assert(isNotNull == false)

-- 11. luaL_ref/luaL_unref + lua_getextraspace
local refVal, extraOK = m.ref_and_extra("pinned-value")
assert(refVal == "pinned-value" and extraOK == true)

-- 12. lua_newthread + lua_xmove + lua_resume
local yv, fv = m.run_coro(function(a)
    local b = coroutine.yield(a + 1)
    return a + b
end)
assert(yv == 11 and fv == 15)

-- 13. luaL_where + luaL_traceback
local whereStr, tbStr = m.traceback()
assert(type(whereStr) == "string" and #whereStr > 0)
assert(tbStr:find("trace-msg", 1, true))

-- 14. Holding 300 lua_tolstring pointers across lua_next pops (lua-cjson sort_keys pattern)
local bigMap = {}
for i = 1, 300 do bigMap["k" .. i] = i end
assert(m.hold_keys(bigMap) == 300)

return "ALL_OK"
`
	res, err := s.DoStringNamed("=test_cext.lua", script)
	if err != nil {
		t.Fatalf("Lua test script failed: %v", err)
	}
	if len(res) != 1 {
		t.Fatalf("expected 1 return value, got %d", len(res))
	}
	if got, ok := s.ToString(res[0]); !ok || got != "ALL_OK" {
		t.Fatalf("expected ALL_OK, got %q (ok=%v)", got, ok)
	}
}

func TestCExtPreloadAndLoadLibGoAPI(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	extPath := compileCExt(t, dir, "testext", fullTestExtC)

	s := moelua.New()
	defer s.Close()
	if err := cext.PreloadLib(s, "myext", extPath, "luaopen_testext"); err != nil {
		t.Fatalf("PreloadLib: %v", err)
	}
	res, err := s.DoString(`local m = require("myext"); return m.add(100, 23)`)
	if err != nil {
		t.Fatalf("DoString: %v", err)
	}
	if iv, ok := res[0].ToInt(); !ok || iv != 123 {
		t.Fatalf("expected 123, got %v", res[0])
	}

	fn, err := cext.LoadLib(s, extPath, "luaopen_testext_sub")
	if err != nil {
		t.Fatalf("LoadLib: %v", err)
	}
	subRes, err := s.Call1(fn)
	if err != nil {
		t.Fatalf("Call1: %v", err)
	}
	tbl := s.TableOf(subRes)
	pingRes, err := s.Call1(tbl.GetString("ping"))
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	if str, _ := s.ToString(pingRes); str != "pong-from-sub" {
		t.Fatalf("expected pong-from-sub, got %q", str)
	}
}

func TestCExtConcurrentStates(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	extPath := compileCExt(t, dir, "testext", fullTestExtC)
	cpath := filepath.Join(dir, "?"+extSuffix())

	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for id := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			s := moelua.New()
			defer s.Close()
			if err := cext.Enable(s); err != nil {
				errs <- err
				return
			}
			s.SetGlobal("CP", s.String(cpath))
			s.SetGlobal("WID", moelua.Int(int64(workerID)))
			res, err := s.DoString(`
				package.cpath = CP
				local m = require("testext")
				local c = m.make_counter(WID * 100)
				local sum = 0
				for i = 1, 50 do
					sum = sum + m.add(c(1), i)
					local v = m.vec(i, WID)
					assert(v == m.vec(i, WID))
				end
				assert(m.gc_root_stress() == "item-50")
				local buf = m.big_buffer(300, "xy")
				assert(#buf == 600)
				return sum
			`)
			if err != nil {
				errs <- fmt.Errorf("worker %d: %w", workerID, err)
				return
			}
			if len(res) != 1 {
				errs <- fmt.Errorf("worker %d: unexpected result count %d", workerID, len(res))
				return
			}
		}(id)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	_ = extPath
}

func TestCExtUncatchableCancellationThroughPCall(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "testext", fullTestExtC)
	cpath := filepath.Join(dir, "?"+extSuffix())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := moelua.New(moelua.WithContext(ctx), moelua.WithInstructionLimit(50_000))
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("cext.Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(cpath))
	_, err := s.DoString(`
		package.cpath = CP
		local m = require("testext")
		local ok, e = m.pcall_cb(function()
			while true do end
		end)
		return ok, e
	`)
	if !errors.Is(err, moelua.ErrInstructionLimit) {
		t.Fatalf("expected ErrInstructionLimit to bypass C lua_pcall, got: %v", err)
	}
}

func TestCExtIgnoreMarkFallback(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	src := `
#include "lua.h"
#include "lauxlib.h"
#ifdef _WIN32
#define TEST_EXPORT __declspec(dllexport)
#else
#define TEST_EXPORT LUAMOD_API
#endif
static int hi(lua_State *L) { lua_pushliteral(L, "v2-ok"); return 1; }
TEST_EXPORT int luaopen_v2(lua_State *L) {
    static const luaL_Reg f[] = {{"hi", hi}, {NULL, NULL}};
    luaL_newlib(L, f);
    return 1;
}
`
	_ = compileCExt(t, dir, "mod-v2", src)
	s := moelua.New()
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("cext.Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`package.cpath = CP; return require("mod-v2").hi()`)
	if err != nil {
		t.Fatalf("require mod-v2 failed: %v", err)
	}
	if str, _ := s.ToString(res[0]); str != "v2-ok" {
		t.Fatalf("expected v2-ok, got %q", str)
	}
}

func TestCExtJITCompatibility(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "testext", fullTestExtC)

	s := moelua.New(moelua.WithJIT())
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("cext.Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("testext")
		local function loop(n)
			local total = 0
			for i = 1, n do
				total = total + m.add(i, 1)
			end
			return total
		end
		return loop(2000)
	`)
	if err != nil {
		t.Fatalf("JIT + CExt failed: %v", err)
	}
	// sum_{i=1..2000} (i+1) = 2000*2001/2 + 2000 = 2003000
	if iv, ok := res[0].ToInt(); !ok || iv != 2003000 {
		t.Fatalf("expected 2003000, got %v", res[0])
	}
}

func TestCExtCheckStringArgError(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "testext", fullTestExtC)
	s := moelua.New()
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	_, err := s.DoString(`package.cpath = CP; local m = require("testext"); m.add("bad", 1)`)
	if err == nil || !strings.Contains(err.Error(), "bad argument #1") {
		t.Fatalf("expected luaL_argerror message, got: %v", err)
	}
}

func TestLua55SourcesMatchSubmodule(t *testing.T) {
	subDir := filepath.Join("..", "..", "third_party", "lua")
	if _, err := os.Stat(filepath.Join(subDir, "lua.h")); err != nil {
		t.Skip("third_party/lua submodule not initialized")
	}
	normLF := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")) }
	for _, name := range []string{"lprefix.h", "luaconf.h", "lua.h", "lauxlib.h", "llimits.h"} {
		want, err := os.ReadFile(filepath.Join(subDir, name))
		if err != nil {
			t.Fatalf("read submodule %s: %v", name, err)
		}
		got, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read vendored %s: %v", name, err)
		}
		if !bytes.Equal(normLF(got), normLF(want)) {
			t.Fatalf("contrib/cext/%s diverged from third_party/lua/%s", name, name)
		}
	}
	wantAux, err := os.ReadFile(filepath.Join(subDir, "lauxlib.c"))
	if err != nil {
		t.Fatalf("read submodule lauxlib.c: %v", err)
	}
	gotAux, err := os.ReadFile("lauxlib.c")
	if err != nil {
		t.Fatalf("read vendored lauxlib.c: %v", err)
	}
	const buildHeader = "//go:build cgo && !nocext\n\n"
	gotNorm := normLF(gotAux)
	if !bytes.HasPrefix(gotNorm, []byte(buildHeader)) || !bytes.Equal(gotNorm[len(buildHeader):], normLF(wantAux)) {
		t.Fatalf("contrib/cext/lauxlib.c diverged from third_party/lua/lauxlib.c")
	}
}

func TestCExtConcatGCRooting(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "testext", fullTestExtC)

	s := moelua.New()
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("testext")
		local mt = {
			__concat = function(a, b)
				-- Aggressively trigger full GC while earlier lua_concat operands are still pending.
				collectgarbage("collect")
				collectgarbage("collect")
				local sa = type(a) == "table" and a.v or tostring(a)
				local sb = type(b) == "table" and b.v or tostring(b)
				return setmetatable({ v = sa .. ":" .. sb }, getmetatable(a) or getmetatable(b))
			end
		}
		local function box(x) return setmetatable({ v = x }, mt) end
		-- Pass freshly constructed tables with no other references besides the C call stack.
		local out = m.concat_all(box("A" .. string.rep("1", 128)), box("B" .. string.rep("2", 128)), box("C" .. string.rep("3", 128)), box("D" .. string.rep("4", 128)))
		return out.v
	`)
	if err != nil {
		t.Fatalf("concat GC rooting test failed: %v", err)
	}
	want := "A" + strings.Repeat("1", 128) + ":" + "B" + strings.Repeat("2", 128) + ":" + "C" + strings.Repeat("3", 128) + ":" + "D" + strings.Repeat("4", 128)
	if got, ok := s.ToString(res[0]); !ok || got != want {
		t.Fatalf("concat result mismatch: got len=%d, want len=%d", len(got), len(want))
	}
}

func TestCExtResumeCancellationPropagates(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "testext", fullTestExtC)
	cpath := filepath.Join(dir, "?"+extSuffix())

	for _, passFrom := range []bool{true, false} {
		t.Run(fmt.Sprintf("passFrom=%v", passFrom), func(t *testing.T) {
			s := moelua.New(moelua.WithInstructionLimit(50_000))
			defer s.Close()
			if err := cext.Enable(s); err != nil {
				t.Fatalf("Enable: %v", err)
			}
			s.SetGlobal("CP", s.String(cpath))
			s.SetGlobal("PASS_FROM", moelua.Bool(passFrom))
			_, err := s.DoString(`
				package.cpath = CP
				local m = require("testext")
				return m.resume_loop(function()
					while true do end
				end, PASS_FROM)
			`)
			if !errors.Is(err, moelua.ErrInstructionLimit) {
				t.Fatalf("expected ErrInstructionLimit from lua_resume, got: %v", err)
			}
		})
	}
}

func TestCExtUserdataMemoryLimit(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "testext", fullTestExtC)
	cpath := filepath.Join(dir, "?"+extSuffix())

	// State memory budget is 2 MiB; allocating a 4 MiB C userdata must fail cleanly,
	// while repeated 128 KiB allocations with GC must stay within budget as freed payloads
	// release their charge.
	s := moelua.New(moelua.WithMemoryLimit(2 << 20))
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(cpath))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("testext")

		-- 4 MiB payload exceeds 2 MiB State limit.
		local okBig, errBig = pcall(m.alloc_ud, 4 * 1024 * 1024)
		assert(not okBig, "expected oversized C userdata allocation to fail under WithMemoryLimit")

		-- 64 iterations * 128 KiB = 8 MiB cumulative > 2 MiB limit; must succeed as GC reclaims payloads.
		for i = 1, 64 do
			local u = m.alloc_ud(128 * 1024)
			assert(type(u) == "userdata")
			if i % 4 == 0 then
				collectgarbage("collect")
			end
		end
		collectgarbage("collect")
		return "MEM_OK"
	`)
	if err != nil {
		t.Fatalf("userdata memory limit test failed: %v", err)
	}
	if got, _ := s.ToString(res[0]); got != "MEM_OK" {
		t.Fatalf("expected MEM_OK, got %q", got)
	}
}

func TestCExtTemplateCloneIsolation(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	extPath := compileCExt(t, dir, "testext", fullTestExtC)
	cpath := filepath.Join(dir, "?"+extSuffix())

	// Enable + PreloadLib inside NewTemplate setup must clone cleanly into isolated States.
	tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
		if err := cext.Enable(s); err != nil {
			return err
		}
		if err := cext.PreloadLib(s, "preloaded_ext", extPath, "luaopen_testext"); err != nil {
			return err
		}
		s.SetGlobal("CP", s.String(cpath))
		return nil
	})
	if err != nil {
		t.Fatalf("NewTemplate with cext.Enable/PreloadLib failed: %v", err)
	}

	s1 := tmpl.NewState()
	defer s1.Close()
	s2 := tmpl.NewState()
	defer s2.Close()

	for idx, st := range []*moelua.State{s1, s2} {
		st.SetGlobal("SEED", moelua.Int(int64((idx + 1) * 100)))
		res, err := st.DoString(`
			package.cpath = CP
			local m1 = require("testext")
			local m2 = require("preloaded_ext")
			local c = m1.make_counter(SEED)
			return m2.add(c(7), 3)
		`)
		if err != nil {
			t.Fatalf("clone %d failed: %v", idx+1, err)
		}
		want := int64((idx+1)*100 + 10)
		if iv, ok := res[0].ToInt(); !ok || iv != want {
			t.Fatalf("clone %d: expected %d, got %v", idx+1, want, res[0])
		}
	}

	// Eagerly loading a C module during NewTemplate setup creates live C closures/userdata
	// that cannot be shallow-cloned; NewTemplate must reject it cleanly.
	_, err = moelua.NewTemplate(func(s *moelua.State) error {
		if err := cext.Enable(s); err != nil {
			return err
		}
		s.SetGlobal("CP", s.String(cpath))
		_, err := s.DoString(`package.cpath = CP; _G.live = require("testext")`)
		return err
	})
	if err == nil {
		t.Fatalf("expected NewTemplate to reject setup that eagerly loaded live C extension objects")
	}
}

func TestCExtSetUpvalueLocalAndExtraSpace(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "testext", fullTestExtC)

	s := moelua.New()
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("testext")
		local x = 1
		local fn = function() return x end
		local okUpv, okLoc = m.invalid_set_preserve_stack(fn)
		assert(okUpv == true, "lua_setupvalue popped stack on invalid index")
		assert(okLoc == true, "lua_setlocal popped stack on invalid index")
		assert(m.coro_extraspace() == true, "coroutine did not inherit main thread LUA_EXTRASPACE")
		return "OK"
	`)
	if err != nil {
		t.Fatalf("stack preservation / extraspace test failed: %v", err)
	}
	if got, _ := s.ToString(res[0]); got != "OK" {
		t.Fatalf("expected OK, got %q", got)
	}
}

func TestCExtUpvalueAndSetFieldGCRooting(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "testext", fullTestExtC)

	// Tight memory budget forces emergency GC inside lua_pushcclosure and lua_setfield.
	s := moelua.New(moelua.WithMemoryLimit(1 << 20))
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("testext")
		-- Generate garbage to bring usage close to memory limit, then stress C closure + setfield rooting.
		local last
		for round = 1, 20 do
			last = m.rooting_stress(40)
		end
		return last
	`)
	if err != nil {
		t.Fatalf("upvalue/setfield GC rooting stress failed: %v", err)
	}
	if got, _ := s.ToString(res[0]); got != "val_40_payload_padding_0123456789abcdef" {
		t.Fatalf("unexpected stress result: %q", got)
	}
}

func TestCExtCallOnCoroutineThread(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "testext", fullTestExtC)

	s := moelua.New()
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("testext")
		local probe = function(getCThread)
			local r, isMain = coroutine.running()
			assert(not isMain, "expected non-main coroutine from coroutine.running()")
			return r, getCThread()
		end
		local eqLua1, eqC1 = m.call_on_coro(probe, false)
		assert(eqLua1 == true and eqC1 == true, "lua_call(co, ...) did not run on co")
		local eqLua2, eqC2 = m.call_on_coro(probe, true)
		assert(eqLua2 == true and eqC2 == true, "lua_pcall(co, ...) did not run on co")
		return "CORO_CALL_OK"
	`)
	if err != nil {
		t.Fatalf("call_on_coro failed: %v", err)
	}
	if got, _ := s.ToString(res[0]); got != "CORO_CALL_OK" {
		t.Fatalf("expected CORO_CALL_OK, got %q", got)
	}
}

func TestCExtAbandonedCoroutineReclaimed(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "testext", fullTestExtC)

	// 80 abandoned coroutines * 64 KiB C userdata = 5 MiB cumulative > 2 MiB State limit.
	// Must succeed because unreachable coroutines and their persistent base frames (even
	// with self-referential cycles) are collected and freed.
	s := moelua.New(moelua.WithMemoryLimit(2 << 20))
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("testext")
		for i = 1, 80 do
			m.spawn_and_abandon_coro(64 * 1024)
			if i % 8 == 0 then
				collectgarbage("collect")
			end
		end
		collectgarbage("collect")
		return "RECLAIMED_OK"
	`)
	if err != nil {
		t.Fatalf("abandoned coroutine reclamation failed: %v", err)
	}
	if got, _ := s.ToString(res[0]); got != "RECLAIMED_OK" {
		t.Fatalf("expected RECLAIMED_OK, got %q", got)
	}
}

func TestCExtResetThreadLoadReaderAndWarnF(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "testext", fullTestExtC)

	var errBuf bytes.Buffer
	s := moelua.New(moelua.WithErrorOutput(&errBuf))
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("testext")

		-- 1. lua_closethread / lua_resetthread resets coroutine and allows reuse
		local closed = false
		local reused = m.reset_and_reuse_coro(
			function()
				local h <close> = setmetatable({}, { __close = function() closed = true end })
				coroutine.yield("first")
			end,
			function()
				return "reused-ok"
			end
		)
		assert(closed == true, "expected <close> handler to run on lua_closethread")
		assert(reused == "reused-ok", "expected reused-ok, got " .. tostring(reused))

		-- 2. lua_load protects failing lua_Reader without longjmping past lua_load and returns LUA_ERRRUN (2)
		local st, rerr = m.load_failing_reader()
		assert(st == 2 and type(rerr) == "string" and rerr:find("reader-boom", 1, true), "got st=" .. tostring(st) .. " err=" .. tostring(rerr))

		-- 3. lua_setwarnf receives Lua warn() and __gc error warnings; NULL disables warnings
		m.install_warnf(true)
		warn("hello", " world")
		do
			local _ = setmetatable({}, { __gc = function() error("gc-warn-boom") end })
		end
		collectgarbage("collect")
		collectgarbage("collect")
		local wbuf = m.get_warn_buf()
		m.install_warnf(false)
		warn("@on")
		warn("suppressed-after-null")
		assert(wbuf:find("hello world|", 1, true), "missing warn() in warnf buffer: " .. wbuf)
		assert(wbuf:find("gc-warn-boom", 1, true), "missing __gc warning in warnf buffer: " .. wbuf)

		-- 4. Caller coroutine started via Go Thread stays rooted across lua_call(co, ...) + GC
		local coProbe = function(getCThread)
			collectgarbage("collect")
			collectgarbage("collect")
			return coroutine.running(), getCThread()
		end
		local eqL, eqC = m.call_on_coro(coProbe, false)
		assert(eqL == true and eqC == true)

		return "ROUND4_OK"
	`)
	if err != nil {
		t.Fatalf("reset/load/warnf test failed: %v", err)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("expected lua_setwarnf(NULL) to disable stderr warnings, got %q", errBuf.String())
	}
	if got, _ := s.ToString(res[0]); got != "ROUND4_OK" {
		t.Fatalf("expected ROUND4_OK, got %q", got)
	}
}

func TestCExtAllocHookInheritanceAndEmptyMode(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	libPath := compileCExt(t, dir, "testext", fullTestExtC)

	s := moelua.New()
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("testext")

		-- 1. Shared state allocator across main thread & coroutines (including luaL_Buffer)
		local allocs, frees = m.test_shared_allocf()
		assert(allocs > 0 and frees > 0, "expected custom allocator hits: " .. tostring(allocs) .. "/" .. tostring(frees))

		-- 2. lua_load preserves explicitly empty mode "" and invalid mode "x" (returns LUA_ERRSYNTAX=3)
		local st1, err1 = m.load_with_mode("return 1", "")
		assert(st1 == 3 and type(err1) == "string" and err1:find("mode", 1, true), "empty mode text: " .. tostring(st1) .. " " .. tostring(err1))
		local bin = string.dump(function() return 42 end)
		local st2, err2 = m.load_with_mode(bin, "")
		assert(st2 == 3 and type(err2) == "string" and err2:find("mode", 1, true), "empty mode bin: " .. tostring(st2) .. " " .. tostring(err2))
		local st3, err3 = m.load_with_mode("return 1", "x")
		assert(st3 == 3, "invalid mode 'x' should fail with LUA_ERRSYNTAX, got " .. tostring(st3))
		local st4, fn4 = m.load_with_mode("return 99", nil)
		assert(st4 == 0 and fn4() == 99, "nil mode should default to bt")

		-- 3. C hook inheritance across lua_newthread and Lua coroutine.create, and debug.sethook sync
		local work = function()
			local sum = 0
			for i = 1, 50 do sum = sum + i end
			return sum
		end
		m.install_count_hook(true)
		local lco = coroutine.create(work)
		local hasH, maskH, cntH = m.inspect_hook(lco)
		assert(hasH == true and maskH == 8 and cntH == 5, "Lua coroutine.create did not inherit C hook")
		m.install_count_hook(false)

		local hitsC, matchedC, luaInh, hitsLua = m.test_hook_inheritance(work, lco)
		assert(hitsC > 0 and matchedC == true, "lua_newthread C hook did not fire on co")
		assert(luaInh == true and hitsLua > 0, "Lua-created co C hook did not fire")

		-- Clearing hook in Lua via debug.sethook must be observed by lua_gethook/mask/count
		debug.sethook(lco)
		local hasAfter, maskAfter, cntAfter = m.inspect_hook(lco)
		assert(hasAfter == false and maskAfter == 0 and cntAfter == 0, "debug.sethook clear not reflected in lua_gethook")

		return "ROUND5_OK"
	`)
	if err != nil {
		t.Fatalf("alloc/hook/mode test failed: %v", err)
	}
	if got, _ := s.ToString(res[0]); got != "ROUND5_OK" {
		t.Fatalf("expected ROUND5_OK, got %q", got)
	}

	// 4. Tight memory-limit stress on package.loadlib error return (roots lsMsg across TryIntern(where))
	sm := moelua.New(moelua.WithMemoryLimit(512 * 1024))
	defer sm.Close()
	if err := cext.Enable(sm); err != nil {
		t.Fatalf("Enable mem-limited: %v", err)
	}
	sm.SetGlobal("LIB", sm.String(libPath))
	res2, err := sm.DoString(`
		for i = 1, 20 do
			local f, msg, where = package.loadlib(LIB, "luaopen_definitely_missing_" .. i)
			assert(f == nil, "expected nil")
			assert(type(msg) == "string" and #msg > 0, "corrupted msg")
			assert(where == "init", "expected init, got " .. tostring(where))
		end
		return "LOADLIB_MEM_OK"
	`)
	if err != nil {
		t.Fatalf("mem-limited loadlib error test failed: %v", err)
	}
	if got, _ := sm.ToString(res2[0]); got != "LOADLIB_MEM_OK" {
		t.Fatalf("expected LOADLIB_MEM_OK, got %q", got)
	}
}

const round6AndFastPathExtC = `
#include <math.h>
#include <string.h>
#include "lua.h"
#include "lauxlib.h"

static int g_standalone_gc_fired = 0;

static int standalone_gc_cb(lua_State *L) {
	(void)L;
	g_standalone_gc_fired++;
	return 0;
}

/* Codex Round 6 P2-1: metamethod-capable C API ops on co != cur must run on co. */
static int l_mm_on_coro(lua_State *L) {
	/* arg1 = table with __index / __newindex / __len */
	luaL_checktype(L, 1, LUA_TTABLE);
	lua_State *co = lua_newthread(L);
	/* stack: [1]=tbl, [2]=co */
	lua_pushvalue(L, 1);
	lua_xmove(L, co, 1); /* co: [1]=tbl */

	/* lua_getfield(co, 1, "probe") -> returns coroutine.running() inside __index */
	lua_getfield(co, 1, "probe");
	lua_xmove(co, L, 1); /* L: [3]=idx_coro */
	int idx_ok = lua_rawequal(L, 2, 3);
	lua_pop(L, 1);

	/* lua_setfield(co, 1, "write_probe") -> records coroutine.running() in tbl.last_writer */
	lua_pushinteger(co, 123);
	lua_setfield(co, 1, "write_probe");

	/* lua_len(co, 1) -> returns coroutine.running() inside __len */
	lua_len(co, 1);
	lua_xmove(co, L, 1); /* L: [3]=len_coro */
	int len_ok = lua_rawequal(L, 2, 3);
	lua_pop(L, 1);

	/* Read tbl.last_writer (set by __newindex) */
	lua_rawgetp(L, 1, (const void *)0x1);
	int set_ok = lua_rawequal(L, 2, -1);
	lua_pop(L, 1);

	lua_pushboolean(L, idx_ok);
	lua_pushboolean(L, set_ok);
	lua_pushboolean(L, len_ok);
	return 3;
}

/* Codex Round 6 P2-2: lua_pcall status code must reflect real status, not error text. */
static int l_pcall_status(lua_State *L) {
	/* arg1 = fn, arg2 = optional errfunc (if lua_gettop >= 2) */
	int erridx = 0;
	if (lua_gettop(L) >= 2) {
		erridx = 2;
		lua_pushvalue(L, 1);
	}
	int st = lua_pcall(L, 0, 1, erridx);
	lua_pushinteger(L, st);
	lua_insert(L, -2);
	return 2; /* status, result_or_err */
}

/* Codex Round 6 P2-3: lua_close(co) on a standalone lua_newstate() coroutine closes state + runs __gc. */
static int l_close_standalone_coro(lua_State *L) {
	g_standalone_gc_fired = 0;
	lua_State *S = luaL_newstate();
	if (!S) return luaL_error(L, "luaL_newstate failed");
	lua_newuserdatauv(S, 16, 0);
	lua_newtable(S);
	lua_pushcfunction(S, standalone_gc_cb);
	lua_setfield(S, -2, "__gc");
	lua_setmetatable(S, -2);
	lua_pop(S, 1);
	lua_State *co = lua_newthread(S);
	lua_close(co);
	lua_pushinteger(L, g_standalone_gc_fired);
	return 1;
}

/* Fast-path stress: Shape rawset transitions + black-table write barrier + rawseti + lua_next + pushlstring + rawequal. */
static int l_build_objects_fast(lua_State *L) {
	int n = (int)luaL_checkinteger(L, 1);
	lua_createtable(L, n, 0);
	for (int i = 1; i <= n; i++) {
		lua_newtable(L);
		lua_pushlstring(L, "id", 2);
		lua_pushinteger(L, i);
		lua_rawset(L, -3);

		lua_pushlstring(L, "label", 5);
		char buf[32];
		int blen = snprintf(buf, sizeof(buf), "item_%d", i % 16);
		lua_pushlstring(L, buf, (size_t)blen);
		lua_rawset(L, -3);

		lua_pushlstring(L, "score", 5);
		lua_pushnumber(L, i * 0.5);
		lua_rawset(L, -3);

		lua_pushlstring(L, "ok", 2);
		lua_pushboolean(L, (i & 1) != 0);
		lua_rawset(L, -3);

		/* Overwrite existing Shape slot via C fast path */
		lua_pushlstring(L, "id", 2);
		lua_pushinteger(L, i * 10);
		lua_rawset(L, -3);

		lua_rawseti(L, -2, i);
	}
	return 1;
}

static int l_mutate_old_table_gc(lua_State *L) {
	/* arg1 = old table (black after incremental step), arg2 = tag string */
	luaL_checktype(L, 1, LUA_TTABLE);
	size_t tlen = 0;
	const char *tag = luaL_checklstring(L, 2, &tlen);
	/* Insert brand-new young table into existing Shape slot and array slot via C fast path */
	lua_pushlstring(L, "child", 5);
	lua_newtable(L);
	lua_pushlstring(L, "tag", 3);
	lua_pushlstring(L, tag, tlen);
	lua_rawset(L, -3);
	lua_rawset(L, 1);

	lua_newtable(L);
	lua_pushlstring(L, "arr_tag", 7);
	lua_pushlstring(L, tag, tlen);
	lua_rawset(L, -3);
	lua_rawseti(L, 1, 1);
	return 0;
}

static int l_rawseti_kinds(lua_State *L) {
	/* Exercise arrInt, arrFloat, arrBool, arrGeneric + promotion */
	lua_newtable(L);
	for (int i = 1; i <= 6; i++) {
		lua_pushinteger(L, i * 3);
		lua_rawseti(L, -2, i);
	}
	/* Overwrite in-place + promote arrInt -> arrGeneric */
	lua_pushinteger(L, 99);
	lua_rawseti(L, -2, 2);
	lua_pushlstring(L, "promoted", 8);
	lua_rawseti(L, -2, 4);

	lua_newtable(L);
	for (int i = 1; i <= 4; i++) {
		lua_pushnumber(L, i + 0.25);
		lua_rawseti(L, -2, i);
	}

	lua_newtable(L);
	for (int i = 1; i <= 4; i++) {
		lua_pushboolean(L, i % 2 == 0);
		lua_rawseti(L, -2, i);
	}
	return 3;
}

static int l_sum_next_all(lua_State *L) {
	luaL_checktype(L, 1, LUA_TTABLE);
	int delete_even = lua_toboolean(L, 2);
	lua_Integer count = 0;
	lua_Number sum = 0;
	lua_pushnil(L);
	while (lua_next(L, 1) != 0) {
		count++;
		if (lua_type(L, -1) == LUA_TNUMBER) {
			sum += lua_tonumber(L, -1);
		}
		if (delete_even && (count % 2 == 0)) {
			lua_pushvalue(L, -2);
			lua_pushnil(L);
			lua_rawset(L, 1);
		}
		lua_pop(L, 1);
	}
	lua_pushinteger(L, count);
	lua_pushnumber(L, sum);
	return 2;
}

static int l_next_invalid_key(lua_State *L) {
	luaL_checktype(L, 1, LUA_TTABLE);
	lua_pushlstring(L, "nonexistent_key", 15);
	lua_next(L, 1);
	return 0;
}

static int l_rawequal_edge(lua_State *L) {
	int ok = 1;
	lua_pushinteger(L, 1);
	lua_pushnumber(L, 1.0);
	ok = ok && lua_rawequal(L, -2, -1);
	lua_pop(L, 2);

	lua_pushinteger(L, (lua_Integer)9007199254740993LL); /* 2^53 + 1 */
	lua_pushnumber(L, 9007199254740992.0);               /* 2^53 */
	ok = ok && !lua_rawequal(L, -2, -1);
	lua_pop(L, 2);

	double nanv = 0.0 / 0.0;
	lua_pushnumber(L, nanv);
	lua_pushnumber(L, nanv);
	ok = ok && !lua_rawequal(L, -2, -1);
	lua_pop(L, 2);

	lua_pushnumber(L, -0.0);
	lua_pushnumber(L, 0.0);
	ok = ok && lua_rawequal(L, -2, -1);
	lua_pop(L, 2);

	/* Long strings (> 40 bytes) equality */
	const char *big1 = "0123456789abcdef0123456789abcdef0123456789abcdef_A";
	const char *big2 = "0123456789abcdef0123456789abcdef0123456789abcdef_B";
	lua_pushlstring(L, big1, strlen(big1));
	lua_pushlstring(L, big1, strlen(big1));
	ok = ok && lua_rawequal(L, -2, -1);
	lua_pop(L, 1);
	lua_pushlstring(L, big2, strlen(big2));
	ok = ok && !lua_rawequal(L, -2, -1);
	lua_pop(L, 2);

	lua_pushboolean(L, ok);
	return 1;
}

static const luaL_Reg r6_funcs[] = {
	{ "mm_on_coro", l_mm_on_coro },
	{ "pcall_status", l_pcall_status },
	{ "close_standalone_coro", l_close_standalone_coro },
	{ "build_objects_fast", l_build_objects_fast },
	{ "mutate_old_table_gc", l_mutate_old_table_gc },
	{ "rawseti_kinds", l_rawseti_kinds },
	{ "sum_next_all", l_sum_next_all },
	{ "next_invalid_key", l_next_invalid_key },
	{ "rawequal_edge", l_rawequal_edge },
	{ NULL, NULL }
};

int luaopen_r6ext(lua_State *L) {
	luaL_newlib(L, r6_funcs);
	return 1;
}
`

func TestCExtRound6ThreadMMStatusAndCloseCoro(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "r6ext", round6AndFastPathExtC)

	s := moelua.New()
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("r6ext")

		-- 1. Codex Round 6 P2-1: metamethods on co != cur run with coroutine.running() == co
		local box = {}
		setmetatable(box, {
			__index = function() return (coroutine.running()) end,
			__newindex = function(t) rawset(t, 1, (coroutine.running())) end,
			__len = function() return (coroutine.running()) end,
		})
		-- Store writer in a lightuserdata-free key? Check via rawset inside __newindex + Lua assert.
		local writer
		setmetatable(box, {
			__index = function() return (coroutine.running()) end,
			__newindex = function() writer = (coroutine.running()) end,
			__len = function() return (coroutine.running()) end,
		})
		local idxOK, _, lenOK = m.mm_on_coro(box)
		assert(idxOK == true, "__index on co did not observe co as coroutine.running()")
		assert(lenOK == true, "__len on co did not observe co as coroutine.running()")
		assert(type(writer) == "thread" and writer ~= coroutine.running(), "__newindex on co did not run on co")

		-- 2. Codex Round 6 P2-2: lua_pcall status codes independent of error text
		local st1, e1 = m.pcall_status(function() error("not enough memory", 0) end)
		assert(st1 == 2 and e1 == "not enough memory", "expected LUA_ERRRUN(2), got " .. tostring(st1) .. " " .. tostring(e1))

		local st2, e2 = m.pcall_status(function() error("error in error handling", 0) end)
		assert(st2 == 2 and e2 == "error in error handling", "expected LUA_ERRRUN(2), got " .. tostring(st2) .. " " .. tostring(e2))

		local st3, e3 = m.pcall_status(
			function() error("boom", 0) end,
			function() return "error in error handling" end
		)
		assert(st3 == 2 and e3 == "error in error handling", "msgh returning magic string must still be LUA_ERRRUN(2), got " .. tostring(st3))

		local st4, _ = m.pcall_status(
			function() error("boom", 0) end,
			function() error("msgh-failed", 0) end
		)
		assert(st4 == 5, "failing msgh must return LUA_ERRERR(5), got " .. tostring(st4))

		local st5, _ = m.pcall_status(function() error("boom", 0) end, nil)
		assert(st5 == 5, "nil errfunc slot must return LUA_ERRERR(5), got " .. tostring(st5))

		-- 3. Codex Round 6 P2-3: lua_close(co) on standalone luaL_newstate() coroutine closes state and runs __gc
		local gcCount = m.close_standalone_coro()
		assert(gcCount == 1, "expected standalone __gc to fire once on lua_close(co), got " .. tostring(gcCount))

		return "ROUND6_OK"
	`)
	if err != nil {
		t.Fatalf("Round 6 regression test failed: %v", err)
	}
	if got, _ := s.ToString(res[0]); got != "ROUND6_OK" {
		t.Fatalf("expected ROUND6_OK, got %q", got)
	}

	// Genuine OOM inside lua_pcall must return LUA_ERRMEM (4).
	sm := moelua.New(moelua.WithMemoryLimit(512 * 1024))
	defer sm.Close()
	if err := cext.Enable(sm); err != nil {
		t.Fatalf("Enable mem-limited: %v", err)
	}
	sm.SetGlobal("CP", sm.String(filepath.Join(dir, "?"+extSuffix())))
	res2, err := sm.DoString(`
		package.cpath = CP
		local m = require("r6ext")
		local st, _ = m.pcall_status(function()
			local big = {}
			for i = 1, 100000 do
				big[i] = string.rep("x", 1024)
			end
		end)
		return st
	`)
	if err != nil {
		t.Fatalf("OOM pcall status test failed: %v", err)
	}
	if got, ok := res2[0].ToInt(); !ok || got != 4 {
		t.Fatalf("expected genuine OOM lua_pcall status LUA_ERRMEM(4), got %v (ok=%v)", got, ok)
	}
}

func TestCExtFastPathGCAndTableStress(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "r6ext", round6AndFastPathExtC)

	s := moelua.New()
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("r6ext")

		-- 1. Repeated Shape rawset + str_cache across full and incremental GC cycles
		for round = 1, 6 do
			local arr = m.build_objects_fast(120)
			assert(#arr == 120)
			assert(arr[1].id == 10 and arr[1].label == "item_1" and arr[1].ok == true)
			assert(arr[120].id == 1200 and arr[120].score == 60.0 and arr[120].ok == false)
			if round % 2 == 0 then
				collectgarbage("collect")
			else
				collectgarbage("step", 10)
			end
		end

		-- 2. GC black-table write barrier on C rawset & rawseti fast paths (incremental + generational)
		local old = { child = false, [1] = false }
		collectgarbage("collect")
		collectgarbage("collect") -- old is promoted / black
		for step = 1, 10 do
			collectgarbage("step", 1)
			local tag = "survivor_" .. step .. "_" .. string.rep("z", 10)
			m.mutate_old_table_gc(old, tag)
			collectgarbage("collect")
			assert(old.child.tag == tag, "black-table Shape rawset lost young child at step " .. step)
			assert(old[1].arr_tag == tag, "black-table rawseti lost young child at step " .. step)
		end

		-- 3. rawseti across arrInt, arrFloat, arrBool + promotion
		local ti, tf, tb = m.rawseti_kinds()
		assert(ti[1] == 3 and ti[2] == 99 and ti[4] == "promoted" and ti[6] == 18)
		assert(tf[1] == 1.25 and tf[4] == 4.25)
		assert(tb[1] == false and tb[2] == true and tb[4] == true)

		-- 4. lua_next across Shape, hash/dict table (with mid-traversal deletion), and invalid key error
		local shapeTbl = { a = 1, b = 2, c = 3, d = 4 }
		local cntS, sumS = m.sum_next_all(shapeTbl, false)
		assert(cntS == 4 and sumS == 10, "shape next mismatch: " .. cntS .. "/" .. sumS)

		local dictTbl = {}
		for i = 1, 80 do dictTbl["k_" .. i] = i end -- > 64 props forces dict/hash mode
		local cntD, sumD = m.sum_next_all(dictTbl, true)
		assert(cntD == 80 and sumD == 3240, "dict next+delete mismatch: " .. cntD .. "/" .. sumD)

		local okInv, errInv = pcall(m.next_invalid_key, shapeTbl)
		assert(not okInv and tostring(errInv):find("invalid key", 1, true), "expected invalid key to next error")

		-- 5. lua_rawequal edge cases
		assert(m.rawequal_edge() == true, "lua_rawequal edge case failed")

		return "FASTPATH_STRESS_OK"
	`)
	if err != nil {
		t.Fatalf("fast-path GC/table stress failed: %v", err)
	}
	if got, _ := s.ToString(res[0]); got != "FASTPATH_STRESS_OK" {
		t.Fatalf("expected FASTPATH_STRESS_OK, got %q", got)
	}
}

const round7AndStringLifetimeExtC = `
#include <stddef.h>
#include <stdint.h>
#include <string.h>
#include "lua.h"
#include "lauxlib.h"

#ifdef _WIN32
#define R7_EXPORT __declspec(dllexport)
#else
#define R7_EXPORT LUAMOD_API
#endif

/* Codex Round 7 P2-1: lua_getlocal(L, NULL, n) inspects top-of-stack function parameter names without modifying stack. */
static int l_param_names(lua_State *L) {
	luaL_checktype(L, 1, LUA_TFUNCTION);
	lua_createtable(L, 4, 0); /* result table at index 2 */
	lua_pushvalue(L, 1);      /* function at stack top (index 3) */
	int top_before = lua_gettop(L);
	int idx = 1;
	for (int n = 1; n <= 16; n++) {
		const char *name = lua_getlocal(L, NULL, n);
		if (lua_gettop(L) != top_before) {
			return luaL_error(L, "lua_getlocal(L, NULL, %d) changed stack top from %d to %d", n, top_before, lua_gettop(L));
		}
		if (name == NULL) {
			break;
		}
		/* Keep function at stack top while inserting name into result table. */
		lua_pushstring(L, name);
		lua_rawseti(L, 2, idx++);
		if (lua_gettop(L) != top_before) {
			return luaL_error(L, "internal stack mismatch");
		}
	}
	/* Also check n <= 0 returns NULL without altering stack. */
	if (lua_getlocal(L, NULL, 0) != NULL || lua_gettop(L) != top_before) {
		return luaL_error(L, "lua_getlocal(L, NULL, 0) must return NULL and preserve stack");
	}
	lua_pop(L, 1); /* pop function */
	return 1;
}

/* Codex Round 7 P2-2: lua_sethook preserves exact mask & count; count>0 does not imply LUA_MASKCOUNT; (LUA_MASKCOUNT, 0) does not infinite-fire. */
static int g_r7_line_hits = 0;
static int g_r7_count_hits = 0;

static void r7_hook(lua_State *L, lua_Debug *ar) {
	(void)L;
	if (ar->event == LUA_HOOKLINE) {
		g_r7_line_hits++;
	} else if (ar->event == LUA_HOOKCOUNT) {
		g_r7_count_hits++;
	}
}

static int l_test_hook_mask_and_count(lua_State *L) {
	luaL_checktype(L, 1, LUA_TFUNCTION);

	/* Case A: mask = LUA_MASKLINE only, count = 100. Must NOT synthesize LUA_MASKCOUNT. */
	g_r7_line_hits = 0;
	g_r7_count_hits = 0;
	lua_sethook(L, r7_hook, LUA_MASKLINE, 100);
	int mask_a = lua_gethookmask(L);
	int count_a = lua_gethookcount(L);
	lua_pushvalue(L, 1);
	lua_call(L, 0, 0);
	lua_sethook(L, NULL, 0, 0);
	int line_a = g_r7_line_hits;
	int cnt_a = g_r7_count_hits;

	/* Case B: mask = LUA_MASKCOUNT, count = 0. Must NOT infinite-fire on every instruction. */
	g_r7_line_hits = 0;
	g_r7_count_hits = 0;
	lua_sethook(L, r7_hook, LUA_MASKCOUNT, 0);
	int mask_b = lua_gethookmask(L);
	int count_b = lua_gethookcount(L);
	lua_pushvalue(L, 1);
	lua_call(L, 0, 0);
	lua_sethook(L, NULL, 0, 0);
	int cnt_b = g_r7_count_hits;

	lua_pushinteger(L, mask_a);
	lua_pushinteger(L, count_a);
	lua_pushinteger(L, line_a);
	lua_pushinteger(L, cnt_a);
	lua_pushinteger(L, mask_b);
	lua_pushinteger(L, count_b);
	lua_pushinteger(L, cnt_b);
	return 7;
}

/* Codex Round 7 P2-3: lua_gc(L, LUA_GCSTEP, size_t) honors full 64-bit size_t budget (e.g. 1ULL << 32 != 0). */
static int l_gc_step_large(lua_State *L) {
	lua_Integer raw = luaL_checkinteger(L, 1);
	size_t step_bytes = 0;
	if (raw > 0) {
		uint64_t u = (uint64_t)raw;
		step_bytes = (u > (uint64_t)SIZE_MAX) ? (size_t)SIZE_MAX : (size_t)u;
	}
	int done = lua_gc(L, LUA_GCSTEP, step_bytes);
	lua_pushinteger(L, done);
	return 1;
}

/* Cross-call lua_tolstring pointer persistence (starwing/lua-protobuf pb.Slice pattern). */
#define SLICE_MT "moelua.test.R7Slice"

typedef struct {
	const char *ptr;
	size_t len;
} R7Slice;

static int l_slice_new(lua_State *L) {
	size_t len = 0;
	const char *s = luaL_checklstring(L, 1, &len);
	R7Slice *sl = (R7Slice *)lua_newuserdatauv(L, sizeof(R7Slice), 1);
	sl->ptr = s;
	sl->len = len;
	lua_pushvalue(L, 1);
	lua_setiuservalue(L, -2, 1); /* pin backing Lua string like pb.Slice */
	luaL_setmetatable(L, SLICE_MT);
	return 1;
}

static int l_slice_read(lua_State *L) {
	R7Slice *sl = (R7Slice *)luaL_checkudata(L, 1, SLICE_MT);
	/* Verify trailing NUL terminator contract of lua_tolstring as well as raw payload bytes. */
	if (sl->ptr[sl->len] != '\0') {
		return luaL_error(L, "lua_tolstring pointer missing NUL terminator");
	}
	lua_pushlstring(L, sl->ptr, sl->len);
	return 1;
}

static int l_churn_strings(lua_State *L) {
	int n = (int)luaL_checkinteger(L, 1);
	char buf[128];
	for (int i = 0; i < n; i++) {
		int m = snprintf(buf, sizeof(buf), "churn_string_%d_0123456789abcdef_payload_%d", i, i * 7);
		const char *p = lua_pushlstring(L, buf, (size_t)m);
		if (p[m] != '\0') {
			return luaL_error(L, "lua_pushlstring pointer missing NUL terminator");
		}
		size_t got = 0;
		const char *q = lua_tolstring(L, -1, &got);
		if (got != (size_t)m || q[got] != '\0' || memcmp(q, buf, got) != 0) {
			return luaL_error(L, "lua_tolstring roundtrip mismatch");
		}
		lua_pop(L, 1);
	}
	return 0;
}

static const luaL_Reg r7_funcs[] = {
	{ "param_names", l_param_names },
	{ "test_hook_mask_and_count", l_test_hook_mask_and_count },
	{ "gc_step_large", l_gc_step_large },
	{ "slice_new", l_slice_new },
	{ "slice_read", l_slice_read },
	{ "churn_strings", l_churn_strings },
	{ NULL, NULL }
};

R7_EXPORT int luaopen_r7ext(lua_State *L) {
	luaL_newmetatable(L, SLICE_MT);
	lua_pop(L, 1);
	luaL_newlib(L, r7_funcs);
	return 1;
}
`

func TestCExtRound7FixesAndStringPointerPersistence(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "r7ext", round7AndStringLifetimeExtC)

	s := moelua.New()
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("r7ext")

		-- 1. Codex Round 7 P2-1: lua_getlocal(L, NULL, n) returns parameter names for Lua closures
		--    without altering stack, and empty/NULL for C functions.
		local function sample(alpha, beta, gamma, ...)
			local inner = alpha + beta
			return inner, gamma
		end
		local names = m.param_names(sample)
		assert(#names == 3 and names[1] == "alpha" and names[2] == "beta" and names[3] == "gamma",
			"unexpected Lua param names: " .. table.concat(names, ","))
		local cnames = m.param_names(print)
		assert(#cnames == 0, "expected no param names for C function")

		-- 2. Codex Round 7 P2-2: lua_sethook preserves exact mask/count; count>0 does not add LUA_MASKCOUNT;
		--    (LUA_MASKCOUNT, 0) does not infinite-fire.
		local function busy()
			local acc = 0
			for i = 1, 200 do
				acc = acc + i
			end
			return acc
		end
		local maskA, countA, lineA, cntA, maskB, countB, cntB = m.test_hook_mask_and_count(busy)
		assert(maskA == 4, "expected LUA_MASKLINE(4), got " .. tostring(maskA))
		assert(countA == 100, "expected hook count 100, got " .. tostring(countA))
		assert(lineA > 0, "expected line hook to fire, got " .. tostring(lineA))
		assert(cntA == 0, "expected 0 count hook hits when LUA_MASKCOUNT is unset, got " .. tostring(cntA))
		assert(maskB == 8, "expected LUA_MASKCOUNT(8), got " .. tostring(maskB))
		assert(countB == 0, "expected hook count 0, got " .. tostring(countB))
		assert(cntB == 0, "expected 0 count hook hits when count == 0, got " .. tostring(cntB))

		-- 3. Codex Round 7 P2-3: lua_gc(L, LUA_GCSTEP, size_t) honors 64-bit budget (1 << 32 != 0).
		--    First confirm a 0-byte basic step does NOT complete a large cycle in 2 steps,
		--    then confirm 0x100000000 (which truncates to 0 if read as 32-bit int) DOES complete
		--    in 2 steps (step 1 marks through atomic, step 2 sweeps to pause and runs __gc).
		local finalized = 0
		collectgarbage("incremental")
		collectgarbage("collect")
		collectgarbage("stop")
		local keep = {}
		for i = 1, 3000 do
			keep[i] = { payload = string.rep("k", 128), i = i }
		end
		do
			for i = 1, 1000 do
				local t = { payload = string.rep("g", 256), i = i }
				if i == 1 then
					setmetatable(t, { __gc = function() finalized = finalized + 1 end })
				end
			end
		end
		local smallDone = m.gc_step_large(0) + m.gc_step_large(0)
		assert(smallDone == 0, "expected two basic 0-byte steps not to finish 4000-object cycle, got " .. tostring(smallDone))
		local bigDone = m.gc_step_large(4294967296)
		if bigDone == 0 then
			bigDone = m.gc_step_large(4294967296)
		end
		assert(bigDone == 1, "expected 4 GiB LUA_GCSTEP to complete cycle (return 1), got " .. tostring(bigDone))
		assert(finalized == 1, "expected 4 GiB LUA_GCSTEP to run __gc finalizer, finalized=" .. tostring(finalized))
		keep = nil
		collectgarbage("restart")

		-- 4. Cross-call lua_tolstring pointer persistence for short, long, frozen, and embedded-NUL strings.
		local shortSrc = "pb_short_slice_123"
		local longSrc  = string.rep("ABCDEFGHIJ", 25) .. "\0tail\0end"
		local emptySrc = ""
		local s1 = m.slice_new(shortSrc)
		local s2 = m.slice_new(longSrc)
		local s3 = m.slice_new(emptySrc)
		shortSrc = nil
		longSrc = nil
		emptySrc = nil

		-- Heavy string churn + multiple GC cycles between C calls.
		m.churn_strings(400)
		collectgarbage("collect")
		collectgarbage("collect")
		m.churn_strings(400)

		assert(m.slice_read(s1) == "pb_short_slice_123", "short slice corrupted across calls")
		assert(m.slice_read(s2) == string.rep("ABCDEFGHIJ", 25) .. "\0tail\0end", "long slice corrupted across calls")
		assert(m.slice_read(s3) == "", "empty slice corrupted across calls")

		return "ROUND7_OK"
	`)
	if err != nil {
		t.Fatalf("Round 7 / string lifetime test failed: %v", err)
	}
	if got, _ := s.ToString(res[0]); got != "ROUND7_OK" {
		t.Fatalf("expected ROUND7_OK, got %q", got)
	}
}

const round8ExtC = `
#include <stddef.h>
#include <stdint.h>
#include <string.h>
#include "lua.h"
#include "lauxlib.h"

#ifdef _WIN32
#define R8_EXPORT __declspec(dllexport)
#else
#define R8_EXPORT LUAMOD_API
#endif

typedef struct {
	const char *code;
	size_t len;
	int done;
} R8ReaderState;

/* Codex Round 8 P2-1: lua_Reader pushing scratch values and returning normally. */
static const char *r8_scratch_reader(lua_State *L, void *ud, size_t *sz) {
	R8ReaderState *st = (R8ReaderState *)ud;
	if (st->done) {
		*sz = 0;
		return NULL;
	}
	st->done = 1;
	lua_pushliteral(L, "reader-scratch-1");
	lua_pushinteger(L, 12345);
	*sz = st->len;
	return st->code;
}

static int l_load_scratch_reader(lua_State *L) {
	size_t len = 0;
	const char *code = luaL_checklstring(L, 1, &len);
	const char *mode = luaL_optstring(L, 2, "bt");
	int before = lua_gettop(L);
	R8ReaderState rs = { code, len, 0 };
	int st = lua_load(L, r8_scratch_reader, &rs, "=r8_reader", mode);
	int after = lua_gettop(L);
	if (after != before + 1) {
		return luaL_error(L, "lua_load left stack at %d (expected %d)", after, before + 1);
	}
	lua_pushinteger(L, st);
	lua_insert(L, -2);
	return 2; /* status, fn_or_err */
}

/* Codex Round 8 P2-2: luaL_loadbufferx with uppercase mode "B". */
static int l_load_buf_mode(lua_State *L) {
	size_t len = 0;
	const char *buf = luaL_checklstring(L, 1, &len);
	const char *mode = luaL_checkstring(L, 2);
	int st = luaL_loadbufferx(L, buf, len, "=r8_buf", mode);
	lua_pushinteger(L, st);
	lua_insert(L, -2);
	return 2;
}

/* Codex Round 8 P2-3: lua_dump sends final (NULL, 0) completion callback and propagates status. */
typedef struct {
	int data_calls;
	int finish_calls;
	size_t total_bytes;
	int fail_on_data;
	int fail_on_finish;
} R8WriterState;

static int r8_writer(lua_State *L, const void *p, size_t sz, void *ud) {
	(void)L;
	R8WriterState *ws = (R8WriterState *)ud;
	if (p == NULL && sz == 0) {
		ws->finish_calls++;
		return ws->fail_on_finish;
	}
	ws->data_calls++;
	ws->total_bytes += sz;
	return ws->fail_on_data;
}

static int l_dump_contract(lua_State *L) {
	luaL_checktype(L, 1, LUA_TFUNCTION);
	int fail_data = (int)luaL_optinteger(L, 2, 0);
	int fail_finish = (int)luaL_optinteger(L, 3, 0);
	lua_pushvalue(L, 1);
	R8WriterState ws = { 0, 0, 0, fail_data, fail_finish };
	int st = lua_dump(L, r8_writer, &ws, 0);
	lua_pop(L, 1);
	lua_pushinteger(L, st);
	lua_pushinteger(L, ws.data_calls);
	lua_pushinteger(L, ws.finish_calls);
	lua_pushinteger(L, (lua_Integer)ws.total_bytes);
	return 4;
}

/* Codex Round 8 P2-4: lua_topointer returns non-NULL distinct identities for frozen strings. */
static int l_frozen_topointer(lua_State *L) {
	lua_pushliteral(L, "print");
	lua_pushliteral(L, "type");
	lua_pushliteral(L, "print");
	lua_pushliteral(L, "dynamic_unique_r8_string_payload");
	const void *p_print1 = lua_topointer(L, -4);
	const void *p_type   = lua_topointer(L, -3);
	const void *p_print2 = lua_topointer(L, -2);
	const void *p_dyn    = lua_topointer(L, -1);
	lua_pop(L, 4);
	int ok = (p_print1 != NULL) &&
	         (p_type != NULL) &&
	         (p_dyn != NULL) &&
	         (p_print1 == p_print2) &&
	         (p_print1 != p_type) &&
	         (p_print1 != p_dyn) &&
	         (p_type != p_dyn);
	lua_pushboolean(L, ok);
	return 1;
}

static const luaL_Reg r8_funcs[] = {
	{ "load_scratch_reader", l_load_scratch_reader },
	{ "load_buf_mode", l_load_buf_mode },
	{ "dump_contract", l_dump_contract },
	{ "frozen_topointer", l_frozen_topointer },
	{ NULL, NULL }
};

R8_EXPORT int luaopen_r8ext(lua_State *L) {
	luaL_newlib(L, r8_funcs);
	return 1;
}
`

func TestCExtRound8LoadDumpAndFrozenStringPointer(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "r8ext", round8ExtC)

	s := moelua.New()
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("r8ext")

		-- 1. lua_load restores stack top to saved_top + 1 even when lua_Reader leaves scratch values
		local st1, fn1 = m.load_scratch_reader("return 42 + 8", "t")
		assert(st1 == 0 and fn1() == 50, "scratch reader valid chunk failed")
		local st2, err2 = m.load_scratch_reader("return @@@", "t")
		assert(st2 == 3 and type(err2) == "string", "scratch reader syntax error failed")

		-- 2. Uppercase mode "B" accepts binary chunks and rejects text chunks
		local bin = string.dump(function(x) return x * 3 end)
		local stb, fnb = m.load_buf_mode(bin, "B")
		assert(stb == 0 and fnb(7) == 21, "mode 'B' failed to load binary chunk: " .. tostring(stb) .. " " .. tostring(fnb))
		local stt, errt = m.load_buf_mode("return 1", "B")
		assert(stt == 3 and type(errt) == "string", "mode 'B' must reject text chunk: " .. tostring(stt))
		local sttb, fntb = m.load_buf_mode(bin, "tB")
		assert(sttb == 0 and fntb(9) == 27, "mode 'tB' failed on binary chunk")

		-- 3. lua_dump sends (NULL, 0) completion notification after data callback
		local dst1, dc1, fc1, bytes1 = m.dump_contract(function() return 1 end, 0, 0)
		assert(dst1 == 0 and dc1 == 1 and fc1 == 1 and bytes1 > 0, "expected 1 data + 1 finish callback")
		local dst2, dc2, fc2 = m.dump_contract(function() return 1 end, 0, 77)
		assert(dst2 == 77 and dc2 == 1 and fc2 == 1, "expected finish error status 77 propagated")
		local dst3, dc3, fc3 = m.dump_contract(function() return 1 end, 55, 77)
		assert(dst3 == 55 and dc3 == 1 and fc3 == 0, "expected no finish callback when data callback failed")

		-- 4. lua_topointer returns non-NULL distinct pointers for frozen bootstrap strings
		assert(m.frozen_topointer() == true, "lua_topointer failed for frozen strings")

		return "ROUND8_OK"
	`)
	if err != nil {
		t.Fatalf("Round 8 regression test failed: %v", err)
	}
	if got, _ := s.ToString(res[0]); got != "ROUND8_OK" {
		t.Fatalf("expected ROUND8_OK, got %q", got)
	}
}

const round9ExtC = `
#include <stddef.h>
#include <string.h>
#include "lua.h"
#include "lauxlib.h"

#ifdef _WIN32
#define R9_EXPORT __declspec(dllexport)
#else
#define R9_EXPORT LUAMOD_API
#endif

/* Codex Round 9 P2-1: lua_load reader error status (LUA_ERRRUN vs LUA_ERRMEM). */
static const char *r9_err_reader(lua_State *L, void *ud, size_t *sz) {
	int mode = *(int *)ud;
	*sz = 0;
	if (mode == 1) {
		luaL_error(L, "reader-runtime-fail");
	} else if (mode == 2) {
		luaL_error(L, "not enough memory"); /* user message must still be LUA_ERRRUN, not LUA_ERRMEM */
	} else if (mode == 3) {
		/* Genuine memory allocation failure under WithMemoryLimit. */
		lua_newuserdatauv(L, (size_t)(16 * 1024 * 1024), 0);
	}
	return NULL;
}

static int l_load_reader_err(lua_State *L) {
	int mode = (int)luaL_checkinteger(L, 1);
	int st = lua_load(L, r9_err_reader, &mode, "=r9_err_reader", "t");
	lua_pushinteger(L, st);
	lua_insert(L, -2);
	return 2; /* status, err_obj */
}

/* Codex Round 9 P2-2: lua_getlocal / lua_setlocal on active & outer C frames access the live bridge stack. */
static int l_inner_inspect_caller(lua_State *L) {
	lua_Debug ar;
	if (!lua_getstack(L, 1, &ar)) {
		return luaL_error(L, "missing caller C frame at level 1");
	}
	const char *gname = lua_getlocal(L, &ar, 1);
	if (gname == NULL || strcmp(gname, "(C temporary)") != 0) {
		return luaL_error(L, "unexpected caller C local name: %s", gname ? gname : "NULL");
	}
	lua_Integer observed = luaL_checkinteger(L, -1);
	lua_pop(L, 1);

	/* Mutate caller's C stack slot 1 via lua_setlocal */
	lua_pushinteger(L, observed + 100);
	const char *sname = lua_setlocal(L, &ar, 1);
	if (sname == NULL || strcmp(sname, "(C temporary)") != 0) {
		return luaL_error(L, "lua_setlocal on caller C frame failed");
	}
	lua_pushinteger(L, observed);
	return 1;
}

static int l_cframe_locals(lua_State *L) {
	/* arg1 starts as 10; replace slot 1 on bridge C stack with 20 */
	luaL_checkinteger(L, 1);
	lua_pushinteger(L, 20);
	lua_replace(L, 1);

	/* 1. Inspect level 0 (self): must observe mutated 20, NOT stale VM arg 10 */
	lua_Debug ar;
	if (!lua_getstack(L, 0, &ar)) {
		return luaL_error(L, "lua_getstack(L, 0) failed");
	}
	const char *n1 = lua_getlocal(L, &ar, 1);
	if (n1 == NULL || strcmp(n1, "(C temporary)") != 0) {
		return luaL_error(L, "unexpected level-0 C local name");
	}
	lua_Integer seen_self = luaL_checkinteger(L, -1);
	lua_pop(L, 1);

	/* 2. Mutate level 0 slot 1 via lua_setlocal -> 30; subsequent lua_tointeger(L, 1) must read 30 */
	lua_pushinteger(L, 30);
	const char *n2 = lua_setlocal(L, &ar, 1);
	if (n2 == NULL || strcmp(n2, "(C temporary)") != 0) {
		return luaL_error(L, "lua_setlocal level-0 failed");
	}
	lua_Integer after_self_set = lua_tointeger(L, 1);

	/* 3. Out-of-bounds index on C frame must return NULL and preserve stack top */
	int top_before = lua_gettop(L);
	lua_pushinteger(L, 999);
	const char *oob = lua_setlocal(L, &ar, 99);
	if (oob != NULL || lua_gettop(L) != top_before + 1) {
		return luaL_error(L, "out-of-range C lua_setlocal did not preserve stack");
	}
	lua_pop(L, 1);

	/* 4. Call nested C function to inspect & mutate our C frame at level 1 (30 -> 130) */
	lua_pushcfunction(L, l_inner_inspect_caller);
	lua_call(L, 0, 1);
	lua_Integer seen_by_inner = luaL_checkinteger(L, -1);
	lua_pop(L, 1);
	lua_Integer after_inner_set = lua_tointeger(L, 1);

	lua_pushinteger(L, seen_self);
	lua_pushinteger(L, after_self_set);
	lua_pushinteger(L, seen_by_inner);
	lua_pushinteger(L, after_inner_set);
	return 4;
}

static const luaL_Reg r9_funcs[] = {
	{ "load_reader_err", l_load_reader_err },
	{ "cframe_locals", l_cframe_locals },
	{ NULL, NULL }
};

R9_EXPORT int luaopen_r9ext(lua_State *L) {
	luaL_newlib(L, r9_funcs);
	return 1;
}
`

func TestCExtRound9ReaderStatusAndCFrameLocals(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "r9ext", round9ExtC)

	s := moelua.New()
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("r9ext")

		-- 1. Reader luaL_error returns LUA_ERRRUN (2), never LUA_YIELD (1), even with magic OOM string
		local st1, e1 = m.load_reader_err(1)
		assert(st1 == 2 and tostring(e1):find("reader-runtime-fail", 1, true), "expected LUA_ERRRUN(2), got " .. tostring(st1))
		local st2, e2 = m.load_reader_err(2)
		assert(st2 == 2 and tostring(e2):find("not enough memory", 1, true), "user error must be LUA_ERRRUN(2), got " .. tostring(st2))

		-- 2. lua_getlocal / lua_setlocal on level-0 and level-1 C frames access live bridge stack
		local sSelf, aSelf, sInner, aInner = m.cframe_locals(10)
		assert(sSelf == 20, "expected level-0 getlocal=20, got " .. tostring(sSelf))
		assert(aSelf == 30, "expected level-0 after setlocal=30, got " .. tostring(aSelf))
		assert(sInner == 30, "expected level-1 getlocal=30, got " .. tostring(sInner))
		assert(aInner == 130, "expected level-1 after setlocal=130, got " .. tostring(aInner))

		return "ROUND9_OK"
	`)
	if err != nil {
		t.Fatalf("Round 9 regression test failed: %v", err)
	}
	if got, _ := s.ToString(res[0]); got != "ROUND9_OK" {
		t.Fatalf("expected ROUND9_OK, got %q", got)
	}

	// Genuine OOM inside lua_Reader must return LUA_ERRMEM (4).
	sm := moelua.New(moelua.WithMemoryLimit(1 << 20))
	defer sm.Close()
	if err := cext.Enable(sm); err != nil {
		t.Fatalf("Enable mem-limited: %v", err)
	}
	sm.SetGlobal("CP", sm.String(filepath.Join(dir, "?"+extSuffix())))
	res2, err := sm.DoString(`
		package.cpath = CP
		local m = require("r9ext")
		local st, _ = m.load_reader_err(3)
		return st
	`)
	if err != nil {
		t.Fatalf("Round 9 OOM reader test failed: %v", err)
	}
	if got, ok := res2[0].ToInt(); !ok || got != 4 {
		t.Fatalf("expected genuine OOM reader status LUA_ERRMEM(4), got %v (ok=%v)", got, ok)
	}
}

const round10ExtC = `
#include <stddef.h>
#include <string.h>
#include "lua.h"
#include "lauxlib.h"
#include "lualib.h"

#ifdef _WIN32
#define R10_EXPORT __declspec(dllexport)
#else
#define R10_EXPORT LUAMOD_API
#endif

/* Codex Round 10 P2-1: lua_Debug record captured via lua_getstack stays bound to the
 * original activation across nested calls (lua_getinfo, lua_getlocal, lua_setlocal). */
static int l_r10_outer(lua_State *L);

static int l_r10_inner(lua_State *L) {
	lua_Debug *saved = (lua_Debug *)lua_touserdata(L, 1);
	if (saved == NULL) {
		return luaL_error(L, "missing saved lua_Debug");
	}
	if (!lua_getinfo(L, "f", saved)) {
		return luaL_error(L, "lua_getinfo on saved outer ar failed");
	}
	lua_CFunction fn = lua_tocfunction(L, -1);
	lua_pop(L, 1);

	const char *gname = lua_getlocal(L, saved, 1);
	if (gname == NULL) {
		return luaL_error(L, "lua_getlocal on saved outer ar failed");
	}
	lua_Integer old_val = luaL_checkinteger(L, -1);
	lua_pop(L, 1);

	lua_pushinteger(L, old_val + 7);
	if (lua_setlocal(L, saved, 1) == NULL) {
		return luaL_error(L, "lua_setlocal on saved outer ar failed");
	}

	lua_pushboolean(L, fn == l_r10_outer);
	lua_pushinteger(L, old_val);
	return 2;
}

static int l_r10_outer(lua_State *L) {
	luaL_checkinteger(L, 1);
	lua_Debug saved;
	if (!lua_getstack(L, 0, &saved)) {
		return luaL_error(L, "lua_getstack(0) failed");
	}
	lua_pushcfunction(L, l_r10_inner);
	lua_pushlightuserdata(L, &saved);
	lua_call(L, 1, 2);
	int same_fn = lua_toboolean(L, -2);
	lua_Integer seen = lua_tointeger(L, -1);
	lua_pop(L, 2);
	lua_Integer updated = lua_tointeger(L, 1);

	lua_pushboolean(L, same_fn);
	lua_pushinteger(L, seen);
	lua_pushinteger(L, updated);
	return 3;
}

/* Codex Round 10 P2-2: Automatic GC safepoints keep memory bounded when a single C
 * invocation allocates and discards thousands of temporary userdata payloads. */
static int l_r10_alloc_churn(lua_State *L) {
	int count = (int)luaL_checkinteger(L, 1);
	size_t sz = (size_t)luaL_checkinteger(L, 2);
	lua_Integer peak_kb = 0;
	for (int i = 0; i < count; i++) {
		void *p = lua_newuserdatauv(L, sz, 0);
		((unsigned char *)p)[0] = (unsigned char)(i & 0xFF);
		lua_pop(L, 1);
		if ((i & 63) == 63) {
			lua_Integer cur_kb = lua_gc(L, LUA_GCCOUNT);
			if (cur_kb > peak_kb) {
				peak_kb = cur_kb;
			}
		}
	}
	lua_Integer end_kb = lua_gc(L, LUA_GCCOUNT);
	lua_pushinteger(L, peak_kb);
	lua_pushinteger(L, end_kb);
	return 2;
}

/* Codex Round 10 P2-3: luaL_openselectedlibs / luaL_openlibs / luaopen_* on a standalone luaL_newstate(). */
static int l_r10_standalone_openlibs(lua_State *L) {
	lua_State *S = luaL_newstate();
	if (S == NULL) {
		return luaL_error(L, "luaL_newstate failed");
	}
	/* Open base, package, math eagerly and preload string */
	luaL_openselectedlibs(S, LUA_GLIBK | LUA_LOADLIBK | LUA_MATHLIBK, LUA_STRLIBK);
	const char *code =
		"assert(math.floor(3.9) == 3)\n"
		"assert(string == nil, 'string should only be preloaded')\n"
		"local str = require('string')\n"
		"assert(str.upper('moelua') == 'MOELUA')\n"
		"return str.format('%d:%s', math.floor(42.7), str.upper('ok'))\n";
	int st = luaL_dostring(S, code);
	if (st != LUA_OK) {
		const char *err = lua_tostring(S, -1);
		lua_pushstring(L, err ? err : "standalone error");
		lua_close(S);
		return lua_error(L);
	}
	size_t rlen = 0;
	const char *res = lua_tolstring(S, -1, &rlen);
	lua_pushlstring(L, res, rlen);
	lua_close(S);

	/* Also verify luaL_openlibs + clearing math/package.loaded.math + reopening via luaL_requiref,
	 * plus luaL_requiref(..., glb=0) not polluting _G. */
	lua_State *S2 = luaL_newstate();
	luaL_openlibs(S2);
	if (luaL_dostring(S2, "math = nil; package.loaded.math = nil; table = nil; package.loaded.table = nil") != LUA_OK) {
		const char *err = lua_tostring(S2, -1);
		lua_pushstring(L, err ? err : "S2 clear error");
		lua_close(S2);
		return lua_error(L);
	}
	luaL_requiref(S2, "math", luaopen_math, 1);
	lua_pop(S2, 1);
	luaL_requiref(S2, "table", luaopen_table, 0); /* glb=0: must NOT set _G.table */
	lua_setglobal(S2, "my_tbl");
	if (luaL_dostring(S2, "assert(table == nil, 'glb=0 polluted _G'); assert(math.floor(9.9) == 9); return my_tbl.concat({'a','b','c'}, '-')") != LUA_OK) {
		const char *err = lua_tostring(S2, -1);
		lua_pushstring(L, err ? err : "S2 error");
		lua_close(S2);
		return lua_error(L);
	}
	size_t rlen2 = 0;
	const char *res2 = lua_tolstring(S2, -1, &rlen2);
	lua_pushlstring(L, res2, rlen2);
	lua_close(S2);
	return 2;
}

static const luaL_Reg r10_funcs[] = {
	{ "outer", l_r10_outer },
	{ "alloc_churn", l_r10_alloc_churn },
	{ "standalone_openlibs", l_r10_standalone_openlibs },
	{ NULL, NULL }
};

R10_EXPORT int luaopen_r10ext(lua_State *L) {
	luaL_newlib(L, r10_funcs);
	return 1;
}
`

func TestCExtRound10DebugStabilityGCSafepointAndOpenLibs(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "r10ext", round10ExtC)

	s := moelua.New()
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("r10ext")

		-- 1. Saved lua_Debug remains bound to outer activation across nested C calls
		local sameFn, seen, updated = m.outer(35)
		assert(sameFn == true, "saved lua_Debug did not resolve back to outer function")
		assert(seen == 35, "expected saved outer local=35, got " .. tostring(seen))
		assert(updated == 42, "expected outer slot updated to 42 via saved lua_Debug, got " .. tostring(updated))

		-- 2. Automatic GC safepoints keep 4096 * 8 KiB (32 MiB) temporary userdata churn bounded
		local peakKB, endKB = m.alloc_churn(4096, 8192)
		assert(peakKB < 8192, "automatic GC did not reclaim temporary userdata during C loop: peakKB=" .. tostring(peakKB))
		assert(endKB < 8192, "expected bounded end memory, got endKB=" .. tostring(endKB))

		-- 3. luaL_openselectedlibs / luaL_openlibs / luaopen_* work on standalone luaL_newstate()
		local r1, r2 = m.standalone_openlibs()
		assert(r1 == "42:OK", "unexpected luaL_openselectedlibs result: " .. tostring(r1))
		assert(r2 == "a-b-c", "unexpected luaL_openlibs result: " .. tostring(r2))

		return "ROUND10_OK"
	`)
	if err != nil {
		t.Fatalf("Round 10 regression test failed: %v", err)
	}
	if got, _ := s.ToString(res[0]); got != "ROUND10_OK" {
		t.Fatalf("expected ROUND10_OK, got %q", got)
	}
}

const round11ExtC = `
#include "lua.h"
#include "lauxlib.h"

#ifdef _WIN32
#define R11_EXPORT __declspec(dllexport)
#else
#define R11_EXPORT LUAMOD_API
#endif

static int l_resume_and_status(lua_State *L) {
	luaL_checktype(L, 1, LUA_TFUNCTION);
	lua_State *co = lua_newthread(L);
	lua_pushvalue(L, 1);
	lua_xmove(L, co, 1);
	int nres = 0;
	int r_st = lua_resume(co, L, 0, &nres);
	int s_after = lua_status(co);
	int c_st = lua_closethread(co, L);
	int s_reset = lua_status(co);
	lua_pushinteger(L, r_st);
	lua_pushinteger(L, s_after);
	lua_pushinteger(L, c_st);
	lua_pushinteger(L, s_reset);
	return 4;
}

/* Codex Round 12 P2: lua_toclose(co, idx) on a coroutine's C stack must run __close on lua_closethread. */
static int l_coro_ctbc_reset(lua_State *L) {
	/* arg1 = closeable obj1, arg2 = closeable obj2 */
	lua_State *co = lua_newthread(L);
	lua_pushvalue(L, 1);
	lua_pushvalue(L, 2);
	lua_xmove(L, co, 2);
	lua_toclose(co, 1);
	lua_toclose(co, 2);
	int st = lua_closethread(co, L);
	int top_after = lua_gettop(co);
	if (st != LUA_OK && top_after > 0) {
		lua_xmove(co, L, 1); /* move error object to L */
	} else {
		lua_pushnil(L);
	}
	lua_pushinteger(L, st);
	lua_pushinteger(L, top_after);
	return 3; /* err_or_nil, status, top_after */
}

static const luaL_Reg r11_funcs[] = {
	{ "resume_and_status", l_resume_and_status },
	{ "coro_ctbc_reset", l_coro_ctbc_reset },
	{ NULL, NULL }
};

R11_EXPORT int luaopen_r11ext(lua_State *L) {
	luaL_newlib(L, r11_funcs);
	return 1;
}
`

func TestCExtRound11CoroResumeAndStatusMemError(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "r11ext", round11ExtC)

	s := moelua.New(moelua.WithMemoryLimit(1 << 20))
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("r11ext")

		-- 1. Genuine OOM inside coroutine returns LUA_ERRMEM (4) from lua_resume, lua_status, and lua_closethread, then resets to LUA_OK (0)
		local rMem, sMem, cMem, sReset1 = m.resume_and_status(function()
			local big = {}
			for i = 1, 100000 do
				big[i] = string.rep("x", 1024)
			end
		end)
		assert(rMem == 4, "expected lua_resume OOM status LUA_ERRMEM(4), got " .. tostring(rMem))
		assert(sMem == 4, "expected lua_status OOM status LUA_ERRMEM(4), got " .. tostring(sMem))
		assert(cMem == 4, "expected lua_closethread OOM status LUA_ERRMEM(4), got " .. tostring(cMem))
		assert(sReset1 == 0, "expected lua_status after reset LUA_OK(0), got " .. tostring(sReset1))

		-- 2. User error("not enough memory") must stay LUA_ERRRUN (2) in lua_resume and lua_status
		local rRun, sRun, cRun, sReset2 = m.resume_and_status(function()
			error("not enough memory", 0)
		end)
		assert(rRun == 2, "expected user error lua_resume LUA_ERRRUN(2), got " .. tostring(rRun))
		assert(sRun == 2, "expected user error lua_status LUA_ERRRUN(2), got " .. tostring(sRun))
		assert(cRun == 2, "expected user error lua_closethread LUA_ERRRUN(2), got " .. tostring(cRun))
		assert(sReset2 == 0, "expected lua_status after reset LUA_OK(0), got " .. tostring(sReset2))

		-- 3. lua_toclose(co, idx) runs __close in LIFO order on lua_closethread and propagates errors
		local log = {}
		local o1 = setmetatable({}, { __close = function(_, e) log[#log + 1] = "o1:" .. tostring(e) end })
		local o2 = setmetatable({}, { __close = function(_, e) log[#log + 1] = "o2:" .. tostring(e) end })
		local err1, st1, top1 = m.coro_ctbc_reset(o1, o2)
		assert(st1 == 0 and err1 == nil and top1 == 0, "expected clean ctbc reset")
		assert(#log == 2 and log[1] == "o2:nil" and log[2] == "o1:nil", "unexpected LIFO close order: " .. table.concat(log, ","))

		local log2 = {}
		local f1 = setmetatable({}, { __close = function(_, e) log2[#log2 + 1] = "f1:" .. tostring(e) end })
		local f2 = setmetatable({}, { __close = function() log2[#log2 + 1] = "f2"; error("ctbc-boom", 0) end })
		local err2, st2 = m.coro_ctbc_reset(f1, f2)
		assert(st2 == 2 and err2 == "ctbc-boom", "expected LUA_ERRRUN(2) with ctbc-boom, got " .. tostring(st2) .. " " .. tostring(err2))
		assert(#log2 == 2 and log2[1] == "f2" and log2[2] == "f1:ctbc-boom", "expected error forwarded to outer __close: " .. table.concat(log2, ","))

		return "ROUND11_OK"
	`)
	if err != nil {
		t.Fatalf("Round 11 coro status test failed: %v", err)
	}
	if got, _ := s.ToString(res[0]); got != "ROUND11_OK" {
		t.Fatalf("expected ROUND11_OK, got %q", got)
	}
}

const round14ExtC = `
#include <stdlib.h>
#include <string.h>
#include "lua.h"
#include "lauxlib.h"

#ifdef _WIN32
#define R14_EXPORT __declspec(dllexport)
#else
#define R14_EXPORT LUAMOD_API
#endif

/* Codex Round 14 P2-1: lua_load failing to allocate its diagnostic string under tight
 * memory limit must STILL push an error object (top == before + 1) and return LUA_ERRMEM. */
static int l_push_fresh_str(lua_State *L) {
	size_t sz = (size_t)lua_tointeger(L, 1);
	int seq = (int)lua_tointeger(L, 2);
	char *buf = (char *)malloc(sz);
	if (!buf) return luaL_error(L, "malloc failed");
	memset(buf, 'A', sz);
	/* Unique 16-byte prefix so intern table never deduplicates filler strings. */
	for (size_t i = 0; i < 16 && i < sz; i++) {
		buf[i] = (char)('a' + ((seq >> (i & 7)) ^ (int)i) % 26);
	}
	lua_pushlstring(L, buf, sz);
	free(buf);
	return 1;
}

static int l_load_tight_mem(lua_State *L) {
	(void)luaL_checkinteger(L, 1);
	/* Preallocate filler table and push sentinel BEFORE tightening memory. */
	lua_createtable(L, 128, 0);          /* idx 2: pinned filler table */
	lua_pushliteral(L, "sentinel_below_load"); /* idx 3: sentinel right below lua_load */
	lua_gc(L, LUA_GCCOLLECT);

	/* Binary step-down using fresh strings down to 16 bytes inside lua_pcall.
	 * Once a 16-byte string fails with LUA_ERRMEM, remaining headroom is guaranteed
	 * strictly smaller than the 42-byte "attempt to load a text chunk (mode is 'b')" string. */
	lua_Integer n = 0;
	int seq = 1;
	for (size_t sz = 512u * 1024u; sz >= 16u; sz /= 2u) {
		for (int rep = 0; rep < 8; rep++) {
			lua_pushcfunction(L, l_push_fresh_str);
			lua_pushinteger(L, (lua_Integer)sz);
			lua_pushinteger(L, seq++);
			int pst = lua_pcall(L, 2, 1, 0);
			if (pst != LUA_OK) {
				lua_pop(L, 1); /* pop OOM error */
				break;
			}
			lua_rawseti(L, 2, ++n);
		}
	}

	int before = lua_gettop(L);
	int st = luaL_loadbufferx(L, "return 1", 8, "=r14", "b");
	int after = lua_gettop(L);

	int delta = after - before;
	int err_is_str = (after > before && lua_type(L, -1) == LUA_TSTRING);
	const char *below = lua_tostring(L, before);
	int below_intact = (below != NULL && strcmp(below, "sentinel_below_load") == 0);
	lua_settop(L, 1); /* drop pinned filler table so subsequent allocations succeed */
	lua_gc(L, LUA_GCCOLLECT);

	lua_pushinteger(L, st);
	lua_pushinteger(L, delta);
	lua_pushboolean(L, err_is_str);
	lua_pushboolean(L, below_intact);
	return 4;
}

/* Codex Round 14 P2-2: lua_getglobal / lua_setglobal must enforce WithMemoryLimit when interning dynamic names. */
static int l_big_global_op(lua_State *L) {
	size_t sz = (size_t)luaL_checkinteger(L, 1);
	int do_set = lua_toboolean(L, 2);
	char *name = (char *)malloc(sz + 1);
	if (!name) return luaL_error(L, "malloc failed");
	memset(name, 'G', sz);
	name[sz] = '\0';
	if (do_set) {
		lua_pushinteger(L, 123);
		lua_setglobal(L, name);
	} else {
		lua_getglobal(L, name);
	}
	free(name);
	return 0;
}

static int l_pcall_big_global(lua_State *L) {
	lua_Integer sz = luaL_checkinteger(L, 1);
	int do_set = lua_toboolean(L, 2);
	lua_pushcfunction(L, l_big_global_op);
	lua_pushinteger(L, sz);
	lua_pushboolean(L, do_set);
	int st = lua_pcall(L, 2, 0, 0);
	lua_pushinteger(L, st);
	return 1;
}

static const luaL_Reg r14_funcs[] = {
	{ "load_tight_mem", l_load_tight_mem },
	{ "pcall_big_global", l_pcall_big_global },
	{ NULL, NULL }
};

R14_EXPORT int luaopen_r14ext(lua_State *L) {
	luaL_newlib(L, r14_funcs);
	return 1;
}
`

func TestCExtRound14LoadMemErrStackAndGlobalMemLimit(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "r14ext", round14ExtC)

	s := moelua.New(moelua.WithMemoryLimit(1 << 20))
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("r14ext")

		-- 1. lua_load mode error when remaining budget cannot allocate diagnostic string -> must return LUA_ERRMEM(4) AND push 1 error string
		local st, delta, isStr, intact = m.load_tight_mem(1024 * 1024)
		assert(st == 4, "expected LUA_ERRMEM(4), got " .. tostring(st))
		assert(delta == 1, "expected stack delta +1 on LUA_ERRMEM, got " .. tostring(delta))
		assert(isStr == true, "expected pushed error string on LUA_ERRMEM")
		assert(intact == true, "expected value below lua_load slot to remain intact")

		-- 2. Oversized lua_getglobal / lua_setglobal names fail with LUA_ERRMEM(4) under WithMemoryLimit
		local stGet = m.pcall_big_global(2 * 1024 * 1024, false)
		assert(stGet == 4, "expected lua_getglobal oversized name to return LUA_ERRMEM(4), got " .. tostring(stGet))
		local stSet = m.pcall_big_global(2 * 1024 * 1024, true)
		assert(stSet == 4, "expected lua_setglobal oversized name to return LUA_ERRMEM(4), got " .. tostring(stSet))

		return "ROUND14_OK"
	`)
	if err != nil {
		t.Fatalf("Round 14 mem-limit test failed: %v", err)
	}
	if got, _ := s.ToString(res[0]); got != "ROUND14_OK" {
		t.Fatalf("expected ROUND14_OK, got %q", got)
	}
}

const round15ExtC = `
#include <stdlib.h>
#include <string.h>
#include "lua.h"
#include "lauxlib.h"
#include "lualib.h"

#ifdef _WIN32
#define R15_EXPORT __declspec(dllexport)
#else
#define R15_EXPORT LUAMOD_API
#endif

/* 1. Syntax error whose chunk name or source text contains "not enough memory" -> LUA_ERRSYNTAX (3). */
static int l_load_named_syntax(lua_State *L) {
	size_t slen = 0;
	const char *src = luaL_checklstring(L, 1, &slen);
	const char *name = luaL_checkstring(L, 2);
	int st = luaL_loadbufferx(L, src, slen, name, "t");
	lua_pushinteger(L, st);
	lua_insert(L, -2);
	return 2;
}

/* 2. lua_getinfo(">L") under tight memory must raise LUA_ERRMEM (4), never return nil/partial table. */
static int l_push_r15_filler(lua_State *L) {
	size_t sz = (size_t)lua_tointeger(L, 1);
	int seq = (int)lua_tointeger(L, 2);
	char *buf = (char *)malloc(sz);
	if (!buf) return luaL_error(L, "malloc failed");
	memset(buf, 'B', sz);
	for (size_t i = 0; i < 16 && i < sz; i++) {
		buf[i] = (char)('a' + ((seq >> (i & 7)) ^ (int)i) % 26);
	}
	lua_pushlstring(L, buf, sz);
	free(buf);
	return 1;
}

static int l_getinfo_L_raw(lua_State *L) {
	lua_Debug ar;
	memset(&ar, 0, sizeof(ar));
	int ok = lua_getinfo(L, ">L", &ar);
	lua_pushboolean(L, ok);
	lua_insert(L, -2);
	return 2;
}

static int l_getinfo_L_tight_mem(lua_State *L) {
	luaL_checktype(L, 1, LUA_TFUNCTION);
	size_t min_step = (size_t)luaL_optinteger(L, 2, 16);
	lua_settop(L, 2);
	lua_createtable(L, 128, 0);              /* idx 3: filler */
	lua_pushcfunction(L, l_getinfo_L_raw);   /* idx 4: pre-allocated C func */
	lua_pushcfunction(L, l_push_r15_filler); /* idx 5: pre-allocated filler helper */
	lua_gc(L, LUA_GCCOLLECT);

	lua_Integer n = 0;
	int seq = 1;
	for (size_t sz = 512u * 1024u; sz >= min_step; sz /= 2u) {
		for (int rep = 0; rep < 8; rep++) {
			lua_pushvalue(L, 5);
			lua_pushinteger(L, (lua_Integer)sz);
			lua_pushinteger(L, seq++);
			int pst = lua_pcall(L, 2, 1, 0);
			if (pst != LUA_OK) {
				lua_pop(L, 1);
				break;
			}
			lua_rawseti(L, 3, ++n);
		}
	}

	lua_pushvalue(L, 4);
	lua_pushvalue(L, 1);
	int st = lua_pcall(L, 1, 2, 0);

	lua_settop(L, 1); /* drop filler table */
	lua_gc(L, LUA_GCCOLLECT);
	lua_pushinteger(L, st);
	return 1;
}

/* 3. C-created coroutines (lua_newthread + lua_xmove) handed back to Lua/Go. */
static int l_c_coro_body(lua_State *L) {
	lua_Integer x = luaL_checkinteger(L, 1);
	lua_pushinteger(L, x * 10);
	return 1;
}

static int l_make_coro_xmove(lua_State *L) {
	lua_State *co = lua_newthread(L);
	if (lua_gettop(L) >= 2) {
		lua_pushvalue(L, 1);
		lua_xmove(L, co, 1);
	}
	return 1; /* returns co */
}

static int l_make_c_coro(lua_State *L) {
	lua_State *co = lua_newthread(L);
	lua_pushcfunction(L, l_c_coro_body);
	lua_xmove(L, co, 1);
	return 1;
}

static int l_reset_and_reload_coro(lua_State *L) {
	lua_State *co = lua_tothread(L, 1);
	luaL_argcheck(L, co != NULL, 1, "thread expected");
	luaL_checktype(L, 2, LUA_TFUNCTION);
	int st = lua_closethread(co, L);
	lua_pushvalue(L, 2);
	lua_xmove(L, co, 1);
	lua_pushinteger(L, st);
	return 1;
}

/* 4. Independent luaL_newstate() environment path handling. */
static int l_newstate_pkg_paths(lua_State *L) {
	int set_noenv = lua_toboolean(L, 1);
	lua_State *S = luaL_newstate();
	if (S == NULL) {
		return luaL_error(L, "luaL_newstate returned NULL");
	}
	if (set_noenv) {
		lua_pushboolean(S, 1);
		lua_setfield(S, LUA_REGISTRYINDEX, "LUA_NOENV");
	}
	luaL_openlibs(S);
	lua_getglobal(S, "package");
	lua_getfield(S, -1, "path");
	size_t plen = 0;
	const char *p = lua_tolstring(S, -1, &plen);
	lua_pushlstring(L, p ? p : "", plen);
	lua_pop(S, 1);
	lua_getfield(S, -1, "cpath");
	size_t clen = 0;
	const char *cp = lua_tolstring(S, -1, &clen);
	lua_pushlstring(L, cp ? cp : "", clen);
	lua_close(S);
	return 2;
}

/* 5. Upvalue identity consistency between lua_upvalueid / lua_pushlightuserdata / rawgetp / rawsetp and debug.upvalueid. */
static int l_c_closure_body(lua_State *L) {
	lua_pushvalue(L, lua_upvalueindex(1));
	return 1;
}

static int l_make_c_closure(lua_State *L) {
	lua_pushvalue(L, 1);
	lua_pushcclosure(L, l_c_closure_body, 1);
	return 1;
}

static int l_push_upval_id(lua_State *L) {
	int n = (int)luaL_checkinteger(L, 2);
	void *id = lua_upvalueid(L, 1, n);
	lua_pushlightuserdata(L, id);
	return 1;
}

static int l_rawgetp_upval_id(lua_State *L) {
	int n = (int)luaL_checkinteger(L, 3);
	void *id = lua_upvalueid(L, 2, n);
	lua_rawgetp(L, 1, id);
	return 1;
}

static int l_rawsetp_upval_id(lua_State *L) {
	int n = (int)luaL_checkinteger(L, 3);
	void *id = lua_upvalueid(L, 2, n);
	lua_pushvalue(L, 4);
	lua_rawsetp(L, 1, id);
	return 0;
}

static int l_push_small_lud(lua_State *L) {
	lua_Integer v = luaL_checkinteger(L, 1);
	lua_pushlightuserdata(L, (void *)(uintptr_t)v);
	return 1;
}

static const luaL_Reg r15_funcs[] = {
	{ "load_named_syntax", l_load_named_syntax },
	{ "getinfo_L_tight_mem", l_getinfo_L_tight_mem },
	{ "make_coro_xmove", l_make_coro_xmove },
	{ "make_c_coro", l_make_c_coro },
	{ "reset_and_reload_coro", l_reset_and_reload_coro },
	{ "newstate_pkg_paths", l_newstate_pkg_paths },
	{ "make_c_closure", l_make_c_closure },
	{ "push_upval_id", l_push_upval_id },
	{ "rawgetp_upval_id", l_rawgetp_upval_id },
	{ "rawsetp_upval_id", l_rawsetp_upval_id },
	{ "push_small_lud", l_push_small_lud },
	{ NULL, NULL }
};

R15_EXPORT int luaopen_r15ext(lua_State *L) {
	luaL_newlib(L, r15_funcs);
	return 1;
}
`

func TestCExtRound15LoadTypeActiveLinesCoroEnvAndUpvalID(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "r15ext", round15ExtC)

	t.Setenv("LUA_PATH_5_5", "/r15_custom_path/?.lua")
	t.Setenv("LUA_CPATH_5_5", "/r15_custom_cpath/?.so")

	// Part A: findings 1, 3, 4, 5 in both interpreter and JIT modes.
	for _, useJIT := range []bool{false, true} {
		var opts []moelua.Option
		if useJIT {
			opts = append(opts, moelua.WithJIT())
		}
		s := moelua.New(opts...)
		if err := cext.Enable(s); err != nil {
			s.Close()
			t.Fatalf("Enable (jit=%v): %v", useJIT, err)
		}
		s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
		res, err := s.DoString(`
			package.cpath = CP
			local m = require("r15ext")

			-- 1. Syntax error with "not enough memory" in chunk name or source -> LUA_ERRSYNTAX(3), not LUA_ERRMEM(4)
			local st1, err1 = m.load_named_syntax("return @@@", "@not enough memory.lua")
			assert(st1 == 3, "expected LUA_ERRSYNTAX(3) for chunk name, got " .. tostring(st1) .. " err=" .. tostring(err1))
			local st2, err2 = m.load_named_syntax("local x = 'not enough memory' +", "=src_mem")
			assert(st2 == 3, "expected LUA_ERRSYNTAX(3) for source text, got " .. tostring(st2) .. " err=" .. tostring(err2))

			-- 3. C-created coroutines via lua_newthread + lua_xmove work with Lua coroutine.status/resume
			local co = m.make_coro_xmove(function(a, b)
				local c = coroutine.yield(a + b)
				return c * 2
			end)
			assert(coroutine.status(co) == "suspended", "expected suspended, got " .. coroutine.status(co))
			local ok1, v1 = coroutine.resume(co, 10, 20)
			assert(ok1 and v1 == 30, "first resume failed: " .. tostring(ok1) .. " " .. tostring(v1))
			assert(coroutine.status(co) == "suspended", "expected suspended after yield, got " .. coroutine.status(co))
			local ok2, v2 = coroutine.resume(co, 21)
			assert(ok2 and v2 == 42, "second resume failed: " .. tostring(ok2) .. " " .. tostring(v2))
			assert(coroutine.status(co) == "dead", "expected dead after return, got " .. coroutine.status(co))

			-- Reset via lua_closethread and reload via lua_xmove -> resumable from Lua again
			local rst = m.reset_and_reload_coro(co, function(x) return x + 100 end)
			assert(rst == 0, "expected LUA_OK on reset, got " .. tostring(rst))
			assert(coroutine.status(co) == "suspended", "expected suspended after reset+xmove, got " .. coroutine.status(co))
			local okR, vR = coroutine.resume(co, 5)
			assert(okR and vR == 105, "resume after reset failed: " .. tostring(okR) .. " " .. tostring(vR))

			-- C-function coroutine created via lua_newthread + lua_xmove
			local cco = m.make_c_coro()
			assert(coroutine.status(cco) == "suspended", "expected suspended for cco, got " .. coroutine.status(cco))
			local okC, vC = coroutine.resume(cco, 7)
			assert(okC and vC == 70, "resume C-fn coro failed: " .. tostring(okC) .. " " .. tostring(vC))
			assert(coroutine.status(cco) == "dead", "expected dead for cco after return")

			-- Empty lua_newthread (no xmove) reports dead
			local eco = m.make_coro_xmove()
			assert(coroutine.status(eco) == "dead", "expected dead for empty thread, got " .. coroutine.status(eco))
			local okE, msgE = coroutine.resume(eco)
			assert(not okE and tostring(msgE):find("dead", 1, true), "expected dead resume error, got " .. tostring(msgE))

			-- 4. Independent luaL_newstate honors LUA_PATH_5_5 / LUA_CPATH_5_5 unless LUA_NOENV is set
			local pEnv, cpEnv = m.newstate_pkg_paths(false)
			assert(pEnv == "/r15_custom_path/?.lua", "expected custom LUA_PATH_5_5, got " .. tostring(pEnv))
			assert(cpEnv == "/r15_custom_cpath/?.so", "expected custom LUA_CPATH_5_5, got " .. tostring(cpEnv))
			local pNoEnv, cpNoEnv = m.newstate_pkg_paths(true)
			assert(pNoEnv ~= "/r15_custom_path/?.lua", "expected LUA_NOENV to skip LUA_PATH_5_5, got " .. tostring(pNoEnv))
			assert(cpNoEnv ~= "/r15_custom_cpath/?.so", "expected LUA_NOENV to skip LUA_CPATH_5_5, got " .. tostring(cpNoEnv))

			-- 5. lua_upvalueid + lua_pushlightuserdata / rawgetp / rawsetp match debug.upvalueid
			local uv = 99
			local lfn = function() return uv end
			local cfn = m.make_c_closure("cuv")
			for _, pair in ipairs({ {lfn, "lua"}, {cfn, "c"} }) do
				local fn, tag = pair[1], pair[2]
				local lid = debug.upvalueid(fn, 1)
				local cid = m.push_upval_id(fn, 1)
				assert(rawequal(lid, cid), tag .. ": rawequal(debug.upvalueid, push_upval_id) failed")
				assert(lid == cid, tag .. ": debug.upvalueid == push_upval_id failed")
				-- Exercise hot loop equality so JIT OP_EQ path is covered too
				local eqCount = 0
				for i = 1, 200 do
					if lid == cid then eqCount = eqCount + 1 end
				end
				assert(eqCount == 200, tag .. ": JIT OP_EQ mismatch: " .. tostring(eqCount))
				local tbl = {}
				tbl[lid] = "via_lua_" .. tag
				assert(tbl[cid] == "via_lua_" .. tag, tag .. ": tbl[cid] lookup failed")
				assert(m.rawgetp_upval_id(tbl, fn, 1) == "via_lua_" .. tag, tag .. ": lua_rawgetp lookup failed")
				m.rawsetp_upval_id(tbl, fn, 1, "via_c_" .. tag)
				assert(tbl[lid] == "via_c_" .. tag, tag .. ": lua_rawsetp -> tbl[lid] failed")
				assert(lid ~= m.push_small_lud(1), tag .. ": upvalueid collided with small sentinel (void*)1")
			end

			return "ROUND15_PARTA_OK", m.make_coro_xmove(function(x) return x + 1 end)
		`)
		if err != nil {
			s.Close()
			t.Fatalf("Round 15 Part A (jit=%v) failed: %v", useJIT, err)
		}
		if got, _ := s.ToString(res[0]); got != "ROUND15_PARTA_OK" {
			s.Close()
			t.Fatalf("expected ROUND15_PARTA_OK, got %q", got)
		}
		// Verify Go-side Thread.StatusString and Thread.Resume on the returned C-created coroutine too.
		th := s.ThreadOf(res[1])
		if th == nil || th.StatusString() != "suspended" {
			s.Close()
			t.Fatalf("expected Go ThreadOf suspended, got th=%v status=%v", th, th.StatusString())
		}
		goRes, yielded, rerr := th.Resume(moelua.Int(41))
		if rerr != nil || yielded || len(goRes) != 1 || goRes[0].Int() != 42 {
			s.Close()
			t.Fatalf("Go th.Resume on C-created coro failed (jit=%v): res=%v yielded=%v err=%v", useJIT, goRes, yielded, rerr)
		}
		s.Close()
	}

	// Part B: finding 2 — lua_getinfo(">L") under tight WithMemoryLimit must raise LUA_ERRMEM(4).
	s := moelua.New(moelua.WithMemoryLimit(1 << 20))
	defer s.Close()
	if err := cext.Enable(s); err != nil {
		t.Fatalf("Enable Part B: %v", err)
	}
	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
	res, err := s.DoString(`
		package.cpath = CP
		local m = require("r15ext")
		local target = function(x)
			local a = x + 1
			local b = a + 2
			local c = b + 3
			return c
		end
		-- Case 2a: TryNewTable fails under <16B headroom
		local st1 = m.getinfo_L_tight_mem(target, 16)
		assert(st1 == 4, "expected lua_getinfo('>L') TryNewTable OOM -> LUA_ERRMEM(4), got " .. tostring(st1))
		-- Case 2b: TryNewTable(0, 16) succeeds under ~1024B headroom, then RawSetInt hash growth fails on a 120-line function
		local lines = { "return function(x)" }
		for i = 1, 120 do
			lines[#lines + 1] = "  x = x + " .. i
		end
		lines[#lines + 1] = "  return x"
		lines[#lines + 1] = "end"
		local bigFn = assert(load(table.concat(lines, "\n")))()
		local st2 = m.getinfo_L_tight_mem(bigFn, 1024)
		assert(st2 == 4, "expected lua_getinfo('>L') RawSetInt OOM -> LUA_ERRMEM(4), got " .. tostring(st2))
		return "ROUND15_PARTB_OK"
	`)
	if err != nil {
		t.Fatalf("Round 15 Part B failed: %v", err)
	}
	if got, _ := s.ToString(res[0]); got != "ROUND15_PARTB_OK" {
		t.Fatalf("expected ROUND15_PARTB_OK, got %q", got)
	}
}

const round16ExtC = `
#include <stdint.h>
#include <string.h>
#include "lua.h"
#include "lauxlib.h"

#ifdef _WIN32
#define R16_EXPORT __declspec(dllexport)
#else
#define R16_EXPORT LUAMOD_API
#endif

/* 1. C function with lua_toclose + OOM must preserve LUA_ERRMEM (4) when __close succeeds. */
static int l_tbc_then_oom(lua_State *L) {
	lua_pushvalue(L, 1);
	lua_toclose(L, -1);
	lua_newuserdatauv(L, 2u * 1024u * 1024u, 0);
	return 0;
}

static int l_pcall_tbc_then_oom(lua_State *L) {
	lua_pushcfunction(L, l_tbc_then_oom);
	lua_pushvalue(L, 1);
	int st = lua_pcall(L, 1, 0, 0);
	lua_pushinteger(L, st);
	lua_insert(L, -2);
	return 2;
}

/* 2. LUA_EXTRASPACE read/write helpers for creation-time snapshot test. */
static int l_set_extra(lua_State *L) {
	uintptr_t v = (uintptr_t)luaL_checkinteger(L, 1);
	*(void **)lua_getextraspace(L) = (void *)v;
	return 0;
}

static int l_get_extra(lua_State *L) {
	uintptr_t v = (uintptr_t)(*(void **)lua_getextraspace(L));
	lua_pushinteger(L, (lua_Integer)v);
	return 1;
}

/* 3. lua_concat with many repeated copies of one live string must preflight budget before copying. */
static int l_concat_bomb_inner(lua_State *L) {
	int copies = (int)luaL_checkinteger(L, 2);
	if (!lua_checkstack(L, copies + 4)) {
		return luaL_error(L, "checkstack failed");
	}
	for (int i = 0; i < copies; i++) {
		lua_pushvalue(L, 1);
	}
	lua_concat(L, copies);
	return 1;
}

static int l_pcall_concat_bomb(lua_State *L) {
	lua_pushcfunction(L, l_concat_bomb_inner);
	lua_pushvalue(L, 1);
	lua_pushvalue(L, 2);
	int st = lua_pcall(L, 2, 1, 0);
	lua_pushinteger(L, st);
	return 1;
}

static const luaL_Reg r16_funcs[] = {
	{ "tbc_then_oom", l_tbc_then_oom },
	{ "pcall_tbc_then_oom", l_pcall_tbc_then_oom },
	{ "set_extra", l_set_extra },
	{ "get_extra", l_get_extra },
	{ "pcall_concat_bomb", l_pcall_concat_bomb },
	{ NULL, NULL }
};

R16_EXPORT int luaopen_r16ext(lua_State *L) {
	luaL_newlib(L, r16_funcs);
	return 1;
}
`

func TestCExtRound16TBCMemErrExtraSpaceSnapshotAndConcatBudget(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "r16ext", round16ExtC)

	// Part A: creation-time LUA_EXTRASPACE snapshots for coroutine.create / coroutine.wrap.
	{
		s := moelua.New()
		defer s.Close()
		if err := cext.Enable(s); err != nil {
			t.Fatalf("Enable Part A: %v", err)
		}
		s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
		res, err := s.DoString(`
			package.cpath = CP
			local m = require("r16ext")

			-- Coroutine created while main extraspace == 0 must stay 0 even after main changes
			local coZero = coroutine.create(function() return m.get_extra() end)

			m.set_extra(0x11112222)
			local coA = coroutine.create(function() return m.get_extra() end)
			local wrapA = coroutine.wrap(function() return m.get_extra() end)

			m.set_extra(0x33334444)
			local coB = coroutine.create(function() return m.get_extra() end)

			m.set_extra(0x55556666)

			local okZ, vZ = coroutine.resume(coZero)
			assert(okZ and vZ == 0, "expected coZero extra 0, got " .. tostring(vZ))
			local okA, vA = coroutine.resume(coA)
			assert(okA and vA == 0x11112222, "expected coA extra 0x11112222, got " .. tostring(vA))
			local vW = wrapA()
			assert(vW == 0x11112222, "expected wrapA extra 0x11112222, got " .. tostring(vW))
			local okB, vB = coroutine.resume(coB)
			assert(okB and vB == 0x33334444, "expected coB extra 0x33334444, got " .. tostring(vB))

			return "ROUND16_PARTA_OK"
		`)
		if err != nil {
			t.Fatalf("Round 16 Part A failed: %v", err)
		}
		if got, _ := s.ToString(res[0]); got != "ROUND16_PARTA_OK" {
			t.Fatalf("expected ROUND16_PARTA_OK, got %q", got)
		}
	}

	// Part B: lua_toclose + OOM preserves LUA_ERRMEM & xpcall bypass + lua_concat budget preflight.
	{
		s := moelua.New(moelua.WithMemoryLimit(1 << 20))
		defer s.Close()
		if err := cext.Enable(s); err != nil {
			t.Fatalf("Enable Part B: %v", err)
		}
		s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))

		var beforeStats, afterStats runtime.MemStats
		runtime.ReadMemStats(&beforeStats)
		res, err := s.DoString(`
			package.cpath = CP
			local m = require("r16ext")

			-- 1a. lua_toclose with succeeding __close preserves LUA_ERRMEM(4) in lua_pcall
			local seenErr = nil
			local cleanObj = setmetatable({}, {
				__close = function(_, e) seenErr = tostring(e) end,
			})
			local st1, err1 = m.pcall_tbc_then_oom(cleanObj)
			assert(st1 == 4, "expected LUA_ERRMEM(4) after clean __close, got " .. tostring(st1))
			assert(tostring(err1):find("not enough memory", 1, true), "unexpected err1: " .. tostring(err1))
			assert(seenErr and seenErr:find("not enough memory", 1, true), "expected __close to observe OOM, got " .. tostring(seenErr))

			-- 1b. xpcall must NOT invoke message handler on preserved LUA_ERRMEM
			local msghCalled = false
			local okX, errX = xpcall(function() m.tbc_then_oom(cleanObj) end, function(e)
				msghCalled = true
				return "handled:" .. tostring(e)
			end)
			assert(not okX and not msghCalled, "xpcall msgh must not run on LUA_ERRMEM after clean __close")
			assert(tostring(errX):find("not enough memory", 1, true), "unexpected xpcall err: " .. tostring(errX))

			-- 1c. Replacement error from __close overrides LUA_ERRMEM with LUA_ERRRUN(2)
			local boomObj = setmetatable({}, {
				__close = function() error("close-boom", 0) end,
			})
			local st2, err2 = m.pcall_tbc_then_oom(boomObj)
			assert(st2 == 2 and err2 == "close-boom", "expected LUA_ERRRUN(2)/close-boom, got " .. tostring(st2) .. " " .. tostring(err2))

			-- 3. lua_concat of 4096 x 64 KiB = 256 MiB rejects immediately without allocating 256 MiB
			local chunk = string.rep("Z", 65536)
			local stC = m.pcall_concat_bomb(chunk, 4096)
			assert(stC == 4, "expected lua_concat bomb to return LUA_ERRMEM(4), got " .. tostring(stC))

			return "ROUND16_PARTB_OK"
		`)
		runtime.ReadMemStats(&afterStats)
		if err != nil {
			t.Fatalf("Round 16 Part B failed: %v", err)
		}
		if got, _ := s.ToString(res[0]); got != "ROUND16_PARTB_OK" {
			t.Fatalf("expected ROUND16_PARTB_OK, got %q", got)
		}
		if allocDelta := afterStats.TotalAlloc - beforeStats.TotalAlloc; allocDelta > 32<<20 {
			t.Fatalf("lua_concat bomb allocated %d bytes (>32 MiB); expected preflight rejection before building string", allocDelta)
		}
	}
}
