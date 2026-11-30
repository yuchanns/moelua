//go:build cgo && !nocext

package cext

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/yuchanns/moelua/vm"
)

const (
	luaPOF    = "luaopen_"
	luaIGMark = "-"
)

func enableVM(raw *vm.State) error {
	// Install stateless package hooks without eagerly attaching a bridge, so calling
	// cext.Enable during moelua.NewTemplate setup clones cleanly into isolated States.
	return installPackageHooks(raw)
}

func loadLibVM(raw *vm.State, path, sym string) (vm.Value, error) {
	b := getOrCreateBridge(raw)
	v, errMsg, _ := b.lookForFunc(path, sym)
	if errMsg != "" {
		return vm.NilValue(), fmt.Errorf("%s", errMsg)
	}
	return v, nil
}

func preloadLibVM(raw *vm.State, modname, path, sym string) error {
	if sym == "" {
		sym = luaPOF + strings.ReplaceAll(modname, ".", "_")
	}
	// Stateless loader resolves the calling State's bridge dynamically so templates
	// cloned after PreloadLib stay isolated per State.
	loader, err := raw.TryAllocNative(&vm.NativeFunc{
		Name:        "cext_preload_" + modname,
		Collectable: true,
		Fn: func(s *vm.State, args []vm.Value) ([]vm.Value, error) {
			b := getOrCreateBridge(s)
			fn, errMsg, _ := b.lookForFunc(path, sym)
			if errMsg != "" {
				return nil, fmt.Errorf("error loading module '%s' from file '%s':\n\t%s", modname, path, errMsg)
			}
			return s.Call(fn, args...)
		},
	})
	if err != nil {
		return err
	}
	pt := raw.PreloadTable()
	if pt == nil {
		return fmt.Errorf("cext: package library is not opened")
	}
	mark := raw.PinTempMark()
	defer raw.UnpinTemp(mark)
	raw.PinTemp(loader)
	ls, err := raw.TryIntern(modname)
	if err != nil {
		return err
	}
	raw.PinTemp(vm.StringValue(ls))
	pt.RawSetStr(raw, ls, loader)
	return raw.ConsumeMemErr()
}

func findPackageTable(s *vm.State) *vm.Table {
	pkgVal := s.Registry().RawGetStr(s, s.Intern("_LOADED"))
	if pkgVal.IsTable() {
		if pv := s.AsTable(pkgVal).RawGetStr(s, s.Intern("package")); pv.IsTable() {
			return s.AsTable(pv)
		}
	}
	if gv := s.GetGlobal("package"); gv.IsTable() {
		return s.AsTable(gv)
	}
	return nil
}

func installPackageHooks(s *vm.State) error {
	return installPackageHooksOnTable(s, findPackageTable(s))
}

func installPackageHooksOnTable(s *vm.State, pkg *vm.Table) error {
	if pkg == nil {
		return nil
	}

	// On Windows, adjust default Unix cpath placeholder to standard .dll search path if unmodified.
	if runtime.GOOS == "windows" {
		if cv := pkg.RawGetStr(s, s.Intern("cpath")); cv.IsString() && s.AsString(cv).Str() == "./?.so;/usr/local/lib/lua/5.5/?.so" {
			ls, err := s.TryIntern(`.\?.dll;.\loadall.dll`)
			if err == nil {
				pkg.RawSetStr(s, s.Intern("cpath"), vm.StringValue(ls))
			}
		}
	}

	// Replace package.loadlib with a stateless C extension loader that resolves the
	// active State's bridge dynamically (safe across moelua.Template.Clone).
	loadlibFn, err := s.TryAllocNative(&vm.NativeFunc{
		Name:        "loadlib",
		Collectable: true,
		Fn: func(raw *vm.State, args []vm.Value) ([]vm.Value, error) {
			return getOrCreateBridge(raw).nativeLoadLib(raw, args)
		},
	})
	if err != nil {
		return err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(loadlibFn)
	pkg.RawSetStr(s, s.Intern("loadlib"), loadlibFn)
	if err := s.ConsumeMemErr(); err != nil {
		return err
	}

	// Replace the stub searcher_c in package.searchers and ensure searcher_croot follows it.
	sv := pkg.RawGetStr(s, s.Intern("searchers"))
	if !sv.IsTable() {
		return nil
	}
	searchers := s.AsTable(sv)

	searcherC, err := s.TryAllocNative(&vm.NativeFunc{
		Name:        "cext_searcher_c",
		Collectable: true,
		Fn: func(raw *vm.State, args []vm.Value) ([]vm.Value, error) {
			curPkg := findPackageTable(raw)
			if curPkg == nil {
				return nil, fmt.Errorf("cext: package library is not opened")
			}
			return getOrCreateBridge(raw).nativeSearcherC(raw, curPkg, args)
		},
	})
	if err != nil {
		return err
	}
	s.PinTemp(searcherC)

	searcherCroot, err := s.TryAllocNative(&vm.NativeFunc{
		Name:        "cext_searcher_croot",
		Collectable: true,
		Fn: func(raw *vm.State, args []vm.Value) ([]vm.Value, error) {
			curPkg := findPackageTable(raw)
			if curPkg == nil {
				return nil, fmt.Errorf("cext: package library is not opened")
			}
			return getOrCreateBridge(raw).nativeSearcherCroot(raw, curPkg, args)
		},
	})
	if err != nil {
		return err
	}
	s.PinTemp(searcherCroot)

	n := searchers.Len(s)
	replacedC := false
	hasCroot := false
	for i := int64(1); i <= n; i++ {
		v := searchers.RawGetInt(s, i)
		if !v.IsNative() {
			continue
		}
		nf := s.AsNative(v)
		if nf == nil {
			continue
		}
		if nf.Name == "searcher_c" || nf.Name == "cext_searcher_c" {
			searchers.RawSetInt(s, i, searcherC)
			replacedC = true
		} else if nf.Name == "cext_searcher_croot" {
			searchers.RawSetInt(s, i, searcherCroot)
			hasCroot = true
		}
	}
	if !replacedC {
		n++
		searchers.RawSetInt(s, n, searcherC)
	}
	if !hasCroot {
		n++
		searchers.RawSetInt(s, n, searcherCroot)
	}
	return s.ConsumeMemErr()
}

// lookForFunc mirrors PUC-Rio loadlib.c:lookforfunc.
// where is "" on success, "open" on dlopen/LoadLibrary failure, or "init" on missing symbol.
func (b *bridge) lookForFunc(path, sym string) (vm.Value, string, string) {
	wantGlobal := strings.HasPrefix(sym, "*")
	lib := b.libs[path]
	if lib == nil || (wantGlobal && !lib.global) {
		h, err := openDynamicLib(path, wantGlobal)
		if err != nil {
			return vm.NilValue(), err.Error(), "open"
		}
		if lib == nil {
			lib = &loadedLib{handle: h, global: wantGlobal}
			b.libs[path] = lib
			b.libOrder = append(b.libOrder, path)
		} else {
			// Upgraded local handle to global; release redundant refcount cleanly on close.
			_ = closeDynamicLib(lib.handle)
			lib.handle = h
			lib.global = true
		}
	}
	if wantGlobal {
		return vm.TrueValue(), "", ""
	}
	fnPtr, err := lookupDynamicSym(lib.handle, sym)
	if err != nil || fnPtr == 0 {
		msg := "symbol not found"
		if err != nil {
			msg = err.Error()
		}
		return vm.NilValue(), msg, "init"
	}
	fnVal, err := b.wrapCClosure(fnPtr, sym, nil)
	if err != nil {
		return vm.NilValue(), err.Error(), "init"
	}
	return fnVal, "", ""
}

// loadFunc mirrors PUC-Rio loadlib.c:loadfunc (including hyphen ignore-mark X-Y fallback).
func (b *bridge) loadFunc(filename, modname string) (vm.Value, string, string) {
	mod := strings.ReplaceAll(modname, ".", "_")
	if before, after, hasMark := strings.Cut(mod, luaIGMark); hasMark {
		v, errMsg, where := b.lookForFunc(filename, luaPOF+before)
		if where != "init" {
			return v, errMsg, where
		}
		mod = after
	}
	return b.lookForFunc(filename, luaPOF+mod)
}

func (b *bridge) nativeLoadLib(s *vm.State, args []vm.Value) ([]vm.Value, error) {
	if len(args) < 1 || (!args[0].IsString() && !args[0].IsNumber()) {
		return nil, fmt.Errorf("bad argument #1 to 'loadlib' (string expected)")
	}
	if len(args) < 2 || (!args[1].IsString() && !args[1].IsNumber()) {
		return nil, fmt.Errorf("bad argument #2 to 'loadlib' (string expected)")
	}
	path := s.FormatValue(args[0])
	initSym := s.FormatValue(args[1])
	v, errMsg, where := b.lookForFunc(path, initSym)
	if where == "" {
		return []vm.Value{v}, nil
	}
	lsMsg, err := s.TryIntern(errMsg)
	if err != nil {
		return nil, err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(vm.StringValue(lsMsg))
	lsWhere, err := s.TryIntern(where)
	if err != nil {
		return nil, err
	}
	return []vm.Value{vm.NilValue(), vm.StringValue(lsMsg), vm.StringValue(lsWhere)}, nil
}

func (b *bridge) nativeSearcherC(s *vm.State, pkg *vm.Table, args []vm.Value) ([]vm.Value, error) {
	if len(args) == 0 || (!args[0].IsString() && !args[0].IsNumber()) {
		return nil, fmt.Errorf("bad argument #1 to 'searcher_C' (string expected)")
	}
	name := s.FormatValue(args[0])
	filename, notFoundMsg, err := searchCPath(s, pkg, name)
	if err != nil {
		return nil, err
	}
	if filename == "" {
		ls, ierr := s.TryIntern(notFoundMsg)
		if ierr != nil {
			return nil, ierr
		}
		return []vm.Value{vm.StringValue(ls)}, nil
	}
	fn, errMsg, where := b.loadFunc(filename, name)
	if where != "" {
		return nil, fmt.Errorf("error loading module '%s' from file '%s':\n\t%s", name, filename, errMsg)
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(fn)
	lsFile, err := s.TryIntern(filename)
	if err != nil {
		return nil, err
	}
	return []vm.Value{fn, vm.StringValue(lsFile)}, nil
}

func (b *bridge) nativeSearcherCroot(s *vm.State, pkg *vm.Table, args []vm.Value) ([]vm.Value, error) {
	if len(args) == 0 || (!args[0].IsString() && !args[0].IsNumber()) {
		return nil, fmt.Errorf("bad argument #1 to 'searcher_Croot' (string expected)")
	}
	name := s.FormatValue(args[0])
	root, _, hasDot := strings.Cut(name, ".")
	if !hasDot {
		return nil, nil
	}
	filename, notFoundMsg, err := searchCPath(s, pkg, root)
	if err != nil {
		return nil, err
	}
	if filename == "" {
		ls, ierr := s.TryIntern(notFoundMsg)
		if ierr != nil {
			return nil, ierr
		}
		return []vm.Value{vm.StringValue(ls)}, nil
	}
	fn, errMsg, where := b.loadFunc(filename, name)
	if where == "init" {
		ls, ierr := s.TryIntern(fmt.Sprintf("no module '%s' in file '%s'", name, filename))
		if ierr != nil {
			return nil, ierr
		}
		return []vm.Value{vm.StringValue(ls)}, nil
	}
	if where != "" {
		return nil, fmt.Errorf("error loading module '%s' from file '%s':\n\t%s", name, filename, errMsg)
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(fn)
	lsFile, err := s.TryIntern(filename)
	if err != nil {
		return nil, err
	}
	return []vm.Value{fn, vm.StringValue(lsFile)}, nil
}

func searchCPath(s *vm.State, pkg *vm.Table, name string) (filename, errMsg string, err error) {
	cpathVal, err := s.TableGetStr(vm.TableValue(pkg), "cpath")
	if err != nil {
		return "", "", err
	}
	if !cpathVal.IsString() && !cpathVal.IsNumber() {
		return "", "", fmt.Errorf("'package.cpath' must be a string")
	}
	cpath := s.FormatValue(cpathVal)
	relName := strings.ReplaceAll(name, ".", string(filepath.Separator))
	var tried strings.Builder
	for template := range strings.SplitSeq(cpath, ";") {
		if template == "" {
			continue
		}
		candidate := strings.ReplaceAll(template, "?", relName)
		if f, oerr := os.Open(candidate); oerr == nil {
			info, serr := f.Stat()
			_ = f.Close()
			if serr == nil && !info.IsDir() {
				return candidate, "", nil
			}
		}
		if tried.Len() > 0 {
			tried.WriteString("\n\t")
		}
		tried.WriteString("no file '")
		tried.WriteString(candidate)
		tried.WriteByte('\'')
	}
	return "", tried.String(), nil
}
