#ifndef MOELUA_CAPI_H
#define MOELUA_CAPI_H

#include <stddef.h>
#include <stdint.h>

/*
 * Shared C <-> Go dispatch ABI for MoeLua's Lua 5.5.1 C extension bridge.
 *
 * All communication from the C API implementation into Go flows through ONE
 * single exported Go CGo entry point:
 *   uintptr_t moeluaCapiDispatch(uintptr_t state_id, uintptr_t op, moelua_req *req, void *p0, void *p1)
 *
 * moelua_req contains ONLY plain integer fields (ptrdata == 0 on Go side) so
 * Go never emits GC write barriers when updating fields on the C stack.
 */

struct lua_State;

typedef struct moelua_req {
    uint64_t a0;
    uint64_t a1;
    uint64_t a2;
    uint64_t a3;
    uint64_t r0;
    uint64_t r1;
    int32_t  err; /* non-zero => C shim unwinds via _longjmp/longjmp */
    int32_t  pad;
} moelua_req;

typedef struct moelua_debug_info {
    uint64_t name_ptr;
    uint64_t namewhat_ptr;
    uint64_t what_ptr;
    uint64_t source_ptr;
    uint64_t srclen;
    int32_t  currentline;
    int32_t  linedefined;
    int32_t  lastlinedefined;
    uint8_t  nups;
    uint8_t  nparams;
    uint8_t  isvararg;
    uint8_t  istailcall;
    uint8_t  extraargs;
    uint8_t  pad[3];
    int32_t  ftransfer;
    int32_t  ntransfer;
    char     short_src[60]; /* LUA_IDSIZE */
} moelua_debug_info;

/* Exact 16-byte binary match for vm.Value { bits uint64; tag uint64 }. */
typedef struct moelua_val {
    uint64_t bits;
    uint64_t tag;
} moelua_val;

/* Read-only VM tag constants & GC flags initialized once from vm.ValueLayout(). */
typedef struct moelua_layout {
    uint64_t tag_int;
    uint64_t tag_float;
    uint64_t tag_nil;
    uint64_t tag_false;
    uint64_t tag_true;
    uint64_t tag_lightud;
    uint64_t tag_tokenlud;
    uint64_t tag_staticnat;
    uint64_t tag_frozenstr;
    uint64_t tag_string;
    uint64_t tag_closure;
    uint64_t tag_native;
    uint64_t tag_table;
    uint64_t tag_userdata;
    uint64_t tag_thread;
    uint64_t tag_first_gc;
    uint64_t tag_last_gc;
    int32_t  optimize_enabled;
    uint8_t  mark_black;
    uint8_t  tbl_flag_isproto;
    uint8_t  gckind_shortstr;
    uint8_t  node_live;
} moelua_layout;

/* Go/C shared header at offset 0 of moelua_global_state (C-allocated, zero Go pointers). */
typedef struct moelua_global_hdr {
    uint64_t   str_cache_epoch;
    uint64_t   arena_free_epoch;
    moelua_val registry_val;
    uint8_t    other_white;
    uint8_t    has_mem_limit;
    uint8_t    disable_fast_paths;
    uint8_t    _pad[5];
} moelua_global_hdr;

/* Go/C shared stack window header embedded in struct lua_State (C-allocated, zero Go pointers). */
typedef struct moelua_stack_hdr {
    moelua_val *stack;
    int32_t     stack_cap;
    int32_t     base;
    int32_t     top;
    int32_t     tbc_count;
    int32_t     non_yield_depth; /* >0 inside C reader/writer callbacks (lua_load/lua_dump) */
} moelua_stack_hdr;

/* Distinct setjmp/longjmp unwind code for C-side coroutine yields (lua_yieldk/lua_callk/lua_pcallk). */
#define MOELUA_UNWIND_YIELD 99

extern uintptr_t moeluaCapiDispatch(
    uintptr_t   state_id,
    uintptr_t   op,
    moelua_req *req,
    void       *p0,
    void       *p1
);

void      moelua_capi_init_layout(const moelua_layout *l);
uintptr_t moelua_capi_new_global(void **out_hdr);
void      moelua_capi_free_global(uintptr_t g);
void      moelua_capi_set_arena_ptrs(uintptr_t g, const uintptr_t *pages, size_t npages, const uintptr_t *large, size_t nlarge);
void      moelua_capi_set_frozen_ptrs(uintptr_t g, const uintptr_t *pages, size_t npages, const uintptr_t *large, size_t nlarge);
void      moelua_capi_cache_udata(uintptr_t g, uint64_t bits, uintptr_t ptr, size_t size);
uintptr_t moelua_capi_new_handle(uint64_t id, uintptr_t g, void **out_hdr);
int       moelua_capi_stack_grow(uintptr_t L, int extra);
uint64_t  moelua_capi_get_extraspace(uintptr_t L);
void      moelua_capi_set_extraspace(uintptr_t L, uint64_t val);
void      moelua_capi_free_handle(uintptr_t L);
int       moelua_capi_invoke(uintptr_t L, uintptr_t fn_ptr, int *out_nres);
int       moelua_capi_invoke_k(uintptr_t L, uintptr_t k_ptr, int status, intptr_t ctx, int *out_nres);
void      moelua_capi_invoke_hook(uintptr_t L, uintptr_t hook_ptr, int event, int line, int frame_idx);
void      moelua_capi_invoke_warn(uintptr_t fn_ptr, uintptr_t ud, const char *msg, int tocont);
uintptr_t moelua_capi_calloc(size_t sz);
void      moelua_capi_free(uintptr_t p);
uintptr_t moelua_capi_strdup(const void *src, size_t len);
uintptr_t moelua_capi_arena_strdup(uintptr_t *head_inout, const void *src, size_t len);
void      moelua_capi_arena_free(uintptr_t head);
uintptr_t moelua_capi_anchor_symbols(void);

enum moelua_capi_op {
    /* State manipulation */
    MOELUA_OP_NEWSTATE = 1,
    MOELUA_OP_CLOSE,
    MOELUA_OP_NEWTHREAD,
    MOELUA_OP_CLOSETHREAD,

    /* Basic stack manipulation */
    MOELUA_OP_ABSINDEX = 10,
    MOELUA_OP_GETTOP,
    MOELUA_OP_SETTOP,
    MOELUA_OP_PUSHVALUE,
    MOELUA_OP_ROTATE,
    MOELUA_OP_COPY,
    MOELUA_OP_CHECKSTACK,
    MOELUA_OP_XMOVE,

    /* Access functions (stack -> C) */
    MOELUA_OP_ISNUMBER = 30,
    MOELUA_OP_ISSTRING,
    MOELUA_OP_ISCFUNCTION,
    MOELUA_OP_ISINTEGER,
    MOELUA_OP_ISUSERDATA,
    MOELUA_OP_TYPE,
    MOELUA_OP_TONUMBERX,
    MOELUA_OP_TOINTEGERX,
    MOELUA_OP_TOBOOLEAN,
    MOELUA_OP_TOLSTRING,
    MOELUA_OP_RAWLEN,
    MOELUA_OP_TOCFUNCTION,
    MOELUA_OP_TOUSERDATA,
    MOELUA_OP_TOTHREAD,
    MOELUA_OP_TOPOINTER,

    /* Comparison and arithmetic */
    MOELUA_OP_ARITH = 50,
    MOELUA_OP_RAWEQUAL,
    MOELUA_OP_COMPARE,

    /* Push functions (C -> stack) */
    MOELUA_OP_PUSHNIL = 60,
    MOELUA_OP_PUSHNUMBER,
    MOELUA_OP_PUSHINTEGER,
    MOELUA_OP_PUSHLSTRING,
    MOELUA_OP_PUSHCCLOSURE,
    MOELUA_OP_PUSHBOOLEAN,
    MOELUA_OP_PUSHLIGHTUSERDATA,
    MOELUA_OP_PUSHTHREAD,

    /* Get functions (Lua -> stack) */
    MOELUA_OP_GETGLOBAL = 70,
    MOELUA_OP_GETTABLE,
    MOELUA_OP_GETFIELD,
    MOELUA_OP_GETI,
    MOELUA_OP_RAWGET,
    MOELUA_OP_RAWGETI,
    MOELUA_OP_RAWGETP,
    MOELUA_OP_CREATETABLE,
    MOELUA_OP_NEWUSERDATAUV,
    MOELUA_OP_GETMETATABLE,
    MOELUA_OP_GETIUSERVALUE,

    /* Set functions (stack -> Lua) */
    MOELUA_OP_SETGLOBAL = 90,
    MOELUA_OP_SETTABLE,
    MOELUA_OP_SETFIELD,
    MOELUA_OP_SETI,
    MOELUA_OP_RAWSET,
    MOELUA_OP_RAWSETI,
    MOELUA_OP_RAWSETP,
    MOELUA_OP_SETMETATABLE,
    MOELUA_OP_SETIUSERVALUE,

    /* Load and call */
    MOELUA_OP_CALLK = 110,
    MOELUA_OP_PCALLK,
    MOELUA_OP_LOAD,
    MOELUA_OP_DUMP,

    /* Coroutines */
    MOELUA_OP_YIELDK = 120,
    MOELUA_OP_RESUME,
    MOELUA_OP_STATUS,
    MOELUA_OP_ISYIELDABLE,

    /* Warning & GC */
    MOELUA_OP_WARNING = 130,
    MOELUA_OP_GC,
    MOELUA_OP_SETWARNF,

    /* Miscellaneous */
    MOELUA_OP_ERROR = 140,
    MOELUA_OP_NEXT,
    MOELUA_OP_CONCAT,
    MOELUA_OP_LEN,
    MOELUA_OP_NUMBERTOCSTRING,
    MOELUA_OP_STRINGTONUMBER,
    MOELUA_OP_TOCLOSE,
    MOELUA_OP_CLOSESLOT,
    MOELUA_OP_CONSUME_ERR,

    /* Debug API */
    MOELUA_OP_GETSTACK = 160,
    MOELUA_OP_GETINFO,
    MOELUA_OP_GETLOCAL,
    MOELUA_OP_SETLOCAL,
    MOELUA_OP_GETUPVALUE,
    MOELUA_OP_SETUPVALUE,
    MOELUA_OP_UPVALUEID,
    MOELUA_OP_UPVALUEJOIN,
    MOELUA_OP_SETHOOK,
    MOELUA_OP_GETHOOK,

    /* Standard libraries (lualib.h) */
    MOELUA_OP_OPENLIB = 180
};

#endif /* MOELUA_CAPI_H */
