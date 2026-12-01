//go:build cgo && !nocext

package cext_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/yuchanns/moelua"
	"github.com/yuchanns/moelua/contrib/cext"
)

const contExtC = `
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include "lua.h"
#include "lauxlib.h"
#include "lualib.h"

#ifdef _WIN32
#define CONT_EXPORT __declspec(dllexport)
#else
#define CONT_EXPORT LUAMOD_API
#endif

static int g_sync_k_called = 0;

static int l_reset_sync_k_counter(lua_State *L) {
	g_sync_k_called = 0;
	return 0;
}

static int l_get_sync_k_counter(lua_State *L) {
	lua_pushinteger(L, g_sync_k_called);
	return 1;
}

/* --- Direct lua_yieldk (single & multi-step) --- */

static int k_step2(lua_State *L, int status, lua_KContext ctx) {
	/* Expected stack: [arg1(1), local_str(2), r1_from_yield1(3), r2_from_yield2(4), r3_from_yield2(5)] */
	lua_Integer a1 = luaL_checkinteger(L, 1);
	const char *loc = luaL_checkstring(L, 2);
	lua_Integer r1 = luaL_checkinteger(L, 3);
	lua_Integer r2 = luaL_checkinteger(L, 4);
	lua_Integer r3 = luaL_checkinteger(L, 5);
	lua_Integer uv = lua_tointeger(L, lua_upvalueindex(1));
	lua_pushinteger(L, status);
	lua_pushinteger(L, (lua_Integer)ctx);
	lua_pushinteger(L, a1 + r1 + r2 + r3 + uv);
	lua_pushstring(L, loc);
	return 4;
}

static int k_step1(lua_State *L, int status, lua_KContext ctx) {
	/* Stack has [arg1, local_str, r1_from_resume] */
	if (status != LUA_YIELD || ctx != (lua_KContext)-101) {
		return luaL_error(L, "unexpected k_step1 status=%d ctx=%lld", status, (long long)ctx);
	}
	lua_Integer r1 = luaL_checkinteger(L, 3);
	/* Push yielded value for second yield; keep [arg1, local_str, r1] intact below it. */
	lua_pushinteger(L, r1 * 10);
	return lua_yieldk(L, 1, (lua_KContext)202, k_step2);
}

static int l_multi_yieldk(lua_State *L) {
	lua_Integer a1 = luaL_checkinteger(L, 1);
	lua_settop(L, 1);
	lua_pushstring(L, "preserved-local"); /* slot 2 */
	lua_pushinteger(L, a1 + 1);           /* yielded val 1 */
	lua_pushstring(L, "y1");              /* yielded val 2 */
	return lua_yieldk(L, 2, (lua_KContext)-101, k_step1);
}

/* Plain lua_yield (k == NULL) with lua_toclose */
static int l_plain_yield_with_tbc(lua_State *L) {
	/* arg 1: closable object, arg 2: value to yield */
	luaL_checkany(L, 1);
	luaL_checkany(L, 2);
	lua_toclose(L, 1);
	lua_pushvalue(L, 2);
	return lua_yield(L, 1);
}

/* Non-yieldable lua_yieldk error check */
static int l_try_yield_raw(lua_State *L) {
	lua_pushinteger(L, 1);
	return lua_yield(L, 1);
}

/* Non-yieldable lua_call boundary check */
static int l_non_yieldable_call(lua_State *L) {
	luaL_checktype(L, 1, LUA_TFUNCTION);
	lua_call(L, 0, 0);
	return 0;
}

/* --- lua_callk --- */

static int k_callk_finish(lua_State *L, int status, lua_KContext ctx) {
	g_sync_k_called++;
	/* Stack: [closable(1), tag(2), <sub results starting at 3>] */
	int top = lua_gettop(L);
	const char *tag = luaL_checkstring(L, 2);
	lua_pushinteger(L, status);
	lua_pushinteger(L, (lua_Integer)ctx);
	lua_pushstring(L, tag);
	lua_pushinteger(L, top - 2); /* number of pushed sub results */
	/* Return: status, ctx, tag, nsub, followed by all sub results */
	int nsub = top - 2;
	for (int i = 0; i < nsub; i++) {
		lua_pushvalue(L, 3 + i);
	}
	return 4 + nsub;
}

static int l_callk_helper(lua_State *L) {
	/* args: closable_or_nil(1), tag(2), nres(3), fn(4), ...extra args */
	int top = lua_gettop(L);
	int nres = (int)luaL_checkinteger(L, 3);
	int nargs = top - 4;
	if (!lua_isnil(L, 1)) {
		lua_toclose(L, 1);
	}
	/* Compact stack so slots 1..2 are [closable, tag], followed by fn and args. */
	lua_remove(L, 3); /* removes nres; now 1=closable, 2=tag, 3=fn, 4..=args */
	lua_callk(L, nargs, nres, (lua_KContext)777, k_callk_finish);
	/* Synchronous path (did not yield): k_callk_finish MUST NOT have run. */
	int after = lua_gettop(L);
	int nsub = after - 2;
	lua_pushinteger(L, LUA_OK);
	lua_pushinteger(L, 0);
	lua_pushvalue(L, 2);
	lua_pushinteger(L, nsub);
	for (int i = 0; i < nsub; i++) {
		lua_pushvalue(L, 3 + i);
	}
	return 4 + nsub;
}

/* --- lua_pcallk --- */

static int k_pcallk_finish(lua_State *L, int status, lua_KContext ctx) {
	g_sync_k_called++;
	/* Stack: [closable(1), msgh(2), tag(3), <results or errObj starting at 4>] */
	int top = lua_gettop(L);
	int nsub = top - 3;
	const char *tag = luaL_checkstring(L, 3);
	lua_pushinteger(L, status);
	lua_pushinteger(L, (lua_Integer)ctx);
	lua_pushstring(L, tag);
	lua_pushinteger(L, nsub);
	for (int i = 0; i < nsub; i++) {
		lua_pushvalue(L, 4 + i);
	}
	return 4 + nsub;
}

static int l_pcallk_helper(lua_State *L) {
	/* args: closable_or_nil(1), msgh_or_nil(2), tag(3), nres(4), fn(5), ...args */
	int top = lua_gettop(L);
	int nres = (int)luaL_checkinteger(L, 4);
	int nargs = top - 5;
	int errfunc = lua_isnil(L, 2) ? 0 : 2;
	if (!lua_isnil(L, 1)) {
		lua_toclose(L, 1);
	}
	lua_remove(L, 4); /* 1=closable, 2=msgh, 3=tag, 4=fn, 5..=args */
	int st = lua_pcallk(L, nargs, nres, errfunc, (lua_KContext)888, k_pcallk_finish);
	/* Synchronous path: k_pcallk_finish MUST NOT have run. */
	int after = lua_gettop(L);
	int nsub = after - 3;
	lua_pushinteger(L, st);
	lua_pushinteger(L, 0);
	lua_pushvalue(L, 3);
	lua_pushinteger(L, nsub);
	for (int i = 0; i < nsub; i++) {
		lua_pushvalue(L, 4 + i);
	}
	return 4 + nsub;
}

/* Continuation that itself re-yields and then runs a nested lua_pcallk */
static int k_rechain_2(lua_State *L, int status, lua_KContext ctx) {
	/* Stack: [tag(1), fn2(2), err_from_fn1(3), result_of_fn2(4)] */
	lua_pushinteger(L, status);
	lua_pushinteger(L, (lua_Integer)ctx);
	lua_pushvalue(L, 4);
	return 3;
}

static int k_rechain_1(lua_State *L, int status, lua_KContext ctx) {
	/* Stack: [tag(1), fn2(2), err_from_fn1(3)] */
	if (status != LUA_ERRRUN || ctx != 11) {
		return luaL_error(L, "k_rechain_1 expected LUA_ERRRUN/11, got %d/%lld", status, (long long)ctx);
	}
	/* Now call fn2 via lua_pcallk passing err_from_fn1 as arg */
	lua_pushvalue(L, 2); /* fn2 */
	lua_pushvalue(L, 3); /* err_from_fn1 */
	int st = lua_pcallk(L, 1, 1, 0, (lua_KContext)22, k_rechain_2);
	lua_pushinteger(L, st);
	lua_pushinteger(L, 0);
	lua_pushvalue(L, -3);
	return 3;
}

static int l_pcallk_rechain(lua_State *L) {
	/* args: fn1(1), fn2(2) */
	lua_pushstring(L, "rechain");
	lua_insert(L, 1); /* 1=tag, 2=fn1, 3=fn2 */
	lua_pushvalue(L, 2); /* push fn1 */
	lua_remove(L, 2);    /* 1=tag, 2=fn2, 3=fn1 */
	int st = lua_pcallk(L, 0, 1, 0, (lua_KContext)11, k_rechain_1);
	lua_pushinteger(L, st);
	lua_pushinteger(L, 0);
	lua_pushvalue(L, -3);
	return 3;
}

/* --- Yieldable C metamethods (__add, __index, __close) --- */

static int k_mm_add(lua_State *L, int status, lua_KContext ctx) {
	(void)status;
	lua_Integer delta = (lua_Integer)ctx;
	lua_Integer got = luaL_checkinteger(L, -1);
	lua_pushinteger(L, got + delta);
	return 1;
}

static int l_mm_add_yield(lua_State *L) {
	lua_getfield(L, 1, "v");
	lua_Integer a = lua_tointeger(L, -1);
	lua_pop(L, 1);
	lua_getfield(L, 2, "v");
	lua_Integer b = lua_tointeger(L, -1);
	lua_pop(L, 1);
	lua_pushinteger(L, a + b);
	return lua_yieldk(L, 1, (lua_KContext)100, k_mm_add);
}

static int k_mm_index(lua_State *L, int status, lua_KContext ctx) {
	(void)status; (void)ctx;
	/* Return resume arg directly */
	return 1;
}

static int l_mm_index_yield(lua_State *L) {
	lua_pushvalue(L, 2); /* yield key */
	return lua_yieldk(L, 1, 0, k_mm_index);
}

static int k_mm_close(lua_State *L, int status, lua_KContext ctx) {
	(void)status; (void)ctx;
	/* Append resume value to obj.log */
	lua_getfield(L, 1, "log");
	lua_Integer n = (lua_Integer)lua_rawlen(L, -1);
	lua_pushvalue(L, -2); /* resume arg */
	lua_rawseti(L, -2, n + 1);
	return 0;
}

static int l_mm_close_yield(lua_State *L) {
	/* args: obj(1), err(2) */
	lua_pushstring(L, "close-yield");
	return lua_yieldk(L, 1, 0, k_mm_close);
}

/* --- lua_load reader & lua_dump writer must forbid yield --- */

typedef struct {
	int done;
	int yieldable;
	int yield_err;
} reader_ctx;

static const char *yielding_reader(lua_State *L, void *ud, size_t *sz) {
	reader_ctx *rc = (reader_ctx *)ud;
	if (rc->done) {
		*sz = 0;
		return NULL;
	}
	rc->done = 1;
	rc->yieldable = lua_isyieldable(L);
	/* Attempting lua_yieldk inside reader must fail via lua_error (caught by lua_load). */
	if (rc->yield_err) {
		lua_yield(L, 0);
	}
	static const char code[] = "return 123";
	*sz = sizeof(code) - 1;
	return code;
}

static int l_load_reader_yield_check(lua_State *L) {
	int do_yield = lua_toboolean(L, 1);
	reader_ctx rc = {0, -1, do_yield};
	int st = lua_load(L, yielding_reader, &rc, "=rchk", "t");
	lua_pushinteger(L, st);
	lua_pushinteger(L, rc.yieldable);
	lua_pushvalue(L, -3); /* loaded fn or err msg */
	return 3;
}

typedef struct {
	int yieldable;
	int do_yield;
} writer_ctx;

static int yielding_writer(lua_State *L, const void *p, size_t sz, void *ud) {
	(void)p; (void)sz;
	writer_ctx *wc = (writer_ctx *)ud;
	wc->yieldable = lua_isyieldable(L);
	if (wc->do_yield) {
		lua_yield(L, 0);
	}
	return 0;
}

static int l_dump_writer_yield_check(lua_State *L) {
	luaL_checktype(L, 1, LUA_TFUNCTION);
	int do_yield = lua_toboolean(L, 2);
	writer_ctx wc = {-1, do_yield};
	lua_pushvalue(L, 1);
	int st = lua_dump(L, yielding_writer, &wc, 0);
	lua_pop(L, 1);
	lua_pushinteger(L, st);
	lua_pushinteger(L, wc.yieldable);
	return 2;
}

/* --- C host driving a C-yielded coroutine via lua_resume + lua_settop(co, 0) --- */

static int l_drive_coro_from_c(lua_State *L) {
	/* arg 1: entry function (e.g. Lua calling nested C1->C2 yieldk) */
	luaL_checktype(L, 1, LUA_TFUNCTION);
	lua_State *co = lua_newthread(L);
	lua_pushvalue(L, 1);
	lua_xmove(L, co, 1);

	int nres = 0;
	int st = lua_resume(co, L, 0, &nres);
	if (st != LUA_YIELD || nres != 2) {
		return luaL_error(L, "step1 expected LUA_YIELD/2, got %d/%d", st, nres);
	}
	lua_Integer y1 = lua_tointeger(co, -2);
	const char *y2 = lua_tostring(co, -1);
	if (y1 != 11 || y2 == NULL || strcmp(y2, "y1") != 0) {
		return luaL_error(L, "step1 unexpected yields");
	}
	/* Deliberately call lua_settop(co, 0) while C frames are suspended! */
	lua_settop(co, 0);

	/* Second resume: push 7 */
	lua_pushinteger(co, 7);
	st = lua_resume(co, L, 1, &nres);
	if (st != LUA_YIELD || nres != 1) {
		return luaL_error(L, "step2 expected LUA_YIELD/1, got %d/%d", st, nres);
	}
	lua_Integer y3 = lua_tointeger(co, -1);
	if (y3 != 70) {
		return luaL_error(L, "step2 expected 70, got %lld", (long long)y3);
	}
	lua_settop(co, 0);

	/* Third resume: push 3, 4 -> finishes! */
	lua_pushinteger(co, 3);
	lua_pushinteger(co, 4);
	st = lua_resume(co, L, 2, &nres);
	if (st != LUA_OK) {
		return luaL_error(L, "step3 expected LUA_OK, got %d (%s)", st, lua_tostring(co, -1));
	}
	lua_xmove(co, L, nres);
	return nres;
}

/* --- Inspect suspended C frame locals via lua_getstack + lua_getlocal --- */

static int l_inspect_suspended_c_locals(lua_State *L) {
	lua_State *co = lua_tothread(L, 1);
	if (!co) return luaL_argerror(L, 1, "thread expected");
	lua_Debug ar;
	if (!lua_getstack(co, 0, &ar)) {
		return luaL_error(L, "lua_getstack(co, 0) failed");
	}
	const char *n1 = lua_getlocal(co, &ar, 1);
	if (!n1) return luaL_error(L, "missing local 1");
	lua_xmove(co, L, 1);
	const char *n2 = lua_getlocal(co, &ar, 2);
	if (!n2) return luaL_error(L, "missing local 2");
	lua_xmove(co, L, 1);
	return 2;
}

/* --- C debug hook yielding via lua_yield(L, 0) --- */

static int g_hook_yields = 0;

static void count_yield_hook(lua_State *L, lua_Debug *ar) {
	if (ar->event == LUA_HOOKCOUNT || ar->event == LUA_HOOKLINE) {
		g_hook_yields++;
		lua_yield(L, 0);
	}
}

static void bad_hook_yield_val(lua_State *L, lua_Debug *ar) {
	(void)ar;
	lua_pushinteger(L, 1);
	lua_yield(L, 1);
}

static int dummy_k(lua_State *L, int st, lua_KContext ctx) {
	(void)L; (void)st; (void)ctx;
	return 0;
}

static void bad_hook_yield_k(lua_State *L, lua_Debug *ar) {
	(void)ar;
	lua_yieldk(L, 0, 0, dummy_k);
}

static void call_event_yield_hook(lua_State *L, lua_Debug *ar) {
	if (ar->event == LUA_HOOKCALL) {
		lua_yield(L, 0);
	}
}

static int l_set_yield_hook(lua_State *L) {
	lua_State *co = lua_tothread(L, 1);
	if (!co) return luaL_argerror(L, 1, "thread expected");
	const char *mode = luaL_checkstring(L, 2);
	int count = (int)luaL_optinteger(L, 3, 0);
	g_hook_yields = 0;
	if (strcmp(mode, "count") == 0) {
		lua_sethook(co, count_yield_hook, LUA_MASKCOUNT, count);
	} else if (strcmp(mode, "line") == 0) {
		lua_sethook(co, count_yield_hook, LUA_MASKLINE, 0);
	} else if (strcmp(mode, "badval") == 0) {
		lua_sethook(co, bad_hook_yield_val, LUA_MASKLINE, 0);
	} else if (strcmp(mode, "badk") == 0) {
		lua_sethook(co, bad_hook_yield_k, LUA_MASKLINE, 0);
	} else if (strcmp(mode, "call") == 0) {
		lua_sethook(co, call_event_yield_hook, LUA_MASKCALL, 0);
	} else {
		lua_sethook(co, NULL, 0, 0);
	}
	return 0;
}

static int l_get_hook_yields(lua_State *L) {
	lua_pushinteger(L, g_hook_yields);
	return 1;
}

/* --- Standalone main-thread lua_resume comprehensive test --- */

static int l_recursive_main_resume(lua_State *L) {
	int nres = 0;
	int st = lua_resume(L, L, 0, &nres);
	lua_pushinteger(L, st);
	lua_pushvalue(L, -2);
	return 2;
}

static int l_standalone_main_resume_suite(lua_State *L) {
	lua_State *S = luaL_newstate();
	if (!S) return luaL_error(L, "luaL_newstate failed");
	luaL_openlibs(S);

	/* 1. Multi-yield main-thread lua_resume + lua_isyieldable check + completion + reuse */
	const char *code1 =
		"assert(coroutine.isyieldable(), 'main resume must be yieldable')\n"
		"local a, b = coroutine.yield(10, 'hi')\n"
		"local c = coroutine.yield(a + b)\n"
		"return a + b, c\n";
	if (luaL_loadstring(S, code1) != LUA_OK) {
		const char *e = lua_tostring(S, -1);
		lua_pushstring(L, e ? e : "load1 failed");
		lua_close(S);
		return lua_error(L);
	}
	int nres = 0;
	int st = lua_resume(S, NULL, 0, &nres);
	if (st != LUA_YIELD || nres != 2 || lua_status(S) != LUA_YIELD ||
	    lua_tointeger(S, -2) != 10 || strcmp(lua_tostring(S, -1), "hi") != 0) {
		lua_close(S);
		return luaL_error(L, "main resume step1 failed: st=%d nres=%d", st, nres);
	}
	lua_pop(S, nres);

	lua_pushinteger(S, 30);
	lua_pushinteger(S, 12);
	st = lua_resume(S, NULL, 2, &nres);
	if (st != LUA_YIELD || nres != 1 || lua_tointeger(S, -1) != 42) {
		lua_close(S);
		return luaL_error(L, "main resume step2 failed: st=%d nres=%d", st, nres);
	}
	lua_pop(S, nres);

	lua_pushstring(S, "done");
	st = lua_resume(S, NULL, 1, &nres);
	if (st != LUA_OK || nres != 2 || lua_status(S) != LUA_OK ||
	    lua_tointeger(S, -2) != 42 || strcmp(lua_tostring(S, -1), "done") != 0) {
		lua_close(S);
		return luaL_error(L, "main resume step3 failed: st=%d nres=%d", st, nres);
	}
	lua_pop(S, nres);

	/* 2. Empty stack resume on idle main thread must return LUA_ERRRUN ("cannot resume dead coroutine") */
	st = lua_resume(S, NULL, 0, &nres);
	if (st != LUA_ERRRUN) {
		lua_close(S);
		return luaL_error(L, "empty main resume expected LUA_ERRRUN, got %d", st);
	}
	lua_pop(S, nres);

	/* 3. Reuse idle main thread with a second lua_load + lua_resume */
	if (luaL_loadstring(S, "local x = ...; return x * 3") != LUA_OK) {
		lua_close(S);
		return luaL_error(L, "load2 failed");
	}
	lua_pushinteger(S, 33);
	st = lua_resume(S, NULL, 1, &nres);
	if (st != LUA_OK || nres != 1 || lua_tointeger(S, -1) != 99) {
		lua_close(S);
		return luaL_error(L, "main reuse failed: st=%d nres=%d", st, nres);
	}
	lua_pop(S, nres);

	/* 4. Recursive lua_resume(S, S) while S is running must fail cleanly without corrupting stack */
	lua_pushcfunction(S, l_recursive_main_resume);
	st = lua_resume(S, NULL, 0, &nres);
	if (st != LUA_OK || nres != 2 || lua_tointeger(S, -2) != LUA_ERRRUN) {
		lua_close(S);
		return luaL_error(L, "recursive main resume check failed: st=%d nres=%d inner=%lld",
			st, nres, (long long)lua_tointeger(S, -2));
	}
	lua_pop(S, nres);

	/* 5. Main thread error -> lua_status == LUA_ERRRUN -> lua_closethread resets -> reusable again */
	if (luaL_loadstring(S, "error('main-boom', 0)") != LUA_OK) {
		lua_close(S);
		return luaL_error(L, "load3 failed");
	}
	st = lua_resume(S, NULL, 0, &nres);
	if (st != LUA_ERRRUN || lua_status(S) != LUA_ERRRUN || strcmp(lua_tostring(S, -1), "main-boom") != 0) {
		lua_close(S);
		return luaL_error(L, "main error resume failed: st=%d", st);
	}
	int cst = lua_closethread(S, NULL);
	if (cst != LUA_ERRRUN || lua_status(S) != LUA_OK) {
		lua_close(S);
		return luaL_error(L, "main closethread after error failed: cst=%d status=%d", cst, lua_status(S));
	}
	lua_settop(S, 0);
	if (luaL_loadstring(S, "return 'recovered'") != LUA_OK) {
		lua_close(S);
		return luaL_error(L, "load4 failed");
	}
	st = lua_resume(S, NULL, 0, &nres);
	if (st != LUA_OK || nres != 1 || strcmp(lua_tostring(S, -1), "recovered") != 0) {
		lua_close(S);
		return luaL_error(L, "main recovery failed: st=%d", st);
	}
	lua_pop(S, nres);

	/* 6. Main thread yields inside C lua_yieldk with lua_toclose, then lua_close(S) closes TBC! */
	lua_pushcfunction(S, l_plain_yield_with_tbc);
	lua_setglobal(S, "c_yield_tbc");
	const char *code_close =
		"CLOSED_FLAG = false\n"
		"local obj = setmetatable({}, { __close = function() CLOSED_FLAG = true end })\n"
		"c_yield_tbc(obj, 55)\n";
	if (luaL_loadstring(S, code_close) != LUA_OK) {
		lua_close(S);
		return luaL_error(L, "load5 failed");
	}
	st = lua_resume(S, NULL, 0, &nres);
	if (st != LUA_YIELD || nres != 1 || lua_tointeger(S, -1) != 55) {
		lua_close(S);
		return luaL_error(L, "main C-yield failed: st=%d", st);
	}
	/* Close via lua_closethread first so we can verify CLOSED_FLAG == true */
	cst = lua_closethread(S, NULL);
	if (cst != LUA_OK) {
		lua_close(S);
		return luaL_error(L, "main closethread on C-yield failed: cst=%d", cst);
	}
	lua_getglobal(S, "CLOSED_FLAG");
	int closed_ok = lua_toboolean(S, -1);
	lua_pop(S, 1);
	if (!closed_ok) {
		lua_close(S);
		return luaL_error(L, "expected C lua_toclose __close to run on main lua_closethread");
	}

	/* Also verify lua_close(S) on an abandoned C-yielded main thread does not crash/leak */
	if (luaL_loadstring(S, code_close) == LUA_OK) {
		(void)lua_resume(S, NULL, 0, &nres);
	}
	lua_close(S);

	lua_pushstring(L, "MAIN_RESUME_OK");
	return 1;
}

static int l_standalone_worker_step(lua_State *L) {
	int iters = (int)luaL_checkinteger(L, 1);
	lua_State *S = luaL_newstate();
	if (!S) return luaL_error(L, "luaL_newstate failed");
	luaL_openlibs(S);
	lua_pushinteger(S, 5);
	lua_pushcclosure(S, l_multi_yieldk, 1);
	lua_setglobal(S, "c_multi");

	const char *code =
		"local n = ...\n"
		"local total = 0\n"
		"for i = 1, n do\n"
		"  local st, ctx, sum = c_multi(i)\n"
		"  assert(st == 1 and ctx == 202)\n"
		"  total = total + sum\n"
		"end\n"
		"return total\n";
	if (luaL_loadstring(S, code) != LUA_OK) {
		lua_close(S);
		return luaL_error(L, "worker load failed");
	}
	lua_pushinteger(S, iters);
	int nres = 0;
	int st = lua_resume(S, NULL, 1, &nres);
	int yields = 0;
	while (st == LUA_YIELD) {
		yields++;
		lua_pop(S, nres);
		if ((yields & 1) == 1) {
			lua_pushinteger(S, 10);
			st = lua_resume(S, NULL, 1, &nres);
		} else {
			lua_pushinteger(S, 20);
			lua_pushinteger(S, 30);
			st = lua_resume(S, NULL, 2, &nres);
		}
	}
	if (st != LUA_OK || nres != 1) {
		const char *err = lua_tostring(S, -1);
		lua_pushfstring(L, "worker failed: st=%d err=%s", st, err ? err : "(nil)");
		lua_close(S);
		return lua_error(L);
	}
	lua_Integer total = lua_tointeger(S, -1);
	lua_close(S);
	lua_pushinteger(L, total);
	lua_pushinteger(L, yields);
	return 2;
}

CONT_EXPORT int luaopen_context(lua_State *L) {
	lua_newtable(L);

	lua_pushcfunction(L, l_reset_sync_k_counter); lua_setfield(L, -2, "reset_sync_k");
	lua_pushcfunction(L, l_get_sync_k_counter);   lua_setfield(L, -2, "get_sync_k");

	/* multi_yieldk with upvalue1 = 1000 */
	lua_pushinteger(L, 1000);
	lua_pushcclosure(L, l_multi_yieldk, 1);
	lua_setfield(L, -2, "multi_yieldk");

	lua_pushcfunction(L, l_plain_yield_with_tbc);       lua_setfield(L, -2, "plain_yield_tbc");
	lua_pushcfunction(L, l_try_yield_raw);              lua_setfield(L, -2, "try_yield_raw");
	lua_pushcfunction(L, l_non_yieldable_call);         lua_setfield(L, -2, "non_yieldable_call");
	lua_pushcfunction(L, l_callk_helper);               lua_setfield(L, -2, "callk");
	lua_pushcfunction(L, l_pcallk_helper);              lua_setfield(L, -2, "pcallk");
	lua_pushcfunction(L, l_pcallk_rechain);             lua_setfield(L, -2, "pcallk_rechain");
	lua_pushcfunction(L, l_mm_add_yield);               lua_setfield(L, -2, "mm_add");
	lua_pushcfunction(L, l_mm_index_yield);             lua_setfield(L, -2, "mm_index");
	lua_pushcfunction(L, l_mm_close_yield);             lua_setfield(L, -2, "mm_close");
	lua_pushcfunction(L, l_load_reader_yield_check);    lua_setfield(L, -2, "load_reader_check");
	lua_pushcfunction(L, l_dump_writer_yield_check);    lua_setfield(L, -2, "dump_writer_check");
	lua_pushcfunction(L, l_drive_coro_from_c);          lua_setfield(L, -2, "drive_coro");
	lua_pushcfunction(L, l_inspect_suspended_c_locals); lua_setfield(L, -2, "inspect_locals");
	lua_pushcfunction(L, l_set_yield_hook);             lua_setfield(L, -2, "set_yield_hook");
	lua_pushcfunction(L, l_get_hook_yields);            lua_setfield(L, -2, "get_hook_yields");
	lua_pushcfunction(L, l_standalone_main_resume_suite); lua_setfield(L, -2, "main_resume_suite");
	lua_pushcfunction(L, l_standalone_worker_step);     lua_setfield(L, -2, "worker_step");

	return 1;
}
`

func TestCExtMainThreadResumeAndContinuations(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "context", contExtC)

	runSuite := func(t *testing.T, jit bool) {
		t.Helper()
		var opts []moelua.Option
		if jit {
			opts = append(opts, moelua.WithJIT())
		}
		s := moelua.New(opts...)
		defer s.Close()
		if err := cext.Enable(s); err != nil {
			t.Fatalf("Enable: %v", err)
		}
		s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
		res, err := s.DoString(`
			package.cpath = CP
			local m = require("context")

			-- 1. Standalone main-thread lua_resume full suite
			assert(m.main_resume_suite() == "MAIN_RESUME_OK")

			-- 2. Direct lua_yieldk: multi-step continuation + preserved locals + upvalue + negative ctx
			do
				local co = coroutine.create(function()
					return m.multi_yieldk(10)
				end)
				local ok, y1, y2 = coroutine.resume(co)
				assert(ok and y1 == 11 and y2 == "y1", "step1 mismatch")
				-- Inspect suspended C frame locals via lua_getstack/lua_getlocal
				local l1, l2 = m.inspect_locals(co)
				assert(l1 == 10 and l2 == "preserved-local", "suspended C locals mismatch: " .. tostring(l1) .. "," .. tostring(l2))
				local ok2, y3 = coroutine.resume(co, 7)
				assert(ok2 and y3 == 70, "step2 mismatch")
				local ok3, st, ctx, sum, loc = coroutine.resume(co, 3, 4)
				assert(ok3 and st == 1 and ctx == 202 and sum == 1024 and loc == "preserved-local",
					string.format("step3 mismatch: %s %s %s %s %s", tostring(ok3), tostring(st), tostring(ctx), tostring(sum), tostring(loc)))
			end

			-- 3. Plain lua_yield (k == NULL) with lua_toclose returns resume args directly & closes TBC
			do
				local log = {}
				local obj = setmetatable({}, { __close = function(_, e) log[#log + 1] = "closed:" .. tostring(e) end })
				local co = coroutine.create(function()
					return m.plain_yield_tbc(obj, "hello")
				end)
				local ok, y = coroutine.resume(co)
				assert(ok and y == "hello" and #log == 0)
				local ok2, a, b, c = coroutine.resume(co, "r1", 42, true)
				assert(ok2 and a == "r1" and b == 42 and c == true)
				assert(#log == 1 and log[1] == "closed:nil", "expected TBC closed on k==NULL resume")
			end

			-- 4. Non-yieldable error messages: main thread vs C-call boundary
			do
				local ok1, err1 = pcall(m.try_yield_raw)
				assert(not ok1 and tostring(err1):find("outside a coroutine", 1, true), "got: " .. tostring(err1))
				local co = coroutine.create(function()
					m.non_yieldable_call(m.try_yield_raw)
				end)
				local ok2, err2 = coroutine.resume(co)
				assert(not ok2 and tostring(err2):find("C-call boundary", 1, true), "got: " .. tostring(err2))
			end

			-- 5. lua_load reader & lua_dump writer forbid yielding inside a yieldable coroutine
			do
				local co = coroutine.create(function()
					local st1, y1, fn1 = m.load_reader_check(false)
					assert(st1 == 0 and y1 == 0 and fn1() == 123, "reader non-yieldable check failed")
					local st2, y2, err2 = m.load_reader_check(true)
					assert(st2 == 2 and y2 == 0 and tostring(err2):find("C-call boundary", 1, true), "reader yield err: " .. tostring(st2) .. " " .. tostring(err2))
					local st3, y3 = m.dump_writer_check(function() return 1 end, false)
					assert(st3 == 0 and y3 == 0, "writer non-yieldable check failed")
					local ok4, err4 = pcall(m.dump_writer_check, function() return 1 end, true)
					assert(not ok4 and tostring(err4):find("C-call boundary", 1, true), "writer yield err: " .. tostring(err4))
					return "RW_OK"
				end)
				local ok, v = coroutine.resume(co)
				assert(ok and v == "RW_OK", tostring(v))
			end

			-- 6. lua_callk: sync path MUST NOT call k; async Lua/C/coroutine.yield/__call MUST call k with adjusted nres
			do
				local co = coroutine.create(function()
					m.reset_sync_k()
					local st, ctx, tag, nsub, r1, r2 = m.callk(nil, "sync", 2, function(x) return x + 1, x + 2, x + 3 end, 10)
					assert(st == 0 and ctx == 0 and tag == "sync" and nsub == 2 and r1 == 11 and r2 == 12)
					assert(m.get_sync_k() == 0, "sync lua_callk must not call k")

					-- Yielding Lua callee with exact nres=2 (nil-padded) and MULTRET (-1)
					local st2, ctx2, tag2, nsub2, a2, b2 = m.callk(nil, "pad2", 2, function()
						local v = coroutine.yield("from-lua")
						return v
					end)
					assert(st2 == 1 and ctx2 == 777 and tag2 == "pad2" and nsub2 == 2 and a2 == "resumed" and b2 == nil)

					local st3, ctx3, tag3, nsub3, x1, x2, x3 = m.callk(nil, "mult", -1, function()
						return coroutine.yield("mult-y")
					end)
					assert(st3 == 1 and ctx3 == 777 and tag3 == "mult" and nsub3 == 3 and x1 == 1 and x2 == 2 and x3 == 3)

					-- lua_callk calling coroutine.yield directly
					local st4, ctx4, tag4, nsub4, d1, d2 = m.callk(nil, "direct-cy", 2, coroutine.yield, "cy-arg")
					assert(st4 == 1 and ctx4 == 777 and tag4 == "direct-cy" and nsub4 == 2 and d1 == "cy-r1" and d2 == "cy-r2")

					-- lua_callk calling callable table (__call yields)
					local callable = setmetatable({}, {
						__call = function(_, v)
							return coroutine.yield("mm-call:" .. tostring(v)) + 5
						end
					})
					local st5, ctx5, tag5, nsub5, m1 = m.callk(nil, "mmcall", 1, callable, 9)
					assert(st5 == 1 and ctx5 == 777 and tag5 == "mmcall" and nsub5 == 1 and m1 == 105)

					return "CALLK_OK"
				end)
				local ok, y = coroutine.resume(co)
				assert(ok and y == "from-lua")
				ok, y = coroutine.resume(co, "resumed")
				assert(ok and y == "mult-y")
				ok, y = coroutine.resume(co, 1, 2, 3)
				assert(ok and y == "cy-arg")
				ok, y = coroutine.resume(co, "cy-r1", "cy-r2")
				assert(ok and y == "mm-call:9")
				ok, y = coroutine.resume(co, 100)
				assert(ok and y == "CALLK_OK", tostring(y))
			end

			-- 7. Nested C1(lua_callk + tbc) -> Lua(<close>) -> C2(lua_yieldk + tbc) normal & error LIFO unwinding
			do
				local log = {}
				local mk = function(name)
					return setmetatable({}, { __close = function(_, e) log[#log + 1] = name .. ":" .. tostring(e) end })
				end
				-- Normal completion
				local co = coroutine.create(function()
					local outer <close> = mk("outer_lua")
					local st, ctx, tag, nsub, r1 = m.callk(mk("c1"), "nest", 1, function()
						local mid <close> = mk("mid_lua")
						return m.plain_yield_tbc(mk("c2"), "deep-yield")
					end)
					assert(st == 1 and ctx == 777 and tag == "nest" and nsub == 1 and r1 == "deep-ret")
					return "NEST_OK"
				end)
				local ok, y = coroutine.resume(co)
				assert(ok and y == "deep-yield" and #log == 0)
				local ok2, v = coroutine.resume(co, "deep-ret")
				assert(ok2 and v == "NEST_OK", tostring(v))
				assert(table.concat(log, ",") == "c2:nil,mid_lua:nil,c1:nil,outer_lua:nil", "LIFO mismatch: " .. table.concat(log, ","))

				-- Error unwinding through unprotected nested lua_callk (must NOT invoke k, must close LIFO!)
				log = {}
				m.reset_sync_k()
				local co2 = coroutine.create(function()
					local outer <close> = mk("outer_lua")
					local okp, perr = pcall(function()
						local p_lua <close> = mk("p_lua")
						m.callk(mk("c1"), "errnest", 0, function()
							local mid <close> = mk("mid_lua")
							m.callk(mk("c2"), "errnest2", 0, function()
								local inner <close> = mk("inner_lua")
								coroutine.yield("about-to-err")
								error("unwound-boom", 0)
							end)
						end)
					end)
					assert(not okp and perr == "unwound-boom", tostring(perr))
					return "ERR_UNWIND_OK"
				end)
				local ok3, y3 = coroutine.resume(co2)
				assert(ok3 and y3 == "about-to-err")
				local ok4, v4 = coroutine.resume(co2)
				assert(ok4 and v4 == "ERR_UNWIND_OK", tostring(v4))
				assert(m.get_sync_k() == 0, "unprotected lua_callk k must NOT run on error")
				assert(table.concat(log, ",") == "inner_lua:unwound-boom,c2:unwound-boom,mid_lua:unwound-boom,c1:unwound-boom,p_lua:unwound-boom,outer_lua:nil",
					"error LIFO mismatch: " .. table.concat(log, ","))
			end

			-- 8. lua_pcallk: sync ok/err, async ok, async err + errfunc + traceback, yieldable __close, errfunc error, re-chained k
			do
				local log = {}
				local mk = function(name)
					return setmetatable({}, { __close = function(_, e) log[#log + 1] = name .. ":" .. tostring(e) end })
				end
				local co = coroutine.create(function()
					m.reset_sync_k()
					-- Sync ok
					local st, ctx, tag, nsub, r1 = m.pcallk(nil, nil, "psync", 1, function() return 42 end)
					assert(st == 0 and ctx == 0 and nsub == 1 and r1 == 42 and m.get_sync_k() == 0)

					-- Sync err with errfunc
					local st2, ctx2, _, _, e2 = m.pcallk(nil, function(e) return "handled:" .. tostring(e) end, "psync_err", 1, function()
						error("sync-e", 0)
					end)
					assert(st2 == 2 and ctx2 == 0 and e2 == "handled:sync-e" and m.get_sync_k() == 0)

					-- Async ok
					local st3, ctx3, _, nsub3, r3 = m.pcallk(nil, nil, "pasync_ok", 1, function()
						return coroutine.yield("py1") * 2
					end)
					assert(st3 == 1 and ctx3 == 888 and nsub3 == 1 and r3 == 44)

					-- Async err with errfunc + debug.traceback + inner Lua/C TBC
					local tbSeen = false
					local msgh = function(e)
						local tb = debug.traceback("", 1)
						tbSeen = tb:find("msgh_marker", 1, true) ~= nil or #tb > 0
						return "msgh:" .. tostring(e)
					end
					local st4, ctx4, _, nsub4, e4 = m.pcallk(mk("pc1"), msgh, "pasync_err", 1, function()
						local inner <close> = mk("p_inner")
						m.callk(mk("inner_c"), "ic", 0, function()
							coroutine.yield("py2")
							error("async-e", 0)
						end)
					end)
					assert(st4 == 2 and ctx4 == 888 and nsub4 == 1 and e4 == "msgh:async-e" and tbSeen,
						string.format("pasync_err mismatch: st=%s ctx=%s e=%s", tostring(st4), tostring(ctx4), tostring(e4)))

					-- Async err where inner <close> itself YIELDS!
					local st5, ctx5, _, _, e5 = m.pcallk(nil, nil, "pclose_yield", 1, function()
						local yc <close> = setmetatable({}, {
							__close = function(_, err)
								local rv = coroutine.yield("in-close:" .. tostring(err))
								log[#log + 1] = "yc:" .. tostring(rv)
							end
						})
						coroutine.yield("py3")
						error("boom-before-close", 0)
					end)
					assert(st5 == 2 and ctx5 == 888 and e5 == "boom-before-close", tostring(e5))

					-- Async err where errfunc itself throws -> LUA_ERRERR (5)
					local st6, ctx6, _, _, e6 = m.pcallk(nil, function() error("bad-handler") end, "perrerr", 1, function()
						coroutine.yield("py4")
						error("orig-e", 0)
					end)
					assert(st6 == 5 and ctx6 == 888 and tostring(e6):find("error in error handling", 1, true),
						string.format("errerr mismatch: st=%s e=%s", tostring(st6), tostring(e6)))

					-- Re-chained lua_pcallk inside k!
					local st7, ctx7, r7 = m.pcallk_rechain(
						function() coroutine.yield("rc1"); error("rc-err", 0) end,
						function(prev) return coroutine.yield("rc2:" .. prev) .. "!" end
					)
					assert(st7 == 1 and ctx7 == 22 and r7 == "final!", string.format("rechain mismatch: %s %s %s", tostring(st7), tostring(ctx7), tostring(r7)))

					-- Sync error inside lua_pcallk whose Lua <close> yields (MUST transition to k!)
					local st8, ctx8, _, _, e8 = m.pcallk(nil, nil, "sync_err_yield_close", 1, function()
						local yc2 <close> = setmetatable({}, {
							__close = function(_, err)
								local rv = coroutine.yield("sync-err-close:" .. tostring(err))
								log[#log + 1] = "yc2:" .. tostring(rv)
							end
						})
						error("immediate-boom", 0)
					end)
					assert(st8 == 2 and ctx8 == 888 and e8 == "immediate-boom", string.format("sync_err_yield_close: %s %s %s", tostring(st8), tostring(ctx8), tostring(e8)))

					return "PCALLK_OK"
				end)
				local ok, y = coroutine.resume(co)
				assert(ok and y == "py1")
				ok, y = coroutine.resume(co, 22)
				assert(ok and y == "py2")
				ok, y = coroutine.resume(co)
				assert(ok and y == "py3")
				ok, y = coroutine.resume(co)
				assert(ok and y == "in-close:boom-before-close", tostring(y))
				ok, y = coroutine.resume(co, "close-resumed")
				assert(ok and y == "py4", tostring(y))
				ok, y = coroutine.resume(co)
				assert(ok and y == "rc1", tostring(y))
				ok, y = coroutine.resume(co)
				assert(ok and y == "rc2:rc-err", tostring(y))
				ok, y = coroutine.resume(co, "final")
				assert(ok and y == "sync-err-close:immediate-boom", tostring(y))
				ok, y = coroutine.resume(co, "yc2-done")
				assert(ok and y == "PCALLK_OK", tostring(y))
				assert(table.concat(log, ",") == "inner_c:msgh:async-e,p_inner:msgh:async-e,pc1:nil,yc:close-resumed,yc2:yc2-done",
					"pcallk log mismatch: " .. table.concat(log, ","))
			end

			-- 9. Yieldable C metamethods (__add, __index, __close), OP_TAILCALL, coroutine.create(cfunc)
			do
				local mt = { __add = m.mm_add, __index = m.mm_index, __close = m.mm_close }
				local a = setmetatable({ v = 10, log = {} }, mt)
				local b = setmetatable({ v = 25, log = {} }, mt)
				local co = coroutine.create(function()
					local sum = a + b
					local idx = a.secret_key
					do
						local c <close> = a
					end
					return sum, idx
				end)
				local ok, y1 = coroutine.resume(co)
				assert(ok and y1 == 35)
				local ok2, y2 = coroutine.resume(co, 7)
				assert(ok2 and y2 == "secret_key")
				local ok3, y3 = coroutine.resume(co, "idx-val")
				assert(ok3 and y3 == "close-yield")
				local ok4, sum, idx = coroutine.resume(co, "closed-by-c")
				assert(ok4 and sum == 107 and idx == "idx-val")
				assert(#a.log == 1 and a.log[1] == "closed-by-c")

				-- OP_TAILCALL to C lua_yieldk
				local coTail = coroutine.create(function()
					return m.multi_yieldk(5)
				end)
				local okT, ty1, ty2 = coroutine.resume(coTail)
				assert(okT and ty1 == 6 and ty2 == "y1")
				local okT2, ty3 = coroutine.resume(coTail, 2)
				assert(okT2 and ty3 == 20)
				local okT3, stT, ctxT, sumT = coroutine.resume(coTail, 1, 2)
				assert(okT3 and stT == 1 and ctxT == 202 and sumT == 1010)

				-- coroutine.create(cfunc) directly
				local coDirect = coroutine.create(m.multi_yieldk)
				local okD, dy1, dy2 = coroutine.resume(coDirect, 20)
				assert(okD and dy1 == 21 and dy2 == "y1")
				local okD2, dy3 = coroutine.resume(coDirect, 3)
				assert(okD2 and dy3 == 30)
				local okD3, stD, ctxD, sumD = coroutine.resume(coDirect, 4, 5)
				assert(okD3 and stD == 1 and ctxD == 202 and sumD == 1032)
			end

			-- 10. C host driving C-yielded coroutine via lua_resume + lua_settop(co, 0)
			do
				local st, ctx, sum, loc = m.drive_coro(function()
					return m.multi_yieldk(10)
				end)
				assert(st == 1 and ctx == 202 and sum == 1024 and loc == "preserved-local")
			end

			-- 11. coroutine.close on suspended & errored C-yielded coroutines runs LIFO TBC
			do
				local log = {}
				local mk = function(name)
					return setmetatable({}, { __close = function(_, e) log[#log + 1] = name .. ":" .. tostring(e) end })
				end
				local co = coroutine.create(function()
					local l1 <close> = mk("l1")
					m.callk(mk("c1"), "cl", 0, function()
						local l2 <close> = mk("l2")
						m.plain_yield_tbc(mk("c2"), "wait")
					end)
				end)
				local ok, y = coroutine.resume(co)
				assert(ok and y == "wait")
				local cok, cerr = coroutine.close(co)
				assert(cok and cerr == nil)
				assert(table.concat(log, ",") == "c2:nil,l2:nil,c1:nil,l1:nil", "close suspended LIFO: " .. table.concat(log, ","))

				-- Errored dead coroutine closed via coroutine.close
				log = {}
				local coErr = coroutine.create(function()
					local l1 <close> = mk("l1")
					m.callk(mk("c1"), "ce", 0, function()
						local l2 <close> = mk("l2")
						coroutine.yield("err-next")
						error("dead-boom", 0)
					end)
				end)
				assert(coroutine.resume(coErr))
				local okE, eMsg = coroutine.resume(coErr)
				assert(not okE and eMsg == "dead-boom")
				assert(#log == 0, "dead coro TBC must wait for coroutine.close")
				local cok2, cerr2 = coroutine.close(coErr)
				assert(not cok2 and cerr2 == "dead-boom")
				assert(table.concat(log, ",") == "l2:dead-boom,c1:dead-boom,l1:dead-boom", "close dead LIFO: " .. table.concat(log, ","))

				-- coroutine.wrap error automatically closes C lua_toclose + Lua <close> in LIFO order
				log = {}
				local wrapped = coroutine.wrap(function()
					local l1 <close> = mk("wl1")
					m.callk(mk("wc1"), "wce", 0, function()
						local l2 <close> = mk("wl2")
						coroutine.yield("w-yield")
						error("wrap-boom", 0)
					end)
				end)
				assert(wrapped() == "w-yield")
				local okW, errW = pcall(wrapped)
				assert(not okW and tostring(errW):find("wrap-boom", 1, true), tostring(errW))
				assert(table.concat(log, ",") == "wl2:wrap-boom,wc1:wrap-boom,wl1:wrap-boom", "wrap LIFO: " .. table.concat(log, ","))

				-- coroutine.close() self-close inside lua_pcallk must NOT be caught by lua_pcallk and must close TBC LIFO
				log = {}
				m.reset_sync_k()
				local coSelf = coroutine.create(function()
					local l1 <close> = mk("sl1")
					m.pcallk(mk("sc1"), nil, "selfclose", 0, function()
						local l2 <close> = mk("sl2")
						coroutine.yield("about-to-selfclose")
						coroutine.close()
					end)
				end)
				local okS1, yS1 = coroutine.resume(coSelf)
				assert(okS1 and yS1 == "about-to-selfclose")
				-- Also verify debug.traceback sees suspended C frame while paused
				local tb = debug.traceback(coSelf, "paused")
				assert(tb:find("paused", 1, true) and tb:find("[C]", 1, true), "traceback missing C frame: " .. tb)
				local okS2 = coroutine.resume(coSelf)
				assert(okS2 and coroutine.status(coSelf) == "dead")
				assert(m.get_sync_k() == 0, "lua_pcallk k must NOT run on coroutine.close() self-close")
				assert(table.concat(log, ",") == "sl2:nil,sc1:nil,sl1:nil", "self-close LIFO: " .. table.concat(log, ","))
			end

			-- 12. Abandoned suspended C-yielded coroutines must be GC-collectable (no leaks!)
			do
				local weak = setmetatable({}, { __mode = "v" })
				for i = 1, 64 do
					local payload = { id = i, data = string.rep("z", 64) }
					local co = coroutine.create(function()
						return m.callk(nil, "gc" .. i, 1, function()
							return m.plain_yield_tbc(nil, payload)
						end)
					end)
					local ok = coroutine.resume(co)
					assert(ok)
					weak[i] = co
					weak[1000 + i] = payload
				end
				collectgarbage("collect")
				collectgarbage("collect")
				local alive = 0
				for _, v in pairs(weak) do
					if v ~= nil then alive = alive + 1 end
				end
				assert(alive == 0, "abandoned C-yielded coroutines leaked: " .. alive .. " still alive")
			end

			-- 13. C debug hook lua_yield(L, 0) on count & line hooks, plus invalid hook yield rejections
			do
				local co = coroutine.create(function()
					local sum = 0
					for i = 1, 50 do
						sum = sum + i
					end
					return sum
				end)
				m.set_yield_hook(co, "count", 7)
				local steps = 0
				local ok, val
				repeat
					ok, val = coroutine.resume(co)
					assert(ok, "count hook yield failed: " .. tostring(val))
					if coroutine.status(co) == "suspended" then
						steps = steps + 1
					end
				until coroutine.status(co) == "dead"
				assert(val == 1275 and steps > 5 and steps == m.get_hook_yields(),
					string.format("count hook mismatch: val=%s steps=%d hooks=%d", tostring(val), steps, m.get_hook_yields()))

				local coLine = coroutine.create(function()
					local x = 1
					x = x + 2
					x = x + 3
					return x
				end)
				m.set_yield_hook(coLine, "line", 0)
				local lsteps = 0
				repeat
					ok, val = coroutine.resume(coLine)
					assert(ok, "line hook yield failed: " .. tostring(val))
					if coroutine.status(coLine) == "suspended" then
						lsteps = lsteps + 1
					end
				until coroutine.status(coLine) == "dead"
				assert(val == 6 and lsteps >= 3, "line hook mismatch: val=" .. tostring(val) .. " steps=" .. lsteps)

				-- Invalid hook yields: yielding a value, yielding with k, or yielding on call event
				local coBad1 = coroutine.create(function() local a = 1; return a end)
				m.set_yield_hook(coBad1, "badval", 0)
				local okB1, errB1 = coroutine.resume(coBad1)
				assert(not okB1 and tostring(errB1):find("hooks cannot yield values", 1, true), tostring(errB1))

				local coBad2 = coroutine.create(function() local a = 1; return a end)
				m.set_yield_hook(coBad2, "badk", 0)
				local okB2, errB2 = coroutine.resume(coBad2)
				assert(not okB2 and tostring(errB2):find("hooks cannot continue", 1, true), tostring(errB2))

				local coBad3 = coroutine.create(function()
					local function inner() return 1 end
					return inner()
				end)
				m.set_yield_hook(coBad3, "call", 0)
				local okB3, errB3 = coroutine.resume(coBad3)
				assert(not okB3 and tostring(errB3):find("C-call boundary", 1, true), tostring(errB3))
			end

			return "ALL_CONT_TESTS_OK"
		`)
		if err != nil {
			t.Fatalf("continuation suite (jit=%v) failed: %v", jit, err)
		}
		if got, _ := s.ToString(res[0]); got != "ALL_CONT_TESTS_OK" {
			t.Fatalf("expected ALL_CONT_TESTS_OK, got %q", got)
		}
	}

	t.Run("noJIT", func(t *testing.T) { runSuite(t, false) })
	t.Run("JIT", func(t *testing.T) { runSuite(t, true) })
}

func TestCExtPCallKUncatchableAbort(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "context", contExtC)

	t.Run("InstructionLimit", func(t *testing.T) {
		s := moelua.New(moelua.WithInstructionLimit(5000))
		defer s.Close()
		if err := cext.Enable(s); err != nil {
			t.Fatalf("Enable: %v", err)
		}
		s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
		_, err := s.DoString(`
			package.cpath = CP
			local m = require("context")
			m.reset_sync_k()
			local co = coroutine.create(function()
				m.pcallk(nil, nil, "abort", 1, function()
					coroutine.yield("ready")
					while true do end
				end)
			end)
			assert(coroutine.resume(co))
			coroutine.resume(co)
		`)
		if err == nil || !strings.Contains(err.Error(), "instruction limit") {
			t.Fatalf("expected uncatchable instruction limit error, got %v", err)
		}
	})

	t.Run("ContextCancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		s := moelua.New(moelua.WithContext(ctx))
		defer s.Close()
		if err := cext.Enable(s); err != nil {
			t.Fatalf("Enable: %v", err)
		}
		s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
		s.RegisterFunc("cancel_now", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			cancel()
			return nil, nil
		})
		_, err := s.DoString(`
			package.cpath = CP
			local m = require("context")
			local co = coroutine.create(function()
				m.pcallk(nil, nil, "ctx", 1, function()
					coroutine.yield("go")
					cancel_now()
					while true do end
				end)
			end)
			assert(coroutine.resume(co))
			coroutine.resume(co)
		`)
		if err == nil {
			t.Fatalf("expected context cancellation error, got nil")
		}
	})
}

func TestCExtConcurrentMainResumeWorkers(t *testing.T) {
	if !cext.Supported() {
		t.Skip("cext not supported on this build")
	}
	dir := t.TempDir()
	_ = compileCExt(t, dir, "context", contExtC)

	const workers = 4
	const iters = 25
	// Each iteration i computes: a1(i) + r1(10) + r2(20) + r3(30) + uv(5) = i + 65.
	var wantTotal int64
	for i := int64(1); i <= iters; i++ {
		wantTotal += i + 65
	}

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			s := moelua.New()
			defer s.Close()
			if err := cext.Enable(s); err != nil {
				errs <- err
				return
			}
			s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+extSuffix())))
			res, err := s.DoString(`
				package.cpath = CP
				local m = require("context")
				return m.worker_step(25)
			`)
			if err != nil {
				errs <- err
				return
			}
			gotTotal, _ := res[0].ToInt()
			gotYields, _ := res[1].ToInt()
			if gotTotal != wantTotal || gotYields != iters*2 {
				errs <- fmt.Errorf("worker %d mismatch: total=%d (want %d), yields=%d (want %d)", id, gotTotal, wantTotal, gotYields, iters*2)
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
