//go:build cgo && !nocext

/*
 * MoeLua Lua 5.5.1 C API Bridge (pure-source CGo).
 *
 * Compiled together with PUC-Rio Lua 5.5.1's lauxlib.c directly into host
 * binaries importing github.com/yuchanns/moelua/contrib/cext.
 *
 * All Lua 5.5.1 C extensions resolve their lua_* and luaL_* symbols against
 * this exported C API surface, which forwards operations through a single Go
 * entry point (moeluaCapiDispatch) and implements lua_error unwinding strictly
 * within C frames via _setjmp/_longjmp (setjmp/longjmp on Windows), never
 * unwinding across Go stack frames.
 */

#define LUA_CORE
#define LUA_LIB

#include "lprefix.h"

#include <math.h>
#include <setjmp.h>
#include <stdarg.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "lua.h"
#include "lauxlib.h"
#include "lualib.h"
#include "moelua_capi.h"

#if defined(_WIN32)
#  define MOELUA_SETJMP(buf)      setjmp(buf)
#  define MOELUA_LONGJMP(buf, v)  longjmp((buf), (v))
#else
#  define MOELUA_SETJMP(buf)      _setjmp(buf)
#  define MOELUA_LONGJMP(buf, v)  _longjmp((buf), (v))
#endif

#define MOELUA_STATIC_ASSERT(name, cond) typedef char moelua_sa_##name[(cond) ? 1 : -1]

#if defined(__GNUC__) || defined(__clang__)
#  define MOELUA_ALWAYS_INLINE static inline __attribute__((always_inline))
#else
#  define MOELUA_ALWAYS_INLINE static inline
#endif

/* Read-only binary mirrors of MoeLua Arena structs (verified against vm/capi_hooks.go). */
typedef struct moelua_gc_hdr {
    uint32_t next;
    uint8_t  kind;
    uint8_t  mark;
    uint8_t  cls;
    uint8_t  flags;
} moelua_gc_hdr;

typedef struct moelua_lua_string {
    moelua_gc_hdr hdr;
    uint64_t      id;
    uint32_t      hash;
    uint32_t      len;
    uint32_t      hnext;
    uint32_t      self;
} moelua_lua_string;

typedef struct moelua_table {
    moelua_gc_hdr hdr;
    uint32_t      self;
    uint32_t      shape_ref;
    uint32_t      meta_ref;
    uint32_t      hash_ref;
    uint32_t      arr_ref;
    uint32_t      slots_ref;
    uint32_t      arr_len;
    uint32_t      arr_cap;
    int32_t       arr_hint;
    uint8_t       slots_len;
    uint8_t       slots_cap;
    uint8_t       arr_kind;
    uint8_t       tm_flags;
    moelua_val    inline_slots[2];
} moelua_table;

typedef struct moelua_shape_trans {
    uint64_t key_id;
    uint32_t child_ref;
    uint32_t _pad;
} moelua_shape_trans;

typedef struct moelua_shape {
    moelua_gc_hdr      hdr;
    uint64_t           id;
    moelua_val         key_val;
    uint32_t           self;
    uint32_t           parent_ref;
    uint32_t           meta_ref;
    uint32_t           trans_ref;
    uint32_t           index_ref;
    int16_t            slot;
    int16_t            length;
    uint16_t           trans_len;
    uint16_t           trans_cap;
    uint8_t            index_mask;
    uint8_t            lookup_hits;
    uint16_t           _pad;
    moelua_shape_trans trans_small[4];
} moelua_shape;

typedef struct moelua_shape_idx {
    uint32_t key_ref;
    uint8_t  key_tag;
    int8_t   slot;
    uint16_t _pad;
} moelua_shape_idx;

typedef struct moelua_table_hash {
    uint32_t nodes_ref;
    uint32_t mask;
    uint64_t dict_gen;
    int32_t  count;
    int32_t  live;
    uint64_t _pad;
} moelua_table_hash;

typedef struct moelua_hash_node {
    moelua_val key;
    moelua_val val;
    uint8_t    state;
    uint8_t    _pad[7];
} moelua_hash_node;

MOELUA_STATIC_ASSERT(val_sz,        sizeof(moelua_val) == 16);
MOELUA_STATIC_ASSERT(gchdr_sz,      sizeof(moelua_gc_hdr) == 8);
MOELUA_STATIC_ASSERT(lstr_sz,       sizeof(moelua_lua_string) == 32);
MOELUA_STATIC_ASSERT(lstr_id,       offsetof(moelua_lua_string, id) == 8);
MOELUA_STATIC_ASSERT(lstr_len,      offsetof(moelua_lua_string, len) == 20);
MOELUA_STATIC_ASSERT(tbl_sz,        sizeof(moelua_table) == 80);
MOELUA_STATIC_ASSERT(tbl_shape,     offsetof(moelua_table, shape_ref) == 12);
MOELUA_STATIC_ASSERT(tbl_meta,      offsetof(moelua_table, meta_ref) == 16);
MOELUA_STATIC_ASSERT(tbl_hash,      offsetof(moelua_table, hash_ref) == 20);
MOELUA_STATIC_ASSERT(tbl_arr,       offsetof(moelua_table, arr_ref) == 24);
MOELUA_STATIC_ASSERT(tbl_slots,     offsetof(moelua_table, slots_ref) == 28);
MOELUA_STATIC_ASSERT(tbl_arrlen,    offsetof(moelua_table, arr_len) == 32);
MOELUA_STATIC_ASSERT(tbl_arrcap,    offsetof(moelua_table, arr_cap) == 36);
MOELUA_STATIC_ASSERT(tbl_slotslen,  offsetof(moelua_table, slots_len) == 44);
MOELUA_STATIC_ASSERT(tbl_slotscap,  offsetof(moelua_table, slots_cap) == 45);
MOELUA_STATIC_ASSERT(tbl_arrkind,   offsetof(moelua_table, arr_kind) == 46);
MOELUA_STATIC_ASSERT(tbl_tmflags,   offsetof(moelua_table, tm_flags) == 47);
MOELUA_STATIC_ASSERT(tbl_inline,    offsetof(moelua_table, inline_slots) == 48);
MOELUA_STATIC_ASSERT(shape_sz,      sizeof(moelua_shape) == 128);
MOELUA_STATIC_ASSERT(shape_keyval,  offsetof(moelua_shape, key_val) == 16);
MOELUA_STATIC_ASSERT(shape_parent,  offsetof(moelua_shape, parent_ref) == 36);
MOELUA_STATIC_ASSERT(shape_trans,   offsetof(moelua_shape, trans_ref) == 44);
MOELUA_STATIC_ASSERT(shape_index,   offsetof(moelua_shape, index_ref) == 48);
MOELUA_STATIC_ASSERT(shape_slot,    offsetof(moelua_shape, slot) == 52);
MOELUA_STATIC_ASSERT(shape_length,  offsetof(moelua_shape, length) == 54);
MOELUA_STATIC_ASSERT(shape_tlen,    offsetof(moelua_shape, trans_len) == 56);
MOELUA_STATIC_ASSERT(shape_imask,   offsetof(moelua_shape, index_mask) == 60);
MOELUA_STATIC_ASSERT(shape_tsmall,  offsetof(moelua_shape, trans_small) == 64);
MOELUA_STATIC_ASSERT(shtr_sz,       sizeof(moelua_shape_trans) == 16);
MOELUA_STATIC_ASSERT(shtr_child,    offsetof(moelua_shape_trans, child_ref) == 8);
MOELUA_STATIC_ASSERT(shidx_sz,      sizeof(moelua_shape_idx) == 8);
MOELUA_STATIC_ASSERT(thash_sz,      sizeof(moelua_table_hash) == 32);
MOELUA_STATIC_ASSERT(thash_live,    offsetof(moelua_table_hash, live) == 20);
MOELUA_STATIC_ASSERT(hnode_sz,      sizeof(moelua_hash_node) == 40);
MOELUA_STATIC_ASSERT(hnode_state,   offsetof(moelua_hash_node, state) == 32);

static moelua_layout g_layout;

typedef struct moelua_str_chunk {
    struct moelua_str_chunk *next;
    size_t                   used;
    size_t                   cap;
    char                     data[1];
} moelua_str_chunk;

typedef struct moelua_jmpbuf {
    struct moelua_jmpbuf *prev;
    jmp_buf               buf;
    uintptr_t             str_arena;
} moelua_jmpbuf;

#define MOELUA_STR_CACHE_SETS      2048u
#define MOELUA_STR_CACHE_MASK      (MOELUA_STR_CACHE_SETS - 1u)
#define MOELUA_UD_CACHE_SIZE       32u
#define MOELUA_UD_CACHE_MASK       (MOELUA_UD_CACHE_SIZE - 1u)
#define MOELUA_SHAPE_CACHE_SIZE    32u
#define MOELUA_SHAPE_CACHE_MASK    (MOELUA_SHAPE_CACHE_SIZE - 1u)
#define MOELUA_SHAPE_CACHE_MAXKEYS 16u
#define MOELUA_NEXT_CURSORS        4u
#define MOELUA_NEXT_CURSORS_MASK   (MOELUA_NEXT_CURSORS - 1u)

typedef struct moelua_str_cache_entry {
    uint64_t   epoch;
    uint32_t   hash;
    uint32_t   len;
    moelua_val val;
} moelua_str_cache_entry;

typedef struct moelua_str_cache_set {
    moelua_str_cache_entry ways[2];
} moelua_str_cache_set;

typedef struct moelua_ud_cache_entry {
    uint64_t  epoch;
    uint32_t  ref;
    uint32_t  _pad;
    uintptr_t ptr;
    size_t    size;
} moelua_ud_cache_entry;

typedef struct moelua_shape_cache_entry {
    uint64_t   epoch;
    uint32_t   shape_ref;
    uint16_t   len;
    uint16_t   _pad;
    moelua_val keys[MOELUA_SHAPE_CACHE_MAXKEYS];
} moelua_shape_cache_entry;

typedef struct moelua_next_cursor {
    uint64_t   epoch;
    uint32_t   tbl_ref;
    uint32_t   aux_ref;
    uint32_t   slot;
    uint32_t   phase;
    moelua_val key;
} moelua_next_cursor;

typedef struct moelua_global_state {
    moelua_global_hdr hdr; /* offset 0: shared directly with Go bridge */
    lua_CFunction     panicf;
    lua_Alloc         allocf;
    void             *alloc_ud;

    uintptr_t        *page_ptrs;
    size_t            page_count;
    size_t            page_cap;
    uintptr_t        *large_ptrs;
    size_t            large_count;
    size_t            large_cap;

    uintptr_t        *frozen_page_ptrs;
    size_t            frozen_page_count;
    uintptr_t        *frozen_large_ptrs;
    size_t            frozen_large_count;

    moelua_ud_cache_entry    ud_cache[MOELUA_UD_CACHE_SIZE];
    moelua_shape_cache_entry shape_cache[MOELUA_SHAPE_CACHE_SIZE];
    moelua_str_cache_set     str_cache[MOELUA_STR_CACHE_SETS];
} moelua_global_state;

struct lua_State {
    uint64_t             id;
    moelua_global_state *g;
    moelua_jmpbuf       *jmp;
    uintptr_t            base_arena;
    moelua_str_chunk    *spare_chunk;
    moelua_stack_hdr     hdr; /* shared directly with Go threadCtx */
    /* 4-slot lua_next cursor for O(1) consecutive Shape/hash traversal across nested tables. */
    moelua_next_cursor   next_cur[MOELUA_NEXT_CURSORS];
};

/*
 * lua_getextraspace(L) is defined in lua.h as:
 *   ((void *)((char *)(L) - LUA_EXTRASPACE))
 * Placing an 8-byte extraspace slot immediately before struct lua_State
 * guarantees lua_getextraspace(L) points to valid zero-initialized memory.
 */
typedef struct moelua_state_box {
    unsigned char    extraspace[LUA_EXTRASPACE];
    struct lua_State state;
} moelua_state_box;

static void moelua_capi_arena_release(lua_State *L, uintptr_t head);

/* ============================================================================
 * Exported bridge helpers called directly by Go via CGo
 * ============================================================================ */

void moelua_capi_init_layout(const moelua_layout *l) {
    if (l != NULL) {
        g_layout = *l;
    }
}

uintptr_t moelua_capi_new_global(void **out_hdr) {
    moelua_global_state *g = (moelua_global_state *)calloc(1, sizeof(moelua_global_state));
    if (g == NULL) {
        if (out_hdr != NULL) {
            *out_hdr = NULL;
        }
        return 0;
    }
    g->allocf = luaL_alloc;
    g->hdr.str_cache_epoch = 1;
    g->hdr.arena_free_epoch = 1;
    g->hdr.registry_val.bits = 0;
    g->hdr.registry_val.tag = g_layout.tag_nil;
    if (out_hdr != NULL) {
        *out_hdr = &g->hdr;
    }
    return (uintptr_t)g;
}

void moelua_capi_free_global(uintptr_t g_raw) {
    moelua_global_state *g = (moelua_global_state *)g_raw;
    if (g == NULL) {
        return;
    }
    free(g->page_ptrs);
    free(g->large_ptrs);
    free(g->frozen_page_ptrs);
    free(g->frozen_large_ptrs);
    free(g);
}

void moelua_capi_set_arena_ptrs(uintptr_t g_raw, const uintptr_t *pages, size_t npages, const uintptr_t *large, size_t nlarge) {
    moelua_global_state *g = (moelua_global_state *)g_raw;
    if (g == NULL) {
        return;
    }
    if (npages > g->page_cap) {
        size_t ncap = (g->page_cap == 0) ? 16 : g->page_cap * 2;
        while (ncap < npages) {
            ncap *= 2;
        }
        uintptr_t *p = (uintptr_t *)realloc(g->page_ptrs, ncap * sizeof(uintptr_t));
        if (p != NULL) {
            g->page_ptrs = p;
            g->page_cap = ncap;
        } else {
            g->page_count = 0;
            return;
        }
    }
    if (npages > 0 && pages != NULL) {
        memcpy(g->page_ptrs, pages, npages * sizeof(uintptr_t));
    }
    g->page_count = npages;

    if (nlarge > g->large_cap) {
        size_t ncap = (g->large_cap == 0) ? 8 : g->large_cap * 2;
        while (ncap < nlarge) {
            ncap *= 2;
        }
        uintptr_t *p = (uintptr_t *)realloc(g->large_ptrs, ncap * sizeof(uintptr_t));
        if (p != NULL) {
            g->large_ptrs = p;
            g->large_cap = ncap;
        } else {
            g->large_count = 0;
            return;
        }
    }
    if (nlarge > 0 && large != NULL) {
        memcpy(g->large_ptrs, large, nlarge * sizeof(uintptr_t));
    }
    g->large_count = nlarge;
}

void moelua_capi_set_frozen_ptrs(uintptr_t g_raw, const uintptr_t *pages, size_t npages, const uintptr_t *large, size_t nlarge) {
    moelua_global_state *g = (moelua_global_state *)g_raw;
    if (g == NULL) {
        return;
    }
    free(g->frozen_page_ptrs);
    g->frozen_page_ptrs = NULL;
    g->frozen_page_count = 0;
    if (npages > 0 && pages != NULL) {
        uintptr_t *p = (uintptr_t *)malloc(npages * sizeof(uintptr_t));
        if (p != NULL) {
            memcpy(p, pages, npages * sizeof(uintptr_t));
            g->frozen_page_ptrs = p;
            g->frozen_page_count = npages;
        }
    }
    free(g->frozen_large_ptrs);
    g->frozen_large_ptrs = NULL;
    g->frozen_large_count = 0;
    if (nlarge > 0 && large != NULL) {
        uintptr_t *p = (uintptr_t *)malloc(nlarge * sizeof(uintptr_t));
        if (p != NULL) {
            memcpy(p, large, nlarge * sizeof(uintptr_t));
            g->frozen_large_ptrs = p;
            g->frozen_large_count = nlarge;
        }
    }
}

void moelua_capi_cache_udata(uintptr_t g_raw, uint64_t bits, uintptr_t ptr, size_t size) {
    moelua_global_state *g = (moelua_global_state *)g_raw;
    if (g == NULL || ptr == 0) {
        return;
    }
    uint32_t ref = (uint32_t)bits;
    uint32_t slot = ((ref >> 13) ^ ref) & MOELUA_UD_CACHE_MASK;
    g->ud_cache[slot].epoch = g->hdr.arena_free_epoch;
    g->ud_cache[slot].ref = ref;
    g->ud_cache[slot].ptr = ptr;
    g->ud_cache[slot].size = size;
}

#define MOELUA_MAXSTACK 1000000

static int moelua_stack_grow_internal(lua_State *L, int extra) {
    if (L == NULL || extra < 0) {
        return 0;
    }
    int64_t need = (int64_t)L->hdr.top + (int64_t)extra;
    if (need <= (int64_t)L->hdr.stack_cap) {
        return 1;
    }
    if (need > MOELUA_MAXSTACK) {
        return 0;
    }
    int64_t ncap = (L->hdr.stack_cap > 0) ? (int64_t)L->hdr.stack_cap * 2 : 128;
    while (ncap < need) {
        ncap *= 2;
    }
    if (ncap > MOELUA_MAXSTACK) {
        ncap = MOELUA_MAXSTACK;
    }
    moelua_val *ns = (moelua_val *)realloc(L->hdr.stack, (size_t)ncap * sizeof(moelua_val));
    if (ns == NULL) {
        return 0;
    }
    L->hdr.stack = ns;
    L->hdr.stack_cap = (int32_t)ncap;
    return 1;
}

int moelua_capi_stack_grow(uintptr_t L_raw, int extra) {
    return moelua_stack_grow_internal((lua_State *)L_raw, extra);
}

uintptr_t moelua_capi_new_handle(uint64_t id, uintptr_t g_raw, void **out_hdr) {
    moelua_state_box *box = (moelua_state_box *)calloc(1, sizeof(moelua_state_box));
    if (box == NULL) {
        if (out_hdr != NULL) {
            *out_hdr = NULL;
        }
        return 0;
    }
    const int32_t init_cap = 128;
    moelua_val *stk = (moelua_val *)calloc((size_t)init_cap, sizeof(moelua_val));
    if (stk == NULL) {
        free(box);
        if (out_hdr != NULL) {
            *out_hdr = NULL;
        }
        return 0;
    }
    box->state.id = id;
    box->state.g = (moelua_global_state *)g_raw;
    box->state.hdr.stack = stk;
    box->state.hdr.stack_cap = init_cap;
    if (out_hdr != NULL) {
        *out_hdr = &box->state.hdr;
    }
    return (uintptr_t)&box->state;
}

uint64_t moelua_capi_get_extraspace(uintptr_t L_raw) {
    lua_State *L = (lua_State *)L_raw;
    uint64_t val = 0;
    if (L == NULL) {
        return 0;
    }
    memcpy(&val, lua_getextraspace(L), LUA_EXTRASPACE <= sizeof(val) ? LUA_EXTRASPACE : sizeof(val));
    return val;
}

void moelua_capi_set_extraspace(uintptr_t L_raw, uint64_t val) {
    lua_State *L = (lua_State *)L_raw;
    if (L == NULL) {
        return;
    }
    memcpy(lua_getextraspace(L), &val, LUA_EXTRASPACE <= sizeof(val) ? LUA_EXTRASPACE : sizeof(val));
}

void moelua_capi_free_handle(uintptr_t L_raw) {
    lua_State *L = (lua_State *)L_raw;
    if (L == NULL) {
        return;
    }
    if (L->base_arena != 0) {
        moelua_capi_arena_free(L->base_arena);
        L->base_arena = 0;
    }
    if (L->spare_chunk != NULL) {
        free(L->spare_chunk);
        L->spare_chunk = NULL;
    }
    if (L->hdr.stack != NULL) {
        free(L->hdr.stack);
        L->hdr.stack = NULL;
        L->hdr.stack_cap = 0;
    }
    moelua_state_box *box = (moelua_state_box *)((char *)L - offsetof(moelua_state_box, state));
    free(box);
}

int moelua_capi_invoke(uintptr_t L_raw, uintptr_t fn_ptr, int *out_nres) {
    lua_State *L = (lua_State *)L_raw;
    lua_CFunction fn = (lua_CFunction)fn_ptr;
    moelua_jmpbuf jb;
    jb.prev = L->jmp;
    jb.str_arena = 0;
    L->jmp = &jb;
    int status = MOELUA_SETJMP(jb.buf);
    if (status == 0) {
        int nres = fn(L);
        L->jmp = jb.prev;
        if (jb.str_arena != 0) {
            moelua_capi_arena_release(L, jb.str_arena);
        }
        if (out_nres != NULL) {
            *out_nres = nres;
        }
        return 0;
    }
    L->jmp = jb.prev;
    if (jb.str_arena != 0) {
        moelua_capi_arena_release(L, jb.str_arena);
    }
    if (out_nres != NULL) {
        *out_nres = 0;
    }
    return status;
}

int moelua_capi_invoke_k(uintptr_t L_raw, uintptr_t k_ptr, int k_status, intptr_t k_ctx, int *out_nres) {
    lua_State *L = (lua_State *)L_raw;
    lua_KFunction kf = (lua_KFunction)k_ptr;
    moelua_jmpbuf jb;
    jb.prev = L->jmp;
    jb.str_arena = 0;
    L->jmp = &jb;
    int status = MOELUA_SETJMP(jb.buf);
    if (status == 0) {
        int nres = kf(L, k_status, (lua_KContext)k_ctx);
        L->jmp = jb.prev;
        if (jb.str_arena != 0) {
            moelua_capi_arena_release(L, jb.str_arena);
        }
        if (out_nres != NULL) {
            *out_nres = nres;
        }
        return 0;
    }
    L->jmp = jb.prev;
    if (jb.str_arena != 0) {
        moelua_capi_arena_release(L, jb.str_arena);
    }
    if (out_nres != NULL) {
        *out_nres = 0;
    }
    return status;
}

void moelua_capi_invoke_hook(uintptr_t L_raw, uintptr_t hook_ptr, int event, int line, int frame_idx) {
    lua_State *L = (lua_State *)L_raw;
    lua_Hook hook = (lua_Hook)hook_ptr;
    if (hook == NULL || L == NULL) {
        return;
    }
    lua_Debug ar;
    memset(&ar, 0, sizeof(ar));
    ar.event = event;
    ar.currentline = line;
    ar.i_ci = (frame_idx >= 0) ? (struct CallInfo *)(uintptr_t)(frame_idx + 1) : NULL;

    moelua_jmpbuf jb;
    jb.prev = L->jmp;
    jb.str_arena = 0;
    L->jmp = &jb;
    int status = MOELUA_SETJMP(jb.buf);
    if (status == 0) {
        hook(L, &ar);
    }
    L->jmp = jb.prev;
    if (jb.str_arena != 0) {
        moelua_capi_arena_release(L, jb.str_arena);
    }
}

void moelua_capi_invoke_warn(uintptr_t fn_ptr, uintptr_t ud, const char *msg, int tocont) {
    lua_WarnFunction fn = (lua_WarnFunction)fn_ptr;
    if (fn == NULL) {
        return;
    }
    fn((void *)ud, msg != NULL ? msg : "", tocont);
}

uintptr_t moelua_capi_calloc(size_t sz) {
    if (sz == 0) {
        sz = 1; /* Lua guarantees non-NULL pointer even for 0-byte full userdata */
    }
    return (uintptr_t)calloc(1, sz);
}

void moelua_capi_free(uintptr_t p) {
    free((void *)p);
}

uintptr_t moelua_capi_strdup(const void *src, size_t len) {
    char *dst = (char *)malloc(len + 1);
    if (dst == NULL) {
        return 0;
    }
    if (len > 0 && src != NULL) {
        memcpy(dst, src, len);
    }
    dst[len] = '\0';
    return (uintptr_t)dst;
}

uintptr_t moelua_capi_arena_strdup(uintptr_t *head_inout, const void *src, size_t len) {
    moelua_str_chunk *c = (moelua_str_chunk *)(*head_inout);
    size_t need = len + 1;
    if (c == NULL || c->used + need > c->cap) {
        size_t cap = (c == NULL) ? 16384 : c->cap * 2;
        if (cap > (1024 * 1024)) {
            cap = 1024 * 1024;
        }
        if (cap < need) {
            cap = need;
        }
        moelua_str_chunk *nc = (moelua_str_chunk *)malloc(offsetof(moelua_str_chunk, data) + cap);
        if (nc == NULL) {
            return 0;
        }
        nc->next = c;
        nc->used = 0;
        nc->cap = cap;
        *head_inout = (uintptr_t)nc;
        c = nc;
    }
    char *dst = c->data + c->used;
    c->used += need;
    if (len > 0 && src != NULL) {
        memcpy(dst, src, len);
    }
    dst[len] = '\0';
    return (uintptr_t)dst;
}

void moelua_capi_arena_free(uintptr_t head) {
    moelua_str_chunk *c = (moelua_str_chunk *)head;
    while (c != NULL) {
        moelua_str_chunk *next = c->next;
        free(c);
        c = next;
    }
}

static void moelua_capi_arena_release(lua_State *L, uintptr_t head) {
    moelua_str_chunk *c = (moelua_str_chunk *)head;
    if (c == NULL) {
        return;
    }
    if (L != NULL && L->spare_chunk == NULL && c->cap <= 65536) {
        moelua_str_chunk *rest = c->next;
        c->next = NULL;
        c->used = 0;
        L->spare_chunk = c;
        if (rest != NULL) {
            moelua_capi_arena_free((uintptr_t)rest);
        }
        return;
    }
    moelua_capi_arena_free(head);
}

/* ============================================================================
 * Internal dispatch helpers
 * ============================================================================ */

static void moelua_throw(lua_State *L, int status) {
    if (L != NULL && L->jmp != NULL) {
        MOELUA_LONGJMP(L->jmp->buf, status ? status : 1);
    }
    if (L != NULL && L->g != NULL && L->g->panicf != NULL) {
        L->g->panicf(L);
    }
    abort();
}

static void moelua_call_go_no_jmp(lua_State *L, uintptr_t op, moelua_req *req, void *p0, void *p1) {
    uintptr_t id = (L != NULL) ? (uintptr_t)L->id : 0;
    moeluaCapiDispatch(id, op, req, p0, p1);
}

static void moelua_call_go(lua_State *L, uintptr_t op, moelua_req *req, void *p0, void *p1) {
    moelua_call_go_no_jmp(L, op, req, p0, p1);
    if (req->err != 0) {
        moelua_throw(L, req->err);
    }
}

static uint64_t moelua_double_to_u64(double d) {
    uint64_t u = 0;
    memcpy(&u, &d, sizeof(u));
    return u;
}

static double moelua_u64_to_double(uint64_t u) {
    double d = 0.0;
    memcpy(&d, &u, sizeof(d));
    return d;
}

/* ============================================================================
 * Public Lua 5.5.1 C API (lua.h)
 * ============================================================================ */

const char lua_ident[] =
    "$LuaVersion: MoeLua " LUA_VERSION " (" LUA_RELEASE ") $"
    "$LuaAuthors: " LUA_AUTHORS " $";

/* --- State manipulation --- */

LUA_API lua_State *(lua_newstate)(lua_Alloc f, void *ud, unsigned seed) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)seed;
    moelua_call_go_no_jmp(NULL, MOELUA_OP_NEWSTATE, &req, NULL, NULL);
    lua_State *L = (lua_State *)(uintptr_t)req.r0;
    if (L != NULL && L->g != NULL) {
        L->g->allocf = (f != NULL) ? f : luaL_alloc;
        L->g->alloc_ud = ud;
    }
    return L;
}

LUA_API void (lua_close)(lua_State *L) {
    if (L == NULL) {
        return;
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    moelua_call_go_no_jmp(L, MOELUA_OP_CLOSE, &req, NULL, NULL);
}

LUA_API lua_State *(lua_newthread)(lua_State *L) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    moelua_call_go(L, MOELUA_OP_NEWTHREAD, &req, NULL, NULL);
    return (lua_State *)(uintptr_t)req.r0;
}

LUA_API int (lua_closethread)(lua_State *L, lua_State *from) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (from != NULL) ? from->id : 0;
    moelua_call_go_no_jmp(L, MOELUA_OP_CLOSETHREAD, &req, NULL, NULL);
    if (req.err != 0) {
        lua_State *throw_L = (lua_State *)(uintptr_t)req.r0;
        if (throw_L == NULL) {
            throw_L = (from != NULL) ? from : L;
        }
        if (throw_L != NULL && throw_L->jmp != NULL) {
            moelua_throw(throw_L, req.err);
        }
        return req.err;
    }
    return (int)(int64_t)req.r0;
}

LUA_API lua_CFunction (lua_atpanic)(lua_State *L, lua_CFunction panicf) {
    if (L == NULL || L->g == NULL) {
        return NULL;
    }
    lua_CFunction old = L->g->panicf;
    L->g->panicf = panicf;
    return old;
}

LUA_API lua_Number (lua_version)(lua_State *L) {
    (void)L;
    return (lua_Number)LUA_VERSION_NUM;
}

/* ============================================================================
 * C-side Shared Stack & Read-Only Arena Fast-Path Helpers
 * ============================================================================ */

MOELUA_ALWAYS_INLINE int moelua_is_upvalue_idx(int idx) {
    return idx < LUA_REGISTRYINDEX;
}

MOELUA_ALWAYS_INLINE moelua_val moelua_val_nil(void) {
    moelua_val v;
    v.bits = 0;
    v.tag = g_layout.tag_nil;
    return v;
}

MOELUA_ALWAYS_INLINE moelua_val *moelua_idx_slot(lua_State *L, int idx) {
    if (idx > 0) {
        int32_t pos = L->hdr.base + idx - 1;
        if (pos < L->hdr.top) {
            return &L->hdr.stack[pos];
        }
        return NULL;
    }
    if (idx > LUA_REGISTRYINDEX) {
        if (idx == 0) {
            return NULL;
        }
        int32_t pos = L->hdr.top + idx;
        if (pos >= L->hdr.base && pos < L->hdr.top) {
            return &L->hdr.stack[pos];
        }
        return NULL;
    }
    if (idx == LUA_REGISTRYINDEX && L->g != NULL) {
        return &L->g->hdr.registry_val;
    }
    return NULL;
}

MOELUA_ALWAYS_INLINE void moelua_push_val(lua_State *L, moelua_val v) {
    if (L->hdr.top >= L->hdr.stack_cap) {
        if (!moelua_stack_grow_internal(L, 1)) {
            return;
        }
    }
    L->hdr.stack[L->hdr.top++] = v;
}

MOELUA_ALWAYS_INLINE int moelua_val_lua_type(moelua_val v) {
    uint64_t tag = v.tag;
    if (tag <= 1) {
        return LUA_TNUMBER;
    }
    if (tag == g_layout.tag_nil) {
        return LUA_TNIL;
    }
    if (tag == g_layout.tag_false || tag == g_layout.tag_true) {
        return LUA_TBOOLEAN;
    }
    if (tag == g_layout.tag_string || tag == g_layout.tag_frozenstr) {
        return LUA_TSTRING;
    }
    if (tag == g_layout.tag_table) {
        return LUA_TTABLE;
    }
    if (tag == g_layout.tag_lightud || tag == g_layout.tag_tokenlud) {
        return LUA_TLIGHTUSERDATA;
    }
    if (tag == g_layout.tag_closure || tag == g_layout.tag_native || tag == g_layout.tag_staticnat) {
        return LUA_TFUNCTION;
    }
    if (tag == g_layout.tag_userdata) {
        return LUA_TUSERDATA;
    }
    if (tag == g_layout.tag_thread) {
        return LUA_TTHREAD;
    }
    return LUA_TNONE;
}

/*
 * SAFETY: page_ptrs / large_ptrs (and frozen_*) hold base addresses of Go-allocated noscan
 * []byte Arena slabs kept strongly referenced by vm.State.arena (or process-wide frozenArena).
 * C fast paths dereference these addresses directly and lua_tolstring / lua_pushlstring return
 * direct (const char *)ls + 32 pointers that C extensions may retain across C calls while the
 * LuaString stays rooted in Lua (e.g., stack, table, or userdata uservalue). This relies on
 * Go's non-moving heap guarantee and Lua GC keeping live Arena slots/pages pinned until swept.
 */
MOELUA_ALWAYS_INLINE void *moelua_arena_ptr(const moelua_global_state *g, uint32_t ref) {
    if (g == NULL || ref == 0) {
        return NULL;
    }
    if ((ref & 0x80000000u) == 0) {
        uint32_t pid = ref >> 13;
        if (pid == 0 || pid >= g->page_count) {
            return NULL;
        }
        uintptr_t base = g->page_ptrs[pid];
        if (base == 0) {
            return NULL;
        }
        return (void *)(base + ((uintptr_t)(ref & 0x1FFFu) << 3));
    }
    uint32_t idx = ref & 0x7FFFFFFFu;
    if (idx == 0 || idx >= g->large_count) {
        return NULL;
    }
    return (void *)g->large_ptrs[idx];
}

MOELUA_ALWAYS_INLINE void *moelua_frozen_ptr(const moelua_global_state *g, uint32_t ref) {
    if (g == NULL || ref == 0) {
        return NULL;
    }
    if ((ref & 0x80000000u) == 0) {
        uint32_t pid = ref >> 13;
        if (pid == 0 || pid >= g->frozen_page_count) {
            return NULL;
        }
        uintptr_t base = g->frozen_page_ptrs[pid];
        if (base == 0) {
            return NULL;
        }
        return (void *)(base + ((uintptr_t)(ref & 0x1FFFu) << 3));
    }
    uint32_t idx = ref & 0x7FFFFFFFu;
    if (idx == 0 || idx >= g->frozen_large_count) {
        return NULL;
    }
    return (void *)g->frozen_large_ptrs[idx];
}

MOELUA_ALWAYS_INLINE const moelua_lua_string *moelua_resolve_string(const moelua_global_state *g, moelua_val v) {
    if (v.tag == g_layout.tag_string) {
        return (const moelua_lua_string *)moelua_arena_ptr(g, (uint32_t)v.bits);
    }
    if (v.tag == g_layout.tag_frozenstr) {
        return (const moelua_lua_string *)moelua_frozen_ptr(g, (uint32_t)v.bits);
    }
    return NULL;
}

MOELUA_ALWAYS_INLINE uint32_t moelua_fnv1a(const char *s, size_t len) {
    uint32_t h = 2166136261u;
    for (size_t i = 0; i < len; i++) {
        h ^= (uint8_t)s[i];
        h *= 16777619u;
    }
    return h;
}

MOELUA_ALWAYS_INLINE const char *moelua_frame_strdup(lua_State *L, const void *src, size_t len) {
    uintptr_t *arena = (L->jmp != NULL) ? &L->jmp->str_arena : &L->base_arena;
    moelua_str_chunk *c = (moelua_str_chunk *)(*arena);
    size_t need = len + 1;
    if (c == NULL && L->spare_chunk != NULL && L->spare_chunk->cap >= need) {
        c = L->spare_chunk;
        L->spare_chunk = NULL;
        c->used = 0;
        c->next = NULL;
        *arena = (uintptr_t)c;
    }
    if (c != NULL && c->used + need <= c->cap) {
        char *dst = c->data + c->used;
        c->used += need;
        if (len > 0 && src != NULL) {
            memcpy(dst, src, len);
        }
        dst[len] = '\0';
        return dst;
    }
    return (const char *)moelua_capi_arena_strdup(arena, src, len);
}

static inline uint32_t moelua_shape_idx_hash(moelua_val v, uint32_t mask) {
    uint64_t x = v.bits ^ (v.tag * 0x9e3779b97f4a7c15ULL);
    x ^= x >> 33;
    x *= 0xff51afd7ed558ccdULL;
    return (uint32_t)(x ^ (x >> 33)) & mask;
}

/* Populate or fetch the cached ordered key array for an immutable Shape (length <= 16). */
MOELUA_ALWAYS_INLINE const moelua_shape_cache_entry *moelua_shape_keys_cached(
    moelua_global_state *g, uint32_t shape_ref, const moelua_shape *sh
) {
    if (sh == NULL || sh->length <= 0 || (uint32_t)sh->length > MOELUA_SHAPE_CACHE_MAXKEYS) {
        return NULL;
    }
    uint32_t cidx = ((shape_ref >> 13) ^ shape_ref) & MOELUA_SHAPE_CACHE_MASK;
    moelua_shape_cache_entry *e = &g->shape_cache[cidx];
    uint64_t ep = g->hdr.arena_free_epoch;
    if (e->epoch == ep && e->shape_ref == shape_ref) {
        return e;
    }
    uint16_t n = (uint16_t)sh->length;
    const moelua_shape *cur = sh;
    uint16_t filled = 0;
    while (cur != NULL && cur->key_val.tag != g_layout.tag_nil) {
        int16_t sl = cur->slot;
        if (sl >= 0 && (uint16_t)sl < n) {
            e->keys[sl] = cur->key_val;
            filled++;
        }
        if (cur->parent_ref == 0) {
            break;
        }
        cur = (const moelua_shape *)moelua_arena_ptr(g, cur->parent_ref);
    }
    if (filled != n) {
        return NULL;
    }
    e->len = n;
    e->shape_ref = shape_ref;
    e->epoch = ep;
    return e;
}

MOELUA_ALWAYS_INLINE int32_t moelua_shape_lookup(moelua_global_state *g, uint32_t shape_ref, const moelua_shape *sh, moelua_val kv) {
    if (sh == NULL || sh->length <= 0) {
        return -1;
    }
    const moelua_shape_cache_entry *sc = moelua_shape_keys_cached(g, shape_ref, sh);
    if (sc != NULL) {
        uint16_t n = sc->len;
        for (uint16_t i = 0; i < n; i++) {
            if (sc->keys[i].bits == kv.bits && sc->keys[i].tag == kv.tag) {
                return (int32_t)i;
            }
        }
        return -1;
    }
    if (sh->index_ref != 0) {
        const moelua_shape_idx *entries = (const moelua_shape_idx *)moelua_arena_ptr(g, sh->index_ref);
        if (entries != NULL) {
            uint32_t mask = (uint32_t)sh->index_mask;
            uint32_t idx = moelua_shape_idx_hash(kv, mask);
            uint32_t kref = (uint32_t)kv.bits;
            uint8_t ktag = (uint8_t)kv.tag;
            for (uint32_t step = 0; step <= mask; step++) {
                const moelua_shape_idx *e = &entries[idx];
                if (e->slot < 0) {
                    return -1;
                }
                if (e->key_ref == kref && e->key_tag == ktag) {
                    return (int32_t)e->slot;
                }
                idx = (idx + 1) & mask;
            }
            return -1;
        }
    }
    const moelua_shape *cur = sh;
    while (cur != NULL && cur->key_val.tag != g_layout.tag_nil) {
        if (cur->key_val.bits == kv.bits && cur->key_val.tag == kv.tag) {
            return (int32_t)cur->slot;
        }
        if (cur->parent_ref == 0) {
            break;
        }
        cur = (const moelua_shape *)moelua_arena_ptr(g, cur->parent_ref);
    }
    return -1;
}

static inline moelua_val moelua_shape_key_at(const moelua_global_state *g, const moelua_shape *sh, int32_t slot) {
    if (sh == NULL || slot < 0 || slot >= (int32_t)sh->length) {
        return moelua_val_nil();
    }
    const moelua_shape *cur = sh;
    while (cur != NULL && cur->key_val.tag != g_layout.tag_nil) {
        if ((int32_t)cur->slot == slot) {
            return cur->key_val;
        }
        if ((int32_t)cur->slot < slot || cur->parent_ref == 0) {
            return moelua_val_nil();
        }
        cur = (const moelua_shape *)moelua_arena_ptr(g, cur->parent_ref);
    }
    return moelua_val_nil();
}

MOELUA_ALWAYS_INLINE int moelua_table_arr_at(const moelua_global_state *g, const moelua_table *t, uint32_t idx, moelua_val *out) {
    void *arr = moelua_arena_ptr(g, t->arr_ref);
    if (arr == NULL) {
        return 0;
    }
    if (g_layout.optimize_enabled) {
        switch (t->arr_kind) {
        case 1: /* arrInt */
            out->bits = (uint64_t)((const int64_t *)arr)[idx];
            out->tag = g_layout.tag_int;
            return 1;
        case 2: /* arrFloat */
            out->bits = ((const uint64_t *)arr)[idx];
            out->tag = g_layout.tag_float;
            return 1;
        case 3: /* arrBool */
            out->bits = 0;
            out->tag = ((const uint8_t *)arr)[idx] ? g_layout.tag_true : g_layout.tag_false;
            return 1;
        case 4: /* arrGeneric */
            *out = ((const moelua_val *)arr)[idx];
            return 1;
        default:
            return 0;
        }
    }
    *out = ((const moelua_val *)arr)[idx];
    return 1;
}

static inline void moelua_reverse_vals(moelua_val *s, int32_t lo, int32_t hi) {
    while (lo < hi) {
        moelua_val tmp = s[lo];
        s[lo] = s[hi];
        s[hi] = tmp;
        lo++;
        hi--;
    }
}

/* --- Basic stack manipulation --- */

LUA_API int (lua_absindex)(lua_State *L, int idx) {
    if (idx > 0 || idx <= LUA_REGISTRYINDEX) {
        return idx;
    }
    return (int)(L->hdr.top - L->hdr.base) + idx + 1;
}

LUA_API int (lua_gettop)(lua_State *L) {
    return (int)(L->hdr.top - L->hdr.base);
}

LUA_API void (lua_settop)(lua_State *L, int idx) {
    int32_t cur_top = L->hdr.top - L->hdr.base;
    int32_t new_top;
    if (idx >= 0) {
        new_top = idx;
    } else {
        new_top = cur_top + idx + 1;
        if (new_top < 0) {
            new_top = 0;
        }
    }
    if (new_top < cur_top && L->hdr.tbc_count > 0) {
        moelua_req req;
        memset(&req, 0, sizeof(req));
        req.a0 = (uint64_t)(int64_t)idx;
        moelua_call_go(L, MOELUA_OP_SETTOP, &req, NULL, NULL);
        return;
    }
    if (new_top > cur_top) {
        if (!moelua_stack_grow_internal(L, new_top - cur_top)) {
            moelua_req req;
            memset(&req, 0, sizeof(req));
            req.a0 = (uint64_t)(int64_t)idx;
            moelua_call_go(L, MOELUA_OP_SETTOP, &req, NULL, NULL);
            return;
        }
        moelua_val nv = moelua_val_nil();
        for (int32_t i = L->hdr.top; i < L->hdr.base + new_top; i++) {
            L->hdr.stack[i] = nv;
        }
    }
    L->hdr.top = L->hdr.base + new_top;
}

LUA_API void (lua_pushvalue)(lua_State *L, int idx) {
    if (moelua_is_upvalue_idx(idx)) {
        moelua_req req;
        memset(&req, 0, sizeof(req));
        req.a0 = (uint64_t)(int64_t)idx;
        moelua_call_go_no_jmp(L, MOELUA_OP_PUSHVALUE, &req, NULL, NULL);
        return;
    }
    moelua_val *slot = moelua_idx_slot(L, idx);
    moelua_val v = (slot != NULL) ? *slot : moelua_val_nil();
    moelua_push_val(L, v);
}

LUA_API void (lua_rotate)(lua_State *L, int idx, int n) {
    int32_t top = L->hdr.top - L->hdr.base;
    int32_t pos;
    if (idx > 0) {
        pos = idx - 1;
    } else if (idx < 0 && idx > LUA_REGISTRYINDEX) {
        pos = top + idx;
    } else {
        return;
    }
    if (pos < 0 || pos >= top) {
        return;
    }
    int32_t m = top - pos;
    if (m <= 1) {
        return;
    }
    int32_t k = n % m;
    if (k < 0) {
        k += m;
    }
    if (k == 0) {
        return;
    }
    int32_t abs_pos = L->hdr.base + pos;
    int32_t abs_top = L->hdr.top;
    moelua_reverse_vals(L->hdr.stack, abs_pos, abs_top - k - 1);
    moelua_reverse_vals(L->hdr.stack, abs_top - k, abs_top - 1);
    moelua_reverse_vals(L->hdr.stack, abs_pos, abs_top - 1);
}

LUA_API void (lua_copy)(lua_State *L, int fromidx, int toidx) {
    if (moelua_is_upvalue_idx(fromidx) || moelua_is_upvalue_idx(toidx) || toidx == LUA_REGISTRYINDEX) {
        moelua_req req;
        memset(&req, 0, sizeof(req));
        req.a0 = (uint64_t)(int64_t)fromidx;
        req.a1 = (uint64_t)(int64_t)toidx;
        moelua_call_go_no_jmp(L, MOELUA_OP_COPY, &req, NULL, NULL);
        return;
    }
    moelua_val *src = moelua_idx_slot(L, fromidx);
    moelua_val *dst = moelua_idx_slot(L, toidx);
    if (dst != NULL) {
        *dst = (src != NULL) ? *src : moelua_val_nil();
    }
}

LUA_API int (lua_checkstack)(lua_State *L, int n) {
    if (n < 0) {
        return 0;
    }
    if (L->hdr.top + n <= L->hdr.stack_cap) {
        return 1;
    }
    return moelua_stack_grow_internal(L, n);
}

LUA_API void (lua_xmove)(lua_State *from, lua_State *to, int n) {
    if (from == to || n <= 0) {
        return;
    }
    if (from->hdr.tbc_count == 0 && from->g == to->g) {
        int32_t avail = from->hdr.top - from->hdr.base;
        int32_t cnt = (n < avail) ? n : avail;
        if (cnt > 0 && moelua_stack_grow_internal(to, cnt)) {
            int32_t start = from->hdr.top - cnt;
            memcpy(&to->hdr.stack[to->hdr.top], &from->hdr.stack[start], (size_t)cnt * sizeof(moelua_val));
            from->hdr.top = start;
            to->hdr.top += cnt;
        }
        return;
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = to->id;
    req.a1 = (uint64_t)(int64_t)n;
    moelua_call_go_no_jmp(from, MOELUA_OP_XMOVE, &req, NULL, NULL);
}

/* --- Access functions (stack -> C) --- */

LUA_API int (lua_isnumber)(lua_State *L, int idx) {
    if (!moelua_is_upvalue_idx(idx)) {
        moelua_val *slot = moelua_idx_slot(L, idx);
        if (slot == NULL) {
            return 0;
        }
        if (slot->tag <= 1) {
            return 1;
        }
        if (slot->tag != g_layout.tag_string && slot->tag != g_layout.tag_frozenstr) {
            return 0;
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go_no_jmp(L, MOELUA_OP_ISNUMBER, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_isstring)(lua_State *L, int idx) {
    if (!moelua_is_upvalue_idx(idx)) {
        moelua_val *slot = moelua_idx_slot(L, idx);
        if (slot == NULL) {
            return 0;
        }
        uint64_t t = slot->tag;
        return (t == g_layout.tag_string || t == g_layout.tag_frozenstr || t <= 1) ? 1 : 0;
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go_no_jmp(L, MOELUA_OP_ISSTRING, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_iscfunction)(lua_State *L, int idx) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go_no_jmp(L, MOELUA_OP_ISCFUNCTION, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_isinteger)(lua_State *L, int idx) {
    if (!moelua_is_upvalue_idx(idx)) {
        moelua_val *slot = moelua_idx_slot(L, idx);
        return (slot != NULL && slot->tag == g_layout.tag_int) ? 1 : 0;
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go_no_jmp(L, MOELUA_OP_ISINTEGER, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_isuserdata)(lua_State *L, int idx) {
    if (!moelua_is_upvalue_idx(idx)) {
        moelua_val *slot = moelua_idx_slot(L, idx);
        if (slot == NULL) {
            return 0;
        }
        uint64_t t = slot->tag;
        return (t == g_layout.tag_userdata || t == g_layout.tag_lightud || t == g_layout.tag_tokenlud) ? 1 : 0;
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go_no_jmp(L, MOELUA_OP_ISUSERDATA, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_type)(lua_State *L, int idx) {
    if (!moelua_is_upvalue_idx(idx)) {
        moelua_val *slot = moelua_idx_slot(L, idx);
        if (slot == NULL) {
            return LUA_TNONE;
        }
        return moelua_val_lua_type(*slot);
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go_no_jmp(L, MOELUA_OP_TYPE, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API const char *(lua_typename)(lua_State *L, int tp) {
    static const char *const names[] = {
        "no value",
        "nil",
        "boolean",
        "userdata",
        "number",
        "string",
        "table",
        "function",
        "userdata",
        "thread"
    };
    (void)L;
    if (tp < LUA_TNONE || tp >= LUA_NUMTYPES) {
        return "no value";
    }
    return names[tp + 1];
}

LUA_API lua_Number (lua_tonumberx)(lua_State *L, int idx, int *isnum) {
    if (!moelua_is_upvalue_idx(idx)) {
        moelua_val *slot = moelua_idx_slot(L, idx);
        if (slot == NULL) {
            if (isnum != NULL) *isnum = 0;
            return 0.0;
        }
        if (slot->tag == g_layout.tag_float) {
            if (isnum != NULL) *isnum = 1;
            return (lua_Number)moelua_u64_to_double(slot->bits);
        }
        if (slot->tag == g_layout.tag_int) {
            if (isnum != NULL) *isnum = 1;
            return (lua_Number)(int64_t)slot->bits;
        }
        if (slot->tag != g_layout.tag_string && slot->tag != g_layout.tag_frozenstr) {
            if (isnum != NULL) *isnum = 0;
            return 0.0;
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go_no_jmp(L, MOELUA_OP_TONUMBERX, &req, NULL, NULL);
    if (isnum != NULL) {
        *isnum = (int)req.r1;
    }
    return (lua_Number)moelua_u64_to_double(req.r0);
}

LUA_API lua_Integer (lua_tointegerx)(lua_State *L, int idx, int *isnum) {
    if (!moelua_is_upvalue_idx(idx)) {
        moelua_val *slot = moelua_idx_slot(L, idx);
        if (slot == NULL) {
            if (isnum != NULL) *isnum = 0;
            return 0;
        }
        if (slot->tag == g_layout.tag_int) {
            if (isnum != NULL) *isnum = 1;
            return (lua_Integer)(int64_t)slot->bits;
        }
        if (slot->tag == g_layout.tag_float) {
            double d = moelua_u64_to_double(slot->bits);
            if (d >= -9223372036854775808.0 && d < 9223372036854775808.0 && floor(d) == d) {
                if (isnum != NULL) *isnum = 1;
                return (lua_Integer)(int64_t)d;
            }
            if (isnum != NULL) *isnum = 0;
            return 0;
        }
        if (slot->tag != g_layout.tag_string && slot->tag != g_layout.tag_frozenstr) {
            if (isnum != NULL) *isnum = 0;
            return 0;
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go_no_jmp(L, MOELUA_OP_TOINTEGERX, &req, NULL, NULL);
    if (isnum != NULL) {
        *isnum = (int)req.r1;
    }
    return (lua_Integer)(int64_t)req.r0;
}

LUA_API int (lua_toboolean)(lua_State *L, int idx) {
    if (!moelua_is_upvalue_idx(idx)) {
        moelua_val *slot = moelua_idx_slot(L, idx);
        if (slot == NULL || slot->tag == g_layout.tag_nil || slot->tag == g_layout.tag_false) {
            return 0;
        }
        return 1;
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go_no_jmp(L, MOELUA_OP_TOBOOLEAN, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API const char *(lua_tolstring)(lua_State *L, int idx, size_t *len) {
    if (!moelua_is_upvalue_idx(idx) && L->g != NULL && !L->g->hdr.disable_fast_paths) {
        moelua_val *slot = moelua_idx_slot(L, idx);
        if (slot == NULL) {
            if (len != NULL) *len = 0;
            return NULL;
        }
        if (slot->tag == g_layout.tag_string || slot->tag == g_layout.tag_frozenstr) {
            const moelua_lua_string *ls = moelua_resolve_string(L->g, *slot);
            if (ls != NULL) {
                if (len != NULL) *len = (size_t)ls->len;
                return (const char *)ls + 32;
            }
        } else if (slot->tag > 1) {
            if (len != NULL) *len = 0;
            return NULL;
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go(L, MOELUA_OP_TOLSTRING, &req, NULL, NULL);
    if (len != NULL) {
        *len = (size_t)req.r1;
    }
    return (const char *)(uintptr_t)req.r0;
}

LUA_API lua_Unsigned (lua_rawlen)(lua_State *L, int idx) {
    if (!moelua_is_upvalue_idx(idx) && L->g != NULL && !L->g->hdr.disable_fast_paths) {
        moelua_val *slot = moelua_idx_slot(L, idx);
        if (slot == NULL) {
            return 0;
        }
        if (slot->tag == g_layout.tag_string || slot->tag == g_layout.tag_frozenstr) {
            const moelua_lua_string *ls = moelua_resolve_string(L->g, *slot);
            if (ls != NULL) {
                return (lua_Unsigned)ls->len;
            }
        } else if (slot->tag == g_layout.tag_table) {
            const moelua_table *t = (const moelua_table *)moelua_arena_ptr(L->g, (uint32_t)slot->bits);
            if (t != NULL && t->hash_ref == 0) {
                if (g_layout.optimize_enabled && t->arr_kind >= 1 && t->arr_kind <= 3) {
                    return (lua_Unsigned)t->arr_len;
                }
                if (t->arr_len == 0) {
                    return 0;
                }
                const moelua_val *arr = (const moelua_val *)moelua_arena_ptr(L->g, t->arr_ref);
                if (arr != NULL) {
                    uint32_t n = t->arr_len;
                    if (arr[n - 1].tag != g_layout.tag_nil) {
                        return (lua_Unsigned)n;
                    }
                    uint32_t lo = 0, hi = n;
                    while (hi - lo > 1) {
                        uint32_t mid = (lo + hi) >> 1;
                        if (arr[mid - 1].tag == g_layout.tag_nil) {
                            hi = mid;
                        } else {
                            lo = mid;
                        }
                    }
                    return (lua_Unsigned)lo;
                }
            }
        } else if (slot->tag == g_layout.tag_userdata) {
            uint32_t ref = (uint32_t)slot->bits;
            uint32_t uslot = ((ref >> 13) ^ ref) & MOELUA_UD_CACHE_MASK;
            const moelua_ud_cache_entry *e = &L->g->ud_cache[uslot];
            if (e->epoch == L->g->hdr.arena_free_epoch && e->ref == ref) {
                return (lua_Unsigned)e->size;
            }
        } else {
            return 0;
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go_no_jmp(L, MOELUA_OP_RAWLEN, &req, NULL, NULL);
    return (lua_Unsigned)req.r0;
}

LUA_API lua_CFunction (lua_tocfunction)(lua_State *L, int idx) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go_no_jmp(L, MOELUA_OP_TOCFUNCTION, &req, NULL, NULL);
    return (lua_CFunction)(uintptr_t)req.r0;
}

LUA_API void *(lua_touserdata)(lua_State *L, int idx) {
    if (!moelua_is_upvalue_idx(idx) && L->g != NULL && !L->g->hdr.disable_fast_paths) {
        moelua_val *slot = moelua_idx_slot(L, idx);
        if (slot == NULL) {
            return NULL;
        }
        if (slot->tag == g_layout.tag_lightud || slot->tag == g_layout.tag_tokenlud) {
            return (void *)(uintptr_t)slot->bits;
        }
        if (slot->tag == g_layout.tag_userdata && L->g != NULL) {
            uint32_t ref = (uint32_t)slot->bits;
            uint32_t uslot = ((ref >> 13) ^ ref) & MOELUA_UD_CACHE_MASK;
            const moelua_ud_cache_entry *e = &L->g->ud_cache[uslot];
            if (e->epoch == L->g->hdr.arena_free_epoch && e->ref == ref) {
                return (void *)e->ptr;
            }
        } else {
            return NULL;
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go_no_jmp(L, MOELUA_OP_TOUSERDATA, &req, NULL, NULL);
    return (void *)(uintptr_t)req.r0;
}

LUA_API lua_State *(lua_tothread)(lua_State *L, int idx) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go_no_jmp(L, MOELUA_OP_TOTHREAD, &req, NULL, NULL);
    return (lua_State *)(uintptr_t)req.r0;
}

LUA_API const void *(lua_topointer)(lua_State *L, int idx) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go_no_jmp(L, MOELUA_OP_TOPOINTER, &req, NULL, NULL);
    return (const void *)(uintptr_t)req.r0;
}

/* --- Comparison and arithmetic --- */

LUA_API void (lua_arith)(lua_State *L, int op) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)op;
    moelua_call_go(L, MOELUA_OP_ARITH, &req, NULL, NULL);
}

LUA_API int (lua_rawequal)(lua_State *L, int idx1, int idx2) {
    if (!moelua_is_upvalue_idx(idx1) && !moelua_is_upvalue_idx(idx2) && L->g != NULL && !L->g->hdr.disable_fast_paths) {
        moelua_val *s1 = moelua_idx_slot(L, idx1);
        moelua_val *s2 = moelua_idx_slot(L, idx2);
        if (s1 == NULL || s2 == NULL) {
            return 0;
        }
        if (s1->tag == s2->tag) {
            if (s1->tag == g_layout.tag_float) {
                return moelua_u64_to_double(s1->bits) == moelua_u64_to_double(s2->bits) ? 1 : 0;
            }
            if (s1->bits == s2->bits) {
                return 1;
            }
            if (s1->tag == g_layout.tag_string || s1->tag == g_layout.tag_frozenstr) {
                const moelua_lua_string *l1 = moelua_resolve_string(L->g, *s1);
                const moelua_lua_string *l2 = moelua_resolve_string(L->g, *s2);
                if (l1 != NULL && l2 != NULL) {
                    if (l1->len != l2->len) return 0;
                    return (l1->len == 0 || memcmp((const char *)l1 + 32, (const char *)l2 + 32, l1->len) == 0) ? 1 : 0;
                }
            } else {
                return 0;
            }
        } else {
            int n1 = (s1->tag <= 1), n2 = (s2->tag <= 1);
            int st1 = (s1->tag == g_layout.tag_string || s1->tag == g_layout.tag_frozenstr);
            int st2 = (s2->tag == g_layout.tag_string || s2->tag == g_layout.tag_frozenstr);
            if (st1 && st2) {
                const moelua_lua_string *l1 = moelua_resolve_string(L->g, *s1);
                const moelua_lua_string *l2 = moelua_resolve_string(L->g, *s2);
                if (l1 != NULL && l2 != NULL) {
                    if (l1->len != l2->len) return 0;
                    return (l1->len == 0 || memcmp((const char *)l1 + 32, (const char *)l2 + 32, l1->len) == 0) ? 1 : 0;
                }
            } else if (!(n1 && n2)) {
                return 0;
            }
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx1;
    req.a1 = (uint64_t)(int64_t)idx2;
    moelua_call_go_no_jmp(L, MOELUA_OP_RAWEQUAL, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_compare)(lua_State *L, int idx1, int idx2, int op) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx1;
    req.a1 = (uint64_t)(int64_t)idx2;
    req.a2 = (uint64_t)(int64_t)op;
    moelua_call_go(L, MOELUA_OP_COMPARE, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

/* --- Push functions (C -> stack) --- */

LUA_API void (lua_pushnil)(lua_State *L) {
    moelua_push_val(L, moelua_val_nil());
}

LUA_API void (lua_pushnumber)(lua_State *L, lua_Number n) {
    moelua_val v;
    v.bits = moelua_double_to_u64((double)n);
    v.tag = g_layout.tag_float;
    moelua_push_val(L, v);
}

LUA_API void (lua_pushinteger)(lua_State *L, lua_Integer n) {
    moelua_val v;
    v.bits = (uint64_t)(int64_t)n;
    v.tag = g_layout.tag_int;
    moelua_push_val(L, v);
}

MOELUA_ALWAYS_INLINE int moelua_str_cache_lookup(const moelua_global_state *g, const char *s, size_t len, uint32_t h, moelua_val *out_val, const char **out_ptr) {
    uint64_t ep = g->hdr.str_cache_epoch;
    const moelua_str_cache_set *set = &g->str_cache[h & MOELUA_STR_CACHE_MASK];
    for (int w = 0; w < 2; w++) {
        const moelua_str_cache_entry *e = &set->ways[w];
        if (e->epoch == ep && e->hash == h && e->len == (uint32_t)len) {
            const moelua_lua_string *ls = moelua_resolve_string(g, e->val);
            if (ls != NULL && ls->len == (uint32_t)len &&
                (e->val.tag == g_layout.tag_frozenstr || (ls->hdr.mark & g->hdr.other_white) == 0) &&
                (len == 0 || memcmp((const char *)ls + 32, s, len) == 0)) {
                *out_val = e->val;
                if (out_ptr != NULL) {
                    *out_ptr = (const char *)ls + 32;
                }
                return 1;
            }
        }
    }
    return 0;
}

MOELUA_ALWAYS_INLINE void moelua_str_cache_put(moelua_global_state *g, size_t len, uint32_t h, moelua_val pushed) {
    if (pushed.tag != g_layout.tag_frozenstr && pushed.tag != g_layout.tag_string) {
        return;
    }
    const moelua_lua_string *ls = moelua_resolve_string(g, pushed);
    if (ls == NULL || ls->len != (uint32_t)len) {
        return;
    }
    if (pushed.tag != g_layout.tag_frozenstr &&
        (ls->hdr.kind != g_layout.gckind_shortstr || (ls->hdr.mark & g->hdr.other_white) != 0)) {
        return;
    }
    moelua_str_cache_set *set = &g->str_cache[h & MOELUA_STR_CACHE_MASK];
    uint64_t ep = g->hdr.str_cache_epoch;
    if (set->ways[0].epoch == ep && !(set->ways[0].val.bits == pushed.bits && set->ways[0].val.tag == pushed.tag)) {
        set->ways[1] = set->ways[0];
    }
    set->ways[0].epoch = ep;
    set->ways[0].hash = h;
    set->ways[0].len = (uint32_t)len;
    set->ways[0].val = pushed;
}

LUA_API const char *(lua_pushlstring)(lua_State *L, const char *s, size_t len) {
    if (len == 0) {
        s = "";
    }
    uint32_t h = 0;
    int can_cache = (len <= 40u && (len == 0 || s != NULL) && L->g != NULL && !L->g->hdr.has_mem_limit && !L->g->hdr.disable_fast_paths);
    if (can_cache) {
        h = moelua_fnv1a(s, len);
        moelua_val cached;
        const char *cptr = NULL;
        if (moelua_str_cache_lookup(L->g, s, len, h, &cached, &cptr)) {
            moelua_push_val(L, cached);
            return cptr;
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)len;
    moelua_call_go(L, MOELUA_OP_PUSHLSTRING, &req, (void *)s, NULL);
    if (can_cache && L->hdr.top > L->hdr.base) {
        moelua_str_cache_put(L->g, len, h, L->hdr.stack[L->hdr.top - 1]);
    }
    return (const char *)(uintptr_t)req.r0;
}

LUA_API const char *(lua_pushexternalstring)(lua_State *L, const char *s, size_t len, lua_Alloc falloc, void *ud) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)len;
    moelua_call_go_no_jmp(L, MOELUA_OP_PUSHLSTRING, &req, (void *)s, NULL);
    const char *ret = NULL;
    if (req.err == 0) {
        ret = (const char *)(uintptr_t)req.r0;
    }
    if (falloc != NULL) {
        falloc(ud, (void *)s, len + 1, 0);
    }
    if (req.err != 0) {
        moelua_throw(L, req.err);
    }
    return ret;
}

LUA_API const char *(lua_pushstring)(lua_State *L, const char *s) {
    if (s == NULL) {
        lua_pushnil(L);
        return NULL;
    }
    return lua_pushlstring(L, s, strlen(s));
}

static int moelua_utf8esc(char *buff, unsigned long x) {
    int n = 1;
    if (x < 0x80) {
        buff[7] = (char)x;
    } else {
        int mfb = 0x3f;
        do {
            buff[8 - (n++)] = (char)(0x80 | (x & 0x3f));
            x >>= 6;
            mfb >>= 1;
        } while (x > (unsigned long)mfb);
        buff[8 - n] = (char)((~mfb << 1) | x);
    }
    return n;
}

LUA_API const char *(lua_pushvfstring)(lua_State *L, const char *fmt, va_list argp) {
    int n = 0;
    const char *e;
    while ((e = strchr(fmt, '%')) != NULL) {
        if (e > fmt) {
            lua_pushlstring(L, fmt, (size_t)(e - fmt));
            n++;
        }
        char spec = *(e + 1);
        if (spec == '\0') {
            lua_pushlstring(L, "%", 1);
            n++;
            fmt = e + 1;
            break;
        }
        switch (spec) {
            case 's': {
                const char *s = va_arg(argp, const char *);
                if (s == NULL) {
                    s = "(null)";
                }
                lua_pushstring(L, s);
                n++;
                break;
            }
            case 'c': {
                char c = (char)va_arg(argp, int);
                lua_pushlstring(L, &c, 1);
                n++;
                break;
            }
            case 'd': {
                char bf[LUA_N2SBUFFSZ];
                int len = snprintf(bf, sizeof(bf), "%d", va_arg(argp, int));
                lua_pushlstring(L, bf, (size_t)(len > 0 ? len : 0));
                n++;
                break;
            }
            case 'I': {
                char bf[LUA_N2SBUFFSZ];
                int len = snprintf(bf, sizeof(bf), "%lld", (long long)va_arg(argp, lua_Integer));
                lua_pushlstring(L, bf, (size_t)(len > 0 ? len : 0));
                n++;
                break;
            }
            case 'f': {
                char bf[LUA_N2SBUFFSZ];
                lua_Number num = va_arg(argp, lua_Number);
                lua_pushnumber(L, num);
                unsigned sz = lua_numbertocstring(L, -1, bf);
                lua_pop(L, 1);
                if (sz > 1) {
                    lua_pushlstring(L, bf, (size_t)(sz - 1));
                } else {
                    lua_pushlstring(L, "0.0", 3);
                }
                n++;
                break;
            }
            case 'p': {
                char bf[LUA_N2SBUFFSZ];
                void *p = va_arg(argp, void *);
                int len = snprintf(bf, sizeof(bf), "0x%llx", (unsigned long long)(uintptr_t)p);
                lua_pushlstring(L, bf, (size_t)(len > 0 ? len : 0));
                n++;
                break;
            }
            case 'U': {
                char bf[8];
                unsigned long u = va_arg(argp, unsigned long);
                int len = moelua_utf8esc(bf, u);
                lua_pushlstring(L, bf + 8 - len, (size_t)len);
                n++;
                break;
            }
            case '%': {
                lua_pushlstring(L, "%", 1);
                n++;
                break;
            }
            default: {
                lua_pushlstring(L, e, 2);
                n++;
                break;
            }
        }
        fmt = e + 2;
        if (n >= 16) {
            lua_concat(L, n);
            n = 1;
        }
    }
    if (*fmt != '\0' || n == 0) {
        lua_pushstring(L, fmt);
        n++;
    }
    if (n > 1) {
        lua_concat(L, n);
    }
    return lua_tostring(L, -1);
}

LUA_API const char *(lua_pushfstring)(lua_State *L, const char *fmt, ...) {
    va_list argp;
    va_start(argp, fmt);
    const char *res = lua_pushvfstring(L, fmt, argp);
    va_end(argp);
    return res;
}

LUA_API void (lua_pushcclosure)(lua_State *L, lua_CFunction fn, int n) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(uintptr_t)fn;
    req.a1 = (uint64_t)(int64_t)n;
    moelua_call_go(L, MOELUA_OP_PUSHCCLOSURE, &req, NULL, NULL);
}

LUA_API void (lua_pushboolean)(lua_State *L, int b) {
    moelua_val v;
    v.bits = 0;
    v.tag = (b != 0) ? g_layout.tag_true : g_layout.tag_false;
    moelua_push_val(L, v);
}

LUA_API void (lua_pushlightuserdata)(lua_State *L, void *p) {
    moelua_val v;
    v.bits = (uint64_t)(uintptr_t)p;
    v.tag = g_layout.tag_lightud;
    moelua_push_val(L, v);
}

LUA_API int (lua_pushthread)(lua_State *L) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    moelua_call_go_no_jmp(L, MOELUA_OP_PUSHTHREAD, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

/* --- Get functions (Lua -> stack) --- */

LUA_API int (lua_getglobal)(lua_State *L, const char *name) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (name != NULL) ? (uint64_t)strlen(name) : 0;
    moelua_call_go(L, MOELUA_OP_GETGLOBAL, &req, (void *)name, NULL);
    return (int)(int64_t)req.r0;
}

MOELUA_ALWAYS_INLINE int moelua_rawget_val_fast(moelua_global_state *g, const moelua_table *t, moelua_val key, moelua_val *out_val) {
    if (key.tag == g_layout.tag_int) {
        int64_t n = (int64_t)key.bits;
        if (n >= 1 && (uint64_t)(n - 1) < (uint64_t)t->arr_len) {
            return moelua_table_arr_at(g, t, (uint32_t)(n - 1), out_val);
        }
        if (t->hash_ref == 0) {
            *out_val = moelua_val_nil();
            return 1;
        }
        return 0;
    }
    if (g_layout.optimize_enabled && t->shape_ref != 0 && t->hash_ref == 0 &&
        (key.tag == g_layout.tag_string || key.tag == g_layout.tag_frozenstr)) {
        const moelua_lua_string *ls = moelua_resolve_string(g, key);
        if (ls != NULL && ls->hdr.kind == g_layout.gckind_shortstr) {
            const moelua_shape *sh = (const moelua_shape *)moelua_arena_ptr(g, t->shape_ref);
            if (sh != NULL) {
                int32_t s = moelua_shape_lookup(g, t->shape_ref, sh, key);
                if (s >= 0 && (uint32_t)s < (uint32_t)t->slots_len) {
                    const moelua_val *slots = (t->slots_ref == 0)
                        ? t->inline_slots
                        : (const moelua_val *)moelua_arena_ptr(g, t->slots_ref);
                    if (slots != NULL) {
                        *out_val = slots[s];
                        return 1;
                    }
                } else if (s < 0 && t->hash_ref == 0) {
                    *out_val = moelua_val_nil();
                    return 1;
                }
            }
        }
        return 0;
    }
    if (key.tag == g_layout.tag_nil) {
        *out_val = moelua_val_nil();
        return 1;
    }
    return 0;
}

LUA_API int (lua_gettable)(lua_State *L, int idx) {
    if (!moelua_is_upvalue_idx(idx) && L->g != NULL && !L->g->hdr.disable_fast_paths && L->hdr.top > L->hdr.base) {
        moelua_val *tslot = moelua_idx_slot(L, idx);
        if (tslot != NULL && tslot->tag == g_layout.tag_table) {
            const moelua_table *t = (const moelua_table *)moelua_arena_ptr(L->g, (uint32_t)tslot->bits);
            if (t != NULL && t->meta_ref == 0) {
                moelua_val res;
                if (moelua_rawget_val_fast(L->g, t, L->hdr.stack[L->hdr.top - 1], &res)) {
                    L->hdr.stack[L->hdr.top - 1] = res;
                    return moelua_val_lua_type(res);
                }
            }
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go(L, MOELUA_OP_GETTABLE, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_getfield)(lua_State *L, int idx, const char *k) {
    size_t len = (k != NULL) ? strlen(k) : 0;
    uint32_t h = 0;
    int can_cache = (k != NULL && len <= 40u && L->g != NULL && !L->g->hdr.has_mem_limit && !L->g->hdr.disable_fast_paths);
    if (can_cache) {
        h = moelua_fnv1a(k, len);
        if (!moelua_is_upvalue_idx(idx)) {
            moelua_val *tslot = moelua_idx_slot(L, idx);
            if (tslot != NULL && tslot->tag == g_layout.tag_table) {
                const moelua_table *t = (const moelua_table *)moelua_arena_ptr(L->g, (uint32_t)tslot->bits);
                if (t != NULL && t->meta_ref == 0) {
                    moelua_val kv, res;
                    if (moelua_str_cache_lookup(L->g, k, len, h, &kv, NULL) &&
                        moelua_rawget_val_fast(L->g, t, kv, &res)) {
                        moelua_push_val(L, res);
                        return moelua_val_lua_type(res);
                    }
                }
            }
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    req.a1 = (uint64_t)len;
    moelua_call_go(L, MOELUA_OP_GETFIELD, &req, (void *)k, NULL);
    if (can_cache && req.a3 != 0) {
        moelua_val kv;
        kv.bits = req.r1;
        kv.tag = req.a3;
        moelua_str_cache_put(L->g, len, h, kv);
    }
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_geti)(lua_State *L, int idx, lua_Integer n) {
    if (!moelua_is_upvalue_idx(idx) && L->g != NULL && !L->g->hdr.disable_fast_paths) {
        moelua_val *tslot = moelua_idx_slot(L, idx);
        if (tslot != NULL && tslot->tag == g_layout.tag_table) {
            const moelua_table *t = (const moelua_table *)moelua_arena_ptr(L->g, (uint32_t)tslot->bits);
            if (t != NULL && t->meta_ref == 0) {
                if (n >= 1 && (uint64_t)(n - 1) < (uint64_t)t->arr_len) {
                    moelua_val res;
                    if (moelua_table_arr_at(L->g, t, (uint32_t)(n - 1), &res)) {
                        moelua_push_val(L, res);
                        return moelua_val_lua_type(res);
                    }
                } else if (t->hash_ref == 0) {
                    moelua_push_val(L, moelua_val_nil());
                    return LUA_TNIL;
                }
            }
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    req.a1 = (uint64_t)(int64_t)n;
    moelua_call_go(L, MOELUA_OP_GETI, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_rawget)(lua_State *L, int idx) {
    if (!moelua_is_upvalue_idx(idx) && L->g != NULL && !L->g->hdr.disable_fast_paths && L->hdr.top > L->hdr.base) {
        moelua_val *tslot = moelua_idx_slot(L, idx);
        if (tslot != NULL && tslot->tag == g_layout.tag_table) {
            const moelua_table *t = (const moelua_table *)moelua_arena_ptr(L->g, (uint32_t)tslot->bits);
            if (t != NULL) {
                moelua_val res;
                if (moelua_rawget_val_fast(L->g, t, L->hdr.stack[L->hdr.top - 1], &res)) {
                    L->hdr.stack[L->hdr.top - 1] = res;
                    return moelua_val_lua_type(res);
                }
            }
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go_no_jmp(L, MOELUA_OP_RAWGET, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_rawgeti)(lua_State *L, int idx, lua_Integer n) {
    if (!moelua_is_upvalue_idx(idx) && L->g != NULL && !L->g->hdr.disable_fast_paths) {
        moelua_val *tslot = moelua_idx_slot(L, idx);
        if (tslot != NULL && tslot->tag == g_layout.tag_table) {
            const moelua_table *t = (const moelua_table *)moelua_arena_ptr(L->g, (uint32_t)tslot->bits);
            if (t != NULL) {
                if (n >= 1 && (uint64_t)(n - 1) < (uint64_t)t->arr_len) {
                    moelua_val res;
                    if (moelua_table_arr_at(L->g, t, (uint32_t)(n - 1), &res)) {
                        moelua_push_val(L, res);
                        return moelua_val_lua_type(res);
                    }
                } else if (t->hash_ref == 0) {
                    moelua_push_val(L, moelua_val_nil());
                    return LUA_TNIL;
                }
            }
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    req.a1 = (uint64_t)(int64_t)n;
    moelua_call_go_no_jmp(L, MOELUA_OP_RAWGETI, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_rawgetp)(lua_State *L, int idx, const void *p) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    req.a1 = (uint64_t)(uintptr_t)p;
    moelua_call_go_no_jmp(L, MOELUA_OP_RAWGETP, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API void (lua_createtable)(lua_State *L, int narr, int nrec) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)narr;
    req.a1 = (uint64_t)(int64_t)nrec;
    moelua_call_go(L, MOELUA_OP_CREATETABLE, &req, NULL, NULL);
}

LUA_API void *(lua_newuserdatauv)(lua_State *L, size_t sz, int nuvalue) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)sz;
    req.a1 = (uint64_t)(int64_t)nuvalue;
    moelua_call_go(L, MOELUA_OP_NEWUSERDATAUV, &req, NULL, NULL);
    return (void *)(uintptr_t)req.r0;
}

LUA_API int (lua_getmetatable)(lua_State *L, int objindex) {
    if (!moelua_is_upvalue_idx(objindex) && L->g != NULL && !L->g->hdr.disable_fast_paths) {
        moelua_val *slot = moelua_idx_slot(L, objindex);
        if (slot != NULL && slot->tag == g_layout.tag_table) {
            const moelua_table *t = (const moelua_table *)moelua_arena_ptr(L->g, (uint32_t)slot->bits);
            if (t != NULL && t->meta_ref == 0) {
                return 0;
            }
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)objindex;
    moelua_call_go_no_jmp(L, MOELUA_OP_GETMETATABLE, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_getiuservalue)(lua_State *L, int idx, int n) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    req.a1 = (uint64_t)(int64_t)n;
    moelua_call_go_no_jmp(L, MOELUA_OP_GETIUSERVALUE, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

/* --- Set functions (stack -> Lua) --- */

LUA_API void (lua_setglobal)(lua_State *L, const char *name) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (name != NULL) ? (uint64_t)strlen(name) : 0;
    moelua_call_go(L, MOELUA_OP_SETGLOBAL, &req, (void *)name, NULL);
}

MOELUA_ALWAYS_INLINE int moelua_rawseti_fast(const moelua_global_state *g, moelua_table *t, lua_Integer n, moelua_val val) {
    if (n < 1 || t == NULL || t->arr_ref == 0) {
        return 0;
    }
    uint64_t u = (uint64_t)(n - 1);
    if (u >= (uint64_t)t->arr_cap ||
        (t->hdr.flags & g_layout.tbl_flag_isproto) != 0 ||
        (t->hash_ref != 0 && u >= (uint64_t)t->arr_len)) {
        return 0;
    }
    if (val.tag >= g_layout.tag_first_gc && val.tag <= g_layout.tag_last_gc &&
        (t->hdr.mark & g_layout.mark_black) != 0) {
        return 0;
    }
    void *arr = moelua_arena_ptr(g, t->arr_ref);
    if (arr == NULL) {
        return 0;
    }
    if (g_layout.optimize_enabled) {
        if (t->arr_kind == 4) { /* arrGeneric */
            if (u < (uint64_t)t->arr_len) {
                ((moelua_val *)arr)[u] = val;
                return 1;
            }
            if (u == (uint64_t)t->arr_len && val.tag != g_layout.tag_nil) {
                ((moelua_val *)arr)[u] = val;
                t->arr_len++;
                return 1;
            }
        } else if (t->arr_kind == 1 && val.tag == g_layout.tag_int) {
            if (u < (uint64_t)t->arr_len) {
                ((int64_t *)arr)[u] = (int64_t)val.bits;
                return 1;
            }
            if (u == (uint64_t)t->arr_len) {
                ((int64_t *)arr)[u] = (int64_t)val.bits;
                t->arr_len++;
                return 1;
            }
        } else if (t->arr_kind == 2 && val.tag == g_layout.tag_float) {
            if (u < (uint64_t)t->arr_len) {
                ((uint64_t *)arr)[u] = val.bits;
                return 1;
            }
            if (u == (uint64_t)t->arr_len) {
                ((uint64_t *)arr)[u] = val.bits;
                t->arr_len++;
                return 1;
            }
        } else if (t->arr_kind == 3 && (val.tag == g_layout.tag_false || val.tag == g_layout.tag_true)) {
            uint8_t bv = (val.tag == g_layout.tag_true) ? 1 : 0;
            if (u < (uint64_t)t->arr_len) {
                ((uint8_t *)arr)[u] = bv;
                return 1;
            }
            if (u == (uint64_t)t->arr_len) {
                ((uint8_t *)arr)[u] = bv;
                t->arr_len++;
                return 1;
            }
        }
        return 0;
    }
    if (u < (uint64_t)t->arr_len) {
        ((moelua_val *)arr)[u] = val;
        return 1;
    }
    if (u == (uint64_t)t->arr_len && val.tag != g_layout.tag_nil) {
        ((moelua_val *)arr)[u] = val;
        t->arr_len++;
        return 1;
    }
    return 0;
}

MOELUA_ALWAYS_INLINE int moelua_rawset_val_fast(moelua_global_state *g, moelua_table *t, moelua_val key, moelua_val val) {
    if (t == NULL || (t->hdr.flags & g_layout.tbl_flag_isproto) != 0) {
        return 0;
    }
    if (key.tag == g_layout.tag_int) {
        return moelua_rawseti_fast(g, t, (lua_Integer)(int64_t)key.bits, val);
    }
    if (g_layout.optimize_enabled && t->shape_ref != 0 && t->hash_ref == 0 &&
        (key.tag == g_layout.tag_string || key.tag == g_layout.tag_frozenstr)) {
        const moelua_lua_string *ls = moelua_resolve_string(g, key);
        if (ls != NULL && ls->hdr.kind == g_layout.gckind_shortstr) {
            const moelua_shape *sh = (const moelua_shape *)moelua_arena_ptr(g, t->shape_ref);
            if (sh != NULL) {
                int32_t s = moelua_shape_lookup(g, t->shape_ref, sh, key);
                if (s >= 0) {
                    int barrier_ok = (val.tag < g_layout.tag_first_gc || val.tag > g_layout.tag_last_gc ||
                                      (t->hdr.mark & g_layout.mark_black) == 0);
                    if (barrier_ok && (uint32_t)s < (uint32_t)t->slots_len) {
                        moelua_val *slots = (t->slots_ref == 0)
                            ? t->inline_slots
                            : (moelua_val *)moelua_arena_ptr(g, t->slots_ref);
                        if (slots != NULL) {
                            if (t->tm_flags != 0) {
                                t->tm_flags = 0;
                            }
                            slots[s] = val;
                            return 1;
                        }
                    }
                } else if (val.tag == g_layout.tag_nil) {
                    if (t->tm_flags != 0) {
                        t->tm_flags = 0;
                    }
                    return 1;
                } else if (t->slots_len < t->slots_cap &&
                           (int32_t)t->slots_len == (int32_t)sh->length &&
                           (t->hdr.mark & g_layout.mark_black) == 0) {
                    uint64_t kid = ls->id;
                    uint32_t child_ref = 0;
                    uint32_t n_trans = (uint32_t)(sh->hdr.flags & 0x07u);
                    if (n_trans > 4u) {
                        n_trans = 4u;
                    }
                    for (uint32_t i = 0; i < n_trans; i++) {
                        if (sh->trans_small[i].key_id == kid && sh->trans_small[i].child_ref != 0) {
                            child_ref = sh->trans_small[i].child_ref;
                            break;
                        }
                    }
                    if (child_ref == 0 && sh->trans_ref != 0 && sh->trans_len > 0) {
                        const moelua_shape_trans *tr = (const moelua_shape_trans *)moelua_arena_ptr(g, sh->trans_ref);
                        if (tr != NULL) {
                            uint32_t tlen = (uint32_t)sh->trans_len;
                            for (uint32_t i = 0; i < tlen; i++) {
                                if (tr[i].key_id == kid && tr[i].child_ref != 0) {
                                    child_ref = tr[i].child_ref;
                                    break;
                                }
                            }
                        }
                    }
                    if (child_ref != 0) {
                        const moelua_shape *child = (const moelua_shape *)moelua_arena_ptr(g, child_ref);
                        if (child != NULL && (child->hdr.mark & g->hdr.other_white) == 0) {
                            moelua_val *slots = (t->slots_ref == 0)
                                ? t->inline_slots
                                : (moelua_val *)moelua_arena_ptr(g, t->slots_ref);
                            if (slots != NULL) {
                                if (t->tm_flags != 0) {
                                    t->tm_flags = 0;
                                }
                                slots[t->slots_len] = val;
                                t->slots_len++;
                                t->shape_ref = child_ref;
                                return 1;
                            }
                        }
                    }
                }
            }
        }
    }
    return 0;
}

LUA_API void (lua_settable)(lua_State *L, int idx) {
    if (!moelua_is_upvalue_idx(idx) && L->g != NULL && !L->g->hdr.disable_fast_paths && L->hdr.top - L->hdr.base >= 2) {
        moelua_val *tslot = moelua_idx_slot(L, idx);
        if (tslot != NULL && tslot->tag == g_layout.tag_table) {
            moelua_table *t = (moelua_table *)moelua_arena_ptr(L->g, (uint32_t)tslot->bits);
            if (t != NULL && t->meta_ref == 0 &&
                moelua_rawset_val_fast(L->g, t, L->hdr.stack[L->hdr.top - 2], L->hdr.stack[L->hdr.top - 1])) {
                L->hdr.top -= 2;
                return;
            }
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go(L, MOELUA_OP_SETTABLE, &req, NULL, NULL);
}

LUA_API void (lua_setfield)(lua_State *L, int idx, const char *k) {
    size_t len = (k != NULL) ? strlen(k) : 0;
    uint32_t h = 0;
    int can_cache = (k != NULL && len <= 40u && L->g != NULL && !L->g->hdr.has_mem_limit && !L->g->hdr.disable_fast_paths);
    if (can_cache) {
        h = moelua_fnv1a(k, len);
        if (!moelua_is_upvalue_idx(idx) && L->hdr.top > L->hdr.base) {
            moelua_val *tslot = moelua_idx_slot(L, idx);
            if (tslot != NULL && tslot->tag == g_layout.tag_table) {
                moelua_table *t = (moelua_table *)moelua_arena_ptr(L->g, (uint32_t)tslot->bits);
                if (t != NULL && t->meta_ref == 0) {
                    moelua_val kv;
                    if (moelua_str_cache_lookup(L->g, k, len, h, &kv, NULL) &&
                        moelua_rawset_val_fast(L->g, t, kv, L->hdr.stack[L->hdr.top - 1])) {
                        L->hdr.top--;
                        return;
                    }
                }
            }
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    req.a1 = (uint64_t)len;
    moelua_call_go(L, MOELUA_OP_SETFIELD, &req, (void *)k, NULL);
    if (can_cache && req.a3 != 0) {
        moelua_val kv;
        kv.bits = req.r1;
        kv.tag = req.a3;
        moelua_str_cache_put(L->g, len, h, kv);
    }
}

LUA_API void (lua_seti)(lua_State *L, int idx, lua_Integer n) {
    if (!moelua_is_upvalue_idx(idx) && L->g != NULL && !L->g->hdr.disable_fast_paths && L->hdr.top > L->hdr.base && n >= 1) {
        moelua_val *tslot = moelua_idx_slot(L, idx);
        if (tslot != NULL && tslot->tag == g_layout.tag_table) {
            moelua_table *t = (moelua_table *)moelua_arena_ptr(L->g, (uint32_t)tslot->bits);
            if (t != NULL && t->meta_ref == 0 &&
                moelua_rawseti_fast(L->g, t, n, L->hdr.stack[L->hdr.top - 1])) {
                L->hdr.top--;
                return;
            }
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    req.a1 = (uint64_t)(int64_t)n;
    moelua_call_go(L, MOELUA_OP_SETI, &req, NULL, NULL);
}

LUA_API void (lua_rawset)(lua_State *L, int idx) {
    if (!moelua_is_upvalue_idx(idx) && L->g != NULL && !L->g->hdr.disable_fast_paths && L->hdr.top - L->hdr.base >= 2) {
        moelua_val *tslot = moelua_idx_slot(L, idx);
        if (tslot != NULL && tslot->tag == g_layout.tag_table) {
            moelua_table *t = (moelua_table *)moelua_arena_ptr(L->g, (uint32_t)tslot->bits);
            if (moelua_rawset_val_fast(L->g, t, L->hdr.stack[L->hdr.top - 2], L->hdr.stack[L->hdr.top - 1])) {
                L->hdr.top -= 2;
                return;
            }
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go(L, MOELUA_OP_RAWSET, &req, NULL, NULL);
}

LUA_API void (lua_rawseti)(lua_State *L, int idx, lua_Integer n) {
    if (!moelua_is_upvalue_idx(idx) && L->g != NULL && !L->g->hdr.disable_fast_paths && L->hdr.top > L->hdr.base && n >= 1) {
        moelua_val *tslot = moelua_idx_slot(L, idx);
        if (tslot != NULL && tslot->tag == g_layout.tag_table) {
            moelua_table *t = (moelua_table *)moelua_arena_ptr(L->g, (uint32_t)tslot->bits);
            if (moelua_rawseti_fast(L->g, t, n, L->hdr.stack[L->hdr.top - 1])) {
                L->hdr.top--;
                return;
            }
        }
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    req.a1 = (uint64_t)(int64_t)n;
    moelua_call_go(L, MOELUA_OP_RAWSETI, &req, NULL, NULL);
}

LUA_API void (lua_rawsetp)(lua_State *L, int idx, const void *p) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    req.a1 = (uint64_t)(uintptr_t)p;
    moelua_call_go(L, MOELUA_OP_RAWSETP, &req, NULL, NULL);
}

LUA_API int (lua_setmetatable)(lua_State *L, int objindex) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)objindex;
    moelua_call_go(L, MOELUA_OP_SETMETATABLE, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_setiuservalue)(lua_State *L, int idx, int n) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    req.a1 = (uint64_t)(int64_t)n;
    moelua_call_go_no_jmp(L, MOELUA_OP_SETIUSERVALUE, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

/* --- Load and call --- */

LUA_API void (lua_callk)(lua_State *L, int nargs, int nresults, lua_KContext ctx, lua_KFunction k) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)nargs;
    req.a1 = (uint64_t)(int64_t)nresults;
    req.a2 = (uint64_t)(int64_t)ctx;
    req.a3 = (uint64_t)(uintptr_t)k;
    moelua_call_go(L, MOELUA_OP_CALLK, &req, NULL, NULL);
}

LUA_API int (lua_pcallk)(lua_State *L, int nargs, int nresults, int errfunc, lua_KContext ctx, lua_KFunction k) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)nargs;
    req.a1 = (uint64_t)(int64_t)nresults;
    req.a2 = (uint64_t)(int64_t)errfunc;
    req.a3 = (uint64_t)(int64_t)ctx;
    moelua_call_go(L, MOELUA_OP_PCALLK, &req, (void *)(uintptr_t)k, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_load)(lua_State *L, lua_Reader reader, void *dt, const char *chunkname, const char *mode) {
    char *volatile buf = NULL;
    size_t len = 0;
    size_t cap = 0;
    volatile int saved_top = lua_gettop(L);
    if (reader != NULL) {
        moelua_jmpbuf jb;
        jb.prev = L->jmp;
        jb.str_arena = 0;
        L->jmp = &jb;
        L->hdr.non_yield_depth++;
        int rstatus = MOELUA_SETJMP(jb.buf);
        if (rstatus != 0) {
            L->hdr.non_yield_depth--;
            L->jmp = jb.prev;
            if (jb.str_arena != 0) {
                moelua_capi_arena_free(jb.str_arena);
            }
            free(buf);
            moelua_req ereq;
            memset(&ereq, 0, sizeof(ereq));
            ereq.a0 = (uint64_t)(int64_t)saved_top;
            moelua_call_go_no_jmp(L, MOELUA_OP_CONSUME_ERR, &ereq, NULL, NULL);
            if (ereq.err != 0) {
                moelua_throw(L, ereq.err);
            }
            return (ereq.r0 != 0) ? (int)(int64_t)ereq.r0 : LUA_ERRRUN;
        }
        for (;;) {
            size_t sz = 0;
            const char *chunk = reader(L, dt, &sz);
            if (chunk == NULL || sz == 0) {
                break;
            }
            if (sz > SIZE_MAX - len) {
                L->hdr.non_yield_depth--;
                L->jmp = jb.prev;
                if (jb.str_arena != 0) {
                    moelua_capi_arena_free(jb.str_arena);
                }
                free(buf);
                lua_settop(L, saved_top);
                lua_pushliteral(L, "not enough memory");
                return LUA_ERRMEM;
            }
            if (len + sz > cap) {
                size_t new_cap = (cap == 0) ? 1024 : cap * 2;
                while (new_cap < len + sz) {
                    if (new_cap > SIZE_MAX / 2) {
                        new_cap = len + sz;
                        break;
                    }
                    new_cap *= 2;
                }
                char *nbuf = (char *)realloc(buf, new_cap);
                if (nbuf == NULL) {
                    L->hdr.non_yield_depth--;
                    L->jmp = jb.prev;
                    if (jb.str_arena != 0) {
                        moelua_capi_arena_free(jb.str_arena);
                    }
                    free(buf);
                    lua_settop(L, saved_top);
                    lua_pushliteral(L, "not enough memory");
                    return LUA_ERRMEM;
                }
                buf = nbuf;
                cap = new_cap;
            }
            memcpy(buf + len, chunk, sz);
            len += sz;
        }
        lua_settop(L, saved_top);
        L->hdr.non_yield_depth--;
        L->jmp = jb.prev;
        if (jb.str_arena != 0) {
            moelua_capi_arena_free(jb.str_arena);
        }
    }
    uint64_t mode_flags = 3; /* default "bt": bit0=text, bit1=binary */
    if (mode != NULL) {
        mode_flags = 0;
        if (strchr(mode, 't') != NULL) mode_flags |= 1;
        if (strchr(mode, 'b') != NULL || strchr(mode, 'B') != NULL) mode_flags |= 2;
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)len;
    req.a1 = mode_flags;
    req.a2 = (chunkname != NULL) ? (uint64_t)strlen(chunkname) : 0;
    moelua_call_go_no_jmp(L, MOELUA_OP_LOAD, &req, (void *)buf, (void *)chunkname);
    free(buf);
    if (req.err != 0) {
        moelua_throw(L, req.err);
    }
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_dump)(lua_State *L, lua_Writer writer, void *data, int strip) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(strip != 0 ? 1 : 0);
    moelua_call_go_no_jmp(L, MOELUA_OP_DUMP, &req, NULL, NULL);
    void *volatile buf = (void *)(uintptr_t)req.r0;
    size_t sz = (size_t)req.r1;
    if (buf == NULL) {
        return 1;
    }
    int status = 0;
    if (writer != NULL) {
        moelua_jmpbuf jb;
        jb.prev = L->jmp;
        jb.str_arena = 0;
        L->jmp = &jb;
        L->hdr.non_yield_depth++;
        int wstatus = MOELUA_SETJMP(jb.buf);
        if (wstatus != 0) {
            L->hdr.non_yield_depth--;
            L->jmp = jb.prev;
            if (jb.str_arena != 0) {
                moelua_capi_arena_free(jb.str_arena);
            }
            free(buf);
            moelua_throw(L, wstatus);
        }
        status = writer(L, buf, sz, data);
        if (status == 0) {
            status = writer(L, NULL, 0, data);
        }
        L->hdr.non_yield_depth--;
        L->jmp = jb.prev;
        if (jb.str_arena != 0) {
            moelua_capi_arena_free(jb.str_arena);
        }
    }
    free(buf);
    return status;
}

/* --- Coroutines --- */

LUA_API int (lua_yieldk)(lua_State *L, int nresults, lua_KContext ctx, lua_KFunction k) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)nresults;
    req.a1 = (uint64_t)(int64_t)ctx;
    req.a2 = (uint64_t)(uintptr_t)k;
    moelua_call_go(L, MOELUA_OP_YIELDK, &req, NULL, NULL);
    return 0;
}

LUA_API int (lua_resume)(lua_State *L, lua_State *from, int narg, int *nres) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (from != NULL) ? from->id : 0;
    req.a1 = (uint64_t)(int64_t)narg;
    moelua_call_go_no_jmp(L, MOELUA_OP_RESUME, &req, NULL, NULL);
    if (req.err != 0) {
        lua_State *throw_L = (lua_State *)(uintptr_t)req.r0;
        if (throw_L == NULL) {
            throw_L = (from != NULL) ? from : L;
        }
        if (throw_L != NULL && throw_L->jmp != NULL) {
            moelua_throw(throw_L, req.err);
        }
        if (nres != NULL) {
            *nres = 0;
        }
        return req.err;
    }
    if (nres != NULL) {
        *nres = (int)(int64_t)req.r1;
    }
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_status)(lua_State *L) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    moelua_call_go_no_jmp(L, MOELUA_OP_STATUS, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API int (lua_isyieldable)(lua_State *L) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    moelua_call_go_no_jmp(L, MOELUA_OP_ISYIELDABLE, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

/* --- Warnings --- */

LUA_API void (lua_setwarnf)(lua_State *L, lua_WarnFunction f, void *ud) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(uintptr_t)f;
    req.a1 = (uint64_t)(uintptr_t)ud;
    moelua_call_go_no_jmp(L, MOELUA_OP_SETWARNF, &req, NULL, NULL);
}

LUA_API void (lua_warning)(lua_State *L, const char *msg, int tocont) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (msg != NULL) ? (uint64_t)strlen(msg) : 0;
    req.a1 = (uint64_t)(tocont != 0 ? 1 : 0);
    moelua_call_go_no_jmp(L, MOELUA_OP_WARNING, &req, (void *)msg, NULL);
}

/* --- Garbage collection --- */

LUA_API int (lua_gc)(lua_State *L, int what, ...) {
    uint64_t arg1 = 0;
    int arg2 = -1;
    va_list argp;
    va_start(argp, what);
    if (what == LUA_GCSTEP) {
        arg1 = (uint64_t)va_arg(argp, size_t);
    } else if (what == LUA_GCPARAM) {
        arg1 = (uint64_t)(int64_t)va_arg(argp, int);
        arg2 = va_arg(argp, int);
    }
    va_end(argp);

    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)what;
    req.a1 = arg1;
    req.a2 = (uint64_t)(int64_t)arg2;
    moelua_call_go_no_jmp(L, MOELUA_OP_GC, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

/* --- Miscellaneous --- */

LUA_API int (lua_error)(lua_State *L) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    moelua_call_go(L, MOELUA_OP_ERROR, &req, NULL, NULL);
    /* Should never return; guard unconditionally. */
    moelua_throw(L, 1);
    return 0;
}

LUA_API int (lua_next)(lua_State *L, int idx) {
    if (!moelua_is_upvalue_idx(idx) && L->g != NULL && !L->g->hdr.disable_fast_paths && L->hdr.top > L->hdr.base) {
        moelua_val *tslot = moelua_idx_slot(L, idx);
        if (tslot != NULL && tslot->tag == g_layout.tag_table) {
            uint32_t tref = (uint32_t)tslot->bits;
            const moelua_table *t = (const moelua_table *)moelua_arena_ptr(L->g, tref);
            if (t != NULL) {
                uint64_t ep = L->g->hdr.arena_free_epoch;
                moelua_next_cursor *nc = &L->next_cur[((tref >> 3) ^ tref) & MOELUA_NEXT_CURSORS_MASK];
                moelua_val key = L->hdr.stack[L->hdr.top - 1];
                int start_phase = 0;
                uint32_t start_idx = 0;
                int found = 0;
                if (key.tag == g_layout.tag_nil) {
                    found = 1;
                } else if (nc->epoch == ep && nc->tbl_ref == tref &&
                           key.bits == nc->key.bits && key.tag == nc->key.tag) {
                    if (nc->phase == 1 && nc->aux_ref == t->shape_ref) {
                        start_phase = 1;
                        start_idx = nc->slot + 1u;
                        found = 1;
                    } else if (nc->phase == 2 && t->hash_ref != 0 &&
                               (key.tag != g_layout.tag_int || (int64_t)key.bits < 1 || (int64_t)key.bits > (int64_t)t->arr_len)) {
                        const moelua_table_hash *h = (const moelua_table_hash *)moelua_arena_ptr(L->g, t->hash_ref);
                        if (h != NULL && h->nodes_ref == nc->aux_ref && nc->slot <= h->mask) {
                            const moelua_hash_node *nodes = (const moelua_hash_node *)moelua_arena_ptr(L->g, h->nodes_ref);
                            if (nodes != NULL &&
                                nodes[nc->slot].state != 0 &&
                                nodes[nc->slot].key.bits == key.bits &&
                                nodes[nc->slot].key.tag == key.tag) {
                                start_phase = 2;
                                start_idx = nc->slot + 1u;
                                found = 1;
                            }
                        }
                    }
                }
                if (!found) {
                    if (key.tag == g_layout.tag_int) {
                        int64_t ki = (int64_t)key.bits;
                        if (ki >= 1 && ki <= (int64_t)t->arr_len) {
                            start_phase = 0;
                            start_idx = (uint32_t)ki;
                            found = 1;
                        }
                    }
                    if (!found && g_layout.optimize_enabled && t->shape_ref != 0 &&
                        (key.tag == g_layout.tag_string || key.tag == g_layout.tag_frozenstr)) {
                        const moelua_lua_string *ls = moelua_resolve_string(L->g, key);
                        if (ls != NULL && ls->hdr.kind == g_layout.gckind_shortstr) {
                            const moelua_shape *sh = (const moelua_shape *)moelua_arena_ptr(L->g, t->shape_ref);
                            int32_t s = moelua_shape_lookup(L->g, t->shape_ref, sh, key);
                            if (s >= 0) {
                                start_phase = 1;
                                start_idx = (uint32_t)s + 1u;
                                found = 1;
                            }
                        }
                    }
                }
                if (found) {
                    if (start_phase == 0) {
                        for (uint32_t i = start_idx; i < t->arr_len; i++) {
                            moelua_val v;
                            if (!moelua_table_arr_at(L->g, t, i, &v)) {
                                goto next_slow;
                            }
                            if (v.tag != g_layout.tag_nil) {
                                if (L->hdr.top >= L->hdr.stack_cap && !moelua_stack_grow_internal(L, 1)) {
                                    goto next_slow;
                                }
                                moelua_val kv;
                                kv.bits = (uint64_t)(i + 1u);
                                kv.tag = g_layout.tag_int;
                                L->hdr.stack[L->hdr.top - 1] = kv;
                                L->hdr.stack[L->hdr.top++] = v;
                                return 1;
                            }
                        }
                        start_phase = 1;
                        start_idx = 0;
                    }
                    if (start_phase == 1) {
                        if (g_layout.optimize_enabled && t->shape_ref != 0) {
                            const moelua_shape *sh = (const moelua_shape *)moelua_arena_ptr(L->g, t->shape_ref);
                            if (sh == NULL) {
                                goto next_slow;
                            }
                            if (sh->length > 0) {
                                uint32_t limit = ((uint32_t)sh->length < (uint32_t)t->slots_len)
                                    ? (uint32_t)sh->length : (uint32_t)t->slots_len;
                                const moelua_val *slots = (t->slots_ref == 0)
                                    ? t->inline_slots
                                    : (const moelua_val *)moelua_arena_ptr(L->g, t->slots_ref);
                                if (slots == NULL) {
                                    goto next_slow;
                                }
                                const moelua_shape_cache_entry *sc = moelua_shape_keys_cached(L->g, t->shape_ref, sh);
                                for (uint32_t i = start_idx; i < limit; i++) {
                                    if (slots[i].tag != g_layout.tag_nil) {
                                        moelua_val kv = (sc != NULL)
                                            ? sc->keys[i]
                                            : moelua_shape_key_at(L->g, sh, (int32_t)i);
                                        if (kv.tag != g_layout.tag_nil) {
                                            if (L->hdr.top >= L->hdr.stack_cap && !moelua_stack_grow_internal(L, 1)) {
                                                goto next_slow;
                                            }
                                            L->hdr.stack[L->hdr.top - 1] = kv;
                                            L->hdr.stack[L->hdr.top++] = slots[i];
                                            nc->epoch = ep;
                                            nc->tbl_ref = tref;
                                            nc->aux_ref = t->shape_ref;
                                            nc->slot = i;
                                            nc->phase = 1;
                                            nc->key = kv;
                                            return 1;
                                        }
                                    }
                                }
                            }
                        }
                        start_phase = 2;
                        start_idx = 0;
                    }
                    if (start_phase == 2) {
                        if (t->hash_ref == 0) {
                            L->hdr.top--;
                            return 0;
                        }
                        const moelua_table_hash *h = (const moelua_table_hash *)moelua_arena_ptr(L->g, t->hash_ref);
                        if (h == NULL) {
                            goto next_slow;
                        }
                        if (h->live == 0 || h->nodes_ref == 0) {
                            L->hdr.top--;
                            return 0;
                        }
                        const moelua_hash_node *nodes = (const moelua_hash_node *)moelua_arena_ptr(L->g, h->nodes_ref);
                        if (nodes == NULL) {
                            goto next_slow;
                        }
                        uint32_t nlen = h->mask + 1u;
                        for (uint32_t i = start_idx; i < nlen; i++) {
                            if (nodes[i].state == g_layout.node_live && nodes[i].val.tag != g_layout.tag_nil) {
                                if (L->hdr.top >= L->hdr.stack_cap && !moelua_stack_grow_internal(L, 1)) {
                                    goto next_slow;
                                }
                                moelua_val kv = nodes[i].key;
                                L->hdr.stack[L->hdr.top - 1] = kv;
                                L->hdr.stack[L->hdr.top++] = nodes[i].val;
                                nc->epoch = ep;
                                nc->tbl_ref = tref;
                                nc->aux_ref = h->nodes_ref;
                                nc->slot = i;
                                nc->phase = 2;
                                nc->key = kv;
                                return 1;
                            }
                        }
                        L->hdr.top--;
                        return 0;
                    }
                }
            }
        }
    }
next_slow:
    ;
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go(L, MOELUA_OP_NEXT, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUA_API void (lua_concat)(lua_State *L, int n) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)n;
    moelua_call_go(L, MOELUA_OP_CONCAT, &req, NULL, NULL);
}

LUA_API void (lua_len)(lua_State *L, int idx) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go(L, MOELUA_OP_LEN, &req, NULL, NULL);
}

LUA_API unsigned (lua_numbertocstring)(lua_State *L, int idx, char *buff) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go_no_jmp(L, MOELUA_OP_NUMBERTOCSTRING, &req, (void *)buff, NULL);
    return (unsigned)req.r0;
}

LUA_API size_t (lua_stringtonumber)(lua_State *L, const char *s) {
    if (s == NULL) {
        return 0;
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)strlen(s);
    moelua_call_go_no_jmp(L, MOELUA_OP_STRINGTONUMBER, &req, (void *)s, NULL);
    return (size_t)req.r0;
}

LUA_API lua_Alloc (lua_getallocf)(lua_State *L, void **ud) {
    if (L == NULL || L->g == NULL) {
        if (ud != NULL) {
            *ud = NULL;
        }
        return luaL_alloc;
    }
    if (ud != NULL) {
        *ud = L->g->alloc_ud;
    }
    return L->g->allocf;
}

LUA_API void (lua_setallocf)(lua_State *L, lua_Alloc f, void *ud) {
    if (L == NULL || L->g == NULL) {
        return;
    }
    L->g->allocf = (f != NULL) ? f : luaL_alloc;
    L->g->alloc_ud = ud;
}

LUA_API void (lua_toclose)(lua_State *L, int idx) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go(L, MOELUA_OP_TOCLOSE, &req, NULL, NULL);
}

LUA_API void (lua_closeslot)(lua_State *L, int idx) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)idx;
    moelua_call_go(L, MOELUA_OP_CLOSESLOT, &req, NULL, NULL);
}

/* --- Debug API --- */

LUA_API int (lua_getstack)(lua_State *L, int level, lua_Debug *ar) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)level;
    moelua_call_go_no_jmp(L, MOELUA_OP_GETSTACK, &req, NULL, NULL);
    if (req.r0 != 0) {
        ar->i_ci = (struct CallInfo *)(uintptr_t)req.r0;
        return 1;
    }
    ar->i_ci = NULL;
    return 0;
}

LUA_API int (lua_getinfo)(lua_State *L, const char *what, lua_Debug *ar) {
    moelua_debug_info d;
    memset(&d, 0, sizeof(d));
    int frame_idx = (ar != NULL && ar->i_ci != NULL) ? (int)((uintptr_t)ar->i_ci - 1) : -1;
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)frame_idx;
    req.a1 = (what != NULL) ? (uint64_t)strlen(what) : 0;
    moelua_call_go(L, MOELUA_OP_GETINFO, &req, (void *)what, (void *)&d);
    if (req.r0 == 0 || ar == NULL) {
        return (int)(int64_t)req.r0;
    }
    const char *w = (what != NULL) ? what : "";
    if (*w == '>') {
        w++;
    }
    for (; *w != '\0'; w++) {
        switch (*w) {
            case 'S':
                ar->source = (const char *)(uintptr_t)d.source_ptr;
                ar->srclen = (size_t)d.srclen;
                ar->linedefined = d.linedefined;
                ar->lastlinedefined = d.lastlinedefined;
                ar->what = (const char *)(uintptr_t)d.what_ptr;
                memcpy(ar->short_src, d.short_src, LUA_IDSIZE);
                break;
            case 'l':
                ar->currentline = d.currentline;
                break;
            case 'u':
                ar->nups = d.nups;
                ar->nparams = d.nparams;
                ar->isvararg = (char)d.isvararg;
                break;
            case 't':
                ar->istailcall = (char)d.istailcall;
                ar->extraargs = d.extraargs;
                break;
            case 'n':
                ar->name = (const char *)(uintptr_t)d.name_ptr;
                ar->namewhat = (const char *)(uintptr_t)d.namewhat_ptr;
                break;
            case 'r':
                ar->ftransfer = d.ftransfer;
                ar->ntransfer = d.ntransfer;
                break;
            default:
                break;
        }
    }
    return 1;
}

LUA_API const char *(lua_getlocal)(lua_State *L, const lua_Debug *ar, int n) {
    int frame_idx = (ar != NULL && ar->i_ci != NULL) ? (int)((uintptr_t)ar->i_ci - 1) : -1;
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)frame_idx;
    req.a1 = (uint64_t)(int64_t)n;
    req.a2 = (ar == NULL) ? 1 : 0;
    moelua_call_go_no_jmp(L, MOELUA_OP_GETLOCAL, &req, NULL, NULL);
    return (const char *)(uintptr_t)req.r0;
}

LUA_API const char *(lua_setlocal)(lua_State *L, const lua_Debug *ar, int n) {
    int frame_idx = (ar != NULL && ar->i_ci != NULL) ? (int)((uintptr_t)ar->i_ci - 1) : -1;
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)frame_idx;
    req.a1 = (uint64_t)(int64_t)n;
    moelua_call_go_no_jmp(L, MOELUA_OP_SETLOCAL, &req, NULL, NULL);
    return (const char *)(uintptr_t)req.r0;
}

LUA_API const char *(lua_getupvalue)(lua_State *L, int funcindex, int n) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)funcindex;
    req.a1 = (uint64_t)(int64_t)n;
    moelua_call_go_no_jmp(L, MOELUA_OP_GETUPVALUE, &req, NULL, NULL);
    return (const char *)(uintptr_t)req.r0;
}

LUA_API const char *(lua_setupvalue)(lua_State *L, int funcindex, int n) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)funcindex;
    req.a1 = (uint64_t)(int64_t)n;
    moelua_call_go_no_jmp(L, MOELUA_OP_SETUPVALUE, &req, NULL, NULL);
    return (const char *)(uintptr_t)req.r0;
}

LUA_API void *(lua_upvalueid)(lua_State *L, int fidx, int n) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)fidx;
    req.a1 = (uint64_t)(int64_t)n;
    moelua_call_go_no_jmp(L, MOELUA_OP_UPVALUEID, &req, NULL, NULL);
    return (void *)(uintptr_t)req.r0;
}

LUA_API void (lua_upvaluejoin)(lua_State *L, int fidx1, int n1, int fidx2, int n2) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(int64_t)fidx1;
    req.a1 = (uint64_t)(int64_t)n1;
    req.a2 = (uint64_t)(int64_t)fidx2;
    req.a3 = (uint64_t)(int64_t)n2;
    moelua_call_go(L, MOELUA_OP_UPVALUEJOIN, &req, NULL, NULL);
}

LUA_API void (lua_sethook)(lua_State *L, lua_Hook func, int mask, int count) {
    if (func == NULL || mask == 0) {
        func = NULL;
        mask = 0;
        count = 0;
    }
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = (uint64_t)(uintptr_t)func;
    req.a1 = (uint64_t)(int64_t)mask;
    req.a2 = (uint64_t)(int64_t)count;
    moelua_call_go_no_jmp(L, MOELUA_OP_SETHOOK, &req, NULL, NULL);
}

LUA_API lua_Hook (lua_gethook)(lua_State *L) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    moelua_call_go_no_jmp(L, MOELUA_OP_GETHOOK, &req, NULL, NULL);
    return (lua_Hook)(uintptr_t)req.r0;
}

LUA_API int (lua_gethookmask)(lua_State *L) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    moelua_call_go_no_jmp(L, MOELUA_OP_GETHOOK, &req, NULL, NULL);
    return (int)(int32_t)(uint32_t)(req.r1 & 0xFFFFFFFFu);
}

LUA_API int (lua_gethookcount)(lua_State *L) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    moelua_call_go_no_jmp(L, MOELUA_OP_GETHOOK, &req, NULL, NULL);
    return (int)(int32_t)(uint32_t)(req.r1 >> 32);
}

/* --- Standard Libraries (lualib.h) --- */

static int moelua_open_stdlib(lua_State *L, uint64_t lib_bit) {
    moelua_req req;
    memset(&req, 0, sizeof(req));
    req.a0 = lib_bit;
    moelua_call_go(L, MOELUA_OP_OPENLIB, &req, NULL, NULL);
    return (int)(int64_t)req.r0;
}

LUAMOD_API int (luaopen_base)(lua_State *L)      { return moelua_open_stdlib(L, LUA_GLIBK); }
LUAMOD_API int (luaopen_package)(lua_State *L)   { return moelua_open_stdlib(L, LUA_LOADLIBK); }
LUAMOD_API int (luaopen_coroutine)(lua_State *L) { return moelua_open_stdlib(L, LUA_COLIBK); }
LUAMOD_API int (luaopen_debug)(lua_State *L)     { return moelua_open_stdlib(L, LUA_DBLIBK); }
LUAMOD_API int (luaopen_io)(lua_State *L)        { return moelua_open_stdlib(L, LUA_IOLIBK); }
LUAMOD_API int (luaopen_math)(lua_State *L)      { return moelua_open_stdlib(L, LUA_MATHLIBK); }
LUAMOD_API int (luaopen_os)(lua_State *L)        { return moelua_open_stdlib(L, LUA_OSLIBK); }
LUAMOD_API int (luaopen_string)(lua_State *L)    { return moelua_open_stdlib(L, LUA_STRLIBK); }
LUAMOD_API int (luaopen_table)(lua_State *L)     { return moelua_open_stdlib(L, LUA_TABLIBK); }
LUAMOD_API int (luaopen_utf8)(lua_State *L)      { return moelua_open_stdlib(L, LUA_UTF8LIBK); }

static const luaL_Reg moelua_stdlibs[] = {
    { LUA_GNAME,       luaopen_base },
    { LUA_LOADLIBNAME, luaopen_package },
    { LUA_COLIBNAME,   luaopen_coroutine },
    { LUA_DBLIBNAME,   luaopen_debug },
    { LUA_IOLIBNAME,   luaopen_io },
    { LUA_MATHLIBNAME, luaopen_math },
    { LUA_OSLIBNAME,   luaopen_os },
    { LUA_STRLIBNAME,  luaopen_string },
    { LUA_TABLIBNAME,  luaopen_table },
    { LUA_UTF8LIBNAME, luaopen_utf8 },
    { NULL, NULL }
};

LUALIB_API void (luaL_openselectedlibs)(lua_State *L, int load, int preload) {
    int mask;
    const luaL_Reg *lib;
    luaL_getsubtable(L, LUA_REGISTRYINDEX, LUA_PRELOAD_TABLE);
    for (lib = moelua_stdlibs, mask = 1; lib->name != NULL; lib++, mask <<= 1) {
        if (load & mask) {
            luaL_requiref(L, lib->name, lib->func, 1);
            lua_pop(L, 1);
        } else if (preload & mask) {
            lua_pushcfunction(L, lib->func);
            lua_setfield(L, -2, lib->name);
        }
    }
    lua_pop(L, 1);
}

/*
 * Retain strong references to every exported Lua 5.5.1 C API function and
 * lua_ident so aggressive linker dead-stripping (-dead_strip / --gc-sections)
 * never drops a symbol that a dynamically loaded C extension may look up.
 */
typedef void (*moelua_fn_ptr)(void);

static const moelua_fn_ptr moelua_capi_retained_fns[] = {
    (moelua_fn_ptr)(luaL_addgsub),
    (moelua_fn_ptr)(luaL_addlstring),
    (moelua_fn_ptr)(luaL_addstring),
    (moelua_fn_ptr)(luaL_addvalue),
    (moelua_fn_ptr)(luaL_alloc),
    (moelua_fn_ptr)(luaL_argerror),
    (moelua_fn_ptr)(luaL_buffinit),
    (moelua_fn_ptr)(luaL_buffinitsize),
    (moelua_fn_ptr)(luaL_callmeta),
    (moelua_fn_ptr)(luaL_checkany),
    (moelua_fn_ptr)(luaL_checkinteger),
    (moelua_fn_ptr)(luaL_checklstring),
    (moelua_fn_ptr)(luaL_checknumber),
    (moelua_fn_ptr)(luaL_checkoption),
    (moelua_fn_ptr)(luaL_checkstack),
    (moelua_fn_ptr)(luaL_checktype),
    (moelua_fn_ptr)(luaL_checkudata),
    (moelua_fn_ptr)(luaL_checkversion_),
    (moelua_fn_ptr)(luaL_error),
    (moelua_fn_ptr)(luaL_execresult),
    (moelua_fn_ptr)(luaL_fileresult),
    (moelua_fn_ptr)(luaL_getmetafield),
    (moelua_fn_ptr)(luaL_getsubtable),
    (moelua_fn_ptr)(luaL_gsub),
    (moelua_fn_ptr)(luaL_len),
    (moelua_fn_ptr)(luaL_loadbufferx),
    (moelua_fn_ptr)(luaL_loadfilex),
    (moelua_fn_ptr)(luaL_loadstring),
    (moelua_fn_ptr)(luaL_makeseed),
    (moelua_fn_ptr)(luaL_newmetatable),
    (moelua_fn_ptr)(luaL_newstate),
    (moelua_fn_ptr)(luaL_optinteger),
    (moelua_fn_ptr)(luaL_optlstring),
    (moelua_fn_ptr)(luaL_optnumber),
    (moelua_fn_ptr)(luaL_prepbuffsize),
    (moelua_fn_ptr)(luaL_pushresult),
    (moelua_fn_ptr)(luaL_pushresultsize),
    (moelua_fn_ptr)(luaL_ref),
    (moelua_fn_ptr)(luaL_requiref),
    (moelua_fn_ptr)(luaL_setfuncs),
    (moelua_fn_ptr)(luaL_setmetatable),
    (moelua_fn_ptr)(luaL_testudata),
    (moelua_fn_ptr)(luaL_tolstring),
    (moelua_fn_ptr)(luaL_traceback),
    (moelua_fn_ptr)(luaL_typeerror),
    (moelua_fn_ptr)(luaL_unref),
    (moelua_fn_ptr)(luaL_where),
    (moelua_fn_ptr)(lua_absindex),
    (moelua_fn_ptr)(lua_arith),
    (moelua_fn_ptr)(lua_atpanic),
    (moelua_fn_ptr)(lua_callk),
    (moelua_fn_ptr)(lua_checkstack),
    (moelua_fn_ptr)(lua_close),
    (moelua_fn_ptr)(lua_closeslot),
    (moelua_fn_ptr)(lua_closethread),
    (moelua_fn_ptr)(lua_compare),
    (moelua_fn_ptr)(lua_concat),
    (moelua_fn_ptr)(lua_copy),
    (moelua_fn_ptr)(lua_createtable),
    (moelua_fn_ptr)(lua_dump),
    (moelua_fn_ptr)(lua_error),
    (moelua_fn_ptr)(lua_gc),
    (moelua_fn_ptr)(lua_getallocf),
    (moelua_fn_ptr)(lua_getfield),
    (moelua_fn_ptr)(lua_getglobal),
    (moelua_fn_ptr)(lua_gethook),
    (moelua_fn_ptr)(lua_gethookcount),
    (moelua_fn_ptr)(lua_gethookmask),
    (moelua_fn_ptr)(lua_geti),
    (moelua_fn_ptr)(lua_getinfo),
    (moelua_fn_ptr)(lua_getiuservalue),
    (moelua_fn_ptr)(lua_getlocal),
    (moelua_fn_ptr)(lua_getmetatable),
    (moelua_fn_ptr)(lua_getstack),
    (moelua_fn_ptr)(lua_gettable),
    (moelua_fn_ptr)(lua_gettop),
    (moelua_fn_ptr)(lua_getupvalue),
    (moelua_fn_ptr)(lua_iscfunction),
    (moelua_fn_ptr)(lua_isinteger),
    (moelua_fn_ptr)(lua_isnumber),
    (moelua_fn_ptr)(lua_isstring),
    (moelua_fn_ptr)(lua_isuserdata),
    (moelua_fn_ptr)(lua_isyieldable),
    (moelua_fn_ptr)(lua_len),
    (moelua_fn_ptr)(lua_load),
    (moelua_fn_ptr)(lua_newstate),
    (moelua_fn_ptr)(lua_newthread),
    (moelua_fn_ptr)(lua_newuserdatauv),
    (moelua_fn_ptr)(lua_next),
    (moelua_fn_ptr)(lua_numbertocstring),
    (moelua_fn_ptr)(lua_pcallk),
    (moelua_fn_ptr)(lua_pushboolean),
    (moelua_fn_ptr)(lua_pushcclosure),
    (moelua_fn_ptr)(lua_pushexternalstring),
    (moelua_fn_ptr)(lua_pushfstring),
    (moelua_fn_ptr)(lua_pushinteger),
    (moelua_fn_ptr)(lua_pushlightuserdata),
    (moelua_fn_ptr)(lua_pushlstring),
    (moelua_fn_ptr)(lua_pushnil),
    (moelua_fn_ptr)(lua_pushnumber),
    (moelua_fn_ptr)(lua_pushstring),
    (moelua_fn_ptr)(lua_pushthread),
    (moelua_fn_ptr)(lua_pushvalue),
    (moelua_fn_ptr)(lua_pushvfstring),
    (moelua_fn_ptr)(lua_rawequal),
    (moelua_fn_ptr)(lua_rawget),
    (moelua_fn_ptr)(lua_rawgeti),
    (moelua_fn_ptr)(lua_rawgetp),
    (moelua_fn_ptr)(lua_rawlen),
    (moelua_fn_ptr)(lua_rawset),
    (moelua_fn_ptr)(lua_rawseti),
    (moelua_fn_ptr)(lua_rawsetp),
    (moelua_fn_ptr)(lua_resume),
    (moelua_fn_ptr)(lua_rotate),
    (moelua_fn_ptr)(lua_setallocf),
    (moelua_fn_ptr)(lua_setfield),
    (moelua_fn_ptr)(lua_setglobal),
    (moelua_fn_ptr)(lua_sethook),
    (moelua_fn_ptr)(lua_seti),
    (moelua_fn_ptr)(lua_setiuservalue),
    (moelua_fn_ptr)(lua_setlocal),
    (moelua_fn_ptr)(lua_setmetatable),
    (moelua_fn_ptr)(lua_settable),
    (moelua_fn_ptr)(lua_settop),
    (moelua_fn_ptr)(lua_setupvalue),
    (moelua_fn_ptr)(lua_setwarnf),
    (moelua_fn_ptr)(lua_status),
    (moelua_fn_ptr)(lua_stringtonumber),
    (moelua_fn_ptr)(lua_toboolean),
    (moelua_fn_ptr)(lua_tocfunction),
    (moelua_fn_ptr)(lua_toclose),
    (moelua_fn_ptr)(lua_tointegerx),
    (moelua_fn_ptr)(lua_tolstring),
    (moelua_fn_ptr)(lua_tonumberx),
    (moelua_fn_ptr)(lua_topointer),
    (moelua_fn_ptr)(lua_tothread),
    (moelua_fn_ptr)(lua_touserdata),
    (moelua_fn_ptr)(lua_type),
    (moelua_fn_ptr)(lua_typename),
    (moelua_fn_ptr)(lua_upvalueid),
    (moelua_fn_ptr)(lua_upvaluejoin),
    (moelua_fn_ptr)(lua_version),
    (moelua_fn_ptr)(lua_warning),
    (moelua_fn_ptr)(lua_xmove),
    (moelua_fn_ptr)(lua_yieldk),
    (moelua_fn_ptr)(luaL_openselectedlibs),
    (moelua_fn_ptr)(luaopen_base),
    (moelua_fn_ptr)(luaopen_package),
    (moelua_fn_ptr)(luaopen_coroutine),
    (moelua_fn_ptr)(luaopen_debug),
    (moelua_fn_ptr)(luaopen_io),
    (moelua_fn_ptr)(luaopen_math),
    (moelua_fn_ptr)(luaopen_os),
    (moelua_fn_ptr)(luaopen_string),
    (moelua_fn_ptr)(luaopen_table),
    (moelua_fn_ptr)(luaopen_utf8),
};

uintptr_t moelua_capi_anchor_symbols(void) {
    return (uintptr_t)moelua_capi_retained_fns ^ (uintptr_t)lua_ident;
}
