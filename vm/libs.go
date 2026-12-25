package vm

import (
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
	if s.IsClosed() {
		return ErrStateClosed
	}
	mask = normalizeLibMask(mask)
	toOpen := mask &^ s.openedLibs
	if toOpen == 0 {
		return nil
	}
	if s.memExceeded {
		return s.ConsumeMemErr()
	}

	if toOpen&LibBase != 0 {
		s.initBaseLib()
		if err := s.ConsumeMemErr(); err != nil {
			return err
		}
		s.syncLoadedLib("_G", TableValue(s.GlobalEnv()))
		if err := s.ConsumeMemErr(); err != nil {
			return err
		}
		s.openedLibs |= LibBase
	}
	if toOpen&LibBaseFile != 0 {
		s.initBaseFileLib()
		if err := s.ConsumeMemErr(); err != nil {
			return err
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
	} else if toOpen&LibPackageSafe != 0 && s.openedLibs&LibPackage == 0 {
		if _, err := s.initPackageLibWithMode(false, true); err != nil {
			return err
		}
		s.openedLibs |= LibPackageSafe
	}
	return nil
}

func (s *State) initTableLibAtomic(initFn func() *Table) (*Table, error) {
	nativesCP := s.natives.checkpoint()
	tbl := initFn()
	if s.memExceeded || tbl == nil {
		s.rollbackNatives(nativesCP)
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
		return nil, s.memError()
	}
	return tbl, nil
}

func (s *State) openStdTableLib(bit LibMask, name string, initFn func() *Table) error {
	if s.memExceeded {
		return s.ConsumeMemErr()
	}
	var val Value
	fromLoaded := false
	if existing := s.lookupLoadedLib(name); !existing.IsFalsy() {
		val = existing
		fromLoaded = true
	} else {
		tbl, err := s.initTableLibAtomic(initFn)
		if err != nil {
			return err
		}
		val = TableValue(tbl)
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(val); err != nil {
		return err
	}

	prevGlobal := s.GetGlobal(name)
	if err := s.PinTemp(prevGlobal); err != nil {
		return err
	}

	s.SetGlobal(name, val)
	if err := s.ConsumeMemErr(); err != nil {
		return err
	}
	if !fromLoaded {
		s.syncLoadedLib(name, val)
		if err := s.ConsumeMemErr(); err != nil {
			s.SetGlobal(name, prevGlobal)
			_ = s.ConsumeMemErr()
			return err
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
		s.initBaseLib()
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
		s.openedLibs |= LibBase
	}
	return []Value{TableValue(s.GlobalEnv())}, nil
}

func nativePreloadBaseFull(s *State, _ []Value) ([]Value, error) {
	if s.openedLibs&LibBase == 0 {
		s.initBaseLib()
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
		s.openedLibs |= LibBase
	}
	if s.openedLibs&LibBaseFile == 0 {
		s.initBaseFileLib()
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
	s.openedLibs = (s.openedLibs &^ LibPackageSafe) | LibPackage
	return []Value{TableValue(pkg)}, nil
}

func nativePreloadPackageSafe(s *State, _ []Value) ([]Value, error) {
	pkg, err := s.initPackageLibWithMode(false, false)
	if err != nil {
		return nil, err
	}
	if s.openedLibs&LibPackage == 0 {
		s.openedLibs |= LibPackageSafe
	}
	return []Value{TableValue(pkg)}, nil
}

func preloadTableLib(s *State, initFn func() *Table) ([]Value, error) {
	tbl, err := s.initTableLibAtomic(initFn)
	if err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

func nativePreloadCoroutine(s *State, _ []Value) ([]Value, error) {
	return preloadTableLib(s, s.initCoroLib)
}

func nativePreloadString(s *State, _ []Value) ([]Value, error) {
	return preloadTableLib(s, s.initStringLib)
}

func nativePreloadUTF8(s *State, _ []Value) ([]Value, error) {
	return preloadTableLib(s, s.initUTF8Lib)
}

func nativePreloadTable(s *State, _ []Value) ([]Value, error) {
	return preloadTableLib(s, s.initTableLib)
}

func nativePreloadMath(s *State, _ []Value) ([]Value, error) {
	return preloadTableLib(s, s.initMathLib)
}

func nativePreloadIO(s *State, _ []Value) ([]Value, error) {
	return preloadTableLib(s, s.initIOLib)
}

func nativePreloadOS(s *State, _ []Value) ([]Value, error) {
	return preloadTableLib(s, s.initOSLib)
}

func nativePreloadDebug(s *State, _ []Value) ([]Value, error) {
	return preloadTableLib(s, s.initDebugLib)
}

// PreloadLibs registers lazy loaders for the selected standard libraries into
// package.preload (registry._PRELOAD) without populating globals, mirroring the
// preload bitmask of PUC-Rio Lua 5.5's luaL_openselectedlibs(L, load, preload).
// Libraries already opened in s are skipped.
func (s *State) PreloadLibs(mask LibMask) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	mask = normalizeLibMask(mask)
	toPreload := mask &^ s.openedLibs
	if toPreload&LibBase == 0 {
		toPreload &^= LibBaseFile
	}
	if s.openedLibs&(LibPackage|LibPackageSafe) != 0 {
		toPreload &^= LibPackage | LibPackageSafe
	}
	if toPreload == 0 {
		return nil
	}
	preload := s.PreloadTable()
	if err := s.ConsumeMemErr(); err != nil {
		return err
	}
	if preload == nil {
		return fmt.Errorf("moelua: registry unavailable")
	}
	set := func(name string, nf *NativeFunc) error {
		val := s.allocStaticNative(nf)
		if val.IsNil() || s.memExceeded {
			if err := s.ConsumeMemErr(); err != nil {
				return err
			}
			return s.memError()
		}
		return s.rawSetStrVal(preload, name, val)
	}
	if toPreload&LibBase != 0 {
		nf := stdPreloadBase
		if mask&LibBaseFile != 0 {
			nf = stdPreloadBaseFull
		}
		if err := set("_G", nf); err != nil {
			return err
		}
	}
	if toPreload&LibPackage != 0 {
		if err := set("package", stdPreloadPackage); err != nil {
			return err
		}
	} else if toPreload&LibPackageSafe != 0 {
		if err := set("package", stdPreloadPackageSafe); err != nil {
			return err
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
	return nil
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
func (s *State) syncLoadedLib(name string, v Value) {
	pinned := s.allocCanFail() && v.IsGCObject()
	var mark int
	if pinned {
		mark = s.PinTempMark()
		if err := s.PinTemp(v); err != nil {
			s.UnpinTemp(mark)
			s.memExceeded = true
			return
		}
	}
	loaded := s.LoadedTable()
	if pinned {
		s.UnpinTemp(mark)
	}
	if loaded == nil || s.memExceeded {
		return
	}
	if err := s.rawSetStrVal(loaded, name, v); err != nil {
		s.memExceeded = true
	}
}

// LoadedTable returns registry._LOADED (creating it on demand, matching luaL_getsubtable).
func (s *State) LoadedTable() *Table {
	reg := s.registry()
	if reg == nil {
		return nil
	}
	key, err := s.Intern("_LOADED")
	if err != nil {
		s.memExceeded = true
		return nil
	}
	if v := reg.RawGetStr(s, key); v.IsTable() {
		return s.asTable(v)
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(StringValue(key)); err != nil {
		s.memExceeded = true
		return nil
	}
	t, err := s.NewTable(0, 16)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	if err := s.PinTemp(TableValue(t)); err != nil {
		s.memExceeded = true
		return nil
	}
	reg.RawSetStr(s, key, TableValue(t))
	if s.memExceeded {
		return nil
	}
	return t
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
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(StringValue(nameLS)); err != nil {
		return NilValue(), err
	}

	loaded := s.LoadedTable()
	if err := s.ConsumeMemErr(); err != nil {
		return NilValue(), err
	}
	if loaded == nil {
		return NilValue(), fmt.Errorf("moelua: registry unavailable")
	}

	mod := loaded.RawGetStr(s, nameLS)
	if mod.IsFalsy() {
		fnVal, err := s.NewNative(loader)
		if err != nil {
			return NilValue(), err
		}
		fnMark := s.PinTempMark()
		if err := s.PinTemp(fnVal); err != nil {
			s.UnpinTemp(fnMark)
			return NilValue(), err
		}
		rets, callErr := s.Call(fnVal, StringValue(nameLS))
		s.UnpinTemp(fnMark)
		if callErr != nil {
			return NilValue(), callErr
		}
		if len(rets) > 0 && !rets[0].IsFalsy() {
			mod = rets[0]
		} else {
			mod = TrueValue()
		}
		if err := s.PinTemp(mod); err != nil {
			return NilValue(), err
		}
		loaded = s.LoadedTable()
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
	} else if global {
		if err := s.PinTemp(mod); err != nil {
			return NilValue(), err
		}
	}

	if global {
		if env := s.GlobalEnv(); env != nil {
			env.RawSetStr(s, nameLS, mod)
			if err := s.ConsumeMemErr(); err != nil {
				return NilValue(), err
			}
		}
	}
	return mod, nil
}

var (
	stdBaseFuncs = [...]NativeFunc{
		{Name: "print", Fn: nativePrint},
		{Name: "assert", Fn: nativeAssert},
		{Name: "error", Fn: nativeError},
		{Name: "pcall", Intrinsic: intrPCall},
		{Name: "xpcall", Intrinsic: intrXPCall},
		{Name: "type", Fn: nativeType, Intrinsic: intrType},
		{Name: "tostring", Fn: nativeToString},
		{Name: "tonumber", Fn: nativeToNumber},
		{Name: "select", Fn: nativeSelect, Intrinsic: intrSelect},
		{Name: "rawget", Fn: nativeRawGet, Intrinsic: intrRawGet},
		{Name: "rawset", Fn: nativeRawSet, Intrinsic: intrRawSet},
		{Name: "rawequal", Fn: nativeRawEqual},
		{Name: "rawlen", Fn: nativeRawLen, Intrinsic: intrRawLen},
		{Name: "setmetatable", Fn: nativeSetMetatable},
		{Name: "getmetatable", Fn: nativeGetMetatable},
		{Name: "collectgarbage", Fn: nativeCollectGarbage},
	}
	stdNext          = &NativeFunc{Name: "next", Fn: nativeNext, Intrinsic: intrNext}
	stdIPairsIter    = &NativeFunc{Name: "ipairs_iter", Fn: nativeIPairsIter, Intrinsic: intrIPairsIter}
	stdBaseIterFuncs = [...]NativeFunc{
		{Name: "pairs", Intrinsic: intrPairs},
		{Name: "ipairs", Fn: nativeIPairs},
		{Name: "warn", Fn: nativeWarn},
		{Name: "load", Fn: nativeLoad},
	}
	stdBaseFileFuncs = [...]NativeFunc{
		{Name: "loadfile", Fn: nativeLoadFile},
		{Name: "dofile", Intrinsic: intrDoFile},
	}
	stdMathFuncs = [...]NativeFunc{
		{Name: "floor", Fn: nativeMathFloor, Intrinsic: intrMathFloor},
		{Name: "ceil", Fn: nativeMathCeil, Intrinsic: intrMathCeil},
		{Name: "abs", Fn: nativeMathAbs, Intrinsic: intrMathAbs},
		{Name: "sqrt", Fn: nativeMathSqrt, Intrinsic: intrMathSqrt},
		{Name: "sin", Fn: nativeMathSin, Intrinsic: intrMathSin},
		{Name: "cos", Fn: nativeMathCos, Intrinsic: intrMathCos},
		{Name: "tan", Fn: nativeMathUnaryFloat(math.Tan)},
		{Name: "asin", Fn: nativeMathUnaryFloat(math.Asin)},
		{Name: "acos", Fn: nativeMathUnaryFloat(math.Acos)},
		{Name: "atan", Fn: nativeMathAtan},
		{Name: "deg", Fn: nativeMathUnaryFloat(func(x float64) float64 { return x * (180.0 / math.Pi) })},
		{Name: "rad", Fn: nativeMathUnaryFloat(func(x float64) float64 { return x * (math.Pi / 180.0) })},
		{Name: "exp", Fn: nativeMathUnaryFloat(math.Exp)},
		{Name: "log", Fn: nativeMathLog},
		{Name: "fmod", Fn: nativeMathFmod},
		{Name: "modf", Fn: nativeMathModf},
		{Name: "frexp", Fn: nativeMathFrexp},
		{Name: "ldexp", Fn: nativeMathLdexp},
		{Name: "min", Fn: nativeMathMin, Intrinsic: intrMathMin},
		{Name: "max", Fn: nativeMathMax, Intrinsic: intrMathMax},
		{Name: "tointeger", Fn: nativeMathToInteger},
		{Name: "type", Fn: nativeMathType},
		{Name: "ult", Fn: nativeMathUlt},
		{Name: "random", Fn: nativeMathRandom},
		{Name: "randomseed", Fn: nativeMathRandomSeed},
	}
	stdTableFuncs = [...]NativeFunc{
		{Name: "create", Fn: nativeTableCreate},
		{Name: "insert", Fn: nativeTableInsert, Intrinsic: intrTableInsert},
		{Name: "remove", Fn: nativeTableRemove, Intrinsic: intrTableRemove},
		{Name: "concat", FastFn: nativeTableConcat},
		{Name: "move", Fn: nativeTableMove},
		{Name: "pack", Fn: nativeTablePack},
		{Name: "unpack", Fn: nativeTableUnpack},
		{Name: "sort", Fn: nativeTableSort},
	}
	stdStringFuncs = [...]NativeFunc{
		{Name: "len", Fn: nativeStringLen, Intrinsic: intrStringLen},
		{Name: "byte", Fn: nativeStringByte, Intrinsic: intrStringByte},
		{Name: "char", FastFn: nativeStringChar},
		{Name: "sub", Fn: nativeStringSub},
		{Name: "rep", FastFn: nativeStringRep},
		{Name: "reverse", FastFn: nativeStringReverse},
		{Name: "lower", FastFn: nativeStringLower},
		{Name: "upper", FastFn: nativeStringUpper},
		{Name: "format", FastFn: nativeStringFormatStdlib},
		{Name: "find", Fn: nativeStringFind},
		{Name: "match", Fn: nativeStringMatch},
		{Name: "gmatch", Fn: nativeStringGMatch},
		{Name: "gsub", Fn: nativeStringGSub},
		{Name: "pack", FastFn: nativeStringPack},
		{Name: "unpack", Fn: nativeStringUnpack},
		{Name: "packsize", Fn: nativeStringPackSize},
		{Name: "dump", Fn: nativeStringDump},
	}
	stdUTF8Funcs = [...]NativeFunc{
		{Name: "char", FastFn: nativeUTF8Char},
		{Name: "codepoint", Fn: nativeUTF8Codepoint},
		{Name: "len", Fn: nativeUTF8Len},
		{Name: "codes", Fn: nativeUTF8Codes},
		{Name: "offset", Fn: nativeUTF8Offset},
	}
	stdSearcherPreload = &NativeFunc{Name: "searcher_preload", Fn: nativeSearcherPreload}
	stdSearcherLua     = &NativeFunc{Name: "searcher_lua", Fn: nativeSearcherLua}
	stdSearcherC       = &NativeFunc{Name: "searcher_c", Fn: nativeSearcherC}
	stdSearcherCRoot   = &NativeFunc{Name: "searcher_croot", Fn: nativeSearcherCroot}
	stdPackageOSFuncs  = [...]NativeFunc{
		{Name: "searchpath", Fn: nativePackageSearchPath},
		{Name: "loadlib", Fn: nativePackageLoadLib},
	}
	stdRequire = &NativeFunc{Name: "require", Fn: nativeRequire}
)

func (s *State) initBaseLib() {
	env := s.GlobalEnv()
	s.SetGlobal("_G", TableValue(env))
	if s.memExceeded {
		return
	}
	str3, err := s.Intern("Lua 5.5")
	if err != nil {
		s.memExceeded = true
		return
	}
	s.SetGlobal("_VERSION", StringValue(str3))
	if s.memExceeded {
		return
	}

	s.registerStaticFuncs(env, stdBaseFuncs[:])
	s.builtinNext = s.registerStaticFunc(env, stdNext)
	if s.memExceeded {
		return
	}
	if v := s.allocStaticNative(stdIPairsIter); !v.IsNil() {
		s.builtinIPairsIter = s.asNative(v)
	}
	if s.memExceeded {
		return
	}
	s.registerStaticFuncs(env, stdBaseIterFuncs[:])
}

func (s *State) initBaseFileLib() {
	s.registerStaticFuncs(s.GlobalEnv(), stdBaseFileFuncs[:])
}

func (s *State) initMathLib() *Table {
	mathTbl, err := s.NewTable(0, 32)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(TableValue(mathTbl)); err != nil {
		s.memExceeded = true
		return nil
	}
	str4, err := s.Intern("pi")
	if err != nil {
		s.memExceeded = true
		return nil
	}
	mathTbl.RawSetStr(s, str4, FloatValue(math.Pi))
	if s.memExceeded {
		return nil
	}
	str5, err := s.Intern("huge")
	if err != nil {
		s.memExceeded = true
		return nil
	}
	mathTbl.RawSetStr(s, str5, FloatValue(math.Inf(1)))
	if s.memExceeded {
		return nil
	}
	str6, err := s.Intern("maxinteger")
	if err != nil {
		s.memExceeded = true
		return nil
	}
	mathTbl.RawSetStr(s, str6, IntValue(math.MaxInt64))
	if s.memExceeded {
		return nil
	}
	str7, err := s.Intern("mininteger")
	if err != nil {
		s.memExceeded = true
		return nil
	}
	mathTbl.RawSetStr(s, str7, IntValue(math.MinInt64))
	if s.memExceeded {
		return nil
	}
	s.registerStaticFuncs(mathTbl, stdMathFuncs[:])
	if s.memExceeded {
		return nil
	}
	return mathTbl
}

func (s *State) initTableLib() *Table {
	tableTbl, err := s.NewTable(0, 12)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(TableValue(tableTbl)); err != nil {
		s.memExceeded = true
		return nil
	}
	s.registerStaticFuncs(tableTbl, stdTableFuncs[:])
	s.allocStaticNative(&bufBoxCloseDesc)
	if s.memExceeded {
		return nil
	}
	return tableTbl
}

func (s *State) initStringLib() *Table {
	strTbl, err := s.NewTable(0, 20)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(TableValue(strTbl)); err != nil {
		s.memExceeded = true
		return nil
	}

	s.registerStaticFuncs(strTbl, stdStringFuncs[:])
	s.allocStaticNative(&bufBoxCloseDesc)
	if s.memExceeded {
		return nil
	}

	strMeta, err := s.NewTable(0, 12)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	if err := s.PinTemp(TableValue(strMeta)); err != nil {
		s.memExceeded = true
		return nil
	}
	strMeta.RawSetStr(s, s.intern.tms[TMIndex], TableValue(strTbl))
	if s.memExceeded {
		return nil
	}
	s.initStringArithMetamethods(strMeta)
	if s.memExceeded {
		return nil
	}
	strMeta.markProto(s)
	s.setStringMeta(strMeta)
	return strTbl
}

func (s *State) initUTF8Lib() *Table {
	utf8Tbl, err := s.NewTable(0, 8)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(TableValue(utf8Tbl)); err != nil {
		s.memExceeded = true
		return nil
	}
	if err := s.rawSetStrStr(utf8Tbl, "charpattern", luastdlib.CharPattern); err != nil {
		s.memExceeded = true
		return nil
	}
	s.registerStaticFuncs(utf8Tbl, stdUTF8Funcs[:])
	s.allocStaticNative(utf8CodesStrictIter)
	s.allocStaticNative(utf8CodesLaxIter)
	s.allocStaticNative(&bufBoxCloseDesc)
	if s.memExceeded {
		return nil
	}
	return utf8Tbl
}

func (s *State) initPackageLibWithMode(allowOS, setGlobal bool) (*Table, error) {
	reg := s.registry()
	var loaded, preload *Table
	str10, err := s.Intern("_LOADED")
	if err != nil {
		return nil, err
	}
	if lv := reg.RawGetStr(s, str10); lv.IsTable() {
		loaded = s.asTable(lv)
	} else {
		loaded, err = s.NewTable(0, 16)
		if err != nil {
			return nil, err
		}
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(TableValue(loaded)); err != nil {
		return nil, err
	}

	str11, err := s.Intern("_PRELOAD")
	if err != nil {
		return nil, err
	}
	if pv := reg.RawGetStr(s, str11); pv.IsTable() {
		preload = s.asTable(pv)
	} else {
		preload, err = s.NewTable(0, 8)
		if err != nil {
			return nil, err
		}
	}
	if err := s.PinTemp(TableValue(preload)); err != nil {
		return nil, err
	}

	// Preserve existing package table if upgrading from LibPackageSafe -> LibPackage.
	pkg := s.pkgTbl()
	isNewPkg := pkg == nil
	if isNewPkg {
		pkg, err = s.NewTable(0, 10)
		if err != nil {
			return nil, err
		}
	}
	if err := s.PinTemp(TableValue(pkg)); err != nil {
		return nil, err
	}

	upgradePkg := !isNewPkg && allowOS && !s.pkgAllowOS
	prevPath, prevCPath, prevSearchPath, prevLoadLib, prevSearchers := NilValue(), NilValue(), NilValue(), NilValue(), NilValue()
	if upgradePkg {
		savePkgField := func(name string) (Value, error) {
			k, ok := s.LookupString(name)
			if !ok {
				return NilValue(), nil
			}
			v := pkg.RawGetStr(s, k)
			if !v.IsNil() {
				if err := s.PinTemp(v); err != nil {
					return NilValue(), err
				}
			}
			return v, nil
		}
		if prevPath, err = savePkgField("path"); err != nil {
			return nil, err
		}
		if prevCPath, err = savePkgField("cpath"); err != nil {
			return nil, err
		}
		if prevSearchPath, err = savePkgField("searchpath"); err != nil {
			return nil, err
		}
		if prevLoadLib, err = savePkgField("loadlib"); err != nil {
			return nil, err
		}
		if prevSearchers, err = savePkgField("searchers"); err != nil {
			return nil, err
		}
	}

	env := s.GlobalEnv()
	prevRequire, prevPkgGlobal := NilValue(), NilValue()
	if k, ok := s.LookupString("require"); ok {
		prevRequire = env.RawGetStr(s, k)
		if !prevRequire.IsNil() {
			if err := s.PinTemp(prevRequire); err != nil {
				return nil, err
			}
		}
	}
	if setGlobal {
		if k, ok := s.LookupString("package"); ok {
			prevPkgGlobal = env.RawGetStr(s, k)
			if !prevPkgGlobal.IsNil() {
				if err := s.PinTemp(prevPkgGlobal); err != nil {
					return nil, err
				}
			}
		}
	}

	var nativesCP nativeRegistryCheckpoint
	hasNativesCP := isNewPkg || upgradePkg
	if hasNativesCP {
		nativesCP = s.natives.checkpoint()
	}
	var searchers *Table
	addedOS := false
	wroteSearchers := false
	wroteRequire := false
	wrotePkgGlobal := false
	var osStartIdx int64
	restoreField := func(tbl *Table, name string, prev Value) {
		if k, ok := s.LookupString(name); ok {
			tbl.RawSetStr(s, k, prev)
			_ = s.ConsumeMemErr()
		}
	}
	fail := func(err error) (*Table, error) {
		if err == nil {
			err = s.ConsumeMemErr()
		} else {
			_ = s.ConsumeMemErr()
		}
		if err == nil {
			err = s.memError()
		}
		if wrotePkgGlobal {
			restoreField(env, "package", prevPkgGlobal)
		}
		if wroteRequire {
			restoreField(env, "require", prevRequire)
		}
		if upgradePkg {
			if wroteSearchers {
				restoreField(pkg, "searchers", prevSearchers)
			} else if addedOS && searchers != nil {
				searchers.RawSetInt(s, osStartIdx, NilValue())
				searchers.RawSetInt(s, osStartIdx+1, NilValue())
				searchers.RawSetInt(s, osStartIdx+2, NilValue())
				_ = s.ConsumeMemErr()
			}
			restoreField(pkg, "path", prevPath)
			restoreField(pkg, "cpath", prevCPath)
			restoreField(pkg, "searchpath", prevSearchPath)
			restoreField(pkg, "loadlib", prevLoadLib)
		}
		if hasNativesCP {
			s.rollbackNatives(nativesCP)
		}
		return nil, err
	}

	if isNewPkg {
		if err := s.rawSetStrVal(pkg, "loaded", TableValue(loaded)); err != nil {
			return fail(err)
		}
		if err := s.rawSetStrVal(pkg, "preload", TableValue(preload)); err != nil {
			return fail(err)
		}
		if err := s.rawSetStrStr(pkg, "config", string(filepath.Separator)+"\n;\n?\n!\n-\n"); err != nil {
			return fail(err)
		}
	}
	str16, err := s.Intern("path")
	if err != nil {
		return fail(err)
	}
	if pkg.RawGetStr(s, str16).IsNil() {
		if err := s.rawSetStrStr(pkg, "path", defaultLuaPath); err != nil {
			return fail(err)
		}
	}

	str21, err := s.Intern("searchers")
	if err != nil {
		return fail(err)
	}
	if sv := pkg.RawGetStr(s, str21); sv.IsTable() {
		searchers = s.asTable(sv)
	} else {
		searchers, err = s.NewTable(4, 0)
		if err != nil {
			return fail(err)
		}
		if err := s.PinTemp(TableValue(searchers)); err != nil {
			return fail(err)
		}
		searcherPreload := s.allocStaticNative(stdSearcherPreload)
		if searcherPreload.IsNil() || s.memExceeded {
			return fail(nil)
		}
		searchers.RawSetInt(s, 1, searcherPreload)
		if err := s.ConsumeMemErr(); err != nil {
			return fail(err)
		}
		if err := s.rawSetStrVal(pkg, "searchers", TableValue(searchers)); err != nil {
			return fail(err)
		}
		wroteSearchers = true
	}

	if allowOS {
		if err := s.rawSetStrStr(pkg, "cpath", defaultLuaCPath); err != nil {
			return fail(err)
		}
		if !s.pkgAllowOS {
			// Append OS searchers after preload (+ any host AddFS searchers already installed).
			osStartIdx = searchers.Len(s) + 1
			sLua := s.allocStaticNative(stdSearcherLua)
			sC := s.allocStaticNative(stdSearcherC)
			sCRoot := s.allocStaticNative(stdSearcherCRoot)
			if s.memExceeded || sLua.IsNil() || sC.IsNil() || sCRoot.IsNil() {
				return fail(nil)
			}
			searchers.RawSetInt(s, osStartIdx, sLua)
			addedOS = true
			if !s.memExceeded {
				searchers.RawSetInt(s, osStartIdx+1, sC)
			}
			if !s.memExceeded {
				searchers.RawSetInt(s, osStartIdx+2, sCRoot)
			}
			if err := s.ConsumeMemErr(); err != nil {
				return fail(err)
			}
		}
		s.registerStaticFuncs(pkg, stdPackageOSFuncs[:])
		if err := s.ConsumeMemErr(); err != nil {
			return fail(err)
		}
		if (!s.intern.isBootstrapping() || s.applyEnvInSetup) && !s.isNoEnv() {
			if err := s.applyPackageEnvTo(pkg); err != nil {
				return fail(err)
			}
		}
	}

	// Publish _LOADED/_PRELOAD, global require/package, and finally cache loaded.package
	// (matching loadlib.c:luaopen_package + lauxlib.c:luaL_requiref) so failure never caches
	// an incomplete package table without require or leaves partial OS fields on LibPackageSafe.
	if err := s.rawSetStrVal(reg, "_LOADED", TableValue(loaded)); err != nil {
		return fail(err)
	}
	if err := s.rawSetStrVal(reg, "_PRELOAD", TableValue(preload)); err != nil {
		return fail(err)
	}
	s.registerStaticFunc(env, stdRequire)
	if err := s.ConsumeMemErr(); err != nil {
		return fail(err)
	}
	wroteRequire = true
	if setGlobal {
		s.SetGlobal("package", TableValue(pkg))
		if err := s.ConsumeMemErr(); err != nil {
			return fail(err)
		}
		wrotePkgGlobal = true
	}
	if err := s.rawSetStrVal(loaded, "package", TableValue(pkg)); err != nil {
		return fail(err)
	}
	s.pkgRef = pkg.self
	if allowOS {
		s.pkgAllowOS = true
	}
	return pkg, nil
}
