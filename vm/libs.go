package vm

import (
	"fmt"
	"math"
	"math/bits"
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

// OpenSelectedLibs mirrors PUC-Rio Lua 5.5's luaL_openselectedlibs(L, load, preload):
// retrieves/creates registry._PRELOAD once via normal table access and keeps it rooted
// across the entire pass, then walks the standard libraries in linit.c order loading
// libraries selected in load (taking precedence over preload) via luaL_requiref and
// registering preload-only libraries into that _PRELOAD table.
func (s *State) OpenSelectedLibs(load, preload LibMask) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	load = normalizeLibMask(load)
	preload = normalizeLibMask(preload)
	if preload&LibBase == 0 {
		preload &^= LibBaseFile
	}
	if s.memExceeded {
		return s.consumeMemErr()
	}
	b := s.enterHostBoundary()
	if err := s.openSelectedLibs(load, preload); err != nil {
		return b.fail(s, err)
	}
	b.restore()
	return nil
}

func (s *State) openSelectedLibs(load, preload LibMask) error {
	reg := s.registry()
	if reg == nil {
		return fmt.Errorf("moelua: registry unavailable")
	}
	// Match linit.c:49,61: acquire _PRELOAD once before the loop and keep it rooted until return.
	preloadVal, err := s.getSubTable(TableValue(reg), "_PRELOAD", 0)
	if err != nil {
		return err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(preloadVal); err != nil {
		return err
	}
	return s.selectLibs(preloadVal, load, preload)
}

// selectLibs is the luaL_openselectedlibs loop over a rooted _PRELOAD table.
func (s *State) selectLibs(preloadVal Value, load, preload LibMask) error {
	// Match PUC-Rio linit.c stdlibs order:
	// _G, package, coroutine, debug, io, math, os, string, table, utf8.
	if load&LibBase != 0 {
		includeFile := load&LibBaseFile != 0
		openBase := stdPreloadBase
		if includeFile {
			openBase = stdPreloadBaseFull
		}
		_, cached, err := s.requireLib("_G", openBase, true)
		if err != nil {
			return err
		}
		if includeFile && cached && s.openedLibs&LibBaseFile == 0 {
			if err := s.openBaseFileLib(); err != nil {
				return err
			}
		}
	} else {
		if load&LibBaseFile != 0 {
			if err := s.openBaseFileLib(); err != nil {
				return err
			}
		}
		if preload&LibBase != 0 {
			nf := stdPreloadBase
			if preload&LibBaseFile != 0 && load&LibBaseFile == 0 {
				nf = stdPreloadBaseFull
			}
			if err := s.setPreloadEntry(preloadVal, "_G", nf); err != nil {
				return err
			}
		}
	}

	if load&LibPackage != 0 {
		if err := s.openPackageViaRequire(true); err != nil {
			return err
		}
	} else if load&LibPackageSafe != 0 {
		if err := s.openPackageViaRequire(false); err != nil {
			return err
		}
	} else if preload&LibPackage != 0 {
		if err := s.setPreloadEntry(preloadVal, "package", stdPreloadPackage); err != nil {
			return err
		}
	} else if preload&LibPackageSafe != 0 {
		if err := s.setPreloadEntry(preloadVal, "package", stdPreloadPackageSafe); err != nil {
			return err
		}
	}

	if (load|preload)&stdTableLibMask == 0 {
		return nil
	}
	for i := range stdTableLibs {
		entry := &stdTableLibs[i]
		if load&entry.bit != 0 {
			if _, _, err := s.requireLib(entry.name, entry.open, true); err != nil {
				return err
			}
		} else if preload&entry.bit != 0 {
			if err := s.setPreloadEntry(preloadVal, entry.name, entry.open); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *State) setPreloadEntry(preloadVal Value, name string, nf *NativeFunc) error {
	val, err := s.staticNative(nf)
	if err != nil {
		return err
	}
	return s.tableSetField(preloadVal, name, val)
}

func (s *State) openPackageViaRequire(allowOS bool) error {
	nf := stdPreloadPackageSafe
	if allowOS {
		nf = stdPreloadPackage
	}
	_, _, err := s.requireLib("package", nf, true)
	return err
}

func (s *State) initTableLibAtomic(initFn func() (*Table, error)) (*Table, error) {
	nativesCP := s.natives.checkpoint()
	tbl, err := initFn()
	if s.collector == nil {
		return nil, ErrStateClosed
	}
	if err != nil || s.memExceeded || s.curCloseSelf() {
		s.rollbackNatives(nativesCP)
		if merr := s.consumeMemErr(); err == nil {
			err = merr
		}
		return nil, err
	}
	return tbl, nil
}

type stdTableLibSpec struct {
	bit  LibMask
	name string
	open *NativeFunc
}

const (
	stdTableLibMask = LibCoroutine | LibDebug | LibIO | LibMath | LibOS | LibString | LibTable | LibUTF8
	_               = uint(LibCoroutine - (1 << 5))
	_               = uint((1 << 5) - LibCoroutine)
	_               = uint(LibDebug - (1 << 12))
	_               = uint((1 << 12) - LibDebug)
)

var stdTableLibs = [...]stdTableLibSpec{
	{LibCoroutine, "coroutine", stdPreloadCoroutine},
	{LibDebug, "debug", stdPreloadDebug},
	{LibIO, "io", stdPreloadIO},
	{LibMath, "math", stdPreloadMath},
	{LibOS, "os", stdPreloadOS},
	{LibString, "string", stdPreloadString},
	{LibTable, "table", stdPreloadTable},
	{LibUTF8, "utf8", stdPreloadUTF8},
}

// stdTableLibByBit maps bit offset (LibCoroutine=5 .. LibDebug=12) to its index in stdTableLibs.
var stdTableLibByBit = [8]uint8{0, 5, 7, 6, 3, 2, 4, 1}

// Standard loaders return exactly their module, so they use the single-return FastFn path.
var (
	stdPreloadBase        = &NativeFunc{Name: "luaopen_base", FastFn: nativePreloadBase}
	stdPreloadBaseFull    = &NativeFunc{Name: "luaopen_base", FastFn: nativePreloadBaseFull}
	stdPreloadPackage     = &NativeFunc{Name: "luaopen_package", FastFn: nativePreloadPackage}
	stdPreloadPackageSafe = &NativeFunc{Name: "luaopen_package", FastFn: nativePreloadPackageSafe}
	stdPreloadCoroutine   = &NativeFunc{Name: "luaopen_coroutine", FastFn: nativePreloadCoroutine}
	stdPreloadString      = &NativeFunc{Name: "luaopen_string", FastFn: nativePreloadString}
	stdPreloadUTF8        = &NativeFunc{Name: "luaopen_utf8", FastFn: nativePreloadUTF8}
	stdPreloadTable       = &NativeFunc{Name: "luaopen_table", FastFn: nativePreloadTable}
	stdPreloadMath        = &NativeFunc{Name: "luaopen_math", FastFn: nativePreloadMath}
	stdPreloadIO          = &NativeFunc{Name: "luaopen_io", FastFn: nativePreloadIO}
	stdPreloadOS          = &NativeFunc{Name: "luaopen_os", FastFn: nativePreloadOS}
	stdPreloadDebug       = &NativeFunc{Name: "luaopen_debug", FastFn: nativePreloadDebug}
)

func nativePreloadBase(s *State, _ []Value) (Value, error) {
	v, err := s.openBaseLib(false)
	if err != nil {
		return NilValue(), err
	}
	s.openedLibs &^= LibBaseFile
	return v, nil
}

func nativePreloadBaseFull(s *State, _ []Value) (Value, error) {
	v, err := s.openBaseLib(true)
	if err != nil {
		return NilValue(), err
	}
	s.openedLibs |= LibBaseFile
	return v, nil
}

func tableModule(tbl *Table, err error) (Value, error) {
	if err != nil {
		return NilValue(), err
	}
	return TableValue(tbl), nil
}

func nativePreloadPackage(s *State, _ []Value) (Value, error) {
	return tableModule(s.openPackageLib(true))
}

func nativePreloadPackageSafe(s *State, _ []Value) (Value, error) {
	return tableModule(s.openPackageLib(false))
}

func nativePreloadCoroutine(s *State, _ []Value) (Value, error) {
	return tableModule(s.initTableLibAtomic(s.initCoroLib))
}

func nativePreloadString(s *State, _ []Value) (Value, error) {
	return tableModule(s.openStringLib())
}

func nativePreloadUTF8(s *State, _ []Value) (Value, error) {
	return tableModule(s.initTableLibAtomic(s.initUTF8Lib))
}

func nativePreloadTable(s *State, _ []Value) (Value, error) {
	return tableModule(s.initTableLibAtomic(s.initTableLib))
}

func nativePreloadMath(s *State, _ []Value) (Value, error) {
	return tableModule(s.initTableLibAtomic(s.initMathLib))
}

func nativePreloadIO(s *State, _ []Value) (Value, error) {
	return tableModule(s.openIOLib())
}

func nativePreloadOS(s *State, _ []Value) (Value, error) {
	return tableModule(s.initTableLibAtomic(s.initOSLib))
}

func nativePreloadDebug(s *State, _ []Value) (Value, error) {
	return tableModule(s.initTableLibAtomic(s.initDebugLib))
}

// PreloadLibs registers lazy loaders for the selected standard libraries into
// package.preload (registry._PRELOAD) via normal table access without populating
// globals, mirroring luaL_openselectedlibs(L, 0, mask). Repeated calls restore
// deleted preload entries even for libraries already opened on s.
func (s *State) PreloadLibs(mask LibMask) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	mask = normalizeLibMask(mask)
	if mask&LibBase == 0 {
		mask &^= LibBaseFile
	}
	if s.memExceeded {
		return s.consumeMemErr()
	}
	// Fast path: unlimited heap and neither registry nor _PRELOAD has a metatable, so no
	// metamethods or emergency-GC finalizers can run.
	if mask != 0 && !s.allocCanFail() {
		if reg := s.registry(); reg != nil {
			if preloadTbl, ok := s.rawPreloadTable(reg); ok {
				return s.preloadLibsRaw(preloadTbl, mask)
			}
		}
	}
	return s.OpenSelectedLibs(0, mask)
}

func (s *State) setPreloadRaw(preloadTbl *Table, name string, nf *NativeFunc) error {
	val, err := s.staticNative(nf)
	if err != nil {
		return err
	}
	if ls, _ := s.intern.findShort(name, true); ls != nil {
		if _, hit := preloadTbl.trySetExistingStr(s, ls, val); hit {
			return nil
		}
		return preloadTbl.RawSetStr(s, ls, val)
	}
	return s.rawSetStrVal(preloadTbl, name, val)
}

func (s *State) preloadLibsRaw(preloadTbl *Table, mask LibMask) error {
	if mask&^stdTableLibMask != 0 {
		if mask&LibBase != 0 {
			nf := stdPreloadBase
			if mask&LibBaseFile != 0 {
				nf = stdPreloadBaseFull
			}
			if err := s.setPreloadRaw(preloadTbl, "_G", nf); err != nil {
				return err
			}
		}
		if mask&LibPackage != 0 {
			if err := s.setPreloadRaw(preloadTbl, "package", stdPreloadPackage); err != nil {
				return err
			}
		} else if mask&LibPackageSafe != 0 {
			if err := s.setPreloadRaw(preloadTbl, "package", stdPreloadPackageSafe); err != nil {
				return err
			}
		}
	}
	rest := mask & stdTableLibMask
	if rest == 0 {
		return nil
	}
	if rest&(rest-1) == 0 {
		entry := &stdTableLibs[stdTableLibByBit[bits.TrailingZeros32(uint32(rest))-5]]
		return s.setPreloadRaw(preloadTbl, entry.name, entry.open)
	}
	for i := range stdTableLibs {
		entry := &stdTableLibs[i]
		if rest&entry.bit != 0 {
			if err := s.setPreloadRaw(preloadTbl, entry.name, entry.open); err != nil {
				return err
			}
		}
	}
	return nil
}

// SetPreload registers loader into registry._PRELOAD[name] (or clears the entry when
// loader is nil) using normal metamethod-aware table access on registry and _PRELOAD.
func (s *State) SetPreload(name string, loader *NativeFunc) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	reg := s.registry()
	if reg == nil {
		return fmt.Errorf("moelua: registry unavailable")
	}
	if s.memExceeded {
		return s.consumeMemErr()
	}
	if preloadTbl, ok := s.rawPreloadTable(reg); ok {
		preloadVal := TableValue(preloadTbl)
		if loader == nil {
			if _, found := s.LookupString(name); !found {
				return nil
			}
			return s.tableSetField(preloadVal, name, NilValue())
		}
		val, err := s.NewNative(loader)
		if err != nil {
			return err
		}
		if !s.gcNeedsCheck() {
			// Neither GC finalizers nor metamethods can run here, so skip the host boundary.
			s.clearGCCheckArmed()
			if !s.allocCanFail() {
				ls, ierr := s.InternKey(name)
				if ierr != nil {
					return ierr
				}
				return preloadTbl.RawSetStr(s, ls, val)
			}
			return s.tableSetField(preloadVal, name, val)
		}
		// A GC step is due and may run __gc finalizers (which could even install metatables
		// on _PRELOAD); protect both the GC step and the subsequent table write.
		b := s.enterHostBoundary()
		mark := s.PinTempMark()
		if err := s.PinTemp(preloadVal, val); err != nil {
			s.UnpinTemp(mark)
			return b.fail(s, err)
		}
		err = s.GCCheckHostVal(val)
		if err == nil {
			err = s.tableSetField(preloadVal, name, val)
		}
		s.UnpinTemp(mark)
		if err != nil {
			return b.fail(s, err)
		}
		b.restore()
		return nil
	}
	b := s.enterHostBoundary()
	if err := s.setPreload(reg, name, loader); err != nil {
		return b.fail(s, err)
	}
	b.restore()
	return nil
}

func (s *State) setPreload(reg *Table, name string, loader *NativeFunc) error {
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	preloadVal, err := s.getSubTable(TableValue(reg), "_PRELOAD", 0)
	if err != nil {
		return err
	}
	if err := s.PinTemp(preloadVal); err != nil {
		return err
	}
	val := NilValue()
	if loader != nil {
		val, err = s.NewNative(loader)
		if err != nil {
			return err
		}
		if err := s.GCCheckHostVal(val); err != nil {
			return err
		}
		if err := s.PinTemp(val); err != nil {
			return err
		}
	}
	return s.tableSetField(preloadVal, name, val)
}

// rawPreloadTable returns registry._PRELOAD when neither the registry nor that table has a
// metatable, so reading and writing it cannot call back into Lua.
func (s *State) rawPreloadTable(reg *Table) (*Table, bool) {
	if reg.hasMeta() {
		return nil, false
	}
	key, _ := s.intern.findShort("_PRELOAD", true)
	if key == nil {
		return nil, false
	}
	pv := reg.RawGetStr(s, key)
	if !pv.IsTable() {
		return nil, false
	}
	t := s.asTable(pv)
	if t.hasMeta() {
		return nil, false
	}
	return t, true
}

// checkNoEnv reads registry["LUA_NOENV"] via normal metamethod-aware access
// (matching PUC-Rio loadlib.c:noenv).
func (s *State) checkNoEnv() (bool, error) {
	reg := s.registry()
	if reg == nil {
		return false, nil
	}
	v, err := s.tableGetFieldNoAllocMiss(TableValue(reg), "LUA_NOENV")
	if err != nil {
		return false, err
	}
	return !v.IsFalsy(), nil
}

// getSubTable mirrors PUC-Rio lauxlib.c:luaL_getsubtable(L, idx, fname).
func (s *State) getSubTable(obj Value, name string, nrec int) (Value, error) {
	v, _, err := s.getSubTableStatus(obj, name, nrec, false)
	return v, err
}

// getSubTableStatus mirrors PUC-Rio lauxlib.c:luaL_getsubtable(L, idx, fname):
// reads obj[name] via normal metamethod-aware access; if the result is a table,
// returns (tblVal, true, nil); otherwise allocates a fresh empty table (with optional
// record capacity hint nrec, or an unshaped dict-mode empty table when dict is true),
// assigns obj[name] = tblVal via normal metamethod-aware access, and returns the live
// slot Value (preserving any debug.setlocal replacement performed during __gc or
// __newindex) along with (false, nil).
func (s *State) getSubTableStatus(obj Value, name string, nrec int, dict bool) (Value, bool, error) {
	var ls *LuaString
	if obj.IsTable() && len(name) <= maxShortStringLen {
		if found, _ := s.intern.findShort(name, true); found != nil {
			t := s.asTable(obj)
			v := t.RawGetStr(s, found)
			if v.IsTable() {
				return v, true, nil
			}
			ls = found
			if !v.IsNil() || !t.hasMeta() {
				mark := s.PinTempMark()
				defer s.UnpinTemp(mark)
				if err := s.PinTemp(obj, StringValue(ls)); err != nil {
					return NilValue(), false, err
				}
				return s.createSubTable(obj, ls, nrec, dict)
			}
			mark := s.PinTempMark()
			defer s.UnpinTemp(mark)
			if err := s.PinTemp(obj, StringValue(ls)); err != nil {
				return NilValue(), false, err
			}
			v, err := s.finishGetExposed(obj, StringValue(ls))
			if err != nil {
				return NilValue(), false, err
			}
			if v.IsTable() {
				return v, true, nil
			}
			return s.createSubTable(obj, ls, nrec, dict)
		}
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(obj); err != nil {
		return NilValue(), false, err
	}
	var err error
	ls, err = s.InternKey(name)
	if err != nil {
		return NilValue(), false, err
	}
	if err := s.PinTemp(StringValue(ls)); err != nil {
		return NilValue(), false, err
	}
	v, err := s.tableGetStrExposed(obj, ls)
	if err != nil {
		return NilValue(), false, err
	}
	if v.IsTable() {
		return v, true, nil
	}
	return s.createSubTable(obj, ls, nrec, dict)
}

func (s *State) createSubTable(obj Value, ls *LuaString, nrec int, dict bool) (Value, bool, error) {
	var (
		t   *Table
		err error
	)
	if dict {
		t, err = s.newEmptyDictTable()
	} else {
		t, err = s.NewTable(0, nrec)
	}
	if err != nil {
		return NilValue(), false, err
	}
	tVal := TableValue(t)
	// Match lauxlib.c:1005 -> lapi.c:792-800: lua_newtable pushes the new table onto
	// the active frame slot before running luaC_checkGC so a __gc finalizer observes
	// and can replace the slot via debug.setlocal prior to lua_setfield.
	if s.gcNeedsCheck() {
		tVal, err = s.gcStepOnNativeSlot(tVal, NilValue(), false)
		if err != nil {
			return NilValue(), false, err
		}
	} else {
		s.clearGCCheckArmed()
	}
	if err := s.PinTemp(tVal); err != nil {
		return NilValue(), false, err
	}
	if obj.IsTable() && !s.asTable(obj).hasMeta() {
		if err := s.asTable(obj).RawSetStr(s, ls, tVal); err != nil {
			return NilValue(), false, err
		}
		return tVal, false, nil
	}
	// Match lauxlib.c:1005-1007: keep the newly created table on the active frameNative
	// stack while lua_setfield exposes a copy of the table plus the field key to __newindex.
	pushedTh, keptSlot, err := s.pushCurNativeSlot(tVal)
	if err != nil {
		return NilValue(), false, err
	}
	if err := s.tableSetStrMode(obj, ls, tVal, tableStrSetExposeValAndKey); err != nil {
		return NilValue(), false, err
	}
	if pushedTh != nil {
		tVal = popNativeSlot(s, pushedTh, keptSlot, tVal)
	}
	return tVal, false, nil
}

// tryRequireLibHit resolves a cached truthy RequireLib hit without a loader descriptor or
// host boundary when registry and _LOADED have no metatables and (if global) _G already
// holds a non-nil entry for name. On miss it returns any plain _LOADED table already found
// so the caller avoids repeating the registry._LOADED lookup.
func (s *State) tryRequireLibHit(name string, global bool) (Value, *Table, bool) {
	if s.IsClosed() || s.memExceeded || len(name) > maxShortStringLen {
		return NilValue(), nil, false
	}
	reg := s.registry()
	if reg == nil || reg.hasMeta() {
		return NilValue(), nil, false
	}
	loadedKey, _ := s.intern.findShort("_LOADED", true)
	if loadedKey == nil {
		return NilValue(), nil, false
	}
	lv := reg.RawGetStr(s, loadedKey)
	if !lv.IsTable() {
		return NilValue(), nil, false
	}
	loaded := s.asTable(lv)
	if loaded.hasMeta() {
		return NilValue(), nil, false
	}
	nameKey, _ := s.intern.findShort(name, true)
	if nameKey == nil {
		return NilValue(), loaded, false
	}
	mod := loaded.RawGetStr(s, nameKey)
	if mod.IsFalsy() {
		return NilValue(), loaded, false
	}
	if global {
		envVal := s.globalEnvValue()
		if !envVal.IsTable() {
			return NilValue(), loaded, false
		}
		env := s.asTable(envVal)
		if _, hit := env.trySetExistingStr(s, nameKey, mod); !hit {
			return NilValue(), loaded, false
		}
	}
	return mod, loaded, true
}

// RequireLib implements Lua 5.5 luaL_requiref(L, modname, openf, glb): retrieves the
// _LOADED subtable via normal registry access, checks _LOADED[name] via normal table
// access, and if falsy invokes loader(name) for a single result (preserving nil/false)
// and stores that exact result back into the pre-call _LOADED table. When global is
// true, assigns _G[name] = mod via normal global table access.
func (s *State) RequireLib(name string, loader *NativeFunc, global bool) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	if loader == nil {
		return NilValue(), fmt.Errorf("moelua: RequireLib %q requires a non-nil loader", name)
	}
	mod, preLoaded, ok := s.tryRequireLibHit(name, global)
	if ok {
		return mod, nil
	}
	b := s.enterHostBoundary()
	// Host-supplied *NativeFunc descriptors must never be retained permanently in State.natives;
	// static registration is reserved for internal stdlib loaders.
	mod, _, err := s.requireLibDynamic(name, rawRequireLoader{nf: loader}, global, preLoaded)
	if err != nil {
		return NilValue(), b.fail(s, err)
	}
	b.restore()
	return mod, nil
}

// RequireLibOwner implements Lua 5.5 luaL_requiref for typed host wrappers (such as
// *moelua.State) without allocating a transient ArenaNative or GoRefs entry on the loader
// call (matching C lua_pushcfunction / LUA_VLCF).
func (s *State) RequireLibOwner[H any](name string, loader func(H, []Value) ([]Value, error), global bool) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	if loader == nil {
		return NilValue(), fmt.Errorf("moelua: RequireLib %q requires a non-nil loader", name)
	}
	mod, preLoaded, ok := s.tryRequireLibHit(name, global)
	if ok {
		return mod, nil
	}
	b := s.enterHostBoundary()
	mod, _, err := s.requireLibDynamic(name, ownerRequireLoader[H](loader), global, preLoaded)
	if err != nil {
		return NilValue(), b.fail(s, err)
	}
	b.restore()
	return mod, nil
}

func (s *State) requireLib(name string, loader *NativeFunc, global bool) (Value, bool, error) {
	return s.requireLibWith(name, loader, nil, global, nil)
}

func (s *State) requireLibDynamic(name string, dyn requireLoader, global bool, preLoaded *Table) (Value, bool, error) {
	return s.requireLibWith(name, nil, dyn, global, preLoaded)
}

func (s *State) requireLibWith(name string, staticLoader *NativeFunc, dynLoader requireLoader, global bool, preLoaded *Table) (Value, bool, error) {
	if s.memExceeded {
		return NilValue(), false, s.consumeMemErr()
	}
	var loadedVal Value
	if preLoaded != nil {
		loadedVal = TableValue(preLoaded)
	} else {
		reg := s.registry()
		if reg == nil {
			return NilValue(), false, fmt.Errorf("moelua: registry unavailable")
		}
		var err error
		loadedVal, err = s.getSubTable(TableValue(reg), "_LOADED", 16)
		if err != nil {
			return NilValue(), false, err
		}
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(loadedVal); err != nil {
		return NilValue(), false, err
	}
	nameLS, err := s.InternKey(name)
	if err != nil {
		return NilValue(), false, err
	}
	nameVal := StringValue(nameLS)
	if err := s.PinTemp(nameVal); err != nil {
		return NilValue(), false, err
	}
	mod, err := s.tableGetStr(loadedVal, nameLS)
	if err != nil {
		return NilValue(), false, err
	}
	if staticLoader == stdPreloadPackage && mod.IsTable() {
		// LibPackageSafe -> LibPackage: upgrade a genuine safe package table in place,
		// including the final _G.package write, inside one rollback scope.
		if pkg := s.asTable(mod); pkg.isSafePkg() {
			// Replace loadedVal at mark with mod so pkg stays rooted without consuming
			// another temp-root slot (while nameVal, if dynamic, stays rooted after it).
			s.setTempRoot(mark, mod)
			return mod, true, s.upgradePackageLibAndBindGlobal(pkg, nameLS)
		}
	}
	return s.finishRequireLib(loadedVal, mark, nameLS, nameVal, mod, staticLoader, dynLoader, global)
}

func (s *State) finishRequireLib(loadedVal Value, loadedSlot int, nameLS *LuaString, nameVal, mod Value, staticLoader *NativeFunc, dynLoader requireLoader, global bool) (Value, bool, error) {
	cached := !mod.IsFalsy()
	if !cached {
		// Match lauxlib.c:1026 -> lapi.c:581: lua_pushstring(L, modname) runs luaC_checkGC
		// before invoking the loader (cache hits skip this step).
		if err := s.GCCheckHostVal(nameVal); err != nil {
			return NilValue(), false, err
		}
		var (
			args [1]Value
			err  error
		)
		fnVal := NilValue()
		args[0] = nameVal
		if staticLoader != nil {
			fnVal, err = s.staticNative(staticLoader)
			if err != nil {
				return NilValue(), false, err
			}
		} else if raw, ok := dynLoader.(rawRequireLoader); ok {
			if idx, registered := s.natives.byFunc[raw.nf]; registered {
				fnVal = staticNativeValue(idx)
			} else if s.hasFlatIntrinsicKind(raw.nf.Intrinsic) {
				fnVal, err = s.allocArenaNative(raw.materialize(), 0, nil)
				if err != nil {
					return NilValue(), false, err
				}
				if err = s.PinTemp(fnVal); err != nil {
					return NilValue(), false, err
				}
			}
		}
		if !fnVal.IsNil() {
			mod, err = s.call1OnThreadMode(s.cur(), fnVal, args[:], false)
			if err != nil {
				return NilValue(), false, err
			}
		} else {
			th := s.cur()
			slotIdx, perr := s.pushRequireLoader(requireLoaderSlot{
				loader: dynLoader,
				thread: th.self,
				cfIdx:  int32(th.nframe),
			})
			if perr != nil {
				return NilValue(), false, perr
			}
			mod, err = s.call1OnThreadMode(th, hostRequireLoaderVal, args[:], false)
			s.popRequireLoader(slotIdx)
			if err != nil {
				return NilValue(), false, err
			}
		}
		if err := s.PinTemp(mod); err != nil {
			return NilValue(), false, err
		}
		if err := s.tableSetStr(loadedVal, nameLS, mod); err != nil {
			return NilValue(), false, err
		}
	} else if global {
		if err := s.PinTemp(mod); err != nil {
			return NilValue(), false, err
		}
	}
	if global {
		// Match lua_remove(L, -2) before lua_setglobal (lauxlib.c:1031-1035):
		// release loadedVal (at loadedSlot) from temp roots without disturbing nameVal/mod.
		s.clearTempRoot(loadedSlot)
		if err := s.tableSetStr(s.globalEnvValue(), nameLS, mod); err != nil {
			return NilValue(), false, err
		}
	}
	return mod, cached, nil
}

func (s *State) resolveExistingMetatable(name string, existing Value) (*Table, bool, error) {
	if existing.IsTable() {
		return s.asTable(existing), false, nil
	}
	return nil, false, fmt.Errorf("moelua: metatable name %q already in use by %s value", name, existing.TypeName())
}

// GetMetatableByName retrieves a named metatable from the Lua registry via normal
// metamethod-aware table access (matching PUC-Rio luaL_getmetatable). Returns
// (nil, nil) if registry[name] is absent or not a table.
func (s *State) GetMetatableByName(name string) (*Table, error) {
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	reg := s.registry()
	if reg == nil {
		return nil, nil
	}
	if !reg.hasMeta() {
		ls, ok := s.LookupString(name)
		if !ok {
			return nil, nil
		}
		if existing := reg.RawGetStr(s, ls); existing.IsTable() {
			return s.asTable(existing), nil
		}
		return nil, nil
	}
	b := s.enterHostBoundary()
	v, err := s.tableGetField(TableValue(reg), name)
	if err != nil {
		return nil, b.fail(s, err)
	}
	b.restore()
	if v.IsTable() {
		return s.asTable(v), nil
	}
	return nil, nil
}

// matchMetatableByName reports whether uMeta rawequals registry[name] via normal
// metamethod-aware registry access, keeping v and uMeta rooted across any __index call.
func (s *State) matchMetatableByName(v Value, uMeta *Table, name string) (bool, error) {
	reg := s.registry()
	if reg == nil || uMeta == nil {
		return false, nil
	}
	if !reg.hasMeta() {
		ls, ok := s.LookupString(name)
		if !ok {
			return false, nil
		}
		existing := reg.RawGetStr(s, ls)
		return existing.IsTable() && s.asTable(existing) == uMeta, nil
	}
	mark := s.PinTempMark()
	if err := s.PinTemp(v, TableValue(uMeta)); err != nil {
		s.UnpinTemp(mark)
		return false, err
	}
	got, err := s.tableGetField(TableValue(reg), name)
	s.UnpinTemp(mark)
	if err != nil {
		return false, err
	}
	return got.IsTable() && s.asTable(got) == uMeta, nil
}

// MatchMetatableByName reports whether uMeta matches registry[name] via normal
// metamethod-aware registry access inside a host boundary, keeping v and uMeta rooted.
func (s *State) MatchMetatableByName(v Value, uMeta *Table, name string) (bool, error) {
	if s.IsClosed() {
		return false, ErrStateClosed
	}
	reg := s.registry()
	if reg == nil || uMeta == nil {
		return false, nil
	}
	if !reg.hasMeta() {
		return s.matchMetatableByName(v, uMeta, name)
	}
	b := s.enterHostBoundary()
	matched, err := s.matchMetatableByName(v, uMeta, name)
	if err != nil {
		return false, b.fail(s, err)
	}
	b.restore()
	return matched, nil
}

// NewMetatable creates and registers a named metatable in the Lua registry
// (matching PUC-Rio luaL_newmetatable). Registry lookup and insertion use normal
// metamethod-aware table access. If registry[name] is already a table, returns
// (existing, false, nil). If registry[name] holds a non-nil, non-table value
// (including false), preserves the existing value and returns a name-conflict error.
// Otherwise allocates a new table with __name = name, stores it at registry[name],
// and returns (mt, true, nil).
func (s *State) NewMetatable(name string) (*Table, bool, error) {
	if s.IsClosed() {
		return nil, false, ErrStateClosed
	}
	reg := s.registry()
	if reg == nil {
		return nil, false, fmt.Errorf("moelua: registry unavailable")
	}
	if s.memExceeded {
		return nil, false, s.consumeMemErr()
	}
	if !reg.hasMeta() {
		var shortKey *LuaString
		if len(name) <= maxShortStringLen {
			if key, _ := s.intern.findShort(name, true); key != nil {
				if existing := reg.RawGetStr(s, key); !existing.IsNil() {
					return s.resolveExistingMetatable(name, existing)
				}
				shortKey = key
			}
		}
		if !s.allocCanFail() && !s.gcNeedsCheck() {
			key := shortKey
			if key == nil {
				var err error
				key, err = s.InternKey(name)
				if err != nil {
					return nil, false, err
				}
				// Long strings (len > maxShortStringLen) were not probed above; freshly
				// interned short strings cannot already exist in reg.
				if len(name) > maxShortStringLen {
					if existing := reg.RawGetStr(s, key); !existing.IsNil() {
						return s.resolveExistingMetatable(name, existing)
					}
				}
			}
			mt, err := s.NewTable(0, 2)
			if err != nil {
				return nil, false, err
			}
			if !s.gcNeedsCheck() {
				nameKey, err := s.InternKey("__name")
				if err != nil {
					return nil, false, err
				}
				if !s.gcNeedsCheck() {
					s.clearGCCheckArmed()
					if err := mt.RawSetStr(s, nameKey, StringValue(key)); err != nil {
						return nil, false, err
					}
					if err := reg.RawSetStr(s, key, TableValue(mt)); err != nil {
						return nil, false, err
					}
					return mt, true, nil
				}
			}
			b := s.enterHostBoundary()
			mark := s.PinTempMark()
			if err := s.PinTemp(StringValue(key)); err != nil {
				s.UnpinTemp(mark)
				return nil, false, b.fail(s, err)
			}
			mt, err = s.finishNewMetatable(reg, key, mt)
			s.UnpinTemp(mark)
			if err != nil {
				return nil, false, b.fail(s, err)
			}
			b.restore()
			return mt, true, nil
		}
	}
	b := s.enterHostBoundary()
	mt, created, err := s.newMetatable(reg, name)
	if err != nil {
		return nil, false, b.fail(s, err)
	}
	b.restore()
	return mt, created, nil
}

func (s *State) newMetatable(reg *Table, name string) (*Table, bool, error) {
	key, err := s.InternKey(name)
	if err != nil {
		return nil, false, err
	}
	regVal := TableValue(reg)
	keyVal := StringValue(key)

	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(keyVal); err != nil {
		return nil, false, err
	}
	existing, err := s.tableGetStr(regVal, key)
	if err != nil {
		return nil, false, err
	}
	if !existing.IsNil() {
		return s.resolveExistingMetatable(name, existing)
	}
	mt, err := s.NewTable(0, 2)
	if err != nil {
		return nil, false, err
	}
	mt, err = s.finishNewMetatable(reg, key, mt)
	if err != nil {
		return nil, false, err
	}
	return mt, true, nil
}

func (s *State) finishNewMetatable(reg *Table, key *LuaString, mt *Table) (*Table, error) {
	keyVal := StringValue(key)
	mtVal := TableValue(mt)
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.GCCheckHostVal(mtVal); err != nil {
		return nil, err
	}
	if err := s.PinTemp(mtVal); err != nil {
		return nil, err
	}
	nameKey, err := s.InternKey("__name")
	if err != nil {
		return nil, err
	}
	if err := s.PinTemp(StringValue(nameKey)); err != nil {
		return nil, err
	}
	if err := mt.RawSetStr(s, nameKey, keyVal); err != nil {
		return nil, err
	}
	if err := s.tableSetStr(TableValue(reg), key, mtVal); err != nil {
		return nil, err
	}
	return mt, nil
}

var (
	// Ordered identically to PUC-Rio lbaselib.c:509-537 (base_funcs) so __newindex
	// observes the exact same field order and _G/_VERSION placeholder sequence.
	stdBasePreFileFuncs = [...]NativeFunc{
		{Name: "assert", Fn: nativeAssert},
		{Name: "collectgarbage", Fn: nativeCollectGarbage},
	}
	stdBaseDoFile       = &NativeFunc{Name: "dofile", Intrinsic: intrDoFile}
	stdBaseMidFileFuncs = [...]NativeFunc{
		{Name: "error", Fn: nativeError},
		{Name: "getmetatable", Fn: nativeGetMetatable},
		{Name: "ipairs", Fn: nativeIPairs},
	}
	stdBaseLoadFile      = &NativeFunc{Name: "loadfile", Fn: nativeLoadFile}
	stdBasePostFileFuncs = [...]NativeFunc{
		{Name: "load", Fn: nativeLoad},
	}
	// stdNext and stdIPairsIter bind Fn in init() to avoid a package initialization
	// cycle through intrPairs -> coldOpImpl -> stdNext.
	stdNext          = &NativeFunc{Name: "next", Intrinsic: intrNext}
	stdIPairsIter    = &NativeFunc{Name: "ipairs_iter", Intrinsic: intrIPairsIter}
	stdBaseTailFuncs = [...]NativeFunc{
		{Name: "pairs", Intrinsic: intrPairs},
		{Name: "pcall", Intrinsic: intrPCall},
		{Name: "print", Fn: nativePrint},
		{Name: "warn", Fn: nativeWarn},
		{Name: "rawequal", Fn: nativeRawEqual},
		{Name: "rawlen", Fn: nativeRawLen, Intrinsic: intrRawLen},
		{Name: "rawget", Fn: nativeRawGet, Intrinsic: intrRawGet},
		{Name: "rawset", Fn: nativeRawSet, Intrinsic: intrRawSet},
		{Name: "select", Fn: nativeSelect, Intrinsic: intrSelect},
		{Name: "setmetatable", Fn: nativeSetMetatable},
		{Name: "tonumber", Fn: nativeToNumber},
		{Name: "tostring", Fn: nativeToString},
		{Name: "type", Fn: nativeType, Intrinsic: intrType},
		{Name: "xpcall", Intrinsic: intrXPCall},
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

func init() {
	stdNext.Fn = nativeNext
	stdIPairsIter.Fn = nativeIPairsIter
}

func (s *State) openBaseLib(includeFile bool) (Value, error) {
	envVal := s.globalEnvValue()
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(envVal); err != nil {
		return NilValue(), err
	}
	if err := s.setStaticFuncs(envVal, stdBasePreFileFuncs[:]); err != nil {
		return NilValue(), err
	}
	if includeFile {
		if err := s.setStaticFunc(envVal, stdBaseDoFile); err != nil {
			return NilValue(), err
		}
	}
	if err := s.setStaticFuncs(envVal, stdBaseMidFileFuncs[:]); err != nil {
		return NilValue(), err
	}
	if _, err := s.staticNative(stdIPairsIter); err != nil {
		return NilValue(), err
	}
	if includeFile {
		if err := s.setStaticFunc(envVal, stdBaseLoadFile); err != nil {
			return NilValue(), err
		}
	}
	if err := s.setStaticFuncs(envVal, stdBasePostFileFuncs[:]); err != nil {
		return NilValue(), err
	}
	if err := s.setStaticFunc(envVal, stdNext); err != nil {
		return NilValue(), err
	}
	if err := s.setStaticFuncs(envVal, stdBaseTailFuncs[:]); err != nil {
		return NilValue(), err
	}
	// Match lbaselib.c:534-549: luaL_setfuncs writes false placeholders for _G and _VERSION
	// before assigning the real global table and version string.
	if err := s.tableSetField(envVal, "_G", BoolValue(false)); err != nil {
		return NilValue(), err
	}
	if err := s.tableSetField(envVal, "_VERSION", BoolValue(false)); err != nil {
		return NilValue(), err
	}
	if err := s.tableSetField(envVal, "_G", envVal); err != nil {
		return NilValue(), err
	}
	verLS, err := s.Intern("Lua 5.5")
	if err != nil {
		return NilValue(), err
	}
	verVal := StringValue(verLS)
	// Match lbaselib.c:548 -> lapi.c:549: lua_pushliteral(L, LUA_VERSION) runs luaC_checkGC
	// before writing _G._VERSION.
	if err := s.GCCheckHostVal(verVal); err != nil {
		return NilValue(), err
	}
	if err := s.tableSetField(envVal, "_VERSION", verVal); err != nil {
		return NilValue(), err
	}
	return envVal, nil
}

func (s *State) openBaseFileLib() error {
	envVal := s.globalEnvValue()
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(envVal); err != nil {
		return err
	}
	if err := s.setStaticFunc(envVal, stdBaseDoFile); err != nil {
		return err
	}
	if err := s.setStaticFunc(envVal, stdBaseLoadFile); err != nil {
		return err
	}
	s.openedLibs |= LibBaseFile
	return nil
}

func (s *State) initMathLib() (*Table, error) {
	mathTbl, err := s.NewTable(0, 32)
	if err != nil {
		return nil, err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(TableValue(mathTbl)); err != nil {
		return nil, err
	}
	str4, err := s.Intern("pi")
	if err != nil {
		return nil, err
	}
	if err := mathTbl.RawSetStr(s, str4, FloatValue(math.Pi)); err != nil {
		return nil, err
	}
	str5, err := s.Intern("huge")
	if err != nil {
		return nil, err
	}
	if err := mathTbl.RawSetStr(s, str5, FloatValue(math.Inf(1))); err != nil {
		return nil, err
	}
	str6, err := s.Intern("maxinteger")
	if err != nil {
		return nil, err
	}
	if err := mathTbl.RawSetStr(s, str6, IntValue(math.MaxInt64)); err != nil {
		return nil, err
	}
	str7, err := s.Intern("mininteger")
	if err != nil {
		return nil, err
	}
	if err := mathTbl.RawSetStr(s, str7, IntValue(math.MinInt64)); err != nil {
		return nil, err
	}
	if err := s.registerStaticFuncs(mathTbl, stdMathFuncs[:]); err != nil {
		return nil, err
	}
	return mathTbl, nil
}

func (s *State) initTableLib() (*Table, error) {
	tableTbl, err := s.NewTable(0, 12)
	if err != nil {
		return nil, err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(TableValue(tableTbl)); err != nil {
		return nil, err
	}
	if err := s.registerStaticFuncs(tableTbl, stdTableFuncs[:]); err != nil {
		return nil, err
	}
	if _, err := s.staticNative(&bufBoxCloseDesc); err != nil {
		return nil, err
	}
	return tableTbl, nil
}

func (s *State) openStringLib() (*Table, error) {
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)

	strTbl, err := s.NewTable(0, 20)
	if err != nil {
		return nil, err
	}
	strTblVal := TableValue(strTbl)
	if err := s.PinTemp(strTblVal); err != nil {
		return nil, err
	}
	// Match lstrlib.c:1896 -> lapi.c:800: luaL_newlib creates the string module table and
	// runs luaC_checkGC before createmetatable replaces the string type metatable. Run
	// before natives.checkpoint() so descriptors published/reused by a finalizer cannot be
	// rolled back.
	if err := s.GCCheckHostVal(strTblVal); err != nil {
		return nil, err
	}

	nativesCP := s.natives.checkpoint()
	canRollbackNatives := true
	fail := func(err error) (*Table, error) {
		return nil, s.finishLibOpenErr(err, nativesCP, canRollbackNatives)
	}

	if err := s.registerStaticFuncs(strTbl, stdStringFuncs[:]); err != nil {
		return fail(err)
	}
	if _, err := s.staticNative(&bufBoxCloseDesc); err != nil {
		return fail(err)
	}

	strMeta, err := s.NewTable(0, 12)
	if err != nil {
		return fail(err)
	}
	strMetaVal := TableValue(strMeta)
	if err := s.PinTemp(strMetaVal); err != nil {
		return fail(err)
	}
	// Match lstrlib.c:1880 -> lapi.c:800: luaL_newlibtable(stringmetamethods) runs
	// luaC_checkGC before lua_setmetatable replaces the string type metatable.
	if s.gcNeedsCheck() {
		canRollbackNatives = false
		if err := s.GCCheckHostVal(strMetaVal); err != nil {
			return fail(err)
		}
	}
	if err := strMeta.RawSetStr(s, s.intern.tms[TMIndex], strTblVal); err != nil {
		return fail(err)
	}
	if err := s.registerStaticFuncs(strMeta, stdStringMetaFuncs[:]); err != nil {
		return fail(err)
	}
	strMeta.markProto(s)
	s.setStringMetaRef(strMeta.self)
	return strTbl, nil
}

func (s *State) initUTF8Lib() (*Table, error) {
	utf8Tbl, err := s.NewTable(0, 8)
	if err != nil {
		return nil, err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(TableValue(utf8Tbl)); err != nil {
		return nil, err
	}
	if err := s.rawSetStrStr(utf8Tbl, "charpattern", luastdlib.CharPattern); err != nil {
		return nil, err
	}
	if err := s.registerStaticFuncs(utf8Tbl, stdUTF8Funcs[:]); err != nil {
		return nil, err
	}
	if _, err := s.staticNative(utf8CodesStrictIter); err != nil {
		return nil, err
	}
	if _, err := s.staticNative(utf8CodesLaxIter); err != nil {
		return nil, err
	}
	if _, err := s.staticNative(&bufBoxCloseDesc); err != nil {
		return nil, err
	}
	return utf8Tbl, nil
}

func (s *State) newPkgClosure(nf *NativeFunc, pkgVal Value) (Value, error) {
	var upvals [1]Value
	upvals[0] = pkgVal
	return s.allocStaticClosureWithUpvals(nf, upvals[:])
}

// finishLibOpenErr finalizes a non-nil library open or upgrade error: if a callback
// closed State it returns err without touching freed tables or natives; otherwise it
// clears any pending memory error and rolls back unpublished static natives when
// canRollbackNatives is true, preserving the primary err.
func (s *State) finishLibOpenErr(err error, nativesCP nativeRegistryCheckpoint, canRollbackNatives bool) error {
	if s.collector == nil {
		return err
	}
	_ = s.consumeMemErr()
	if canRollbackNatives {
		s.rollbackNatives(nativesCP)
	}
	return err
}

func (s *State) openPackageLib(allowOS bool) (*Table, error) {
	reg := s.registry()
	if reg == nil {
		return nil, fmt.Errorf("moelua: registry unavailable")
	}
	if allowOS {
		// Match loadlib.c:725: create/ensure registry._CLIBS via normal registry access
		// before checkpointing natives so metamethods or __gc finalizers cannot be rolled back.
		if _, err := s.getSubTable(TableValue(reg), "_CLIBS", 0); err != nil {
			return nil, err
		}
	}

	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)

	pkg, err := s.NewTable(0, 10)
	if err != nil {
		return nil, err
	}
	pkgVal := TableValue(pkg)
	if err := s.PinTemp(pkgVal); err != nil {
		return nil, err
	}
	// Match loadlib.c:727 -> lapi.c:800: luaL_newlib creates the package table and runs
	// luaC_checkGC before createsearcherstable/setpath/_G["require"]. Run before
	// natives.checkpoint() so descriptors published/reused by a finalizer cannot be rolled back.
	if err := s.GCCheckHostVal(pkgVal); err != nil {
		return nil, err
	}

	nativesCP := s.natives.checkpoint()
	canRollbackNatives := true
	fail := func(err error) (*Table, error) {
		return nil, s.finishLibOpenErr(err, nativesCP, canRollbackNatives)
	}

	// Match loadlib.c:703-721: each searcher captures this package table as upvalue #1.
	searchersMark := s.PinTempMark()
	searchers, err := s.NewTable(4, 0)
	if err != nil {
		return fail(err)
	}
	if err := s.PinTemp(TableValue(searchers)); err != nil {
		return fail(err)
	}
	searcherPreload, err := s.newPkgClosure(stdSearcherPreload, pkgVal)
	if err != nil {
		return fail(err)
	}
	if err := searchers.RawSetInt(s, 1, searcherPreload); err != nil {
		return fail(err)
	}
	if allowOS {
		sLua, err := s.newPkgClosure(stdSearcherLua, pkgVal)
		if err != nil {
			return fail(err)
		}
		if err := searchers.RawSetInt(s, 2, sLua); err != nil {
			return fail(err)
		}
		sC, err := s.newPkgClosure(stdSearcherC, pkgVal)
		if err != nil {
			return fail(err)
		}
		if err := searchers.RawSetInt(s, 3, sC); err != nil {
			return fail(err)
		}
		sCRoot, err := s.newPkgClosure(stdSearcherCRoot, pkgVal)
		if err != nil {
			return fail(err)
		}
		if err := searchers.RawSetInt(s, 4, sCRoot); err != nil {
			return fail(err)
		}
		if err := s.registerStaticFuncs(pkg, stdPackageOSFuncs[:]); err != nil {
			return fail(err)
		}
	}
	if err := s.rawSetStrVal(pkg, "searchers", TableValue(searchers)); err != nil {
		return fail(err)
	}
	s.UnpinTemp(searchersMark)
	if err := s.rawSetStrStr(pkg, "path", defaultLuaPath); err != nil {
		return fail(err)
	}
	if allowOS {
		if err := s.rawSetStrStr(pkg, "cpath", defaultLuaCPath); err != nil {
			return fail(err)
		}
		if !s.intern.isBootstrapping() || s.applyEnvInSetup {
			rawPath, hasPathEnv := lookupPackageEnv("LUA_PATH_5_5", "LUA_PATH")
			rawCPath, hasCPathEnv := lookupPackageEnv("LUA_CPATH_5_5", "LUA_CPATH")
			if hasPathEnv || hasCPathEnv {
				// setpath may invoke registry["LUA_NOENV"] metamethods or luaC_checkGC
				// finalizers that publish/reuse static descriptors; disable rollback.
				canRollbackNatives = false
				if err := s.applyPackageEnvValues(pkg, false, rawPath, hasPathEnv, rawCPath, hasCPathEnv); err != nil {
					return fail(err)
				}
			}
		}
	}
	if err := s.rawSetStrStr(pkg, "config", string(filepath.Separator)+"\n;\n?\n!\n-\n"); err != nil {
		return fail(err)
	}

	// Match loadlib.c:733 -> lapi.c:549: lua_pushliteral(config) runs luaC_checkGC before
	// _LOADED/_PRELOAD getSubTable; stop rolling back State.natives from here onward.
	canRollbackNatives = false
	if err := s.GCCheckHostVal(pkgVal); err != nil {
		return fail(err)
	}
	loadedMark := s.PinTempMark()
	loadedVal, err := s.getSubTable(TableValue(reg), "_LOADED", 16)
	if err != nil {
		return fail(err)
	}
	if err := s.PinTemp(loadedVal); err != nil {
		return fail(err)
	}
	if err := s.rawSetStrVal(pkg, "loaded", loadedVal); err != nil {
		return fail(err)
	}
	s.UnpinTemp(loadedMark)
	preloadMark := s.PinTempMark()
	preloadVal, err := s.getSubTable(TableValue(reg), "_PRELOAD", 0)
	if err != nil {
		return fail(err)
	}
	if err := s.PinTemp(preloadVal); err != nil {
		return fail(err)
	}
	if err := s.rawSetStrVal(pkg, "preload", preloadVal); err != nil {
		return fail(err)
	}
	s.UnpinTemp(preloadMark)

	// Match loadlib.c:742-745: capture and root the current global table before creating
	// the require closure and running luaC_checkGC (lapi.c:630), so a finalizer replacing
	// registry[2] still sees require written to the earlier globals while finishRequireLib
	// writes package to the updated registry[2].
	envVal := s.globalEnvValue()
	if err := s.PinTemp(envVal); err != nil {
		return fail(err)
	}
	reqVal, err := s.newPkgClosure(stdRequire, pkgVal)
	if err != nil {
		return fail(err)
	}
	s.asArenaNative(reqVal).hdr.Flags |= natFlagStdRequire
	if err := s.PinTemp(reqVal); err != nil {
		return fail(err)
	}
	if err := s.GCCheckHostVal(reqVal); err != nil {
		return fail(err)
	}
	if err := s.tableSetField(envVal, "require", reqVal); err != nil {
		return fail(err)
	}

	if allowOS {
		pkg.hdr.Flags |= tblFlagPkgFull
		s.hasFullPkg = true
	} else {
		pkg.hdr.Flags |= tblFlagPkgSafe
	}
	return pkg, nil
}

func (s *State) bindPackageGlobal(pkgNameLS *LuaString, pkgVal Value) error {
	envVal := s.globalEnvValue()
	if envVal.IsTable() && !s.asTable(envVal).hasMeta() {
		return s.asTable(envVal).RawSetStr(s, pkgNameLS, pkgVal)
	}
	return s.tableSetStr(envVal, pkgNameLS, pkgVal)
}

func (s *State) commitPackageUpgrade(pkg *Table) {
	pkg.hdr.Flags = (pkg.hdr.Flags &^ (tblFlagPkgSafe | tblFlagPkgUpgrading)) | tblFlagPkgFull
	s.hasFullPkg = true
}

// upgradePackageLibAndBindGlobal atomically upgrades an existing LibPackageSafe table to
// full LibPackage (adding OS searchers, cpath, searchpath, loadlib, LUA_PATH/LUA_CPATH,
// and binding _G["package"]) while preserving WithFS/callback searchers, avoiding duplicate
// installation on reentry, and rolling back only this call's uncommitted changes on failure.
// Caller must keep pkg rooted.
func (s *State) upgradePackageLibAndBindGlobal(pkg *Table, pkgNameLS *LuaString) error {
	reg := s.registry()
	if reg == nil {
		return fmt.Errorf("moelua: registry unavailable")
	}
	pkgVal := TableValue(pkg)

	// Run all registry-touching steps (_CLIBS and LUA_NOENV/env expansion) before mutating
	// pkg so reentrant callbacks cannot conflict with partial mutations or rollback state.
	if _, err := s.getSubTable(TableValue(reg), "_CLIBS", 0); err != nil {
		return err
	}
	if pkg.isFullPkg() {
		return s.bindPackageGlobal(pkgNameLS, pkgVal)
	}
	if pkg.isUpgradingPkg() {
		if err := s.bindPackageGlobal(pkgNameLS, pkgVal); err != nil {
			return err
		}
		s.commitPackageUpgrade(pkg)
		return nil
	}

	var (
		envMark int
		hasMark bool
		pkgEnv  preparedPackageEnv
		err     error
	)
	if !s.intern.isBootstrapping() || s.applyEnvInSetup {
		rawPath, hasPathEnv := lookupPackageEnv("LUA_PATH_5_5", "LUA_PATH")
		rawCPath, hasCPathEnv := lookupPackageEnv("LUA_CPATH_5_5", "LUA_CPATH")
		if hasPathEnv || hasCPathEnv {
			envMark = s.PinTempMark()
			hasMark = true
			defer s.UnpinTemp(envMark)
			pkgEnv, err = s.preparePackageEnv(rawPath, hasPathEnv, rawCPath, hasCPathEnv)
			if err != nil {
				return err
			}
			if pkg.isFullPkg() {
				return s.bindPackageGlobal(pkgNameLS, pkgVal)
			}
			if pkg.isUpgradingPkg() {
				if err := s.bindPackageGlobal(pkgNameLS, pkgVal); err != nil {
					return err
				}
				s.commitPackageUpgrade(pkg)
				return nil
			}
		}
	}

	envVal := s.globalEnvValue()
	envPlain := envVal.IsTable() && !s.asTable(envVal).hasMeta()
	canFail := s.allocCanFail() || !envPlain

	var (
		prevPath, prevCPath, prevSearchPath, prevLoadLib, prevSearchers Value
		nativesCP                                                       nativeRegistryCheckpoint
		canRollbackNatives                                              bool
		searchers                                                       *Table
		addedFns                                                        [3]Value
		addedOS                                                         int64
		wrotePath                                                       bool
		wroteSearchers                                                  bool
		osStartIdx                                                      int64
	)
	lookupPkgField := func(name string) Value {
		if k, ok := s.LookupString(name); ok {
			return pkg.RawGetStr(s, k)
		}
		return NilValue()
	}
	if canFail {
		if !hasMark {
			envMark = s.PinTempMark()
			defer s.UnpinTemp(envMark)
		}
		pinSaved := func(name string) (Value, error) {
			v := lookupPkgField(name)
			if !v.IsNil() {
				if err := s.PinTemp(v); err != nil {
					return NilValue(), err
				}
			}
			return v, nil
		}
		if prevPath, err = pinSaved("path"); err != nil {
			return err
		}
		if prevCPath, err = pinSaved("cpath"); err != nil {
			return err
		}
		if prevSearchPath, err = pinSaved("searchpath"); err != nil {
			return err
		}
		if prevLoadLib, err = pinSaved("loadlib"); err != nil {
			return err
		}
		if prevSearchers, err = pinSaved("searchers"); err != nil {
			return err
		}
		nativesCP = s.natives.checkpoint()
		canRollbackNatives = true
	} else {
		prevPath = lookupPkgField("path")
		prevSearchers = lookupPkgField("searchers")
	}

	fail := func(err error) error {
		if s.collector == nil {
			return err
		}
		err = s.finishLibOpenErr(err, nativesCP, canRollbackNatives)
		// If a reentrant upgrade already committed pkg to Full during _G["package"] write,
		// preserve the committed upgrade instead of rolling it back.
		if pkg.isFullPkg() {
			return err
		}
		pkg.hdr.Flags &^= tblFlagPkgUpgrading
		// Best-effort rollback: preserve the primary failure err rather than replacing it
		// with any secondary rollback error while restoring pre-existing package fields.
		restoreField := func(name string, prev Value) {
			if k, ok := s.LookupString(name); ok {
				_ = pkg.RawSetStr(s, k, prev)
			}
		}
		if wroteSearchers {
			if lookupPkgField("searchers") == TableValue(searchers) {
				restoreField("searchers", prevSearchers)
			}
		} else if addedOS > 0 && searchers != nil {
			isAdded := func(v Value) bool {
				for j := range addedOS {
					if v == addedFns[j] {
						return true
					}
				}
				return false
			}
			// Compact out only the OS searchers added by this call so pre-existing
			// and callback-registered searchers remain contiguous. Secondary rollback
			// errors are intentionally ignored so the primary failure err is returned.
			n := searchers.Len(s)
			write := int64(1)
			for read := int64(1); read <= n; read++ {
				v := searchers.RawGetInt(s, read)
				if isAdded(v) {
					continue
				}
				if write != read {
					_ = searchers.RawSetInt(s, write, v)
				}
				write++
			}
			for k := write; k <= n; k++ {
				_ = searchers.RawSetInt(s, k, NilValue())
			}
			for j := range addedOS {
				idx := osStartIdx + j
				if idx > n && isAdded(searchers.RawGetInt(s, idx)) {
					_ = searchers.RawSetInt(s, idx, NilValue())
				}
			}
		}
		if wrotePath {
			restoreField("path", prevPath)
		}
		restoreField("cpath", prevCPath)
		restoreField("searchpath", prevSearchPath)
		restoreField("loadlib", prevLoadLib)
		return err
	}

	if pkgEnv.pathKey != nil {
		if err := pkg.RawSetStr(s, pkgEnv.pathKey, StringValue(pkgEnv.pathVal)); err != nil {
			return fail(err)
		}
		wrotePath = true
	} else if prevPath.IsNil() {
		if err := s.rawSetStrStr(pkg, "path", defaultLuaPath); err != nil {
			return fail(err)
		}
		wrotePath = true
	}

	if prevSearchers.IsTable() {
		searchers = s.asTable(prevSearchers)
	} else {
		sMark := s.PinTempMark()
		searchers, err = s.NewTable(4, 0)
		if err != nil {
			s.UnpinTemp(sMark)
			return fail(err)
		}
		if err := s.PinTemp(TableValue(searchers)); err != nil {
			s.UnpinTemp(sMark)
			return fail(err)
		}
		pMark := s.PinTempMark()
		searcherPreload, err := s.newPkgClosure(stdSearcherPreload, pkgVal)
		if err != nil {
			s.UnpinTemp(sMark)
			return fail(err)
		}
		if err := s.PinTemp(searcherPreload); err != nil {
			s.UnpinTemp(sMark)
			return fail(err)
		}
		err = searchers.RawSetInt(s, 1, searcherPreload)
		s.UnpinTemp(pMark)
		if err != nil {
			s.UnpinTemp(sMark)
			return fail(err)
		}
		if err := s.rawSetStrVal(pkg, "searchers", TableValue(searchers)); err != nil {
			s.UnpinTemp(sMark)
			return fail(err)
		}
		if !canFail {
			s.UnpinTemp(sMark)
		}
		wroteSearchers = true
	}

	if pkgEnv.cpathKey != nil {
		if err := pkg.RawSetStr(s, pkgEnv.cpathKey, StringValue(pkgEnv.cpathVal)); err != nil {
			return fail(err)
		}
	} else if err := s.rawSetStrStr(pkg, "cpath", defaultLuaCPath); err != nil {
		return fail(err)
	}
	osStartIdx = searchers.Len(s) + 1
	pinEach := s.allocCanFail()
	for _, nf := range [...]*NativeFunc{stdSearcherLua, stdSearcherC, stdSearcherCRoot} {
		fn, err := s.newPkgClosure(nf, pkgVal)
		if err != nil {
			return fail(err)
		}
		var setErr error
		if !envPlain {
			// Pin across _G["package"] callback so addedFns identity stays live for rollback.
			if err := s.PinTemp(fn); err != nil {
				return fail(err)
			}
			setErr = searchers.RawSetInt(s, osStartIdx+addedOS, fn)
		} else if pinEach {
			fnMark := s.PinTempMark()
			if err := s.PinTemp(fn); err != nil {
				s.UnpinTemp(fnMark)
				return fail(err)
			}
			setErr = searchers.RawSetInt(s, osStartIdx+addedOS, fn)
			s.UnpinTemp(fnMark)
		} else {
			setErr = searchers.RawSetInt(s, osStartIdx+addedOS, fn)
		}
		addedFns[addedOS] = fn
		addedOS++
		if setErr != nil {
			return fail(setErr)
		}
	}
	if err := s.registerStaticFuncs(pkg, stdPackageOSFuncs[:]); err != nil {
		return fail(err)
	}

	// Bind _G["package"] inside the rollback scope so rejection or OOM never leaves
	// OS searchers/functions partially installed on the safe package table.
	if !envPlain {
		canRollbackNatives = false
		pkg.hdr.Flags |= tblFlagPkgUpgrading
		if err := s.tableSetStr(envVal, pkgNameLS, pkgVal); err != nil {
			return fail(err)
		}
	} else {
		if err := s.asTable(envVal).RawSetStr(s, pkgNameLS, pkgVal); err != nil {
			return fail(err)
		}
	}
	s.commitPackageUpgrade(pkg)
	return nil
}
