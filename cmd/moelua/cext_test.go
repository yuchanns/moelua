//go:build cgo && !nocext

package main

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
)

func TestCLILoadsCExtension(t *testing.T) {
	incDir, err := filepath.Abs(filepath.Join("..", "..", "contrib", "cext"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(incDir, "lua.h")); err != nil {
		t.Skip("contrib/cext/lua.h not found")
	}
	var cc string
	candidates := []string{"cc", "clang", "gcc"}
	if runtime.GOOS == "windows" {
		candidates = []string{"gcc", "cc", "clang"}
	}
	for _, cand := range candidates {
		if p, err := exec.LookPath(cand); err == nil {
			cc = p
			break
		}
	}
	if cc == "" {
		t.Skip("no C compiler found in PATH")
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, "moelua")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	buildCmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build cmd/moelua failed: %v\n%s", err, out)
	}

	extSrc := `
#include "lua.h"
#include "lauxlib.h"
#ifdef _WIN32
#define TEST_EXPORT __declspec(dllexport)
#else
#define TEST_EXPORT LUAMOD_API
#endif
static int hello(lua_State *L) {
    const char *who = luaL_checkstring(L, 1);
    lua_pushfstring(L, "hello from C, %s!", who);
    return 1;
}
TEST_EXPORT int luaopen_cliext(lua_State *L) {
    static const luaL_Reg funcs[] = {{"hello", hello}, {NULL, NULL}};
    luaL_newlib(L, funcs);
    return 1;
}
`
	cPath := filepath.Join(dir, "cliext.c")
	if err := os.WriteFile(cPath, []byte(extSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	suffix := ".so"
	if runtime.GOOS == "windows" {
		suffix = ".dll"
	}
	outLib := filepath.Join(dir, "cliext"+suffix)

	var ccArgs []string
	switch runtime.GOOS {
	case "darwin":
		ccArgs = []string{"-O2", "-bundle", "-undefined", "dynamic_lookup", "-I" + incDir, cPath, "-o", outLib}
	case "linux":
		ccArgs = []string{"-O2", "-shared", "-fPIC", "-I" + incDir, cPath, "-o", outLib}
	case "windows":
		impLib := buildWindowsCLIImportLib(t, cc, dir, bin)
		ccArgs = []string{"-O2", "-shared", "-I" + incDir, cPath, impLib, "-o", outLib}
	}
	ccCmd := exec.Command(cc, ccArgs...)
	ccCmd.Dir = dir
	if out, err := ccCmd.CombinedOutput(); err != nil {
		t.Fatalf("compile C extension failed: %v\n%s", err, out)
	}

	run := exec.Command(bin, "-e", `local m = require("cliext"); print(m.hello("MoeLua"))`)
	run.Env = append(os.Environ(), "LUA_CPATH_5_5="+filepath.Join(dir, "?"+suffix))
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("moelua CLI C extension failed: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	if got != "hello from C, MoeLua!" {
		t.Fatalf("expected %q, got %q", "hello from C, MoeLua!", got)
	}
}

func buildWindowsCLIImportLib(t *testing.T, cc, dir, exePath string) string {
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
	defPath := filepath.Join(dir, "host.def")
	if err := os.WriteFile(defPath, []byte(def.String()), 0o644); err != nil {
		t.Fatalf("write %s: %v", defPath, err)
	}

	dlltool := filepath.Join(filepath.Dir(cc), "dlltool.exe")
	if _, err := os.Stat(dlltool); err != nil {
		var lerr error
		dlltool, lerr = exec.LookPath("dlltool")
		if lerr != nil {
			t.Skip("dlltool not found in PATH")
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
