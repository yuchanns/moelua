//go:build (arm64 || amd64) && !purego && !moeluafloatnil && !moeluafaithful && !moeluaregcheck

package vm

import (
	"bufio"
	"bytes"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unsafe"
)

func parseAsmDefines(t *testing.T, data []byte) map[string]int64 {
	t.Helper()
	defines := make(map[string]int64)
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "#define ") {
			continue
		}
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		v, err := strconv.ParseInt(fields[2], 0, 64)
		if err != nil {
			t.Fatalf("parse #define %s %s: %v", fields[1], fields[2], err)
		}
		if _, dup := defines[fields[1]]; dup {
			t.Fatalf("duplicate #define %s", fields[1])
		}
		defines[fields[1]] = v
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return defines
}

// TestAsmOffsetsHeaderSync verifies that internal/vm/asm_offsets.h and internal/vm/asm_layout_assert_gen.go
// match the single-source-of-truth asmLayoutSpec() byte-for-byte (with zero missing,
// mismatched, or orphan #define macros). When MOELUA_UPDATE_LAYOUT=1 is set by
// `go generate ./internal/vm/...`, it writes both generated files instead.
func TestAsmOffsetsHeaderSync(t *testing.T) {
	groups := asmLayoutSpec()
	wantHeader := renderAsmOffsetsHeader(groups)
	wantAssert := renderAsmLayoutAssertions(groups)

	if os.Getenv("MOELUA_UPDATE_LAYOUT") == "1" {
		if err := os.WriteFile("asm_offsets.h", wantHeader, 0o644); err != nil {
			t.Fatalf("write asm_offsets.h: %v", err)
		}
		if err := os.WriteFile("asm_layout_assert_gen.go", wantAssert, 0o644); err != nil {
			t.Fatalf("write asm_layout_assert_gen.go: %v", err)
		}
		return
	}

	gotHeader, err := os.ReadFile("asm_offsets.h")
	if err != nil {
		t.Fatalf("read asm_offsets.h: %v", err)
	}
	gotHeader = bytes.ReplaceAll(gotHeader, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(gotHeader, wantHeader) {
		t.Errorf("internal/vm/asm_offsets.h is out of sync with internal/vm/asm_layout_spec.go; run `go generate ./internal/vm/...`")
	}

	gotAssert, err := os.ReadFile("asm_layout_assert_gen.go")
	if err != nil {
		t.Fatalf("read asm_layout_assert_gen.go: %v", err)
	}
	gotAssert = bytes.ReplaceAll(gotAssert, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(gotAssert, wantAssert) {
		t.Errorf("internal/vm/asm_layout_assert_gen.go is out of sync with internal/vm/asm_layout_spec.go; run `go generate ./internal/vm/...`")
	}

	// Independently parse asm_offsets.h and check bijective macro parity against asmLayoutSpec().
	defines := parseAsmDefines(t, gotHeader)
	seen := make(map[string]struct{}, len(defines))
	for _, g := range groups {
		for _, e := range g.entries {
			seen[e.name] = struct{}{}
			got, ok := defines[e.name]
			if !ok {
				t.Errorf("asm_offsets.h missing #define %s (want %d)", e.name, e.value)
				continue
			}
			if got != e.value {
				t.Errorf("asm_offsets.h %s = %d, want %d", e.name, got, e.value)
			}
		}
	}
	for name := range defines {
		if _, ok := seen[name]; !ok {
			t.Errorf("asm_offsets.h contains stale/untracked #define %s", name)
		}
	}
}

func assertAsmPointerFreeType(t *testing.T, name string, ft reflect.Type) {
	t.Helper()
	switch ft.Kind() {
	case reflect.Uintptr, reflect.Uint64, reflect.Int64, reflect.Uint32, reflect.Int32:
	case reflect.Array:
		assertAsmPointerFreeType(t, name+"[]", ft.Elem())
	default:
		t.Fatalf("asmExecCtx field %s has non-scalar kind %v; context must remain pointer-free", name, ft.Kind())
	}
}

func TestAsmExecCtxZeroPointersAndInvariants(t *testing.T) {
	rt := reflect.TypeFor[asmExecCtx]()
	for i := range rt.NumField() {
		f := rt.Field(i)
		assertAsmPointerFreeType(t, f.Name, f.Type)
	}
	if sz := unsafe.Sizeof(asmExecCtx{}); sz == 0 || sz%8 != 0 {
		t.Fatalf("unexpected asmExecCtx size: %d", sz)
	}
}
