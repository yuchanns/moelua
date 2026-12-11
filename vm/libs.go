package vm

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"

	"github.com/yuchanns/moelua/internal/luastdlib"
)

// LibMask selects which Lua 5.5.1 standard libraries are opened in a State or Template,
// mirroring PUC-Rio Lua 5.5's luaL_openselectedlibs bitmask with an additional sandboxed
// package option (LibPackageSafe).
type LibMask uint32

const (
	// LibNone opens no standard libraries (an empty global environment, like lua_newstate).
	LibNone LibMask = 0

	// LibBase opens the core Lua 5.5 base globals (_G, _VERSION, print, assert, error,
	// pcall, xpcall, type, tostring, tonumber, select, raw*, set/getmetatable,
	// collectgarbage, next, pairs, ipairs, warn, load) without filesystem loaders.
	LibBase LibMask = 1 << iota

	// LibBaseFile opens filesystem script loaders in base (loadfile, dofile).
	LibBaseFile

	// LibPackage opens the full package library and require() (preload, OS lua/c searchers,
	// package.searchpath, package.loadlib, and LUA_PATH/LUA_CPATH environment variables).
	LibPackage

	// LibPackageSafe opens a sandboxed package library and require() with ONLY in-memory
	// package.preload (plus host-registered AddFS / AddSearcher searchers): omits OS
	// filesystem searchers, package.loadlib, package.searchpath, package.cpath, and ignores
	// LUA_PATH/LUA_CPATH environment variables. If both LibPackage and LibPackageSafe are
	// set, LibPackage takes precedence.
	LibPackageSafe

	// LibCoroutine opens the coroutine library.
	LibCoroutine

	// LibString opens the string library and installs the string type metatable
	// (__index = string plus Lua 5.5 string arithmetic metamethods).
	LibString

	// LibUTF8 opens the utf8 library.
	LibUTF8

	// LibTable opens the table library.
	LibTable

	// LibMath opens the math library.
	LibMath

	// LibIO opens the io library and binds stdin/stdout/stderr file handles.
	LibIO

	// LibOS opens the os library.
	LibOS

	// LibDebug opens the debug library and registry._HOOKKEY.
	LibDebug

	// LibAll opens the complete standard Lua 5.5.1 library (default for NewState).
	LibAll = LibBase | LibBaseFile | LibPackage | LibCoroutine | LibString | LibUTF8 | LibTable | LibMath | LibIO | LibOS | LibDebug

	// LibSafe opens the compute-safe sandbox subset (base without loadfile/dofile,
	// coroutine, string, utf8, table, math). Combine with LibPackageSafe to also enable
	// require() over Preload and WithFS without OS filesystem access.
	LibSafe = LibBase | LibCoroutine | LibString | LibUTF8 | LibTable | LibMath

	libMaskValid = LibAll | LibPackageSafe
)

func normalizeLibMask(mask LibMask) LibMask {
	mask &= libMaskValid
	if mask&LibPackage != 0 {
		mask &^= LibPackageSafe
	}
	return mask
}

// OpenLibs opens the selected standard libraries on s. Libraries already opened on s are
// skipped (idempotent), except upgrading LibPackageSafe to LibPackage adds the full OS
// package searchers and helpers.
func (s *State) OpenLibs(mask LibMask) error {
	mask = normalizeLibMask(mask)
	toOpen := mask &^ s.openedLibs
	if toOpen == 0 || s.memExceeded {
		return s.ConsumeMemErr()
	}

	if toOpen&LibBase != 0 {
		if err := s.initBaseLib(); err != nil {
			return err
		}
		if s.memExceeded {
			return s.ConsumeMemErr()
		}
		if err := s.syncLoadedLib("_G", TableValue(s.GlobalEnv())); err != nil {
			return err
		}
		if s.memExceeded {
			return s.ConsumeMemErr()
		}
		s.openedLibs |= LibBase
	}
	if toOpen&LibBaseFile != 0 {
		if err := s.initBaseFileLib(); err != nil {
			return err
		}
		if s.memExceeded {
			return s.ConsumeMemErr()
		}
		s.openedLibs |= LibBaseFile
	}
	if toOpen&LibMath != 0 {
		if err := s.openStdTableLib(LibMath, "math", s.initMathLib); err != nil {
			return err
		}
	}
	if toOpen&LibTable != 0 {
		if err := s.openStdTableLib(LibTable, "table", s.initTableLib); err != nil {
			return err
		}
	}
	if toOpen&LibString != 0 {
		if err := s.openStdTableLib(LibString, "string", s.initStringLib); err != nil {
			return err
		}
	}
	if toOpen&LibUTF8 != 0 {
		if err := s.openStdTableLib(LibUTF8, "utf8", s.initUTF8Lib); err != nil {
			return err
		}
	}
	if toOpen&LibCoroutine != 0 {
		if err := s.openStdTableLib(LibCoroutine, "coroutine", s.initCoroLib); err != nil {
			return err
		}
	}
	if toOpen&LibDebug != 0 {
		if err := s.openStdTableLib(LibDebug, "debug", s.initDebugLib); err != nil {
			return err
		}
	}
	if toOpen&LibIO != 0 {
		if err := s.openStdTableLib(LibIO, "io", s.initIOLib); err != nil {
			return err
		}
	}
	if toOpen&LibOS != 0 {
		if err := s.openStdTableLib(LibOS, "os", s.initOSLib); err != nil {
			return err
		}
	}
	if toOpen&LibPackage != 0 {
		if _, err := s.initPackageLibWithMode(true, true); err != nil {
			return err
		}
		s.openedLibs = (s.openedLibs &^ LibPackageSafe) | LibPackage
		if (!s.intern.bootstrapping || s.applyEnvInSetup) && !s.isNoEnv() {
			if err := s.applyPackageEnv(); err != nil {
				return err
			}
		}
	} else if toOpen&LibPackageSafe != 0 && s.openedLibs&LibPackage == 0 {
		if _, err := s.initPackageLibWithMode(false, true); err != nil {
			return err
		}
		s.openedLibs |= LibPackageSafe
	}
	return s.ConsumeMemErr()
}

func (s *State) pinRuntime(v Value) int {
	if !v.IsGCObject() {
		return 0
	}
	return s.Ref(v)
}

func (s *State) unpinRuntime(id int) {
	if id != 0 {
		s.Unref(id)
	}
}

func (s *State) openStdTableLib(bit LibMask, name string, initFn func() (*Table, error)) error {
	if s.memExceeded {
		return s.ConsumeMemErr()
	}
	var val Value
	fromLoaded := false
	if existing := s.lookupLoadedLib(name); !existing.IsFalsy() {
		val = existing
		fromLoaded = true
	} else {
		tbl, err := initFn()
		if err != nil {
			return err
		}
		if s.memExceeded || tbl == nil {
			return s.ConsumeMemErr()
		}
		val = TableValue(tbl)
	}
	pinID := s.Ref(val)
	defer s.Unref(pinID)

	prevGlobal := s.GetGlobal(name)
	pinPrev := s.pinRuntime(prevGlobal)
	defer s.unpinRuntime(pinPrev)

	if err := s.SetGlobal(name, val); err != nil {
		return err
	}
	if s.memExceeded {
		return s.ConsumeMemErr()
	}
	if !fromLoaded {
		if err := s.syncLoadedLib(name, val); err != nil {
			return errors.Join(err, s.SetGlobal(name, prevGlobal))
		}
	}
	s.openedLibs |= bit
	return nil
}

func (s *State) lookupLoadedLib(name string) Value {
	reg := s.registry()
	if reg == nil {
		return NilValue()
	}
	loadedKey, ok := s.LookupString("_LOADED")
	if !ok {
		return NilValue()
	}
	lv := reg.RawGetStr(s, loadedKey)
	if !lv.IsTable() {
		return NilValue()
	}
	nameKey, ok := s.LookupString(name)
	if !ok {
		return NilValue()
	}
	return s.asTable(lv).RawGetStr(s, nameKey)
}

var (
	stdPreloadBase        = &NativeFunc{Name: "luaopen_base", Fn: nativePreloadBase}
	stdPreloadBaseFull    = &NativeFunc{Name: "luaopen_base", Fn: nativePreloadBaseFull}
	stdPreloadPackage     = &NativeFunc{Name: "luaopen_package", Fn: nativePreloadPackage}
	stdPreloadPackageSafe = &NativeFunc{Name: "luaopen_package", Fn: nativePreloadPackageSafe}
	stdPreloadCoroutine   = &NativeFunc{Name: "luaopen_coroutine", Fn: nativePreloadCoroutine}
	stdPreloadString      = &NativeFunc{Name: "luaopen_string", Fn: nativePreloadString}
	stdPreloadUTF8        = &NativeFunc{Name: "luaopen_utf8", Fn: nativePreloadUTF8}
	stdPreloadTable       = &NativeFunc{Name: "luaopen_table", Fn: nativePreloadTable}
	stdPreloadMath        = &NativeFunc{Name: "luaopen_math", Fn: nativePreloadMath}
	stdPreloadIO          = &NativeFunc{Name: "luaopen_io", Fn: nativePreloadIO}
	stdPreloadOS          = &NativeFunc{Name: "luaopen_os", Fn: nativePreloadOS}
	stdPreloadDebug       = &NativeFunc{Name: "luaopen_debug", Fn: nativePreloadDebug}
)

func nativePreloadBase(s *State, _ []Value) ([]Value, error) {
	if s.openedLibs&LibBase == 0 {
		if err := s.initBaseLib(); err != nil {
			return nil, err
		}
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
		s.openedLibs |= LibBase
	}
	return []Value{TableValue(s.GlobalEnv())}, nil
}

func nativePreloadBaseFull(s *State, _ []Value) ([]Value, error) {
	if s.openedLibs&LibBase == 0 {
		if err := s.initBaseLib(); err != nil {
			return nil, err
		}
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
		s.openedLibs |= LibBase
	}
	if s.openedLibs&LibBaseFile == 0 {
		if err := s.initBaseFileLib(); err != nil {
			return nil, err
		}
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
		s.openedLibs |= LibBaseFile
	}
	return []Value{TableValue(s.GlobalEnv())}, nil
}

func nativePreloadPackage(s *State, _ []Value) ([]Value, error) {
	pkg, err := s.initPackageLibWithMode(true, false)
	if err != nil {
		return nil, err
	}
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	if pkg == nil {
		return nil, s.memError()
	}
	s.openedLibs = (s.openedLibs &^ LibPackageSafe) | LibPackage
	if (!s.intern.bootstrapping || s.applyEnvInSetup) && !s.isNoEnv() {
		if err := s.applyPackageEnv(); err != nil {
			return nil, err
		}
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
	}
	return []Value{TableValue(pkg)}, nil
}

func nativePreloadPackageSafe(s *State, _ []Value) ([]Value, error) {
	pkg, err := s.initPackageLibWithMode(false, false)
	if err != nil {
		return nil, err
	}
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	if pkg == nil {
		return nil, s.memError()
	}
	if s.openedLibs&LibPackage == 0 {
		s.openedLibs |= LibPackageSafe
	}
	return []Value{TableValue(pkg)}, nil
}

func nativePreloadCoroutine(s *State, _ []Value) ([]Value, error) {
	tbl, err := s.initCoroLib()
	if err != nil {
		return nil, err
	}
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

func nativePreloadString(s *State, _ []Value) ([]Value, error) {
	tbl, err := s.initStringLib()
	if err != nil {
		return nil, err
	}
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

func nativePreloadUTF8(s *State, _ []Value) ([]Value, error) {
	tbl, err := s.initUTF8Lib()
	if err != nil {
		return nil, err
	}
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

func nativePreloadTable(s *State, _ []Value) ([]Value, error) {
	tbl, err := s.initTableLib()
	if err != nil {
		return nil, err
	}
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

func nativePreloadMath(s *State, _ []Value) ([]Value, error) {
	tbl, err := s.initMathLib()
	if err != nil {
		return nil, err
	}
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

func nativePreloadIO(s *State, _ []Value) ([]Value, error) {
	tbl, err := s.initIOLib()
	if err != nil {
		return nil, err
	}
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

func nativePreloadOS(s *State, _ []Value) ([]Value, error) {
	tbl, err := s.initOSLib()
	if err != nil {
		return nil, err
	}
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

func nativePreloadDebug(s *State, _ []Value) ([]Value, error) {
	tbl, err := s.initDebugLib()
	if err != nil {
		return nil, err
	}
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

// PreloadLibs registers lazy loaders for the selected standard libraries into
// package.preload (registry._PRELOAD) without populating globals, mirroring the
// preload bitmask of PUC-Rio Lua 5.5's luaL_openselectedlibs(L, load, preload).
// Libraries already opened in s are skipped.
func (s *State) PreloadLibs(mask LibMask) error {
	mask = normalizeLibMask(mask)
	toPreload := mask &^ s.openedLibs
	if toPreload == 0 {
		return s.ConsumeMemErr()
	}
	preload, err := s.PreloadTable()
	if err != nil {
		return err
	}
	if preload == nil {
		return s.ConsumeMemErr()
	}
	set := func(name string, nf *NativeFunc) error {
		key, err := s.Intern(name)
		if err != nil {
			return err
		}
		preload.RawSetStr(s, key, s.allocStaticNative(nf))
		return s.ConsumeMemErr()
	}
	if toPreload&LibBase != 0 {
		if mask&LibBaseFile != 0 {
			if err := set("_G", stdPreloadBaseFull); err != nil {
				return err
			}
		} else {
			if err := set("_G", stdPreloadBase); err != nil {
				return err
			}
		}
	}
	if s.openedLibs&(LibPackage|LibPackageSafe) == 0 {
		if toPreload&LibPackage != 0 {
			if err := set("package", stdPreloadPackage); err != nil {
				return err
			}
		} else if toPreload&LibPackageSafe != 0 {
			if err := set("package", stdPreloadPackageSafe); err != nil {
				return err
			}
		}
	}
	if toPreload&LibCoroutine != 0 {
		if err := set("coroutine", stdPreloadCoroutine); err != nil {
			return err
		}
	}
	if toPreload&LibString != 0 {
		if err := set("string", stdPreloadString); err != nil {
			return err
		}
	}
	if toPreload&LibUTF8 != 0 {
		if err := set("utf8", stdPreloadUTF8); err != nil {
			return err
		}
	}
	if toPreload&LibTable != 0 {
		if err := set("table", stdPreloadTable); err != nil {
			return err
		}
	}
	if toPreload&LibMath != 0 {
		if err := set("math", stdPreloadMath); err != nil {
			return err
		}
	}
	if toPreload&LibIO != 0 {
		if err := set("io", stdPreloadIO); err != nil {
			return err
		}
	}
	if toPreload&LibOS != 0 {
		if err := set("os", stdPreloadOS); err != nil {
			return err
		}
	}
	if toPreload&LibDebug != 0 {
		if err := set("debug", stdPreloadDebug); err != nil {
			return err
		}
	}

	return s.ConsumeMemErr()
}

func (s *State) isNoEnv() bool {
	reg := s.registry()
	if reg == nil {
		return false
	}
	key, ok := s.LookupString("LUA_NOENV")
	if !ok {
		return false
	}
	return !reg.RawGetStr(s, key).IsFalsy()
}

// syncLoadedLib records an opened stdlib in registry._LOADED (creating _LOADED on demand,
// matching luaL_requiref) so module identity survives even before LibPackage is opened or
// if globals are later cleared.
func (s *State) syncLoadedLib(name string, v Value) error {
	loaded, err := s.LoadedTable()
	if err != nil {
		return err
	}
	if loaded == nil || s.memExceeded {
		return s.ConsumeMemErr()
	}
	nameString, err := s.intern.Intern(name)
	if err != nil {
		return err
	}
	loaded.RawSetStr(s, nameString, v)

	return s.ConsumeMemErr()
}

// LoadedTable returns registry._LOADED (creating it on demand, matching luaL_getsubtable).
func (s *State) LoadedTable() (*Table, error) {
	reg := s.registry()
	if reg == nil {
		return nil, s.ConsumeMemErr()
	}
	key, err := s.intern.Intern("_LOADED")
	if err != nil {
		return nil, err
	}
	if v := reg.RawGetStr(s, key); v.IsTable() {
		return s.asTable(v), s.ConsumeMemErr()
	}
	t, err := s.NewTable(0, 16)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, s.ConsumeMemErr()
	}
	pin := s.pinRuntime(TableValue(t))
	defer s.unpinRuntime(pin)
	reg.RawSetStr(s, key, TableValue(t))
	if s.memExceeded {
		return nil, s.ConsumeMemErr()
	}
	return t, s.ConsumeMemErr()
}

// RequireLib implements Lua 5.5 luaL_requiref(L, modname, openf, glb): if package.loaded[name]
// is absent or falsy, invokes loader(name), caches the returned module (defaulting to true
// when nil/false) in registry._LOADED[name], and sets _G[name] when global is true.
func (s *State) RequireLib(name string, loader *NativeFunc, global bool) (Value, error) {
	if loader == nil {
		return NilValue(), fmt.Errorf("moelua: RequireLib %q requires a non-nil loader", name)
	}
	nameLS, err := s.Intern(name)
	if err != nil {
		return NilValue(), err
	}
	nameID := s.Ref(StringValue(nameLS))
	defer s.Unref(nameID)

	loaded, err := s.LoadedTable()
	if err != nil {
		return NilValue(), err
	}
	if err := s.ConsumeMemErr(); err != nil {
		return NilValue(), err
	}
	if loaded == nil {
		return NilValue(), fmt.Errorf("moelua: registry unavailable")
	}

	mod := loaded.RawGetStr(s, nameLS)
	if mod.IsFalsy() {
		fnVal, err := s.AllocNative(loader)
		if err != nil {
			return NilValue(), err
		}
		fnID := s.Ref(fnVal)
		rets, callErr := s.Call(fnVal, StringValue(nameLS))
		s.Unref(fnID)
		if callErr != nil {
			return NilValue(), callErr
		}
		if len(rets) > 0 && !rets[0].IsFalsy() {
			mod = rets[0]
		} else {
			mod = TrueValue()
		}
		modID := s.Ref(mod)
		defer s.Unref(modID)
		loadedTableResult, err := s.LoadedTable()
		if err != nil {
			return NilValue(), err
		}
		loaded = loadedTableResult
		if err := s.ConsumeMemErr(); err != nil {
			return NilValue(), err
		}
		if loaded == nil {
			return NilValue(), fmt.Errorf("moelua: registry unavailable")
		}
		loaded.RawSetStr(s, nameLS, mod)
		if err := s.ConsumeMemErr(); err != nil {
			return NilValue(), err
		}
	}

	if global {
		modID := s.Ref(mod)
		defer s.Unref(modID)
		if env := s.GlobalEnv(); env != nil {
			env.RawSetStr(s, nameLS, mod)
			if err := s.ConsumeMemErr(); err != nil {
				return NilValue(), err
			}
		}
	}
	return mod, nil
}

func (s *State) initBaseLib() error {
	env := s.GlobalEnv()
	if err := s.SetGlobal("_G", TableValue(env)); err != nil {
		return err
	}
	lua55String, err := s.intern.Intern("Lua 5.5")
	if err != nil {
		return err
	}
	if err := s.SetGlobal("_VERSION", StringValue(lua55String)); err != nil {
		return err
	}

	if _, err := s.registerFunc(env, "print", intrNone, nativePrint); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "assert", intrNone, nativeAssert); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "error", intrNone, nativeError); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "pcall", intrPCall, nativePCall); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "xpcall", intrXPCall, nativeXPCall); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "type", intrType, nativeType); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "tostring", intrNone, nativeToString); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "tonumber", intrNone, nativeToNumber); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "select", intrSelect, nativeSelect); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "rawget", intrRawGet, nativeRawGet); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "rawset", intrRawSet, nativeRawSet); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "rawequal", intrNone, nativeRawEqual); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "rawlen", intrRawLen, nativeRawLen); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "setmetatable", intrNone, nativeSetMetatable); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "getmetatable", intrNone, nativeGetMetatable); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "collectgarbage", intrNone, nativeCollectGarbage); err != nil {
		return err
	}

	native, err := s.registerFunc(env, "next", intrNext, nativeNext)
	if err != nil {
		return err
	}
	s.builtinNext = native
	s.builtinIPairsIter = lookupStaticNative(registerStaticNative(&NativeFunc{Name: "ipairs_iter", Fn: nativeIPairsIter, Intrinsic: intrIPairsIter}))
	if _, err := s.registerFunc(env, "pairs", intrPairs, nativePairs); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "ipairs", intrNone, nativeIPairs); err != nil {
		return err
	}

	if _, err := s.registerFunc(env, "warn", intrNone, nativeWarn); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "load", intrNone, nativeLoad); err != nil {
		return err
	}

	return s.ConsumeMemErr()
}

func (s *State) initBaseFileLib() error {
	env := s.GlobalEnv()
	if _, err := s.registerFunc(env, "loadfile", intrNone, nativeLoadFile); err != nil {
		return err
	}
	if _, err := s.registerFunc(env, "dofile", intrDoFile, nativeDoFile); err != nil {
		return err
	}

	return s.ConsumeMemErr()
}

func (s *State) initMathLib() (*Table, error) {
	mathTbl, err := s.NewTable(0, 32)
	if err != nil {
		return nil, err
	}
	if mathTbl == nil {
		return nil, s.ConsumeMemErr()
	}
	pin := s.pinRuntime(TableValue(mathTbl))
	defer s.unpinRuntime(pin)
	piString, err := s.intern.Intern("pi")
	if err != nil {
		return nil, err
	}
	mathTbl.RawSetStr(s, piString, FloatValue(math.Pi))
	hugeString, err := s.intern.Intern("huge")
	if err != nil {
		return nil, err
	}
	mathTbl.RawSetStr(s, hugeString, FloatValue(math.Inf(1)))
	maxintegerString, err := s.intern.Intern("maxinteger")
	if err != nil {
		return nil, err
	}
	mathTbl.RawSetStr(s, maxintegerString, IntValue(math.MaxInt64))
	minintegerString, err := s.intern.Intern("mininteger")
	if err != nil {
		return nil, err
	}
	mathTbl.RawSetStr(s, minintegerString, IntValue(math.MinInt64))
	if _, err := s.registerFunc(mathTbl, "floor", intrMathFloor, nativeMathFloor); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "ceil", intrMathCeil, nativeMathCeil); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "abs", intrMathAbs, nativeMathAbs); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "sqrt", intrMathSqrt, nativeMathSqrt); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "sin", intrMathSin, nativeMathSin); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "cos", intrMathCos, nativeMathCos); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "tan", intrNone, nativeMathUnaryFloat(math.Tan)); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "asin", intrNone, nativeMathUnaryFloat(math.Asin)); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "acos", intrNone, nativeMathUnaryFloat(math.Acos)); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "atan", intrNone, nativeMathAtan); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "deg", intrNone, nativeMathUnaryFloat(func(x float64) float64 { return x * (180.0 / math.Pi) })); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "rad", intrNone, nativeMathUnaryFloat(func(x float64) float64 { return x * (math.Pi / 180.0) })); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "exp", intrNone, nativeMathUnaryFloat(math.Exp)); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "log", intrNone, nativeMathLog); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "fmod", intrNone, nativeMathFmod); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "modf", intrNone, nativeMathModf); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "frexp", intrNone, nativeMathFrexp); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "ldexp", intrNone, nativeMathLdexp); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "min", intrMathMin, nativeMathMin); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "max", intrMathMax, nativeMathMax); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "tointeger", intrNone, nativeMathToInteger); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "type", intrNone, nativeMathType); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "ult", intrNone, nativeMathUlt); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "random", intrNone, nativeMathRandom); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(mathTbl, "randomseed", intrNone, nativeMathRandomSeed); err != nil {
		return nil, err
	}
	return mathTbl, s.ConsumeMemErr()
}

func (s *State) initTableLib() (*Table, error) {
	tableTbl, err := s.NewTable(0, 12)
	if err != nil {
		return nil, err
	}
	if tableTbl == nil {
		return nil, s.ConsumeMemErr()
	}
	pin := s.pinRuntime(TableValue(tableTbl))
	defer s.unpinRuntime(pin)
	if _, err := s.registerFunc(tableTbl, "create", intrNone, nativeTableCreate); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(tableTbl, "insert", intrTableInsert, nativeTableInsert); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(tableTbl, "remove", intrTableRemove, nativeTableRemove); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(tableTbl, "concat", intrNone, nativeTableConcat); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(tableTbl, "move", intrNone, nativeTableMove); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(tableTbl, "pack", intrNone, nativeTablePack); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(tableTbl, "unpack", intrNone, nativeTableUnpack); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(tableTbl, "sort", intrNone, nativeTableSort); err != nil {
		return nil, err
	}
	return tableTbl, s.ConsumeMemErr()
}

func (s *State) initStringLib() (*Table, error) {
	strTbl, err := s.NewTable(0, 20)
	if err != nil {
		return nil, err
	}
	if strTbl == nil {
		return nil, s.ConsumeMemErr()
	}
	pinStr := s.pinRuntime(TableValue(strTbl))
	defer s.unpinRuntime(pinStr)

	if _, err := s.registerFunc(strTbl, "len", intrStringLen, nativeStringLen); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(strTbl, "byte", intrStringByte, nativeStringByte); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(strTbl, "char", intrNone, nativeStringChar); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(strTbl, "sub", intrNone, nativeStringSub); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(strTbl, "rep", intrNone, nativeStringRep); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(strTbl, "reverse", intrNone, nativeStringReverse); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(strTbl, "lower", intrNone, nativeStringLower); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(strTbl, "upper", intrNone, nativeStringUpper); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(strTbl, "format", intrNone, nativeStringFormatStdlib); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(strTbl, "find", intrNone, nativeStringFind); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(strTbl, "match", intrNone, nativeStringMatch); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(strTbl, "gmatch", intrNone, nativeStringGMatch); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(strTbl, "gsub", intrNone, nativeStringGSub); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(strTbl, "pack", intrNone, nativeStringPack); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(strTbl, "unpack", intrNone, nativeStringUnpack); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(strTbl, "packsize", intrNone, nativeStringPackSize); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(strTbl, "dump", intrNone, nativeStringDump); err != nil {
		return nil, err
	}
	if s.memExceeded {
		return nil, s.ConsumeMemErr()
	}

	strMeta, err := s.NewTable(0, 12)
	if err != nil {
		return nil, err
	}
	if strMeta == nil {
		return nil, s.ConsumeMemErr()
	}
	pinMeta := s.pinRuntime(TableValue(strMeta))
	defer s.unpinRuntime(pinMeta)
	strMeta.RawSetStr(s, s.intern.tms[TMIndex], TableValue(strTbl))
	if s.memExceeded {
		return nil, s.ConsumeMemErr()
	}
	if err := s.initStringArithMetamethods(strMeta); err != nil {
		return nil, err
	}
	if s.memExceeded {
		return nil, s.ConsumeMemErr()
	}
	strMeta.markProto(s)
	s.setStringMeta(strMeta)
	return strTbl, s.ConsumeMemErr()
}

func (s *State) initUTF8Lib() (*Table, error) {
	utf8Tbl, err := s.NewTable(0, 8)
	if err != nil {
		return nil, err
	}
	if utf8Tbl == nil {
		return nil, s.ConsumeMemErr()
	}
	pin := s.pinRuntime(TableValue(utf8Tbl))
	defer s.unpinRuntime(pin)
	charpatternString, err := s.intern.Intern("charpattern")
	if err != nil {
		return nil, err
	}
	interned, err := s.intern.Intern(luastdlib.CharPattern)
	if err != nil {
		return nil, err
	}
	utf8Tbl.RawSetStr(s, charpatternString, StringValue(interned))
	if _, err := s.registerFunc(utf8Tbl, "char", intrNone, nativeUTF8Char); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(utf8Tbl, "codepoint", intrNone, nativeUTF8Codepoint); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(utf8Tbl, "len", intrNone, nativeUTF8Len); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(utf8Tbl, "codes", intrNone, nativeUTF8Codes); err != nil {
		return nil, err
	}
	if _, err := s.registerFunc(utf8Tbl, "offset", intrNone, nativeUTF8Offset); err != nil {
		return nil, err
	}
	registerStaticNative(utf8CodesStrictIter)
	registerStaticNative(utf8CodesLaxIter)
	return utf8Tbl, s.ConsumeMemErr()
}

func (s *State) initPackageLibWithMode(allowOS, setGlobal bool) (*Table, error) {
	reg := s.registry()
	var loaded, preload *Table
	lOADEDString, err := s.intern.Intern("_LOADED")
	if err != nil {
		return nil, err
	}
	if lv := reg.RawGetStr(s, lOADEDString); lv.IsTable() {
		loaded = s.asTable(lv)
	} else {
		table, err := s.NewTable(0, 16)
		if err != nil {
			return nil, err
		}
		loaded = table
		if loaded == nil {
			return nil, s.ConsumeMemErr()
		}
	}
	pinLoaded := s.pinRuntime(TableValue(loaded))
	defer s.unpinRuntime(pinLoaded)

	pRELOADString, err := s.intern.Intern("_PRELOAD")
	if err != nil {
		return nil, err
	}
	if pv := reg.RawGetStr(s, pRELOADString); pv.IsTable() {
		preload = s.asTable(pv)
	} else {
		table2, err := s.NewTable(0, 8)
		if err != nil {
			return nil, err
		}
		preload = table2
		if preload == nil {
			return nil, s.ConsumeMemErr()
		}
	}
	pinPreload := s.pinRuntime(TableValue(preload))
	defer s.unpinRuntime(pinPreload)

	// Preserve existing package table if upgrading from LibPackageSafe -> LibPackage.
	pkg := s.pkgTbl()
	if pkg == nil {
		table3, err := s.NewTable(0, 10)
		if err != nil {
			return nil, err
		}
		pkg = table3
		if pkg == nil {
			return nil, s.ConsumeMemErr()
		}
	}
	pinPkg := s.pinRuntime(TableValue(pkg))
	defer s.unpinRuntime(pinPkg)
	if s.memExceeded {
		return nil, s.ConsumeMemErr()
	}

	for _, name := range []string{"_G", "math", "table", "string", "os", "io", "coroutine", "debug", "utf8"} {
		if v := s.GetGlobal(name); !v.IsNil() {
			nameString, err := s.intern.Intern(name)
			if err != nil {
				return nil, err
			}
			if loaded.RawGetStr(s, nameString).IsNil() {
				nameString2, err := s.intern.Intern(name)
				if err != nil {
					return nil, err
				}
				loaded.RawSetStr(s, nameString2, v)
				if s.memExceeded {
					return nil, s.ConsumeMemErr()
				}
			}
		}
	}

	loadedString, err := s.intern.Intern("loaded")
	if err != nil {
		return nil, err
	}
	pkg.RawSetStr(s, loadedString, TableValue(loaded))
	if !s.memExceeded {
		preloadString, err := s.intern.Intern("preload")
		if err != nil {
			return nil, err
		}
		pkg.RawSetStr(s, preloadString, TableValue(preload))
	}
	pathString, err := s.intern.Intern("path")
	if err != nil {
		return nil, err
	}
	if !s.memExceeded && pkg.RawGetStr(s, pathString).IsNil() {
		pathString2, err := s.intern.Intern("path")
		if err != nil {
			return nil, err
		}
		defaultLuaPathString, err := s.intern.Intern(defaultLuaPath)
		if err != nil {
			return nil, err
		}
		pkg.RawSetStr(s, pathString2, StringValue(defaultLuaPathString))
	}
	if !s.memExceeded {
		configString, err := s.intern.Intern("config")
		if err != nil {
			return nil, err
		}
		interned, err := s.intern.Intern(string(filepath.Separator) + "\n;\n?\n!\n-\n")
		if err != nil {
			return nil, err
		}
		pkg.RawSetStr(s, configString, StringValue(interned))
	}
	if s.memExceeded {
		return nil, s.ConsumeMemErr()
	}

	var searchers *Table
	searchersString, err := s.intern.Intern("searchers")
	if err != nil {
		return nil, err
	}
	if sv := pkg.RawGetStr(s, searchersString); sv.IsTable() {
		searchers = s.asTable(sv)
	} else {
		table4, err := s.NewTable(4, 0)
		if err != nil {
			return nil, err
		}
		searchers = table4
		if searchers == nil {
			return nil, s.ConsumeMemErr()
		}
		pinSearchers := s.pinRuntime(TableValue(searchers))
		defer s.unpinRuntime(pinSearchers)
		searchers.RawSetInt(s, 1, s.allocStaticNative(&NativeFunc{Name: "searcher_preload", Fn: nativeSearcherPreload}))
		if !s.memExceeded {
			searchersString2, err := s.intern.Intern("searchers")
			if err != nil {
				return nil, err
			}
			pkg.RawSetStr(s, searchersString2, TableValue(searchers))
		}
	}
	if s.memExceeded {
		return nil, s.ConsumeMemErr()
	}

	if allowOS {
		cpathString, err := s.intern.Intern("cpath")
		if err != nil {
			return nil, err
		}
		defaultLuaCPathString, err := s.intern.Intern(defaultLuaCPath)
		if err != nil {
			return nil, err
		}
		pkg.RawSetStr(s, cpathString, StringValue(defaultLuaCPathString))
		addedOS := false
		var osStartIdx int64
		if !s.pkgAllowOS {
			// Append OS searchers after preload (+ any host AddFS searchers already installed).
			osStartIdx = searchers.Len(s) + 1
			searchers.RawSetInt(s, osStartIdx, s.allocStaticNative(&NativeFunc{Name: "searcher_lua", Fn: nativeSearcherLua}))
			searchers.RawSetInt(s, osStartIdx+1, s.allocStaticNative(&NativeFunc{Name: "searcher_c", Fn: nativeSearcherC}))
			searchers.RawSetInt(s, osStartIdx+2, s.allocStaticNative(&NativeFunc{Name: "searcher_croot", Fn: nativeSearcherCroot}))
			addedOS = true
		}
		if _, err := s.registerFunc(pkg, "searchpath", intrNone, nativePackageSearchPath); err != nil {
			return nil, err
		}
		if _, err := s.registerFunc(pkg, "loadlib", intrNone, nativePackageLoadLib); err != nil {
			return nil, err
		}
		if s.memExceeded {
			if addedOS {
				searchers.RawSetInt(s, osStartIdx, NilValue())
				searchers.RawSetInt(s, osStartIdx+1, NilValue())
				searchers.RawSetInt(s, osStartIdx+2, NilValue())
			}
			return nil, s.ConsumeMemErr()
		}
		s.pkgAllowOS = true
	}

	packageString, err := s.intern.Intern("package")
	if err != nil {
		return nil, err
	}
	loaded.RawSetStr(s, packageString, TableValue(pkg))
	lOADEDString2, err := s.intern.Intern("_LOADED")
	if err != nil {
		return nil, err
	}
	reg.RawSetStr(s, lOADEDString2, TableValue(loaded))
	pRELOADString2, err := s.intern.Intern("_PRELOAD")
	if err != nil {
		return nil, err
	}
	reg.RawSetStr(s, pRELOADString2, TableValue(preload))
	if _, err := s.registerFunc(s.GlobalEnv(), "require", intrNone, nativeRequire); err != nil {
		return nil, err
	}
	if setGlobal {
		if err := s.SetGlobal("package", TableValue(pkg)); err != nil {
			return nil, err
		}
	}
	if s.memExceeded {
		return nil, s.ConsumeMemErr()
	}
	s.pkgRef = pkg.self
	return pkg, s.ConsumeMemErr()
}
