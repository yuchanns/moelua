/*
** Copyright 2026 MoeLua Contributors. All rights reserved.
** Use of this source code is governed by the Apache License 2.0
** that can be found in the LICENSE file at the repository root.
**
** clua_capi.c: thin, mechanical 1:1 C API bridge exposing table `H` over
** PUC-Rio Lua 5.5.1 (lua.h / lauxlib.h / lualib.h) to drive the single-source
** frozen host-API conformance corpus under bench/compare/testdata/capi/.
**
** Every H.* function forwards arguments directly to its corresponding Lua C API
** call and returns raw results or raises raw errors. No test assertions or
** engine-specific logic belong here.
*/

#include <errno.h>
#include <setjmp.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "lua.h"
#include "lauxlib.h"
#include "lualib.h"

/* ---- Helpers ---- */

static const char *status_name(int st) {
  switch (st) {
    case LUA_OK: return "OK";
    case LUA_YIELD: return "YIELD";
    case LUA_ERRRUN: return "ERRRUN";
    case LUA_ERRSYNTAX: return "ERRSYNTAX";
    case LUA_ERRMEM: return "ERRMEM";
    case LUA_ERRERR: return "ERRERR";
    case LUA_ERRFILE: return "ERRFILE";
    default: return "UNKNOWN";
  }
}

static int type_from_name(lua_State *L, const char *name) {
  if (strcmp(name, "nil") == 0) return LUA_TNIL;
  if (strcmp(name, "boolean") == 0) return LUA_TBOOLEAN;
  if (strcmp(name, "lightuserdata") == 0) return LUA_TLIGHTUSERDATA;
  if (strcmp(name, "number") == 0) return LUA_TNUMBER;
  if (strcmp(name, "string") == 0) return LUA_TSTRING;
  if (strcmp(name, "table") == 0) return LUA_TTABLE;
  if (strcmp(name, "function") == 0) return LUA_TFUNCTION;
  if (strcmp(name, "userdata") == 0) return LUA_TUSERDATA;
  if (strcmp(name, "thread") == 0) return LUA_TTHREAD;
  return luaL_error(L, "unknown type name '%s'", name);
}

/* ---- 1. Version, types, values, arith, compare, formatting ---- */

static int h_version(lua_State *L) {
  lua_pushnumber(L, lua_version(L));
  return 1;
}

static int h_typename(lua_State *L) {
  lua_pushstring(L, lua_typename(L, lua_type(L, 1)));
  return 1;
}

static int h_typename_none(lua_State *L) {
  lua_pushstring(L, lua_typename(L, LUA_TNONE));
  return 1;
}

static int h_is_checks(lua_State *L) {
  int c_nil = lua_isnil(L, 1);
  int c_none = lua_isnone(L, 1);
  int c_nonenil = lua_isnoneornil(L, 1);
  int c_bool = lua_isboolean(L, 1);
  int c_int = lua_isinteger(L, 1);
  int c_num = lua_isnumber(L, 1);
  int c_str = lua_isstring(L, 1);
  int c_tbl = lua_istable(L, 1);
  int c_fn = lua_isfunction(L, 1);
  int c_cfn = lua_iscfunction(L, 1);
  int c_ud = lua_isuserdata(L, 1);
  int c_lud = lua_islightuserdata(L, 1);
  int c_th = lua_isthread(L, 1);
  lua_pushboolean(L, c_nil);
  lua_pushboolean(L, c_none);
  lua_pushboolean(L, c_nonenil);
  lua_pushboolean(L, c_bool);
  lua_pushboolean(L, c_int);
  lua_pushboolean(L, c_num);
  lua_pushboolean(L, c_str);
  lua_pushboolean(L, c_tbl);
  lua_pushboolean(L, c_fn);
  lua_pushboolean(L, c_cfn);
  lua_pushboolean(L, c_ud);
  lua_pushboolean(L, c_lud);
  lua_pushboolean(L, c_th);
  return 13;
}

static int h_to_bool(lua_State *L) {
  lua_pushboolean(L, lua_toboolean(L, 1));
  return 1;
}

static int h_to_number(lua_State *L) {
  int isnum = 0;
  lua_Number n = lua_tonumberx(L, 1, &isnum);
  if (isnum) lua_pushnumber(L, n);
  else lua_pushnil(L);
  lua_pushboolean(L, isnum);
  return 2;
}

static int h_to_integer(lua_State *L) {
  int isnum = 0;
  lua_Integer n = lua_tointegerx(L, 1, &isnum);
  if (isnum) lua_pushinteger(L, n);
  else lua_pushnil(L);
  lua_pushboolean(L, isnum);
  return 2;
}

static int h_to_string(lua_State *L) {
  if (lua_type(L, 1) != LUA_TSTRING) {
    lua_pushnil(L);
    lua_pushboolean(L, 0);
    return 2;
  }
  size_t len = 0;
  const char *s = lua_tolstring(L, 1, &len);
  lua_pushlstring(L, s, len);
  lua_pushboolean(L, 1);
  return 2;
}

static int h_coerce_string(lua_State *L) {
  size_t len = 0;
  const char *s = lua_tolstring(L, 1, &len);
  if (s == NULL) {
    lua_pushnil(L);
    lua_pushboolean(L, 0);
    return 2;
  }
  lua_pushlstring(L, s, len);
  lua_pushboolean(L, 1);
  return 2;
}

static int h_rawlen(lua_State *L) {
  lua_pushinteger(L, (lua_Integer)lua_rawlen(L, 1));
  return 1;
}

static int h_lightud(lua_State *L) {
  uintptr_t id = (uintptr_t)luaL_checkinteger(L, 1);
  lua_pushlightuserdata(L, (void *)id);
  return 1;
}

static int h_lightud_id(lua_State *L) {
  if (!lua_islightuserdata(L, 1)) {
    lua_pushnil(L);
    lua_pushboolean(L, 0);
    return 2;
  }
  lua_pushinteger(L, (lua_Integer)(uintptr_t)lua_touserdata(L, 1));
  lua_pushboolean(L, 1);
  return 2;
}

static int h_topointer_nonzero(lua_State *L) {
  lua_pushboolean(L, lua_topointer(L, 1) != NULL);
  return 1;
}

static int h_rawequal(lua_State *L) {
  lua_pushboolean(L, lua_rawequal(L, 1, 2));
  return 1;
}

static int h_arith(lua_State *L) {
  static const char *const names[] = {
    "add", "sub", "mul", "mod", "pow", "div", "idiv",
    "band", "bor", "bxor", "shl", "shr", "unm", "bnot", NULL
  };
  static const int ops[] = {
    LUA_OPADD, LUA_OPSUB, LUA_OPMUL, LUA_OPMOD, LUA_OPPOW, LUA_OPDIV, LUA_OPIDIV,
    LUA_OPBAND, LUA_OPBOR, LUA_OPBXOR, LUA_OPSHL, LUA_OPSHR, LUA_OPUNM, LUA_OPBNOT
  };
  int idx = luaL_checkoption(L, 1, NULL, names);
  int op = ops[idx];
  lua_pushvalue(L, 2);
  if (op != LUA_OPUNM && op != LUA_OPBNOT) {
    lua_pushvalue(L, 3);
  }
  lua_arith(L, op);
  return 1;
}

static int h_compare(lua_State *L) {
  static const char *const names[] = { "eq", "lt", "le", NULL };
  static const int ops[] = { LUA_OPEQ, LUA_OPLT, LUA_OPLE };
  int op = ops[luaL_checkoption(L, 1, NULL, names)];
  lua_pushboolean(L, lua_compare(L, 2, 3, op));
  return 1;
}

static int h_concat(lua_State *L) {
  int n = lua_gettop(L);
  lua_concat(L, n);
  return 1;
}

static int h_len(lua_State *L) {
  lua_len(L, 1);
  return 1;
}

static int h_numbertocstring(lua_State *L) {
  char buf[64];
  unsigned n = lua_numbertocstring(L, 1, buf);
  if (n == 0) {
    lua_pushnil(L);
    lua_pushboolean(L, 0);
    return 2;
  }
  lua_pushlstring(L, buf, n - 1);
  lua_pushboolean(L, 1);
  return 2;
}

static int h_stringtonumber(lua_State *L) {
  const char *s = luaL_checkstring(L, 1);
  size_t n = lua_stringtonumber(L, s);
  if (n == 0) {
    lua_pushnil(L);
    lua_pushinteger(L, 0);
    return 2;
  }
  lua_pushinteger(L, (lua_Integer)n);
  return 2;
}

static int h_pushfstring(lua_State *L) {
  const char *kind = luaL_checkstring(L, 1);
  if (strcmp(kind, "%%") == 0) {
    lua_pushfstring(L, "a%%b");
  } else if (strcmp(kind, "%s") == 0) {
    lua_pushfstring(L, "[%s]", luaL_checkstring(L, 2));
  } else if (strcmp(kind, "%f") == 0) {
    lua_pushfstring(L, "[%f]", luaL_checknumber(L, 2));
  } else if (strcmp(kind, "%I") == 0) {
    lua_pushfstring(L, "[%I]", (LUAI_UACINT)luaL_checkinteger(L, 2));
  } else if (strcmp(kind, "%d") == 0) {
    lua_pushfstring(L, "[%d]", (int)luaL_checkinteger(L, 2));
  } else if (strcmp(kind, "%c") == 0) {
    lua_pushfstring(L, "[%c]", (int)luaL_checkinteger(L, 2));
  } else if (strcmp(kind, "%U") == 0) {
    lua_pushfstring(L, "[%U]", (long)luaL_checkinteger(L, 2));
  } else if (strcmp(kind, "%p") == 0) {
    const char *res = lua_pushfstring(L, "%p", (void *)(uintptr_t)0x1234);
    lua_pushboolean(L, res != NULL && res[0] != '\0');
    return 1;
  } else {
    return luaL_error(L, "unknown pushfstring kind '%s'", kind);
  }
  return 1;
}

static int h_bytes(lua_State *L) {
  size_t len = 0;
  const char *s = luaL_checklstring(L, 1, &len);
  lua_pushlstring(L, s, len);
  return 1;
}

static int closure_accessor(lua_State *L) {
  const char *op = luaL_checkstring(L, 1);
  int idx = (int)luaL_checkinteger(L, 2);
  if (strcmp(op, "get") == 0) {
    lua_pushvalue(L, lua_upvalueindex(idx));
    return 1;
  } else if (strcmp(op, "set") == 0) {
    lua_pushvalue(L, 3);
    lua_replace(L, lua_upvalueindex(idx));
    return 0;
  }
  return luaL_error(L, "unknown op '%s'", op);
}

static int h_make_closure(lua_State *L) {
  int n = lua_gettop(L);
  lua_pushcclosure(L, closure_accessor, n);
  return 1;
}

/* ---- 2. External strings ---- */

static long extstr_release_count = 0;

static void *extstr_free_cb(void *ud, void *ptr, size_t osize, size_t nsize) {
  (void)osize;
  (void)nsize;
  if (ud != NULL) {
    (*(long *)ud)++;
  }
  free(ptr);
  return NULL;
}

static int h_extstr_reset(lua_State *L) {
  (void)L;
  extstr_release_count = 0;
  return 0;
}

static int h_extstr_releases(lua_State *L) {
  lua_pushinteger(L, (lua_Integer)extstr_release_count);
  return 1;
}

static int h_extstr(lua_State *L) {
  size_t len = 0;
  const char *s = luaL_checklstring(L, 1, &len);
  char *buf = (char *)malloc(len + 1);
  if (buf == NULL) return luaL_error(L, "malloc failed");
  memcpy(buf, s, len);
  buf[len] = '\0';
  lua_pushexternalstring(L, buf, len, extstr_free_cb, &extstr_release_count);
  return 1;
}

/* ---- 3. Globals, tables, metamethod indexing, refs, userdata ---- */

static int h_getglobal(lua_State *L) {
  lua_getglobal(L, luaL_checkstring(L, 1));
  return 1;
}

static int h_setglobal(lua_State *L) {
  const char *name = luaL_checkstring(L, 1);
  lua_pushvalue(L, 2);
  lua_setglobal(L, name);
  return 0;
}

static int h_index(lua_State *L) {
  lua_pushvalue(L, 2);
  lua_gettable(L, 1);
  return 1;
}

static int h_setindex(lua_State *L) {
  lua_pushvalue(L, 2);
  lua_pushvalue(L, 3);
  lua_settable(L, 1);
  return 0;
}

static int h_field(lua_State *L) {
  lua_getfield(L, 1, luaL_checkstring(L, 2));
  return 1;
}

static int h_setfield(lua_State *L) {
  const char *k = luaL_checkstring(L, 2);
  lua_pushvalue(L, 3);
  lua_setfield(L, 1, k);
  return 0;
}

static int h_indexi(lua_State *L) {
  lua_geti(L, 1, luaL_checkinteger(L, 2));
  return 1;
}

static int h_setindexi(lua_State *L) {
  lua_Integer idx = luaL_checkinteger(L, 2);
  lua_pushvalue(L, 3);
  lua_seti(L, 1, idx);
  return 0;
}

static int h_rawgetp(lua_State *L) {
  luaL_checktype(L, 1, LUA_TTABLE);
  uintptr_t id = (uintptr_t)luaL_checkinteger(L, 2);
  lua_rawgetp(L, 1, (const void *)id);
  return 1;
}

static int h_rawsetp(lua_State *L) {
  luaL_checktype(L, 1, LUA_TTABLE);
  uintptr_t id = (uintptr_t)luaL_checkinteger(L, 2);
  lua_pushvalue(L, 3);
  lua_rawsetp(L, 1, (const void *)id);
  return 0;
}

static int h_next(lua_State *L) {
  luaL_checktype(L, 1, LUA_TTABLE);
  lua_settop(L, 2);
  if (lua_next(L, 1)) return 2;
  lua_pushnil(L);
  return 1;
}

static int h_ref(lua_State *L) {
  luaL_checktype(L, 1, LUA_TTABLE);
  lua_pushvalue(L, 2);
  lua_pushinteger(L, luaL_ref(L, 1));
  return 1;
}

static int h_unref(lua_State *L) {
  luaL_checktype(L, 1, LUA_TTABLE);
  luaL_unref(L, 1, (int)luaL_checkinteger(L, 2));
  return 0;
}

static int h_newudata(lua_State *L) {
  size_t len = 0;
  const char *data = luaL_checklstring(L, 1, &len);
  int nuv = (int)luaL_optinteger(L, 2, 0);
  void *p = lua_newuserdatauv(L, len, nuv);
  if (len > 0) memcpy(p, data, len);
  return 1;
}

static int h_udata_bytes(lua_State *L) {
  if (lua_type(L, 1) != LUA_TUSERDATA) {
    lua_pushnil(L);
    lua_pushboolean(L, 0);
    return 2;
  }
  size_t len = lua_rawlen(L, 1);
  const char *p = (const char *)lua_touserdata(L, 1);
  lua_pushlstring(L, p, len);
  lua_pushboolean(L, 1);
  return 2;
}

static int h_getuv(lua_State *L) {
  int n = (int)luaL_checkinteger(L, 2);
  int t = lua_getiuservalue(L, 1, n);
  if (t == LUA_TNONE) {
    lua_pushnil(L);
    lua_pushboolean(L, 0);
    return 2;
  }
  lua_pushboolean(L, 1);
  return 2;
}

static int h_setuv(lua_State *L) {
  int n = (int)luaL_checkinteger(L, 2);
  lua_pushvalue(L, 3);
  int ok = lua_setiuservalue(L, 1, n);
  lua_pushboolean(L, ok);
  return 1;
}

static int h_newmt(lua_State *L) {
  int created = luaL_newmetatable(L, luaL_checkstring(L, 1));
  lua_pushboolean(L, created);
  return 2;
}

static int h_getmt(lua_State *L) {
  int t = luaL_getmetatable(L, luaL_checkstring(L, 1));
  if (t == LUA_TNIL) {
    lua_pushboolean(L, 0);
    return 2;
  }
  lua_pushboolean(L, 1);
  return 2;
}

static int h_setmt_name(lua_State *L) {
  const char *name = luaL_checkstring(L, 2);
  lua_pushvalue(L, 1);
  luaL_setmetatable(L, name);
  return 1;
}

static int h_testudata(lua_State *L) {
  const char *name = luaL_checkstring(L, 2);
  void *p = luaL_testudata(L, 1, name);
  if (p == NULL) {
    lua_pushnil(L);
    lua_pushboolean(L, 0);
    return 2;
  }
  lua_pushlstring(L, (const char *)p, lua_rawlen(L, 1));
  lua_pushboolean(L, 1);
  return 2;
}

static int h_checkudata(lua_State *L) {
  const char *name = luaL_checkstring(L, 2);
  void *p = luaL_checkudata(L, 1, name);
  lua_pushlstring(L, (const char *)p, lua_rawlen(L, 1));
  return 1;
}

static int h_getmetafield(lua_State *L) {
  int t = luaL_getmetafield(L, 1, luaL_checkstring(L, 2));
  if (t == LUA_TNIL) {
    lua_pushnil(L);
    lua_pushboolean(L, 0);
    return 2;
  }
  lua_pushboolean(L, 1);
  return 2;
}

static int h_callmeta(lua_State *L) {
  int ok = luaL_callmeta(L, 1, luaL_checkstring(L, 2));
  if (!ok) {
    lua_pushnil(L);
    lua_pushboolean(L, 0);
    return 2;
  }
  lua_pushboolean(L, 1);
  return 2;
}

static int h_getsubtable(lua_State *L) {
  int existed = luaL_getsubtable(L, 1, luaL_checkstring(L, 2));
  lua_pushboolean(L, existed);
  return 2;
}

/* ---- 4. Coroutines, continuations, TBC, ResetThread ---- */

static int h_isyieldable(lua_State *L) {
  lua_pushboolean(L, lua_isyieldable(L));
  return 1;
}

static int h_checkstack(lua_State *L) {
  lua_pushboolean(L, lua_checkstack(L, (int)luaL_checkinteger(L, 1)));
  return 1;
}

static int cont_invoke_kfn(lua_State *L, int status, lua_KContext ctx) {
  /* Stack: [1]=fn, [2]=kfn (or [1]=fn,[2]=msgh,[3]=kfn), [base..top]=results */
  int kslot = (int)ctx;
  int base = kslot + 1;
  int nres = lua_gettop(L) - base + 1;
  if (nres < 0) nres = 0;
  lua_pushvalue(L, kslot);
  lua_pushstring(L, status_name(status));
  for (int i = 0; i < nres; i++) {
    lua_pushvalue(L, base + i);
  }
  lua_call(L, 1 + nres, LUA_MULTRET);
  return lua_gettop(L) - (base + nres - 1);
}

static int h_callk_impl(lua_State *L) {
  /* args: [1]=fn, [2]=kfn, [3..top]=call args */
  int top = lua_gettop(L);
  int nargs = top >= 2 ? top - 2 : 0;
  lua_pushvalue(L, 1);
  lua_insert(L, 3); /* [1]=fn, [2]=kfn, [3]=fn, [4..]=args */
  lua_callk(L, nargs, LUA_MULTRET, 2, cont_invoke_kfn);
  return cont_invoke_kfn(L, LUA_OK, 2);
}

static int h_pcallk(lua_State *L) {
  /* args: [1]=fn, [2]=msgh (or nil), [3]=kfn, [4..top]=call args */
  int top = lua_gettop(L);
  int nargs = top >= 3 ? top - 3 : 0;
  int msgh = lua_isnil(L, 2) ? 0 : 2;
  lua_pushvalue(L, 1);
  lua_insert(L, 4); /* [1]=fn, [2]=msgh, [3]=kfn, [4]=fn, [5..]=args */
  int st = lua_pcallk(L, nargs, LUA_MULTRET, msgh, 3, cont_invoke_kfn);
  return cont_invoke_kfn(L, st, 3);
}

static int h_yieldk(lua_State *L) {
  /* args: [1]=kfn, [2..top]=yield values */
  int top = lua_gettop(L);
  int nres = top >= 1 ? top - 1 : 0;
  return lua_yieldk(L, nres, 1, cont_invoke_kfn);
}

static int toclose_k(lua_State *L, int status, lua_KContext ctx) {
  (void)ctx;
  /* Stack: [1]=vals, [2]=close_idx, [3]=fn, [4..3+n]=tbc slots, [4+n..top]=fn results */
  int n = (int)luaL_len(L, 1);
  int res_start = 4 + n;
  int nres = lua_gettop(L) - res_start + 1;
  if (nres < 0) nres = 0;
  lua_pushstring(L, status_name(status));
  for (int i = 0; i < nres; i++) lua_pushvalue(L, res_start + i);
  return 1 + nres;
}

static int h_toclose_run(lua_State *L) {
  /* args: [1]=vals table, [2]=close_from (1-based or 0; closes slots n..close_from in LIFO order), [3]=fn */
  luaL_checktype(L, 1, LUA_TTABLE);
  int close_from = (int)luaL_checkinteger(L, 2);
  luaL_checktype(L, 3, LUA_TFUNCTION);
  int n = (int)luaL_len(L, 1);
  lua_settop(L, 3);
  for (int i = 1; i <= n; i++) {
    lua_geti(L, 1, i);
    lua_toclose(L, -1);
  }
  if (close_from > 0 && close_from <= n) {
    for (int i = n; i >= close_from; i--) {
      lua_closeslot(L, 3 + i);
    }
  }
  lua_pushvalue(L, 3);
  lua_callk(L, 0, LUA_MULTRET, 0, toclose_k);
  return toclose_k(L, LUA_OK, 0);
}

static int h_thread_close_reuse(lua_State *L) {
  /* args: [1]=fn1, [2]=fn2. Creates thread, runs fn1, lua_closethread, runs fn2. */
  luaL_checktype(L, 1, LUA_TFUNCTION);
  luaL_checktype(L, 2, LUA_TFUNCTION);
  lua_State *co = lua_newthread(L);
  lua_pushvalue(L, 1);
  lua_xmove(L, co, 1);
  int nres1 = 0;
  int st1 = lua_resume(co, L, 0, &nres1);
  int cst = lua_closethread(co, L);
  const char *cerr = (cst != LUA_OK && lua_isstring(co, -1)) ? lua_tostring(co, -1) : NULL;
  lua_pushstring(L, status_name(st1));
  lua_pushstring(L, status_name(cst));
  if (cerr) lua_pushstring(L, cerr); else lua_pushnil(L);
  /* Reuse the reset thread with fn2 */
  lua_pushvalue(L, 2);
  lua_xmove(L, co, 1);
  int nres2 = 0;
  int st2 = lua_resume(co, L, 0, &nres2);
  lua_pushstring(L, status_name(st2));
  if (nres2 > 0) {
    lua_xmove(co, L, 1);
  } else {
    lua_pushnil(L);
  }
  return 5;
}

/* ---- 5. lauxlib, Buffer, Load/Dump, FileResult ---- */

static int h_where(lua_State *L) {
  luaL_where(L, (int)luaL_checkinteger(L, 1));
  return 1;
}

static int h_errorf(lua_State *L) {
  return luaL_error(L, "%s", luaL_checkstring(L, 1));
}

static int h_raise_val(lua_State *L) {
  lua_settop(L, 1);
  return lua_error(L);
}

static int h_argerror(lua_State *L) {
  return luaL_argerror(L, (int)luaL_checkinteger(L, 1), luaL_checkstring(L, 2));
}

static int h_typeerror(lua_State *L) {
  return luaL_typeerror(L, (int)luaL_checkinteger(L, 1), luaL_checkstring(L, 2));
}

static int h_checkany(lua_State *L) {
  luaL_checkany(L, 1);
  lua_pushvalue(L, 1);
  return 1;
}

static int h_checktype(lua_State *L) {
  int t = type_from_name(L, luaL_checkstring(L, 1));
  luaL_checktype(L, 2, t);
  lua_pushvalue(L, 2);
  return 1;
}

static int h_checkstring(lua_State *L) {
  size_t len = 0;
  const char *s = luaL_checklstring(L, 1, &len);
  lua_pushlstring(L, s, len);
  return 1;
}

static int h_optstring(lua_State *L) {
  const char *def = luaL_checkstring(L, 1);
  size_t len = 0;
  const char *s = luaL_optlstring(L, 2, def, &len);
  lua_pushlstring(L, s, len);
  return 1;
}

static int h_checknumber(lua_State *L) {
  lua_pushnumber(L, luaL_checknumber(L, 1));
  return 1;
}

static int h_optnumber(lua_State *L) {
  lua_Number def = luaL_checknumber(L, 1);
  lua_pushnumber(L, luaL_optnumber(L, 2, def));
  return 1;
}

static int h_checkint(lua_State *L) {
  lua_pushinteger(L, luaL_checkinteger(L, 1));
  return 1;
}

static int h_method_checkint2(lua_State *L) {
  lua_pushinteger(L, luaL_checkinteger(L, 2));
  return 1;
}

static int h_optint(lua_State *L) {
  lua_Integer def = luaL_checkinteger(L, 1);
  lua_pushinteger(L, luaL_optinteger(L, 2, def));
  return 1;
}

static int h_checkoption(lua_State *L) {
  const char *def = lua_isnil(L, 1) ? NULL : luaL_checkstring(L, 1);
  luaL_checktype(L, 2, LUA_TTABLE);
  int n = (int)luaL_len(L, 2);
  const char *opts[16];
  if (n >= 16) return luaL_error(L, "too many options");
  if (def == NULL && lua_isnone(L, 3)) {
    opts[0] = NULL;
    return luaL_checkoption(L, 3, NULL, opts);
  }
  lua_settop(L, 3);
  for (int i = 0; i < n; i++) {
    lua_geti(L, 2, i + 1);
    opts[i] = luaL_checkstring(L, -1);
  }
  opts[n] = NULL;
  int idx = luaL_checkoption(L, 3, def, opts);
  lua_pushinteger(L, idx);
  return 1;
}

static int h_tolstring(lua_State *L) {
  size_t len = 0;
  const char *s = luaL_tolstring(L, 1, &len);
  lua_pushlstring(L, s, len);
  return 1;
}

static int h_lenint(lua_State *L) {
  lua_pushinteger(L, luaL_len(L, 1));
  return 1;
}

static int h_gsub(lua_State *L) {
  luaL_gsub(L, luaL_checkstring(L, 1), luaL_checkstring(L, 2), luaL_checkstring(L, 3));
  return 1;
}

static int h_buffer_run(lua_State *L) {
  /* ops: array of {op, arg1, arg2, arg3}.
  ** Pop temporary Lua values before mutating luaL_Buffer so the stack top
  ** always belongs exclusively to B (matching lauxlib.h buffer discipline). */
  luaL_checktype(L, 1, LUA_TTABLE);
  int n = (int)luaL_len(L, 1);
  luaL_Buffer B;
  luaL_buffinit(L, &B);
  for (int i = 1; i <= n; i++) {
    char op[32];
    lua_geti(L, 1, i);
    lua_geti(L, -1, 1);
    snprintf(op, sizeof(op), "%s", luaL_checkstring(L, -1));
    lua_pop(L, 1);
    if (strcmp(op, "char") == 0) {
      lua_geti(L, -1, 2);
      char ch = (char)luaL_checkinteger(L, -1);
      lua_pop(L, 2);
      luaL_addchar(&B, ch);
    } else if (strcmp(op, "str") == 0) {
      lua_geti(L, -1, 2);
      size_t len = 0;
      const char *s = luaL_checklstring(L, -1, &len);
      char *tmp = (char *)malloc(len + 1);
      if (tmp == NULL) return luaL_error(L, "malloc failed");
      memcpy(tmp, s, len);
      lua_pop(L, 2);
      luaL_addlstring(&B, tmp, len);
      free(tmp);
    } else if (strcmp(op, "val") == 0) {
      lua_geti(L, -1, 2);
      lua_remove(L, -2); /* drop op table, leave only value on top of B */
      luaL_addvalue(&B);
    } else if (strcmp(op, "tolstr_val") == 0) {
      lua_geti(L, -1, 2);
      lua_remove(L, -2);
      luaL_tolstring(L, -1, NULL);
      lua_remove(L, -2);
      luaL_addvalue(&B);
    } else if (strcmp(op, "prep") == 0) {
      lua_geti(L, -1, 2);
      size_t len = 0;
      const char *s = luaL_checklstring(L, -1, &len);
      char *tmp = (char *)malloc(len + 1);
      if (tmp == NULL) return luaL_error(L, "malloc failed");
      memcpy(tmp, s, len);
      lua_pop(L, 2);
      char *p = luaL_prepbuffsize(&B, len);
      memcpy(p, tmp, len);
      free(tmp);
      luaL_addsize(&B, len);
    } else if (strcmp(op, "sub") == 0) {
      lua_geti(L, -1, 2);
      size_t k = (size_t)luaL_checkinteger(L, -1);
      lua_pop(L, 2);
      luaL_buffsub(&B, k);
    } else if (strcmp(op, "gsub") == 0) {
      lua_geti(L, -1, 2);
      lua_geti(L, -2, 3);
      lua_geti(L, -3, 4);
      char *s = strdup(luaL_checkstring(L, -3));
      char *p = strdup(luaL_checkstring(L, -2));
      char *r = strdup(luaL_checkstring(L, -1));
      lua_pop(L, 4);
      if (!s || !p || !r) { free(s); free(p); free(r); return luaL_error(L, "strdup failed"); }
      luaL_addgsub(&B, s, p, r);
      free(s); free(p); free(r);
    } else if (strcmp(op, "resultsize") == 0) {
      lua_geti(L, -1, 2);
      size_t len = 0;
      const char *s = luaL_checklstring(L, -1, &len);
      char *tmp = (char *)malloc(len + 1);
      if (tmp == NULL) return luaL_error(L, "malloc failed");
      memcpy(tmp, s, len);
      lua_pop(L, 2);
      char *p = luaL_prepbuffsize(&B, len);
      memcpy(p, tmp, len);
      free(tmp);
      luaL_pushresultsize(&B, len);
      return 1;
    } else {
      lua_pop(L, 1);
      return luaL_error(L, "unknown buffer op '%s'", op);
    }
  }
  luaL_pushresult(&B);
  return 1;
}

typedef struct DumpBuf {
  char *data;
  size_t len;
  size_t cap;
} DumpBuf;

static int dump_writer(lua_State *L, const void *p, size_t sz, void *ud) {
  (void)L;
  DumpBuf *db = (DumpBuf *)ud;
  if (db->len + sz > db->cap) {
    size_t ncap = db->cap ? db->cap * 2 : 256;
    while (ncap < db->len + sz) ncap *= 2;
    char *nd = (char *)realloc(db->data, ncap);
    if (nd == NULL) return 1;
    db->data = nd;
    db->cap = ncap;
  }
  memcpy(db->data + db->len, p, sz);
  db->len += sz;
  return 0;
}

static int h_load_dump(lua_State *L) {
  /* args: src, name, mode, strip, reload_mode */
  size_t len = 0;
  const char *src = luaL_checklstring(L, 1, &len);
  const char *name = luaL_checkstring(L, 2);
  const char *mode = lua_isnil(L, 3) ? NULL : luaL_checkstring(L, 3);
  int strip = lua_toboolean(L, 4);
  const char *rmode = lua_isnil(L, 5) ? NULL : luaL_checkstring(L, 5);
  int st = luaL_loadbufferx(L, src, len, name, mode);
  if (st != LUA_OK) {
    lua_pushstring(L, status_name(st));
    lua_pushvalue(L, -2);
    return 2;
  }
  DumpBuf db = {NULL, 0, 0};
  int dst = lua_dump(L, dump_writer, &db, strip);
  if (dst != 0) {
    free(db.data);
    lua_pushstring(L, "DUMPERR");
    lua_pushinteger(L, dst);
    return 2;
  }
  int st2 = luaL_loadbufferx(L, db.data, db.len, name, rmode);
  free(db.data);
  if (st2 != LUA_OK) {
    lua_pushstring(L, status_name(st2));
    lua_pushvalue(L, -2);
    return 2;
  }
  lua_pushstring(L, "OK");
  lua_pushvalue(L, -2);
  return 2;
}

static int h_fileresult(lua_State *L) {
  int eno = (int)luaL_checkinteger(L, 1);
  const char *fname = lua_isnil(L, 2) ? NULL : luaL_checkstring(L, 2);
  errno = eno;
  return luaL_fileresult(L, 0, fname);
}

/* ---- 6. GC 10 ops + 6 params, warnings, debug, upvalues, hooks, substates ---- */

static int gc_param_from_name(lua_State *L, const char *name) {
  if (strcmp(name, "minormul") == 0) return LUA_GCPMINORMUL;
  if (strcmp(name, "majorminor") == 0) return LUA_GCPMAJORMINOR;
  if (strcmp(name, "minormajor") == 0) return LUA_GCPMINORMAJOR;
  if (strcmp(name, "pause") == 0) return LUA_GCPPAUSE;
  if (strcmp(name, "stepmul") == 0) return LUA_GCPSTEPMUL;
  if (strcmp(name, "stepsize") == 0) return LUA_GCPSTEPSIZE;
  return luaL_error(L, "unknown gc param '%s'", name);
}

static int h_gc(lua_State *L) {
  const char *op = luaL_checkstring(L, 1);
  if (strcmp(op, "stop") == 0) {
    lua_pushinteger(L, lua_gc(L, LUA_GCSTOP));
  } else if (strcmp(op, "restart") == 0) {
    lua_pushinteger(L, lua_gc(L, LUA_GCRESTART));
  } else if (strcmp(op, "collect") == 0) {
    lua_pushinteger(L, lua_gc(L, LUA_GCCOLLECT));
  } else if (strcmp(op, "count") == 0) {
    int kb = lua_gc(L, LUA_GCCOUNT);
    int b = lua_gc(L, LUA_GCCOUNTB);
    lua_pushinteger(L, kb);
    lua_pushinteger(L, b);
    return 2;
  } else if (strcmp(op, "step") == 0) {
    lua_pushboolean(L, lua_gc(L, LUA_GCSTEP, (int)luaL_optinteger(L, 2, 0)));
  } else if (strcmp(op, "isrunning") == 0) {
    lua_pushboolean(L, lua_gc(L, LUA_GCISRUNNING));
  } else if (strcmp(op, "gen") == 0) {
    int prev = lua_gc(L, LUA_GCGEN);
    lua_pushstring(L, prev == LUA_GCGEN ? "gen" : "inc");
  } else if (strcmp(op, "inc") == 0) {
    int prev = lua_gc(L, LUA_GCINC);
    lua_pushstring(L, prev == LUA_GCGEN ? "gen" : "inc");
  } else if (strcmp(op, "param") == 0) {
    int p = gc_param_from_name(L, luaL_checkstring(L, 2));
    int val = (int)luaL_optinteger(L, 3, -1);
    lua_pushinteger(L, lua_gc(L, LUA_GCPARAM, p, val));
  } else {
    return luaL_error(L, "unknown gc op '%s'", op);
  }
  return 1;
}

typedef struct WarnCapture {
  char buf[4096];
  size_t len;
  int enabled;
  int in_cont;
} WarnCapture;

static void warn_capture_fn(void *ud, const char *msg, int tocont) {
  WarnCapture *w = (WarnCapture *)ud;
  if (!w->in_cont && msg[0] == '@') {
    if (strcmp(msg, "@off") == 0) w->enabled = 0;
    else if (strcmp(msg, "@on") == 0) w->enabled = 1;
    w->in_cont = tocont;
    return;
  }
  if (w->enabled) {
    size_t mlen = strlen(msg);
    if (!w->in_cont && w->len + 1 < sizeof(w->buf)) {
      if (w->len > 0) w->buf[w->len++] = '|';
    }
    if (w->len + mlen < sizeof(w->buf)) {
      memcpy(w->buf + w->len, msg, mlen);
      w->len += mlen;
    }
  }
  w->in_cont = tocont;
}

static int h_warn(lua_State *L) {
  lua_warning(L, luaL_checkstring(L, 1), lua_toboolean(L, 2));
  return 0;
}

static int h_capture_warnings(lua_State *L) {
  luaL_checktype(L, 1, LUA_TFUNCTION);
  WarnCapture w;
  memset(&w, 0, sizeof(w));
  w.enabled = 1;
  lua_setwarnf(L, warn_capture_fn, &w);
  int st = lua_pcall(L, 0, 0, 0);
  lua_setwarnf(L, NULL, NULL);
  lua_pushstring(L, status_name(st));
  lua_pushlstring(L, w.buf, w.len);
  return 2;
}

static int h_getinfo(lua_State *L) {
  const char *what = luaL_checkstring(L, 2);
  lua_Debug ar;
  memset(&ar, 0, sizeof(ar));
  if (lua_isinteger(L, 1)) {
    int lvl = (int)lua_tointeger(L, 1);
    if (!lua_getstack(L, lvl, &ar)) {
      lua_pushnil(L);
      return 1;
    }
    if (!lua_getinfo(L, what, &ar)) {
      lua_pushnil(L);
      return 1;
    }
  } else {
    luaL_checktype(L, 1, LUA_TFUNCTION);
    char fwhat[32];
    snprintf(fwhat, sizeof(fwhat), ">%s", what);
    lua_pushvalue(L, 1);
    if (!lua_getinfo(L, fwhat, &ar)) {
      lua_pushnil(L);
      return 1;
    }
  }
  lua_newtable(L);
  if (strchr(what, 'n')) {
    if (ar.name) { lua_pushstring(L, ar.name); lua_setfield(L, -2, "name"); }
    if (ar.namewhat) { lua_pushstring(L, ar.namewhat); lua_setfield(L, -2, "namewhat"); }
  }
  if (strchr(what, 'S')) {
    if (ar.what) { lua_pushstring(L, ar.what); lua_setfield(L, -2, "what"); }
    lua_pushstring(L, ar.short_src); lua_setfield(L, -2, "short_src");
    lua_pushinteger(L, ar.linedefined); lua_setfield(L, -2, "linedefined");
    lua_pushinteger(L, ar.lastlinedefined); lua_setfield(L, -2, "lastlinedefined");
  }
  if (strchr(what, 'l')) {
    lua_pushinteger(L, ar.currentline); lua_setfield(L, -2, "currentline");
  }
  if (strchr(what, 'u')) {
    lua_pushinteger(L, ar.nups); lua_setfield(L, -2, "nups");
    lua_pushinteger(L, ar.nparams); lua_setfield(L, -2, "nparams");
    lua_pushboolean(L, ar.isvararg); lua_setfield(L, -2, "isvararg");
  }
  if (strchr(what, 't')) {
    lua_pushboolean(L, ar.istailcall); lua_setfield(L, -2, "istailcall");
    lua_pushinteger(L, ar.extraargs); lua_setfield(L, -2, "extraargs");
  }
  return 1;
}

static int h_getlocal(lua_State *L) {
  int lvl = (int)luaL_checkinteger(L, 1);
  int idx = (int)luaL_checkinteger(L, 2);
  lua_Debug ar;
  if (!lua_getstack(L, lvl, &ar)) {
    lua_pushnil(L);
    return 1;
  }
  const char *name = lua_getlocal(L, &ar, idx);
  if (name == NULL) {
    lua_pushnil(L);
    return 1;
  }
  lua_pushstring(L, name);
  lua_insert(L, -2);
  return 2;
}

static int h_setlocal(lua_State *L) {
  int lvl = (int)luaL_checkinteger(L, 1);
  int idx = (int)luaL_checkinteger(L, 2);
  lua_Debug ar;
  if (!lua_getstack(L, lvl, &ar)) {
    lua_pushnil(L);
    return 1;
  }
  lua_pushvalue(L, 3);
  const char *name = lua_setlocal(L, &ar, idx);
  if (name == NULL) {
    lua_pop(L, 1);
    lua_pushnil(L);
    return 1;
  }
  lua_pushstring(L, name);
  return 1;
}

static int h_getupvalue(lua_State *L) {
  luaL_checktype(L, 1, LUA_TFUNCTION);
  int n = (int)luaL_checkinteger(L, 2);
  const char *name = lua_getupvalue(L, 1, n);
  if (name == NULL) {
    lua_pushnil(L);
    return 1;
  }
  lua_pushstring(L, name);
  lua_insert(L, -2);
  return 2;
}

static int h_setupvalue(lua_State *L) {
  luaL_checktype(L, 1, LUA_TFUNCTION);
  int n = (int)luaL_checkinteger(L, 2);
  lua_pushvalue(L, 3);
  const char *name = lua_setupvalue(L, 1, n);
  if (name == NULL) {
    lua_pop(L, 1);
    lua_pushnil(L);
    return 1;
  }
  lua_pushstring(L, name);
  return 1;
}

static int h_upvaluejoin(lua_State *L) {
  luaL_checktype(L, 1, LUA_TFUNCTION);
  int n1 = (int)luaL_checkinteger(L, 2);
  luaL_checktype(L, 3, LUA_TFUNCTION);
  int n2 = (int)luaL_checkinteger(L, 4);
  lua_upvaluejoin(L, 1, n1, 3, n2);
  return 0;
}

static int h_upvalueid_eq(lua_State *L) {
  luaL_checktype(L, 1, LUA_TFUNCTION);
  int n1 = (int)luaL_checkinteger(L, 2);
  luaL_checktype(L, 3, LUA_TFUNCTION);
  int n2 = (int)luaL_checkinteger(L, 4);
  void *id1 = lua_upvalueid(L, 1, n1);
  void *id2 = lua_upvalueid(L, 3, n2);
  lua_pushboolean(L, id1 != NULL && id1 == id2);
  return 1;
}

static char hook_log[4096];
static size_t hook_log_len = 0;

static void host_hook_cb(lua_State *L, lua_Debug *ar) {
  (void)L;
  const char *ev = "?";
  switch (ar->event) {
    case LUA_HOOKCALL: ev = "c"; break;
    case LUA_HOOKRET: ev = "r"; break;
    case LUA_HOOKLINE: ev = "l"; break;
    case LUA_HOOKCOUNT: ev = "k"; break;
    case LUA_HOOKTAILCALL: ev = "t"; break;
  }
  if (hook_log_len + 16 < sizeof(hook_log)) {
    if (hook_log_len > 0) hook_log[hook_log_len++] = ',';
    if (ar->event == LUA_HOOKLINE) {
      hook_log_len += (size_t)snprintf(hook_log + hook_log_len, sizeof(hook_log) - hook_log_len, "l:%d", ar->currentline);
    } else {
      hook_log[hook_log_len++] = ev[0];
    }
  }
}

static int h_host_hook(lua_State *L) {
  const char *smask = luaL_checkstring(L, 1);
  int count = (int)luaL_checkinteger(L, 2);
  luaL_checktype(L, 3, LUA_TFUNCTION);
  int mask = 0;
  if (strchr(smask, 'c')) mask |= LUA_MASKCALL;
  if (strchr(smask, 'r')) mask |= LUA_MASKRET;
  if (strchr(smask, 'l')) mask |= LUA_MASKLINE;
  if (count > 0) mask |= LUA_MASKCOUNT;
  hook_log_len = 0;
  lua_sethook(L, host_hook_cb, mask, count);
  int gm = lua_gethookmask(L);
  int gc = lua_gethookcount(L);
  int st = lua_pcall(L, 0, 0, 0);
  lua_sethook(L, NULL, 0, 0);
  lua_pushstring(L, status_name(st));
  lua_pushinteger(L, gm);
  lua_pushinteger(L, gc);
  lua_pushlstring(L, hook_log, hook_log_len);
  return 4;
}

/* ---- Sub-state runner (AllocHook / memlimit / AtPanic / WithSeed / OpenSelectedLibs) ---- */

typedef struct SubAlloc {
  size_t used;
  size_t limit;
  int fail_at;
  int alloc_calls;
  int active;
  int failed_count;
} SubAlloc;

static void *sub_alloc(void *ud, void *ptr, size_t osize, size_t nsize) {
  SubAlloc *a = (SubAlloc *)ud;
  size_t old_sz = (ptr == NULL) ? 0 : osize;
  if (nsize == 0) {
    if (ptr != NULL) {
      a->used -= old_sz;
      free(ptr);
    }
    return NULL;
  }
  if (a->active && nsize > old_sz) {
    a->alloc_calls++;
    if (a->fail_at > 0 && a->alloc_calls >= a->fail_at) {
      a->failed_count++;
      return NULL;
    }
    if (a->limit > 0 && a->used + (nsize - old_sz) > a->limit) {
      a->failed_count++;
      return NULL;
    }
  }
  void *np = realloc(ptr, nsize);
  if (np == NULL) return NULL;
  a->used = a->used - old_sz + nsize;
  return np;
}

static jmp_buf panic_jmp;
static char panic_msg_buf[512];

static int sub_atpanic(lua_State *L) {
  const char *m = lua_tostring(L, -1);
  snprintf(panic_msg_buf, sizeof(panic_msg_buf), "%s", m ? m : "(non-string)");
  longjmp(panic_jmp, 1);
  return 0;
}

static int h_substate_run(lua_State *L) {
  /* opts table: { seed=int, libs=int, fail_at=int, memlimit=int, unprotected=bool }, code=string */
  luaL_checktype(L, 1, LUA_TTABLE);
  size_t clen = 0;
  const char *code = luaL_checklstring(L, 2, &clen);
  SubAlloc sa;
  memset(&sa, 0, sizeof(sa));

  lua_getfield(L, 1, "seed");
  unsigned seed = lua_isnil(L, -1) ? luaL_makeseed(NULL) : (unsigned)lua_tointeger(L, -1);
  lua_pop(L, 1);

  lua_getfield(L, 1, "libs");
  int libs = lua_isnil(L, -1) ? ~0 : (int)lua_tointeger(L, -1);
  lua_pop(L, 1);

  lua_getfield(L, 1, "fail_at");
  sa.fail_at = (int)luaL_optinteger(L, -1, 0);
  lua_pop(L, 1);

  lua_getfield(L, 1, "memlimit");
  sa.limit = (size_t)luaL_optinteger(L, -1, 0);
  lua_pop(L, 1);

  lua_getfield(L, 1, "unprotected");
  int unprot = lua_toboolean(L, -1);
  lua_pop(L, 1);

  lua_State *S = lua_newstate(sub_alloc, &sa, seed);
  if (S == NULL) return luaL_error(L, "newstate failed");
  luaL_openselectedlibs(S, libs, 0);

  if (unprot) {
    panic_msg_buf[0] = '\0';
    lua_atpanic(S, sub_atpanic);
    if (setjmp(panic_jmp) == 0) {
      int st = luaL_loadbufferx(S, code, clen, "=(sub)", "t");
      if (st != LUA_OK) lua_error(S);
      sa.active = 1;
      lua_call(S, 0, 1);
      sa.active = 0;
      lua_pushstring(L, "OK");
      size_t rlen = 0;
      const char *r = luaL_tolstring(S, -1, &rlen);
      lua_pushlstring(L, r, rlen);
    } else {
      sa.active = 0;
      lua_pushstring(L, "PANIC");
      lua_pushstring(L, panic_msg_buf);
    }
    lua_close(S);
    return 2;
  }

  sa.active = 1;
  int st = luaL_loadbufferx(S, code, clen, "=(sub)", "t");
  if (st == LUA_OK) {
    st = lua_pcall(S, 0, 1, 0);
  }
  sa.active = 0;
  lua_pushstring(L, status_name(st));
  if (st == LUA_OK) {
    if (lua_isnoneornil(S, -1)) {
      lua_pushnil(L);
    } else {
      size_t rlen = 0;
      const char *r = luaL_tolstring(S, -1, &rlen);
      lua_pushlstring(L, r, rlen);
    }
  } else {
    const char *e = lua_tostring(S, -1);
    lua_pushstring(L, e ? e : "(non-string)");
  }
  lua_pushboolean(L, sa.failed_count > 0);
  lua_close(S);
  return 3;
}

static const luaL_Reg h_funcs[] = {
  {"version", h_version},
  {"typename", h_typename},
  {"typename_none", h_typename_none},
  {"is_checks", h_is_checks},
  {"to_bool", h_to_bool},
  {"to_number", h_to_number},
  {"to_integer", h_to_integer},
  {"to_string", h_to_string},
  {"coerce_string", h_coerce_string},
  {"rawlen", h_rawlen},
  {"lightud", h_lightud},
  {"lightud_id", h_lightud_id},
  {"topointer_nonzero", h_topointer_nonzero},
  {"rawequal", h_rawequal},
  {"arith", h_arith},
  {"compare", h_compare},
  {"concat", h_concat},
  {"len", h_len},
  {"numbertocstring", h_numbertocstring},
  {"stringtonumber", h_stringtonumber},
  {"pushfstring", h_pushfstring},
  {"bytes", h_bytes},
  {"make_closure", h_make_closure},
  {"extstr_reset", h_extstr_reset},
  {"extstr_releases", h_extstr_releases},
  {"extstr", h_extstr},
  {"getglobal", h_getglobal},
  {"setglobal", h_setglobal},
  {"index", h_index},
  {"setindex", h_setindex},
  {"field", h_field},
  {"setfield", h_setfield},
  {"indexi", h_indexi},
  {"setindexi", h_setindexi},
  {"rawgetp", h_rawgetp},
  {"rawsetp", h_rawsetp},
  {"next", h_next},
  {"ref", h_ref},
  {"unref", h_unref},
  {"newudata", h_newudata},
  {"udata_bytes", h_udata_bytes},
  {"getuv", h_getuv},
  {"setuv", h_setuv},
  {"newmt", h_newmt},
  {"getmt", h_getmt},
  {"setmt_name", h_setmt_name},
  {"testudata", h_testudata},
  {"checkudata", h_checkudata},
  {"getmetafield", h_getmetafield},
  {"callmeta", h_callmeta},
  {"getsubtable", h_getsubtable},
  {"isyieldable", h_isyieldable},
  {"checkstack", h_checkstack},
  {"callk", h_callk_impl},
  {"pcallk", h_pcallk},
  {"yieldk", h_yieldk},
  {"toclose_run", h_toclose_run},
  {"thread_close_reuse", h_thread_close_reuse},
  {"where", h_where},
  {"errorf", h_errorf},
  {"raise_val", h_raise_val},
  {"argerror", h_argerror},
  {"typeerror", h_typeerror},
  {"checkany", h_checkany},
  {"checktype", h_checktype},
  {"checkstring", h_checkstring},
  {"optstring", h_optstring},
  {"checknumber", h_checknumber},
  {"optnumber", h_optnumber},
  {"checkint", h_checkint},
  {"method_checkint2", h_method_checkint2},
  {"optint", h_optint},
  {"checkoption", h_checkoption},
  {"tolstring", h_tolstring},
  {"lenint", h_lenint},
  {"gsub", h_gsub},
  {"buffer_run", h_buffer_run},
  {"load_dump", h_load_dump},
  {"fileresult", h_fileresult},
  {"gc", h_gc},
  {"warn", h_warn},
  {"capture_warnings", h_capture_warnings},
  {"getinfo", h_getinfo},
  {"getlocal", h_getlocal},
  {"setlocal", h_setlocal},
  {"getupvalue", h_getupvalue},
  {"setupvalue", h_setupvalue},
  {"upvaluejoin", h_upvaluejoin},
  {"upvalueid_eq", h_upvalueid_eq},
  {"host_hook", h_host_hook},
  {"substate_run", h_substate_run},
  {NULL, NULL}
};

static int msghandler(lua_State *L) {
  const char *msg = lua_tostring(L, 1);
  if (msg == NULL) {
    if (luaL_callmeta(L, 1, "__tostring") && lua_type(L, -1) == LUA_TSTRING)
      return 1;
    msg = lua_pushfstring(L, "(error object is a %s value)", luaL_typename(L, 1));
  }
  luaL_traceback(L, L, msg, 1);
  return 1;
}

int main(int argc, char **argv) {
  if (argc < 2) {
    fprintf(stderr, "usage: clua_capi <script.lua>\n");
    return 2;
  }
  lua_State *L = luaL_newstate();
  if (L == NULL) {
    fprintf(stderr, "clua_capi: cannot create state\n");
    return 1;
  }
  luaL_openlibs(L);
  luaL_newlib(L, h_funcs);
  lua_setglobal(L, "H");

  lua_pushcfunction(L, msghandler);
  int base = lua_gettop(L);
  int st = luaL_loadfile(L, argv[1]);
  if (st == LUA_OK) {
    st = lua_pcall(L, 0, 0, base);
  }
  if (st != LUA_OK) {
    const char *msg = lua_tostring(L, -1);
    fprintf(stderr, "%s: %s\n", argv[0], msg ? msg : "(error object is not a string)");
    lua_close(L);
    return 1;
  }
  lua_close(L);
  return 0;
}
