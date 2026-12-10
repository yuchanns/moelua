package moelua_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/yuchanns/moelua"
)

type exportMapImporter struct {
	exports map[string]string
	gc      types.Importer
}

func newExportMapImporter(t *testing.T, fset *token.FileSet, patterns ...string) *exportMapImporter {
	t.Helper()
	args := append([]string{"list", "-test", "-deps", "-export", "-json"}, patterns...)
	cmd := exec.Command("go", args...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go %v failed: %v", args, err)
	}
	exports := map[string]string{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var pkg struct {
			ImportPath string
			Export     string
		}
		if err := dec.Decode(&pkg); err != nil {
			t.Fatalf("decode go list json: %v", err)
		}
		if pkg.ImportPath != "" && pkg.Export != "" {
			exports[pkg.ImportPath] = pkg.Export
		}
	}
	lookup := func(path string) (io.ReadCloser, error) {
		p, ok := exports[path]
		if !ok {
			return nil, fmt.Errorf("no export file for %q", path)
		}
		return os.Open(p)
	}
	return &exportMapImporter{
		exports: exports,
		gc:      importer.ForCompiler(fset, "gc", lookup),
	}
}

func (e *exportMapImporter) Import(path string) (*types.Package, error) {
	return e.gc.Import(path)
}

// TestPublicAPICoverage enforces four Layer 4 structural invariants on root package moelua
// using full go/types type-checking (types.NewMethodSet + types.Info.Uses/Selections):
//  1. Zero v0.1 Try*/Must* duplicate exports and zero Raw/Proto escape hatches exist anywhere
//     on package moelua or any exported type / type alias.
//  2. No exported function or method exposes internal/non-aliased subpackage types
//     (e.g. *vm.State, *vm.Table, *vm.Thread, *bytecode.Proto).
//  3. Every root *_test.go file is pure black-box package moelua_test importing ONLY Go stdlib
//     and github.com/yuchanns/moelua (zero vm/compiler/bytecode/internal imports).
//  4. 100% of exported functions and exported methods (including Go 1.27 generic methods and
//     methods on exported type aliases such as Value, Buffer, LuaError, ValueType, ErrorKind)
//     are exercised by package moelua_test or bench/compare/moelua_capi.
func TestPublicAPICoverage(t *testing.T) {
	fset := token.NewFileSet()
	imp := newExportMapImporter(t, fset, ".", "./bench/compare/moelua_capi")

	moeluaPkg, err := imp.Import("github.com/yuchanns/moelua")
	if err != nil {
		t.Fatalf("import github.com/yuchanns/moelua: %v", err)
	}

	// Collect aliased types explicitly re-exported by package moelua so signature leak checks
	// allow Value/Buffer/LuaError/etc. while rejecting *vm.State/*vm.Table/*bytecode.Proto.
	aliasedTargets := map[types.Object]bool{}
	for _, name := range moeluaPkg.Scope().Names() {
		obj := moeluaPkg.Scope().Lookup(name)
		tn, ok := obj.(*types.TypeName)
		if !ok || !tn.Exported() || !tn.IsAlias() {
			continue
		}
		if named, ok := types.Unalias(tn.Type()).(*types.Named); ok {
			aliasedTargets[named.Obj()] = true
		}
	}

	checkNoInternalLeak := func(label string, sig *types.Signature) {
		var visit func(typ types.Type)
		visit = func(typ types.Type) {
			if typ == nil {
				return
			}
			switch u := typ.(type) {
			case *types.Alias:
				if u.Obj().Pkg() == moeluaPkg {
					return
				}
				visit(types.Unalias(u))
			case *types.Named:
				if p := u.Obj().Pkg(); p != nil && strings.HasPrefix(p.Path(), "github.com/yuchanns/moelua/") && !aliasedTargets[u.Obj()] {
					t.Errorf("exported %s leaks internal/subpackage type %s", label, u.String())
				}
			case *types.Pointer:
				visit(u.Elem())
			case *types.Slice:
				visit(u.Elem())
			case *types.Array:
				visit(u.Elem())
			case *types.Map:
				visit(u.Key())
				visit(u.Elem())
			case *types.Chan:
				visit(u.Elem())
			case *types.Signature:
				for i := 0; i < u.Params().Len(); i++ {
					visit(u.Params().At(i).Type())
				}
				for i := 0; i < u.Results().Len(); i++ {
					visit(u.Results().At(i).Type())
				}
			}
		}
		for i := 0; i < sig.Params().Len(); i++ {
			visit(sig.Params().At(i).Type())
		}
		for i := 0; i < sig.Results().Len(); i++ {
			visit(sig.Results().At(i).Type())
		}
	}

	// 1. Collect every exported *types.Func (top-level funcs + methods on all exported types/aliases).
	exported := map[*types.Func]string{}
	checkExportName := func(label, name string) {
		if strings.HasPrefix(name, "Try") || strings.HasPrefix(name, "Must") {
			t.Errorf("forbidden v0.1 Try*/Must* export %s", label)
		}
		if name == "Raw" || name == "Proto" {
			t.Errorf("forbidden escape-hatch export %s", label)
		}
	}

	for _, name := range moeluaPkg.Scope().Names() {
		obj := moeluaPkg.Scope().Lookup(name)
		if !obj.Exported() {
			continue
		}
		switch o := obj.(type) {
		case *types.Func:
			fn := o.Origin()
			label := "moelua." + fn.Name()
			checkExportName(label, fn.Name())
			checkNoInternalLeak(label, fn.Type().(*types.Signature))
			exported[fn] = label
		case *types.TypeName:
			typ := o.Type()
			// Check both value and pointer method sets (covers defined types AND type aliases).
			for _, candidate := range []types.Type{typ, types.NewPointer(typ)} {
				mset := types.NewMethodSet(candidate)
				for i := 0; i < mset.Len(); i++ {
					fn, ok := mset.At(i).Obj().(*types.Func)
					if !ok || !fn.Exported() {
						continue
					}
					orig := fn.Origin()
					if _, seen := exported[orig]; seen {
						continue
					}
					label := o.Name() + "." + orig.Name()
					checkExportName(label, orig.Name())
					checkNoInternalLeak(label, orig.Type().(*types.Signature))
					exported[orig] = label
				}
			}
		}
	}

	// 2. Parse & type-check ALL root *_test.go files (must be package moelua_test) and
	// bench/compare/moelua_capi/*.go against the exact imported moeluaPkg.
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	used := map[*types.Func]bool{}

	checkPackageFiles := func(pkgName string, paths []string) {
		var files []*ast.File
		for _, path := range paths {
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			if f.Name.Name != pkgName {
				t.Errorf("%s: package is %q, want pure black-box %q", path, f.Name.Name, pkgName)
			}
			for _, impSpec := range f.Imports {
				p, err := strconv.Unquote(impSpec.Path.Value)
				if err != nil {
					t.Fatalf("%s: bad import %s", path, impSpec.Path.Value)
				}
				if strings.HasPrefix(p, "github.com/yuchanns/moelua/") {
					t.Errorf("%s: forbidden internal/subpackage import %q in black-box package", path, p)
				}
			}
			files = append(files, f)
		}
		info := &types.Info{
			Uses:       map[*ast.Ident]types.Object{},
			Selections: map[*ast.SelectorExpr]*types.Selection{},
		}
		conf := types.Config{Importer: imp}
		if _, err := conf.Check(pkgName, fset, files, info); err != nil {
			t.Fatalf("go/types check %s: %v", pkgName, err)
		}
		for _, obj := range info.Uses {
			if fn, ok := obj.(*types.Func); ok {
				used[fn.Origin()] = true
			}
		}
		for _, sel := range info.Selections {
			if fn, ok := sel.Obj().(*types.Func); ok {
				used[fn.Origin()] = true
			}
		}
	}

	var rootTestPaths []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), "_test.go") {
			rootTestPaths = append(rootTestPaths, e.Name())
		}
	}
	checkPackageFiles("moelua_test", rootTestPaths)

	capiDir := filepath.Join("bench", "compare", "moelua_capi")
	capiEntries, err := os.ReadDir(capiDir)
	if err != nil {
		t.Fatalf("read %s: %v", capiDir, err)
	}
	var capiPaths []string
	for _, e := range capiEntries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") {
			capiPaths = append(capiPaths, filepath.Join(capiDir, e.Name()))
		}
	}
	checkPackageFiles("main", capiPaths)

	var missing []string
	for fn, label := range exported {
		if !used[fn] {
			missing = append(missing, label)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		t.Errorf("unexercised exported public API symbols (%d of %d): %v", len(missing), len(exported), missing)
	}
}

// TestPublicAPISurfaceComplement exercises the Go-specific host API methods that complement
// the frozen single-source Lua C API corpus (Extra[T], MakeSeed, ExternalStringReadOnly,
// StringView, ToBytes, ToGoFunc, UserValueCount, ArgCheck/ArgExpected/OptBytes, ExecResult,
// FormatErrno, OpenSelectedLibs, CloseValue, DumpTo, LoadString/LoadReader/DoBytes, Table.Seq/
// SetFuncs, Thread methods, Buffer.Len/Bytes, Value.Bool/Float/TypeName, ErrorKind.String).
func TestPublicAPISurfaceComplement(t *testing.T) {
	type hostCtx struct{ tag string }
	var out, errOut bytes.Buffer
	seed := moelua.MakeSeed()
	if seed == 0 {
		t.Fatal("MakeSeed returned 0")
	}
	var warned []string
	s := moelua.New(
		moelua.WithSeed(seed),
		moelua.WithOutput(&out),
		moelua.WithErrorOutput(&errOut),
		moelua.WithExtra(&hostCtx{tag: "init"}),
		moelua.WithWarnFunc(func(msg string, _ bool) { warned = append(warned, msg) }),
		moelua.WithAllocHook(func(_, _ int64) bool { return true }),
		moelua.WithLibs(moelua.LibNone),
		moelua.WithPreloadLibs(moelua.LibUTF8),
		moelua.WithPreload("premod", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			return []moelua.Value{moelua.Int(11)}, nil
		}),
	)
	defer s.Close()

	if err := s.OpenSelectedLibs(moelua.LibBase|moelua.LibTable|moelua.LibString|moelua.LibCoroutine, moelua.LibMath); err != nil {
		t.Fatalf("OpenSelectedLibs: %v", err)
	}
	if err := s.OpenLibs(moelua.LibPackageSafe); err != nil {
		t.Fatalf("OpenLibs: %v", err)
	}
	if err := s.PreloadLibs(moelua.LibMath); err != nil {
		t.Fatalf("PreloadLibs: %v", err)
	}
	if s.GCMode() != moelua.GCModeIncremental || s.GCParam(moelua.GCParamPause) <= 0 {
		t.Fatalf("GCMode/GCParam unexpected: mode=%v pause=%d", s.GCMode(), s.GCParam(moelua.GCParamPause))
	}
	s.ResetInstructionCount()
	if s.MemoryLimit() != 0 {
		t.Fatalf("MemoryLimit = %d, want 0", s.MemoryLimit())
	}
	if s.AllocHook() == nil {
		t.Fatal("expected non-nil AllocHook")
	}
	s.SetAllocHook(nil)
	s.SetOutput(&out)
	s.SetErrorOutput(&errOut)
	s.Warning("w1", false)
	if len(warned) != 1 || warned[0] != "w1" {
		t.Fatalf("warned = %v, want [w1]", warned)
	}

	// Extra[T] + SetExtra
	if got, ok := s.Extra[*hostCtx](); !ok || got.tag != "init" {
		t.Fatalf("Extra = (%v, %v)", got, ok)
	}
	s.SetExtra(&hostCtx{tag: "updated"})
	if got, ok := s.Extra[*hostCtx](); !ok || got.tag != "updated" {
		t.Fatalf("Extra after SetExtra = (%v, %v)", got, ok)
	}

	// Value.Bool / Float / TypeName / ErrorKind.String
	if b, ok := moelua.Bool(true).Bool(); !ok || !b {
		t.Fatalf("Bool(true).Bool() = (%v, %v)", b, ok)
	}
	if f, ok := moelua.Float(2.5).Float(); !ok || f != 2.5 {
		t.Fatalf("Float(2.5).Float() = (%v, %v)", f, ok)
	}
	if moelua.Int(1).TypeName() != "number" || moelua.ErrSyntax.String() == "" {
		t.Fatalf("unexpected TypeName/ErrorKind.String")
	}

	// ExternalStringReadOnly + StringView + ToBytes + Owns
	released := 0
	roVal, err := s.ExternalStringReadOnly("immutable-external-string-payload-over-40-bytes-long", func() { released++ })
	if err != nil {
		t.Fatal(err)
	}
	if !s.Owns(roVal) {
		t.Fatal("expected s.Owns(roVal) == true")
	}
	if sv, ok := s.StringView(roVal); !ok || !strings.HasPrefix(sv, "immutable-") {
		t.Fatalf("StringView = (%q, %v)", sv, ok)
	}
	if rawB, ok := s.ToBytes(roVal); !ok || string(rawB) != "immutable-external-string-payload-over-40-bytes-long" {
		t.Fatalf("ToBytes = (%q, %v)", rawB, ok)
	}
	roVal = moelua.Nil()
	s.GCCollect()
	s.GCCollect()
	if released != 1 {
		t.Fatalf("ExternalStringReadOnly release count = %d, want 1", released)
	}

	// ToGoFunc + UserValueCount + NewUserdata
	fnVal, err := s.NewFunc("echo", func(_ *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return args, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if gf, ok := s.ToGoFunc(fnVal); !ok || gf == nil {
		t.Fatalf("ToGoFunc = (%v, %v)", gf, ok)
	}
	udVal, err := s.NewUserdata(&hostCtx{tag: "ud"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if s.UserValueCount(udVal) != 2 {
		t.Fatalf("UserValueCount = %d, want 2", s.UserValueCount(udVal))
	}

	// Table.SetFuncs + Table.Seq + Table.All
	seqTbl, err := s.NewTable(3, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 3; i++ {
		if err := seqTbl.SetInt(i, moelua.Int(i*10)); err != nil {
			t.Fatal(err)
		}
	}
	var seqSum int64
	for _, v := range seqTbl.Seq() {
		iv, _ := v.Int()
		seqSum += iv
	}
	if seqSum != 60 {
		t.Fatalf("Table.Seq sum = %d, want 60", seqSum)
	}
	if v := seqTbl.Get(moelua.Int(2)); !v.IsInteger() {
		t.Fatalf("Table.Get(2) = %v, want integer", v)
	}
	modTbl, err := s.NewTable(0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := modTbl.SetFuncs([]moelua.FuncEntry{
		{
			Name: "check",
			Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
				if err := st.ArgCheck(len(args) >= 1, 1, "missing"); err != nil {
					return nil, err
				}
				if err := st.ArgExpected(args[0].IsInteger(), args, 1, "integer"); err != nil {
					return nil, err
				}
				b, err := st.OptBytes(args, 2, []byte("def"))
				if err != nil {
					return nil, err
				}
				sv, err := st.Bytes(b)
				return []moelua.Value{sv}, err
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetGlobal("mod", modTbl.Value()); err != nil {
		t.Fatal(err)
	}
	if res, err := s.DoString(`return mod.check(1)`); err != nil || s.FormatValue(res[0]) != "def" {
		t.Fatalf("mod.check(1) = (%v, %v)", res, err)
	}
	if _, err := s.DoString(`return mod.check("bad")`); err == nil || !strings.Contains(err.Error(), "integer expected") {
		t.Fatalf("mod.check('bad') = %v, want integer expected", err)
	}

	// ExecResult + FormatErrno + RaiseError
	if er, err := s.ExecResult(nil); err != nil || len(er) != 3 || !er[0].IsTrue() {
		t.Fatalf("ExecResult(nil) = (%v, %v)", er, err)
	}
	if er, err := s.ExecResult(&exec.ExitError{}); err != nil || len(er) != 3 || !er[0].IsNil() {
		t.Fatalf("ExecResult(ExitError) = (%v, %v)", er, err)
	}
	if got := moelua.FormatErrno(syscall.ENOENT); got == "" {
		t.Fatal("FormatErrno(ENOENT) empty")
	}
	if err := s.RaiseError("bare"); err == nil || err.Error() != "bare" {
		t.Fatalf("RaiseError = %v", err)
	}

	// Buffer.Len / Bytes
	buf, err := s.NewBuffer(16)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = buf.Write([]byte("abc"))
	if buf.Len() != 3 || string(buf.Bytes()) != "abc" {
		t.Fatalf("Buffer Len/Bytes = (%d, %q)", buf.Len(), buf.Bytes())
	}
	buf.Close()

	// LoadString / LoadReader / DumpTo / DoBytes
	fnS, err := s.LoadString("=ls", "return 21 * 2", moelua.LoadModeText)
	if err != nil {
		t.Fatal(err)
	}
	var binBuf bytes.Buffer
	if err := s.DumpTo(fnS, &binBuf, false); err != nil {
		t.Fatal(err)
	}
	fnR, err := s.LoadReader("=lr", bytes.NewReader(binBuf.Bytes()), moelua.LoadModeBinary)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := s.Call1(fnR); err != nil {
		t.Fatal(err)
	} else if iv, ok := v.Int(); !ok || iv != 42 {
		t.Fatalf("LoadReader binary result = %v, want 42", v)
	}
	if res, err := s.DoBytes("=db", binBuf.Bytes()); err != nil {
		t.Fatal(err)
	} else if iv, ok := res[0].Int(); !ok || iv != 42 {
		t.Fatalf("DoBytes result = %v, want 42", res)
	}

	// CloseValue
	closedFlag := false
	cTbl, err := s.NewTable(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	cMT, err := s.NewTable(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	cFn, err := s.NewFunc1("__close", func(_ *moelua.State, _ []moelua.Value) (moelua.Value, error) {
		closedFlag = true
		return moelua.Nil(), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = cMT.SetString("__close", cFn)
	_ = cTbl.SetMetatable(cMT)
	if err := s.CloseValue(cTbl.Value(), moelua.Nil()); err != nil || !closedFlag {
		t.Fatalf("CloseValue = (err=%v closed=%v)", err, closedFlag)
	}

	// Thread inspection & MainThread / CurrentThread / Yield / Call / CheckStack / HostHook / GetFuncParam
	mt := s.MainThread()
	cur, isMain := s.CurrentThread()
	if mt.IsZero() || cur != mt || !isMain {
		t.Fatalf("MainThread/CurrentThread mismatch: mt=%v cur=%v isMain=%v", mt, cur, isMain)
	}
	if !mt.CheckStack(32) || mt.IsYieldable() {
		t.Fatalf("MainThread CheckStack/IsYieldable unexpected")
	}
	mt.SetHostHook(func(_ *moelua.State, _ moelua.HookEvent, _ int) error { return nil }, moelua.HookMaskCall, 0)
	if hfn, mask, _ := mt.HostHook(); hfn == nil || mask != moelua.HookMaskCall {
		t.Fatalf("Thread.HostHook = (%v, %v)", hfn != nil, mask)
	}
	mt.ClearHostHook()

	th, err := s.NewThread()
	if err != nil {
		t.Fatal(err)
	}
	yFn, err := s.NewFunc("do_yield", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return st.Yield(args...)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetGlobal("do_yield", yFn); err != nil {
		t.Fatal(err)
	}
	coroFn, err := s.LoadString("=co_inspect", `
		return function(param_a)
			local loc_b = param_a + 1
			do_yield(loc_b)
			return loc_b
		end
	`, moelua.LoadModeText)
	if err != nil {
		t.Fatal(err)
	}
	entryFn, err := s.Call1(coroFn)
	if err != nil {
		t.Fatal(err)
	}
	if pname, ok := s.GetFuncParam(entryFn, 1); !ok || pname != "param_a" {
		t.Fatalf("GetFuncParam = (%q, %v)", pname, ok)
	}
	if err := th.Start(entryFn); err != nil {
		t.Fatal(err)
	}
	resY, stY, err := th.Resume(moelua.Int(9))
	if err != nil || stY != moelua.ThreadSuspended || len(resY) != 1 {
		t.Fatalf("Resume yield = (%v, %v, %v)", resY, stY, err)
	}
	if !th.HasStack(1) || th.StackDepth() < 2 {
		t.Fatalf("Thread HasStack/StackDepth unexpected: depth=%d", th.StackDepth())
	}
	if di, ok, err := th.GetStackInfo(1, "Sl"); err != nil || !ok || di.What != "Lua" {
		t.Fatalf("Thread.GetStackInfo = (%+v, %v, %v)", di, ok, err)
	}
	if nm, val, ok := th.GetLocal(1, 2); !ok || nm != "loc_b" {
		t.Fatalf("Thread.GetLocal = (%q, %v, %v)", nm, val, ok)
	}
	if nm, ok := th.SetLocal(1, 2, moelua.Int(55)); !ok || nm != "loc_b" {
		t.Fatalf("Thread.SetLocal = (%q, %v)", nm, ok)
	}
	resDone, stDone, err := th.Resume()
	if err != nil || stDone != moelua.ThreadDead {
		t.Fatalf("Resume final = (%v, %v, %v)", resDone, stDone, err)
	}
	if iv, ok := resDone[0].Int(); !ok || iv != 55 {
		t.Fatalf("Resume final value = %v, want 55", resDone[0])
	}
	if err := th.Close(); err != nil {
		t.Fatal(err)
	}
	// Call directly on reset thread + State.HasStack / State.StackDepth
	depthFn, err := s.NewFunc1("check_depth", func(st *moelua.State, _ []moelua.Value) (moelua.Value, error) {
		if !st.HasStack(0) || st.StackDepth() < 1 {
			return moelua.Nil(), errors.New("expected active stack")
		}
		return moelua.Int(int64(st.StackDepth())), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if cr, err := th.Call(depthFn); err != nil || len(cr) != 1 {
		t.Fatalf("Thread.Call = (%v, %v)", cr, err)
	}

	// Cross-thread Thread.Call marks the calling coroutine as "normal" so the callee
	// thread cannot close the active caller coroutine while its Go callback is live.
	thB, err := s.NewThread()
	if err != nil {
		t.Fatal(err)
	}
	pinB := s.Pin(thB.Value())
	defer pinB.Release()
	if err := s.RegisterFunc("call_on_b", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return thB.Call(args[0], args[1:]...)
	}); err != nil {
		t.Fatal(err)
	}
	// Cross-thread Thread.Call marks the calling coroutine as "normal" AND keeps it
	// rooted across GC triggered inside the callee thread, even if Lua drops all references
	// to the caller coroutine before collection.
	normalCheck, err := s.DoString(`
		local coA
		coA = coroutine.create(function()
			local alive = "caller_alive"
			local st, closeOk, closeErr = call_on_b(function(target)
				local st = coroutine.status(target)
				local ok, err = pcall(coroutine.close, target)
				-- Drop all references to coA and run full GC twice while coA is still active.
				coA = nil
				target = nil
				collectgarbage("collect")
				collectgarbage("collect")
				return st, ok, err
			end, coA)
			return st, closeOk, closeErr, alive
		end)
		local ok, st, closeOk, closeErr, alive = coroutine.resume(coA)
		assert(ok, "coA resume failed: " .. tostring(st))
		return st, closeOk, closeErr, alive
	`)
	if err != nil || len(normalCheck) != 4 {
		t.Fatalf("cross-thread CallInThread normal+GC check failed: res=%v err=%v", normalCheck, err)
	}
	if s.FormatValue(normalCheck[0]) != "normal" || normalCheck[1].ToBool() ||
		!strings.Contains(s.FormatValue(normalCheck[2]), "normal") || s.FormatValue(normalCheck[3]) != "caller_alive" {
		t.Fatalf("expected caller status='normal', close rejected, and alive across GC, got (%v, %v, %v, %v)",
			normalCheck[0], normalCheck[1], normalCheck[2], normalCheck[3])
	}

	// Cover Value predicates (IsFalse/IsFloat/IsNumber/IsUserdata), Table.Len,
	// State.CheckStackMsg, Thread.ErrKind, and (*LuaError).Error/Unwrap explicitly.
	if !moelua.Bool(false).IsFalse() || moelua.Bool(true).IsFalse() || moelua.Nil().IsFalse() {
		t.Fatal("Value.IsFalse mismatch")
	}
	if !moelua.Float(2.5).IsFloat() || moelua.Int(2).IsFloat() {
		t.Fatal("Value.IsFloat mismatch")
	}
	if !moelua.Int(2).IsNumber() || !moelua.Float(2.5).IsNumber() || moelua.Bool(true).IsNumber() {
		t.Fatal("Value.IsNumber mismatch")
	}
	udCheck, err := s.NewUserdata("ud_payload")
	if err != nil || !udCheck.IsUserdata() || moelua.Nil().IsUserdata() {
		t.Fatalf("Value.IsUserdata mismatch: err=%v", err)
	}
	lenTbl, err := s.NewTable(3, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 3; i++ {
		if err := lenTbl.SetInt(i, moelua.Int(i*10)); err != nil {
			t.Fatal(err)
		}
	}
	if got := lenTbl.Len(); got != 3 {
		t.Fatalf("Table.Len() = %d, want 3", got)
	}
	if err := s.CheckStackMsg(16, "small"); err != nil {
		t.Fatalf("CheckStackMsg(16): %v", err)
	}
	if err := s.CheckStackMsg(10_000_000, "too deep"); err == nil || !strings.Contains(err.Error(), "stack overflow (too deep)") {
		t.Fatalf("CheckStackMsg overflow = %v", err)
	}
	if err := s.CheckStackMsg(10_000_000, ""); err == nil || err.Error() != "stack overflow" {
		t.Fatalf("CheckStackMsg empty msg = %v", err)
	}

	// Thread.ErrKind: ErrOK -> ErrYield -> ErrRun -> ErrOK after Close().
	errCoRes, err := s.DoString(`return function() coroutine.yield(1); error("co_boom", 0) end`)
	if err != nil {
		t.Fatal(err)
	}
	errCo, err := s.NewThread(errCoRes[0])
	if err != nil {
		t.Fatal(err)
	}
	pinErrCo := s.Pin(errCo.Value())
	defer pinErrCo.Release()
	if got := errCo.ErrKind(); got != moelua.ErrOK {
		t.Fatalf("fresh Thread.ErrKind() = %v, want ErrOK", got)
	}
	if _, st, rerr := errCo.Resume(); rerr != nil || st != moelua.ThreadSuspended || errCo.ErrKind() != moelua.ErrYield {
		t.Fatalf("yielded Thread.ErrKind() = %v (st=%v, err=%v), want ErrYield", errCo.ErrKind(), st, rerr)
	}
	_, _, rerr := errCo.Resume()
	var le *moelua.LuaError
	if !errors.As(rerr, &le) {
		t.Fatalf("expected *moelua.LuaError from errored coroutine, got %T: %v", rerr, rerr)
	}
	if got := errCo.ErrKind(); got != moelua.ErrRun {
		t.Fatalf("errored Thread.ErrKind() = %v, want ErrRun", got)
	}
	if le.Error() != "co_boom" {
		t.Fatalf("LuaError.Error() = %q, want co_boom", le.Error())
	}
	if le.Unwrap() != nil {
		t.Fatalf("ErrRun LuaError.Unwrap() = %v, want nil", le.Unwrap())
	}
	if err := errCo.Close(); err == nil {
		t.Fatal("expected Close() on errored thread to return error")
	}
	if got := errCo.ErrKind(); got != moelua.ErrOK {
		t.Fatalf("reset Thread.ErrKind() = %v, want ErrOK", got)
	}
}

// TestAtPanicLuaDThrowSemantics verifies PUC-Rio ldo.c:133-138 (luaD_throw) panic behavior
// across unprotected throwing host APIs, top-level <close> execution, error replacement,
// Thread.ErrKind status, ErrMem, re-entrancy protection, and non-triggering status APIs.
func TestAtPanicLuaDThrowSemantics(t *testing.T) {
	// 1. Unprotected RaiseError / RaiseValue / ArgError / CheckStackMsg trigger AtPanic with ErrRun.
	t.Run("unprotected_throwing_apis", func(t *testing.T) {
		cases := []struct {
			name string
			fn   func(s *moelua.State) error
			want string
		}{
			{"RaiseError", func(s *moelua.State) error { return s.RaiseError("hi") }, "hi"},
			{"RaiseValue", func(s *moelua.State) error {
				v, _ := s.String("val_boom")
				return s.RaiseValue(v)
			}, "val_boom"},
			{"ArgError", func(s *moelua.State) error { return s.ArgError(4, "string expected, got no value") }, "bad argument #4 (string expected, got no value)"},
			{"CheckStackMsg", func(s *moelua.State) error { return s.CheckStackMsg(10_000_000, "XX") }, "stack overflow (XX)"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				s := moelua.New()
				defer s.Close()
				var gotMsg string
				var gotKind moelua.ErrorKind
				calls := 0
				s.AtPanic(func(st *moelua.State, err error) {
					calls++
					gotMsg = err.Error()
					gotKind = st.MainThread().ErrKind()
				})
				_ = tc.fn(s)
				if calls != 1 || gotMsg != tc.want || gotKind != moelua.ErrRun {
					t.Fatalf("AtPanic calls=%d msg=%q kind=%v, want 1 / %q / ErrRun", calls, gotMsg, gotKind, tc.want)
				}
			})
		}
	})

	// 2. Unprotected ErrMem on NewTable / NewUserdataBytes / Buffer triggers AtPanic with ErrMem.
	t.Run("unprotected_errmem_status", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		var gotErr error
		var gotKind moelua.ErrorKind
		calls := 0
		s.AtPanic(func(st *moelua.State, err error) {
			calls++
			gotErr = err
			gotKind = st.MainThread().ErrKind()
		})
		s.SetAllocHook(func(_, _ int64) bool { return false })
		_, _ = s.NewTable(0, 0)
		s.SetAllocHook(nil)
		var le *moelua.LuaError
		if calls != 1 || !errors.As(gotErr, &le) || le.Kind != moelua.ErrMem || gotKind != moelua.ErrMem {
			t.Fatalf("NewTable ErrMem AtPanic: calls=%d err=%v kind=%v", calls, gotErr, gotKind)
		}
		if le.Error() != "not enough memory" || le.Unwrap() != nil {
			t.Fatalf("ErrMem LuaError Error=%q Unwrap=%v", le.Error(), le.Unwrap())
		}

		calls = 0
		gotErr = nil
		gotKind = moelua.ErrOK
		s.SetAllocHook(func(_, _ int64) bool { return false })
		_, _, _ = s.NewUserdataBytes(64)
		s.SetAllocHook(nil)
		if calls != 1 || !errors.As(gotErr, &le) || le.Kind != moelua.ErrMem || gotKind != moelua.ErrMem {
			t.Fatalf("NewUserdataBytes ErrMem AtPanic: calls=%d err=%v kind=%v", calls, gotErr, gotKind)
		}

		calls = 0
		gotErr = nil
		gotKind = moelua.ErrOK
		buf, err := s.NewBuffer()
		if err != nil {
			t.Fatal(err)
		}
		defer buf.Close()
		s.SetAllocHook(func(_, _ int64) bool { return false })
		_, _ = buf.WriteString(strings.Repeat("x", 2048))
		s.SetAllocHook(nil)
		if calls != 1 || !errors.As(gotErr, &le) || le.Kind != moelua.ErrMem || gotKind != moelua.ErrMem {
			t.Fatalf("Buffer.WriteString ErrMem AtPanic: calls=%d err=%v kind=%v", calls, gotErr, gotKind)
		}
	})

	// 3. Top-level ToClose runs __close BEFORE AtPanic (matching testes/api.lua:459-472).
	t.Run("toclose_runs_before_atpanic", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		mtRes, err := s.DoString(`return { __close = function() Y = "ho" end }`)
		if err != nil {
			t.Fatal(err)
		}
		mt, ok := s.TableOf(mtRes[0])
		if !ok {
			t.Fatal("expected metatable")
		}
		tbl, err := s.NewTable(0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := tbl.SetMetatable(mt); err != nil {
			t.Fatal(err)
		}
		if err := s.ToClose(1, tbl.Value()); err != nil {
			t.Fatal(err)
		}
		var combined string
		s.AtPanic(func(st *moelua.State, perr error) {
			yVal, gerr := st.GetGlobal("Y")
			if gerr != nil {
				t.Errorf("GetGlobal(Y) in AtPanic: %v", gerr)
				return
			}
			ys, _ := st.ToString(yVal)
			combined = perr.Error() + ys
		})
		_ = s.RaiseError("hi")
		if combined != "hiho" {
			t.Fatalf("AtPanic after ToClose = %q, want %q", combined, "hiho")
		}
	})

	// 4. Error raised inside top-level __close replaces error delivered to AtPanic.
	t.Run("toclose_error_replaces_panic_error", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		mtRes, err := s.DoString(`return { __close = function() error("close_override", 0) end }`)
		if err != nil {
			t.Fatal(err)
		}
		mt, _ := s.TableOf(mtRes[0])
		tbl, _ := s.NewTable(0, 0)
		_ = tbl.SetMetatable(mt)
		if err := s.ToClose(1, tbl.Value()); err != nil {
			t.Fatal(err)
		}
		var gotMsg string
		var gotKind moelua.ErrorKind
		s.AtPanic(func(st *moelua.State, perr error) {
			gotMsg = perr.Error()
			gotKind = st.MainThread().ErrKind()
		})
		_ = s.RaiseError("orig")
		if gotMsg != "close_override" || gotKind != moelua.ErrRun {
			t.Fatalf("AtPanic got (%q, %v), want (%q, ErrRun)", gotMsg, gotKind, "close_override")
		}
	})

	// 5. Re-entrancy guard: error triggered inside AtPanic does not recurse into AtPanic.
	t.Run("reentrancy_guard", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		calls := 0
		s.AtPanic(func(st *moelua.State, _ error) {
			calls++
			_ = st.RaiseError("nested_panic_err")
		})
		_ = s.RaiseError("outer")
		if calls != 1 {
			t.Fatalf("AtPanic re-entered: calls=%d, want 1", calls)
		}
	})

	// 6. Status-returning APIs and cross-thread calls inside pcall do NOT trigger AtPanic.
	t.Run("protected_and_status_apis_do_not_panic", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		calls := 0
		s.AtPanic(func(_ *moelua.State, _ error) { calls++ })

		if _, err := s.LoadString("=(bad)", "if then"); err == nil {
			t.Fatal("expected syntax error")
		}
		boomFn, err := s.LoadString("=(boom)", `error("boom", 0)`)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ProtectedCall(boomFn, moelua.Nil()); err == nil {
			t.Fatal("expected ProtectedCall error")
		}
		if _, err := s.PCallCont(boomFn, moelua.Nil(), nil, nil); err == nil {
			t.Fatal("expected PCallCont error")
		}
		co, err := s.NewThread(boomFn)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := co.Resume(); err == nil {
			t.Fatal("expected Resume error")
		}
		// Cross-thread Call inside pcall must NOT fire AtPanic.
		thB, err := s.NewThread()
		if err != nil {
			t.Fatal(err)
		}
		pinB := s.Pin(thB.Value())
		defer pinB.Release()
		if err := s.RegisterFunc("call_b_boom", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			return thB.Call(boomFn)
		}); err != nil {
			t.Fatal(err)
		}
		res, err := s.DoString(`local ok, err = pcall(call_b_boom); return ok, err`)
		if err != nil || res[0].ToBool() {
			t.Fatalf("pcall(call_b_boom) = (%v, %v)", res, err)
		}
		if calls != 0 {
			t.Fatalf("AtPanic unexpectedly fired %d times on protected/status APIs", calls)
		}
	})

	// 7. Single-boundary guarantee: metamethod-invoking APIs (Len, CallMeta, ToStringMeta),
	// GSub, and Thread.Call fire AtPanic EXACTLY ONCE even when AtPanic returns normally.
	t.Run("fires_exactly_once_on_metamethod_and_buffer_apis", func(t *testing.T) {
		s := moelua.New()
		defer s.Close()
		objRes, err := s.DoString(`
			return setmetatable({}, {
				__len = function() error("len_boom", 0) end,
				__tostring = function() error("tostr_boom", 0) end,
				__custom = function() error("meta_boom", 0) end,
			})
		`)
		if err != nil {
			t.Fatal(err)
		}
		obj := objRes[0]
		pinObj := s.Pin(obj)
		defer pinObj.Release()
		boomFn, err := s.LoadString("=(th_boom)", `error("th_boom", 0)`)
		if err != nil {
			t.Fatal(err)
		}
		pinBoom := s.Pin(boomFn)
		defer pinBoom.Release()
		thB, err := s.NewThread()
		if err != nil {
			t.Fatal(err)
		}
		pinB := s.Pin(thB.Value())
		defer pinB.Release()

		calls := 0
		var lastMsg string
		s.AtPanic(func(_ *moelua.State, perr error) {
			calls++
			lastMsg = perr.Error()
		})

		_, _ = s.Len(obj)
		if calls != 1 || lastMsg != "len_boom" {
			t.Fatalf("Len AtPanic: calls=%d msg=%q, want 1 / len_boom", calls, lastMsg)
		}

		calls = 0
		_, _, _ = s.CallMeta(obj, "__custom")
		if calls != 1 || lastMsg != "meta_boom" {
			t.Fatalf("CallMeta AtPanic: calls=%d msg=%q, want 1 / meta_boom", calls, lastMsg)
		}

		calls = 0
		_, _ = s.ToStringMeta(obj)
		if calls != 1 || lastMsg != "tostr_boom" {
			t.Fatalf("ToStringMeta AtPanic: calls=%d msg=%q, want 1 / tostr_boom", calls, lastMsg)
		}

		calls = 0
		s.SetAllocHook(func(_, _ int64) bool { return false })
		_, _ = s.GSub(strings.Repeat("a", 2048), "a", "bb")
		s.SetAllocHook(nil)
		if calls != 1 || lastMsg != "not enough memory" {
			t.Fatalf("GSub ErrMem AtPanic: calls=%d msg=%q, want 1 / not enough memory", calls, lastMsg)
		}

		calls = 0
		_, _ = thB.Call(boomFn)
		if calls != 1 || lastMsg != "th_boom" || thB.ErrKind() != moelua.ErrRun {
			t.Fatalf("Thread.Call AtPanic: calls=%d msg=%q thB.ErrKind=%v", calls, lastMsg, thB.ErrKind())
		}
	})
}

// TestCallInThreadStatusGuards verifies Thread.Call enforces the Lua 5.5 lua_status contract:
// cross-thread calls require a target thread in status ThreadOK with zero active frames.
func TestCallInThreadStatusGuards(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	idFn, err := s.LoadString("=(id)", `return 42`)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Suspended coroutine must be rejected.
	yieldFn, err := s.LoadString("=(y)", `coroutine.yield(1); return 2`)
	if err != nil {
		t.Fatal(err)
	}
	coSusp, err := s.NewThread(yieldFn)
	if err != nil {
		t.Fatal(err)
	}
	pinSusp := s.Pin(coSusp.Value())
	defer pinSusp.Release()
	if _, st, err := coSusp.Resume(); err != nil || st != moelua.ThreadSuspended {
		t.Fatalf("resume suspended: st=%v err=%v", st, err)
	}
	if _, err := coSusp.Call(idFn); err == nil {
		t.Fatal("expected Thread.Call on suspended thread to fail")
	}

	// 2. Dead coroutine (after normal exit) must be rejected, then succeed after Close().
	if _, st, err := coSusp.Resume(); err != nil || st != moelua.ThreadDead {
		t.Fatalf("finish coSusp: st=%v err=%v", st, err)
	}
	if _, err := coSusp.Call(idFn); err == nil {
		t.Fatal("expected Thread.Call on dead thread to fail")
	}
	if err := coSusp.Close(); err != nil {
		t.Fatalf("Close dead thread: %v", err)
	}
	if res, err := coSusp.Call(idFn); err != nil || len(res) != 1 {
		t.Fatalf("Thread.Call after Close() failed: res=%v err=%v", res, err)
	}

	// 3. Active ThreadNormal caller must be rejected from re-entry.
	thB, err := s.NewThread()
	if err != nil {
		t.Fatal(err)
	}
	pinB := s.Pin(thB.Value())
	defer pinB.Release()
	if err := s.RegisterFunc("reenter_caller", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		callerTh, ok := st.ThreadOf(args[0])
		if !ok {
			return nil, st.RaiseError("thread expected")
		}
		cb, err := st.NewFunc("on_b", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			_, cerr := callerTh.Call(idFn)
			if cerr == nil {
				return []moelua.Value{moelua.Bool(false)}, nil
			}
			sv, _ := st.String(cerr.Error())
			return []moelua.Value{moelua.Bool(true), sv}, nil
		})
		if err != nil {
			return nil, err
		}
		return thB.Call(cb)
	}); err != nil {
		t.Fatal(err)
	}
	reRes, err := s.DoString(`
		local co
		co = coroutine.create(function() return reenter_caller(co) end)
		local ok, rejected, msg = coroutine.resume(co)
		assert(ok, tostring(rejected))
		return rejected, msg
	`)
	if err != nil || len(reRes) != 2 || !reRes[0].ToBool() || !strings.Contains(s.FormatValue(reRes[1]), "normal") {
		t.Fatalf("expected ThreadNormal re-entry rejected, got res=%v err=%v", reRes, err)
	}
}

// TestLuaErrorMaterialization verifies *LuaError.Error() never leaks raw "string: 0x..."
// from RaiseValue, ToClose, or nested CallCont/PCallCont inside Go callbacks.
func TestLuaErrorMaterialization(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// 1. RaiseValue
	sv, err := s.String("raw_raise_val")
	if err != nil {
		t.Fatal(err)
	}
	if rerr := s.RaiseValue(sv); rerr == nil || rerr.Error() != "raw_raise_val" {
		t.Fatalf("RaiseValue.Error() = %q, want %q", rerr, "raw_raise_val")
	}

	// 2. ToClose non-closable value
	if cerr := s.ToClose(1, moelua.Int(1)); cerr == nil || !strings.Contains(cerr.Error(), "non-closable value") || strings.HasPrefix(cerr.Error(), "string: 0x") {
		t.Fatalf("ToClose.Error() = %q, want materialized non-closable message", cerr)
	}

	// 3. CallCont and PCallCont inside a Go callback (s.nesting >= 1)
	boomFn, err := s.LoadString("=(cont_boom)", `error("cont_boom", 0)`)
	if err != nil {
		t.Fatal(err)
	}
	var callContMsg, pcallContMsg string
	if err := s.RegisterFunc("check_nested_cont", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		if _, err := st.CallCont(boomFn, nil, nil); err != nil {
			callContMsg = err.Error()
		}
		if _, err := st.PCallCont(boomFn, moelua.Nil(), nil, nil); err != nil {
			pcallContMsg = err.Error()
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DoString(`check_nested_cont()`); err != nil {
		t.Fatal(err)
	}
	if callContMsg != "cont_boom" || pcallContMsg != "cont_boom" {
		t.Fatalf("nested cont error materialization failed: CallCont=%q PCallCont=%q", callContMsg, pcallContMsg)
	}
}

// TestPublicAPIZeroAllocHotPaths verifies that hot root-package Go 1.27 host operations
// sustain 0 B/op, 0 allocs/op.
func TestPublicAPIZeroAllocHotPaths(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	// 1. Call1 into Lua closure: 0 allocs.
	addFn, err := s.DoString(`return function(a, b) return a + b end`)
	if err != nil {
		t.Fatal(err)
	}
	fn := addFn[0]
	if allocs := testing.AllocsPerRun(100, func() {
		v, err := s.Call1(fn, moelua.Int(3), moelua.Int(4))
		if err != nil {
			t.Fatal(err)
		}
		if iv, ok := v.Int(); !ok || iv != 7 {
			t.Fatalf("got %v", v)
		}
	}); allocs != 0 {
		t.Fatalf("Call1 allocated %.1f allocs/run, want 0", allocs)
	}

	// 2. Lua -> GoFunc1 callback: 0 allocs per Lua call.
	if err := s.RegisterFunc1("host_inc", func(_ *moelua.State, args []moelua.Value) (moelua.Value, error) {
		iv, _ := args[0].Int()
		return moelua.Int(iv + 1), nil
	}); err != nil {
		t.Fatal(err)
	}
	loopFnRes, err := s.DoString(`return function() local x = 0; for i = 1, 1000 do x = host_inc(x) end; return x end`)
	if err != nil {
		t.Fatal(err)
	}
	loopFn := loopFnRes[0]
	if _, err := s.Call1(loopFn); err != nil {
		t.Fatal(err)
	}
	if allocs := testing.AllocsPerRun(20, func() {
		v, err := s.Call1(loopFn)
		if err != nil {
			t.Fatal(err)
		}
		if iv, ok := v.Int(); !ok || iv != 1000 {
			t.Fatalf("got %v", v)
		}
	}); allocs != 0 {
		t.Fatalf("Lua->GoFunc1 1000x loop allocated %.1f allocs/run, want 0", allocs)
	}

	// 3. Userdata[[]byte] and TestUserdata[[]byte] zero-alloc Arena slice view.
	mt, _, err := s.NewMetatable("ZeroAllocBytes")
	if err != nil {
		t.Fatal(err)
	}
	ud, rawBytes, err := s.NewUserdataBytes(16)
	if err != nil {
		t.Fatal(err)
	}
	copy(rawBytes, "0123456789abcdef")
	if err := s.SetMetatable(ud, mt); err != nil {
		t.Fatal(err)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		b1, ok1 := s.Userdata[[]byte](ud)
		b2, ok2 := s.TestUserdata[[]byte](ud, "ZeroAllocBytes")
		if !ok1 || !ok2 || len(b1) != 16 || len(b2) != 16 {
			t.Fatalf("unexpected userdata bytes")
		}
	}); allocs != 0 {
		t.Fatalf("Userdata[[]byte]/TestUserdata[[]byte] allocated %.1f allocs/run, want 0", allocs)
	}

	// 4. Value-type Globals/Registry/MainThread/CurrentThread/Pin: 0 allocs.
	if allocs := testing.AllocsPerRun(100, func() {
		g := s.Globals()
		r := s.Registry()
		m := s.MainThread()
		c, isMain := s.CurrentThread()
		h := s.Pin(ud)
		_ = h.Value()
		h.Release()
		if g.IsZero() || r.IsZero() || m.IsZero() || c != m || !isMain {
			t.Fatal("unexpected zero handle")
		}
	}); allocs != 0 {
		t.Fatalf("value-type Table/Thread/Handle allocated %.1f allocs/run, want 0", allocs)
	}
}

func BenchmarkPublicNewNoEnvParallel(b *testing.B) {
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			s := moelua.New(moelua.WithNoEnv())
			s.Close()
		}
	})
}

func BenchmarkPublicTemplateCloneParallel(b *testing.B) {
	tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
		return s.RegisterFunc1("ping", func(_ *moelua.State, args []moelua.Value) (moelua.Value, error) {
			return args[0], nil
		})
	}, moelua.WithLibs(moelua.LibSafe), moelua.WithNoEnv())
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			s := tmpl.NewState(moelua.WithNoEnv())
			if _, err := s.DoString(`return ping(42)`); err != nil {
				b.Fatal(err)
			}
			s.Close()
		}
	})
}

func BenchmarkPublicCall1ZeroAlloc(b *testing.B) {
	s := moelua.New()
	defer s.Close()
	res, err := s.DoString(`return function(a, b) return a + b end`)
	if err != nil {
		b.Fatal(err)
	}
	fn := res[0]
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		v, err := s.Call1(fn, moelua.Int(10), moelua.Int(32))
		if err != nil {
			b.Fatal(err)
		}
		if iv, _ := v.Int(); iv != 42 {
			b.Fatalf("got %d", iv)
		}
	}
}

func BenchmarkPublicLuaCallGoFunc1ZeroAlloc(b *testing.B) {
	s := moelua.New()
	defer s.Close()
	if err := s.RegisterFunc1("inc", func(_ *moelua.State, args []moelua.Value) (moelua.Value, error) {
		iv, _ := args[0].Int()
		return moelua.Int(iv + 1), nil
	}); err != nil {
		b.Fatal(err)
	}
	res, err := s.DoString(`return function(n) local x = 0; for i = 1, n do x = inc(x) end; return x end`)
	if err != nil {
		b.Fatal(err)
	}
	fn := res[0]
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		v, err := s.Call1(fn, moelua.Int(1000))
		if err != nil {
			b.Fatal(err)
		}
		if iv, _ := v.Int(); iv != 1000 {
			b.Fatalf("got %d", iv)
		}
	}
}

func BenchmarkPublicUserdataBytesZeroAlloc(b *testing.B) {
	s := moelua.New()
	defer s.Close()
	ud, _, err := s.NewUserdataBytes(64)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		raw, ok := s.Userdata[[]byte](ud)
		if !ok || len(raw) != 64 {
			b.Fatal("unexpected userdata")
		}
	}
}
