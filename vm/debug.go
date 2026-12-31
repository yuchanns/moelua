package vm

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/luastdlib"
)

// getFuncLine decodes the Lua 5.5 delta-encoded LineInfo + AbsLineInfo for pc
// (faithful port of ldebug.c:luaG_getfuncline).
func getFuncLine(p *bytecode.Proto, pc int) int {
	if p == nil || len(p.LineInfo) == 0 || pc < 0 || pc >= len(p.LineInfo) {
		return -1
	}
	basePC := 0
	baseLine := p.LineDefined
	if len(p.AbsLineInfo) > 0 && pc >= int(p.AbsLineInfo[0].PC) {
		lo, hi := 0, len(p.AbsLineInfo)-1
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if int(p.AbsLineInfo[mid].PC) <= pc {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		basePC = int(p.AbsLineInfo[lo].PC)
		if basePC < 0 {
			basePC = 0
		}
		baseLine = int(p.AbsLineInfo[lo].Line)
		for i := basePC + 1; i <= pc; i++ {
			baseLine += int(p.LineInfo[i])
		}
		return baseLine
	}
	for i := 0; i <= pc; i++ {
		if p.LineInfo[i] == -128 { // ABSLINEINFO sentinel
			continue
		}
		baseLine += int(p.LineInfo[i])
	}
	return baseLine
}

// shortSrc implements Lua's luaO_chunkid for debug.getinfo().short_src.
func shortSrc(source string) string {
	const bufLen = 60
	if source == "" {
		return "[string \"\"]"
	}
	if source[0] == '=' {
		s := source[1:]
		if len(s) >= bufLen {
			return s[:bufLen-1]
		}
		return s
	}
	if source[0] == '@' {
		s := source[1:]
		if len(s) >= bufLen {
			return "..." + s[len(s)-(bufLen-4):]
		}
		return s
	}
	maxLen := bufLen - len(`[string "..."]`) - 1
	if len(source) < maxLen {
		if nl := strings.IndexByte(source, '\n'); nl >= 0 {
			return `[string "` + source[:nl] + `..."]`
		}
		return `[string "` + source + `"]`
	}
	line := source[:maxLen]
	if nl := strings.IndexByte(line, '\n'); nl >= 0 {
		line = line[:nl]
	}
	return `[string "` + line + `..."]`
}

var stdDebugFuncs = [...]NativeFunc{
	{Name: "getinfo", FastFn: nativeDebugGetInfo},
	{Name: "traceback", Fn: nativeDebugTraceback},
	{Name: "getlocal", Fn: nativeDebugGetLocal},
	{Name: "setlocal", Fn: nativeDebugSetLocal},
	{Name: "getupvalue", Fn: nativeDebugGetUpvalue},
	{Name: "setupvalue", Fn: nativeDebugSetUpvalue},
	{Name: "upvalueid", Fn: nativeDebugUpvalueID},
	{Name: "upvaluejoin", Fn: nativeDebugUpvalueJoin},
	{Name: "getmetatable", Fn: nativeDebugGetMetatable},
	{Name: "setmetatable", Fn: nativeDebugSetMetatable},
	{Name: "getregistry", Fn: nativeDebugGetRegistry},
	{Name: "getuservalue", Fn: nativeDebugGetUserValue},
	{Name: "setuservalue", Fn: nativeDebugSetUserValue},
	{Name: "sethook", Fn: nativeDebugSetHook},
	{Name: "gethook", Fn: nativeDebugGetHook},
	{Name: "debug", Fn: nativeDebugDebug},
}

func (s *State) initDebugLib() (*Table, error) {
	dbg, err := s.NewTable(0, 16)
	if err != nil {
		return nil, err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(TableValue(dbg)); err != nil {
		return nil, err
	}
	if err := s.registerStaticFuncs(dbg, stdDebugFuncs[:]); err != nil {
		return nil, err
	}
	return dbg, nil
}

// getOrCreateHookTable returns registry._HOOKKEY via normal metamethod-aware table access,
// leaves the live slot Value pushed on the active frameNative stack (matching ldblib.c:382-394),
// and lazily initializes a weak-key self-metatable via normal field assignment ONLY when newly created.
func (s *State) getOrCreateHookTable() (Value, error) {
	// Allocate newly created _HOOKKEY directly in dict mode (no Shape): it stores
	// thread keys (which always demote to dict) and sets itself as metatable, so
	// avoiding Shape keeps lua_setmetatable(ht, ht) zero-alloc like PUC-Rio lapi.c.
	htVal, existed, err := s.getSubTableStatus(TableValue(s.registry()), "_HOOKKEY", 0, true)
	if err != nil {
		return NilValue(), err
	}
	pushedTh, htSlot, err := s.pushCurNativeSlot(htVal)
	if err != nil {
		return NilValue(), err
	}
	if existed {
		return htVal, nil
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(htVal); err != nil {
		return NilValue(), err
	}
	strK, err := s.Intern("k")
	if err != nil {
		return NilValue(), err
	}
	// Match PUC-Rio ldblib.c:384-387: lua_pushliteral(L, "k") triggers luaC_checkGC
	// with "k" live on stack above hooktable before lua_setfield(L, -2, "__mode") and
	// lua_setmetatable(L, -2), allowing finalizers to edit the mode, hooktable, or callback.
	modeVal := StringValue(strK)
	if s.gcNeedsCheck() {
		mTh, mSlot, serr := s.pushCurNativeSlot(modeVal)
		if serr != nil {
			return NilValue(), serr
		}
		gerr := s.runNativeSlotGC(NilValue(), false)
		if gerr != nil {
			return NilValue(), gerr
		}
		if mTh != nil {
			modeVal = mTh.stackSlice(s.arena)[mSlot]
		}
		if pushedTh != nil {
			htVal = pushedTh.stackSlice(s.arena)[htSlot]
		}
		if err := s.tableSetStrMode(htVal, s.intern.tms[TMMode], modeVal, tableStrSetExposeKey); err != nil {
			return NilValue(), err
		}
		if mTh != nil {
			popNativeSlot(s, mTh, mSlot, modeVal)
		}
	} else {
		s.clearGCCheckArmed()
		if err := s.tableSetStrMode(htVal, s.intern.tms[TMMode], modeVal, tableStrSetExposeValAndKey); err != nil {
			return NilValue(), err
		}
	}
	if pushedTh != nil {
		htVal = pushedTh.stackSlice(s.arena)[htSlot]
	}
	if htVal.IsTable() {
		if err := s.SetMetatableOf(htVal, s.asTable(htVal)); err != nil {
			return NilValue(), err
		}
	}
	return htVal, nil
}

func (s *State) syncHookKey(th *Thread, argOff int, fallback Value) error {
	if th == nil {
		return nil
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(ThreadValue(th), fallback); err != nil {
		return err
	}
	htVal, err := s.getOrCreateHookTable()
	if err != nil {
		return err
	}
	// Match PUC-Rio ldblib.c:391-392: read stack[arg+1] AFTER luaL_getsubtable so
	// debug.setlocal mutations made inside registry.__index/__newindex take effect.
	hookVal := s.nativeArgSlot(argOff, fallback)
	if !htVal.IsTable() {
		return nil
	}
	return s.asTable(htVal).RawSet(s, ThreadValue(th), hookVal)
}

func (s *State) lookupLuaHookWithTable(th *Thread) (Value, Value, error) {
	if th == nil {
		return NilValue(), NilValue(), nil
	}
	reg := s.registry()
	if reg == nil {
		return NilValue(), NilValue(), nil
	}
	var v Value
	if !reg.hasMeta() {
		if ls, _ := s.intern.findShort("_HOOKKEY", true); ls != nil {
			v = reg.RawGetStr(s, ls)
		}
	} else {
		var err error
		v, err = s.tableGetFieldExposed(TableValue(reg), "_HOOKKEY")
		if err != nil {
			return NilValue(), NilValue(), err
		}
	}
	if v.IsTable() {
		return v, s.asTable(v).RawGet(s, ThreadValue(th)), nil
	}
	return NilValue(), NilValue(), nil
}

func (s *State) lookupLuaHook(th *Thread) (Value, error) {
	_, fn, err := s.lookupLuaHookWithTable(th)
	return fn, err
}

// clearLuaHookKey removes th from registry._HOOKKEY when the table already exists
// (including through a virtual registry __index), without creating _HOOKKEY or
// allocating on a plain registry. Non-plain registry reads run under GetField's
// protected host boundary so Go callers catch metamethod errors cleanly.
func (s *State) clearLuaHookKey(th *Thread) error {
	if th == nil {
		return nil
	}
	reg := s.registry()
	if reg == nil {
		return nil
	}
	var (
		v   Value
		err error
	)
	if s.registryPlain() {
		v, err = s.tableGetFieldNoAllocMiss(TableValue(reg), "_HOOKKEY")
	} else {
		v, err = s.GetField(TableValue(reg), "_HOOKKEY")
	}
	if err != nil {
		return err
	}
	if v.IsTable() {
		return s.asTable(v).RawSet(s, ThreadValue(th), NilValue())
	}
	return nil
}

func optThreadArg(s *State, args []Value) (*Thread, []Value, int) {
	if len(args) > 0 && args[0].IsThread() {
		return s.asThread(args[0]), args[1:], 1
	}
	return s.cur(), args, 0
}

type globalFieldMatch struct {
	nameVal  Value
	libKey   Value
	libTbl   Value
	fieldKey Value
	nested   bool
}

func (m globalFieldMatch) resolvedName(s *State) string {
	if !m.nested {
		name := s.strVal(m.nameVal)
		if strings.HasPrefix(name, "_G.") {
			return cStringPrefix(name[3:])
		}
		return name
	}
	lib := s.strVal(m.libKey)
	field := s.strVal(m.fieldKey)
	// Match lauxlib.c:81-84 (pushglobalfuncname): stripping "_G." uses lua_pushstring
	// (C-string NUL truncation), while module-qualified names keep the full Lua string.
	if lib == "_G" {
		return cStringPrefix(field)
	}
	full := lib + "." + field
	if strings.HasPrefix(full, "_G.") {
		return cStringPrefix(full[3:])
	}
	return full
}

type globalFuncNameResult struct {
	name     string
	nameTh   *Thread
	nameSlot int
	found    bool
}

func (s *State) unpinTempIfOpen(mark int) {
	if !s.IsClosed() {
		s.UnpinTemp(mark)
	}
}

func (s *State) findFieldDirect(tbl *Table, obj Value) (Value, bool) {
	key := NilValue()
	for {
		k, v, err := tbl.Next(s, key)
		if err != nil || k.IsNil() {
			return NilValue(), false
		}
		key = k
		if k.IsString() && s.RawEqual(obj, v) {
			return k, true
		}
	}
}

// findField searches tbl (depth 2: direct entries and 1-level nested module tables)
// for a string-keyed entry raw-equal to obj (matching PUC-Rio lauxlib.c:47-68,79).
func (s *State) findField(tbl *Table, obj Value) (globalFieldMatch, bool) {
	if tbl == nil {
		return globalFieldMatch{}, false
	}
	key := NilValue()
	for {
		k, v, err := tbl.Next(s, key)
		if err != nil || k.IsNil() {
			break
		}
		key = k
		if k.IsString() {
			if s.RawEqual(obj, v) {
				return globalFieldMatch{nameVal: k}, true
			}
			if v.IsTable() {
				if fk, ok := s.findFieldDirect(s.asTable(v), obj); ok {
					return globalFieldMatch{
						libKey:   k,
						libTbl:   v,
						fieldKey: fk,
						nested:   true,
					}, true
				}
			}
		}
	}
	return globalFieldMatch{}, false
}

//go:noinline
func (s *State) finishGlobalFuncNameGC(fn, loadedVal Value, m globalFieldMatch, fTh *Thread, fSlot int, keepNameSlot bool) (globalFuncNameResult, error) {
	// Match lauxlib.c:57-92 (findfield -> pushglobalfuncname) when GC or OOM checks are
	// active on a native frame: keep [fn, _LOADED, libKey, libTbl, fieldKey, "."] live across
	// lua_pushliteral(".") and real lua_concat(L, 3), strip "_G." with GC check, and copy the
	// resolved name into baseSlot (top+1) for pushfuncname's lua_pushfstring.
	mark := s.PinTempMark()
	var pinErr error
	if m.nested {
		pinErr = s.PinTemp(fn, loadedVal, m.libKey, m.libTbl, m.fieldKey)
	} else {
		pinErr = s.PinTemp(fn, loadedVal, m.nameVal)
	}
	if pinErr != nil {
		s.UnpinTemp(mark)
		return globalFuncNameResult{}, pinErr
	}
	defer s.unpinTempIfOpen(mark)
	if fTh == nil {
		var perr error
		fTh, fSlot, perr = s.pushCurNativeSlot(fn)
		if perr != nil {
			return globalFuncNameResult{}, perr
		}
	}
	if fTh == nil {
		return globalFuncNameResult{name: m.resolvedName(s), nameSlot: -1, found: true}, nil
	}
	baseSlot := fSlot
	if err := fTh.ensureStack(s, baseSlot+10); err != nil {
		return globalFuncNameResult{}, err
	}
	st := fTh.stackSlice(s.arena)
	st[baseSlot+1] = loadedVal
	if m.nested {
		dotLS, err := s.InternKey(".")
		if err != nil {
			return globalFuncNameResult{}, err
		}
		st = fTh.stackSlice(s.arena)
		st[baseSlot+2] = m.libKey
		st[baseSlot+3] = m.libTbl
		st[baseSlot+4] = m.fieldKey
		st[baseSlot+5] = StringValue(dotLS)
		fTh.top = baseSlot + 6
		fTh.noteStack(fTh.top)
		if s.gcNeedsCheck() {
			if gerr := s.runNativeSlotGC(NilValue(), false); gerr != nil {
				return globalFuncNameResult{}, gerr
			}
		}
		// Match lauxlib.c:60-61: lua_replace(L, -3); lua_concat(L, 3) in place on stack.
		st = fTh.stackSlice(s.arena)
		st[baseSlot+3] = st[baseSlot+5]
		st[baseSlot+5] = NilValue()
		fTh.top = baseSlot + 5
		if cerr := s.concatRangeOnStack(fTh, baseSlot+2, 3); cerr != nil {
			return globalFuncNameResult{}, cerr
		}
	} else {
		st[baseSlot+2] = m.nameVal
		fTh.top = baseSlot + 3
		fTh.noteStack(fTh.top)
	}
	st = fTh.stackSlice(s.arena)
	nameVal := st[baseSlot+2]
	var name string
	if nameVal.IsString() {
		name = s.strVal(nameVal)
	} else if nameVal.IsNumber() {
		name = s.FormatValue(nameVal)
		if nls, nerr := s.InternKey(name); nerr != nil {
			return globalFuncNameResult{}, nerr
		} else {
			nameVal = StringValue(nls)
			fTh.stackSlice(s.arena)[baseSlot+2] = nameVal
		}
	}
	if strings.HasPrefix(name, "_G.") {
		stripped := cStringPrefix(name[3:])
		sls, err := s.InternKey(stripped)
		if err != nil {
			return globalFuncNameResult{}, err
		}
		st = fTh.stackSlice(s.arena)
		st[baseSlot+3] = StringValue(sls)
		fTh.top = baseSlot + 4
		fTh.noteStack(fTh.top)
		if s.gcNeedsCheck() {
			if gerr := s.runNativeSlotGC(NilValue(), false); gerr != nil {
				return globalFuncNameResult{}, gerr
			}
		}
		st = fTh.stackSlice(s.arena)
		nameVal = st[baseSlot+3]
		st[baseSlot+2] = nameVal
		st[baseSlot+3] = NilValue()
		fTh.top = baseSlot + 3
	}
	st = fTh.stackSlice(s.arena)
	nameVal = st[baseSlot+2]
	st[baseSlot] = nameVal
	st[baseSlot+1] = NilValue()
	st[baseSlot+2] = NilValue()
	fTh.top = baseSlot + 1
	if nameVal.IsString() {
		name = s.strVal(nameVal)
	} else if nameVal.IsNumber() {
		name = s.FormatValue(nameVal)
	} else {
		name = ""
	}
	if keepNameSlot {
		return globalFuncNameResult{name: name, nameTh: fTh, nameSlot: baseSlot, found: true}, nil
	}
	popNativeSlot(s, fTh, baseSlot, nameVal)
	return globalFuncNameResult{name: name, nameSlot: -1, found: true}, nil
}

// findGlobalFuncName searches registry._LOADED (depth 2, stripping "_G.") for fn
// (matching PUC-Rio lauxlib.c:74-93 pushglobalfuncname). Plain registries use the
// zero-allocation raw fast path; registries with metatables use normal field access.
func (s *State) findGlobalFuncName(fn Value, hostBoundary bool, keepNameSlot bool) (globalFuncNameResult, error) {
	if fn.IsNil() {
		return globalFuncNameResult{nameSlot: -1}, nil
	}
	reg := s.registry()
	if reg == nil {
		return globalFuncNameResult{nameSlot: -1}, nil
	}
	var loadedVal Value
	var fTh *Thread
	fSlot := -1
	if !reg.hasMeta() {
		loadedKey, ok := s.LookupString("_LOADED")
		if !ok {
			return globalFuncNameResult{nameSlot: -1}, nil
		}
		loadedVal = reg.RawGetStr(s, loadedKey)
	} else {
		mark := s.PinTempMark()
		if err := s.PinTemp(fn); err != nil {
			s.UnpinTemp(mark)
			return globalFuncNameResult{nameSlot: -1}, err
		}
		var err error
		if hostBoundary {
			loadedVal, err = s.GetField(TableValue(reg), "_LOADED")
		} else {
			var perr error
			fTh, fSlot, perr = s.pushCurNativeSlot(fn)
			if perr != nil {
				s.UnpinTemp(mark)
				return globalFuncNameResult{nameSlot: -1}, perr
			}
			loadedVal, err = s.tableGetFieldExposed(TableValue(reg), "_LOADED")
			if err == nil && fTh != nil {
				fn = fTh.stackSlice(s.arena)[fSlot]
			}
		}
		s.unpinTempIfOpen(mark)
		if err != nil {
			return globalFuncNameResult{nameSlot: -1}, err
		}
	}
	if !loadedVal.IsTable() {
		if fTh != nil {
			popNativeSlot(s, fTh, fSlot, fn)
		}
		return globalFuncNameResult{nameSlot: -1}, nil
	}
	m, found := s.findField(s.asTable(loadedVal), fn)
	if !found {
		if fTh != nil {
			popNativeSlot(s, fTh, fSlot, fn)
		}
		return globalFuncNameResult{nameSlot: -1}, nil
	}
	if !hostBoundary && (s.gcNeedsCheck() || s.allocCanFail()) {
		return s.finishGlobalFuncNameGC(fn, loadedVal, m, fTh, fSlot, keepNameSlot)
	}
	if fTh != nil {
		popNativeSlot(s, fTh, fSlot, fn)
	}
	return globalFuncNameResult{name: m.resolvedName(s), nameSlot: -1, found: true}, nil
}

func appendFuncNameWhat(dst []byte, name, namewhat string) []byte {
	dst = append(dst, namewhat...)
	dst = append(dst, " '"...)
	dst = append(dst, name...)
	return append(dst, '\'')
}

type pinnedDebugThread struct {
	th     *Thread
	mark   int
	pinned bool
}

func (s *State) resolveAndPinDebugThread(th *Thread) (pinnedDebugThread, error) {
	resolved, err := s.resolveDebugThread(th)
	if err != nil {
		return pinnedDebugThread{}, err
	}
	if resolved != s.cur() && resolved != s.mainThread() {
		mark := s.PinTempMark()
		if perr := s.PinTemp(ThreadValue(resolved)); perr != nil {
			s.UnpinTemp(mark)
			return pinnedDebugThread{}, perr
		}
		return pinnedDebugThread{th: resolved, mark: mark, pinned: true}, nil
	}
	return pinnedDebugThread{th: resolved}, nil
}

func (p pinnedDebugThread) release(s *State) {
	if p.pinned && !s.IsClosed() {
		s.UnpinTemp(p.mark)
	}
}

// Traceback returns a Lua 5.5.1 formatted stack traceback for th (or the active thread
// when th is nil), matching PUC-Rio luaL_traceback(L, L1, msg, level). When hasMsg is
// true, msg and a newline are prepended even when msg is empty. Propagates ErrStateClosed,
// cross-State thread ownership errors, or any error raised by registry.__index.
func (s *State) Traceback(th *Thread, msg string, hasMsg bool, level int) (string, error) {
	pt, err := s.resolveAndPinDebugThread(th)
	if err != nil {
		return "", err
	}
	if hasMsg {
		msg = cStringPrefix(msg)
	}
	tb, terr := s.tracebackStringResolved(pt.th, msg, hasMsg, level)
	pt.release(s)
	return tb, terr
}

func (s *State) tracebackValue(th *Thread, msg string, hasMsg bool, level int) (Value, error) {
	pt, err := s.resolveAndPinDebugThread(th)
	if err != nil {
		return NilValue(), err
	}
	if hasMsg {
		msg = cStringPrefix(msg)
	}
	v, terr := s.tracebackValueResolved(pt.th, msg, hasMsg, level)
	pt.release(s)
	return v, terr
}

func (s *State) tracebackStringResolved(th *Thread, msg string, hasMsg bool, level int) (string, error) {
	var stackBuf [luastdlib.LuaBufferSize]byte
	buf, err := s.writeTraceback(nil, stackBuf[:0], th, msg, hasMsg, level, true)
	if err != nil {
		return "", err
	}
	return string(buf), nil
}

func (s *State) tracebackValueResolved(th *Thread, msg string, hasMsg bool, level int) (Value, error) {
	// Match lauxlib.c:133-159 (luaL_traceback): initialize a real luaL_Buffer slot on the
	// active frameNative so registry.__index and __gc observe the live buffer userdata
	// (spilling to _UBOX* TBC userdata once > LUAL_BUFFERSIZE) below pushglobalfuncname's slot.
	var box luaBufBox
	if err := box.ensureSlot(s); err != nil {
		return NilValue(), err
	}
	var stackBuf [luastdlib.LuaBufferSize]byte
	buf, err := s.writeTraceback(&box, stackBuf[:0], th, msg, hasMsg, level, false)
	if err != nil {
		return NilValue(), box.fail(s, err)
	}
	return box.finishBytes(s, buf)
}

func (s *State) appendTracebackRaw(box *luaBufBox, buf []byte, str string) ([]byte, error) {
	if len(str) == 0 {
		return buf, nil
	}
	if box != nil {
		nb, err := box.prepare(s, len(buf), len(str), NilValue(), NilValue())
		if err != nil {
			return buf, err
		}
		if nb != nil {
			buf = adoptLuaBuf(buf, nb)
		}
	}
	return append(buf, str...), nil
}

//go:noinline
func (s *State) appendTracebackFormattedSpill(box *luaBufBox, buf, piece []byte) ([]byte, error) {
	// Match lauxlib.c:589-594, 663-671 (luaL_addvalue -> prepbuffsize(B, len, -2)):
	// when a formatted stack value triggers buffer box growth, expose the pending
	// string below the new _UBOX* userdata across registry["_UBOX*"] lookup.
	ls, err := s.InternKey(string(piece))
	if err != nil {
		return buf, err
	}
	nb, err := box.prepareAddValue(s, len(buf), len(piece), NilValue(), StringValue(ls))
	if err != nil {
		return buf, err
	}
	if nb != nil {
		buf = adoptLuaBuf(buf, nb)
	}
	return append(buf, piece...), nil
}

//go:noinline
func (s *State) appendTracebackFormattedGC(box *luaBufBox, buf, piece []byte, nameTh *Thread, nameSlot int) ([]byte, error) {
	// Match lapi.c:598-605 + lauxlib.c:102-103, 663-671 (lua_pushfstring/lua_pushliteral +
	// optional lua_remove(L, -2) + luaL_addvalue): intern and expose the formatted piece above
	// the buffer (and optional global name) slot, run pending GC so any finalizer observes and
	// may replace that live slot, remove the temporary name slot, then prepareAddValue.
	ls, err := s.InternKey(string(piece))
	if err != nil {
		return buf, err
	}
	val := StringValue(ls)
	vTh, vSlot, serr := s.pushCurNativeSlot(val)
	if serr != nil {
		return buf, serr
	}
	if s.gcNeedsCheck() {
		if gerr := s.runNativeSlotGC(NilValue(), false); gerr != nil {
			return buf, gerr
		}
		if vTh != nil {
			val = vTh.stackSlice(s.arena)[vSlot]
		}
	}
	var add string
	if val.IsString() {
		add = s.strVal(val)
	} else if val.IsNumber() {
		add = s.FormatValue(val)
		if vTh != nil {
			if cls, ierr := s.InternKey(add); ierr == nil {
				val = StringValue(cls)
				vTh.stackSlice(s.arena)[vSlot] = val
			} else {
				return buf, ierr
			}
		}
	}
	if vTh != nil {
		popNativeSlot(s, vTh, vSlot, val)
	}
	if nameTh != nil && nameSlot >= 0 {
		popNativeSlot(s, nameTh, nameSlot, NilValue())
	}
	if len(add) > 0 {
		nb, err := box.prepareAddValue(s, len(buf), len(add), NilValue(), val)
		if err != nil {
			return buf, err
		}
		if nb != nil {
			buf = adoptLuaBuf(buf, nb)
		}
		buf = append(buf, add...)
	}
	return buf, nil
}

func (s *State) appendTracebackFormatted(box *luaBufBox, buf, piece []byte) ([]byte, error) {
	if box != nil {
		if s.gcNeedsCheck() || s.allocCanFail() {
			return s.appendTracebackFormattedGC(box, buf, piece, nil, -1)
		}
		if len(piece) > 0 {
			capNow := box.logicalCap
			if capNow == 0 {
				capNow = luastdlib.LuaBufferSize
			}
			if capNow-len(buf) < len(piece) {
				return s.appendTracebackFormattedSpill(box, buf, piece)
			}
			if box.bufRef != arena.NullRef && len(buf)+len(piece) > box.bufCap {
				nb, err := box.prepare(s, len(buf), len(piece), NilValue(), NilValue())
				if err != nil {
					return buf, err
				}
				if nb != nil {
					buf = adoptLuaBuf(buf, nb)
				}
			}
		}
	}
	return append(buf, piece...), nil
}

func (s *State) appendTracebackGlobalFuncName(box *luaBufBox, buf, tmp []byte, gnRes globalFuncNameResult) ([]byte, error) {
	p := append(tmp, "function '"...)
	p = append(p, cStringPrefix(gnRes.name)...)
	p = append(p, '\'')
	if gnRes.nameTh != nil {
		return s.appendTracebackFormattedGC(box, buf, p, gnRes.nameTh, gnRes.nameSlot)
	}
	return s.appendTracebackFormatted(box, buf, p)
}

func (s *State) appendTracebackFrame(box *luaBufBox, buf []byte, th *Thread, cfIdx int, hostBoundary bool) ([]byte, error) {
	frames := th.framesSlice(s.arena)
	cf := &frames[cfIdx]
	var tmp [160]byte
	if cf.kind != frameLua {
		fn := cf.nativeFn
		name, namewhat := s.funcNameFromCall(th, cfIdx)
		var err error
		buf, err = s.appendTracebackFormatted(box, buf, append(tmp[:0], "\n\t[C]: in "...))
		if err != nil {
			return buf, err
		}
		if namewhat != "" {
			return s.appendTracebackFormatted(box, buf, appendFuncNameWhat(tmp[:0], name, namewhat))
		}
		gnRes, err := s.findGlobalFuncName(fn, hostBoundary, box != nil)
		if err != nil {
			return buf, err
		}
		if gnRes.found {
			return s.appendTracebackGlobalFuncName(box, buf, tmp[:0], gnRes)
		}
		return s.appendTracebackFormatted(box, buf, append(tmp[:0], '?'))
	}
	cl := s.frameClosure(cf)
	if cl == nil {
		return buf, nil
	}
	isTailCall := cf.isTailCall
	p := s.boundProtoOf(cl).proto
	pc := cf.pc
	if !cf.atCurrentPC && pc > 0 {
		pc--
	}
	line := getFuncLine(p, pc)
	src := p.Source
	if p.NoSource {
		src = "=?"
	}
	ss := shortSrc(src)
	name, namewhat := s.funcNameFromCall(th, cfIdx)
	hdr := append(tmp[:0], "\n\t"...)
	hdr = append(hdr, ss...)
	if line > 0 {
		hdr = append(hdr, ':')
		hdr = strconv.AppendInt(hdr, int64(line), 10)
	}
	hdr = append(hdr, ": in "...)
	var err error
	buf, err = s.appendTracebackFormatted(box, buf, hdr)
	if err != nil {
		return buf, err
	}
	// Match lauxlib.c:96-109 pushfuncname precedence:
	// namewhat -> main chunk -> global func name -> <short_src:linedefined>.
	if namewhat != "" {
		buf, err = s.appendTracebackFormatted(box, buf, appendFuncNameWhat(tmp[:0], name, namewhat))
		if err != nil {
			return buf, err
		}
	} else if p.LineDefined == 0 {
		buf, err = s.appendTracebackFormatted(box, buf, append(tmp[:0], "main chunk"...))
		if err != nil {
			return buf, err
		}
	} else {
		gnRes, err := s.findGlobalFuncName(ClosureValue(cl), hostBoundary, box != nil)
		if err != nil {
			return buf, err
		}
		if gnRes.found {
			buf, err = s.appendTracebackGlobalFuncName(box, buf, tmp[:0], gnRes)
		} else {
			nm := append(tmp[:0], "function <"...)
			nm = append(nm, ss...)
			nm = append(nm, ':')
			nm = strconv.AppendInt(nm, int64(p.LineDefined), 10)
			nm = append(nm, '>')
			buf, err = s.appendTracebackFormatted(box, buf, nm)
		}
		if err != nil {
			return buf, err
		}
	}
	if isTailCall {
		buf, err = s.appendTracebackRaw(box, buf, "\n\t(...tail calls...)")
		if err != nil {
			return buf, err
		}
	}
	return buf, nil
}

func (s *State) writeTraceback(box *luaBufBox, buf []byte, th *Thread, msg string, hasMsg bool, level int, hostBoundary bool) ([]byte, error) {
	const (
		levels1 = 10
		levels2 = 11
	)
	// Match lauxlib.c:127-159: compute initial lastlevel and limit2show BEFORE writing
	// msg/header (so any reentrant _UBOX* registry.__index spill during msg/header sees
	// the pre-write depth), then fetch each level live via visibleFrameAt inside the loop.
	last := s.visibleFrameCount(th) - 1
	limit2show := -1
	if last-level > levels1+levels2 {
		limit2show = levels1
	}
	var err error
	if hasMsg {
		buf, err = s.appendTracebackRaw(box, buf, msg)
		if err != nil {
			return buf, err
		}
		buf, err = s.appendTracebackRaw(box, buf, "\n")
		if err != nil {
			return buf, err
		}
	}
	buf, err = s.appendTracebackRaw(box, buf, "stack traceback:")
	if err != nil {
		return buf, err
	}
	if level < 0 {
		return buf, nil
	}
	var skipTmp [64]byte
	for {
		cfIdx := s.visibleFrameAt(th, level)
		level++
		if cfIdx < 0 {
			break
		}
		if limit2show == 0 {
			limit2show--
			n := last - level - levels2 + 1
			sp := append(skipTmp[:0], "\n\t...\t(skipping "...)
			sp = strconv.AppendInt(sp, int64(n), 10)
			sp = append(sp, " levels)"...)
			buf, err = s.appendTracebackFormatted(box, buf, sp)
			if err != nil {
				return buf, err
			}
			level += n
		} else {
			limit2show--
			buf, err = s.appendTracebackFrame(box, buf, th, cfIdx, hostBoundary)
			if err != nil {
				return buf, err
			}
		}
	}
	return buf, nil
}

func nativeDebugTraceback(s *State, args []Value) ([]Value, error) {
	th, rest, argOff := optThreadArg(s, args)
	var msg string
	hasMsg := false
	if len(rest) >= 1 && !rest[0].IsNil() {
		if !rest[0].IsString() && !rest[0].IsNumber() {
			return []Value{rest[0]}, nil
		}
		str, err := s.checkStringArg(args, argOff)
		if err != nil {
			return nil, err
		}
		msg = cStringPrefix(str)
		hasMsg = true
	}
	defaultLevel := int64(1)
	if th != s.cur() {
		defaultLevel = 0
	}
	lv, err := s.optIntArg(args, argOff+1, defaultLevel)
	if err != nil {
		return nil, err
	}
	resVal, err := s.tracebackValueResolved(th, msg, hasMsg, int(int32(lv)))
	if err != nil {
		return nil, err
	}
	return []Value{resVal}, nil
}

const (
	infoFlagS uint8 = 1 << iota
	infoFlagL
	infoFlagN
	infoFlagU
	infoFlagT
	infoFlagR
	infoFlagF
	infoFlagActL

	defaultGetInfoFlags = infoFlagF | infoFlagL | infoFlagN | infoFlagS | infoFlagR | infoFlagT | infoFlagU
)

// DebugInfo carries Lua 5.5.1 activation-record and function metadata (matching lua_Debug).
type DebugInfo struct {
	What            string
	Name            string
	NameWhat        string
	Source          string
	ShortSrc        string
	LineDefined     int
	LastLineDefined int
	CurrentLine     int
	NUps            int
	NParams         int
	IsVararg        bool
	IsTailCall      bool
	ExtraArgs       int
	FTransfer       int
	NTransfer       int
	Func            Value
	ActiveLines     []int
}

func parseGetInfoFlags(what string) (uint8, bool) {
	var flags uint8
	ok := true
	for i := 0; i < len(what) && what[i] != 0; i++ {
		switch what[i] {
		case 'S':
			flags |= infoFlagS
		case 'l':
			flags |= infoFlagL
		case 'n':
			flags |= infoFlagN
		case 'u':
			flags |= infoFlagU
		case 't':
			flags |= infoFlagT
		case 'r':
			flags |= infoFlagR
		case 'f':
			flags |= infoFlagF
		case 'L':
			flags |= infoFlagActL
		default:
			ok = false
		}
	}
	return flags, ok
}

func (di *DebugInfo) fillC(s *State, fn Value, flags uint8) {
	if flags&infoFlagS != 0 {
		di.What = "C"
		di.Source = "=[C]"
		di.ShortSrc = "[C]"
		di.LineDefined = -1
		di.LastLineDefined = -1
	}
	if flags&infoFlagL != 0 {
		di.CurrentLine = -1
	}
	if flags&infoFlagU != 0 {
		di.NUps = s.nativeUpvalCount(fn)
		di.IsVararg = true
	}
	if flags&infoFlagF != 0 {
		di.Func = fn
	}
}

// fill populates di for either an active stack frame (cfIdx >= 0) or a standalone
// function value (cfIdx < 0). Shared by Lua debug.getinfo and Go host APIs.
func (di *DebugInfo) fill(s *State, th *Thread, cfIdx int, fn Value, flags uint8, wantActiveLines bool) (Value, error) {
	var cf *callFrame
	if cfIdx >= 0 {
		frames := th.framesSlice(s.arena)
		cf = &frames[cfIdx]
		if cf.kind != frameLua {
			if flags&infoFlagF != 0 {
				if cf.nativeFn == hostMsgHandlerVal {
					if err := s.bindDebugHostMsgHandler(th, cfIdx); err != nil {
						return NilValue(), err
					}
					frames = th.framesSlice(s.arena)
					cf = &frames[cfIdx]
				} else if cf.nativeFn == hostRequireLoaderVal {
					if err := s.bindDebugHostRequireLoader(th, cfIdx); err != nil {
						return NilValue(), err
					}
					frames = th.framesSlice(s.arena)
					cf = &frames[cfIdx]
				}
			}
			fn = cf.nativeFn
			di.fillC(s, fn, flags)
			if flags&infoFlagN != 0 {
				di.Name, di.NameWhat = s.funcNameFromCall(th, cfIdx)
			}
			if flags&infoFlagT != 0 {
				di.ExtraArgs = int(cf.extraArgs)
			}
			if flags&infoFlagR != 0 && cf.isHooked {
				di.FTransfer = th.ftransfer
				di.NTransfer = th.ntransfer
			}
			return fn, nil
		}
		if cl := s.frameClosure(cf); cl != nil {
			fn = ClosureValue(cl)
		}
	}
	if fn.IsClosure() {
		p := s.boundProtoOf(s.asClosure(fn)).proto
		if flags&infoFlagS != 0 {
			src := p.Source
			if p.NoSource {
				src = "=?"
			}
			di.Source = src
			di.ShortSrc = shortSrc(src)
			di.LineDefined = p.LineDefined
			di.LastLineDefined = p.LastLineDefined
			if p.LineDefined == 0 {
				di.What = "main"
			} else {
				di.What = "Lua"
			}
		}
		if flags&infoFlagL != 0 {
			di.CurrentLine = -1
			if cf != nil {
				pc := cf.pc
				if !cf.atCurrentPC && pc > 0 {
					pc--
				}
				di.CurrentLine = getFuncLine(p, pc)
			}
		}
		if flags&infoFlagU != 0 {
			di.NUps = len(p.Upvalues)
			di.NParams = int(p.NumParams)
			di.IsVararg = p.IsVararg()
		}
		if flags&infoFlagT != 0 && cf != nil {
			di.IsTailCall = cf.isTailCall
			di.ExtraArgs = int(cf.extraArgs)
		}
		if flags&infoFlagN != 0 && cf != nil {
			di.Name, di.NameWhat = s.funcNameFromCall(th, cfIdx)
		}
		if flags&infoFlagR != 0 && cf != nil && cf.isHooked {
			di.FTransfer = th.ftransfer
			di.NTransfer = th.ntransfer
		}
		if flags&infoFlagF != 0 {
			di.Func = fn
		}
		if wantActiveLines && flags&infoFlagActL != 0 {
			di.ActiveLines = collectActiveLines(p)
		}
		return fn, nil
	}
	di.fillC(s, fn, flags)
	return fn, nil
}

type activeLineSliceSink struct {
	lines []int
	seen  map[int]struct{}
	prev  int
}

func (a *activeLineSliceSink) onLine(ln int) error {
	if ln == a.prev {
		return nil
	}
	a.prev = ln
	if a.seen == nil {
		a.seen = make(map[int]struct{}, 8)
	}
	if _, dup := a.seen[ln]; !dup {
		a.seen[ln] = struct{}{}
		a.lines = append(a.lines, ln)
	}
	return nil
}

type activeLineTableSink struct {
	s   *State
	tbl *Table
}

func (a activeLineTableSink) onLine(ln int) error {
	return a.tbl.RawSetInt(a.s, int64(ln), BoolValue(true))
}

// forEachActiveLine walks p's instruction line table incrementally in O(len(LineInfo))
// (mirroring PUC-Rio ldebug.c:nextline/collectvalidlines), skipping OP_VARARGPREP at pc 0.
func forEachActiveLine(p *bytecode.Proto, onLine func(int) error) error {
	if p == nil || len(p.LineInfo) == 0 {
		return nil
	}
	currentLine := p.LineDefined
	pc := 0
	if p.IsVararg() && len(p.Code) > 0 && p.Code[0].Op() == bytecode.OP_VARARGPREP {
		if d := p.LineInfo[0]; d != -128 {
			currentLine += int(d)
		} else {
			currentLine = getFuncLine(p, 0)
		}
		pc = 1
	}
	for ; pc < len(p.LineInfo); pc++ {
		if d := p.LineInfo[pc]; d != -128 {
			currentLine += int(d)
		} else {
			currentLine = getFuncLine(p, pc)
		}
		if currentLine > 0 {
			if err := onLine(currentLine); err != nil {
				return err
			}
		}
	}
	return nil
}

func collectActiveLines(p *bytecode.Proto) []int {
	sink := activeLineSliceSink{lines: make([]int, 0), prev: -1}
	_ = forEachActiveLine(p, sink.onLine)
	slices.Sort(sink.lines)
	return sink.lines
}

// debugInfoWriter manages live stack-slot ownership and field assignment for debug.getinfo,
// mirroring ldblib.c:112-202 and lapi.c:859-875 (auxsetstr) without nested closures.
type debugInfoWriter struct {
	s          *State
	th         *Thread
	infoVal    Value
	infoTbl    *Table
	resolvedFn Value
	alVal      Value
	flags      uint8
	fSlot      int
	lSlot      int
	iTh        *Thread
	iSlot      int
	stackHeld  bool
	freshPlain bool
}

func (w *debugInfoWriter) pushTargetStackOpts() error {
	var err error
	if w.flags&infoFlagF != 0 {
		w.fSlot, err = pushNativeSlot(w.s, w.th, w.resolvedFn, NilValue())
		if err != nil {
			return err
		}
	}
	if w.flags&infoFlagActL != 0 {
		w.lSlot, err = pushNativeSlot(w.s, w.th, w.alVal, NilValue())
		if err != nil {
			return err
		}
	}
	return nil
}

func (w *debugInfoWriter) popTargetStackOpts() {
	if w.flags&infoFlagActL != 0 {
		w.alVal = popNativeSlot(w.s, w.th, w.lSlot, w.alVal)
	}
	if w.flags&infoFlagF != 0 {
		w.resolvedFn = popNativeSlot(w.s, w.th, w.fSlot, w.resolvedFn)
	}
}

// setSlotVal mirrors lapi.c:859-875 (auxsetstr): v is already live at (vTh, vSlot)
// before interning field name k (so emergency GC cannot collect v) and is popped on success.
func (w *debugInfoWriter) setSlotVal(k string, v Value, vTh *Thread, vSlot int) error {
	s := w.s
	if w.iTh != nil {
		w.infoVal = w.iTh.stackSlice(s.arena)[w.iSlot]
	}
	var err error
	if w.infoVal.IsTable() && !s.asTable(w.infoVal).hasMeta() {
		err = s.rawSetStrVal(s.asTable(w.infoVal), k, v)
	} else {
		var kls *LuaString
		kls, err = s.InternKey(k)
		if err == nil {
			if w.iTh != nil {
				w.infoVal = w.iTh.stackSlice(s.arena)[w.iSlot]
			}
			if vTh != nil {
				v = vTh.stackSlice(s.arena)[vSlot]
			}
			err = s.tableSetStrMode(w.infoVal, kls, v, tableStrSetExposeKey)
		}
	}
	if err == nil && vTh != nil {
		popNativeSlot(s, vTh, vSlot, v)
	}
	return err
}

func (w *debugInfoWriter) setVal(k string, v Value, skipNilFresh bool) error {
	if w.freshPlain {
		if skipNilFresh && v.IsNil() {
			return nil
		}
		return w.s.rawSetStrVal(w.infoTbl, k, v)
	}
	return w.setValSlow(k, v)
}

//go:noinline
func (w *debugInfoWriter) setValSlow(k string, v Value) error {
	if !w.stackHeld {
		return w.s.rawSetStrVal(w.infoTbl, k, v)
	}
	vTh, vSlot, serr := w.s.pushCurNativeSlot(v)
	if serr != nil {
		return serr
	}
	return w.setSlotVal(k, v, vTh, vSlot)
}

func (w *debugInfoWriter) setStr(k, str string) error {
	if w.freshPlain {
		return w.s.rawSetStrStr(w.infoTbl, k, str)
	}
	return w.setOptStrSlow(k, str, true)
}

// setOptStr mirrors ldblib.c:112-115 (settabss -> lua_pushstring + lua_setfield):
// even when hasVal is false (NULL in C, e.g. unnamed chunk's "name"), lua_pushstring
// pushes nil and triggers luaC_checkGC (lapi.c:570-583) when the table is held on stack.
func (w *debugInfoWriter) setOptStr(k, str string, hasVal bool) error {
	if w.freshPlain {
		if !hasVal {
			return nil
		}
		return w.s.rawSetStrStr(w.infoTbl, k, str)
	}
	return w.setOptStrSlow(k, str, hasVal)
}

//go:noinline
func (w *debugInfoWriter) setOptStrSlow(k, str string, hasVal bool) error {
	if !w.stackHeld {
		if !hasVal {
			return w.s.rawSetStrVal(w.infoTbl, k, NilValue())
		}
		return w.s.rawSetStrStr(w.infoTbl, k, str)
	}
	s := w.s
	v := NilValue()
	if hasVal {
		ls, ierr := s.InternKey(str)
		if ierr != nil {
			return ierr
		}
		v = StringValue(ls)
	}
	vTh, vSlot, serr := s.pushCurNativeSlot(v)
	if serr != nil {
		return serr
	}
	if s.gcNeedsCheck() {
		if gerr := s.runNativeSlotGC(NilValue(), false); gerr != nil {
			return gerr
		}
		if vTh != nil {
			v = vTh.stackSlice(s.arena)[vSlot]
		}
	} else {
		s.clearGCCheckArmed()
	}
	return w.setSlotVal(k, v, vTh, vSlot)
}

func (w *debugInfoWriter) treatStackOpt(k string, slot int, val Value, skipNilFresh bool) error {
	if !w.stackHeld {
		return w.setVal(k, val, skipNilFresh)
	}
	return w.treatStackOptSlow(k, slot, val, skipNilFresh)
}

//go:noinline
func (w *debugInfoWriter) treatStackOptSlow(k string, slot int, val Value, skipNilFresh bool) error {
	s := w.s
	if w.iTh != nil {
		if w.th == w.iTh {
			// Match ldblib.c:137 (L == L1): rotate [val, infoVal] -> [infoVal, val] in place.
			st := w.iTh.stackSlice(s.arena)
			w.infoVal = st[w.iSlot]
			val = st[slot]
			st[slot] = w.infoVal
			st[w.iSlot] = val
			vSlot := w.iSlot
			w.iSlot = slot
			return w.setSlotVal(k, val, w.iTh, vSlot)
		}
		// Match ldblib.c:139 (L != L1): xmove val from L1 to L while keeping it rooted.
		val = w.th.stackSlice(s.arena)[slot]
		vTh, vSlot, serr := s.pushCurNativeSlot(val)
		if serr != nil {
			return serr
		}
		popNativeSlot(s, w.th, slot, val)
		return w.setSlotVal(k, val, vTh, vSlot)
	}
	val = popNativeSlot(s, w.th, slot, val)
	return w.setVal(k, val, skipNilFresh)
}

func (w *debugInfoWriter) finish() Value {
	if w.stackHeld && w.iTh != nil {
		w.infoVal = popNativeSlot(w.s, w.iTh, w.iSlot, w.infoVal)
	}
	return w.infoVal
}

func nativeDebugGetInfo(s *State, args []Value) (Value, error) {
	mark := s.PinTempMark()
	v, err := s.debugGetInfoNative(args)
	s.unpinTempIfOpen(mark)
	return v, err
}

func (s *State) debugGetInfoNative(args []Value) (Value, error) {
	th, _, argOff := optThreadArg(s, args)
	// Match ldblib.c:154-169: read optional options string and reject leading '>' FIRST,
	// then check function or integer level (returning nil when level is out of range)
	// BEFORE validating the remaining option characters.
	defaultOpts := argOff+1 >= len(args)
	var optStr string
	var err error
	if defaultOpts {
		optStr = "flnSrtu"
	} else {
		if a1 := args[argOff+1]; a1.IsString() {
			optStr = s.strVal(a1)
		} else {
			optRes, oerr := s.optStringArg(args, argOff+1, "flnSrtu", false, NilValue(), NilValue())
			if oerr != nil {
				return NilValue(), oerr
			}
			optStr = optRes.str
		}
		if len(optStr) > 0 && optStr[0] == '>' {
			return NilValue(), s.badArgErr(argOff+2, "invalid option '>'")
		}
	}

	fn := NilValue()
	cfIdx := -1
	var gtLS *LuaString
	gtPushed := false
	if argOff < len(args) {
		if arg0 := s.nativeArgSlot(argOff, args[argOff]); arg0.IsFunction() {
			fn = arg0
		}
	}
	if fn.IsNil() {
		lv, err := s.checkIntArg(args, argOff)
		if err != nil {
			return NilValue(), err
		}
		cfIdx = s.visibleFrameAt(th, int(int32(lv)))
		if cfIdx < 0 {
			return NilValue(), nil
		}
	} else {
		// Match ldblib.c:158-160 + lapi.c:598-605: lua_pushfstring(L, ">%s", options)
		// pushes ">options" onto L's stack and runs luaC_checkGC BEFORE reading slot arg+1.
		if defaultOpts {
			gtLS, err = s.InternKey(">flnSrtu")
		} else if len(optStr) == 1 && optStr[0] != 0 {
			var gtBuf [2]byte
			gtBuf[0] = '>'
			gtBuf[1] = optStr[0]
			gtLS, err = s.InternKey(unsafe.String(&gtBuf[0], 2))
		} else {
			optPrefix := cStringPrefix(optStr)
			if len(optPrefix) < 64 {
				var buf [64]byte
				buf[0] = '>'
				n := 1 + copy(buf[1:], optPrefix)
				gtLS, err = s.InternKey(unsafe.String(&buf[0], n))
			} else {
				gtLS, err = s.InternKey(">" + optPrefix)
			}
		}
		if err != nil {
			return NilValue(), err
		}
		if s.gcNeedsCheck() {
			if _, _, err := s.pushCurNativeSlot(StringValue(gtLS)); err != nil {
				return NilValue(), err
			}
			gtPushed = true
			if err := s.runNativeSlotGC(NilValue(), false); err != nil {
				return NilValue(), err
			}
			fn = s.nativeArgSlot(argOff, fn)
		} else if s.allocCanFail() || (s.cur() != nil && s.cur().hookMask&HookMaskRet != 0) {
			if _, _, err := s.pushCurNativeSlot(StringValue(gtLS)); err != nil {
				return NilValue(), err
			}
			gtPushed = true
		}
	}
	var flags uint8
	ok := true
	if defaultOpts {
		flags = defaultGetInfoFlags
	} else {
		flags, ok = parseGetInfoFlags(optStr)
	}
	var di DebugInfo
	resolvedFn, err := di.fill(s, th, cfIdx, fn, flags, false)
	if err != nil {
		return NilValue(), err
	}

	if s.allocCanFail() && !resolvedFn.IsNil() {
		if err := s.PinTemp(resolvedFn); err != nil {
			return NilValue(), err
		}
	}
	// Match ldebug.c:415-421 (lua_getinfo): push 'f' and 'L' results even when an
	// invalid option sets status=0, and before ldblib.c:170 lua_newtable runs GC.
	alVal := NilValue()
	if flags&infoFlagActL != 0 && resolvedFn.IsClosure() {
		p := s.boundProtoOf(s.asClosure(resolvedFn)).proto
		al, err := s.NewTable(0, 16)
		if err != nil {
			return NilValue(), err
		}
		alVal = TableValue(al)
		if s.allocCanFail() {
			if err := s.PinTemp(alVal); err != nil {
				return NilValue(), err
			}
		}
		if err := forEachActiveLine(p, activeLineTableSink{s: s, tbl: al}.onLine); err != nil {
			return NilValue(), err
		}
	}
	w := debugInfoWriter{
		s:          s,
		th:         th,
		resolvedFn: resolvedFn,
		alVal:      alVal,
		flags:      flags,
		freshPlain: true,
	}
	if !ok {
		if gtLS != nil && !gtPushed {
			if _, _, err := s.pushCurNativeSlot(StringValue(gtLS)); err != nil {
				return NilValue(), err
			}
		}
		if err := w.pushTargetStackOpts(); err != nil {
			return NilValue(), err
		}
		return NilValue(), s.badArgErr(argOff+2, "invalid option")
	}
	info, err := s.NewTable(0, 12)
	if err != nil {
		return NilValue(), err
	}
	w.infoTbl = info
	w.infoVal = TableValue(info)
	if s.allocCanFail() {
		if err := s.PinTemp(w.infoVal); err != nil {
			return NilValue(), err
		}
	}
	if s.gcNeedsCheck() {
		w.freshPlain = false
		if gtLS != nil && !gtPushed {
			if _, _, err := s.pushCurNativeSlot(StringValue(gtLS)); err != nil {
				return NilValue(), err
			}
		}
		if err := w.pushTargetStackOpts(); err != nil {
			return NilValue(), err
		}
		w.infoVal, err = s.gcStepOnNativeSlot(w.infoVal, NilValue(), false)
		if err != nil {
			w.popTargetStackOpts()
			return NilValue(), err
		}
		if w.infoVal.IsTable() && !s.asTable(w.infoVal).hasMeta() {
			w.infoTbl = s.asTable(w.infoVal)
			w.popTargetStackOpts()
			di.Func = w.resolvedFn
			// Re-pin live values in case __gc replaced 'info', 'L', or 'f' on stack.
			if s.allocCanFail() {
				if err := s.PinTemp(w.infoVal, w.alVal, w.resolvedFn); err != nil {
					return NilValue(), err
				}
			}
		} else {
			// A __gc finalizer attached a metatable to or replaced the empty result table:
			// keep 'f'/'L' on th and infoVal on cur through lua_setfield writes in exact
			// ldblib.c:171-201 order until treatStackOpt consumes each slot.
			w.stackHeld = true
			w.iTh, w.iSlot, err = s.pushCurNativeSlot(w.infoVal)
			if err != nil {
				return NilValue(), err
			}
		}
	} else {
		s.clearGCCheckArmed()
	}
	if flags&infoFlagS != 0 {
		if err := w.setStr("source", di.Source); err != nil {
			return NilValue(), err
		}
		if err := w.setStr("short_src", di.ShortSrc); err != nil {
			return NilValue(), err
		}
		if err := w.setVal("linedefined", IntValue(int64(di.LineDefined)), false); err != nil {
			return NilValue(), err
		}
		if err := w.setVal("lastlinedefined", IntValue(int64(di.LastLineDefined)), false); err != nil {
			return NilValue(), err
		}
		if err := w.setStr("what", di.What); err != nil {
			return NilValue(), err
		}
	}
	if flags&infoFlagL != 0 {
		if err := w.setVal("currentline", IntValue(int64(di.CurrentLine)), false); err != nil {
			return NilValue(), err
		}
	}
	if flags&infoFlagU != 0 {
		if err := w.setVal("nups", IntValue(int64(di.NUps)), false); err != nil {
			return NilValue(), err
		}
		if err := w.setVal("nparams", IntValue(int64(di.NParams)), false); err != nil {
			return NilValue(), err
		}
		if err := w.setVal("isvararg", BoolValue(di.IsVararg), false); err != nil {
			return NilValue(), err
		}
	}
	if flags&infoFlagN != 0 {
		if err := w.setOptStr("name", di.Name, di.Name != "" || di.NameWhat != ""); err != nil {
			return NilValue(), err
		}
		if err := w.setStr("namewhat", di.NameWhat); err != nil {
			return NilValue(), err
		}
	}
	if flags&infoFlagR != 0 {
		if err := w.setVal("ftransfer", IntValue(int64(di.FTransfer)), false); err != nil {
			return NilValue(), err
		}
		if err := w.setVal("ntransfer", IntValue(int64(di.NTransfer)), false); err != nil {
			return NilValue(), err
		}
	}
	if flags&infoFlagT != 0 {
		if err := w.setVal("istailcall", BoolValue(di.IsTailCall), false); err != nil {
			return NilValue(), err
		}
		if err := w.setVal("extraargs", IntValue(int64(di.ExtraArgs)), false); err != nil {
			return NilValue(), err
		}
	}
	if flags&infoFlagActL != 0 {
		if err := w.treatStackOpt("activelines", w.lSlot, w.alVal, true); err != nil {
			return NilValue(), err
		}
	}
	if flags&infoFlagF != 0 {
		if err := w.treatStackOpt("func", w.fSlot, di.Func, false); err != nil {
			return NilValue(), err
		}
	}
	return w.finish(), nil
}

// upvalDiagName matches PUC-Rio ldebug.c:upvalname (returns "?" for NULL, preserving explicit "").
func upvalDiagName(ud bytecode.UpvalDesc) string {
	if ud.Name != "" || ud.EmptyName {
		return ud.Name
	}
	return "?"
}

func findLocalName(p *bytecode.Proto, localIdx, pc int) (string, bool) {
	n := localIdx
	for _, lv := range p.LocVars {
		if lv.StartPC <= pc && pc < lv.EndPC {
			n--
			if n == 0 {
				if lv.Name == "" && !lv.EmptyName {
					return "", false
				}
				return lv.Name, true
			}
		}
	}
	return "", false
}

func opSetsA(op bytecode.OpCode) bool {
	switch op {
	case bytecode.OP_SETUPVAL, bytecode.OP_SETTABUP, bytecode.OP_SETTABLE, bytecode.OP_SETI, bytecode.OP_SETFIELD,
		bytecode.OP_MMBIN, bytecode.OP_MMBINI, bytecode.OP_MMBINK,
		bytecode.OP_CLOSE, bytecode.OP_TBC, bytecode.OP_JMP,
		bytecode.OP_EQ, bytecode.OP_LT, bytecode.OP_LE, bytecode.OP_EQK, bytecode.OP_EQI,
		bytecode.OP_LTI, bytecode.OP_LEI, bytecode.OP_GTI, bytecode.OP_GEI, bytecode.OP_TEST,
		bytecode.OP_RETURN, bytecode.OP_RETURN0, bytecode.OP_RETURN1,
		bytecode.OP_TFORPREP, bytecode.OP_TFORCALL,
		bytecode.OP_SETLIST, bytecode.OP_ERRNNIL, bytecode.OP_VARARGPREP, bytecode.OP_EXTRAARG:
		return false
	default:
		return true
	}
}

func findSetReg(p *bytecode.Proto, lastpc, reg int) int {
	if lastpc < 0 || lastpc >= len(p.Code) {
		return -1
	}
	if op := p.Code[lastpc].Op(); op == bytecode.OP_MMBIN || op == bytecode.OP_MMBINI || op == bytecode.OP_MMBINK {
		lastpc--
	}
	setpc := -1
	jmptarget := 0
	for pc := 0; pc < lastpc; pc++ {
		w := p.Code[pc]
		op := w.Op()
		a := int(w.A())
		sets := false
		switch op {
		case bytecode.OP_LOADNIL:
			b := int(w.B())
			if a <= reg && reg <= a+b {
				sets = true
			}
		case bytecode.OP_TFORCALL:
			if reg >= a+2 {
				sets = true
			}
		case bytecode.OP_CALL, bytecode.OP_TAILCALL:
			if reg >= a {
				sets = true
			}
		case bytecode.OP_JMP:
			dest := pc + 1 + w.SJ()
			if dest <= lastpc && dest > jmptarget {
				jmptarget = dest
			}
		default:
			if opSetsA(op) && reg == a {
				sets = true
			}
		}
		if sets {
			if pc < jmptarget {
				setpc = -1
			} else {
				setpc = pc
			}
		}
	}
	return setpc
}

func constKeyName(p *bytecode.Proto, idx int) (string, string) {
	if idx >= 0 && idx < len(p.Consts) && p.Consts[idx].Kind == bytecode.ConstString {
		return p.Consts[idx].Str, "constant"
	}
	return "?", ""
}

// basicGetObjName mirrors PUC-Rio ldebug.c:505-533 (basicgetobjname).
func basicGetObjName(p *bytecode.Proto, pc, reg int) (name, kind string, setPC int) {
	if localName, ok := findLocalName(p, reg+1, pc); ok {
		return localName, "local", pc
	}
	setPC = findSetReg(p, pc, reg)
	if setPC != -1 {
		w := p.Code[setPC]
		switch w.Op() {
		case bytecode.OP_MOVE:
			b := int(w.B())
			if b < int(w.A()) {
				return basicGetObjName(p, setPC, b)
			}
		case bytecode.OP_GETUPVAL:
			uvIdx := int(w.B())
			if uvIdx < len(p.Upvalues) {
				return upvalDiagName(p.Upvalues[uvIdx]), "upvalue", setPC
			}
			return "?", "upvalue", setPC
		case bytecode.OP_LOADK:
			n, k := constKeyName(p, w.Bx())
			return n, k, setPC
		case bytecode.OP_LOADKX:
			if setPC+1 < len(p.Code) {
				n, k := constKeyName(p, p.Code[setPC+1].Ax())
				return n, k, setPC
			}
			return "?", "", setPC
		}
	}
	return "", "", setPC
}

// regKeyName mirrors PUC-Rio ldebug.c:539-543 (rname): returns the constant key name
// or "?" whenever the key register is a local/expression rather than a string constant.
func regKeyName(p *bytecode.Proto, pc, reg int) string {
	name, kind, _ := basicGetObjName(p, pc, reg)
	if kind == "constant" {
		return name
	}
	return "?"
}

// envFieldKind mirrors PUC-Rio ldebug.c:550-563 (isEnv): reports "global" when the
// indexed table is local or upvalue "_ENV", otherwise "field".
func envFieldKind(p *bytecode.Proto, pc int, w bytecode.Instruction) string {
	t := int(w.B())
	var name string
	if w.Op() == bytecode.OP_GETTABUP {
		if t < len(p.Upvalues) {
			name = upvalDiagName(p.Upvalues[t])
		}
	} else {
		n, kind, _ := basicGetObjName(p, pc, t)
		if kind == "local" || kind == "upvalue" {
			name = n
		}
	}
	if name == "_ENV" {
		return "global"
	}
	return "field"
}

// findObjectName mirrors PUC-Rio ldebug.c:569-606 (getobjname).
func findObjectName(p *bytecode.Proto, reg, lastpc int) (string, string) {
	name, kind, setPC := basicGetObjName(p, lastpc, reg)
	if kind != "" {
		return name, kind
	}
	if setPC != -1 {
		w := p.Code[setPC]
		switch w.Op() {
		case bytecode.OP_GETTABUP:
			n, _ := constKeyName(p, int(w.C()))
			return n, envFieldKind(p, setPC, w)
		case bytecode.OP_GETTABLE, bytecode.OP_GETVARG:
			return regKeyName(p, setPC, int(w.C())), envFieldKind(p, setPC, w)
		case bytecode.OP_GETI:
			return "integer index", "field"
		case bytecode.OP_GETFIELD:
			n, _ := constKeyName(p, int(w.C()))
			return n, envFieldKind(p, setPC, w)
		case bytecode.OP_SELF:
			n, _ := constKeyName(p, int(w.C()))
			return n, "method"
		}
	}
	return "", ""
}

func (s *State) funcNameFromCallerFrame(caller *callFrame) (string, string) {
	if caller == nil || caller.kind != frameLua {
		return "", ""
	}
	cl := s.frameClosure(caller)
	if cl == nil {
		return "", ""
	}
	p := s.boundProtoOf(cl).proto
	pc := caller.pc - 1
	if pc < 0 || pc >= len(p.Code) {
		return "", ""
	}
	w := p.Code[pc]
	switch w.Op() {
	case bytecode.OP_CALL, bytecode.OP_TAILCALL:
		name, kind := findObjectName(p, int(w.A()), pc)
		return cStringPrefix(name), kind
	case bytecode.OP_TFORCALL:
		return "for iterator", "for iterator"
	case bytecode.OP_SELF, bytecode.OP_GETTABUP, bytecode.OP_GETTABLE, bytecode.OP_GETI, bytecode.OP_GETFIELD:
		return "index", "metamethod"
	case bytecode.OP_SETTABUP, bytecode.OP_SETTABLE, bytecode.OP_SETI, bytecode.OP_SETFIELD:
		return "newindex", "metamethod"
	case bytecode.OP_MMBIN, bytecode.OP_MMBINI, bytecode.OP_MMBINK:
		tm := TM(w.C())
		if tm < tmCount {
			return strings.TrimPrefix(tmNames[tm], "__"), "metamethod"
		}
	case bytecode.OP_UNM:
		return "unm", "metamethod"
	case bytecode.OP_BNOT:
		return "bnot", "metamethod"
	case bytecode.OP_LEN:
		return "len", "metamethod"
	case bytecode.OP_CONCAT:
		return "concat", "metamethod"
	case bytecode.OP_EQ:
		return "eq", "metamethod"
	case bytecode.OP_LT, bytecode.OP_LTI, bytecode.OP_GTI:
		return "lt", "metamethod"
	case bytecode.OP_LE, bytecode.OP_LEI, bytecode.OP_GEI:
		return "le", "metamethod"
	case bytecode.OP_CLOSE, bytecode.OP_RETURN:
		return "close", "metamethod"
	}
	return "", ""
}

func (s *State) funcNameFromCall(th *Thread, cfIdx int) (string, string) {
	if cfIdx < 0 || cfIdx >= th.nframe {
		return "", ""
	}
	frames := th.framesSlice(s.arena)
	if frames[cfIdx].isTailCall {
		return "", ""
	}
	if cfIdx == 0 {
		if th.baseFinalizer {
			return "__gc", "metamethod"
		}
		return "", ""
	}
	callerIdx := cfIdx - 1
	// Match PUC-Rio ldebug.c:661-668 (funcnamefromcall): inspect caller's CIST_HOOKED / CIST_FIN.
	if frames[callerIdx].isHooked {
		return "?", "hook"
	}
	if frames[callerIdx].isFinalizer {
		return "__gc", "metamethod"
	}
	if frames[callerIdx].kind != frameLua {
		return "", ""
	}
	return s.funcNameFromCallerFrame(&frames[callerIdx])
}

// frameVisibleBounds returns the exclusive raw stack upper bound for frames[cfIdx]
// (skipping any internal topProtected frame above cfIdx) and the hidden internal
// pcall bool sentinel slot index (or -1 if none).
func frameVisibleBounds(th *Thread, frames []callFrame, cfIdx int) (rawEnd int, sentinel int) {
	sentinel = -1
	nextIdx := cfIdx + 1
	if nextIdx < th.nframe && frames[nextIdx].topProtected {
		if frames[nextIdx].kind == framePCall {
			sentinel = frames[nextIdx].funcIdx
		}
		nextIdx++
	}
	if nextIdx < th.nframe {
		rawEnd = frames[nextIdx].base - 1
	} else {
		rawEnd = th.top
	}
	return rawEnd, sentinel
}

// visibleFrameAt walks active frames from top to bottom, skipping internal
// topProtected boundaries, and returns the frame index at 0-based visible depth target
// (or -1 if out of range).
func (s *State) visibleFrameAt(th *Thread, target int) int {
	if target < 0 {
		return -1
	}
	frames := th.framesSlice(s.arena)
	seen := 0
	for i := th.nframe - 1; i >= 0; i-- {
		if frames[i].topProtected {
			continue
		}
		if seen == target {
			return i
		}
		seen++
	}
	return -1
}

func (s *State) visibleFrameCount(th *Thread) int {
	frames := th.framesSlice(s.arena)
	seen := 0
	for i := th.nframe - 1; i >= 0; i-- {
		if !frames[i].topProtected {
			seen++
		}
	}
	return seen
}

func (s *State) resolveLocalSlot(th *Thread, cfIdx, idx int) (name string, slotIdx int, ok bool) {
	if idx == 0 {
		return "", 0, false
	}
	frames := th.framesSlice(s.arena)
	cf := &frames[cfIdx]
	stackLen := len(th.stackSlice(s.arena))
	var p *bytecode.Proto
	if cf.kind == frameLua {
		cl := s.frameClosure(cf)
		if cl == nil {
			return "", 0, false
		}
		p = s.boundProtoOf(cl).proto
		if idx < 0 {
			if p.Flag&bytecode.PFVarargHidden == 0 || idx == math.MinInt {
				return "", 0, false
			}
			vi := -int64(idx)
			if vi >= 1 && vi <= int64(cf.nextraargs) && cf.base-1 >= cf.nextraargs {
				return "(vararg)", cf.base - 1 - cf.nextraargs + int(vi) - 1, true
			}
			return "", 0, false
		}
	} else if idx < 1 {
		return "", 0, false
	}
	rawEnd, sentinel := frameVisibleBounds(th, frames, cfIdx)
	limit := max(0, rawEnd-cf.base)
	hasSentinel := sentinel >= cf.base && sentinel < rawEnd
	if hasSentinel {
		limit--
	}
	if cf.kind == frameLua && cf.isHooked && th.ntransfer > 0 {
		if tLim := th.ftransfer + th.ntransfer - 1; tLim > limit {
			limit = tLim
		}
	}
	if idx > limit {
		return "", 0, false
	}
	slotIdx = cf.base + idx - 1
	if hasSentinel && slotIdx >= sentinel {
		slotIdx++
	}
	if slotIdx >= stackLen {
		return "", 0, false
	}
	if cf.kind != frameLua {
		return "(C temporary)", slotIdx, true
	}
	pc := cf.pc
	if !cf.atCurrentPC && pc > 0 {
		pc--
	}
	if ln, found := findLocalName(p, idx, pc); found {
		return ln, slotIdx, true
	}
	return "(temporary)", slotIdx, true
}

// finishDebugName mirrors lapi.c:570-583 (lua_pushstring -> luaC_checkGC even on NULL):
// pushes name (or nil when !ok), runs pending GC with that slot live, and returns it.
func (s *State) finishDebugName(name string, ok bool) ([]Value, error) {
	resVal := NilValue()
	if ok {
		ls, err := s.InternKey(name)
		if err != nil {
			return nil, err
		}
		resVal = StringValue(ls)
	}
	if s.gcNeedsCheck() {
		var err error
		resVal, err = s.gcStepOnNativeSlot(resVal, NilValue(), false)
		if err != nil {
			return nil, err
		}
	} else {
		s.clearGCCheckArmed()
	}
	return []Value{resVal}, nil
}

// finishDebugNamedVal mirrors ldblib.c:224-227 / 267-269: push value first, then
// lua_pushstring(name) with its GC check before rotating [value, name] -> [name, value].
func (s *State) finishDebugNamedVal(name string, val Value) ([]Value, error) {
	ls, err := s.InternKey(name)
	if err != nil {
		return nil, err
	}
	nameVal := StringValue(ls)
	if s.gcNeedsCheck() {
		vTh, vSlot, serr := s.pushCurNativeSlot(val)
		if serr != nil {
			return nil, serr
		}
		nTh, nSlot, serr := s.pushCurNativeSlot(nameVal)
		if serr != nil {
			if vTh != nil {
				popNativeSlot(s, vTh, vSlot, val)
			}
			return nil, serr
		}
		gerr := s.runNativeSlotGC(NilValue(), false)
		if nTh != nil {
			nameVal = popNativeSlot(s, nTh, nSlot, nameVal)
		}
		if vTh != nil {
			val = popNativeSlot(s, vTh, vSlot, val)
		}
		if gerr != nil {
			return nil, gerr
		}
	} else {
		s.clearGCCheckArmed()
	}
	return []Value{nameVal, val}, nil
}

func (s *State) readDebugLocal(th *Thread, cfIdx, slotIdx int) (Value, error) {
	val := th.stackSlice(s.arena)[slotIdx]
	if val != hostMsgHandlerVal {
		return val, nil
	}
	frames := th.framesSlice(s.arena)
	if pcallIdx := cfIdx + 1; pcallIdx < th.nframe {
		if pf := &frames[pcallIdx]; pf.kind == frameXPCall && pf.topProtected && pf.xpcallErrSlot() == slotIdx {
			return s.bindDebugHostMsgHandlerForPCall(th, pcallIdx)
		}
	}
	return val, nil
}

func nativeDebugGetLocal(s *State, args []Value) ([]Value, error) {
	th, rest, argOff := optThreadArg(s, args)
	rawIdx, err := s.checkIntArg(args, argOff+1)
	if err != nil {
		return nil, err
	}
	idx := int(int32(rawIdx))
	if len(rest) >= 1 && rest[0].IsFunction() {
		// Match ldblib.c:211-213: push function copy onto L's stack before lua_getlocal(L, NULL, nvar).
		if _, _, err := s.pushCurNativeSlot(rest[0]); err != nil {
			return nil, err
		}
		name, ok, err := s.GetFuncParam(rest[0], idx)
		if err != nil {
			return nil, err
		}
		return s.finishDebugName(name, ok)
	}
	lv, err := s.checkIntArg(args, argOff)
	if err != nil {
		return nil, err
	}
	cfIdx := s.visibleFrameAt(th, int(int32(lv)))
	if cfIdx < 0 {
		return nil, s.badArgErr(argOff+1, "level out of range")
	}
	name, slotIdx, ok := s.resolveLocalSlot(th, cfIdx, idx)
	if !ok {
		return []Value{NilValue()}, nil
	}
	val, err := s.readDebugLocal(th, cfIdx, slotIdx)
	if err != nil {
		return nil, err
	}
	return s.finishDebugNamedVal(name, val)
}

func (s *State) maybeClearTopProtectedErrCause(th *Thread, cfIdx, slotIdx int, oldVal, newVal Value) {
	if newVal == oldVal || cfIdx+1 >= th.nframe {
		return
	}
	pcf := &th.framesSlice(s.arena)[cfIdx+1]
	if !pcf.topProtected || pcf.closeResume != 2 || (pcf.closeStatus != closeErrRun && pcf.closeStatus != closeErrErr) {
		return
	}
	if slotIdx == pcf.oldTop-1 {
		s.clearTopProtectedErrCause(th, cfIdx+1)
	}
}

func nativeDebugSetLocal(s *State, args []Value) ([]Value, error) {
	th, rest, argOff := optThreadArg(s, args)
	lv, err := s.checkIntArg(args, argOff)
	if err != nil {
		return nil, err
	}
	rawIdx, err := s.checkIntArg(args, argOff+1)
	if err != nil {
		return nil, err
	}
	idx := int(int32(rawIdx))
	cfIdx := s.visibleFrameAt(th, int(int32(lv)))
	if cfIdx < 0 {
		return nil, s.badArgErr(argOff+1, "level out of range")
	}
	if _, err := s.checkAnyArg(args, argOff+2); err != nil {
		return nil, err
	}
	// Match PUC-Rio ldblib.c:247-254: truncate caller to arg+3, xmove top value to target
	// thread L1 (visible at L1 level 0 while lua_setlocal searches), then pop from L1.
	if err := s.setNativeFrameTop(argOff + 3); err != nil {
		return nil, err
	}
	val := s.nativeArgSlot(argOff+2, rest[2])
	var (
		name    string
		slotIdx int
		ok      bool
	)
	if th != s.cur() {
		if err := s.setNativeFrameTop(argOff + 2); err != nil {
			return nil, err
		}
		movedSlot, perr := pushNativeSlot(s, th, val, NilValue())
		if perr != nil {
			return nil, perr
		}
		name, slotIdx, ok = s.resolveLocalSlot(th, cfIdx, idx)
		if ok {
			oldVal := th.stackSlice(s.arena)[slotIdx]
			th.setLocalSlot(s.arena, slotIdx, val)
			s.maybeClearTopProtectedErrCause(th, cfIdx, slotIdx, oldVal, val)
		}
		popNativeSlot(s, th, movedSlot, val)
	} else {
		name, slotIdx, ok = s.resolveLocalSlot(th, cfIdx, idx)
		if ok {
			oldVal := th.stackSlice(s.arena)[slotIdx]
			th.setLocalSlot(s.arena, slotIdx, val)
			s.maybeClearTopProtectedErrCause(th, cfIdx, slotIdx, oldVal, val)
		}
		if err := s.setNativeFrameTop(argOff + 2); err != nil {
			return nil, err
		}
	}
	return s.finishDebugName(name, ok)
}

func nativeDebugGetUpvalue(s *State, args []Value) ([]Value, error) {
	rawIdx, err := s.checkIntArg(args, 1)
	if err != nil {
		return nil, err
	}
	idx := int(int32(rawIdx))
	fnVal, err := s.checkTypeArg(args, 0, TypeFunction)
	if err != nil {
		return nil, err
	}
	name, val, ok, err := s.GetFuncUpvalue(fnVal, idx)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	return s.finishDebugNamedVal(name, val)
}

func nativeDebugSetUpvalue(s *State, args []Value) ([]Value, error) {
	if _, err := s.checkAnyArg(args, 2); err != nil {
		return nil, err
	}
	rawIdx, err := s.checkIntArg(args, 1)
	if err != nil {
		return nil, err
	}
	idx := int(int32(rawIdx))
	fnVal, err := s.checkTypeArg(args, 0, TypeFunction)
	if err != nil {
		return nil, err
	}
	// Match PUC-Rio ldblib.c:278-281 + lapi.c:lua_setupvalue: lua_setupvalue pops the
	// value from stack top (last argument) when extra arguments are supplied.
	val := s.nativeArgSlot(len(args)-1, args[len(args)-1])
	name, ok, err := s.SetFuncUpvalue(fnVal, idx, val)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	if err := s.setNativeFrameTop(len(args) - 1); err != nil {
		return nil, err
	}
	return s.finishDebugName(name, true)
}

func nativeDebugUpvalueID(s *State, args []Value) ([]Value, error) {
	rawIdx, err := s.checkIntArg(args, 1)
	if err != nil {
		return nil, err
	}
	idx := int(int32(rawIdx))
	fnVal, err := s.checkTypeArg(args, 0, TypeFunction)
	if err != nil {
		return nil, err
	}
	tok, ok, err := s.UpvalueID(fnVal, idx)
	if err != nil {
		return nil, err
	}
	if !ok {
		return []Value{NilValue()}, nil
	}
	return []Value{lightUDTokenValue(tok)}, nil
}

func nativeDebugUpvalueJoin(s *State, args []Value) ([]Value, error) {
	rawN1, err := s.checkIntArg(args, 1)
	if err != nil {
		return nil, err
	}
	n1 := int(int32(rawN1))
	f1, err := s.checkTypeArg(args, 0, TypeFunction)
	if err != nil {
		return nil, err
	}
	if !f1.IsClosure() {
		if n1 < 1 || n1 > s.nativeUpvalCount(f1) {
			return nil, s.badArgErr(2, "invalid upvalue index")
		}
	} else if n1 < 1 || n1 > s.closureUpvalCount(s.asClosure(f1)) {
		return nil, s.badArgErr(2, "invalid upvalue index")
	}
	rawN2, err := s.checkIntArg(args, 3)
	if err != nil {
		return nil, err
	}
	n2 := int(int32(rawN2))
	f2, err := s.checkTypeArg(args, 2, TypeFunction)
	if err != nil {
		return nil, err
	}
	if !f2.IsClosure() {
		if n2 < 1 || n2 > s.nativeUpvalCount(f2) {
			return nil, s.badArgErr(4, "invalid upvalue index")
		}
	} else if n2 < 1 || n2 > s.closureUpvalCount(s.asClosure(f2)) {
		return nil, s.badArgErr(4, "invalid upvalue index")
	}
	if !f1.IsClosure() {
		return nil, s.badArgErr(1, "Lua function expected")
	}
	if !f2.IsClosure() {
		return nil, s.badArgErr(3, "Lua function expected")
	}
	s.joinClosureUpvals(s.asClosure(f1), n1-1, s.asClosure(f2), n2-1)
	return nil, nil
}

func (s *State) joinClosureUpvals(c1 *Closure, idx1 int, c2 *Closure, idx2 int) {
	s.setClosureUpval(c1, idx1, s.closureUpval(c2, idx2))
	s.protoEpoch++
}

func nativeDebugGetMetatable(s *State, args []Value) ([]Value, error) {
	v, err := s.checkAnyArg(args, 0)
	if err != nil {
		return nil, err
	}
	mt := s.getMetatableOf(v)
	if mt == nil {
		return []Value{NilValue()}, nil
	}
	return []Value{TableValue(mt)}, nil
}

func nativeDebugSetMetatable(s *State, args []Value) ([]Value, error) {
	if len(args) < 2 {
		return nil, s.typeArgErr(2, "nil or table", NilValue(), false)
	}
	var mt *Table
	if !args[1].IsNil() {
		if !args[1].IsTable() {
			return nil, s.typeArgErr(2, "nil or table", args[1], true)
		}
		mt = s.asTable(args[1])
	}
	if err := s.SetMetatableOf(args[0], mt); err != nil {
		return nil, err
	}
	return []Value{args[0]}, nil
}

func nativeDebugGetRegistry(s *State, _ []Value) ([]Value, error) {
	return []Value{TableValue(s.registry())}, nil
}

func nativeDebugGetUserValue(s *State, args []Value) ([]Value, error) {
	rawN, err := s.optIntArg(args, 1, 1)
	if err != nil {
		return nil, err
	}
	n := int(int32(rawN))
	if len(args) == 0 || n < 1 {
		return []Value{NilValue()}, nil
	}
	val, ok := s.UserdataUValue(s.AsUserdata(args[0]), n-1)
	if !ok {
		return []Value{NilValue()}, nil
	}
	return []Value{val, BoolValue(true)}, nil
}

func nativeDebugSetUserValue(s *State, args []Value) ([]Value, error) {
	rawN, err := s.optIntArg(args, 2, 1)
	if err != nil {
		return nil, err
	}
	n := int(int32(rawN))
	if len(args) == 0 || !args[0].IsUserdata() {
		var v Value
		if len(args) >= 1 {
			v = args[0]
		}
		return nil, s.typeArgErr(1, "userdata", v, len(args) >= 1)
	}
	if len(args) < 2 {
		return nil, s.badArgErr(2, "value expected")
	}
	if n < 1 || !s.SetUserdataUValue(s.asUserdata(args[0]), n-1, args[1]) {
		return []Value{NilValue()}, nil
	}
	return []Value{args[0]}, nil
}

type hostHookRunner interface {
	invoke(s *State, th *Thread, event HookEvent, line int) error
}

type vmHostHook HostHookFunc

func (h vmHostHook) invoke(s *State, th *Thread, event HookEvent, line int) error {
	return h(s, th, event, line)
}

type ownerHostHook[H any] func(H, HookEvent, int) error

func (h ownerHostHook[H]) invoke(s *State, _ *Thread, event HookEvent, line int) error {
	owner, _ := s.owner.(H)
	return h(owner, event, line)
}

func (s *State) resolveDebugThread(th *Thread) (*Thread, error) {
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	if th == nil {
		th = s.cur()
		if th == nil {
			return nil, fmt.Errorf("moelua: nil thread")
		}
		return th, nil
	}
	if !s.ownsThread(th) {
		return nil, fmt.Errorf("moelua: thread belongs to another State")
	}
	return th, nil
}

func (s *State) clearHostHook(th *Thread) {
	if th != nil && th.hostHookRef != arena.NullGoHandle {
		if s.goRefs != nil {
			s.goRefs.Free(th.hostHookRef)
		}
		th.hostHookRef = arena.NullGoHandle
	}
}

type rawStateProvider interface {
	Raw() *State
}

func (s *State) setHostHookRunner(th *Thread, runner hostHookRunner, mask HookMask, count int) error {
	pt, err := s.resolveAndPinDebugThread(th)
	if err != nil {
		return err
	}
	err = s.setHostHookResolved(pt.th, runner, mask, count)
	pt.release(s)
	return err
}

func (s *State) setHostHookResolved(th *Thread, runner hostHookRunner, mask HookMask, count int) error {
	const validMask = HookMaskCall | HookMaskRet | HookMaskLine | HookMaskCount
	mask &= validMask
	if runner == nil || mask == 0 {
		if err := s.clearLuaHookKey(th); err != nil {
			return err
		}
		if s.IsClosed() {
			return ErrStateClosed
		}
		th.hook = NilValue()
		s.clearHostHook(th)
		th.hookMask = 0
		th.baseHookCount = count
		th.hookCount = count
		return nil
	}
	var newRef arena.GoHandle
	if th.hostHookRef == arena.NullGoHandle {
		h, aerr := s.allocGoRefWithRoot(runner, ThreadValue(th))
		if aerr != nil {
			return aerr
		}
		newRef = h
	}
	if err := s.clearLuaHookKey(th); err != nil {
		if !s.IsClosed() && newRef != arena.NullGoHandle {
			s.goRefs.Free(newRef)
		}
		return err
	}
	if s.IsClosed() {
		return ErrStateClosed
	}
	if newRef != arena.NullGoHandle {
		// Reentrant SetHostHook during registry.__index may have installed its own
		// GoRefs handle on th; release it before taking ownership with newRef.
		if th.hostHookRef != arena.NullGoHandle {
			s.goRefs.Free(th.hostHookRef)
		}
		th.hostHookRef = newRef
	} else if th.hostHookRef == arena.NullGoHandle || !s.goRefs.Set(th.hostHookRef, runner) {
		h, aerr := s.allocGoRefWithRoot(runner, ThreadValue(th))
		if aerr != nil {
			return aerr
		}
		th.hostHookRef = h
	}
	th.hook = NilValue()
	th.hookMask = mask
	th.baseHookCount = count
	th.hookCount = count
	s.syncThreadHookOldPC(th)
	return nil
}

// SetHostHook installs or clears a Go-level debug hook on th (or the active thread
// when th is nil), strictly honoring Lua 5.5.1 lua_sethook(L, f, mask, count):
// count does not implicitly enable HookMaskCount, and passing fn == nil or mask == 0
// disables hooks while recording baseHookCount = count. As a Go host API safeguard,
// installing, replacing, or clearing a host hook also removes any stale Lua hook entry
// for th in registry._HOOKKEY.
func (s *State) SetHostHook(th *Thread, fn HostHookFunc, mask HookMask, count int) error {
	var runner hostHookRunner
	if fn != nil {
		runner = vmHostHook(fn)
	}
	return s.setHostHookRunner(th, runner, mask, count)
}

// SetOwnerHostHook installs or clears a typed owner-bound Go host hook on th (or the
// active thread when th is nil) with zero per-invocation allocation and exact round-trip
// retrieval via GetOwnerHostHook.
func (s *State) SetOwnerHostHook[H any](th *Thread, fn func(H, HookEvent, int) error, mask HookMask, count int) error {
	var runner hostHookRunner
	if fn != nil {
		runner = ownerHostHook[H](fn)
	}
	return s.setHostHookRunner(th, runner, mask, count)
}

// GetHostHook returns the active Go-level host hook (nil if none or if a Lua hook is
// active), hook mask, and base hook count on th (or the active thread when th is nil),
// matching lua_gethook / lua_gethookmask / lua_gethookcount.
func (s *State) GetHostHook(th *Thread) (HostHookFunc, HookMask, int, error) {
	th, err := s.resolveDebugThread(th)
	if err != nil {
		return nil, 0, 0, err
	}
	var fn HostHookFunc
	if th.hostHookRef != arena.NullGoHandle {
		if raw, ok := s.goRefs.Get(th.hostHookRef); ok {
			switch h := raw.(type) {
			case vmHostHook:
				fn = HostHookFunc(h)
			case hostHookRunner:
				fn = h.invoke
			}
		}
	}
	return fn, th.hookMask, th.baseHookCount, nil
}

type ownerHostHookAdapter[H any] struct {
	h hostHookRunner
}

func (a ownerHostHookAdapter[H]) invoke(owner H, ev HookEvent, line int) error {
	p, ok := any(owner).(rawStateProvider)
	if !ok {
		return fmt.Errorf("moelua: owner %T does not provide raw State", owner)
	}
	rs := p.Raw()
	if rs == nil {
		return ErrStateClosed
	}
	return a.h.invoke(rs, rs.cur(), ev, line)
}

// GetOwnerHostHook returns the active typed owner-bound Go host hook (or nil if none
// or a Lua hook is active), hook mask, and base hook count on th (or the active thread
// when th is nil).
func (s *State) GetOwnerHostHook[H any](th *Thread) (func(H, HookEvent, int) error, HookMask, int, error) {
	th, err := s.resolveDebugThread(th)
	if err != nil {
		return nil, 0, 0, err
	}
	var fn func(H, HookEvent, int) error
	if th.hostHookRef != arena.NullGoHandle {
		if raw, ok := s.goRefs.Get(th.hostHookRef); ok {
			switch h := raw.(type) {
			case ownerHostHook[H]:
				fn = (func(H, HookEvent, int) error)(h)
			case hostHookRunner:
				fn = ownerHostHookAdapter[H]{h: h}.invoke
			}
		}
	}
	return fn, th.hookMask, th.baseHookCount, nil
}

// HasStack reports whether th (or the active thread if nil) has a visible activation
// frame at 0-based level (matching lua_getstack).
func (s *State) HasStack(th *Thread, level int) (bool, error) {
	th, err := s.resolveDebugThread(th)
	if err != nil {
		return false, err
	}
	return s.visibleFrameAt(th, level) >= 0, nil
}

// StackDepth returns the number of visible activation frames on th (or the active thread
// if nil).
func (s *State) StackDepth(th *Thread) (int, error) {
	th, err := s.resolveDebugThread(th)
	if err != nil {
		return 0, err
	}
	return s.visibleFrameCount(th), nil
}

// GetStackInfo inspects the activation frame at 0-based level on th (or the active thread
// if nil), matching lua_getstack + lua_getinfo. Empty what selects "flnSrtu".
func (s *State) GetStackInfo(th *Thread, level int, what string) (DebugInfo, bool, error) {
	th, err := s.resolveDebugThread(th)
	if err != nil {
		return DebugInfo{}, false, err
	}
	if len(what) > 0 && what[0] == '>' {
		return DebugInfo{}, false, fmt.Errorf("invalid option '>'")
	}
	cfIdx := s.visibleFrameAt(th, level)
	if cfIdx < 0 {
		return DebugInfo{}, false, nil
	}
	flags := defaultGetInfoFlags
	if what != "" {
		var ok bool
		flags, ok = parseGetInfoFlags(what)
		if !ok {
			return DebugInfo{}, false, fmt.Errorf("invalid option")
		}
	}
	var di DebugInfo
	_, err = di.fill(s, th, cfIdx, NilValue(), flags, true)
	if err != nil {
		return DebugInfo{}, false, err
	}
	return di, true, nil
}

// GetFuncInfo inspects a Lua closure or native function value without consulting the call
// stack (matching lua_getinfo(">"+what, ar)). Empty what selects "flnSrtu".
func (s *State) GetFuncInfo(fn Value, what string) (DebugInfo, error) {
	if s.IsClosed() {
		return DebugInfo{}, ErrStateClosed
	}
	if !fn.IsFunction() {
		return DebugInfo{}, fmt.Errorf("function expected, got %s", s.ObjTypeName(fn))
	}
	if len(what) > 0 && what[0] == '>' {
		return DebugInfo{}, fmt.Errorf("invalid option '>'")
	}
	flags := defaultGetInfoFlags
	if what != "" {
		var ok bool
		flags, ok = parseGetInfoFlags(what)
		if !ok {
			return DebugInfo{}, fmt.Errorf("invalid option")
		}
	}
	var di DebugInfo
	_, err := di.fill(s, nil, -1, fn, flags, true)
	return di, err
}

// GetFuncParam returns the 1-based parameter name of a Lua closure (matching lua_getlocal(L, NULL, index)).
func (s *State) GetFuncParam(fn Value, index int) (string, bool, error) {
	if s.IsClosed() {
		return "", false, ErrStateClosed
	}
	if !fn.IsClosure() {
		return "", false, nil
	}
	p := s.boundProtoOf(s.asClosure(fn)).proto
	if index < 1 || index > int(p.NumParams) {
		return "", false, nil
	}
	name, ok := findLocalName(p, index, 0)
	return name, ok, nil
}

// GetLocal reads local (index > 0) or hidden vararg (index < 0) slot index at 0-based
// stack level on th (or the active thread if nil), matching lua_getlocal.
func (s *State) GetLocal(th *Thread, level, index int) (string, Value, bool, error) {
	th, err := s.resolveDebugThread(th)
	if err != nil {
		return "", NilValue(), false, err
	}
	cfIdx := s.visibleFrameAt(th, level)
	if cfIdx < 0 {
		return "", NilValue(), false, nil
	}
	name, slotIdx, ok := s.resolveLocalSlot(th, cfIdx, index)
	if !ok {
		return "", NilValue(), false, nil
	}
	val, err := s.readDebugLocal(th, cfIdx, slotIdx)
	if err != nil {
		return "", NilValue(), false, err
	}
	return name, val, true, nil
}

// SetLocal writes local (index > 0) or hidden vararg (index < 0) slot index at 0-based
// stack level on th (or the active thread if nil), matching lua_setlocal.
func (s *State) SetLocal(th *Thread, level, index int, val Value) (string, bool, error) {
	th, err := s.resolveDebugThread(th)
	if err != nil {
		return "", false, err
	}
	cfIdx := s.visibleFrameAt(th, level)
	if cfIdx < 0 {
		return "", false, nil
	}
	name, slotIdx, ok := s.resolveLocalSlot(th, cfIdx, index)
	if !ok {
		return "", false, nil
	}
	oldVal := th.stackSlice(s.arena)[slotIdx]
	th.setLocalSlot(s.arena, slotIdx, val)
	s.maybeClearTopProtectedErrCause(th, cfIdx, slotIdx, oldVal, val)
	return name, true, nil
}

func (s *State) closureUpvalName(cl *Closure, idx int) string {
	p := s.boundProtoOf(cl).proto
	if idx < len(p.Upvalues) {
		ud := p.Upvalues[idx]
		if ud.Name != "" || ud.EmptyName {
			return ud.Name
		}
	}
	return "(no name)"
}

// GetFuncUpvalue reads the 1-based upvalue of a Lua closure or C/Go closure (matching lua_getupvalue).
func (s *State) GetFuncUpvalue(fn Value, index int) (string, Value, bool, error) {
	if s.IsClosed() {
		return "", NilValue(), false, ErrStateClosed
	}
	if !fn.IsFunction() || index < 1 {
		return "", NilValue(), false, nil
	}
	if fn.IsNative() {
		if index > s.nativeUpvalCount(fn) {
			return "", NilValue(), false, nil
		}
		val, _ := s.nativeUpvalGet(fn, index-1)
		return "", val, true, nil
	}
	cl := s.asClosure(fn)
	if index > s.closureUpvalCount(cl) {
		return "", NilValue(), false, nil
	}
	return s.closureUpvalName(cl, index-1), s.closureUpval(cl, index-1).get(s), true, nil
}

// SetFuncUpvalue writes the 1-based upvalue of a Lua closure or C/Go closure with GC write
// barriers and IC epoch invalidation (matching lua_setupvalue).
func (s *State) SetFuncUpvalue(fn Value, index int, val Value) (string, bool, error) {
	if s.IsClosed() {
		return "", false, ErrStateClosed
	}
	if !fn.IsFunction() || index < 1 {
		return "", false, nil
	}
	if fn.IsNative() {
		if index > s.nativeUpvalCount(fn) {
			return "", false, nil
		}
		s.nativeUpvalSet(fn, index-1, val)
		return "", true, nil
	}
	cl := s.asClosure(fn)
	if index > s.closureUpvalCount(cl) {
		return "", false, nil
	}
	s.closureUpval(cl, index-1).set(s, val)
	s.protoEpoch++
	return s.closureUpvalName(cl, index-1), true, nil
}

// UpvalueID returns the unique identity token for the 1-based upvalue of fn (matching lua_upvalueid).
func (s *State) UpvalueID(fn Value, index int) (uint64, bool, error) {
	if s.IsClosed() {
		return 0, false, ErrStateClosed
	}
	if !fn.IsFunction() || index < 1 {
		return 0, false, nil
	}
	if fn.IsNative() {
		if index > s.nativeUpvalCount(fn) {
			return 0, false, nil
		}
		tok, err := s.nativeUpvalID(fn, index-1)
		if err != nil {
			return 0, false, err
		}
		return tok, true, nil
	}
	cl := s.asClosure(fn)
	if index > s.closureUpvalCount(cl) {
		return 0, false, nil
	}
	return s.closureUpval(cl, index-1).tokenID(s), true, nil
}

// UpvalueJoin makes the idx1-th upvalue of Lua closure fn1 share the idx2-th upvalue of
// Lua closure fn2 with GC write barriers and IC epoch invalidation (matching lua_upvaluejoin).
func (s *State) UpvalueJoin(fn1 Value, idx1 int, fn2 Value, idx2 int) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	if !fn1.IsClosure() {
		return fmt.Errorf("Lua function expected for target closure")
	}
	if !fn2.IsClosure() {
		return fmt.Errorf("Lua function expected for source closure")
	}
	c1, c2 := s.asClosure(fn1), s.asClosure(fn2)
	if idx1 < 1 || idx1 > s.closureUpvalCount(c1) {
		return fmt.Errorf("invalid target upvalue index %d", idx1)
	}
	if idx2 < 1 || idx2 > s.closureUpvalCount(c2) {
		return fmt.Errorf("invalid source upvalue index %d", idx2)
	}
	s.joinClosureUpvals(c1, idx1-1, c2, idx2-1)
	return nil
}

func (s *State) syncThreadHookOldPC(th *Thread) {
	if th.hookYielded {
		return
	}
	idx := th.nframe - 1
	frames := th.framesSlice(s.arena)
	for th == s.cur() && idx >= 0 && frames[idx].kind == frameNative {
		idx--
	}
	if idx >= 0 {
		cf := &frames[idx]
		if cf.kind == frameLua && !cf.atCurrentPC && cf.pc > 0 {
			cf.dirty = true
			cf.oldPC = cf.pc - 1
		}
	}
}

func nativeDebugSetHook(s *State, args []Value) ([]Value, error) {
	th, rest, argOff := optThreadArg(s, args)
	if len(rest) == 0 || rest[0].IsNil() {
		// Match PUC-Rio ldblib.c:372-375 (lua_settop(L, arg+1)): keep exactly argOff+1
		// slots so registry.__index/__newindex sees nil at slot argOff+1 and can edit it.
		if err := s.setNativeFrameTop(argOff + 1); err != nil {
			return nil, err
		}
		if err := s.syncHookKey(th, argOff, NilValue()); err != nil {
			return nil, err
		}
		th.hook = NilValue()
		s.clearHostHook(th)
		th.hookMask = 0
		th.baseHookCount = 0
		th.hookCount = 0
		return nil, nil
	}
	maskStr, err := s.checkStringArg(args, argOff+1)
	if err != nil {
		return nil, err
	}
	hookFn, err := s.checkTypeArg(args, argOff, TypeFunction)
	if err != nil {
		return nil, err
	}
	var mask HookMask
	const allMask = HookMaskCall | HookMaskRet | HookMaskLine
	for i := 0; i < len(maskStr) && maskStr[i] != 0; i++ {
		switch maskStr[i] {
		case 'c':
			mask |= HookMaskCall
		case 'r':
			mask |= HookMaskRet
		case 'l':
			mask |= HookMaskLine
		}
		if mask == allMask {
			break
		}
	}
	c, err := s.optIntArg(args, argOff+2, 0)
	if err != nil {
		return nil, err
	}
	count := int(int32(c))
	if count > 0 {
		mask |= HookMaskCount
	}
	// Match PUC-Rio ldblib.c:382-393: always update registry._HOOKKEY[th] before
	// calling lua_sethook, even when mask == 0 (which disables the active hook while
	// preserving the table entry and baseHookCount).
	if err := s.syncHookKey(th, argOff, hookFn); err != nil {
		return nil, err
	}
	s.clearHostHook(th)
	if mask == 0 {
		th.hook = NilValue()
		th.hookMask = 0
		th.baseHookCount = count
		th.hookCount = count
		return nil, nil
	}
	// Mark Lua hookf active; registry._HOOKKEY[th] is the sole source of truth for the callback.
	th.hook = BoolValue(true)
	th.hookMask = mask
	th.baseHookCount = count
	th.hookCount = count
	s.syncThreadHookOldPC(th)
	return nil, nil
}

func nativeDebugGetHook(s *State, args []Value) ([]Value, error) {
	th, _, _ := optThreadArg(s, args)
	if !th.hasHook() {
		return []Value{NilValue()}, nil
	}
	var sb strings.Builder
	if th.hookMask&HookMaskCall != 0 {
		sb.WriteByte('c')
	}
	if th.hookMask&HookMaskRet != 0 {
		sb.WriteByte('r')
	}
	if th.hookMask&HookMaskLine != 0 {
		sb.WriteByte('l')
	}
	var hookVal Value
	if th.hostHookRef != arena.NullGoHandle {
		str75, err := s.InternKey("external hook")
		if err != nil {
			return nil, err
		}
		hookVal = StringValue(str75)
		if s.gcNeedsCheck() {
			hookVal, err = s.gcStepOnNativeSlot(hookVal, NilValue(), false)
			if err != nil {
				return nil, err
			}
		} else {
			s.clearGCCheckArmed()
		}
	} else {
		var err error
		hookVal, err = s.lookupLuaHook(th)
		if err != nil {
			return nil, err
		}
	}
	pinned := s.allocCanFail() && hookVal.IsGCObject()
	var mark int
	if pinned {
		mark = s.PinTempMark()
		if err := s.PinTemp(hookVal); err != nil {
			s.UnpinTemp(mark)
			return nil, err
		}
	}
	str76, err := s.InternKey(sb.String())
	if pinned {
		s.UnpinTemp(mark)
	}
	if err != nil {
		return nil, err
	}
	maskVal := StringValue(str76)
	// Match ldblib.c:417-418: lua_pushstring(mask) runs luaC_checkGC BEFORE lua_gethookcount.
	if s.gcNeedsCheck() {
		hTh, hSlot, serr := s.pushCurNativeSlot(hookVal)
		if serr != nil {
			return nil, serr
		}
		mTh, mSlot, serr := s.pushCurNativeSlot(maskVal)
		if serr != nil {
			if hTh != nil {
				popNativeSlot(s, hTh, hSlot, hookVal)
			}
			return nil, serr
		}
		gerr := s.runNativeSlotGC(NilValue(), false)
		if mTh != nil {
			maskVal = popNativeSlot(s, mTh, mSlot, maskVal)
		}
		if hTh != nil {
			hookVal = popNativeSlot(s, hTh, hSlot, hookVal)
		}
		if gerr != nil {
			return nil, gerr
		}
	} else {
		s.clearGCCheckArmed()
	}
	return []Value{hookVal, maskVal, IntValue(int64(th.baseHookCount))}, nil
}

func (s *State) writeDebugErr(err error) bool {
	msg := s.FormatError(err)
	if s.IsClosed() || s.closeDeferred {
		return false
	}
	_, _ = fmt.Fprintf(s.errOut, "%s\n", msg)
	return true
}

// nativeDebugDebug implements Lua 5.5 debug.debug() interactive prompt (main.lua:284).
func nativeDebugDebug(s *State, _ []Value) ([]Value, error) {
	for {
		if s.IsClosed() || s.closeDeferred {
			return nil, ErrStateClosed
		}
		_, _ = fmt.Fprint(s.errOut, "lua_debug> ")
		if s.IsClosed() || s.closeDeferred {
			return nil, ErrStateClosed
		}
		raw, rerr := s.ReadStdinLine()
		if errors.Is(rerr, ErrStateClosed) || s.isClosedOrClosing() {
			return nil, ErrStateClosed
		}
		if isMemError(rerr) {
			return nil, rerr
		}
		if raw == "" && rerr != nil {
			return nil, nil
		}
		line := strings.TrimSuffix(raw, "\n")
		line = strings.TrimSuffix(line, "\r")
		if line == "cont" {
			return nil, nil
		}
		fn, err := s.LoadChunk([]byte(line), "=(debug command)", LoadOptions{HasMode: true, Mode: "t"})
		if s.IsClosed() || s.closeDeferred {
			return nil, ErrStateClosed
		}
		if err != nil {
			if !s.writeDebugErr(err) {
				return nil, ErrStateClosed
			}
			continue
		}
		_, err = s.Call(fn)
		if s.IsClosed() || s.closeDeferred {
			return nil, ErrStateClosed
		}
		if err != nil && !s.writeDebugErr(err) {
			return nil, ErrStateClosed
		}
	}
}
