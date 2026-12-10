package vm

import (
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
func (s *State) OpenLibs(mask LibMask) {
	mask = normalizeLibMask(mask)
	toOpen := mask &^ s.openedLibs
	if toOpen == 0 || s.memExceeded {
		return
	}

	if toOpen&LibBase != 0 {
		s.initBaseLib()
		if s.memExceeded {
			return
		}
		s.syncLoadedLib("_G", TableValue(s.GlobalEnv()))
		if s.memExceeded {
			return
		}
		s.openedLibs |= LibBase
	}
	if toOpen&LibBaseFile != 0 {
		s.initBaseFileLib()
		if s.memExceeded {
			return
		}
		s.openedLibs |= LibBaseFile
	}
	if toOpen&LibMath != 0 && !s.openStdTableLib(LibMath, "math", s.initMathLib) {
		return
	}
	if toOpen&LibTable != 0 && !s.openStdTableLib(LibTable, "table", s.initTableLib) {
		return
	}
	if toOpen&LibString != 0 && !s.openStdTableLib(LibString, "string", s.initStringLib) {
		return
	}
	if toOpen&LibUTF8 != 0 && !s.openStdTableLib(LibUTF8, "utf8", s.initUTF8Lib) {
		return
	}
	if toOpen&LibCoroutine != 0 && !s.openStdTableLib(LibCoroutine, "coroutine", s.initCoroLib) {
		return
	}
	if toOpen&LibDebug != 0 && !s.openStdTableLib(LibDebug, "debug", s.initDebugLib) {
		return
	}
	if toOpen&LibIO != 0 && !s.openStdTableLib(LibIO, "io", s.initIOLib) {
		return
	}
	if toOpen&LibOS != 0 && !s.openStdTableLib(LibOS, "os", s.initOSLib) {
		return
	}
	if toOpen&LibPackage != 0 {
		if s.initPackageLibWithMode(true, true) == nil || s.memExceeded {
			return
		}
		s.openedLibs = (s.openedLibs &^ LibPackageSafe) | LibPackage
		if (!s.intern.bootstrapping || s.applyEnvInSetup) && !s.isNoEnv() {
			s.applyPackageEnv()
		}
	} else if toOpen&LibPackageSafe != 0 && s.openedLibs&LibPackage == 0 {
		if s.initPackageLibWithMode(false, true) == nil || s.memExceeded {
			return
		}
		s.openedLibs |= LibPackageSafe
	}
}

func (s *State) pinRuntime(v Value) int {
	if !v.isGCObject() {
		return 0
	}
	return s.Ref(v)
}

func (s *State) unpinRuntime(id int) {
	if id != 0 {
		s.Unref(id)
	}
}

func (s *State) newLibTable(nseq, nrec int) *Table {
	if s.memCtrl {
		t, err := s.TryNewTable(nseq, nrec)
		if err != nil {
			s.memExceeded = true
			return nil
		}
		return t
	}
	return s.NewTable(nseq, nrec)
}

func (s *State) openStdTableLib(bit LibMask, name string, initFn func() *Table) bool {
	if s.memExceeded {
		return false
	}
	var val Value
	fromLoaded := false
	if existing := s.lookupLoadedLib(name); !existing.isFalsy() {
		val = existing
		fromLoaded = true
	} else {
		tbl := initFn()
		if s.memExceeded || tbl == nil {
			return false
		}
		val = TableValue(tbl)
	}
	pinID := s.Ref(val)
	defer s.Unref(pinID)

	prevGlobal := s.GetGlobal(name)
	pinPrev := s.pinRuntime(prevGlobal)
	defer s.unpinRuntime(pinPrev)

	s.SetGlobal(name, val)
	if s.memExceeded {
		return false
	}
	if !fromLoaded {
		s.syncLoadedLib(name, val)
		if s.memExceeded {
			s.SetGlobal(name, prevGlobal)
			return false
		}
	}
	s.openedLibs |= bit
	return true
}

func (s *State) lookupLoadedLib(name string) Value {
	reg := s.registry()
	if reg == nil {
		return NilValue()
	}
	lv := reg.RawGetGoString(s, "_LOADED")
	if !lv.IsTable() {
		return NilValue()
	}
	return s.asTable(lv).RawGetGoString(s, name)
}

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
	pkg := s.initPackageLibWithMode(true, false)
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	if pkg == nil {
		return nil, s.memError()
	}
	s.openedLibs = (s.openedLibs &^ LibPackageSafe) | LibPackage
	if (!s.intern.bootstrapping || s.applyEnvInSetup) && !s.isNoEnv() {
		s.applyPackageEnv()
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
	}
	return []Value{TableValue(pkg)}, nil
}

func nativePreloadPackageSafe(s *State, _ []Value) ([]Value, error) {
	pkg := s.initPackageLibWithMode(false, false)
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
	tbl := s.initCoroLib()
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

func nativePreloadString(s *State, _ []Value) ([]Value, error) {
	tbl := s.initStringLib()
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

func nativePreloadUTF8(s *State, _ []Value) ([]Value, error) {
	tbl := s.initUTF8Lib()
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

func nativePreloadTable(s *State, _ []Value) ([]Value, error) {
	tbl := s.initTableLib()
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

func nativePreloadMath(s *State, _ []Value) ([]Value, error) {
	tbl := s.initMathLib()
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

func nativePreloadIO(s *State, _ []Value) ([]Value, error) {
	tbl := s.initIOLib()
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

func nativePreloadOS(s *State, _ []Value) ([]Value, error) {
	tbl := s.initOSLib()
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

func nativePreloadDebug(s *State, _ []Value) ([]Value, error) {
	tbl := s.initDebugLib()
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{TableValue(tbl)}, nil
}

// PreloadLibs registers lazy loaders for the selected standard libraries into
// package.preload (registry._PRELOAD) without populating globals, mirroring the
// preload bitmask of PUC-Rio Lua 5.5's luaL_openselectedlibs(L, load, preload).
// Libraries already opened in s are skipped.
func (s *State) PreloadLibs(mask LibMask) {
	mask = normalizeLibMask(mask)
	toPreload := mask &^ s.openedLibs
	if toPreload == 0 {
		return
	}
	preload := s.PreloadTable()
	if preload == nil {
		return
	}
	set := func(name string, nf *NativeFunc) {
		preload.RawSetStr(s, s.intern.Intern(name), staticNativeValue(nf.staticIdx))
	}
	if toPreload&LibBase != 0 {
		if mask&LibBaseFile != 0 {
			set("_G", stdPreloadBaseFull)
		} else {
			set("_G", stdPreloadBase)
		}
	}
	if s.openedLibs&(LibPackage|LibPackageSafe) == 0 {
		if toPreload&LibPackage != 0 {
			set("package", stdPreloadPackage)
		} else if toPreload&LibPackageSafe != 0 {
			set("package", stdPreloadPackageSafe)
		}
	}
	if toPreload&LibCoroutine != 0 {
		set("coroutine", stdPreloadCoroutine)
	}
	if toPreload&LibString != 0 {
		set("string", stdPreloadString)
	}
	if toPreload&LibUTF8 != 0 {
		set("utf8", stdPreloadUTF8)
	}
	if toPreload&LibTable != 0 {
		set("table", stdPreloadTable)
	}
	if toPreload&LibMath != 0 {
		set("math", stdPreloadMath)
	}
	if toPreload&LibIO != 0 {
		set("io", stdPreloadIO)
	}
	if toPreload&LibOS != 0 {
		set("os", stdPreloadOS)
	}
	if toPreload&LibDebug != 0 {
		set("debug", stdPreloadDebug)
	}
}

func (s *State) isNoEnv() bool {
	if s.noEnv {
		return true
	}
	reg := s.registry()
	if reg == nil {
		return false
	}
	key, ok := s.LookupString("LUA_NOENV")
	if !ok {
		return false
	}
	return !reg.RawGetStr(s, key).isFalsy()
}

// syncLoadedLib records an opened stdlib in registry._LOADED (creating _LOADED on demand,
// matching luaL_requiref) so module identity survives even before LibPackage is opened or
// if globals are later cleared.
func (s *State) syncLoadedLib(name string, v Value) {
	loaded := s.LoadedTable()
	if loaded == nil || s.memExceeded {
		return
	}
	loaded.RawSetStr(s, s.intern.Intern(name), v)
}

// LoadedTable returns registry._LOADED (creating it on demand, matching luaL_getsubtable).
func (s *State) LoadedTable() *Table {
	reg := s.registry()
	if reg == nil {
		return nil
	}
	key := s.intern.Intern("_LOADED")
	if v := reg.RawGetStr(s, key); v.IsTable() {
		return s.asTable(v)
	}
	t := s.newLibTable(0, 16)
	if t == nil {
		return nil
	}
	pin := s.pinRuntime(TableValue(t))
	defer s.unpinRuntime(pin)
	reg.RawSetStr(s, key, TableValue(t))
	if s.memExceeded {
		return nil
	}
	return t
}

// RequireLib implements Lua 5.5 luaL_requiref(L, modname, openf, glb): if package.loaded[name]
// is absent or falsy, invokes loader(name), caches the returned module (defaulting to true
// when nil/false) in registry._LOADED[name], and sets _G[name] when global is true.
// RequireLib implements Lua 5.5 lauxlib.c:luaL_requiref(L, modname, openf, glb):
// obtains registry._LOADED via GetSubTable, reads _LOADED[name] via Field, and if
// falsy calls loader(name), stores the returned value verbatim into _LOADED[name]
// via SetField, and when global is true assigns _G[name] via SetGlobalMM.
func (s *State) RequireLib(name string, loader *NativeFunc, global bool) (Value, error) {
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if loader != nil {
		for _, uv := range loader.upvals {
			s.PinTemp(uv)
		}
	}
	loaded, _, err := s.GetSubTable(s.registry(), "_LOADED")
	if err != nil {
		return NilValue(), err
	}
	loadedVal := TableValue(loaded)
	s.PinTemp(loadedVal)

	mod, err := s.Field(loadedVal, name)
	if err != nil {
		return NilValue(), err
	}
	if mod.isFalsy() {
		nameLS, err := s.TryIntern(name)
		if err != nil {
			return NilValue(), err
		}
		s.PinTemp(StringValue(nameLS))
		fnVal, err := s.TryAllocNative(loader)
		if err != nil {
			return NilValue(), err
		}
		s.PinTemp(fnVal)
		mod, err = s.Call1(fnVal, StringValue(nameLS))
		if err != nil {
			return NilValue(), err
		}
		s.PinTemp(mod)
		if err := s.SetField(loadedVal, name, mod); err != nil {
			return NilValue(), err
		}
	} else {
		s.PinTemp(mod)
	}
	if global {
		if err := s.SetGlobalMM(name, mod); err != nil {
			return NilValue(), err
		}
	}
	return mod, nil
}

func (s *State) initBaseLib() {
	env := s.GlobalEnv()
	s.SetGlobal("_G", TableValue(env))
	s.SetGlobal("_VERSION", StringValue(s.intern.Intern("Lua 5.5")))

	s.registerStdFunc(env, stdBuiltinPrint)
	s.registerStdFunc(env, stdBuiltinAssert)
	s.registerStdFunc(env, stdBuiltinError)
	s.registerStdFunc(env, stdBuiltinPCall)
	s.registerStdFunc(env, stdBuiltinXPCall)
	s.registerStdFunc(env, stdBuiltinType)
	s.registerStdFunc(env, stdBuiltinToString)
	s.registerStdFunc(env, stdBuiltinToNumber)
	s.registerStdFunc(env, stdBuiltinSelect)
	s.registerStdFunc(env, stdBuiltinRawGet)
	s.registerStdFunc(env, stdBuiltinRawSet)
	s.registerStdFunc(env, stdBuiltinRawEqual)
	s.registerStdFunc(env, stdBuiltinRawLen)
	s.registerStdFunc(env, stdBuiltinSetMetatable)
	s.registerStdFunc(env, stdBuiltinGetMetatable)
	s.registerStdFunc(env, stdBuiltinCollectGarbage)

	s.registerStdFunc(env, stdBuiltinNext)
	s.registerStdFunc(env, stdBuiltinPairs)
	s.registerStdFunc(env, stdBuiltinIPairs)

	s.registerStdFunc(env, stdBuiltinWarn)
	s.registerStdFunc(env, stdBuiltinLoad)
}

func (s *State) initBaseFileLib() {
	env := s.GlobalEnv()
	s.registerStdFunc(env, stdBuiltinLoadFile)
	s.registerStdFunc(env, stdBuiltinDoFile)
}

func (s *State) initMathLib() *Table {
	mathTbl := s.newLibTable(0, 32)
	if mathTbl == nil {
		return nil
	}
	pin := s.pinRuntime(TableValue(mathTbl))
	defer s.unpinRuntime(pin)
	mathTbl.RawSetStr(s, s.intern.Intern("pi"), FloatValue(math.Pi))
	mathTbl.RawSetStr(s, s.intern.Intern("huge"), FloatValue(math.Inf(1)))
	mathTbl.RawSetStr(s, s.intern.Intern("maxinteger"), IntValue(math.MaxInt64))
	mathTbl.RawSetStr(s, s.intern.Intern("mininteger"), IntValue(math.MinInt64))
	s.registerStdFunc(mathTbl, stdBuiltinMathFloor)
	s.registerStdFunc(mathTbl, stdBuiltinMathCeil)
	s.registerStdFunc(mathTbl, stdBuiltinMathAbs)
	s.registerStdFunc(mathTbl, stdBuiltinMathSqrt)
	s.registerStdFunc(mathTbl, stdBuiltinMathSin)
	s.registerStdFunc(mathTbl, stdBuiltinMathCos)
	s.registerStdFunc(mathTbl, stdBuiltinMathTan)
	s.registerStdFunc(mathTbl, stdBuiltinMathAsin)
	s.registerStdFunc(mathTbl, stdBuiltinMathAcos)
	s.registerStdFunc(mathTbl, stdBuiltinMathAtan)
	s.registerStdFunc(mathTbl, stdBuiltinMathDeg)
	s.registerStdFunc(mathTbl, stdBuiltinMathRad)
	s.registerStdFunc(mathTbl, stdBuiltinMathExp)
	s.registerStdFunc(mathTbl, stdBuiltinMathLog)
	s.registerStdFunc(mathTbl, stdBuiltinMathFmod)
	s.registerStdFunc(mathTbl, stdBuiltinMathModf)
	s.registerStdFunc(mathTbl, stdBuiltinMathFrexp)
	s.registerStdFunc(mathTbl, stdBuiltinMathLdexp)
	s.registerStdFunc(mathTbl, stdBuiltinMathMin)
	s.registerStdFunc(mathTbl, stdBuiltinMathMax)
	s.registerStdFunc(mathTbl, stdBuiltinMathToInteger)
	s.registerStdFunc(mathTbl, stdBuiltinMathType)
	s.registerStdFunc(mathTbl, stdBuiltinMathUlt)
	s.registerStdFunc(mathTbl, stdBuiltinMathRandom)
	s.registerStdFunc(mathTbl, stdBuiltinMathRandomSeed)
	return mathTbl
}

func (s *State) initTableLib() *Table {
	tableTbl := s.newLibTable(0, 12)
	if tableTbl == nil {
		return nil
	}
	pin := s.pinRuntime(TableValue(tableTbl))
	defer s.unpinRuntime(pin)
	s.registerStdFunc(tableTbl, stdBuiltinTableCreate)
	s.registerStdFunc(tableTbl, stdBuiltinTableInsert)
	s.registerStdFunc(tableTbl, stdBuiltinTableRemove)
	s.registerStdFunc(tableTbl, stdBuiltinTableConcat)
	s.registerStdFunc(tableTbl, stdBuiltinTableMove)
	s.registerStdFunc(tableTbl, stdBuiltinTablePack)
	s.registerStdFunc(tableTbl, stdBuiltinTableUnpack)
	s.registerStdFunc(tableTbl, stdBuiltinTableSort)
	return tableTbl
}

func (s *State) initStringLib() *Table {
	strTbl := s.newLibTable(0, 20)
	if strTbl == nil {
		return nil
	}
	pinStr := s.pinRuntime(TableValue(strTbl))
	defer s.unpinRuntime(pinStr)

	s.registerStdFunc(strTbl, stdBuiltinStringLen)
	s.registerStdFunc(strTbl, stdBuiltinStringByte)
	s.registerStdFunc(strTbl, stdBuiltinStringChar)
	s.registerStdFunc(strTbl, stdBuiltinStringSub)
	s.registerStdFunc(strTbl, stdBuiltinStringRep)
	s.registerStdFunc(strTbl, stdBuiltinStringReverse)
	s.registerStdFunc(strTbl, stdBuiltinStringLower)
	s.registerStdFunc(strTbl, stdBuiltinStringUpper)
	s.registerStdFunc(strTbl, stdBuiltinStringFormat)
	s.registerStdFunc(strTbl, stdBuiltinStringFind)
	s.registerStdFunc(strTbl, stdBuiltinStringMatch)
	s.registerStdFunc(strTbl, stdBuiltinStringGMatch)
	s.registerStdFunc(strTbl, stdBuiltinStringGSub)
	s.registerStdFunc(strTbl, stdBuiltinStringPack)
	s.registerStdFunc(strTbl, stdBuiltinStringUnpack)
	s.registerStdFunc(strTbl, stdBuiltinStringPackSize)
	s.registerStdFunc(strTbl, stdBuiltinStringDump)
	if s.memExceeded {
		return nil
	}

	strMeta := s.newLibTable(0, 12)
	if strMeta == nil {
		return nil
	}
	pinMeta := s.pinRuntime(TableValue(strMeta))
	defer s.unpinRuntime(pinMeta)
	strMeta.RawSetStr(s, s.intern.tm(TMIndex), TableValue(strTbl))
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
	utf8Tbl := s.newLibTable(0, 8)
	if utf8Tbl == nil {
		return nil
	}
	pin := s.pinRuntime(TableValue(utf8Tbl))
	defer s.unpinRuntime(pin)
	utf8Tbl.RawSetStr(s, s.intern.Intern("charpattern"), StringValue(s.intern.Intern(luastdlib.CharPattern)))
	s.registerStdFunc(utf8Tbl, stdBuiltinUTF8Char)
	s.registerStdFunc(utf8Tbl, stdBuiltinUTF8Codepoint)
	s.registerStdFunc(utf8Tbl, stdBuiltinUTF8Len)
	s.registerStdFunc(utf8Tbl, stdBuiltinUTF8Codes)
	s.registerStdFunc(utf8Tbl, stdBuiltinUTF8Offset)
	return utf8Tbl
}

func (s *State) allocPkgClosure(name string, fn func(*State, []Value) ([]Value, error), pkg Value) (Value, bool) {
	nf := &NativeFunc{
		Name:        name,
		Fn:          fn,
		NumUpvals:   1,
		Collectable: true,
		upvals:      []Value{pkg},
	}
	v, err := s.TryAllocNative(nf)
	nf.upvals = nil
	if err != nil {
		s.memExceeded = true
		return NilValue(), false
	}
	return v, true
}

func (s *State) initPackageLibWithMode(allowOS, setGlobal bool) *Table {
	reg := s.registry()
	if cv := reg.RawGetStr(s, s.intern.Intern("_CLIBS")); !cv.IsTable() {
		clibs := s.newLibTable(0, 0)
		if clibs == nil {
			return nil
		}
		pinClibs := s.pinRuntime(TableValue(clibs))
		reg.RawSetStr(s, s.intern.Intern("_CLIBS"), TableValue(clibs))
		s.unpinRuntime(pinClibs)
		if s.memExceeded {
			return nil
		}
	}
	var loaded, preload *Table
	if lv := reg.RawGetStr(s, s.intern.Intern("_LOADED")); lv.IsTable() {
		loaded = s.asTable(lv)
	} else {
		loaded = s.newLibTable(0, 16)
		if loaded == nil {
			return nil
		}
	}
	pinLoaded := s.pinRuntime(TableValue(loaded))
	defer s.unpinRuntime(pinLoaded)

	if pv := reg.RawGetStr(s, s.intern.Intern("_PRELOAD")); pv.IsTable() {
		preload = s.asTable(pv)
	} else {
		preload = s.newLibTable(0, 8)
		if preload == nil {
			return nil
		}
	}
	pinPreload := s.pinRuntime(TableValue(preload))
	defer s.unpinRuntime(pinPreload)

	// Preserve existing package table if upgrading from LibPackageSafe -> LibPackage.
	pkg := s.pkgTbl()
	if pkg == nil {
		pkg = s.newLibTable(0, 10)
		if pkg == nil {
			return nil
		}
	}
	pinPkg := s.pinRuntime(TableValue(pkg))
	defer s.unpinRuntime(pinPkg)
	if s.memExceeded {
		return nil
	}

	for _, name := range []string{"_G", "math", "table", "string", "os", "io", "coroutine", "debug", "utf8"} {
		if v := s.GetGlobal(name); !v.IsNil() {
			if loaded.RawGetStr(s, s.intern.Intern(name)).IsNil() {
				loaded.RawSetStr(s, s.intern.Intern(name), v)
				if s.memExceeded {
					return nil
				}
			}
		}
	}

	pkg.RawSetStr(s, s.intern.Intern("loaded"), TableValue(loaded))
	if !s.memExceeded {
		pkg.RawSetStr(s, s.intern.Intern("preload"), TableValue(preload))
	}
	if !s.memExceeded && pkg.RawGetStr(s, s.intern.Intern("path")).IsNil() {
		pkg.RawSetStr(s, s.intern.Intern("path"), StringValue(s.intern.Intern(defaultLuaPath)))
	}
	if !s.memExceeded {
		pkg.RawSetStr(s, s.intern.Intern("config"), StringValue(s.intern.Intern(string(filepath.Separator)+"\n;\n?\n!\n-\n")))
	}
	if s.memExceeded {
		return nil
	}

	pkgVal := TableValue(pkg)
	var searchers *Table
	if sv := pkg.RawGetStr(s, s.intern.Intern("searchers")); sv.IsTable() {
		searchers = s.asTable(sv)
	} else {
		searchers = s.newLibTable(4, 0)
		if searchers == nil {
			return nil
		}
		pinSearchers := s.pinRuntime(TableValue(searchers))
		defer s.unpinRuntime(pinSearchers)
		sPreload, ok := s.allocPkgClosure("searcher_preload", nativeSearcherPreload, pkgVal)
		if !ok {
			return nil
		}
		pinSPreload := s.pinRuntime(sPreload)
		searchers.RawSetInt(s, 1, sPreload)
		s.unpinRuntime(pinSPreload)
		if !s.memExceeded {
			pkg.RawSetStr(s, s.intern.Intern("searchers"), TableValue(searchers))
		}
	}
	if s.memExceeded {
		return nil
	}

	if allowOS {
		pkg.RawSetStr(s, s.intern.Intern("cpath"), StringValue(s.intern.Intern(defaultLuaCPath)))
		addedOS := false
		var osStartIdx int64
		if !s.pkgAllowOS {
			// Append OS searchers after preload (+ any host AddFS searchers already installed),
			// each binding 'package' as upvalue #1 (matching loadlib.c:createsearcherstable).
			osStartIdx = searchers.Len(s) + 1
			sLua, ok1 := s.allocPkgClosure("searcher_lua", nativeSearcherLua, pkgVal)
			if !ok1 {
				return nil
			}
			pinSLua := s.pinRuntime(sLua)
			sC, ok2 := s.allocPkgClosure("searcher_c", nativeSearcherC, pkgVal)
			if !ok2 {
				s.unpinRuntime(pinSLua)
				return nil
			}
			pinSC := s.pinRuntime(sC)
			sCRoot, ok3 := s.allocPkgClosure("searcher_croot", nativeSearcherCroot, pkgVal)
			if !ok3 {
				s.unpinRuntime(pinSC)
				s.unpinRuntime(pinSLua)
				return nil
			}
			pinSCRoot := s.pinRuntime(sCRoot)
			searchers.RawSetInt(s, osStartIdx, sLua)
			searchers.RawSetInt(s, osStartIdx+1, sC)
			searchers.RawSetInt(s, osStartIdx+2, sCRoot)
			s.unpinRuntime(pinSCRoot)
			s.unpinRuntime(pinSC)
			s.unpinRuntime(pinSLua)
			addedOS = true
		}
		s.registerStdFunc(pkg, stdBuiltinPackageSearchPath)
		s.registerStdFunc(pkg, stdBuiltinPackageLoadLib)
		if s.memExceeded {
			if addedOS {
				searchers.RawSetInt(s, osStartIdx, NilValue())
				searchers.RawSetInt(s, osStartIdx+1, NilValue())
				searchers.RawSetInt(s, osStartIdx+2, NilValue())
			}
			return nil
		}
		s.pkgAllowOS = true
	}

	loaded.RawSetStr(s, s.intern.Intern("package"), pkgVal)
	reg.RawSetStr(s, s.intern.Intern("_LOADED"), TableValue(loaded))
	reg.RawSetStr(s, s.intern.Intern("_PRELOAD"), TableValue(preload))
	reqVal, ok := s.allocPkgClosure("require", nativeRequire, pkgVal)
	if !ok {
		return nil
	}
	pinReq := s.pinRuntime(reqVal)
	s.GlobalEnv().RawSetStr(s, s.intern.Intern("require"), reqVal)
	s.unpinRuntime(pinReq)
	if setGlobal {
		s.SetGlobal("package", pkgVal)
	}
	if s.memExceeded {
		return nil
	}
	s.pkgRef = pkg.self
	return pkg
}
