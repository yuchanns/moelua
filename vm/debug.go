package vm

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"strings"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/internal/arena"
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
	probe := source
	if len(probe) > maxLen+1 {
		probe = probe[:maxLen+1]
	}
	nl := strings.IndexByte(probe, '\n')
	truncated := nl >= 0 || len(source) > maxLen
	line := probe
	if nl >= 0 {
		line = probe[:nl]
	}
	if len(line) > maxLen {
		line = line[:maxLen]
		truncated = true
	}
	if truncated {
		return fmt.Sprintf(`[string "%s..."]`, line)
	}
	return fmt.Sprintf(`[string "%s"]`, line)
}

func (s *State) initDebugLib() *Table {
	dbg, err := s.NewTable(0, 16)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(TableValue(dbg)); err != nil {
		s.memExceeded = true
		return nil
	}

	s.registerFunc(dbg, "getinfo", intrNone, nativeDebugGetInfo)
	s.registerFunc(dbg, "traceback", intrNone, nativeDebugTraceback)
	s.registerFunc(dbg, "getlocal", intrNone, nativeDebugGetLocal)
	s.registerFunc(dbg, "setlocal", intrNone, nativeDebugSetLocal)
	s.registerFunc(dbg, "getupvalue", intrNone, nativeDebugGetUpvalue)
	s.registerFunc(dbg, "setupvalue", intrNone, nativeDebugSetUpvalue)
	s.registerFunc(dbg, "upvalueid", intrNone, nativeDebugUpvalueID)
	s.registerFunc(dbg, "upvaluejoin", intrNone, nativeDebugUpvalueJoin)
	s.registerFunc(dbg, "getmetatable", intrNone, nativeDebugGetMetatable)
	s.registerFunc(dbg, "setmetatable", intrNone, nativeDebugSetMetatable)
	s.registerFunc(dbg, "getregistry", intrNone, nativeDebugGetRegistry)
	s.registerFunc(dbg, "getuservalue", intrNone, nativeDebugGetUserValue)
	s.registerFunc(dbg, "setuservalue", intrNone, nativeDebugSetUserValue)
	s.registerFunc(dbg, "sethook", intrNone, nativeDebugSetHook)
	s.registerFunc(dbg, "gethook", intrNone, nativeDebugGetHook)
	s.registerFunc(dbg, "debug", intrNone, nativeDebugDebug)
	if s.memExceeded {
		return nil
	}
	return dbg
}

// getOrCreateHookTable returns registry._HOOKKEY, lazily creating a weak-key table with itself
// as its own metatable (matching PUC-Rio ldblib.c:checkstack/makemask/db_sethook).
func (s *State) getOrCreateHookTable() (*Table, error) {
	reg := s.registry()
	key, err := s.Intern("_HOOKKEY")
	if err != nil {
		return nil, err
	}
	if v := reg.RawGetStr(s, key); v.IsTable() {
		return s.asTable(v), nil
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(StringValue(key)); err != nil {
		return nil, err
	}
	ht := s.NewDictTable(4)
	if ht == nil {
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
		return nil, s.memError()
	}
	if err := s.PinTemp(TableValue(ht)); err != nil {
		return nil, err
	}
	str1, err := s.Intern("k")
	if err != nil {
		return nil, err
	}
	ht.RawSetStr(s, s.intern.tms[TMMode], StringValue(str1))
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	s.SetMetatable(ht, ht)
	reg.RawSetStr(s, key, TableValue(ht))
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return ht, nil
}

func (s *State) syncHookKey(th *Thread, hookVal Value) error {
	if th == nil {
		return nil
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(ThreadValue(th), hookVal); err != nil {
		return err
	}
	ht, err := s.getOrCreateHookTable()
	if err != nil {
		return err
	}
	return ht.RawSet(s, ThreadValue(th), hookVal)
}

func (s *State) lookupLuaHookWithTable(th *Thread) (Value, Value) {
	if th == nil {
		return NilValue(), NilValue()
	}
	key, ok := s.LookupString("_HOOKKEY")
	if !ok {
		return NilValue(), NilValue()
	}
	if v := s.registry().RawGetStr(s, key); v.IsTable() {
		return v, s.asTable(v).RawGet(s, ThreadValue(th))
	}
	return NilValue(), NilValue()
}

func (s *State) lookupLuaHook(th *Thread) Value {
	_, fn := s.lookupLuaHookWithTable(th)
	return fn
}

func optThreadArg(s *State, args []Value) (*Thread, []Value) {
	if len(args) > 0 && args[0].IsThread() {
		return s.asThread(args[0]), args[1:]
	}
	return s.cur(), args
}

// findField searches tbl (recursively up to depth level) for a string-keyed entry
// raw-equal to obj (matching PUC-Rio lauxlib.c:47-68).
func (s *State) findField(tbl *Table, obj Value, level int) (string, bool) {
	if level == 0 || tbl == nil {
		return "", false
	}
	key := NilValue()
	for {
		k, v, err := tbl.Next(s, key)
		if err != nil || k.IsNil() {
			break
		}
		key = k
		if k.IsString() {
			kStr := s.asString(k).Str()
			if s.RawEqual(obj, v) {
				return kStr, true
			}
			if level > 1 && v.IsTable() {
				if sub, ok := s.findField(s.asTable(v), obj, level-1); ok {
					return kStr + "." + sub, true
				}
			}
		}
	}
	return "", false
}

// findGlobalFuncName searches registry._LOADED (depth 2, stripping "_G.") for fn
// (matching PUC-Rio lauxlib.c:74-93 pushglobalfuncname).
func (s *State) findGlobalFuncName(fn Value) (string, bool) {
	if fn.IsNil() {
		return "", false
	}
	reg := s.registry()
	if reg == nil {
		return "", false
	}
	loadedKey, ok := s.LookupString("_LOADED")
	if !ok {
		return "", false
	}
	loadedVal := reg.RawGetStr(s, loadedKey)
	if !loadedVal.IsTable() {
		return "", false
	}
	name, found := s.findField(s.asTable(loadedVal), fn, 2)
	if !found {
		return "", false
	}
	// Match lauxlib.c:81-84 (pushglobalfuncname): stripping "_G." uses lua_pushstring
	// (C-string NUL truncation), while module-qualified names keep the full Lua string.
	if strings.HasPrefix(name, "_G.") {
		return cStringPrefix(name[3:]), true
	}
	return name, true
}

func formatFuncNameWhat(name, namewhat string) string {
	name = cStringPrefix(name)
	switch namewhat {
	case "metamethod":
		return fmt.Sprintf(" in metamethod '%s'", name)
	case "hook":
		return " in hook '?'"
	case "for iterator":
		return " in for iterator 'for iterator'"
	default:
		return fmt.Sprintf(" in %s '%s'", namewhat, name)
	}
}

// Traceback returns a Lua 5.5 formatted stack traceback for th (or the active thread
// when th is nil), matching PUC-Rio luaL_traceback(L, L1, msg, level). When hasMsg is
// true, msg and a newline are prepended even when msg is empty.
func (s *State) Traceback(th *Thread, msg string, hasMsg bool, level int) string {
	if th == nil {
		th = s.cur()
	}
	if th == nil {
		return ""
	}
	var sb strings.Builder
	if hasMsg {
		sb.WriteString(msg)
		sb.WriteByte('\n')
	}
	sb.WriteString("stack traceback:")
	if level < 0 {
		return sb.String()
	}
	frames := th.framesSlice(s.arena)
	var entries []string
	for i := th.nframe - 1; i >= 0; i-- {
		cf := &frames[i]
		if cf.topProtected {
			continue
		}
		if cf.kind != frameLua {
			if name, namewhat := s.funcNameFromCall(th, i); namewhat != "" {
				entries = append(entries, "\n\t[C]:"+formatFuncNameWhat(name, namewhat))
				continue
			}
			if gname, ok := s.findGlobalFuncName(cf.nativeFn); ok {
				entries = append(entries, fmt.Sprintf("\n\t[C]: in function '%s'", cStringPrefix(gname)))
			} else {
				entries = append(entries, "\n\t[C]: in ?")
			}
			continue
		}
		cl := s.frameClosure(cf)
		if cl == nil {
			continue
		}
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
		var eb strings.Builder
		eb.WriteString("\n\t")
		eb.WriteString(ss)
		eb.WriteByte(':')
		if line > 0 {
			eb.WriteString(fmt.Sprintf("%d:", line))
		}
		// Match lauxlib.c:96-109 pushfuncname precedence:
		// namewhat -> main chunk -> global func name -> <short_src:linedefined>.
		if name, namewhat := s.funcNameFromCall(th, i); namewhat != "" {
			eb.WriteString(formatFuncNameWhat(name, namewhat))
		} else if p.LineDefined == 0 {
			eb.WriteString(" in main chunk")
		} else if gname, ok := s.findGlobalFuncName(ClosureValue(cl)); ok {
			eb.WriteString(fmt.Sprintf(" in function '%s'", cStringPrefix(gname)))
		} else {
			eb.WriteString(fmt.Sprintf(" in function <%s:%d>", ss, p.LineDefined))
		}
		if cf.isTailCall {
			eb.WriteString("\n\t(...tail calls...)")
		}
		entries = append(entries, eb.String())
	}
	if level >= len(entries) {
		return sb.String()
	}
	shown := entries[level:]
	const (
		levels1 = 10
		levels2 = 11
	)
	if len(shown) > levels1+levels2+1 {
		for i := 0; i < levels1; i++ {
			sb.WriteString(shown[i])
		}
		skipped := len(shown) - levels1 - levels2
		sb.WriteString(fmt.Sprintf("\n\t...\t(skipping %d levels)", skipped))
		for i := len(shown) - levels2; i < len(shown); i++ {
			sb.WriteString(shown[i])
		}
	} else {
		for _, e := range shown {
			sb.WriteString(e)
		}
	}
	return sb.String()
}

func nativeDebugTraceback(s *State, args []Value) ([]Value, error) {
	th, rest := optThreadArg(s, args)
	var msg string
	hasMsg := false
	if len(rest) >= 1 && !rest[0].IsNil() {
		if !rest[0].IsString() && !rest[0].IsNumber() {
			return []Value{rest[0]}, nil
		}
		msg = s.FormatValue(rest[0])
		hasMsg = true
	}
	level := 1
	if th != s.cur() {
		level = 0
	}
	if len(rest) >= 2 && !rest[1].IsNil() {
		lv, ok := s.CoerceInt(rest[1])
		if !ok {
			return nil, fmt.Errorf("bad argument to 'traceback' (number expected)")
		}
		level = int(lv)
	}
	if hasMsg && s.memLimit > 0 {
		if err := s.checkMem(int64(len(msg)) + 256); err != nil {
			return nil, err
		}
	}
	tb := s.Traceback(th, msg, hasMsg, level)
	ls, err := s.Intern(tb)
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

func (s *State) nativeUpvalueCountVal(fn Value) int {
	return s.nativeUpvalCount(fn)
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
)

const defaultGetInfoFlags = infoFlagF | infoFlagL | infoFlagN | infoFlagS | infoFlagR | infoFlagT | infoFlagU

func parseGetInfoWhat(what string) (uint8, error) {
	if len(what) > 0 && what[0] == '>' {
		return 0, fmt.Errorf("bad argument #2 to 'getinfo' (invalid option '>')")
	}
	var flags uint8
	for i := 0; i < len(what); i++ {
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
			return 0, fmt.Errorf("bad argument #2 to 'getinfo' (invalid option)")
		}
	}
	return flags, nil
}

func fillCFrameInfo(s *State, flags uint8, cfunc Value, cname, namewhat string, extraArgs, ftransfer, ntransfer int64) (*Table, error) {
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(cfunc); err != nil {
		return nil, err
	}
	info, err := s.NewTable(0, 10)
	if err != nil {
		return nil, err
	}
	if err := s.PinTemp(TableValue(info)); err != nil {
		return nil, err
	}
	nups := int64(s.nativeUpvalueCountVal(cfunc))
	if flags&infoFlagS != 0 {
		if err := s.rawSetStrStr(info, "what", "C"); err != nil {
			return nil, err
		}
		if err := s.rawSetStrStr(info, "source", "=[C]"); err != nil {
			return nil, err
		}
		if err := s.rawSetStrStr(info, "short_src", "[C]"); err != nil {
			return nil, err
		}
		if err := s.rawSetStrVal(info, "linedefined", IntValue(-1)); err != nil {
			return nil, err
		}
		if err := s.rawSetStrVal(info, "lastlinedefined", IntValue(-1)); err != nil {
			return nil, err
		}
	}
	if flags&infoFlagL != 0 {
		if err := s.rawSetStrVal(info, "currentline", IntValue(-1)); err != nil {
			return nil, err
		}
	}
	if flags&infoFlagN != 0 {
		if cname != "" || namewhat != "" {
			if err := s.rawSetStrStr(info, "name", cname); err != nil {
				return nil, err
			}
		}
		if err := s.rawSetStrStr(info, "namewhat", namewhat); err != nil {
			return nil, err
		}
	}
	if flags&infoFlagU != 0 {
		if err := s.rawSetStrVal(info, "nups", IntValue(nups)); err != nil {
			return nil, err
		}
		if err := s.rawSetStrVal(info, "nparams", IntValue(0)); err != nil {
			return nil, err
		}
		if err := s.rawSetStrVal(info, "isvararg", TrueValue()); err != nil {
			return nil, err
		}
	}
	if flags&infoFlagT != 0 {
		if err := s.rawSetStrVal(info, "istailcall", FalseValue()); err != nil {
			return nil, err
		}
		if err := s.rawSetStrVal(info, "extraargs", IntValue(extraArgs)); err != nil {
			return nil, err
		}
	}
	if flags&infoFlagR != 0 {
		if err := s.rawSetStrVal(info, "ftransfer", IntValue(ftransfer)); err != nil {
			return nil, err
		}
		if err := s.rawSetStrVal(info, "ntransfer", IntValue(ntransfer)); err != nil {
			return nil, err
		}
	}
	if flags&infoFlagF != 0 {
		if err := s.rawSetStrVal(info, "func", cfunc); err != nil {
			return nil, err
		}
	}
	return info, nil
}

func nativeDebugGetInfo(s *State, args []Value) ([]Value, error) {
	th, rest := optThreadArg(s, args)
	if len(rest) == 0 {
		return nil, s.badArgErr(1, "getinfo", "function or level expected")
	}
	flags := defaultGetInfoFlags
	if len(rest) >= 2 && !rest[1].IsNil() {
		if !rest[1].IsString() && !rest[1].IsNumber() {
			argNum := 2
			if len(args) > len(rest) {
				argNum = 3
			}
			return nil, s.typeArgErr(argNum, "getinfo", "string", rest[1], true)
		}
		var err error
		flags, err = parseGetInfoWhat(s.FormatValue(rest[1]))
		if err != nil {
			return nil, err
		}
	}

	var fn Value
	var cf *callFrame
	cfIdx := -1
	if rest[0].IsFunction() {
		fn = rest[0]
	} else {
		lv, ok := s.CoerceInt(rest[0])
		if ok {
			cfIdx = s.visibleFrameAt(th, int(lv))
			if cfIdx < 0 {
				return []Value{NilValue()}, nil
			}
			frames := th.framesSlice(s.arena)
			cf = &frames[cfIdx]
			if cf.kind == frameLua {
				if cl := s.frameClosure(cf); cl != nil {
					fn = ClosureValue(cl)
				}
			}
			if cf.kind != frameLua {
				if flags&infoFlagF != 0 && cf.nativeFn == hostMsgHandlerVal {
					if err := s.bindDebugHostMsgHandler(th, cfIdx); err != nil {
						return nil, err
					}
					frames = th.framesSlice(s.arena)
					cf = &frames[cfIdx]
				}
				cname, namewhat := s.funcNameFromCall(th, cfIdx)
				ft, nt := int64(0), int64(0)
				if cf.isHooked {
					ft = int64(th.ftransfer)
					nt = int64(th.ntransfer)
				}
				info, err := fillCFrameInfo(s, flags, cf.nativeFn, cname, namewhat, int64(cf.extraArgs), ft, nt)
				if err != nil {
					return nil, err
				}
				return []Value{TableValue(info)}, nil
			}
		} else {
			return nil, fmt.Errorf("bad argument #1 to 'getinfo' (function or level expected)")
		}
	}

	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(fn); err != nil {
		return nil, err
	}
	info, err := s.NewTable(0, 12)
	if err != nil {
		return nil, err
	}
	if err := s.PinTemp(TableValue(info)); err != nil {
		return nil, err
	}
	if fn.IsClosure() {
		p := s.boundProtoOf(s.asClosure(fn)).proto
		if flags&infoFlagS != 0 {
			src := p.Source
			if p.NoSource {
				src = "=?"
			}
			if err := s.rawSetStrStr(info, "source", src); err != nil {
				return nil, err
			}
			if err := s.rawSetStrStr(info, "short_src", shortSrc(src)); err != nil {
				return nil, err
			}
			if err := s.rawSetStrVal(info, "linedefined", IntValue(int64(p.LineDefined))); err != nil {
				return nil, err
			}
			if err := s.rawSetStrVal(info, "lastlinedefined", IntValue(int64(p.LastLineDefined))); err != nil {
				return nil, err
			}
			w := "Lua"
			if p.LineDefined == 0 {
				w = "main"
			}
			if err := s.rawSetStrStr(info, "what", w); err != nil {
				return nil, err
			}
		}
		if flags&infoFlagL != 0 {
			line := -1
			if cf != nil {
				pc := cf.pc
				if !cf.atCurrentPC && pc > 0 {
					pc--
				}
				line = getFuncLine(p, pc)
			}
			if err := s.rawSetStrVal(info, "currentline", IntValue(int64(line))); err != nil {
				return nil, err
			}
		}
		if flags&infoFlagU != 0 {
			if err := s.rawSetStrVal(info, "nups", IntValue(int64(len(p.Upvalues)))); err != nil {
				return nil, err
			}
			if err := s.rawSetStrVal(info, "nparams", IntValue(int64(p.NumParams))); err != nil {
				return nil, err
			}
			if err := s.rawSetStrVal(info, "isvararg", BoolValue(p.IsVararg())); err != nil {
				return nil, err
			}
		}
		if flags&infoFlagT != 0 {
			tc := false
			ea := int64(0)
			if cf != nil {
				tc = cf.isTailCall
				ea = int64(cf.extraArgs)
			}
			if err := s.rawSetStrVal(info, "istailcall", BoolValue(tc)); err != nil {
				return nil, err
			}
			if err := s.rawSetStrVal(info, "extraargs", IntValue(ea)); err != nil {
				return nil, err
			}
		}
		if flags&infoFlagN != 0 {
			name, namewhat := "", ""
			if cf != nil && cfIdx >= 0 {
				name, namewhat = s.funcNameFromCall(th, cfIdx)
			}
			if name != "" || namewhat != "" {
				if err := s.rawSetStrStr(info, "name", name); err != nil {
					return nil, err
				}
			}
			if err := s.rawSetStrStr(info, "namewhat", namewhat); err != nil {
				return nil, err
			}
		}
		if flags&infoFlagR != 0 {
			ft, nt := int64(0), int64(0)
			if cf != nil && cf.isHooked {
				ft = int64(th.ftransfer)
				nt = int64(th.ntransfer)
			}
			if err := s.rawSetStrVal(info, "ftransfer", IntValue(ft)); err != nil {
				return nil, err
			}
			if err := s.rawSetStrVal(info, "ntransfer", IntValue(nt)); err != nil {
				return nil, err
			}
		}
		if flags&infoFlagF != 0 {
			if err := s.rawSetStrVal(info, "func", fn); err != nil {
				return nil, err
			}
		}
		if flags&infoFlagActL != 0 {
			al, err := s.NewTable(0, 16)
			if err != nil {
				return nil, err
			}
			if err := s.rawSetStrVal(info, "activelines", TableValue(al)); err != nil {
				return nil, err
			}
			startPC := 0
			if len(p.Code) > 0 && p.Code[0].Op() == bytecode.OP_VARARGPREP {
				startPC = 1
			}
			for pc := startPC; pc < len(p.LineInfo); pc++ {
				ln := getFuncLine(p, pc)
				if ln > 0 {
					al.RawSetInt(s, int64(ln), TrueValue())
					if err := s.ConsumeMemErr(); err != nil {
						return nil, err
					}
				}
			}
		}
	} else {
		if flags&infoFlagS != 0 {
			if err := s.rawSetStrStr(info, "source", "=[C]"); err != nil {
				return nil, err
			}
			if err := s.rawSetStrStr(info, "short_src", "[C]"); err != nil {
				return nil, err
			}
			if err := s.rawSetStrVal(info, "linedefined", IntValue(-1)); err != nil {
				return nil, err
			}
			if err := s.rawSetStrVal(info, "lastlinedefined", IntValue(-1)); err != nil {
				return nil, err
			}
			if err := s.rawSetStrStr(info, "what", "C"); err != nil {
				return nil, err
			}
		}
		if flags&infoFlagL != 0 {
			if err := s.rawSetStrVal(info, "currentline", IntValue(-1)); err != nil {
				return nil, err
			}
		}
		if flags&infoFlagU != 0 {
			nups := int64(s.nativeUpvalueCountVal(fn))
			if err := s.rawSetStrVal(info, "nups", IntValue(nups)); err != nil {
				return nil, err
			}
			if err := s.rawSetStrVal(info, "nparams", IntValue(0)); err != nil {
				return nil, err
			}
			if err := s.rawSetStrVal(info, "isvararg", TrueValue()); err != nil {
				return nil, err
			}
		}
		if flags&infoFlagN != 0 {
			if err := s.rawSetStrStr(info, "namewhat", ""); err != nil {
				return nil, err
			}
		}
		if flags&infoFlagT != 0 {
			if err := s.rawSetStrVal(info, "istailcall", FalseValue()); err != nil {
				return nil, err
			}
			if err := s.rawSetStrVal(info, "extraargs", IntValue(0)); err != nil {
				return nil, err
			}
		}
		if flags&infoFlagR != 0 {
			if err := s.rawSetStrVal(info, "ftransfer", IntValue(0)); err != nil {
				return nil, err
			}
			if err := s.rawSetStrVal(info, "ntransfer", IntValue(0)); err != nil {
				return nil, err
			}
		}
		if flags&infoFlagF != 0 {
			if err := s.rawSetStrVal(info, "func", fn); err != nil {
				return nil, err
			}
		}
	}
	return []Value{TableValue(info)}, nil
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

// frameLocalLimit returns the active stack slot count for frames[cfIdx]
// (matching PUC-Rio ldebug.c:208: (ci == L->ci) ? L->top - base : ci->next->func - base).
func frameLocalLimit(s *State, th *Thread, cfIdx int) int {
	frames := th.framesSlice(s.arena)
	cf := &frames[cfIdx]
	var limit int
	if cfIdx+1 < th.nframe {
		limit = max(0, (frames[cfIdx+1].base-1)-cf.base)
	} else {
		limit = max(0, th.top-cf.base)
	}
	if cf.kind == frameLua && cf.isHooked && th.ntransfer > 0 {
		if tLim := th.ftransfer + th.ntransfer - 1; tLim > limit {
			limit = tLim
		}
	}
	return limit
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

func nativeDebugGetLocal(s *State, args []Value) ([]Value, error) {
	th, rest := optThreadArg(s, args)
	if len(rest) < 2 {
		return nil, fmt.Errorf("bad arguments to 'getlocal'")
	}
	idx, ok := s.CoerceInt(rest[1])
	if !ok {
		return nil, fmt.Errorf("bad argument to 'getlocal' (number expected)")
	}
	if rest[0].IsClosure() {
		p := s.boundProtoOf(s.asClosure(rest[0])).proto
		if idx < 1 || int(idx) > int(p.NumParams) {
			return []Value{NilValue()}, nil
		}
		if name, ok := findLocalName(p, int(idx), 0); ok {
			str61, err := s.Intern(name)
			if err != nil {
				return nil, err
			}
			return []Value{StringValue(str61)}, nil
		}
		return []Value{NilValue()}, nil
	}
	if rest[0].IsNative() {
		return []Value{NilValue()}, nil
	}
	lv, ok := s.CoerceInt(rest[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'getlocal' (function or level expected)")
	}
	cfIdx := s.visibleFrameAt(th, int(lv))
	if cfIdx < 0 {
		return nil, fmt.Errorf("bad argument #1 to 'getlocal' (level out of range)")
	}
	cf := &th.framesSlice(s.arena)[cfIdx]
	stack := th.stackSlice(s.arena)
	if cf.kind != frameLua {
		limit := frameLocalLimit(s, th, cfIdx)
		if idx < 1 || idx > int64(limit) || cf.base+int(idx)-1 >= len(stack) {
			return []Value{NilValue()}, nil
		}
		str63, err := s.Intern("(C temporary)")
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(str63), stack[cf.base+int(idx)-1]}, nil
	}
	p := s.boundProtoOf(s.frameClosure(cf)).proto
	if idx < 0 {
		if p.Flag&bytecode.PFVarargHidden == 0 || idx == math.MinInt64 {
			return []Value{NilValue()}, nil
		}
		vi := -idx
		if vi >= 1 && vi <= int64(cf.nextraargs) && cf.base-1 >= cf.nextraargs {
			str64, err := s.Intern("(vararg)")
			if err != nil {
				return nil, err
			}
			return []Value{StringValue(str64), stack[cf.base-1-cf.nextraargs+int(vi)-1]}, nil
		}
		return []Value{NilValue()}, nil
	}
	if idx == 0 {
		return []Value{NilValue()}, nil
	}
	pc := cf.pc
	if !cf.atCurrentPC && pc > 0 {
		pc--
	}
	limit := frameLocalLimit(s, th, cfIdx)
	if idx > int64(limit) || cf.base+int(idx)-1 >= len(stack) {
		return []Value{NilValue()}, nil
	}
	if name, ok := findLocalName(p, int(idx), pc); ok {
		str65, err := s.Intern(name)
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(str65), th.localSlotValue(s, cf.base+int(idx)-1)}, nil
	}
	str66, err := s.Intern("(temporary)")
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(str66), th.localSlotValue(s, cf.base+int(idx)-1)}, nil
}

func nativeDebugSetLocal(s *State, args []Value) ([]Value, error) {
	th, rest := optThreadArg(s, args)
	if len(rest) < 3 {
		return nil, fmt.Errorf("bad arguments to 'setlocal'")
	}
	lv, ok1 := s.CoerceInt(rest[0])
	idx, ok2 := s.CoerceInt(rest[1])
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("bad arguments to 'setlocal'")
	}
	cfIdx := s.visibleFrameAt(th, int(lv))
	if cfIdx < 0 {
		return nil, fmt.Errorf("bad argument #1 to 'setlocal' (level out of range)")
	}
	cf := &th.framesSlice(s.arena)[cfIdx]
	stack := th.stackSlice(s.arena)
	if cf.kind != frameLua {
		limit := frameLocalLimit(s, th, cfIdx)
		if idx < 1 || idx > int64(limit) || cf.base+int(idx)-1 >= len(stack) {
			return []Value{NilValue()}, nil
		}
		stack[cf.base+int(idx)-1] = rest[2]
		str67, err := s.Intern("(C temporary)")
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(str67)}, nil
	}
	p := s.boundProtoOf(s.frameClosure(cf)).proto
	if idx < 0 {
		if p.Flag&bytecode.PFVarargHidden == 0 || idx == math.MinInt64 {
			return []Value{NilValue()}, nil
		}
		vi := -idx
		if vi >= 1 && vi <= int64(cf.nextraargs) && cf.base-1 >= cf.nextraargs {
			stack[cf.base-1-cf.nextraargs+int(vi)-1] = rest[2]
			str68, err := s.Intern("(vararg)")
			if err != nil {
				return nil, err
			}
			return []Value{StringValue(str68)}, nil
		}
		return []Value{NilValue()}, nil
	}
	limit := frameLocalLimit(s, th, cfIdx)
	if idx < 1 || idx > int64(limit) || cf.base+int(idx)-1 >= len(stack) {
		return []Value{NilValue()}, nil
	}
	th.setLocalSlotValue(s, cf.base+int(idx)-1, rest[2])
	pc := cf.pc
	if !cf.atCurrentPC && pc > 0 {
		pc--
	}
	if name, ok := findLocalName(p, int(idx), pc); ok {
		str69, err := s.Intern(name)
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(str69)}, nil
	}
	str70, err := s.Intern("(temporary)")
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(str70)}, nil
}

func nativeDebugGetUpvalue(s *State, args []Value) ([]Value, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("bad argument #2 to 'getupvalue' (number expected, got no value)")
	}
	idx, ok := s.CoerceInt(args[1])
	if !ok {
		return nil, fmt.Errorf("bad argument #2 to 'getupvalue' (number expected, got %s)", s.objTypeName(args[1]))
	}
	if !args[0].IsFunction() {
		return nil, fmt.Errorf("bad argument #1 to 'getupvalue' (function expected, got %s)", s.objTypeName(args[0]))
	}
	if args[0].IsNative() {
		n := s.nativeUpvalueCountVal(args[0])
		if idx >= 1 && int(idx) <= n {
			val, _ := s.nativeUpvalGet(args[0], int(idx)-1)
			str71, err := s.Intern("")
			if err != nil {
				return nil, err
			}
			return []Value{StringValue(str71), val}, nil
		}
		return nil, nil
	}
	cl := s.asClosure(args[0])
	if idx < 1 || int(idx) > s.closureUpvalCount(cl) {
		return nil, nil
	}
	p := s.boundProtoOf(cl).proto
	name := "(no name)"
	if int(idx)-1 < len(p.Upvalues) {
		ud := p.Upvalues[idx-1]
		if ud.Name != "" || ud.EmptyName {
			name = ud.Name
		}
	}
	uv := s.closureUpval(cl, int(idx)-1)
	str72, err := s.Intern(name)
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(str72), uv.Get(s)}, nil
}

func nativeDebugSetUpvalue(s *State, args []Value) ([]Value, error) {
	if len(args) < 3 {
		return nil, fmt.Errorf("bad argument #3 to 'setupvalue' (value expected)")
	}
	idx, ok := s.CoerceInt(args[1])
	if !ok {
		return nil, fmt.Errorf("bad argument #2 to 'setupvalue' (number expected, got %s)", s.objTypeName(args[1]))
	}
	if !args[0].IsFunction() {
		return nil, fmt.Errorf("bad argument #1 to 'setupvalue' (function expected, got %s)", s.objTypeName(args[0]))
	}
	if args[0].IsNative() {
		n := s.nativeUpvalueCountVal(args[0])
		if idx >= 1 && int(idx) <= n {
			s.nativeUpvalSet(args[0], int(idx)-1, args[2])
			str73, err := s.Intern("")
			if err != nil {
				return nil, err
			}
			return []Value{StringValue(str73)}, nil
		}
		return nil, nil
	}
	cl := s.asClosure(args[0])
	if idx < 1 || int(idx) > s.closureUpvalCount(cl) {
		return nil, nil
	}
	uv := s.closureUpval(cl, int(idx)-1)
	uv.Set(s, args[2])
	s.protoEpoch++
	p := s.boundProtoOf(cl).proto
	name := "(no name)"
	if int(idx)-1 < len(p.Upvalues) {
		ud := p.Upvalues[idx-1]
		if ud.Name != "" || ud.EmptyName {
			name = ud.Name
		}
	}
	str74, err := s.Intern(name)
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(str74)}, nil
}

func nativeDebugUpvalueID(s *State, args []Value) ([]Value, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("bad arguments to 'upvalueid'")
	}
	idx, ok := s.CoerceInt(args[1])
	if !ok {
		return nil, fmt.Errorf("bad argument #2 to 'upvalueid'")
	}
	if args[0].IsNative() {
		n := s.nativeUpvalueCountVal(args[0])
		if idx < 1 || int(idx) > n {
			return []Value{NilValue()}, nil
		}
		tok, err := s.nativeUpvalID(args[0], int(idx)-1)
		if err != nil {
			return nil, err
		}
		return []Value{LightUDTokenValue(tok)}, nil
	}
	if !args[0].IsClosure() {
		return nil, fmt.Errorf("bad argument #1 to 'upvalueid' (function expected, got %s)", s.objTypeName(args[0]))
	}
	cl := s.asClosure(args[0])
	if idx < 1 || int(idx) > s.closureUpvalCount(cl) {
		return []Value{NilValue()}, nil
	}
	return []Value{LightUDTokenValue(s.closureUpval(cl, int(idx)-1).tokenID(s))}, nil
}

func nativeDebugUpvalueJoin(s *State, args []Value) ([]Value, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("bad argument #2 to 'upvaluejoin' (number expected, got no value)")
	}
	n1, ok1 := s.CoerceInt(args[1])
	if !ok1 {
		return nil, fmt.Errorf("bad argument #2 to 'upvaluejoin' (number expected, got %s)", s.objTypeName(args[1]))
	}
	if !args[0].IsFunction() {
		return nil, fmt.Errorf("bad argument #1 to 'upvaluejoin' (function expected, got %s)", s.objTypeName(args[0]))
	}
	if !args[0].IsClosure() {
		if n1 < 1 || int(n1) > s.nativeUpvalueCountVal(args[0]) {
			return nil, fmt.Errorf("bad argument #2 to 'upvaluejoin' (invalid upvalue index)")
		}
	} else if n1 < 1 || int(n1) > s.closureUpvalCount(s.asClosure(args[0])) {
		return nil, fmt.Errorf("bad argument #2 to 'upvaluejoin' (invalid upvalue index)")
	}
	if len(args) < 4 {
		return nil, fmt.Errorf("bad argument #4 to 'upvaluejoin' (number expected, got no value)")
	}
	n2, ok2 := s.CoerceInt(args[3])
	if !ok2 {
		return nil, fmt.Errorf("bad argument #4 to 'upvaluejoin' (number expected, got %s)", s.objTypeName(args[3]))
	}
	if !args[2].IsFunction() {
		return nil, fmt.Errorf("bad argument #3 to 'upvaluejoin' (function expected, got %s)", s.objTypeName(args[2]))
	}
	if !args[2].IsClosure() {
		if n2 < 1 || int(n2) > s.nativeUpvalueCountVal(args[2]) {
			return nil, fmt.Errorf("bad argument #4 to 'upvaluejoin' (invalid upvalue index)")
		}
	} else if n2 < 1 || int(n2) > s.closureUpvalCount(s.asClosure(args[2])) {
		return nil, fmt.Errorf("bad argument #4 to 'upvaluejoin' (invalid upvalue index)")
	}
	if !args[0].IsClosure() {
		return nil, fmt.Errorf("bad argument #1 to 'upvaluejoin' (Lua function expected)")
	}
	if !args[2].IsClosure() {
		return nil, fmt.Errorf("bad argument #3 to 'upvaluejoin' (Lua function expected)")
	}
	c1, c2 := s.asClosure(args[0]), s.asClosure(args[2])
	s.setClosureUpval(c1, int(n1-1), s.closureUpval(c2, int(n2-1)))
	s.protoEpoch++
	return nil, nil
}

func nativeDebugGetMetatable(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'getmetatable'")
	}
	mt := s.getMetatableOf(args[0])
	if mt == nil {
		return []Value{NilValue()}, nil
	}
	return []Value{TableValue(mt)}, nil
}

func nativeDebugSetMetatable(s *State, args []Value) ([]Value, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("bad arguments to 'setmetatable'")
	}
	var mt *Table
	if !args[1].IsNil() {
		if !args[1].IsTable() {
			return nil, fmt.Errorf("bad argument #2 to 'setmetatable' (nil or table expected)")
		}
		mt = s.asTable(args[1])
	}
	s.setMetatableOf(args[0], mt)
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return []Value{args[0]}, nil
}

func nativeDebugGetRegistry(s *State, _ []Value) ([]Value, error) {
	return []Value{TableValue(s.registry())}, nil
}

func nativeDebugGetUserValue(s *State, args []Value) ([]Value, error) {
	n := int64(1)
	if len(args) >= 2 && !args[1].IsNil() {
		var ok bool
		number := s.coerceNumber(args[1])
		n, ok = number.ToInt()
		if !ok {
			if number.IsFloat() {
				return nil, fmt.Errorf("bad argument #2 to 'getuservalue' (number has no integer representation)")
			}
			return nil, fmt.Errorf("bad argument #2 to 'getuservalue' (number expected, got %s)", s.objTypeName(args[1]))
		}
	}
	if len(args) == 0 || !args[0].IsUserdata() {
		return []Value{NilValue()}, nil
	}
	u := s.asUserdata(args[0])
	if n < 1 || int(n) > s.userdataUValCount(u) {
		return []Value{NilValue()}, nil
	}
	return []Value{s.userdataUValGet(u, int(n)-1), TrueValue()}, nil
}

func nativeDebugSetUserValue(s *State, args []Value) ([]Value, error) {
	if len(args) < 2 || !args[0].IsUserdata() {
		got := "no value"
		if len(args) >= 1 {
			got = s.objTypeName(args[0])
		}
		return nil, fmt.Errorf("bad argument #1 to 'setuservalue' (userdata expected, got %s)", got)
	}
	u := s.asUserdata(args[0])
	n := int64(1)
	if len(args) >= 3 && !args[2].IsNil() {
		var ok bool
		number := s.coerceNumber(args[2])
		n, ok = number.ToInt()
		if !ok {
			if number.IsFloat() {
				return nil, fmt.Errorf("bad argument #3 to 'setuservalue' (number has no integer representation)")
			}
			return nil, fmt.Errorf("bad argument #3 to 'setuservalue' (number expected, got %s)", s.objTypeName(args[2]))
		}
	}
	if n < 1 || int(n) > s.userdataUValCount(u) {
		return []Value{NilValue()}, nil
	}
	s.SetUserdataUValue(u, int(n)-1, args[1])
	return []Value{args[0]}, nil
}

func (s *State) clearHostHook(th *Thread) {
	if th != nil && th.hostHookRef != arena.NullGoHandle {
		if s.goRefs != nil {
			s.goRefs.Free(th.hostHookRef)
		}
		th.hostHookRef = arena.NullGoHandle
	}
}

// SetHostHook installs or clears a Go-level debug hook on th (or the active thread
// when th is nil), matching PUC-Rio Lua 5.5.1 lua_sethook(L, f, mask, count).
// Passing fn == nil or mask == 0 (with count <= 0) disables hooks on th.
// Installing a host hook replaces any active Lua debug.sethook on th and vice versa.
func (s *State) SetHostHook(th *Thread, fn HostHookFunc, mask HookMask, count int) error {
	if th == nil {
		th = s.cur()
	}
	if th == nil {
		return fmt.Errorf("cannot set hook on nil thread")
	}
	if !s.ownsThread(th) {
		return fmt.Errorf("cannot set hook on thread belonging to another State")
	}
	const validMask = HookMaskCall | HookMaskRet | HookMaskLine | HookMaskCount
	mask &= validMask
	if count > 0 {
		mask |= HookMaskCount
	} else {
		mask &^= HookMaskCount
		count = 0
	}
	if fn == nil || mask == 0 {
		th.hook = NilValue()
		s.clearHostHook(th)
		th.hookMask = 0
		th.baseHookCount = 0
		th.hookCount = 0
		return nil
	}
	if th.hostHookRef == arena.NullGoHandle || !s.goRefs.Set(th.hostHookRef, fn) {
		h, err := s.allocGoRefWithRoot(fn, ThreadValue(th))
		if err != nil {
			return err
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
	th, rest := optThreadArg(s, args)
	if len(rest) == 0 || rest[0].IsNil() {
		if err := s.syncHookKey(th, NilValue()); err != nil {
			return nil, err
		}
		th.hook = NilValue()
		s.clearHostHook(th)
		th.hookMask = 0
		th.baseHookCount = 0
		th.hookCount = 0
		return nil, nil
	}
	if len(rest) < 2 || (!rest[1].IsString() && !rest[1].IsNumber()) {
		got := "no value"
		if len(rest) >= 2 {
			got = s.objTypeName(rest[1])
		}
		return nil, fmt.Errorf("bad argument #2 to 'sethook' (string expected, got %s)", got)
	}
	maskStr := s.FormatValue(rest[1])
	if !rest[0].IsFunction() {
		return nil, fmt.Errorf("bad argument #1 to 'sethook' (function expected, got %s)", s.objTypeName(rest[0]))
	}
	var mask HookMask
	const allMask = HookMaskCall | HookMaskRet | HookMaskLine
	for i := range len(maskStr) {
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
	count := 0
	if len(rest) >= 3 && !rest[2].IsNil() {
		c, ok := s.CoerceInt(rest[2])
		if !ok {
			return nil, fmt.Errorf("bad argument #3 to 'sethook' (number expected, got %s)", s.objTypeName(rest[2]))
		}
		if c > 0 {
			count = int(c)
			mask |= HookMaskCount
		}
	}
	// Match PUC-Rio ldblib.c:382-393: always update registry._HOOKKEY[th] before
	// calling lua_sethook, even when mask == 0 (which disables the active hook while
	// preserving the table entry).
	if err := s.syncHookKey(th, rest[0]); err != nil {
		return nil, err
	}
	s.clearHostHook(th)
	if mask == 0 {
		th.hook = NilValue()
		th.hookMask = 0
		th.baseHookCount = 0
		th.hookCount = 0
		return nil, nil
	}
	// Mark Lua hookf active; registry._HOOKKEY[th] is the sole source of truth for the callback.
	th.hook = TrueValue()
	th.hookMask = mask
	th.baseHookCount = count
	th.hookCount = count
	s.syncThreadHookOldPC(th)
	return nil, nil
}

func nativeDebugGetHook(s *State, args []Value) ([]Value, error) {
	th, _ := optThreadArg(s, args)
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
		str75, err := s.Intern("external hook")
		if err != nil {
			return nil, err
		}
		hookVal = StringValue(str75)
	} else {
		hookVal = s.lookupLuaHook(th)
	}
	pinned := s.memLimit > 0 && hookVal.IsGCObject()
	var mark int
	if pinned {
		mark = s.PinTempMark()
		if err := s.PinTemp(hookVal); err != nil {
			s.UnpinTemp(mark)
			return nil, err
		}
	}
	str76, err := s.Intern(sb.String())
	if pinned {
		s.UnpinTemp(mark)
	}
	if err != nil {
		return nil, err
	}
	return []Value{hookVal, StringValue(str76), IntValue(int64(th.baseHookCount))}, nil
}

// nativeDebugDebug implements Lua 5.5 debug.debug() interactive prompt (main.lua:284).
func nativeDebugDebug(s *State, _ []Value) ([]Value, error) {
	sc := bufio.NewScanner(os.Stdin)
	for {
		_, _ = fmt.Fprint(s.errOut, "lua_debug> ")
		if !sc.Scan() {
			return nil, nil
		}
		line := sc.Text()
		if line == "cont" {
			return nil, nil
		}
		fn, err := s.LoadTextChunk([]byte(line), "=(debug command)")
		if err != nil {
			_, _ = fmt.Fprintf(s.errOut, "%s\n", s.FormatError(err))
			continue
		}
		if _, err := s.Call(fn); err != nil {
			_, _ = fmt.Fprintf(s.errOut, "%s\n", s.FormatError(err))
		}
	}
}
