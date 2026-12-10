// Copyright 2026 MoeLua Contributors. All rights reserved.
// Use of this source code is governed by the Apache License 2.0
// that can be found in the LICENSE file at the repository root.

package compare

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

var (
	oLuaT    = flag.String("lua-t", filepath.Join("..", "..", "build", "lua55_t"), "native C Lua 5.5.1 with ltests.c")
	oCLuaAPI = flag.String("clua-capi", filepath.Join("..", "..", "build", "clua_capi"), "native C Lua 5.5.1 host C API oracle")
)

// conformanceDir holds Lua scripts whose complete observable behavior
// (stdout, stderr and exit status) must match the reference C Lua 5.5.1 byte
// for byte. Expected output is never written by hand: the reference binary
// produces it on every run.
const conformanceDir = "testdata/conformance"

// capiDir holds single-source host C API <-> Go API scenario scripts executed
// identically by clua_capi (C Lua 5.5.1) and, from Layer 4, moelua_capi.
const capiDir = "testdata/capi"

// frozenManifest lists SHA-256 digests of every frozen Layer 0 target file.
const frozenManifest = "testdata/FROZEN_TARGETS.sha256"

// mathULPDir holds transcendental math scripts under conformanceDir that are
// verified by TestConformanceMathULP with bounded IEEE-754 ULP tolerance
// instead of byte-exact equality (Go math vs platform libm).
const mathULPDir = "math_ulp"

const conformanceTimeout = 60 * time.Second

type runResult struct {
	stdout, stderr string
	exit           int
}

// prepareWorkDir creates an isolated per-invocation temp directory with
// symlinks to prelude.lua and the target script so parallel runs never write
// into the checked-in corpus directory or collide with each other.
func prepareWorkDir(t *testing.T, absConfDir, script string) string {
	t.Helper()
	workDir := t.TempDir()
	if err := os.Symlink(filepath.Join(absConfDir, "prelude.lua"), filepath.Join(workDir, "prelude.lua")); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(workDir, filepath.FromSlash(script))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(absConfDir, filepath.FromSlash(script)), dst); err != nil {
		t.Fatal(err)
	}
	return workDir
}

// runScript runs bin on script inside workDir. The binary path prefix in
// stderr is normalized to "lua:" so standalone error prefixes match.
func runScript(bin string, args []string, workDir, script string) (runResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), conformanceTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, append(args, script)...)
	cmd.Dir = workDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return runResult{}, fmt.Errorf("timed out after %v", conformanceTimeout)
	}
	r := runResult{stdout: stdout.String(), stderr: stderr.String()}
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr):
		r.exit = exitErr.ExitCode()
	case err != nil:
		return runResult{}, err
	}
	r.stderr = strings.ReplaceAll(r.stderr, bin+":", "lua:")
	return r, nil
}

// findBinary locates an external reference binary by path or PATH lookup.
func findBinary(t *testing.T, path, hint string) string {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err == nil {
		_, err = os.Stat(abs)
	}
	if err != nil {
		if p, lookErr := exec.LookPath(path); lookErr == nil {
			abs, err = p, nil
		}
	}
	if err != nil {
		t.Skipf("reference binary %q not found (%s): %v", path, hint, err)
	}
	return abs
}

// findRefLua locates the reference C Lua binary configured by -lua.
func findRefLua(t *testing.T) string {
	t.Helper()
	return findBinary(t, *oLua, "run 'make build/lua55_o2' at repo root")
}

// buildMoeLua builds cmd/moelua from this checkout into a temp dir.
func buildMoeLua(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "moelua")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/moelua")
	cmd.Dir = filepath.Join("..", "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building cmd/moelua: %v\n%s", err, out)
	}
	return bin
}

// diffRunResult returns an empty string when got and want match byte-for-byte,
// or a concise line-oriented diff otherwise.
func diffRunResult(got, want runResult) string {
	if got == want {
		return ""
	}
	var b strings.Builder
	if got.exit != want.exit {
		fmt.Fprintf(&b, "exit: got %d, want %d\n", got.exit, want.exit)
	}
	if got.stderr != want.stderr {
		fmt.Fprintf(&b, "stderr:\n  got:  %q\n  want: %q\n", got.stderr, want.stderr)
	}
	if got.stdout != want.stdout {
		gl := strings.Split(got.stdout, "\n")
		wl := strings.Split(want.stdout, "\n")
		n := max(len(gl), len(wl))
		const maxShown = 25
		shown, total := 0, 0
		for i := range n {
			hasG := i < len(gl)
			hasW := i < len(wl)
			if hasG && hasW && gl[i] == wl[i] {
				continue
			}
			total++
			if shown < maxShown {
				gStr := "<missing>"
				if hasG {
					gStr = fmt.Sprintf("%q", gl[i])
				}
				wStr := "<missing>"
				if hasW {
					wStr = fmt.Sprintf("%q", wl[i])
				}
				fmt.Fprintf(&b, "stdout line %d:\n  got:  %s\n  want: %s\n", i+1, gStr, wStr)
				shown++
			}
		}
		if total > maxShown {
			fmt.Fprintf(&b, "... and %d more differing stdout lines (got %d lines, want %d lines)\n", total-maxShown, len(gl), len(wl))
		}
	}
	return b.String()
}

func TestDiffRunResultTrailingNewline(t *testing.T) {
	if d := diffRunResult(runResult{stdout: "value\n"}, runResult{stdout: "value"}); d == "" {
		t.Fatal("expected non-empty diff for trailing newline mismatch")
	}
	if d := diffRunResult(runResult{stdout: ""}, runResult{stdout: "\n"}); d == "" {
		t.Fatal("expected non-empty diff for empty vs newline stdout")
	}
	if d := diffRunResult(runResult{stdout: "value\n"}, runResult{stdout: "value\n"}); d != "" {
		t.Fatalf("expected empty diff for identical stdout, got:\n%s", d)
	}
}

var conformanceVariants = []struct {
	name string
	args []string
}{
	{"MoeLua", nil},
	{"MoeLua-JIT", []string{"-jit"}},
}

// TestConformance runs every script under testdata/conformance (excluding
// prelude.lua and math_ulp/) on the reference C Lua and on MoeLua (interpreter
// and JIT), asserting identical stdout, stderr, and exit status.
func TestConformance(t *testing.T) {
	ref := findRefLua(t)
	var scripts []string
	err := filepath.WalkDir(conformanceDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(conformanceDir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == mathULPDir {
				return filepath.SkipDir
			}
			return nil
		}
		if rel == "prelude.lua" || !strings.HasSuffix(rel, ".lua") {
			return nil
		}
		scripts = append(scripts, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(scripts) == 0 {
		t.Fatalf("no conformance scripts found under %s", conformanceDir)
	}
	absConfDir, err := filepath.Abs(conformanceDir)
	if err != nil {
		t.Fatal(err)
	}
	moe := buildMoeLua(t)
	for _, script := range scripts {
		t.Run(script, func(t *testing.T) {
			t.Parallel()
			want, err := runScript(ref, nil, prepareWorkDir(t, absConfDir, script), script)
			if err != nil {
				t.Fatalf("C Lua: %v", err)
			}
			for _, v := range conformanceVariants {
				got, err := runScript(moe, v.args, prepareWorkDir(t, absConfDir, script), script)
				if err != nil {
					t.Errorf("%s: %v", v.name, err)
					continue
				}
				if d := diffRunResult(got, want); d != "" {
					t.Errorf("%s differs from C Lua:\n%s", v.name, d)
				}
			}
		})
	}
}

// ulpLimitForMathScript returns the maximum IEEE-754 float64 ULP tolerance for
// a transcendental math conformance script.
//
// Standard single-call libm functions (sin/cos/tan/asin/acos/atan/atan2/exp/log)
// stay within 4 ULP across Go math, glibc, and Apple libm. Extreme pow(x, y)
// (where |y*ln(x)| amplifies input rounding) and huge-angle trig range reduction
// stay within 64 ULP. Special values (NaN, ±Inf, ±0.0 sign bit), integers, and
// error messages are always required to match exactly.
func ulpLimitForMathScript(rel string) uint64 {
	if strings.HasSuffix(rel, "/pow_and_huge_trig.lua") {
		return 64
	}
	return 4
}

func orderedFloatBits(x float64) uint64 {
	b := math.Float64bits(x)
	if b&(1<<63) != 0 {
		return ^b
	}
	return b | (1 << 63)
}

func ulpDistance(a, b float64) uint64 {
	oa, ob := orderedFloatBits(a), orderedFloatBits(b)
	if oa >= ob {
		return oa - ob
	}
	return ob - oa
}

// parseFloatToken parses either a prelude.lua float token ("<float>f") or a
// quoted full-precision float string ("\"<float>\""). Integers (no trailing
// 'f'), "nan", strings, booleans, and nil return ok=false so they require exact
// textual equality.
func parseFloatToken(tok string) (float64, bool) {
	var raw string
	switch {
	case len(tok) >= 2 && tok[0] == '"' && tok[len(tok)-1] == '"':
		raw = tok[1 : len(tok)-1]
	case len(tok) >= 2 && tok[len(tok)-1] == 'f':
		raw = tok[:len(tok)-1]
	default:
		return 0, false
	}
	if raw == "" || strings.ContainsAny(raw, " \t") {
		return 0, false
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) {
		return 0, false
	}
	return v, true
}

func compareULPLine(gotLine, wantLine string, maxULP uint64) string {
	if gotLine == wantLine {
		return ""
	}
	gPrefix, gRest, gOK := strings.Cut(gotLine, "] ok ")
	wPrefix, wRest, wOK := strings.Cut(wantLine, "] ok ")
	if !gOK || !wOK || gPrefix != wPrefix {
		return fmt.Sprintf("got %s; want %s", gotLine, wantLine)
	}
	gItems := strings.Split(gRest, ", ")
	wItems := strings.Split(wRest, ", ")
	if len(gItems) != len(wItems) {
		return fmt.Sprintf("got %s; want %s", gotLine, wantLine)
	}
	for i := range gItems {
		gi, wi := gItems[i], wItems[i]
		if gi == wi {
			continue
		}
		gv, gFloat := parseFloatToken(gi)
		wv, wFloat := parseFloatToken(wi)
		if !gFloat || !wFloat {
			return fmt.Sprintf("arg %d exact mismatch: got %s; want %s", i+1, gi, wi)
		}
		if math.IsInf(gv, 0) || math.IsInf(wv, 0) {
			if gv != wv {
				return fmt.Sprintf("arg %d inf mismatch: got %s; want %s", i+1, gi, wi)
			}
			continue
		}
		if gv == 0 || wv == 0 {
			if math.Float64bits(gv) != math.Float64bits(wv) {
				return fmt.Sprintf("arg %d zero sign mismatch: got %s; want %s", i+1, gi, wi)
			}
			continue
		}
		if math.Signbit(gv) != math.Signbit(wv) {
			return fmt.Sprintf("arg %d sign mismatch: got %s; want %s", i+1, gi, wi)
		}
		if d := ulpDistance(gv, wv); d > maxULP {
			return fmt.Sprintf("arg %d ULP diff %d > %d: got %s; want %s", i+1, d, maxULP, gi, wi)
		}
	}
	return ""
}

func diffRunResultULP(got, want runResult, maxULP uint64) string {
	var b strings.Builder
	if got.exit != want.exit {
		fmt.Fprintf(&b, "exit: got %d, want %d\n", got.exit, want.exit)
	}
	if got.stderr != want.stderr {
		fmt.Fprintf(&b, "stderr:\n  got:  %q\n  want: %q\n", got.stderr, want.stderr)
	}
	gl := strings.Split(got.stdout, "\n")
	wl := strings.Split(want.stdout, "\n")
	if len(gl) != len(wl) {
		fmt.Fprintf(&b, "stdout line count: got %d, want %d\n", len(gl), len(wl))
		return b.String()
	}
	const maxShown = 25
	shown, total := 0, 0
	for i := range gl {
		if msg := compareULPLine(gl[i], wl[i], maxULP); msg != "" {
			total++
			if shown < maxShown {
				fmt.Fprintf(&b, "stdout line %d: %s\n", i+1, msg)
				shown++
			}
		}
	}
	if total > maxShown {
		fmt.Fprintf(&b, "... and %d more differing stdout lines\n", total-maxShown)
	}
	return b.String()
}

// TestConformanceMathULP verifies transcendental math scripts under
// testdata/conformance/math_ulp against reference C Lua using bounded IEEE-754
// float64 ULP tolerance while requiring exact equality on NaN, ±Inf, ±0.0 sign
// bits, integers, and errors.
func TestConformanceMathULP(t *testing.T) {
	ref := findRefLua(t)
	root := filepath.Join(conformanceDir, mathULPDir)
	var scripts []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".lua") {
			return nil
		}
		rel, err := filepath.Rel(conformanceDir, p)
		if err != nil {
			return err
		}
		scripts = append(scripts, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(scripts) == 0 {
		t.Fatalf("no math ULP scripts found under %s", root)
	}
	absConfDir, err := filepath.Abs(conformanceDir)
	if err != nil {
		t.Fatal(err)
	}
	moe := buildMoeLua(t)
	for _, script := range scripts {
		maxULP := ulpLimitForMathScript(script)
		t.Run(script, func(t *testing.T) {
			t.Parallel()
			want, err := runScript(ref, nil, prepareWorkDir(t, absConfDir, script), script)
			if err != nil {
				t.Fatalf("C Lua: %v", err)
			}
			for _, v := range conformanceVariants {
				got, err := runScript(moe, v.args, prepareWorkDir(t, absConfDir, script), script)
				if err != nil {
					t.Errorf("%s: %v", v.name, err)
					continue
				}
				if d := diffRunResultULP(got, want, maxULP); d != "" {
					t.Errorf("%s differs from C Lua (maxULP=%d):\n%s", v.name, maxULP, d)
				}
			}
		})
	}
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// TestTargetIntegrity verifies that every frozen target in FROZEN_TARGETS.sha256
// matches its recorded SHA-256 digest and that no target script under
// testdata/conformance, testdata/capi, or clua_capi/clua_capi.c is unlisted.
func TestTargetIntegrity(t *testing.T) {
	f, err := os.Open(frozenManifest)
	if err != nil {
		t.Fatalf("open %s: %v", frozenManifest, err)
	}
	defer f.Close()

	recorded := map[string]string{}
	sc := bufio.NewScanner(f)
	for lineNum := 1; sc.Scan(); lineNum++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		digest, rel, ok := strings.Cut(line, "  ")
		if !ok || len(digest) != 64 {
			t.Fatalf("%s:%d: malformed manifest line %q", frozenManifest, lineNum, line)
		}
		recorded[rel] = digest
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read %s: %v", frozenManifest, err)
	}

	var onDisk []string
	for _, root := range []string{conformanceDir, capiDir} {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && strings.HasSuffix(d.Name(), ".lua") {
				onDisk = append(onDisk, filepath.ToSlash(p))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	onDisk = append(onDisk, "clua_capi/clua_capi.c")
	slices.Sort(onDisk)

	for _, rel := range onDisk {
		want, ok := recorded[rel]
		if !ok {
			t.Errorf("unlisted target file %s: add it to %s", rel, frozenManifest)
			continue
		}
		got, err := sha256File(filepath.FromSlash(rel))
		if err != nil {
			t.Errorf("hash %s: %v", rel, err)
			continue
		}
		if got != want {
			t.Errorf("frozen target %s modified: got sha256 %s, want %s", rel, got, want)
		}
	}
	diskSet := map[string]bool{}
	for _, rel := range onDisk {
		diskSet[rel] = true
	}
	for rel := range recorded {
		if !diskSet[rel] {
			t.Errorf("frozen target %s missing from disk", rel)
		}
	}
}

// TestCAPIOracle verifies that the PUC-Rio C Lua 5.5.1 host-API oracle
// (build/clua_capi) executes every single-source script under testdata/capi/
// with exit 0, empty stderr, and deterministic output across consecutive runs.
func TestCAPIOracle(t *testing.T) {
	bin := findBinary(t, *oCLuaAPI, "run 'make build/clua_capi' at repo root")
	absConfDir, err := filepath.Abs(conformanceDir)
	if err != nil {
		t.Fatal(err)
	}
	absCAPIDir, err := filepath.Abs(capiDir)
	if err != nil {
		t.Fatal(err)
	}
	var scripts []string
	err = filepath.WalkDir(capiDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".lua") {
			rel, err := filepath.Rel(capiDir, p)
			if err != nil {
				return err
			}
			scripts = append(scripts, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(scripts) == 0 {
		t.Fatalf("no C API scripts found under %s", capiDir)
	}
	prepCAPI := func(t *testing.T, rel string) (string, string) {
		t.Helper()
		workDir := t.TempDir()
		if err := os.Symlink(filepath.Join(absConfDir, "prelude.lua"), filepath.Join(workDir, "prelude.lua")); err != nil {
			t.Fatal(err)
		}
		scriptArg := "capi/" + rel
		dst := filepath.Join(workDir, filepath.FromSlash(scriptArg))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(absCAPIDir, filepath.FromSlash(rel)), dst); err != nil {
			t.Fatal(err)
		}
		return workDir, scriptArg
	}
	for _, rel := range scripts {
		t.Run(rel, func(t *testing.T) {
			t.Parallel()
			w1, arg1 := prepCAPI(t, rel)
			r1, err := runScript(bin, nil, w1, arg1)
			if err != nil {
				t.Fatalf("clua_capi run 1: %v", err)
			}
			if r1.exit != 0 || r1.stderr != "" || r1.stdout == "" {
				t.Fatalf("clua_capi run 1 unexpected result: exit=%d stderr=%q stdout_len=%d", r1.exit, r1.stderr, len(r1.stdout))
			}
			w2, arg2 := prepCAPI(t, rel)
			r2, err := runScript(bin, nil, w2, arg2)
			if err != nil {
				t.Fatalf("clua_capi run 2: %v", err)
			}
			if d := diffRunResult(r2, r1); d != "" {
				t.Errorf("clua_capi non-deterministic:\n%s", d)
			}
		})
	}
}

// TestLua55TBuild verifies that build/lua55_t (PUC-Rio Lua 5.5.1 built with
// ltests.h / ltests.c) exposes the official T test library cleanly.
func TestLua55TBuild(t *testing.T) {
	bin := findBinary(t, *oLuaT, "run 'make build/lua55_t' at repo root")
	ctx, cancel := context.WithTimeout(context.Background(), conformanceTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-e", `assert(type(T)=="table" and type(T.testC)=="function" and type(T.externstr)=="function")`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("lua55_t check failed: %v\n%s", err, out)
	}
}

func buildMoeLuaCAPI(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "moelua_capi")
	cmd := exec.Command("go", "build", "-o", bin, "./moelua_capi")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building ./moelua_capi: %v\n%s", err, out)
	}
	return bin
}

// TestCAPIParity runs every frozen single-source host-API script under
// testdata/capi/ on both PUC-Rio C Lua 5.5.1 (build/clua_capi) and the pure
// black-box Go host bridge (./moelua_capi), asserting byte-for-byte identical
// stdout, stderr, and exit code.
func TestCAPIParity(t *testing.T) {
	clua := findBinary(t, *oCLuaAPI, "run 'make build/clua_capi' at repo root")
	mlua := buildMoeLuaCAPI(t)
	absConfDir, err := filepath.Abs(conformanceDir)
	if err != nil {
		t.Fatal(err)
	}
	absCAPIDir, err := filepath.Abs(capiDir)
	if err != nil {
		t.Fatal(err)
	}
	var scripts []string
	err = filepath.WalkDir(capiDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".lua") {
			rel, err := filepath.Rel(capiDir, p)
			if err != nil {
				return err
			}
			scripts = append(scripts, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(scripts) == 0 {
		t.Fatalf("no C API scripts found under %s", capiDir)
	}
	prepCAPI := func(t *testing.T, rel string) (string, string) {
		t.Helper()
		workDir := t.TempDir()
		if err := os.Symlink(filepath.Join(absConfDir, "prelude.lua"), filepath.Join(workDir, "prelude.lua")); err != nil {
			t.Fatal(err)
		}
		scriptArg := "capi/" + rel
		dst := filepath.Join(workDir, filepath.FromSlash(scriptArg))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(absCAPIDir, filepath.FromSlash(rel)), dst); err != nil {
			t.Fatal(err)
		}
		return workDir, scriptArg
	}
	for _, rel := range scripts {
		t.Run(rel, func(t *testing.T) {
			t.Parallel()
			wc, argC := prepCAPI(t, rel)
			want, err := runScript(clua, nil, wc, argC)
			if err != nil {
				t.Fatalf("clua_capi: %v", err)
			}
			wm, argM := prepCAPI(t, rel)
			got, err := runScript(mlua, nil, wm, argM)
			if err != nil {
				t.Fatalf("moelua_capi: %v", err)
			}
			if d := diffRunResult(got, want); d != "" {
				t.Errorf("moelua_capi differs from clua_capi:\n%s", d)
			}
		})
	}
}

// TestBlackBoxImports enforces that the Go host-API bridge (./moelua_capi)
// imports ONLY Go standard library packages and github.com/yuchanns/moelua
// (zero vm/compiler/bytecode/internal imports and zero .Raw()/.Proto() calls).
func TestBlackBoxImports(t *testing.T) {
	fset := token.NewFileSet()
	entries, err := os.ReadDir("moelua_capi")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		found++
		path := filepath.Join("moelua_capi", e.Name())
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("%s: bad import %s", path, imp.Path.Value)
			}
			if strings.HasPrefix(p, "github.com/yuchanns/moelua/") {
				t.Errorf("%s: forbidden internal/subpackage import %q (black-box harness may import only github.com/yuchanns/moelua)", path, p)
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if ok && (sel.Sel.Name == "Raw" || sel.Sel.Name == "Proto") {
				t.Errorf("%s:%d: forbidden low-level escape hatch .%s()", path, fset.Position(sel.Pos()).Line, sel.Sel.Name)
			}
			return true
		})
	}
	if found == 0 {
		t.Fatal("no Go source files found in moelua_capi/")
	}
}
