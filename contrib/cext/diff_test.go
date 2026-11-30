//go:build cgo && !nocext

package cext

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/yuchanns/moelua"
)

func compileDiffExt(t *testing.T, dir, baseName, src string) (string, string) {
	t.Helper()
	candidates := []string{"cc", "clang", "gcc"}
	if runtime.GOOS == "windows" {
		candidates = []string{"gcc", "cc", "clang"}
	}
	var cc string
	for _, c := range candidates {
		if p, err := exec.LookPath(c); err == nil {
			cc = p
			break
		}
	}
	if cc == "" {
		t.Skip("no C compiler found in PATH")
	}
	incDir, err := filepath.Abs(".")
	if err != nil {
		t.Fatalf("abs .: %v", err)
	}
	suffix := ".so"
	if runtime.GOOS == "windows" {
		suffix = ".dll"
	}
	cPath := filepath.Join(dir, baseName+".c")
	if err := os.WriteFile(cPath, []byte(src), 0o644); err != nil {
		t.Fatalf("write %s: %v", cPath, err)
	}
	outPath := filepath.Join(dir, baseName+suffix)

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
		impLib := buildDiffWinImportLib(t, cc, dir, exePath)
		args = []string{"-O2", "-shared", "-I" + incDir, cPath, impLib, "-o", outPath}
	default:
		t.Skipf("unsupported test OS %s", runtime.GOOS)
	}
	cmd := exec.Command(cc, args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile %s failed: %v\n%s", cPath, err, out)
	}
	return outPath, suffix
}

func buildDiffWinImportLib(t *testing.T, cc, dir, exePath string) string {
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
		t.Fatalf("unsupported PE header %T", f.OptionalHeader)
	}
	var sec *pe.Section
	for _, s := range f.Sections {
		if expDir.VirtualAddress >= s.VirtualAddress && expDir.VirtualAddress < s.VirtualAddress+s.VirtualSize {
			sec = s
			break
		}
	}
	if sec == nil {
		t.Fatalf("export directory not found in %s", exePath)
	}
	secData, err := sec.Data()
	if err != nil {
		t.Fatalf("read export section: %v", err)
	}
	rvaOff := func(rva uint32) int { return int(rva - sec.VirtualAddress) }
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
	defPath := filepath.Join(dir, "diff_host.def")
	if err := os.WriteFile(defPath, []byte(def.String()), 0o644); err != nil {
		t.Fatalf("write %s: %v", defPath, err)
	}
	dlltool := filepath.Join(filepath.Dir(cc), "dlltool.exe")
	if _, err := os.Stat(dlltool); err != nil {
		var lerr error
		dlltool, lerr = exec.LookPath("dlltool")
		if lerr != nil {
			t.Skip("dlltool not found")
		}
	}
	libPath := filepath.Join(dir, "libdiffhost.a")
	dtCmd := exec.Command(dlltool, "-D", filepath.Base(exePath), "-d", defPath, "-l", libPath)
	dtCmd.Dir = dir
	if out, err := dtCmd.CombinedOutput(); err != nil {
		t.Fatalf("dlltool failed: %v\n%s", err, out)
	}
	return libPath
}

const diffFastPathExtC = `
#include <math.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include "lua.h"
#include "lauxlib.h"

#ifdef _WIN32
#define DIFF_EXPORT __declspec(dllexport)
#else
#define DIFF_EXPORT LUAMOD_API
#endif

static void append_val(luaL_Buffer *b, lua_State *L, int idx) {
	idx = lua_absindex(L, idx);
	int tp = lua_type(L, idx);
	char tmp[64];
	switch (tp) {
	case LUA_TNIL:
		luaL_addstring(b, "nil");
		break;
	case LUA_TBOOLEAN:
		luaL_addstring(b, lua_toboolean(L, idx) ? "true" : "false");
		break;
	case LUA_TNUMBER:
		if (lua_isinteger(L, idx)) {
			snprintf(tmp, sizeof(tmp), "I:%lld", (long long)lua_tointeger(L, idx));
		} else {
			snprintf(tmp, sizeof(tmp), "F:%.6g", (double)lua_tonumber(L, idx));
		}
		luaL_addstring(b, tmp);
		break;
	case LUA_TSTRING: {
		size_t n = 0;
		const char *s = lua_tolstring(L, idx, &n);
		snprintf(tmp, sizeof(tmp), "S(%zu):", n);
		luaL_addstring(b, tmp);
		luaL_addlstring(b, s, n);
		break;
	}
	case LUA_TTABLE: {
		int has_mt = lua_getmetatable(L, idx);
		if (has_mt) lua_pop(L, 1);
		snprintf(tmp, sizeof(tmp), "T(len=%llu,mt=%d)", (unsigned long long)lua_rawlen(L, idx), has_mt);
		luaL_addstring(b, tmp);
		break;
	}
	default:
		snprintf(tmp, sizeof(tmp), "type=%d", tp);
		luaL_addstring(b, tmp);
		break;
	}
}

/* Exercises all 11 C fast paths + edge cases and returns a deterministic transcript string. */
static int l_run_matrix(lua_State *L) {
	luaL_Buffer out;
	luaL_buffinit(L, &out);

	/* 1. pushlstring + tolstring + rawlen + rawequal across empty, short, embedded-NUL, long, float/int edge cases */
	const char *samples[] = { "", "id", "name", "a\0b", "0123456789abcdef0123456789abcdef0123456789abcdef_long" };
	size_t slens[] = { 0, 2, 3, 3, 53 };
	for (int i = 0; i < 5; i++) {
		const char *p = lua_pushlstring(L, samples[i], slens[i]);
		size_t got = 999;
		const char *q = lua_tolstring(L, -1, &got);
		lua_Unsigned rl = lua_rawlen(L, -1);
		lua_pushlstring(L, samples[i], slens[i]);
		int eq = lua_rawequal(L, -2, -1);
		int nul_ok = (p[slens[i]] == '\0' && q[got] == '\0' && got == slens[i] && memcmp(q, samples[i], got) == 0);
		char line[128];
		snprintf(line, sizeof(line), "str[%d]:len=%zu,rl=%llu,eq=%d,nul=%d;", i, got, (unsigned long long)rl, eq, nul_ok);
		luaL_addstring(&out, line);
		lua_pop(L, 2);
	}

	/* Number-to-string coercion via lua_tolstring + rawequal float/int/NaN/-0.0 */
	lua_pushinteger(L, 42);
	size_t nlen = 0;
	const char *ns = lua_tolstring(L, -1, &nlen);
	luaL_addstring(&out, "num2str=");
	luaL_addlstring(&out, ns, nlen);
	luaL_addchar(&out, ';');
	lua_pop(L, 1);

	lua_pushinteger(L, 7);
	lua_pushnumber(L, 7.0);
	int eq1 = lua_rawequal(L, -2, -1);
	lua_pop(L, 2);
	lua_pushnumber(L, -0.0);
	lua_pushnumber(L, 0.0);
	int eq2 = lua_rawequal(L, -2, -1);
	lua_pop(L, 2);
	lua_pushnumber(L, 0.0 / 0.0);
	lua_pushnumber(L, 0.0 / 0.0);
	int eq3 = lua_rawequal(L, -2, -1);
	lua_pop(L, 2);
	lua_pushinteger(L, (lua_Integer)9007199254740993LL);
	lua_pushnumber(L, 9007199254740992.0);
	int eq4 = lua_rawequal(L, -2, -1);
	lua_pop(L, 2);
	{
		char line[64];
		snprintf(line, sizeof(line), "eq=%d,%d,%d,%d;", eq1, eq2, eq3, eq4);
		luaL_addstring(&out, line);
	}

	/* 2. rawset (Shape transitions + overwrites + nil deletion + float/int/long-string keys + dict fallback) */
	lua_newtable(L); /* tbl at top */
	const char *keys[] = { "a", "b", "c", "d", "e", "f" };
	for (int round = 0; round < 2; round++) {
		for (int k = 0; k < 6; k++) {
			lua_pushlstring(L, keys[k], 1);
			lua_pushinteger(L, (round + 1) * 10 + k);
			lua_rawset(L, -3);
		}
	}
	/* Delete "c" via rawset nil */
	lua_pushlstring(L, "c", 1);
	lua_pushnil(L);
	lua_rawset(L, -3);
	/* Insert float-as-int key 2.0, negative key -5, and long string key */
	lua_pushnumber(L, 2.0);
	lua_pushlstring(L, "two", 3);
	lua_rawset(L, -3);
	lua_pushinteger(L, -5);
	lua_pushinteger(L, 555);
	lua_rawset(L, -3);
	lua_pushlstring(L, "0123456789abcdef0123456789abcdef0123456789abcdef_k", 50);
	lua_pushinteger(L, 999);
	lua_rawset(L, -3);

	/* Read back via rawget + rawgeti */
	for (int k = 0; k < 6; k++) {
		lua_pushlstring(L, keys[k], 1);
		int tp = lua_rawget(L, -2);
		char hdr[32];
		snprintf(hdr, sizeof(hdr), "rg[%s](%d)=", keys[k], tp);
		luaL_addstring(&out, hdr);
		append_val(&out, L, -1);
		luaL_addchar(&out, ';');
		lua_pop(L, 1);
	}
	{
		int tp2 = lua_rawgeti(L, -1, 2);
		char hdr[32];
		snprintf(hdr, sizeof(hdr), "rgi[2](%d)=", tp2);
		luaL_addstring(&out, hdr);
		append_val(&out, L, -1);
		luaL_addchar(&out, ';');
		lua_pop(L, 1);

		int tpm = lua_rawgeti(L, -1, -5);
		snprintf(hdr, sizeof(hdr), "rgi[-5](%d)=", tpm);
		luaL_addstring(&out, hdr);
		append_val(&out, L, -1);
		luaL_addchar(&out, ';');
		lua_pop(L, 1);
	}
	lua_pop(L, 1); /* pop tbl */

	/* 3. rawseti across arrInt, arrFloat, arrBool, arrGeneric + promotion + nil hole + rawlen */
	lua_newtable(L);
	for (int i = 1; i <= 8; i++) {
		lua_pushinteger(L, i * 10);
		lua_rawseti(L, -2, i);
	}
	lua_Unsigned len_int = lua_rawlen(L, -1);
	lua_pushnumber(L, 3.5);
	lua_rawseti(L, -2, 3); /* promote arrInt -> arrGeneric */
	lua_pushnil(L);
	lua_rawseti(L, -2, 6); /* hole at 6 */
	lua_Unsigned len_hole = lua_rawlen(L, -1);
	{
		char line[96];
		snprintf(line, sizeof(line), "arrlen=%llu,%llu;", (unsigned long long)len_int, (unsigned long long)len_hole);
		luaL_addstring(&out, line);
	}
	for (int i = 1; i <= 8; i++) {
		lua_rawgeti(L, -1, i);
		append_val(&out, L, -1);
		luaL_addchar(&out, ',');
		lua_pop(L, 1);
	}
	luaL_addchar(&out, ';');
	lua_pop(L, 1);

	/* arrFloat + arrBool dedicated checks */
	lua_newtable(L);
	for (int i = 1; i <= 4; i++) {
		lua_pushnumber(L, i + 0.125);
		lua_rawseti(L, -2, i);
	}
	lua_Unsigned len_f = lua_rawlen(L, -1);
	lua_rawgeti(L, -1, 3);
	{
		char line[64];
		snprintf(line, sizeof(line), "farr=%llu:%.3f;", (unsigned long long)len_f, (double)lua_tonumber(L, -1));
		luaL_addstring(&out, line);
	}
	lua_pop(L, 2);

	lua_newtable(L);
	for (int i = 1; i <= 4; i++) {
		lua_pushboolean(L, i % 2);
		lua_rawseti(L, -2, i);
	}
	lua_Unsigned len_b = lua_rawlen(L, -1);
	lua_rawgeti(L, -1, 2);
	lua_rawgeti(L, -2, 3);
	{
		char line[64];
		snprintf(line, sizeof(line), "barr=%llu:%d,%d;", (unsigned long long)len_b, lua_toboolean(L, -2), lua_toboolean(L, -1));
		luaL_addstring(&out, line);
	}
	lua_pop(L, 3);

	/* 4. Nested lua_next over outer Shape table + inner array/Shape/dict tables + mid-iteration deletion */
	lua_newtable(L); /* outer */
	for (int o = 1; o <= 3; o++) {
		char ok[8];
		snprintf(ok, sizeof(ok), "g%d", o);
		lua_pushlstring(L, ok, 2);
		lua_newtable(L);
		/* Array part */
		for (int i = 1; i <= 3; i++) {
			lua_pushinteger(L, o * 100 + i);
			lua_rawseti(L, -2, i);
		}
		/* Shape/dict part */
		int nprops = (o == 3) ? 70 : 4; /* o == 3 forces dict/hash mode */
		for (int p = 1; p <= nprops; p++) {
			char pk[16];
			int pl = snprintf(pk, sizeof(pk), "p%d", p);
			lua_pushlstring(L, pk, (size_t)pl);
			lua_pushinteger(L, p);
			lua_rawset(L, -3);
		}
		lua_rawset(L, -3);
	}
	lua_Integer total_pairs = 0;
	lua_Integer total_sum = 0;
	lua_pushnil(L);
	while (lua_next(L, -2) != 0) {
		/* Traverse nested inner table at -1 concurrently with outer cursor */
		int inner_cnt = 0;
		lua_pushnil(L);
		while (lua_next(L, -2) != 0) {
			total_pairs++;
			inner_cnt++;
			if (lua_isinteger(L, -1)) {
				total_sum += lua_tointeger(L, -1);
			}
			/* Delete every 5th inner entry mid-traversal */
			if (inner_cnt % 5 == 0) {
				lua_pushvalue(L, -2);
				lua_pushnil(L);
				lua_rawset(L, -5);
			}
			lua_pop(L, 1);
		}
		lua_pop(L, 1);
	}
	lua_pop(L, 1); /* pop outer */
	{
		char line[96];
		snprintf(line, sizeof(line), "nested_next=%lld,%lld;", (long long)total_pairs, (long long)total_sum);
		luaL_addstring(&out, line);
	}

	/* 5. userdata + lightuserdata + touserdata + rawlen + getmetatable */
	void *ud = lua_newuserdatauv(L, 24, 1);
	memset(ud, 0xAB, 24);
	lua_Unsigned ud_rl = lua_rawlen(L, -1);
	void *ud_got = lua_touserdata(L, -1);
	int mt0 = lua_getmetatable(L, -1);
	lua_newtable(L);
	lua_pushlstring(L, "diff_mt", 7);
	lua_setfield(L, -2, "__name");
	lua_setmetatable(L, -2);
	int mt1 = lua_getmetatable(L, -1);
	int mt_name_ok = 0;
	if (mt1) {
		lua_getfield(L, -1, "__name");
		const char *mn = lua_tostring(L, -1);
		mt_name_ok = (mn != NULL && strcmp(mn, "diff_mt") == 0);
		lua_pop(L, 2);
	}
	lua_pop(L, 1); /* pop ud */

	static int lud_tag = 42;
	lua_pushlightuserdata(L, &lud_tag);
	int lud_ok = (lua_touserdata(L, -1) == &lud_tag && lua_rawlen(L, -1) == 0);
	lua_pop(L, 1);
	{
		char line[96];
		snprintf(line, sizeof(line), "ud=%llu,%d,%d,%d,%d,lud=%d;",
			(unsigned long long)ud_rl, ud_got == ud, mt0, mt1, mt_name_ok, lud_ok);
		luaL_addstring(&out, line);
	}

	/* 6. GC black-table write-barrier parity on rawset / rawseti */
	lua_newtable(L);
	lua_pushlstring(L, "slot", 4);
	lua_pushboolean(L, 0);
	lua_rawset(L, -3);
	lua_pushboolean(L, 0);
	lua_rawseti(L, -2, 1);
	lua_gc(L, LUA_GCCOLLECT);
	lua_gc(L, LUA_GCCOLLECT);
	lua_gc(L, LUA_GCSTEP, (size_t)1024);

	lua_pushlstring(L, "slot", 4);
	lua_newtable(L);
	lua_pushlstring(L, "v", 1);
	lua_pushlstring(L, "alive_shape", 11);
	lua_rawset(L, -3);
	lua_rawset(L, -3);

	lua_newtable(L);
	lua_pushlstring(L, "v", 1);
	lua_pushlstring(L, "alive_arr", 9);
	lua_rawset(L, -3);
	lua_rawseti(L, -2, 1);

	lua_gc(L, LUA_GCCOLLECT);
	lua_pushlstring(L, "slot", 4);
	lua_rawget(L, -2);
	lua_pushlstring(L, "v", 1);
	lua_rawget(L, -2);
	luaL_addstring(&out, "gc1=");
	append_val(&out, L, -1);
	luaL_addchar(&out, ';');
	lua_pop(L, 2);

	lua_rawgeti(L, -1, 1);
	lua_pushlstring(L, "v", 1);
	lua_rawget(L, -2);
	luaL_addstring(&out, "gc2=");
	append_val(&out, L, -1);
	luaL_addchar(&out, ';');
	lua_pop(L, 3); /* pop v, arr[1], old */

	/* 7. gettable/getfield/geti/settable/setfield/seti: plain table (fast path) AND metatable (metamethod fallback) */
	lua_newtable(L);
	for (int r = 0; r < 2; r++) {
		lua_pushinteger(L, 100 + r);
		lua_setfield(L, -2, "alpha");
		lua_pushlstring(L, "beta", 4);
		lua_pushinteger(L, 200 + r);
		lua_settable(L, -3);
		lua_pushinteger(L, 300 + r);
		lua_seti(L, -2, 1);
	}
	lua_getfield(L, -1, "alpha");
	luaL_addstring(&out, "gf=");
	append_val(&out, L, -1);
	lua_pop(L, 1);
	lua_pushlstring(L, "beta", 4);
	lua_gettable(L, -2);
	luaL_addstring(&out, ",gt=");
	append_val(&out, L, -1);
	lua_pop(L, 1);
	lua_geti(L, -1, 1);
	luaL_addstring(&out, ",gi=");
	append_val(&out, L, -1);
	lua_pop(L, 1);
	lua_getfield(L, -1, "absent_key");
	luaL_addstring(&out, ",gmiss=");
	append_val(&out, L, -1);
	lua_pop(L, 2); /* pop nil, plain table */

	/* Table WITH metatable (__index + __newindex) MUST bypass fast path and invoke metamethods */
	lua_newtable(L); /* target */
	lua_newtable(L); /* backing */
	lua_newtable(L); /* mt */
	lua_pushvalue(L, -2);
	lua_setfield(L, -2, "__index");
	lua_pushvalue(L, -2);
	lua_setfield(L, -2, "__newindex");
	lua_setmetatable(L, -3);
	lua_pushinteger(L, 77);
	lua_setfield(L, -3, "via_mt");
	lua_pushinteger(L, 88);
	lua_seti(L, -3, 1);
	lua_getfield(L, -2, "via_mt");
	luaL_addstring(&out, ",mtf=");
	append_val(&out, L, -1);
	lua_pop(L, 1);
	lua_geti(L, -2, 1);
	luaL_addstring(&out, ",mti=");
	append_val(&out, L, -1);
	lua_pop(L, 1);
	lua_getfield(L, -1, "via_mt"); /* verify __newindex actually routed write to backing */
	luaL_addstring(&out, ",mtbk=");
	append_val(&out, L, -1);
	luaL_addchar(&out, ';');
	lua_pop(L, 3); /* pop val, backing, target */

	luaL_pushresult(&out);
	return 1;
}

static int l_next_bad_key(lua_State *L) {
	luaL_checktype(L, 1, LUA_TTABLE);
	lua_pushvalue(L, 2);
	int r = lua_next(L, 1);
	lua_pushinteger(L, r);
	return 1;
}

static const luaL_Reg diff_funcs[] = {
	{ "run_matrix", l_run_matrix },
	{ "next_bad_key", l_next_bad_key },
	{ NULL, NULL }
};

DIFF_EXPORT int luaopen_diffext(lua_State *L) {
	luaL_newlib(L, diff_funcs);
	return 1;
}
`

func runDiffWorkload(t *testing.T, dir, suffix string, disableFast bool, jit bool) string {
	t.Helper()
	var opts []moelua.Option
	if jit {
		opts = append(opts, moelua.WithJIT())
	}
	s := moelua.New(opts...)
	defer s.Close()
	if err := Enable(s); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	// Eagerly create bridge so we can set disableFastPaths before any C extension call.
	b := getOrCreateBridge(s.Raw())
	if b.gHdr == nil {
		t.Fatalf("expected non-nil gHdr")
	}
	if disableFast {
		b.gHdr.disableFastPaths = 1
	} else {
		b.gHdr.disableFastPaths = 0
	}

	s.SetGlobal("CP", s.String(filepath.Join(dir, "?"+suffix)))
	res, err := s.DoString(`
		package.cpath = CP
		local d = require("diffext")
		local parts = {}
		for r = 1, 3 do
			parts[#parts + 1] = d.run_matrix()
			collectgarbage("collect")
		end
		-- Verify lua_next invalid key error parity + float key 1.0 parity
		local t = { [1] = "one", [2] = "two", a = 10, b = 20 }
		local okBad, errBad = pcall(d.next_bad_key, t, "missing_key")
		parts[#parts + 1] = "bad=" .. tostring(okBad) .. ":" .. tostring(errBad ~= nil and tostring(errBad):find("invalid key", 1, true) ~= nil)
		local okFlt, resFlt = pcall(d.next_bad_key, t, 1.0)
		parts[#parts + 1] = "flt=" .. tostring(okFlt) .. ":" .. tostring(resFlt)
		return table.concat(parts, "\n")
	`)
	if err != nil {
		t.Fatalf("diff workload (disableFast=%v, jit=%v) failed: %v", disableFast, jit, err)
	}
	got, ok := s.ToString(res[0])
	if !ok {
		t.Fatalf("expected string result")
	}
	return got
}

// TestCExtFastPathDifferential verifies that every C Arena/cache fast path produces
// bit-for-bit identical results and error semantics to the pure-Go slow path oracle.
func TestCExtFastPathDifferential(t *testing.T) {
	dir := t.TempDir()
	_, suffix := compileDiffExt(t, dir, "diffext", diffFastPathExtC)

	fastNoJIT := runDiffWorkload(t, dir, suffix, false, false)
	slowNoJIT := runDiffWorkload(t, dir, suffix, true, false)
	if fastNoJIT != slowNoJIT {
		t.Fatalf("fast-path vs slow-path mismatch (noJIT):\nFAST:\n%s\nSLOW:\n%s", fastNoJIT, slowNoJIT)
	}

	fastJIT := runDiffWorkload(t, dir, suffix, false, true)
	slowJIT := runDiffWorkload(t, dir, suffix, true, true)
	if fastJIT != slowJIT {
		t.Fatalf("fast-path vs slow-path mismatch (JIT):\nFAST:\n%s\nSLOW:\n%s", fastJIT, slowJIT)
	}
	if fastJIT != fastNoJIT {
		t.Fatalf("JIT vs noJIT mismatch:\nJIT:\n%s\nNOJIT:\n%s", fastJIT, fastNoJIT)
	}
}
